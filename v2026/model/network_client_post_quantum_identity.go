package model

// Strict post-quantum identity on the platform's side (connect
// PQ-IDENTITY.md §3.6; owner decision D8, 2026-12-09: "Automatic at 80%").
//
// A post-quantum client checks the post-quantum identity of every provider the
// platform lists with a post-quantum key (`ckeypq_`), and refuses a listed one
// whose proof fails, always. Strict mode goes further: such a client uses only
// providers whose post-quantum identity checks out, so discovery answers it
// only with listed providers, and its new window clients refuse every peer
// without a post-quantum identity.
//
// Strict starts by itself once the listed providers are at least 80% of the
// seal-proven ones: the connected public providers whose newest post-quantum
// probe outcome is positive, the "positive" signal of the online bucket in
// `urnetwork_stats_provider_post_quantum`. The provider dashboard counts both
// every refresh (CountProviderEgress) and publishes the counts
// (`urnetwork_stats_post_quantum_identity_providers`) and the share
// (`urnetwork_stats_post_quantum_identity_share`), so it can be watched as it
// climbs. The first refresh at or above the share sets a
// latch with no expiry, and from then on strict holds: a provider release
// that stops publishing its key does not end it. The latch is the only state;
// deleting `post_quantum_identity_strict_since` is the undo.
//
// A request that asks itself (`require_post_quantum_identity`) is strict
// whatever the latch says. Discovery filters the answer to listed providers
// and says so (`post_quantum_identity_strict`), which turns the asking
// client's next window clients strict.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The latch: when strict post-quantum identity started, unix milliseconds.
const postQuantumIdentityStrictRedisKey = "post_quantum_identity_strict_since"

// The provider counts of the share, over the seal-proven providers of the
// online bucket.
const (
	ProviderPostQuantumIdentityListed   = "listed"
	ProviderPostQuantumIdentityUnlisted = "unlisted"
)

// Every state, in the order the gauge lists them.
var ProviderPostQuantumIdentityStates = []string{
	ProviderPostQuantumIdentityListed,
	ProviderPostQuantumIdentityUnlisted,
}

type PostQuantumIdentitySettings struct {
	// Strict starts once the listed providers are at least this percentage
	// of the seal-proven ones (owner decision D8: 80). Compared in integers,
	// so 80 of 100 starts it and 79 of 100 does not. A value above 100 never
	// starts it.
	StrictStartPercent int64
	// How long a process trusts its read of the latch before reading it
	// again, so discovery reads it at most once per interval. A start, or the
	// latch's deletion (the undo), reaches discovery within this long.
	StrictReadInterval time.Duration
}

// The code's policy: no configuration file sets it (owner decision D8:
// default-on code, no hidden knob).
func DefaultPostQuantumIdentitySettings() *PostQuantumIdentitySettings {
	return &PostQuantumIdentitySettings{
		StrictStartPercent: 80,
		StrictReadInterval: 1 * time.Minute,
	}
}

// Whether listed of sealProven providers start strict post-quantum identity.
// No seal-proven provider starts nothing.
func PostQuantumIdentityStrictStarts(listed int64, sealProven int64, settings *PostQuantumIdentitySettings) bool {
	if sealProven <= 0 || listed < 0 {
		return false
	}
	return listed*100 >= settings.StrictStartPercent*sealProven
}

// The listed share of the seal-proven providers, 0 with none.
func PostQuantumIdentityShare(listed int64, sealProven int64) float64 {
	if sealProven <= 0 {
		return 0
	}
	return float64(listed) / float64(sealProven)
}

// Sets the latch, once. Returns whether this call set it.
func StartPostQuantumIdentityStrict(ctx context.Context, now time.Time) (started bool, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// no expiration: strict holds from the first time the share is met
			started, returnErr = r.SetNX(ctx, postQuantumIdentityStrictRedisKey, strconv.FormatInt(now.UnixMilli(), 10), 0).Result()
		})
	}, func(err error) {
		started = false
		returnErr = err
	})
	return
}

// Whether the latch is set.
func readPostQuantumIdentityStrictStarted(ctx context.Context) (started bool, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			_, err := r.Get(ctx, postQuantumIdentityStrictRedisKey).Result()
			switch {
			case errors.Is(err, redis.Nil):
			case err != nil:
				returnErr = err
			default:
				started = true
			}
		})
	}, func(err error) {
		started = false
		returnErr = err
	})
	return
}

// A process's read of the latch, kept for StrictReadInterval. One read at a
// time, outside the lock; requests meanwhile take the last answer. Safe for
// concurrent use.
type postQuantumIdentityStrictCache struct {
	stateLock sync.Mutex
	started   bool
	readTime  time.Time
	reading   bool
	read      func(context.Context) (bool, error)
}

var postQuantumIdentityStrictState = &postQuantumIdentityStrictCache{
	read: readPostQuantumIdentityStrictStarted,
}

// Whether strict post-quantum identity has started, as this process last read
// it. The latch is read again each interval, so deleting it ends strict within
// one interval. A failed read keeps the last answer, or none: a post-quantum
// client still refuses every listed provider whose proof fails.
func (self *postQuantumIdentityStrictCache) get(ctx context.Context, now time.Time, settings *PostQuantumIdentitySettings) bool {
	started, read := func() (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.reading || (!self.readTime.IsZero() && now.Sub(self.readTime) < settings.StrictReadInterval) {
			return self.started, false
		}
		self.reading = true
		return self.started, true
	}()
	if !read {
		return started
	}
	readStarted, err := self.read(ctx)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reading = false
	if err != nil {
		glog.Infof("[pqid]strict read failed: %s\n", err)
		return self.started
	}
	self.started = readStarted
	self.readTime = now
	return self.started
}

// Whether strict post-quantum identity has started, read through this
// process's cache of the latch.
func PostQuantumIdentityStrictStarted(ctx context.Context, now time.Time) bool {
	return postQuantumIdentityStrictState.get(ctx, now, DefaultPostQuantumIdentitySettings())
}

// Which of clientIds the platform lists with a post-quantum identity key. A
// record exists only beside the Ed25519 key of the client's latest
// publication: every publication replaces or removes it, and so does a reap.
func ReadClientPostQuantumKeyListed(ctx context.Context, clientIds []server.Id) (listed map[server.Id]bool, returnErr error) {
	listed = map[server.Id]bool{}
	if len(clientIds) == 0 {
		return
	}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			const chunkSize = 4096
			for start := 0; start < len(clientIds); start += chunkSize {
				chunk := clientIds[start:min(start+chunkSize, len(clientIds))]
				existsCmds := make([]*redis.IntCmd, len(chunk))
				_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
					for i, clientId := range chunk {
						existsCmds[i] = pipe.Exists(ctx, clientPostQuantumKeyRedisKey(clientId))
					}
					return nil
				})
				if err != nil {
					returnErr = err
					return
				}
				for i, clientId := range chunk {
					if count, err := existsCmds[i].Result(); err == nil && 0 < count {
						listed[clientId] = true
					}
				}
			}
		})
	}, func(err error) {
		listed = nil
		returnErr = err
	})
	return
}

// Whether a request is answered under strict post-quantum identity: it asks,
// or it is a post-quantum request (`require_modern_provider`, as the request
// itself set it) after strict started. Every lookup requires modern providers
// (network_client_location_modern_rule.go), so the rule's flag alone, on a
// lookup from a client with post-quantum off, is no post-quantum request:
// those clients are left out of strict identity, as the owner's post-quantum
// goal leaves them (2026-12-09).
func findProviders2PostQuantumIdentityStrict(findProviders2 *FindProviders2Args, started func() bool) bool {
	if findProviders2.RequirePostQuantumIdentity {
		return true
	}
	return findProviders2RequestedModernProvider(findProviders2) && started()
}

// The answer's providers that are listed, in order.
func filterFindProviders2PostQuantumIdentity(providers []*FindProvidersProvider, listed map[server.Id]bool) []*FindProvidersProvider {
	filtered := make([]*FindProvidersProvider, 0, len(providers))
	for _, provider := range providers {
		if provider != nil && listed[provider.ClientId] {
			filtered = append(filtered, provider)
		}
	}
	return filtered
}

// The draws of one request under strict post-quantum identity: each takes
// only providers the platform lists, as the filter of the finished answer will
// keep (applyFindProviders2PostQuantumIdentity), so that the payout diversity
// rule draws from them alone and an answer is full when its pools hold enough
// listed providers; unlisted ones drawn and filtered later would leave it
// short, and could have kept a party's listed exit out. A request that is not
// strict draws as its pools draw (a nil draws). The listings of a pool are
// read once, all its unread providers in one pipelined read, and kept for the
// request. A read that fails leaves the draws as they were, and the filter of
// the answer then fails the request. Owned by one request, so not safe for
// concurrent use.
type findProviders2PostQuantumIdentityDraws struct {
	ctx        context.Context
	readListed func(context.Context, []server.Id) (map[server.Id]bool, error)
	// each provider whose listing was read, and whether it is listed
	listed map[server.Id]bool
	// whether a read failed
	unavailable bool
}

// The draws of a request: nil unless the request is strict
// (findProviders2PostQuantumIdentityStrict).
func newFindProviders2PostQuantumIdentityDraws(
	ctx context.Context,
	findProviders2 *FindProviders2Args,
	started func() bool,
	readListed func(context.Context, []server.Id) (map[server.Id]bool, error),
) *findProviders2PostQuantumIdentityDraws {
	if !findProviders2PostQuantumIdentityStrict(findProviders2, started) {
		return nil
	}
	return &findProviders2PostQuantumIdentityDraws{
		ctx:        ctx,
		readListed: readListed,
		listed:     map[server.Id]bool{},
	}
}

// draw, taking only the listed providers of its candidates (see the type). A
// nil draws returns draw as it is.
func (self *findProviders2PostQuantumIdentityDraws) listedOnly(
	draw func(map[server.Id]*ClientScore, int) []server.Id,
) func(map[server.Id]*ClientScore, int) []server.Id {
	if self == nil {
		return draw
	}
	return func(candidates map[server.Id]*ClientScore, n int) []server.Id {
		if !self.read(candidates) {
			return draw(candidates, n)
		}
		listedCandidates := make(map[server.Id]*ClientScore, len(candidates))
		for clientId, clientScore := range candidates {
			if self.listed[clientId] {
				listedCandidates[clientId] = clientScore
			}
		}
		return draw(listedCandidates, n)
	}
}

// Reads the listings of the candidates not read yet. False when a read failed,
// this one or an earlier one.
func (self *findProviders2PostQuantumIdentityDraws) read(candidates map[server.Id]*ClientScore) bool {
	if self.unavailable {
		return false
	}
	unread := []server.Id{}
	for clientId := range candidates {
		if _, ok := self.listed[clientId]; !ok {
			unread = append(unread, clientId)
		}
	}
	if len(unread) == 0 {
		return true
	}
	listed, err := self.readListed(self.ctx, unread)
	if err != nil {
		self.unavailable = true
		return false
	}
	for _, clientId := range unread {
		self.listed[clientId] = listed[clientId]
	}
	return true
}

// Applies strict post-quantum identity to one answer: under strict, only the
// listed providers stay and the answer says strict. A failed read of the
// listings fails the request rather than answer unlisted providers.
func applyFindProviders2PostQuantumIdentity(
	ctx context.Context,
	findProviders2 *FindProviders2Args,
	result *FindProviders2Result,
	started func() bool,
	readListed func(context.Context, []server.Id) (map[server.Id]bool, error),
) (*FindProviders2Result, error) {
	if result == nil || !findProviders2PostQuantumIdentityStrict(findProviders2, started) {
		return result, nil
	}
	clientIds := make([]server.Id, 0, len(result.Providers))
	for _, provider := range result.Providers {
		if provider != nil {
			clientIds = append(clientIds, provider.ClientId)
		}
	}
	listed, err := readListed(ctx, clientIds)
	if err != nil {
		return nil, fmt.Errorf("post-quantum identity listings unavailable: %w", err)
	}
	result.Providers = filterFindProviders2PostQuantumIdentity(result.Providers, listed)
	result.PostQuantumIdentityStrict = true
	return result, nil
}
