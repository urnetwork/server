package controller

// The exchange of a shared read between collector processes, on an in-memory
// store with an explicit clock: every expiry is a step of the test's own.

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// One process's side of an exchange that shares only the store.
func newStatsSharedTestRead[T any](store *statsProviderEgressTestStore) *statsSharedRead[T] {
	shared := newStatsSharedRead[T]("test:v1")
	shared.store = store
	shared.now = store.now
	shared.newToken = func() string {
		return "shared-" + strconv.FormatUint(store.tokens.Add(1), 10)
	}
	return shared
}

// Counts the source reads and returns a different value for each.
func statsSharedTestSource(reads *int64) func(context.Context, time.Time) (int64, error) {
	return func(context.Context, time.Time) (int64, error) {
		*reads += 1
		return 100 * *reads, nil
	}
}

// Four processes ask every minute, as the collectors do. In each period of
// five minutes one of them reads, and all export that value with the read's
// own times, which no hit renews.
func TestStatsSharedReadIsOneReadAPeriodForTheFleet(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	var reads int64
	source := statsSharedTestSource(&reads)
	processes := []*statsSharedRead[int64]{}
	for range 4 {
		processes = append(processes, newStatsSharedTestRead[int64](store))
	}
	start := store.now()
	for minute := range 15 {
		wantReads := int64(minute/5 + 1)
		wantStartedAt := start.Add(time.Duration(minute/5*5) * time.Minute)
		for index, process := range processes {
			snapshot, err := process.get(t.Context(), statsSharedReadFleetScope, source)
			if err != nil {
				t.Fatalf("minute %d, process %d: %v", minute, index, err)
			}
			if snapshot.Value != 100*wantReads || !snapshot.StartedAt.Equal(wantStartedAt) || reads != wantReads {
				t.Fatalf("minute %d, process %d: value %d read at %s after %d reads, want %d at %s after %d",
					minute, index, snapshot.Value, snapshot.StartedAt, reads, 100*wantReads, wantStartedAt, wantReads)
			}
		}
		store.advance(time.Minute)
	}
}

// Values of different scopes are different values: a new epoch is read at once,
// however fresh the finished one's count is.
func TestStatsSharedReadReadsANewScopeAtOnce(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	var reads int64
	shared := newStatsSharedTestRead[int64](store)
	for index, scope := range []string{"1", "1", "2", "2"} {
		snapshot, err := shared.get(t.Context(), scope, statsSharedTestSource(&reads))
		if err != nil {
			t.Fatal(err)
		}
		if want := int64(100 * (index/2 + 1)); snapshot.Value != want {
			t.Fatalf("scope %s: value %d, want %d", scope, snapshot.Value, want)
		}
		if !shared.got(scope) || shared.got("3") {
			t.Fatalf("scope %s is not the last one got", scope)
		}
	}
}

// A holder that stops without publishing delays the next read by its lease.
// Until then the others neither read nor wait, and stand by their last value.
func TestStatsSharedReadOutlivesAStoppedHolder(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	var reads int64
	source := statsSharedTestSource(&reads)
	shared := newStatsSharedTestRead[int64](store)
	if _, err := shared.get(t.Context(), statsSharedReadFleetScope, source); err != nil {
		t.Fatal(err)
	}
	store.advance(shared.settings.ValueTtl)
	store.put(shared.keys(statsSharedReadFleetScope).fill, "stopped", shared.settings.LeaseTtl)

	for range int(shared.settings.LeaseTtl / time.Minute) {
		snapshot, err := shared.get(t.Context(), statsSharedReadFleetScope, source)
		if snapshot != nil || !errors.Is(err, errStatsSharedReadBusy) || reads != 1 {
			t.Fatalf("a process read, or got a value, under another one's lease: %v, %d reads", err, reads)
		}
		if !shared.holds(err) {
			t.Fatal("a process dropped its value within the holder's lease")
		}
		store.advance(time.Minute)
	}
	snapshot, err := shared.get(t.Context(), statsSharedReadFleetScope, source)
	if err != nil || snapshot.Value != 200 || reads != 2 {
		t.Fatalf("the next process did not read after the lease ended: %v, %d reads", err, reads)
	}
}

// A process stands by its last value for HoldTimeout from its read's start,
// and one that never got a value has none to withdraw.
func TestStatsSharedReadHoldsItsLastValueForABoundedTime(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	var reads int64
	shared := newStatsSharedTestRead[int64](store)
	if !shared.holds(errStatsSharedReadBusy) {
		t.Fatal("a process without a value withdraws one")
	}
	if _, err := shared.get(t.Context(), statsSharedReadFleetScope, statsSharedTestSource(&reads)); err != nil {
		t.Fatal(err)
	}
	store.advance(shared.settings.HoldTimeout - time.Millisecond)
	if !shared.holds(errStatsSharedReadBusy) || !shared.holds(errStatsSharedReadUnavailable) {
		t.Fatal("the value was dropped before the hold ended")
	}
	store.advance(time.Millisecond)
	if shared.holds(errStatsSharedReadBusy) || shared.holds(errStatsSharedReadUnavailable) {
		t.Fatal("the value outlived the hold")
	}
}

// A read that fails, by an error or a panic, is told from a missing value and
// unwraps to its cause. Its lease stays as backoff: no other process repeats
// the read until it ends.
func TestStatsSharedReadFailureIsNotRepeatedByTheFleet(t *testing.T) {
	cause := errors.New("controlled source failure")
	for _, source := range []func(context.Context, time.Time) (int64, error){
		func(context.Context, time.Time) (int64, error) { return 0, cause },
		func(context.Context, time.Time) (int64, error) { panic(cause) },
	} {
		store := newStatsProviderEgressTestStore()
		reader, other := newStatsSharedTestRead[int64](store), newStatsSharedTestRead[int64](store)
		snapshot, err := reader.get(t.Context(), statsSharedReadFleetScope, source)
		if snapshot != nil || !isStatsSharedReadError(err) || !errors.Is(err, cause) || reader.holds(err) {
			t.Fatalf("a failed read returned %v", err)
		}
		var reads int64
		snapshot, err = other.get(t.Context(), statsSharedReadFleetScope, statsSharedTestSource(&reads))
		if snapshot != nil || !errors.Is(err, errStatsSharedReadBusy) || isStatsSharedReadError(err) || reads != 0 {
			t.Fatalf("another process repeated the failed read: %v, %d reads", err, reads)
		}
		store.advance(other.settings.LeaseTtl)
		if snapshot, err = other.get(t.Context(), statsSharedReadFleetScope, statsSharedTestSource(&reads)); err != nil || snapshot.Value != 100 {
			t.Fatalf("no read followed the failed one's lease: %v", err)
		}
	}
}

// A read that outlives FillTimeout publishes nothing.
func TestStatsSharedReadRefusesALateRead(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	shared := newStatsSharedTestRead[int64](store)
	_, err := shared.get(t.Context(), statsSharedReadFleetScope, func(context.Context, time.Time) (int64, error) {
		store.advance(shared.settings.FillTimeout + time.Millisecond)
		return 1, nil
	})
	if !isStatsSharedReadError(err) || store.publications != 0 {
		t.Fatalf("a late read was published: %v", err)
	}
}

// Without an answer from Redis no process reads the database, or each would.
func TestStatsSharedReadWithoutRedisReadsNothing(t *testing.T) {
	fault := errors.New("controlled transport failure")
	for _, breakStore := range []func(*statsProviderEgressTestStore){
		func(store *statsProviderEgressTestStore) { store.getErr = fault },
		func(store *statsProviderEgressTestStore) { store.acquireErr = fault },
	} {
		store := newStatsProviderEgressTestStore()
		breakStore(store)
		var reads int64
		shared := newStatsSharedTestRead[int64](store)
		if _, err := shared.get(t.Context(), statsSharedReadFleetScope, statsSharedTestSource(&reads)); !errors.Is(err, errStatsSharedReadUnavailable) || reads != 0 {
			t.Fatalf("err=%v after %d reads", err, reads)
		}
	}
}

// Lost replies: a lease that carries this process's token is its own, and a
// publication that arrived is the fleet's value.
func TestStatsSharedReadRecoversLostReplies(t *testing.T) {
	fault := errors.New("controlled transport failure")
	for _, loseReply := range []func(*statsProviderEgressTestStore){
		func(store *statsProviderEgressTestStore) { store.acquireErr, store.acquireApplied = fault, true },
		func(store *statsProviderEgressTestStore) { store.publishErr, store.publishApplied = fault, true },
	} {
		store := newStatsProviderEgressTestStore()
		loseReply(store)
		var reads int64
		shared := newStatsSharedTestRead[int64](store)
		snapshot, err := shared.get(t.Context(), statsSharedReadFleetScope, statsSharedTestSource(&reads))
		if err != nil || snapshot.Value != 100 || reads != 1 {
			t.Fatalf("err=%v after %d reads", err, reads)
		}
	}
}

// A holder whose lease passed to another process publishes nothing, and takes
// the other's value if there is one.
func TestStatsSharedReadLateHolderPublishesNothing(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	shared := newStatsSharedTestRead[int64](store)
	keys := shared.keys(statsSharedReadFleetScope)
	_, err := shared.get(t.Context(), statsSharedReadFleetScope, func(context.Context, time.Time) (int64, error) {
		store.put(keys.fill, "replacement", shared.settings.LeaseTtl)
		return 1, nil
	})
	if !errors.Is(err, errStatsSharedReadUnavailable) {
		t.Fatalf("a replaced holder returned %v", err)
	}
	if _, exists, _ := store.get(t.Context(), keys.value); exists {
		t.Fatal("a replaced holder published")
	}
	if owner, exists, _ := store.get(t.Context(), keys.fill); !exists || owner != "replacement" {
		t.Fatal("a replaced holder ended its successor's lease")
	}
}

// Every shared result reaches another process as the reader got it. The two
// censuses carry the database's own snapshot time, to the microsecond.
func TestStatsSharedReadValuesReachOtherProcessesUnchanged(t *testing.T) {
	observedAt := time.Date(2026, 12, 22, 19, 4, 5, 678_901_000, time.UTC)

	versions := statsDeviceVersions{
		Counts: []model.DeviceVersionCount{
			{Population: "client", Version: `1.2.3 <test> & "quoted"`, Count: 7},
			{Population: "provider", Version: "unknown", Count: 0},
		},
		ObservedAt: observedAt,
	}
	testStatsSharedExchange(t, versions)

	stats := &model.ProviderCapabilityStats{
		Pairs:        map[[2]string]int64{},
		Ages:         map[string]int64{},
		KeyExchanges: map[string]int64{"synthetic-group": 3, model.ProviderCapabilityKeyExchangeOther: 1},
		ObservedAt:   observedAt,
	}
	for index, pair := range model.ProviderCapabilityPairs {
		stats.Pairs[pair] = int64(index)
	}
	for index, age := range model.ProviderCapabilityAges {
		stats.Ages[age] = int64(index)
	}
	if shared := testStatsSharedExchange(t, newStatsProviderCapabilities(stats)).stats(); !reflect.DeepEqual(shared, stats) {
		t.Fatalf("the census arrived as %+v, want %+v", shared, stats)
	}

	testStatsSharedExchange(t, []model.ProviderCountryCount{
		{CountryCode: "AU", Country: "Australia", Count: 6, RegionCount: 2, CityCount: 3, Ipv4Count: 1, Ipv6Count: 2, DualstackCount: 3},
		{CountryCode: "CI", Country: "Côte d'Ivoire", Count: 1, RegionCount: 1, CityCount: 1, Ipv4Count: 1},
	})
	testStatsSharedExchange(t, []model.ProviderCountryCount{})
	testStatsSharedExchange(t, int64(0))
}

// The value as a second process gets it from the first one's read.
func testStatsSharedExchange[T any](t *testing.T, value T) T {
	t.Helper()
	store := newStatsProviderEgressTestStore()
	if _, err := newStatsSharedTestRead[T](store).get(t.Context(), statsSharedReadFleetScope, func(context.Context, time.Time) (T, error) {
		return value, nil
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := newStatsSharedTestRead[T](store).get(t.Context(), statsSharedReadFleetScope, func(context.Context, time.Time) (T, error) {
		t.Fatal("the second process read the source")
		return value, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot.Value, value) {
		t.Fatalf("%+v arrived as %+v", value, snapshot.Value)
	}
	return snapshot.Value
}

// While another process reads, the version gauges keep the last distribution;
// once it is older than the hold they are withdrawn, as after a failed read.
func TestStatsDeviceVersionsKeepTheLastValueUnderAnotherLease(t *testing.T) {
	store := newStatsProviderEgressTestStore()
	restore := statsDeviceVersionsRead
	defer func() { statsDeviceVersionsRead = restore }()
	statsDeviceVersionsRead = newStatsSharedTestRead[statsDeviceVersions](store)

	observedAt := store.now()
	keys := statsDeviceVersionsRead.keys(statsSharedReadFleetScope)
	wire, err := statsDeviceVersionsRead.encode(&statsSharedSnapshot[statsDeviceVersions]{
		Value: statsDeviceVersions{
			Counts:     []model.DeviceVersionCount{{Population: "client", Version: "1.2.3", Count: 7}},
			ObservedAt: observedAt,
		},
		StartedAt:   observedAt,
		CompletedAt: observedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	store.put(keys.value, wire, statsDeviceVersionsRead.settings.ValueTtl)
	statsRefreshDeviceVersions(t.Context())
	if value := testStatsGaugeValue(t, statsDeviceVersionsObservedGauge); value != float64(observedAt.Unix()) {
		t.Fatalf("observed at %f, want the read's %d", value, observedAt.Unix())
	}

	store.advance(statsDeviceVersionsRead.settings.ValueTtl)
	store.put(keys.fill, "another", time.Hour)
	statsRefreshDeviceVersions(t.Context())
	if value := testStatsGaugeValue(t, statsDeviceVersionsObservedGauge); value != float64(observedAt.Unix()) || len(statsDeviceVersionsGauge.current) != 1 {
		t.Fatalf("the last distribution was dropped while another process reads: observed at %f", value)
	}

	store.advance(statsDeviceVersionsRead.settings.HoldTimeout)
	statsRefreshDeviceVersions(t.Context())
	if !testStatsGaugeAbsent(statsDeviceVersionsObservedGauge) || len(statsDeviceVersionsGauge.current) != 0 {
		t.Fatal("the last distribution outlived the hold")
	}
}
