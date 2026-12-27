package sidecart3

// T3's store clock (TEST-M2-07; QD-264, plan-TEST-clock-seam #2): the one reviewed file where T3 translates time. A
// schedule moves its fake clock, which engines and FileClusters read, and T3's stores keep their own real time, so
// without this an object written after an Advance reads as old the moment it lands and a ttl a schedule outlives
// never passes. A T3 Net translates three things:
//
//   - Deadlines, on every T3 Net: each request's x-ur-deadline-ms is the store's time the same span ahead of the
//     store's now as the deadline is of the schedule's (StoreTime), so the fork's clusters, which refuse a deadline
//     already past by their own clock, see the budget the client gave. The client's cancel at a deadline keeps the
//     schedule's clock (server.WithFileClusterStoreTime).
//   - LastModified, with the store clock on: the Blobs wrapper records each write on the schedule's clock by the
//     ETag the store answers, and every Head, Get, GetRange and List returns that time as LastModified, so a 25 h
//     age reads right for an object written before an Advance and for one written after it. A write is recorded
//     before it is sent, since another device can read its object before its answer is back. A write whose answer
//     was lost is recorded with no ETag, and the first read of its key showing an ETag no write recorded takes it.
//     A DELETE naming a LastModified (sidecar.WithBlobUnmodified) is judged by the schedule's times and sent so the
//     store judges alike: a time no store comparison can pass when a recorded write is a second or more newer than
//     the one named, and one any passes otherwise.
//   - Redis ttls, with the store clock on: when the schedule's clock has moved, the next Redis call, or Advance at
//     once, shortens every key ttl in the families the row names by PEXPIRE, and a hash's field ttls by HPEXPIRE,
//     and deletes what the move passed. Every other key keeps the store's time: server's exchange and controller,
//     which keep real time, write their own.
//
// A world a schedule builds with no Net, as server/gkm's FS-keys T3 tests build theirs, takes the LastModified
// translation alone through NewWorldStoreClock, its runner running a case with it as the catalog flags it.
//
// What it cannot move: Postgres now() and a script's Redis TIME, so a clause reading either after an Advance runs on
// T2 alone; and MinIO's own age behaviour, the settle rule's deadlines and held keys, drive timeouts and the trash
// sweep, which a wrapper would hide, so FS-114 and §22.9's file-cluster suite never run with it and run on real
// time. The catalog's store_clock flag marks every case the store clock translates: RunRow runs a flagged case with
// it and an unflagged one without it, refuses FS-114 with it, and fails a run whose read the store clock could not
// translate, so a gate report says what its pass proved. Real time still runs on during a test, so a ttl shorter
// than the test's own real-time length ages past what the schedule's clock says, which this does not undo.
//
// Safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server"
)

// Rows the store clock refuses (QD-264): FS-114's settle cases, whose deadlines, held keys and drive timeouts are
// MinIO's own age behaviour, on the store's real time.
var storeClockRefusedRowIds = []string{"FS-114"}

// What the store clock translates, and on what.
type StoreClockSettings struct {
	// The Redis families whose ttls an Advance shortens, as SCAN MATCH patterns such as "{evsl_*}*": the families a
	// row's clauses age. Empty shortens none.
	RedisFamilies []string
	// How many keys one SCAN asks for: 1,000. Positive.
	RedisScanCount int64
	// How many fields one HPTTL or HPEXPIRE names: 1,000. Positive.
	RedisFieldCount int
	// How far past the store's now a DELETE names a time when the schedule's clock lets it delete: 24 h, past any
	// store's LastModified however its clock runs, so the store's own comparison passes. Positive.
	UnmodifiedPassAhead time.Duration
}

func DefaultStoreClockSettings() *StoreClockSettings {
	return &StoreClockSettings{
		RedisScanCount:      1000,
		RedisFieldCount:     1000,
		UnmodifiedPassAhead: 24 * time.Hour,
	}
}

// One key of one cluster.
type storeClockKey struct {
	clusterId string
	key       string
}

// One write the wrapper saw.
type storeClockWrite struct {
	// the schedule's time when it was sent
	scheduleTime time.Time
	// what the store answered; empty before it has, and for a write whose answer was lost until a read shows its ETag
	etag string
	// the store has yet to answer, so an object no other write made may be this one's
	unanswered bool
}

// One T3 Net's store clock, LastModified and Redis ttls on the schedule's clock, or a world's, LastModified alone
// (NewWorldStoreClock).
type StoreClock struct {
	// The gate's per-test witness, emitted only after translating a recorded timestamp or changing a live ttl.
	witness    func()
	translated atomic.Bool
	// the schedule's clock, which every translated time is on: a Net's, or a world's (NewWorldStoreClock)
	schedule sidecar.Clock
	settings *StoreClockSettings
	// the store's own clock, which LastModified and ttls run on
	store sidecar.Clock

	stateLock sync.Mutex
	// each write the wrapper saw, by cluster and key, in the order sent
	keyWrites map[storeClockKey][]*storeClockWrite
	// reads of an object no recorded write made, each translated by its age on the store's clock alone
	untranslated []string
	// what aging the Redis families failed on
	ageErrs []error

	// the aging after each move of the schedule's clock, once a move, which every Redis call after the move waits
	// for (faults.go); nil for a world's, which ages no family
	aging *clockCatchUp
}

// hooks nil tells no test anything.
func newStoreClock(net *sidecartest.Net, settings *StoreClockSettings, store sidecar.Clock, hooks *catchUpHooks) *StoreClock {
	return &StoreClock{
		schedule:  net.Clock(),
		settings:  settings,
		store:     store,
		keyWrites: map[storeClockKey][]*storeClockWrite{},
		aging:     newClockCatchUp(net, "store clock aging", net.Clock().Now(), hooks),
	}
}

// The store clock of a world a schedule builds on schedule's clock with no T3 Net, as server/gkm's FS-keys T3 tests
// build theirs on the local stack's clusters, and blobs wrapped by it: every read's LastModified on schedule's clock
// and a DELETE naming one judged on it, as a Net's store clock does. It ages no Redis family, since that catch-up
// holds a Net's requests on its barriers, so settings names none. store is the stores' own clock, real time on T3;
// witness, nil for none, is called once, at the first read it translates. The caller fails its run on what
// Untranslated lists, as a Net's close does.
func NewWorldStoreClock(schedule sidecar.Clock, store sidecar.Clock, settings *StoreClockSettings, blobs sidecar.BlobStore, witness func()) (*StoreClock, sidecar.BlobStore, error) {
	if len(settings.RedisFamilies) != 0 {
		return nil, nil, errors.New("a world's store clock ages no Redis family: that catch-up holds a T3 Net's requests")
	}
	storeClock := &StoreClock{
		witness:   witness,
		schedule:  schedule,
		settings:  settings,
		store:     store,
		keyWrites: map[storeClockKey][]*storeClockWrite{},
	}
	return storeClock, &storeClockBlobs{blobs: blobs, clock: storeClock}, nil
}

// What a T3 Net's clocks are: the store's own, and the store clock when its Settings turn it on.
type netClocks struct {
	store      sidecar.Clock
	storeClock *StoreClock
}

// Each open T3 Net's file clusters, as server opened them, so a world finds from the Net what its sidecar.yml says of
// them. A Net leaves at its close.
var netFileClusters sync.Map

// Each open T3 Net's clocks, so StoreTime and Advance find them from the Net. A Net leaves at its close.
var netClockNets sync.Map

func netClocksOf(net *sidecartest.Net) *netClocks {
	if clocks, ok := netClockNets.Load(net); ok {
		return clocks.(*netClocks)
	}
	return nil
}

// The store's time for a time on net's clock: the store's now plus how far scheduleTime is from the schedule's
// now. What every T3 request's x-ur-deadline-ms carries. A Net that is no open T3 Net's keeps the time as it is.
func StoreTime(net *sidecartest.Net, scheduleTime time.Time) time.Time {
	clocks := netClocksOf(net)
	if clocks == nil {
		return scheduleTime
	}
	return clocks.store.Now().Add(scheduleTime.Sub(net.Clock().Now()))
}

// Moves net's clock forward, as a schedule's Advance does, and ages its store clock's Redis families at once rather
// than at the next Redis call. A Net with no store clock only moves its clock.
func Advance(ctx context.Context, net *sidecartest.Net, timeout time.Duration) error {
	net.Clock().Advance(timeout)
	if storeClock := StoreClockOf(net); storeClock != nil {
		return storeClock.age(ctx)
	}
	return nil
}

// net's store clock, or nil for a Net without one.
func StoreClockOf(net *sidecartest.Net) *StoreClock {
	if clocks := netClocksOf(net); clocks != nil {
		return clocks.storeClock
	}
	return nil
}

// The schedule's time of the newest write of key the store clock recorded, as a read of its object reports it, and
// whether one was recorded.
func (self *StoreClock) WriteTime(clusterId string, key string) (time.Time, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	writes := self.keyWrites[storeClockKey{clusterId: clusterId, key: key}]
	if len(writes) == 0 {
		return time.Time{}, false
	}
	return writes[len(writes)-1].scheduleTime, true
}

// Each read of an object no recorded write made, so no translation covers it: what fails a store-clock case.
func (self *StoreClock) Untranslated() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.untranslated)
}

// What aging the Redis families failed on, so a run that could not shorten a ttl fails rather than passing on real
// time.
func (self *StoreClock) Errors() []error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.ageErrs)
}

// Whether err is a write's definite refusal, which wrote nothing (host_blobs.go).
func storeClockRefused(err error) bool {
	return errors.Is(err, sidecar.ErrBlobPrecondition) || errors.Is(err, sidecar.ErrBlobHeld) ||
		errors.Is(err, sidecar.ErrBlobChecksum) || errors.Is(err, sidecar.ErrBlobPutOptions)
}

// Records a PUT about to be sent, on the schedule's clock, and returns what records its answer: the store's etag, or
// err, a lost answer keeping the write with no ETag and a refusal forgetting it.
func (self *StoreClock) put(clusterId string, key string) func(etag string, err error) {
	write := &storeClockWrite{scheduleTime: self.schedule.Now(), unanswered: true}
	objectKey := storeClockKey{clusterId: clusterId, key: key}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keyWrites[objectKey] = append(self.keyWrites[objectKey], write)
	return func(etag string, err error) {
		if err != nil && storeClockRefused(err) {
			self.forget(objectKey, []*storeClockWrite{write})
			return
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		write.unanswered = false
		if err == nil {
			write.etag = etag
		}
	}
}

// Records a DELETE about to be sent and returns what records its answer: it removed the object of the writes answered
// by now, which name none any more. One sent or answered since may have made the key again.
func (self *StoreClock) deleting(clusterId string, key string) func(err error) {
	objectKey := storeClockKey{clusterId: clusterId, key: key}
	answered := []*storeClockWrite{}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, write := range self.keyWrites[objectKey] {
		if !write.unanswered {
			answered = append(answered, write)
		}
	}
	return func(err error) {
		if err != nil {
			// a refusal deleted nothing, and an unknown outcome may have
			return
		}
		self.forget(objectKey, answered)
	}
}

// Drops writes from what is recorded of a key.
func (self *StoreClock) forget(objectKey storeClockKey, writes []*storeClockWrite) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	kept := slices.DeleteFunc(self.keyWrites[objectKey], func(write *storeClockWrite) bool {
		return slices.Contains(writes, write)
	})
	if len(kept) == 0 {
		delete(self.keyWrites, objectKey)
		return
	}
	self.keyWrites[objectKey] = kept
}

// Gives info, as the store answered it, LastModified on the schedule's clock: the time of the write whose ETag it
// holds, or the newest write whose answer was lost, which then takes it, or the newest the store has yet to answer,
// whose answer names its own. One no write recorded keeps its age on the store's clock and is listed as untranslated.
func (self *StoreClock) translate(clusterId string, info *sidecar.BlobInfo) {
	if info == nil {
		return
	}
	scheduleTime, ok := func() (time.Time, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		writes := self.keyWrites[storeClockKey{clusterId: clusterId, key: info.Key}]
		for index := len(writes) - 1; 0 <= index; index -= 1 {
			if writes[index].etag == info.Etag {
				return writes[index].scheduleTime, true
			}
		}
		for index := len(writes) - 1; 0 <= index; index -= 1 {
			if writes[index].etag == "" && !writes[index].unanswered {
				writes[index].etag = info.Etag
				return writes[index].scheduleTime, true
			}
		}
		for index := len(writes) - 1; 0 <= index; index -= 1 {
			if writes[index].unanswered {
				return writes[index].scheduleTime, true
			}
		}
		self.untranslated = append(self.untranslated, fmt.Sprintf("cluster %s key %s at etag %s", clusterId, info.Key, info.Etag))
		return time.Time{}, false
	}()
	if !ok {
		scheduleTime = self.schedule.Now().Add(-self.store.Now().Sub(info.LastModified))
	}
	info.LastModified = scheduleTime
	if ok {
		self.reportTranslation()
	}
}

// Record a translation that took effect on the host backing the schedule.
func (self *StoreClock) reportTranslation() {
	if self.translated.CompareAndSwap(false, true) && self.witness != nil {
		self.witness()
	}
}

// ctx for a DELETE of key on the store: one that names a LastModified (sidecar.WithBlobUnmodified) is judged on the
// schedule's clock by what the wrapper recorded, and names a time the store judges alike, whatever its own clock
// stamped. One that names nothing is ctx.
func (self *StoreClock) unmodified(ctx context.Context, clusterId string, key string) context.Context {
	named, ok := sidecar.BlobUnmodified(ctx)
	if !ok {
		return ctx
	}
	refuses, recorded := func() (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		writes := self.keyWrites[storeClockKey{clusterId: clusterId, key: key}]
		refuses := false
		for _, write := range writes {
			// a write whose answer was lost, or is not back yet, may stand at the store, so it counts too
			refuses = refuses || sidecar.BlobUnmodifiedRefuses(named, write.scheduleTime)
		}
		return refuses, 0 < len(writes)
	}()
	switch {
	case !recorded:
		// nothing written through the wrapper: the time named, as its age on the store's clock
		return sidecar.WithBlobUnmodified(ctx, self.store.Now().Add(-self.schedule.Now().Sub(named)))
	case refuses:
		// no stored object passes a time this old
		return sidecar.WithBlobUnmodified(ctx, time.UnixMilli(0))
	}
	// every stored object passes a time this far ahead
	return sidecar.WithBlobUnmodified(ctx, self.store.Now().Add(self.settings.UnmodifiedPassAhead))
}

// Shortens the Redis families' ttls by how far the schedule's clock has moved since they were last aged, deleting a
// key or field the move passed, or waits for the aging in flight: a call that went on during it would read a ttl the
// move had not shortened yet, or a key it passed. An aging that fails is not run again: its failure is kept for
// Errors and returned to the call that ran it. An error is also ctx's, which ended while the call waited.
func (self *StoreClock) age(ctx context.Context) error {
	if len(self.settings.RedisFamilies) == 0 {
		return nil
	}
	var ageErr error
	if err := self.aging.catchUp(ctx, func(fromTime time.Time, toTime time.Time) {
		ageErr = self.ageRedis(context.WithoutCancel(ctx), toTime.Sub(fromTime))
		if ageErr != nil {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.ageErrs = append(self.ageErrs, ageErr)
		}
	}); err != nil {
		return err
	}
	return ageErr
}

// One pass of aging over every master: each family's keys found by SCAN, their ttls and their fields' shortened by
// timeout.
func (self *StoreClock) ageRedis(ctx context.Context, timeout time.Duration) (returnErr error) {
	defer func() {
		// server.Redis raises a pool's failure as a panic
		if recovered := recover(); recovered != nil {
			returnErr = fmt.Errorf("the store clock's Redis: %v", recovered)
		}
	}()
	var client server.RedisClient
	server.Redis(ctx, func(redisClient server.RedisClient) {
		client = redisClient
	})
	scanNode := func(ctx context.Context, node redis.Cmdable) error {
		for _, pattern := range self.settings.RedisFamilies {
			cursor := uint64(0)
			for {
				keys, next, err := node.Scan(ctx, cursor, pattern, self.settings.RedisScanCount).Result()
				if err != nil {
					return fmt.Errorf("SCAN %s: %w", pattern, err)
				}
				for _, key := range keys {
					// a key's own commands go through client, which routes it to its slot's master
					if err := self.ageKey(ctx, client, key, timeout); err != nil {
						return err
					}
				}
				if next == 0 {
					break
				}
				cursor = next
			}
		}
		return nil
	}
	if clusterClient, ok := client.(*redis.ClusterClient); ok {
		// one goroutine a master: each master's keys are its own
		return clusterClient.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
			return scanNode(ctx, node)
		})
	}
	return scanNode(ctx, client)
}

// Shortens one key's ttl, and a hash's field ttls, by timeout.
func (self *StoreClock) ageKey(ctx context.Context, client server.RedisClient, key string, timeout time.Duration) error {
	ttl, err := client.PTTL(ctx, key).Result()
	if err != nil {
		return fmt.Errorf("PTTL %s: %w", key, err)
	}
	// -1 for a key with no ttl and -2 for one gone, which go-redis reads as those nanoseconds
	if 0 < ttl {
		if remaining := ttl - timeout; remaining <= 0 {
			deleted, err := client.Del(ctx, key).Result()
			if err != nil {
				return fmt.Errorf("DEL %s: %w", key, err)
			}
			if deleted > 0 {
				self.reportTranslation()
			}
			return nil
		} else {
			changed, err := client.PExpire(ctx, key, remaining).Result()
			if err != nil {
				return fmt.Errorf("PEXPIRE %s: %w", key, err)
			}
			if changed {
				self.reportTranslation()
			}
		}
	}
	keyType, err := client.Type(ctx, key).Result()
	if err != nil {
		return fmt.Errorf("TYPE %s: %w", key, err)
	}
	if keyType != "hash" {
		return nil
	}
	fields, err := client.HKeys(ctx, key).Result()
	if err != nil {
		return fmt.Errorf("HKEYS %s: %w", key, err)
	}
	for start := 0; start < len(fields); start += self.settings.RedisFieldCount {
		chunk := fields[start:min(len(fields), start+self.settings.RedisFieldCount)]
		ttls, err := client.HPTTL(ctx, key, chunk...).Result()
		if err != nil {
			return fmt.Errorf("HPTTL %s: %w", key, err)
		}
		for index, fieldTtl := range ttls {
			if fieldTtl <= 0 || len(chunk) <= index {
				continue
			}
			remaining := time.Duration(fieldTtl)*time.Millisecond - timeout
			changed := false
			if remaining <= 0 {
				var count int64
				count, err = client.HDel(ctx, key, chunk[index]).Result()
				changed = count > 0
			} else {
				var results []int64
				results, err = client.HPExpire(ctx, key, remaining, chunk[index]).Result()
				changed = len(results) == 1 && results[0] == 1
			}
			if err != nil {
				return fmt.Errorf("aging field %s of %s: %w", chunk[index], key, err)
			}
			if changed {
				self.reportTranslation()
			}
		}
	}
	return nil
}

// Whether a case may run as asked: a case the catalog flags store_clock runs with the store clock, one it does not
// runs without it, and FS-114's never does (QD-264).
func storeClockCaseErr(testCase *fault.Case, storeClockOn bool) error {
	switch {
	case storeClockOn && slices.Contains(storeClockRefusedRowIds, testCase.Row.Id):
		return fmt.Errorf("%s runs on the store's own clock, never through the store clock, which would hide MinIO's own age behaviour (QD-264)", testCase)
	case testCase.StoreClock && !storeClockOn:
		return fmt.Errorf("%s ages stored state across a clock move, which catalog.yml flags store_clock, so it runs with Settings.StoreClock on (QD-264)", testCase)
	case !testCase.StoreClock && storeClockOn:
		return fmt.Errorf("%s runs with the store clock, which catalog.yml does not flag it store_clock for, so its gate report would not say store clock translated: flag the case (QD-264)", testCase)
	}
	return nil
}

// What the store clock found on net that the run cannot pass with: a read it could not translate, or a ttl it could
// not shorten.
func storeClockProblems(net *sidecartest.Net) []string {
	storeClock := StoreClockOf(net)
	if storeClock == nil {
		return nil
	}
	problems := []string{}
	for _, read := range storeClock.Untranslated() {
		problems = append(problems, "the store clock read an object no write it recorded made, so its age is the store's own: "+read)
	}
	for _, err := range storeClock.Errors() {
		problems = append(problems, fmt.Sprintf("the store clock did not age a ttl: %v", err))
	}
	return problems
}

// The store clock's Blobs: every cluster's reads translated and writes recorded.
type storeClockBlobs struct {
	blobs sidecar.BlobStore
	clock *StoreClock
}

var _ sidecar.BlobStore = (*storeClockBlobs)(nil)

func (self *storeClockBlobs) wrap(cluster sidecar.BlobCluster, err error) (sidecar.BlobCluster, error) {
	if err != nil {
		return nil, err
	}
	return &storeClockCluster{cluster: cluster, clock: self.clock}, nil
}

func (self *storeClockBlobs) Cluster(clusterId string) (sidecar.BlobCluster, error) {
	return self.wrap(self.blobs.Cluster(clusterId))
}

func (self *storeClockBlobs) FirstCluster() (sidecar.BlobCluster, error) {
	return self.wrap(self.blobs.FirstCluster())
}

func (self *storeClockBlobs) SegmentCluster() (sidecar.BlobCluster, error) {
	return self.wrap(self.blobs.SegmentCluster())
}

func (self *storeClockBlobs) MetadataClusterIds() []string {
	return self.blobs.MetadataClusterIds()
}

func (self *storeClockBlobs) NewRepoClusterId() string {
	return self.blobs.NewRepoClusterId()
}

type storeClockCluster struct {
	cluster sidecar.BlobCluster
	clock   *StoreClock
}

var _ sidecar.BlobCluster = (*storeClockCluster)(nil)

func (self *storeClockCluster) ClusterId() string {
	return self.cluster.ClusterId()
}

func (self *storeClockCluster) RequestTimeout() time.Duration {
	return self.cluster.RequestTimeout()
}

func (self *storeClockCluster) SettlePassed() bool {
	return self.cluster.SettlePassed()
}

func (self *storeClockCluster) PutIfNoneMatch(ctx context.Context, key string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	answered := self.clock.put(self.ClusterId(), key)
	newEtag, err := self.cluster.PutIfNoneMatch(ctx, key, body, options)
	answered(newEtag, err)
	return newEtag, err
}

func (self *storeClockCluster) PutIfMatch(ctx context.Context, key string, etag string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	answered := self.clock.put(self.ClusterId(), key)
	newEtag, err := self.cluster.PutIfMatch(ctx, key, etag, body, options)
	answered(newEtag, err)
	return newEtag, err
}

func (self *storeClockCluster) PutStream(ctx context.Context, key string, body io.Reader, byteCount int64, checksumSha256 []byte) (string, error) {
	answered := self.clock.put(self.ClusterId(), key)
	newEtag, err := self.cluster.PutStream(ctx, key, body, byteCount, checksumSha256)
	answered(newEtag, err)
	return newEtag, err
}

func (self *storeClockCluster) Get(ctx context.Context, key string) (*sidecar.BlobObject, error) {
	object, err := self.cluster.Get(ctx, key)
	if err == nil {
		self.clock.translate(self.ClusterId(), &object.BlobInfo)
	}
	return object, err
}

func (self *storeClockCluster) GetRange(ctx context.Context, key string, offset int64, byteCount int64) (*sidecar.BlobObject, error) {
	object, err := self.cluster.GetRange(ctx, key, offset, byteCount)
	if err == nil {
		self.clock.translate(self.ClusterId(), &object.BlobInfo)
	}
	return object, err
}

func (self *storeClockCluster) Head(ctx context.Context, key string) (*sidecar.BlobInfo, error) {
	info, err := self.cluster.Head(ctx, key)
	if err == nil {
		self.clock.translate(self.ClusterId(), info)
	}
	return info, err
}

func (self *storeClockCluster) List(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]*sidecar.BlobInfo, bool, error) {
	objects, more, err := self.cluster.List(ctx, keyPrefix, startAfter, limit)
	if err == nil {
		for _, object := range objects {
			self.clock.translate(self.ClusterId(), object)
		}
	}
	return objects, more, err
}

func (self *storeClockCluster) Delete(ctx context.Context, key string) error {
	answered := self.clock.deleting(self.ClusterId(), key)
	err := self.cluster.Delete(self.clock.unmodified(ctx, self.ClusterId(), key), key)
	answered(err)
	return err
}
