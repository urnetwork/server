// The per-process copy of a sharded provider set, against a fake reader and
// a clock the test moves: which reads a check makes, how long a copy answers
// when checks fail, and that a local publication is never answered from a
// copy read before it. Pure: no redis, no database.
package model

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A published set in memory, counting the reads a check makes. A test may
// hold a check at the generations read (block) or fail every read (fail).
type fakeProviderSetSnapshotIo struct {
	stateLock          sync.Mutex
	shardGenerations   map[string]string
	shardMembers       map[string][]string
	generationReads    int
	loadedShards       int
	fail               bool
	block              chan struct{}
	generationsEntered chan struct{}
}

func newFakeProviderSetSnapshotIo() *fakeProviderSetSnapshotIo {
	return &fakeProviderSetSnapshotIo{
		shardGenerations: map[string]string{},
		shardMembers:     map[string][]string{},
	}
}

func (self *fakeProviderSetSnapshotIo) publish(key providerSetShardKey, generation string, members ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.shardGenerations[key.generationKey] = generation
	self.shardMembers[key.setKey] = members
}

func (self *fakeProviderSetSnapshotIo) counts() (generationReads int, loadedShards int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.generationReads, self.loadedShards
}

func (self *fakeProviderSetSnapshotIo) setFail(fail bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.fail = fail
}

func (self *fakeProviderSetSnapshotIo) generations(ctx context.Context, keys []providerSetShardKey) ([]string, error) {
	block, entered := func() (chan struct{}, chan struct{}) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.block, self.generationsEntered
	}()
	if entered != nil {
		close(entered)
	}
	if block != nil {
		<-block
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.generationReads += 1
	if self.fail {
		return nil, errors.New("synthetic redis failure")
	}
	generations := make([]string, len(keys))
	for i, key := range keys {
		generations[i] = self.shardGenerations[key.generationKey]
	}
	return generations, nil
}

func (self *fakeProviderSetSnapshotIo) load(ctx context.Context, keys []providerSetShardKey) ([]string, [][]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.fail {
		return nil, nil, errors.New("synthetic redis failure")
	}
	self.loadedShards += len(keys)
	generations := make([]string, len(keys))
	members := make([][]string, len(keys))
	for i, key := range keys {
		generations[i] = self.shardGenerations[key.generationKey]
		members[i] = self.shardMembers[key.setKey]
	}
	return generations, members, nil
}

// A clock the test moves.
type fakeProviderSetSnapshotClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *fakeProviderSetSnapshotClock) get() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *fakeProviderSetSnapshotClock) advance(d time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(d)
}

func newFakeProviderSetSnapshot(io *fakeProviderSetSnapshotIo, clock *fakeProviderSetSnapshotClock) *providerSetSnapshot {
	return newProviderSetSnapshot(
		"test",
		defaultProviderSetSnapshotSettings(),
		providerHardExclusionsShardKeys,
		parseProviderHardExclusionsMember,
		io,
		clock.get,
	)
}

// Publishes every shard as the publisher does: the cohort ready member, and a
// checked and an excluded member for the client in its shard.
func publishFakeProviderHardExclusions(io *fakeProviderSetSnapshotIo, generation string, checked []server.Id, excluded []server.Id) {
	shardMembers := make([][]string, providerHardExclusionsShardCount)
	for i := range shardMembers {
		shardMembers[i] = []string{providerHardExclusionsCohortReadyMember}
	}
	for _, clientId := range checked {
		shard := providerSetShard(clientId, providerHardExclusionsShardCount)
		shardMembers[shard] = append(shardMembers[shard], providerHardExclusionsCheckedMember(clientId))
	}
	for _, clientId := range excluded {
		shard := providerSetShard(clientId, providerHardExclusionsShardCount)
		shardMembers[shard] = append(shardMembers[shard], clientId.String())
	}
	for i, key := range providerHardExclusionsShardKeys {
		io.publish(key, generation, shardMembers[i]...)
	}
}

// Whether the copy holds clientId as checked and excluded.
func fakeProviderHardExclusionsFlags(state *providerSetSnapshotState, clientId server.Id) (checked bool, excluded bool) {
	flags := state.shards[providerSetShard(clientId, providerHardExclusionsShardCount)].clientIdFlags[clientId]
	return flags&providerHardExclusionsFlagChecked != 0, flags&providerHardExclusionsFlagExcluded != 0
}

// Waits for the check a read started, if one runs.
func waitForProviderSetSnapshotCheck(snapshot *providerSetSnapshot) {
	refresh := func() *providerSetSnapshotRefresh {
		snapshot.stateLock.Lock()
		defer snapshot.stateLock.Unlock()
		return snapshot.refreshing
	}()
	if refresh != nil {
		<-refresh.done
	}
}

// Within the refresh interval a copy answers every read with no redis read;
// the first read loads every published shard once.
func TestProviderSetSnapshotAnswersInProcessWithinTheRefreshInterval(t *testing.T) {
	io := newFakeProviderSetSnapshotIo()
	clock := &fakeProviderSetSnapshotClock{now: time.Unix(1_800_000_000, 0)}
	snapshot := newFakeProviderSetSnapshot(io, clock)
	allowed, excluded := server.NewId(), server.NewId()
	publishFakeProviderHardExclusions(io, "generation-1", []server.Id{allowed, excluded}, []server.Id{excluded})

	state := snapshot.get(t.Context())
	if state == nil {
		t.Fatal("first read had no copy")
	}
	if checked, isExcluded := fakeProviderHardExclusionsFlags(state, allowed); !checked || isExcluded {
		t.Fatal("allowed provider read wrong")
	}
	if checked, isExcluded := fakeProviderHardExclusionsFlags(state, excluded); !checked || !isExcluded {
		t.Fatal("excluded provider read wrong")
	}
	generationReads, loadedShards := io.counts()
	if generationReads != 1 || loadedShards != providerHardExclusionsShardCount {
		t.Fatalf("first check read generations %d times and loaded %d shards, want 1 and %d", generationReads, loadedShards, providerHardExclusionsShardCount)
	}
	for range 1000 {
		clock.advance(time.Millisecond)
		if snapshot.get(t.Context()) != state {
			t.Fatal("a read within the refresh interval did not answer from the copy")
		}
	}
	if generationReads, loadedShards := io.counts(); generationReads != 1 || loadedShards != providerHardExclusionsShardCount {
		t.Fatalf("1000 reads within the refresh interval made %d generation reads and %d shard loads", generationReads-1, loadedShards-providerHardExclusionsShardCount)
	}
}

// A check after the refresh interval reads the generations and loads only
// the shards whose generation changed; the others keep their copy.
func TestProviderSetSnapshotLoadsOnlyChangedShards(t *testing.T) {
	io := newFakeProviderSetSnapshotIo()
	clock := &fakeProviderSetSnapshotClock{now: time.Unix(1_800_000_000, 0)}
	snapshot := newFakeProviderSetSnapshot(io, clock)
	clientId := server.NewId()
	publishFakeProviderHardExclusions(io, "generation-1", []server.Id{clientId}, nil)
	first := snapshot.get(t.Context())
	if first == nil {
		t.Fatal("first read had no copy")
	}
	shard := providerSetShard(clientId, providerHardExclusionsShardCount)
	io.publish(providerHardExclusionsShardKeys[shard], "generation-2",
		providerHardExclusionsCohortReadyMember, providerHardExclusionsCheckedMember(clientId), clientId.String())

	// the copy is due: the read answers from it and starts one check
	clock.advance(snapshot.settings.RefreshInterval)
	if snapshot.get(t.Context()) != first {
		t.Fatal("a due copy did not answer while its check ran")
	}
	waitForProviderSetSnapshotCheck(snapshot)
	second := snapshot.get(t.Context())
	if second == nil || second == first {
		t.Fatal("the check did not replace the copy")
	}
	if _, excluded := fakeProviderHardExclusionsFlags(second, clientId); !excluded {
		t.Fatal("the changed shard was not loaded")
	}
	for i := range providerHardExclusionsShardCount {
		if i != shard && second.shards[i] != first.shards[i] {
			t.Fatalf("unchanged shard %d was loaded again", i)
		}
	}
	if generationReads, loadedShards := io.counts(); generationReads != 2 || loadedShards != providerHardExclusionsShardCount+1 {
		t.Fatalf("second check: %d generation reads and %d shard loads, want 2 and %d", generationReads, loadedShards, providerHardExclusionsShardCount+1)
	}
}

// While checks fail, the last good copy answers until max age since its last
// successful check, a failed check holds back the next for the refresh
// interval, and past max age there is no copy: the caller reads redis.
func TestProviderSetSnapshotKeepsTheLastGoodCopyUntilMaxAge(t *testing.T) {
	io := newFakeProviderSetSnapshotIo()
	clock := &fakeProviderSetSnapshotClock{now: time.Unix(1_800_000_000, 0)}
	snapshot := newFakeProviderSetSnapshot(io, clock)
	publishFakeProviderHardExclusions(io, "generation-1", []server.Id{server.NewId()}, nil)
	good := snapshot.get(t.Context())
	if good == nil {
		t.Fatal("first read had no copy")
	}
	io.setFail(true)
	settings := snapshot.settings
	waitForCheck := func() {
		waitForProviderSetSnapshotCheck(snapshot)
	}
	clock.advance(settings.RefreshInterval)
	if snapshot.get(t.Context()) != good {
		t.Fatal("a due copy did not answer while its check failed")
	}
	waitForCheck()
	failedReads, _ := io.counts()
	// within the refresh interval of the failure no new check starts
	clock.advance(settings.RefreshInterval / 2)
	if snapshot.get(t.Context()) != good {
		t.Fatal("the last good copy did not answer after a failed check")
	}
	waitForCheck()
	if reads, _ := io.counts(); reads != failedReads {
		t.Fatal("a check started within the refresh interval of a failure")
	}
	// up to max age the copy answers
	clock.advance(settings.MaxAge - settings.RefreshInterval - settings.RefreshInterval/2 - time.Millisecond)
	if snapshot.get(t.Context()) != good {
		t.Fatal("the last good copy stopped answering before max age")
	}
	waitForCheck()
	// past max age, with checks failing, no copy answers
	clock.advance(2 * time.Millisecond)
	if state := snapshot.get(t.Context()); state != nil {
		t.Fatal("a copy past max age answered")
	}
	waitForCheck()
	// a check that succeeds again answers at once
	io.setFail(false)
	clock.advance(settings.RefreshInterval)
	if state := snapshot.get(t.Context()); state == nil || state == good {
		t.Fatal("a successful check after failures did not answer")
	}
}

// After a publication by this process the next read waits for a check, and
// a check that read the shards before the publication is never kept or
// answered.
func TestProviderSetSnapshotNeverAnswersACheckReadBeforeALocalPublication(t *testing.T) {
	io := newFakeProviderSetSnapshotIo()
	clock := &fakeProviderSetSnapshotClock{now: time.Unix(1_800_000_000, 0)}
	snapshot := newFakeProviderSetSnapshot(io, clock)
	clientId := server.NewId()
	publishFakeProviderHardExclusions(io, "generation-1", []server.Id{clientId}, nil)
	if snapshot.get(t.Context()) == nil {
		t.Fatal("first read had no copy")
	}

	// a local publication: the copy no longer answers
	publishFakeProviderHardExclusions(io, "generation-2", []server.Id{clientId}, []server.Id{clientId})
	snapshot.invalidate()
	state := snapshot.get(t.Context())
	if state == nil {
		t.Fatal("no copy after a local publication")
	}
	if _, excluded := fakeProviderHardExclusionsFlags(state, clientId); !excluded {
		t.Fatal("a read after a local publication answered the copy before it")
	}

	// a check that reads the old generations, then a publication before it
	// ends: its waiter gets no copy, and the next read checks again
	publishFakeProviderHardExclusions(io, "generation-3", []server.Id{clientId}, nil)
	snapshot.invalidate()
	block, entered := make(chan struct{}), make(chan struct{})
	func() {
		io.stateLock.Lock()
		defer io.stateLock.Unlock()
		io.block, io.generationsEntered = block, entered
	}()
	result := make(chan *providerSetSnapshotState)
	go func() {
		result <- snapshot.get(context.Background())
	}()
	<-entered
	func() {
		io.stateLock.Lock()
		defer io.stateLock.Unlock()
		io.block, io.generationsEntered = nil, nil
	}()
	snapshot.invalidate()
	close(block)
	if state := <-result; state != nil {
		t.Fatal("a check read before a local publication was answered")
	}
	state = snapshot.get(t.Context())
	if state == nil {
		t.Fatal("no copy after the invalidated check")
	}
	if _, excluded := fakeProviderHardExclusionsFlags(state, clientId); excluded {
		t.Fatal("the newest publication was not read")
	}
}

// A read that has no usable copy and whose context ends while the check runs
// answers nil at once, and the check still completes for the next read.
func TestProviderSetSnapshotWaitEndsWithTheRequest(t *testing.T) {
	io := newFakeProviderSetSnapshotIo()
	clock := &fakeProviderSetSnapshotClock{now: time.Unix(1_800_000_000, 0)}
	snapshot := newFakeProviderSetSnapshot(io, clock)
	publishFakeProviderHardExclusions(io, "generation-1", nil, nil)
	block, entered := make(chan struct{}), make(chan struct{})
	io.block, io.generationsEntered = block, entered
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan *providerSetSnapshotState)
	go func() {
		result <- snapshot.get(ctx)
	}()
	<-entered
	cancel()
	if state := <-result; state != nil {
		t.Fatal("a canceled read answered a copy")
	}
	func() {
		io.stateLock.Lock()
		defer io.stateLock.Unlock()
		io.block, io.generationsEntered = nil, nil
	}()
	close(block)
	waitForProviderSetSnapshotCheck(snapshot)
	if state := snapshot.get(t.Context()); state == nil {
		t.Fatal("the check a canceled read started left no copy")
	}
}
