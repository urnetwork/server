// A per-process copy of a sharded provider set (provider_set_shards.go), so
// a find-providers request answers membership in process instead of reading
// the set from redis for each page of candidates it draws.
//
// The score passes publish these sets in bulk with a ttl, every few minutes
// at most, and each publication replaces every shard. A reader checks the
// shards' generations at most once a refresh interval (one GET a shard,
// pipelined), and loads only the shards whose generation changed (GET of the
// generation, then SMEMBERS, in that order on the shard's connection: a
// publication between the two leaves the older generation beside the newer
// members, which the next check reloads, never the reverse).
//
// Staleness: while checks succeed, an answer lags the newest publication by
// at most the refresh interval plus one check. A request that finds the copy
// due starts one check in the background and answers from the copy; a check
// that fails keeps the last good copy answering until max age since its last
// successful check, and is tried again at most once a refresh interval.
// Without a copy younger than max age, get answers nil and the caller reads
// redis directly, as before the copy, in commands of bounded size. A
// publication by this process (the taskworker's own readers, and tests)
// invalidates the copy: the next read waits for a check.
//
// Safe for concurrent use.
package model

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// How a provider set answered its candidates.
var providerSetCandidates = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_set_candidates_total",
	Help: "Candidates a per-process copy of a sharded provider set read, by set and the source that answered them: copy, this process's copy (no redis read); shards, its shards in redis, read directly without a usable copy; single_key, the single set of builds before the shards, while their shard holds no publication; database, a read-through of candidates no publication covers",
}, []string{"set", "source"})

// The checks of a per-process copy.
var providerSetChecks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_set_checks_total",
	Help: "Checks of a per-process copy of a sharded provider set, by set and outcome: unchanged, every shard's generation as held; loaded, at least one shard loaded again; failed, a redis read failed and the last good copy answers up to its max age; discarded, read before a publication by this process",
}, []string{"set", "outcome"})

func init() {
	prometheus.MustRegister(providerSetCandidates, providerSetChecks)
}

type providerSetSnapshotSettings struct {
	// How long a copy answers before a reader checks the shards' generations
	// again: the bound on how far behind a publication an answer lags while
	// redis answers. Each check is one GET a shard per process.
	RefreshInterval time.Duration
	// How long since its last successful check a copy keeps answering while
	// checks fail. Past it, readers read redis directly until a check
	// succeeds. Short enough that a stalled copy cannot hide a publication
	// for longer than one score pass takes; long enough to ride out a node
	// failover.
	MaxAge time.Duration
	// The bound of one check, detached from the request that started it.
	RefreshTimeout time.Duration
	// The most members one direct read command carries, lead members
	// included, so no single command holds a node's thread for long. Longer
	// reads are split into commands of this size and pipelined.
	DirectReadMaxMembers int
}

func defaultProviderSetSnapshotSettings() *providerSetSnapshotSettings {
	return &providerSetSnapshotSettings{
		RefreshInterval:      5 * time.Second,
		MaxAge:               60 * time.Second,
		RefreshTimeout:       5 * time.Second,
		DirectReadMaxMembers: 256,
	}
}

// How a published member of a set reads: a marker of the publication (its
// ready members), or a flag of one client.
type providerSetMember struct {
	marker   string
	clientId server.Id
	flag     uint8
}

// One shard of a copy, as of its generation. Immutable once built.
type providerSetSnapshotShard struct {
	// empty when the shard holds no publication
	generation    string
	markers       map[string]bool
	clientIdFlags map[server.Id]uint8
}

var emptyProviderSetSnapshotShard = &providerSetSnapshotShard{}

// A copy of every shard, from one check. Immutable once built.
type providerSetSnapshotState struct {
	shards    []*providerSetSnapshotShard
	checkedAt time.Time
	// the invalidation count it was checked under
	epoch uint64
}

// The redis reads of a check. A test substitutes its own.
type providerSetSnapshotIo interface {
	// the generation of each shard, empty for none
	generations(ctx context.Context, keys []providerSetShardKey) ([]string, error)
	// the generation and members of each shard, the generation read first
	load(ctx context.Context, keys []providerSetShardKey) (generations []string, members [][]string, err error)
}

// A check in flight, which readers without a usable copy wait for.
type providerSetSnapshotRefresh struct {
	done  chan struct{}
	state *providerSetSnapshotState
}

type providerSetSnapshot struct {
	// the set's name in metrics
	name        string
	settings    *providerSetSnapshotSettings
	shardKeys   []providerSetShardKey
	parseMember func(member string) (providerSetMember, bool)
	io          providerSetSnapshotIo
	now         func() time.Time

	stateLock  sync.Mutex
	state      *providerSetSnapshotState
	epoch      uint64
	refreshing *providerSetSnapshotRefresh
	// the start of the last failed check, which holds back the next
	failedAt time.Time
}

func newProviderSetSnapshot(
	name string,
	settings *providerSetSnapshotSettings,
	shardKeys []providerSetShardKey,
	parseMember func(member string) (providerSetMember, bool),
	io providerSetSnapshotIo,
	now func() time.Time,
) *providerSetSnapshot {
	return &providerSetSnapshot{
		name:        name,
		settings:    settings,
		shardKeys:   shardKeys,
		parseMember: parseMember,
		io:          io,
		now:         now,
	}
}

// A copy no older than the refresh interval, or than max age while a check
// runs or after one failed; nil when there is none, and the caller reads
// redis directly. Waits for a check only without a usable copy, and never
// past ctx.
func (self *providerSetSnapshot) get(ctx context.Context) *providerSetSnapshotState {
	now := self.now()
	var refresh *providerSetSnapshotRefresh
	usable, start := func() (*providerSetSnapshotState, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		var usable *providerSetSnapshotState
		if state := self.state; state != nil && state.epoch == self.epoch {
			age := now.Sub(state.checkedAt)
			if age < self.settings.RefreshInterval {
				return state, false
			}
			if age < self.settings.MaxAge {
				usable = state
			}
		}
		if self.refreshing != nil {
			refresh = self.refreshing
			return usable, false
		}
		if !self.failedAt.IsZero() && now.Sub(self.failedAt) < self.settings.RefreshInterval {
			return usable, false
		}
		self.refreshing = &providerSetSnapshotRefresh{
			done: make(chan struct{}),
		}
		refresh = self.refreshing
		return usable, true
	}()
	if start {
		go self.runRefresh(ctx, refresh, now)
	}
	if usable != nil {
		return usable
	}
	if refresh == nil {
		return nil
	}
	select {
	case <-refresh.done:
		return refresh.state
	case <-ctx.Done():
		return nil
	}
}

// Runs one check, detached from the request that started it, and publishes
// its copy unless a local publication invalidated the copy meanwhile.
func (self *providerSetSnapshot) runRefresh(parent context.Context, refresh *providerSetSnapshotRefresh, startTime time.Time) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), self.settings.RefreshTimeout)
	defer cancel()
	prior, epoch := func() (*providerSetSnapshotState, uint64) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.state, self.epoch
	}()
	state, loadedCount, err := self.check(ctx, prior, epoch, startTime)
	outcome := func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refreshing = nil
		if err != nil {
			self.failedAt = startTime
			state = nil
			return "failed"
		}
		self.failedAt = time.Time{}
		if epoch != self.epoch {
			// read before a local publication: neither kept nor answered
			state = nil
			return "discarded"
		}
		self.state = state
		if 0 < loadedCount {
			return "loaded"
		}
		return "unchanged"
	}()
	providerSetChecks.WithLabelValues(self.name, outcome).Inc()
	refresh.state = state
	close(refresh.done)
}

// Reads the generations, then loads the shards whose generation changed;
// the others keep their copy.
func (self *providerSetSnapshot) check(ctx context.Context, prior *providerSetSnapshotState, epoch uint64, startTime time.Time) (*providerSetSnapshotState, int, error) {
	generations, err := self.io.generations(ctx, self.shardKeys)
	if err != nil {
		return nil, 0, err
	}
	if len(generations) != len(self.shardKeys) {
		return nil, 0, errors.New("incomplete provider set generations")
	}
	shards := make([]*providerSetSnapshotShard, len(self.shardKeys))
	changedIndexes := []int{}
	changedKeys := []providerSetShardKey{}
	for i, generation := range generations {
		switch {
		case generation == "":
			shards[i] = emptyProviderSetSnapshotShard
		case prior != nil && prior.shards[i].generation == generation:
			shards[i] = prior.shards[i]
		default:
			changedIndexes = append(changedIndexes, i)
			changedKeys = append(changedKeys, self.shardKeys[i])
		}
	}
	if 0 < len(changedKeys) {
		loadedGenerations, loadedMembers, err := self.io.load(ctx, changedKeys)
		if err != nil {
			return nil, 0, err
		}
		if len(loadedGenerations) != len(changedKeys) || len(loadedMembers) != len(changedKeys) {
			return nil, 0, errors.New("incomplete provider set shards")
		}
		for j, i := range changedIndexes {
			shards[i] = self.buildShard(loadedGenerations[j], loadedMembers[j])
		}
	}
	return &providerSetSnapshotState{
		shards:    shards,
		checkedAt: startTime,
		epoch:     epoch,
	}, len(changedKeys), nil
}

func (self *providerSetSnapshot) buildShard(generation string, members []string) *providerSetSnapshotShard {
	if generation == "" {
		return emptyProviderSetSnapshotShard
	}
	shard := &providerSetSnapshotShard{
		generation:    generation,
		markers:       map[string]bool{},
		clientIdFlags: make(map[server.Id]uint8, len(members)),
	}
	for _, member := range members {
		parsed, ok := self.parseMember(member)
		if !ok {
			continue
		}
		if parsed.marker != "" {
			shard.markers[parsed.marker] = true
		} else {
			shard.clientIdFlags[parsed.clientId] |= parsed.flag
		}
	}
	return shard
}

// After a publication by this process: the next read waits for a check.
func (self *providerSetSnapshot) invalidate() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.epoch += 1
	self.failedAt = time.Time{}
}

// Forgets the copy, for a reset environment.
func (self *providerSetSnapshot) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.epoch += 1
	self.state = nil
	self.failedAt = time.Time{}
}

// The redis reads of a check: one pipeline for the generations, one for the
// changed shards. A cluster client sends each node its commands in one
// batch, the nodes in parallel.
type redisProviderSetSnapshotIo struct{}

func (redisProviderSetSnapshotIo) generations(ctx context.Context, keys []providerSetShardKey) (generations []string, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		cmds := make([]*redis.StringCmd, len(keys))
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, key := range keys {
				cmds[i] = pipe.Get(ctx, key.generationKey)
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			returnErr = err
			return
		}
		generations = make([]string, len(keys))
		for i, cmd := range cmds {
			value, err := cmd.Result()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				returnErr = err
				return
			}
			generations[i] = value
		}
	})
	return
}

func (redisProviderSetSnapshotIo) load(ctx context.Context, keys []providerSetShardKey) (generations []string, members [][]string, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		generationCmds := make([]*redis.StringCmd, len(keys))
		memberCmds := make([]*redis.StringSliceCmd, len(keys))
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, key := range keys {
				// the generation before the members (see the file comment)
				generationCmds[i] = pipe.Get(ctx, key.generationKey)
				memberCmds[i] = pipe.SMembers(ctx, key.setKey)
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			returnErr = err
			return
		}
		generations = make([]string, len(keys))
		members = make([][]string, len(keys))
		for i := range keys {
			generation, err := generationCmds[i].Result()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				returnErr = err
				return
			}
			setMembers, err := memberCmds[i].Result()
			if err != nil {
				returnErr = err
				return
			}
			generations[i] = generation
			members[i] = setMembers
		}
	})
	return
}
