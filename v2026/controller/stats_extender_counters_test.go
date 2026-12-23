package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The per-extender counters (stats_extender_counters.go): each closed hour is
// added once, by one process of the fleet, from a sample at zero, and the series
// that name extenders are bounded for the life of a process. Pure: the lease
// store is a fake on an injected clock.

// A counter that is in no registry, with the same series rules.
func newTestStatsCounterVec(name string, labelNames ...string) *statsCounterVec {
	counter := newStatsCounterVec(name, "A test counter", labelNames...)
	counter.registered.Do(func() {})
	return counter
}

// The series of counters, by their metric name and label values.
func testStatsCounterSeries(t testing.TB, counters ...*statsCounterVec) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	for _, counter := range counters {
		registry.MustRegister(counter.counter)
	}
	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, metricFamily := range metricFamilies {
		for _, metric := range metricFamily.GetMetric() {
			key := metricFamily.GetName()
			for _, label := range metric.GetLabel() {
				key += " " + label.GetValue()
			}
			series[key] = metric.GetCounter().GetValue()
		}
	}
	return series
}

// One taskworker process of a test fleet: its source, over a counter with a
// second label, as the pings counter has.
type testExtenderProcess struct {
	source  *statsExtenderSource
	counter *statsCounterVec
	reads   []time.Time
}

// What each extender counts in each hour, in two parts.
type testExtenderHours func(hour time.Time) map[string]float64

func newTestExtenderProcess(store statsProviderEgressCacheStore, hours testExtenderHours, name string) *testExtenderProcess {
	process := &testExtenderProcess{counter: newTestStatsCounterVec("test_extender_total", "extender_id", "kind")}
	process.source = newStatsExtenderSource("test", func(ctx context.Context, hour time.Time) []statsExtenderCount {
		process.reads = append(process.reads, hour)
		counts := []statsExtenderCount{}
		extenderValues := hours(hour)
		for _, extenderId := range slices.Sorted(maps.Keys(extenderValues)) {
			for _, kind := range []string{"a", "b"} {
				counts = append(counts, statsExtenderCount{
					counter:          process.counter,
					extenderId:       extenderId,
					otherLabelValues: []string{kind},
					value:            extenderValues[extenderId] / 2,
				})
			}
		}
		return counts
	}, process.counter)
	process.source.store = store
	tokens := 0
	process.source.newToken = func() string {
		tokens += 1
		return name + "-" + strconv.Itoa(tokens)
	}
	return process
}

// The total a process holds for an extender, and whether it has series.
func (self *testExtenderProcess) total(t testing.TB, extenderId string) (float64, bool) {
	t.Helper()
	series := testStatsCounterSeries(t, self.counter)
	a, aOk := series["urnetwork_stats_test_extender_total "+extenderId+" a"]
	b, bOk := series["urnetwork_stats_test_extender_total "+extenderId+" b"]
	return a + b, aOk && bOk
}

// The refresh of a process at the store's clock.
func (self *testExtenderProcess) refresh(t testing.TB, store *statsProviderEgressTestStore) {
	t.Helper()
	self.source.refresh(t.Context(), store.now())
}

// A store whose clock is ten minutes into the hour that begins at hour.
func newTestExtenderStore(hour time.Time) *statsProviderEgressTestStore {
	store := newStatsProviderEgressTestStore()
	store.clock = hour.Add(10 * time.Minute)
	return store
}

var testExtenderHour = time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

// Five processes tick through the close of an hour. One reads it and adds it;
// the others read nothing and hold nothing of it, and take up from the next
// hour, which again one process adds. Until 2026-12-03 each of ten taskworkers
// read and exported every hour, and a panel that sums over them read ten times
// the count.
func TestStatsExtenderHourIsAddedByOneProcess(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(hour time.Time) map[string]float64 { return map[string]float64{"x": 10, "y": 4} }
	processes := []*testExtenderProcess{}
	for i := range 5 {
		processes = append(processes, newTestExtenderProcess(store, hours, fmt.Sprintf("p%d", i)))
	}
	for range 2*60 + 5 {
		for _, process := range processes {
			process.refresh(t, store)
		}
		store.advance(time.Minute)
	}
	// hours 14 and 15 closed
	reads := []time.Time{}
	var xTotal float64
	for _, process := range processes {
		reads = append(reads, process.reads...)
		total, _ := process.total(t, "x")
		xTotal += total
		if want := testExtenderHour.Add(time.Hour); !process.source.hour.Equal(want) {
			t.Errorf("a process is at hour %s, want %s", process.source.hour, want)
		}
	}
	slices.SortFunc(reads, func(a time.Time, b time.Time) int { return a.Compare(b) })
	if !slices.EqualFunc(reads, []time.Time{testExtenderHour, testExtenderHour.Add(time.Hour)}, func(a time.Time, b time.Time) bool { return a.Equal(b) }) {
		t.Errorf("the fleet read hours %v, want each of two once", reads)
	}
	connect.AssertEqual(t, xTotal, float64(20))
}

// An hour's series are exported at zero first and the hour is added to them
// once a few pushes have taken the zero. Until 2026-12-03 a series appeared at
// its first count, which increase() cannot see.
func TestStatsExtenderSeriesStartAtZero(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
	process.refresh(t, store)
	store.clock = testExtenderHour.Add(time.Hour + defaultStatsExtenderCounterSettings().HourSettleTimeout)
	process.refresh(t, store)
	if total, exported := process.total(t, "x"); !exported || total != 0 {
		t.Fatalf("an hour just read exports x = %v, %t, want a zero", total, exported)
	}
	// not before the baseline was pushed
	store.advance(process.source.settings.BaselineTimeout - time.Second)
	process.refresh(t, store)
	if total, _ := process.total(t, "x"); total != 0 {
		t.Fatalf("the hour was added after %s", process.source.settings.BaselineTimeout-time.Second)
	}
	store.advance(time.Second)
	process.refresh(t, store)
	if total, _ := process.total(t, "x"); total != 10 {
		t.Fatalf("x = %v, want 10", total)
	}
	// three pushes fit the wait
	if pushes := process.source.settings.BaselineTimeout / server.DefaultStatsPushSettings().PushInterval; pushes < 3 {
		t.Errorf("%d pushes take the baseline, want 3", pushes)
	}
}

// What the store of a fleet's pushes has of one counter: the samples of each
// process's series, read as increase() reads them, without its extrapolation
// to a window's ends. A value under the one before it is a reset, which
// increase() counts from zero, and a series' first sample counts nothing.
type testPushedSeries struct {
	seriesValues    map[string]float64
	seriesIncreases map[string]float64
}

func newTestPushedSeries() *testPushedSeries {
	return &testPushedSeries{seriesValues: map[string]float64{}, seriesIncreases: map[string]float64{}}
}

func (self *testPushedSeries) push(instance string, series map[string]float64) {
	for name, value := range series {
		key := instance + " " + name
		previous, ok := self.seriesValues[key]
		if ok {
			if value < previous {
				self.seriesIncreases[key] += value
			} else {
				self.seriesIncreases[key] += value - previous
			}
		}
		self.seriesValues[key] = value
	}
}

// The increase of an extender over every process and kind, as the panels sum
// it.
func (self *testPushedSeries) increase(extenderId string) float64 {
	var total float64
	for key, increase := range self.seriesIncreases {
		var instance, name, seriesExtenderId, kind string
		fmt.Sscan(key, &instance, &name, &seriesExtenderId, &kind)
		if seriesExtenderId == extenderId {
			total += increase
		}
	}
	return total
}

// A day of a fleet of four, pushed every 15 seconds, with processes restarting:
// for every extender, the panels' sum over processes of the increase is exactly
// what its hours count, whether it is counted every hour, in one hour, or again
// after its series were dropped, and whichever process counts an hour.
func TestStatsExtenderIncreaseIsWhatTheHoursCount(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	first := testExtenderHour
	hours := func(hour time.Time) map[string]float64 {
		index := int(hour.Sub(first) / time.Hour)
		extenderValues := map[string]float64{
			"busy": float64(100 + index),
			// one hour each, ever
			fmt.Sprintf("once-%02d", index): 6,
		}
		// often idle for longer than the window
		if index%5 == 0 {
			extenderValues["returning"] = float64(2 * (1 + index))
		}
		return extenderValues
	}
	pushed := newTestPushedSeries()
	type instance struct {
		name    string
		process *testExtenderProcess
	}
	instances := []*instance{}
	started := 0
	start := func() *instance {
		started += 1
		name := fmt.Sprintf("i%d", started)
		return &instance{name: name, process: newTestExtenderProcess(store, hours, name)}
	}
	for range 4 {
		instances = append(instances, start())
	}
	const hourCount = 24
	for minute := range hourCount*60 + 10 {
		// one process restarts at twenty past each hour, between two counts
		if minute%60 == 10 && 0 < minute {
			instances[(minute/60)%len(instances)] = start()
		}
		// the fleet ticks in turn, so each process is first to some hour
		for i := range instances {
			current := instances[(i+minute/60)%len(instances)]
			current.process.refresh(t, store)
		}
		for range 4 {
			for _, current := range instances {
				pushed.push(current.name, testStatsCounterSeries(t, current.process.counter))
			}
			store.advance(15 * time.Second)
		}
	}
	wants := map[string]float64{}
	for index := range hourCount {
		for extenderId, value := range hours(first.Add(time.Duration(index) * time.Hour)) {
			wants[extenderId] += value
		}
	}
	for _, extenderId := range slices.Sorted(maps.Keys(wants)) {
		if increase := pushed.increase(extenderId); increase != wants[extenderId] {
			t.Errorf("%s: the panels read %v, its hours count %v", extenderId, increase, wants[extenderId])
		}
	}
}

// An extender's series stay for the window after the hour that counted it and
// no longer, and an extender counted in every hour keeps its series throughout.
func TestStatsExtenderSeriesAreDroppedAfterTheWindow(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(hour time.Time) map[string]float64 {
		extenderValues := map[string]float64{"every-hour": 2}
		if hour.Equal(testExtenderHour) {
			extenderValues["once"] = 2
		}
		return extenderValues
	}
	process := newTestExtenderProcess(store, hours, "p")
	window := process.source.settings.ActivityWindow
	if window <= time.Hour || 2*time.Hour <= window {
		t.Fatalf("a window of %s does not hold an hour and no two", window)
	}
	process.refresh(t, store)
	addedTime := time.Time{}
	for store.now().Before(testExtenderHour.Add(5 * time.Hour)) {
		store.advance(time.Minute)
		process.refresh(t, store)
		onceTotal, onceExported := process.total(t, "once")
		if addedTime.IsZero() && onceTotal == 2 {
			addedTime = store.now()
		}
		if !addedTime.IsZero() {
			if want := store.now().Sub(addedTime) < window; onceExported != want {
				t.Fatalf("%s after it was counted, once has series: %t", store.now().Sub(addedTime), onceExported)
			}
			if _, exported := process.total(t, "every-hour"); !exported {
				t.Fatalf("at %s an extender of every hour has no series", store.now())
			}
		}
	}
	// the hours of 14 to 17
	if total, _ := process.total(t, "every-hour"); total != 8 {
		t.Errorf("every-hour = %v, want 8: its series was dropped", total)
	}
}

// Over the cap, the extenders that count the most of an hour have their own
// series, the others are added up under other, and the sum is whole.
func TestStatsExtenderOverTheCapCountAsOther(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(time.Time) map[string]float64 {
		extenderValues := map[string]float64{}
		for i := range 10 {
			extenderValues[fmt.Sprintf("e%d", i)] = float64(2 * (1 + i))
		}
		return extenderValues
	}
	process := newTestExtenderProcess(store, hours, "p")
	process.source.settings.MaxExtenders = 4
	process.refresh(t, store)
	store.advance(time.Hour)
	process.refresh(t, store)
	store.advance(time.Minute)
	process.refresh(t, store)

	var sum float64
	for _, value := range testStatsCounterSeries(t, process.counter) {
		sum += value
	}
	connect.AssertEqual(t, sum, float64(110))
	for extenderId, want := range map[string]float64{"e9": 20, "e8": 18, "e7": 16, "e6": 14, statsExtenderOther: 42} {
		if total, exported := process.total(t, extenderId); !exported || total != want {
			t.Errorf("%s = %v, %t, want %v", extenderId, total, exported, want)
		}
	}
	if _, exported := process.total(t, "e5"); exported {
		t.Error("an extender over the cap has its own series")
	}
}

// An hour's extenders take the place of those counted longest ago, so a process
// never has more than the cap, whatever hours it counts.
func TestStatsExtenderNewHourTakesTheOldestPlaces(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(hour time.Time) map[string]float64 {
		index := int(hour.Sub(testExtenderHour) / time.Hour)
		extenderValues := map[string]float64{"kept": 100}
		for i := range 5 {
			extenderValues[fmt.Sprintf("h%d-%d", index, i)] = 2
		}
		return extenderValues
	}
	process := newTestExtenderProcess(store, hours, "p")
	process.source.settings.MaxExtenders = 8
	process.refresh(t, store)
	for range 6 * 60 {
		store.advance(time.Minute)
		process.refresh(t, store)
		extenderIds := map[string]bool{}
		for _, series := range process.counter.extenderIdSeries {
			for _, labelValues := range series {
				extenderIds[labelValues[0]] = true
			}
		}
		if 8 < len(extenderIds) {
			t.Fatalf("at %s the process names %d extenders, want at most 8", store.now(), len(extenderIds))
		}
	}
	if total, _ := process.total(t, "kept"); total != 600 {
		t.Errorf("kept = %v, want its six hours", total)
	}
}

// A process that took an hour and stopped leaves it to the others once its lease
// lapses. When it runs again it adds nothing: the hour is marked by the other.
func TestStatsExtenderHourOfAStoppedProcessIsAddedByAnother(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }
	stopped := newTestExtenderProcess(store, hours, "stopped")
	other := newTestExtenderProcess(store, hours, "other")
	stopped.refresh(t, store)
	other.refresh(t, store)
	store.advance(time.Hour)
	stopped.refresh(t, store)
	if stopped.source.pending == nil {
		t.Fatal("the process did not take the hour")
	}
	leaseTimeout := stopped.source.settings.LeaseTimeout
	for range int(leaseTimeout/time.Minute) - 1 {
		store.advance(time.Minute)
		other.refresh(t, store)
	}
	if len(other.reads) != 0 {
		t.Fatal("an hour under another process's lease was read")
	}
	for range 5 {
		store.advance(time.Minute)
		other.refresh(t, store)
	}
	if total, _ := other.total(t, "x"); total != 10 {
		t.Fatalf("the other process has x = %v, want 10", total)
	}
	for range 5 {
		store.advance(time.Minute)
		stopped.refresh(t, store)
	}
	if total, _ := stopped.total(t, "x"); total != 0 {
		t.Errorf("the stopped process added the hour again: x = %v", total)
	}
	if !stopped.source.hour.Equal(testExtenderHour) || stopped.source.pending != nil {
		t.Errorf("the stopped process is at %s, pending %v", stopped.source.hour, stopped.source.pending)
	}
}

// A process whose lease lapsed before any other took the hour takes it again,
// and adds it once.
func TestStatsExtenderLapsedLeaseIsTakenAgain(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
	process.refresh(t, store)
	store.advance(time.Hour)
	process.refresh(t, store)
	store.advance(process.source.settings.LeaseTimeout)
	process.refresh(t, store)
	if len(process.reads) != 2 {
		t.Fatalf("%d reads, want the hour read again", len(process.reads))
	}
	store.advance(time.Minute)
	process.refresh(t, store)
	if total, _ := process.total(t, "x"); total != 10 {
		t.Errorf("x = %v, want 10", total)
	}
}

// Whatever redis answers when the hour is marked, it is added once: a lost
// reply of a mark that was stored, one of a mark that was not, and redis away
// for a while.
func TestStatsExtenderMarkIsAddedOnceThroughLostReplies(t *testing.T) {
	for _, stored := range []bool{true, false} {
		store := newTestExtenderStore(testExtenderHour)
		process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
		other := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "other")
		process.refresh(t, store)
		other.refresh(t, store)
		store.advance(time.Hour)
		process.refresh(t, store)

		// nothing answers: nothing is added
		store.publishErr, store.publishApplied, store.getErr = errors.New("away"), false, errors.New("away")
		store.advance(time.Minute)
		process.refresh(t, store)
		other.refresh(t, store)
		if total, _ := process.total(t, "x"); total != 0 {
			t.Fatalf("stored %t: an unmarked hour was added", stored)
		}
		// the reply of the mark is lost
		store.publishApplied, store.getErr = stored, nil
		store.advance(time.Minute)
		process.refresh(t, store)
		other.refresh(t, store)
		if total, _ := process.total(t, "x"); (total == 10) != stored {
			t.Fatalf("stored %t: x = %v", stored, total)
		}
		store.publishErr = nil
		for range 3 {
			store.advance(time.Minute)
			process.refresh(t, store)
			other.refresh(t, store)
		}
		processTotal, _ := process.total(t, "x")
		otherTotal, _ := other.total(t, "x")
		if processTotal != 10 || otherTotal != 0 {
			t.Errorf("stored %t: the fleet added x %v and %v times 10", stored, processTotal/10, otherTotal/10)
		}
	}
}

// A lost reply of the lease is settled by who holds it.
func TestStatsExtenderLeaseLostReply(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
	process.refresh(t, store)
	store.advance(time.Hour)
	store.acquireErr, store.acquireApplied = errors.New("lost"), true
	process.refresh(t, store)
	if process.source.pending == nil {
		t.Fatal("a lease that was stored is not used")
	}
	// one that was not stored is no lease
	store = newTestExtenderStore(testExtenderHour)
	process = newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
	process.refresh(t, store)
	store.advance(time.Hour)
	store.acquireErr = errors.New("lost")
	process.refresh(t, store)
	if process.source.pending != nil || len(process.reads) != 0 {
		t.Fatal("an hour was read without its lease")
	}
}

// A read that fails gives the hour back at once, and another process reads it
// at its next tick.
func TestStatsExtenderFailedReadGivesTheHourBack(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	hours := func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }
	failing := newTestExtenderProcess(store, func(time.Time) map[string]float64 { panic("controlled read failure") }, "failing")
	other := newTestExtenderProcess(store, hours, "other")
	failing.refresh(t, store)
	other.refresh(t, store)
	store.advance(time.Hour)
	server.HandleError(func() { failing.refresh(t, store) })
	if failing.source.pending != nil || len(failing.reads) != 1 {
		t.Fatalf("the failed read: pending %v after %d reads", failing.source.pending, len(failing.reads))
	}
	other.refresh(t, store)
	store.advance(time.Minute)
	other.refresh(t, store)
	if total, _ := other.total(t, "x"); total != 10 {
		t.Errorf("x = %v, want 10 from the other process", total)
	}
	// the failing process takes up behind it
	server.HandleError(func() { failing.refresh(t, store) })
	if !failing.source.hour.Equal(testExtenderHour) || len(failing.reads) != 1 {
		t.Errorf("the failing process is at %s after %d reads", failing.source.hour, len(failing.reads))
	}
}

// A process starts at the newest closed hour without adding it, and a process
// that could not reach redis for hours adds each of them once, oldest first.
func TestStatsExtenderHoursAreCaughtUpOnceAndNotBackfilled(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return map[string]float64{"x": 10} }, "p")
	process.refresh(t, store)
	if len(process.reads) != 0 || !process.source.hour.Equal(testExtenderHour.Add(-time.Hour)) {
		t.Fatalf("a new process is at %s after %d reads", process.source.hour, len(process.reads))
	}
	store.getErr = errors.New("away")
	for range 3 * 60 {
		store.advance(time.Minute)
		process.refresh(t, store)
	}
	if len(process.reads) != 0 {
		t.Fatal("an hour was read with redis away")
	}
	store.getErr = nil
	for range 10 {
		store.advance(time.Minute)
		process.refresh(t, store)
	}
	if !slices.IsSortedFunc(process.reads, func(a time.Time, b time.Time) int { return a.Compare(b) }) || len(process.reads) != 3 {
		t.Errorf("the hours read are %v, want three in order", process.reads)
	}
	if total, _ := process.total(t, "x"); total != 30 {
		t.Errorf("x = %v, want 30", total)
	}
}

// A tick with no new hour asks redis nothing.
func TestStatsExtenderTickWithoutAnHourReadsNothing(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	gets := 0
	store.afterGet = func() { gets += 1 }
	process := newTestExtenderProcess(store, func(time.Time) map[string]float64 { return nil }, "p")
	for range 45 {
		process.refresh(t, store)
		store.advance(time.Minute)
	}
	if gets != 0 || store.acquisitions != 0 || len(process.reads) != 0 {
		t.Errorf("%d gets, %d leases and %d reads between two hours", gets, store.acquisitions, len(process.reads))
	}
}

// The production sources: the keys of an hour share a slot and no two hours or
// sources share keys, and an hour is remembered longer than a process looks
// back.
func TestStatsExtenderSourcesAreTheContractsAndThePings(t *testing.T) {
	names := []string{}
	keys := map[string]bool{}
	for _, source := range statsExtenderSources {
		names = append(names, source.name)
		for index := range 48 {
			hourKeys := source.hourKeys(testExtenderHour.Add(time.Duration(index) * time.Hour))
			keys[hourKeys.value] = true
			keys[hourKeys.fill] = true
		}
		if source.settings.AddedTimeout <= defaultStatsExtenderCounterSettings().MaxCatchup+time.Hour {
			t.Errorf("%s forgets an added hour after %s, within the catch-up of %s", source.name, source.settings.AddedTimeout, defaultStatsExtenderCounterSettings().MaxCatchup)
		}
		if source.settings.LeaseTimeout <= source.settings.BaselineTimeout+source.settings.ReadTimeout+statsCollectorInterval {
			t.Errorf("%s holds an hour for %s, under a read and two ticks", source.name, source.settings.LeaseTimeout)
		}
	}
	if !slices.Equal(names, []string{"contracts", "pings"}) || len(keys) != 2*2*48 {
		t.Errorf("sources %v have %d keys", names, len(keys))
	}
	counters := []*statsCounterVec{}
	for _, source := range statsExtenderSources {
		counters = append(counters, source.counters...)
	}
	for _, count := range append(
		statsExtenderContractCounts([]model.ExtenderHourContractCount{{ExtenderId: server.NewId(), Contracts: 1}}),
		statsExtenderPingCounts([]model.ExtenderHourPingCount{{ExtenderId: server.NewId(), Pings: 1, EvidenceKnown: true}})...,
	) {
		if !slices.Contains(counters, count.counter) {
			t.Error("a counter no source drops")
		}
	}
}

// The families of a taskworker's registry beside the per-extender counters on
// 2026-12-03: 860 families of 8,981 series, 643 kB of its push.
func testTaskworkerBaseFamilies() []*dto.MetricFamily {
	const familyCount = 860
	const seriesCount = 8981
	metricFamilies := []*dto.MetricFamily{}
	for index := range familyCount {
		metricFamily := &dto.MetricFamily{
			Name: proto.String(fmt.Sprintf("urnetwork_synthetic_taskworker_family_%03d_total", index)),
			Help: proto.String("A synthetic family of a taskworker registry, with help text of the usual length for one of its metrics"),
			Type: dto.MetricType_COUNTER.Enum(),
		}
		for series := index; series < seriesCount; series += familyCount {
			metricFamily.Metric = append(metricFamily.Metric, &dto.Metric{
				Label: []*dto.LabelPair{
					{Name: proto.String("outcome"), Value: proto.String(fmt.Sprintf("outcome-%02d", series%37))},
					{Name: proto.String("class"), Value: proto.String(fmt.Sprintf("class-%04d", series))},
				},
				Counter: &dto.Counter{Value: proto.Float64(float64(series))},
			})
		}
		metricFamilies = append(metricFamilies, metricFamily)
	}
	return metricFamilies
}

// The size of families as the services push them, and their series.
func testPushSize(t testing.TB, metricFamilies []*dto.MetricFamily) (byteCount int, seriesCount int) {
	t.Helper()
	var body bytes.Buffer
	encoder := expfmt.NewEncoder(&body, expfmt.NewFormat(expfmt.TypeProtoDelim))
	for _, metricFamily := range metricFamilies {
		if err := encoder.Encode(metricFamily); err != nil {
			t.Fatal(err)
		}
		seriesCount += len(metricFamily.GetMetric())
	}
	return body.Len(), seriesCount
}

// A taskworker that runs for three days and counts every hour itself, through
// the extenders' turnover of 2026-12-02 (2,600 an hour, 13,000 a day) and an
// hour of 9,000 in each day: after every hour its registry's push is under half
// of the front's limit, and under the 4 MiB a front from before 2026-12-03
// admits. Its per-extender series are the hour's, never the days'. Until
// 2026-12-03 they were never dropped: 8,981 other series and 40,466 of these
// passed 4 MiB in 22 hours.
func TestStatsExtenderRegistryStaysUnderHalfOfTheFrontsLimit(t *testing.T) {
	store := newTestExtenderStore(testExtenderHour)
	const hourCount = 3 * 24

	contracts := newTestStatsCounterVec("extender_contracts_total", "extender_id")
	pings := newTestStatsCounterVec("extender_pings_total", "extender_id", "pinger_kind")
	rejections := newTestStatsCounterVec("extender_ping_rejections_total", "extender_id")
	evidenceRejections := newTestStatsCounterVec("extender_ping_evidence_rejections_total", "extender_id")
	evidencePings := newTestStatsCounterVec("extender_ping_evidence_pings_total", "extender_id")
	counters := []*statsCounterVec{contracts, pings, rejections, evidenceRejections, evidencePings}

	extenderId := func(index int) string { return fmt.Sprintf("019b0000-0000-7000-8000-%012d", index) }
	// the extenders of an hour: 2,000 that stay, and 600 new ones, or 7,000 in
	// the hour of a surge
	hourExtenderIds := func(hour time.Time) []string {
		index := int(hour.Sub(testExtenderHour) / time.Hour)
		turnover := 600
		if index%24 == 12 {
			turnover = 7000
		}
		extenderIds := []string{}
		for i := range 2000 {
			extenderIds = append(extenderIds, extenderId(i))
		}
		for i := range turnover {
			extenderIds = append(extenderIds, extenderId(100000+10000*index+i))
		}
		return extenderIds
	}
	contractsSource := newStatsExtenderSource("contracts", func(ctx context.Context, hour time.Time) []statsExtenderCount {
		counts := []statsExtenderCount{}
		for _, id := range hourExtenderIds(hour) {
			counts = append(counts, statsExtenderCount{counter: contracts, extenderId: id, value: 20})
		}
		return counts
	}, contracts)
	pingsSource := newStatsExtenderSource("pings", func(ctx context.Context, hour time.Time) []statsExtenderCount {
		counts := []statsExtenderCount{}
		for _, id := range hourExtenderIds(hour) {
			for _, pingerKind := range []string{"provider", "extender"} {
				counts = append(counts, statsExtenderCount{counter: pings, extenderId: id, otherLabelValues: []string{pingerKind}, value: 30})
			}
			for _, counter := range []*statsCounterVec{rejections, evidenceRejections, evidencePings} {
				counts = append(counts, statsExtenderCount{counter: counter, extenderId: id, value: 10})
			}
		}
		return counts
	}, pings, rejections, evidenceRejections, evidencePings)

	registry := prometheus.NewRegistry()
	for _, counter := range counters {
		registry.MustRegister(counter.counter)
	}
	base := testTaskworkerBaseFamilies()
	baseByteCount, baseSeriesCount := testPushSize(t, base)
	if baseSeriesCount != 8981 || baseByteCount < 640_000 {
		t.Fatalf("the base registry is %d series in %d bytes", baseSeriesCount, baseByteCount)
	}

	// every extender of both sources at the cap, and other
	settings := defaultStatsExtenderCounterSettings()
	maxSeriesCount := baseSeriesCount + (1+settings.MaxExtenders)*6
	maxByteCount := 0
	for index := range hourCount {
		store.advance(time.Hour)
		for range 3 {
			for _, source := range []*statsExtenderSource{contractsSource, pingsSource} {
				source.store = store
				source.refresh(t.Context(), store.now())
			}
			store.advance(time.Minute)
		}
		store.advance(-3 * time.Minute)
		seriesCount := baseSeriesCount
		for _, counter := range counters {
			for _, series := range counter.extenderIdSeries {
				seriesCount += len(series)
			}
		}
		if maxSeriesCount < seriesCount {
			t.Fatalf("after %d hours the registry has %d series, over the bound of %d", index+1, seriesCount, maxSeriesCount)
		}
		// what is pushed, around each surge and at the end
		if hourOfDay := index % 24; hourOfDay != 11 && hourOfDay != 12 && hourOfDay != 13 && index != hourCount-1 {
			continue
		}
		metricFamilies, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		byteCount, pushedSeriesCount := testPushSize(t, metricFamilies)
		if baseSeriesCount+pushedSeriesCount != seriesCount {
			t.Fatalf("after %d hours the registry pushes %d series, and has %d", index+1, baseSeriesCount+pushedSeriesCount, seriesCount)
		}
		maxByteCount = max(maxByteCount, baseByteCount+byteCount)
	}
	if !contractsSource.hour.Equal(testExtenderHour.Add((hourCount - 1) * time.Hour)) {
		t.Fatalf("the three days end at hour %s", contractsSource.hour)
	}
	if server.StatsPushMaxBodyBytes/2 < maxByteCount {
		t.Errorf("a push is up to %d bytes, over half of the front's limit of %d", maxByteCount, server.StatsPushMaxBodyBytes)
	}
	if 4*1024*1024 < maxByteCount {
		t.Errorf("a push is up to %d bytes, over the 4 MiB of an older front", maxByteCount)
	}
	t.Logf("a taskworker that counts every hour: at most %d series, %d bytes", maxSeriesCount, maxByteCount)
}
