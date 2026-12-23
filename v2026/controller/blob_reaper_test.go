// The upload reaper (blob_reaper.go) against an in-memory object store with a
// fixed clock: it removes exactly the objects under its prefix written before
// the retention, in bounded batches, never a key outside the prefix, and
// exports what each run left. All keys and times are synthetic.
package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server/v2026"
)

// The reaper's clock in these tests.
var blobReapTestNow = time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)

// An in-memory bucket seen through a store with namespace prefix. Its listing
// returns every key of the bucket under the asked prefix in key order, unless
// listEverything makes it return the whole bucket, as a store that ignores
// the prefix would. It records every removal it is asked for and removes
// those keys, but never one in refuse.
type blobReapTestStore struct {
	prefix string

	stateLock      sync.Mutex
	objects        map[string]time.Time
	listEverything bool
	listErr        error
	listErrAfter   int
	listCalls      int
	refuse         map[string]bool
	removeCalls    [][]string
}

func newBlobReapTestStore(prefix string, objects map[string]time.Time) *blobReapTestStore {
	return &blobReapTestStore{prefix: prefix, objects: objects, refuse: map[string]bool{}}
}

func (self *blobReapTestStore) Put(ctx context.Context, key string, localPath string, contentType string) error {
	return errors.New("not used")
}

func (self *blobReapTestStore) PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (bool, error) {
	return false, errors.New("not used")
}

func (self *blobReapTestStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return nil, errors.New("not used")
}

func (self *blobReapTestStore) List(ctx context.Context, keyPrefix string) ([]server.BlobObject, error) {
	return nil, errors.New("not used")
}

func (self *blobReapTestStore) SetLifecycle(ctx context.Context, rules []server.BlobLifecycleRule) error {
	return errors.New("not used")
}

func (self *blobReapTestStore) Bucket() string    { return "uploads" }
func (self *blobReapTestStore) Prefix() string    { return self.prefix }
func (self *blobReapTestStore) Authority() string { return "memory" }

func (self *blobReapTestStore) ListModifiedPage(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]server.BlobObjectModified, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listCalls += 1
	if self.listErr != nil && self.listErrAfter < self.listCalls {
		return nil, false, self.listErr
	}
	keys := []string{}
	for key := range self.objects {
		if (self.listEverything || strings.HasPrefix(key, keyPrefix)) && startAfter < key {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	more := limit < len(keys)
	if more {
		keys = keys[:limit]
	}
	page := []server.BlobObjectModified{}
	for _, key := range keys {
		page = append(page, server.BlobObjectModified{Key: key, Size: 1, LastModified: self.objects[key]})
	}
	return page, more, nil
}

func (self *blobReapTestStore) RemoveObjects(ctx context.Context, keys []string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.removeCalls = append(self.removeCalls, slices.Clone(keys))
	removed := []string{}
	var errs []error
	for _, key := range keys {
		if self.refuse[key] {
			errs = append(errs, fmt.Errorf("remove %q: synthetic refusal", key))
			continue
		}
		delete(self.objects, key)
		removed = append(removed, key)
	}
	return removed, errors.Join(errs...)
}

// Every key the reaper asked to remove, in order.
func (self *blobReapTestStore) requested() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keys := []string{}
	for _, call := range self.removeCalls {
		keys = append(keys, call...)
	}
	return keys
}

func (self *blobReapTestStore) remaining() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keys := []string{}
	for key := range self.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// A time the given duration before the test clock.
func blobReapTestAgo(duration time.Duration) time.Time {
	return blobReapTestNow.Add(-duration)
}

const blobReapTestDay = 24 * time.Hour

// Gives the test its own reaper observations and restores the process's after.
func isolateBlobReapObservations(t *testing.T, now func() time.Time) {
	t.Helper()
	blobReapObservations.stateLock.Lock()
	saved, savedNow := blobReapObservations.observations, blobReapObservations.nowForTest
	blobReapObservations.observations = map[string]*blobReapObservation{}
	blobReapObservations.nowForTest = now
	blobReapObservations.stateLock.Unlock()
	t.Cleanup(func() {
		blobReapObservations.stateLock.Lock()
		blobReapObservations.observations, blobReapObservations.nowForTest = saved, savedNow
		blobReapObservations.stateLock.Unlock()
	})
}

// The collector's gauges by metric name and prefix.
func collectBlobReapGauges(t *testing.T) map[string]map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(blobReapObservations); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	gauges := map[string]map[string]float64{}
	for _, family := range families {
		for _, metric := range family.Metric {
			prefix := ""
			for _, label := range metric.Label {
				if label.GetName() == "prefix" {
					prefix = label.GetValue()
				}
			}
			if gauges[family.GetName()] == nil {
				gauges[family.GetName()] = map[string]float64{}
			}
			gauges[family.GetName()][prefix] = gaugeValue(metric)
		}
	}
	return gauges
}

func gaugeValue(metric *dto.Metric) float64 {
	if metric.Gauge != nil {
		return metric.Gauge.GetValue()
	}
	return -1
}

// Seven days for the feedback logs: an object written before the cutoff is
// removed, one at or after it is kept. The run lists to the end and exports
// the oldest object it left, the retention and the objects left.
func TestReapBlobTargetRemovesOnlyObjectsPastTheirRetention(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	store := newBlobReapTestStore("logs", map[string]time.Time{
		"logs/network_a/feedback_a.zip": blobReapTestAgo(29 * blobReapTestDay),
		"logs/network_b/feedback_b.zip": blobReapTestAgo(7*blobReapTestDay + time.Second),
		"logs/network_c/feedback_c.zip": blobReapTestAgo(7 * blobReapTestDay),
		"logs/network_d/feedback_d.zip": blobReapTestAgo(6*blobReapTestDay + 23*time.Hour),
		"logs/network_e/feedback_e.zip": blobReapTestAgo(time.Hour),
	})
	deletedBefore := testutil.ToFloat64(blobReapDeletedObjectsCounter.WithLabelValues("logs"))
	completeBefore := testutil.ToFloat64(blobReapRunsCounter.WithLabelValues("logs", BlobReapOutcomeComplete))

	result := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, blobReapTestNow, DefaultBlobReapSettings())
	if result.Err != nil || result.Outcome != BlobReapOutcomeComplete || !result.ListedAll {
		t.Fatalf("result = %+v", result)
	}
	if result.Listed != 5 || result.Expired != 2 || result.Removed != 2 || result.Remaining != 3 {
		t.Fatalf("counts = %+v", result)
	}
	requested := store.requested()
	slices.Sort(requested)
	if !slices.Equal(requested, []string{"logs/network_a/feedback_a.zip", "logs/network_b/feedback_b.zip"}) {
		t.Fatalf("removed %q", requested)
	}
	if !result.OldestRemaining.Equal(blobReapTestAgo(7*blobReapTestDay)) || result.OldestRemainingAge(blobReapTestNow) != 7*blobReapTestDay {
		t.Fatalf("oldest left = %s", result.OldestRemaining)
	}
	if delta := testutil.ToFloat64(blobReapDeletedObjectsCounter.WithLabelValues("logs")) - deletedBefore; delta != 2 {
		t.Errorf("deleted counter rose by %v, want 2", delta)
	}
	if delta := testutil.ToFloat64(blobReapRunsCounter.WithLabelValues("logs", BlobReapOutcomeComplete)) - completeBefore; delta != 1 {
		t.Errorf("complete runs rose by %v, want 1", delta)
	}

	observeBlobReap(result, blobReapTestNow, 3*time.Hour)
	gauges := collectBlobReapGauges(t)
	if gauges["urnetwork_blob_reaper_oldest_object_age_seconds"]["logs"] != (7*blobReapTestDay).Seconds() ||
		gauges["urnetwork_blob_reaper_retention_seconds"]["logs"] != FeedbackLogRetention.Seconds() ||
		gauges["urnetwork_blob_reaper_objects"]["logs"] != 3 ||
		gauges["urnetwork_blob_reaper_run_timestamp_seconds"]["logs"] != float64(blobReapTestNow.Unix()) {
		t.Fatalf("gauges = %v", gauges)
	}

	// the next run finds nothing past the retention and leaves the store as it is
	again := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, blobReapTestNow, DefaultBlobReapSettings())
	if again.Removed != 0 || again.Expired != 0 || again.Outcome != BlobReapOutcomeComplete || len(store.remaining()) != 3 {
		t.Fatalf("second run = %+v left %q", again, store.remaining())
	}
}

// The feedback logs and the crash reports share a bucket with every other
// writer's prefix. A store that lists the whole bucket, whatever the prefix,
// still loses only objects under the reaped prefix: never a key under a
// sibling prefix, one that merely starts with the same letters, or the bare
// prefix itself. Each prefix keeps its own retention: a crash report 8 days old
// stays, one 31 days old goes.
func TestReapBlobTargetNeverTouchesAnotherPrefix(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	old := blobReapTestAgo(400 * blobReapTestDay)
	bucket := map[string]time.Time{
		"logs/network_a/feedback_a.zip":       old,
		"logs":                                old,
		"logs/":                               old,
		"logsarchive/network_a/a.zip":         old,
		"logs-old/a.zip":                      old,
		"blob/main/findproviders2/2026/a.gob": old,
		"st/v1/evidence/content/sha256/aa":    old,
		"crash/2026-11-01/ios/" + strings.Repeat("a", 32) + ".json": blobReapTestAgo(31 * blobReapTestDay),
		"crash/2026-12-01/ios/" + strings.Repeat("b", 32) + ".json": blobReapTestAgo(8 * blobReapTestDay),
		"evidence/crash/a.json": old,
	}
	logsStore := newBlobReapTestStore("logs", bucket)
	logsStore.listEverything = true
	logsResult := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: logsStore, Retention: FeedbackLogRetention}, blobReapTestNow, DefaultBlobReapSettings())
	if !slices.Equal(logsStore.requested(), []string{"logs/network_a/feedback_a.zip"}) || logsResult.Removed != 1 || logsResult.Listed != 1 {
		t.Fatalf("logs run removed %q: %+v", logsStore.requested(), logsResult)
	}

	crashStore := newBlobReapTestStore("crash", bucket)
	crashStore.listEverything = true
	crashResult := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "crash", Store: crashStore, Retention: 30 * blobReapTestDay}, blobReapTestNow, DefaultBlobReapSettings())
	if !slices.Equal(crashStore.requested(), []string{"crash/2026-11-01/ios/" + strings.Repeat("a", 32) + ".json"}) || crashResult.Remaining != 1 {
		t.Fatalf("crash run removed %q: %+v", crashStore.requested(), crashResult)
	}
	for _, key := range []string{"logs", "logs/", "logsarchive/network_a/a.zip", "logs-old/a.zip", "blob/main/findproviders2/2026/a.gob", "st/v1/evidence/content/sha256/aa", "evidence/crash/a.json"} {
		if _, ok := bucket[key]; !ok {
			t.Errorf("%s was removed", key)
		}
	}
}

// A target is refused before any request when its store's namespace is not
// its prefix, its prefix is not one the reaper keeps, its store cannot remove,
// or its bounds are out of range.
func TestReapBlobTargetRefusesAMismatchedTarget(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	old := blobReapTestAgo(400 * blobReapTestDay)
	blobStore := newBlobReapTestStore("blob", map[string]time.Time{"blob/main/a": old, "logs/a": old})
	settings := DefaultBlobReapSettings()
	tooLarge := DefaultBlobReapSettings()
	tooLarge.RemoveBatchSize = server.MaximumBlobRemoveObjects + 1
	for _, c := range []struct {
		name     string
		target   *BlobReapTarget
		settings *BlobReapSettings
	}{
		{name: "store namespace blob", target: &BlobReapTarget{Prefix: "logs", Store: blobStore, Retention: FeedbackLogRetention}, settings: settings},
		{name: "unknown prefix", target: &BlobReapTarget{Prefix: "blob", Store: blobStore, Retention: FeedbackLogRetention}, settings: settings},
		{name: "no retention", target: &BlobReapTarget{Prefix: "logs", Store: newBlobReapTestStore("logs", map[string]time.Time{"logs/a": old}), Retention: 0}, settings: settings},
		{name: "batch too large", target: &BlobReapTarget{Prefix: "logs", Store: newBlobReapTestStore("logs", map[string]time.Time{"logs/a": old}), Retention: FeedbackLogRetention}, settings: tooLarge},
		{name: "plain store", target: &BlobReapTarget{Prefix: "logs", Store: server.NewLocalBlobStore(t.TempDir(), "logs"), Retention: FeedbackLogRetention}, settings: settings},
	} {
		result := ReapBlobTarget(context.Background(), c.target, blobReapTestNow, c.settings)
		if result.Err == nil || result.Outcome != BlobReapOutcomeFailed || result.Removed != 0 {
			t.Errorf("%s: %+v", c.name, result)
		}
		if store, ok := c.target.Store.(*blobReapTestStore); ok && (store.listCalls != 0 || len(store.requested()) != 0) {
			t.Errorf("%s: the store was asked %d listings and removals %q", c.name, store.listCalls, store.requested())
		}
	}
	// a refused prefix never becomes a label: the counters hold the fixed
	// prefixes only
	if count := testutil.CollectAndCount(blobReapRunsCounter); count != len(blobReapPrefixes())*len(blobReapOutcomes()) {
		t.Errorf("the runs counter has %d series", count)
	}
	if count := testutil.CollectAndCount(blobReapDeletedObjectsCounter); count != len(blobReapPrefixes()) {
		t.Errorf("the deleted objects counter has %d series", count)
	}
}

// 2,350 expired objects, listed 300 to a page: removal requests name at most
// RemoveBatchSize keys, one run removes at most MaxRemovedObjects, and the
// objects it left, the oldest of the expired ones among them, are counted and
// exported; the next run removes the rest.
func TestReapBlobTargetRemovesInBoundedBatches(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	objects := map[string]time.Time{}
	for i := range 2350 {
		objects[fmt.Sprintf("logs/network_%05d/feedback.zip", i)] = blobReapTestAgo(8*blobReapTestDay + time.Duration(i)*time.Minute)
	}
	for i := range 40 {
		objects[fmt.Sprintf("logs/zz_%02d/feedback.zip", i)] = blobReapTestAgo(time.Duration(i) * time.Hour)
	}
	store := newBlobReapTestStore("logs", objects)
	settings := &BlobReapSettings{ListPageSize: 300, MaxListedObjects: 100000, RemoveBatchSize: 500, MaxRemovedObjects: 2000}

	result := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, blobReapTestNow, settings)
	if result.Err != nil || result.Outcome != BlobReapOutcomeIncomplete || !result.ListedAll {
		t.Fatalf("result = %+v", result)
	}
	if result.Listed != 2390 || result.Expired != 2350 || result.Removed != 2000 || result.Remaining != 390 {
		t.Fatalf("counts = %+v", result)
	}
	store.stateLock.Lock()
	calls := slices.Clone(store.removeCalls)
	store.stateLock.Unlock()
	if len(calls) != 4 {
		t.Fatalf("%d removal requests, want 4", len(calls))
	}
	for i, call := range calls {
		if len(call) != 500 {
			t.Errorf("request %d names %d keys", i, len(call))
		}
	}
	// key order puts network_02000 to network_02349 last; the oldest of them
	// is network_02349
	if !result.OldestRemaining.Equal(blobReapTestAgo(8*blobReapTestDay + 2349*time.Minute)) {
		t.Fatalf("oldest left = %s", result.OldestRemaining)
	}

	next := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, blobReapTestNow, settings)
	if next.Removed != 350 || next.Outcome != BlobReapOutcomeComplete || len(store.remaining()) != 40 {
		t.Fatalf("next run = %+v, %d left", next, len(store.remaining()))
	}

	// a listing bound stops the run where it stands, as incomplete
	bounded := newBlobReapTestStore("logs", map[string]time.Time{
		"logs/a": blobReapTestAgo(9 * blobReapTestDay),
		"logs/b": blobReapTestAgo(9 * blobReapTestDay),
		"logs/c": blobReapTestAgo(9 * blobReapTestDay),
	})
	boundedResult := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: bounded, Retention: FeedbackLogRetention}, blobReapTestNow, &BlobReapSettings{ListPageSize: 2, MaxListedObjects: 2, RemoveBatchSize: 10, MaxRemovedObjects: 10})
	if boundedResult.ListedAll || boundedResult.Listed != 2 || boundedResult.Removed != 2 || boundedResult.Outcome != BlobReapOutcomeIncomplete || !slices.Equal(bounded.remaining(), []string{"logs/c"}) {
		t.Fatalf("bounded run = %+v left %q", boundedResult, bounded.remaining())
	}
}

// An object whose removal was refused stays, and so its age past the
// retention shows in the export, which BlobReaperOverdue reads.
func TestReapBlobTargetExportsWhatARefusedRemovalLeft(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	store := newBlobReapTestStore("crash", map[string]time.Time{
		"crash/2026-10-01/android/" + strings.Repeat("c", 32) + ".json": blobReapTestAgo(69 * blobReapTestDay),
		"crash/2026-11-01/android/" + strings.Repeat("d", 32) + ".json": blobReapTestAgo(38 * blobReapTestDay),
		"crash/2026-12-08/android/" + strings.Repeat("e", 32) + ".json": blobReapTestAgo(blobReapTestDay),
	})
	store.refuse["crash/2026-10-01/android/"+strings.Repeat("c", 32)+".json"] = true

	result := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "crash", Store: store, Retention: 30 * blobReapTestDay}, blobReapTestNow, DefaultBlobReapSettings())
	if result.Err == nil || result.Outcome != BlobReapOutcomeIncomplete || result.Removed != 1 || result.Remaining != 2 {
		t.Fatalf("result = %+v", result)
	}
	observeBlobReap(result, blobReapTestNow, 3*time.Hour)
	gauges := collectBlobReapGauges(t)
	overdue := gauges["urnetwork_blob_reaper_oldest_object_age_seconds"]["crash"] - gauges["urnetwork_blob_reaper_retention_seconds"]["crash"]
	if overdue != (39 * blobReapTestDay).Seconds() {
		t.Fatalf("exported %v seconds past the retention, want 39 days", overdue)
	}
}

// A failed listing is a failed run: what it had gathered is still removed, the
// last export is kept, and the export disappears once it is older than its
// ttl, so a reaper that cannot list goes quiet (BlobReaperStopped).
func TestReapBlobTargetListingFailureKeepsTheLastExport(t *testing.T) {
	clock := blobReapTestNow
	isolateBlobReapObservations(t, func() time.Time { return clock })
	store := newBlobReapTestStore("logs", map[string]time.Time{
		"logs/a": blobReapTestAgo(8 * blobReapTestDay),
		"logs/b": blobReapTestAgo(blobReapTestDay),
		"logs/c": blobReapTestAgo(8 * blobReapTestDay),
	})
	first := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, blobReapTestNow, DefaultBlobReapSettings())
	observeBlobReap(first, blobReapTestNow, 3*time.Hour)
	if first.Outcome != BlobReapOutcomeComplete || first.Removed != 2 {
		t.Fatalf("first run = %+v", first)
	}

	clock = blobReapTestNow.Add(time.Hour)
	store.stateLock.Lock()
	store.objects["logs/d"] = blobReapTestAgo(9 * blobReapTestDay)
	store.objects["logs/e"] = blobReapTestAgo(9 * blobReapTestDay)
	store.listErr = errors.New("synthetic listing failure")
	store.listErrAfter = store.listCalls + 1
	store.stateLock.Unlock()
	settings := &BlobReapSettings{ListPageSize: 2, MaxListedObjects: 100, RemoveBatchSize: 10, MaxRemovedObjects: 10}
	failedBefore := testutil.ToFloat64(blobReapRunsCounter.WithLabelValues("logs", BlobReapOutcomeFailed))
	failed := ReapBlobTarget(context.Background(), &BlobReapTarget{Prefix: "logs", Store: store, Retention: FeedbackLogRetention}, clock, settings)
	observeBlobReap(failed, clock, 3*time.Hour)
	if failed.Err == nil || failed.Outcome != BlobReapOutcomeFailed || failed.ListedAll {
		t.Fatalf("failed run = %+v", failed)
	}
	// the first page (logs/b, logs/d) was gathered: logs/d is removed
	if !slices.Equal(store.remaining(), []string{"logs/b", "logs/e"}) {
		t.Fatalf("left %q", store.remaining())
	}
	if delta := testutil.ToFloat64(blobReapRunsCounter.WithLabelValues("logs", BlobReapOutcomeFailed)) - failedBefore; delta != 1 {
		t.Errorf("failed runs rose by %v", delta)
	}
	gauges := collectBlobReapGauges(t)
	if gauges["urnetwork_blob_reaper_run_timestamp_seconds"]["logs"] != float64(blobReapTestNow.Unix()) || gauges["urnetwork_blob_reaper_objects"]["logs"] != 1 {
		t.Fatalf("the failed run replaced the export: %v", gauges)
	}

	clock = blobReapTestNow.Add(3 * time.Hour)
	if gauges := collectBlobReapGauges(t); len(gauges) != 0 {
		t.Fatalf("an export older than its ttl is still collected: %v", gauges)
	}
}
