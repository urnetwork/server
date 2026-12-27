// The timer census an operator asks for (timer_census_report.go): the order
// that names what sets off the heap walks, its text, and that one runs alone
// and ends.
package server

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The row that would have a processor's heap walked soonest comes first: a
// frequent short deadline before a rare shorter one and before a far more
// frequent long one. Two short deadlines of one site, which the metric keeps
// in one bucket, are two rows. Stops come last whatever their rate.
func TestTimerCensusReportPutsTheWalksTimerFirst(t *testing.T) {
	counts := &timerCensusReportCounts{}
	counts.add(TimerCensusSiteH1PingTimer, 0, true, 5_000_000)
	counts.add(TimerCensusSiteExchangeReadDeadline, 30*time.Second, false, 1_000_000)
	counts.add(TimerCensusSiteClientTimer, time.Millisecond, false, 10)
	counts.add(TimerCensusSiteRedisReadDeadline, 250*time.Millisecond, false, 10_000)
	counts.add(TimerCensusSiteRedisReadDeadline, 99*time.Millisecond, false, 5_000)
	counts.add(TimerCensusSiteRedisReadDeadline, 97*time.Millisecond, false, 5_000)
	report := newTimerCensusReport(counts, 10*time.Second, 64, 10)

	wants := []TimerCensusReportRow{
		{Site: TimerCensusSiteRedisReadDeadline, Horizon: 98 * time.Millisecond, Rate: 1000, WalkInterval: 108 * time.Millisecond},
		{Site: TimerCensusSiteRedisReadDeadline, Horizon: 250 * time.Millisecond, Rate: 1000, WalkInterval: 260 * time.Millisecond},
		{Site: TimerCensusSiteClientTimer, Horizon: time.Millisecond, Rate: 1, WalkInterval: 10*time.Second + time.Millisecond},
		{Site: TimerCensusSiteExchangeReadDeadline, Horizon: 30 * time.Second, Rate: 100_000, WalkInterval: 30*time.Second + 100*time.Microsecond},
		{Site: TimerCensusSiteH1PingTimer, Stop: true, Rate: 500_000},
	}
	if len(report.Rows) != len(wants) {
		t.Fatalf("rows %+v, want %+v", report.Rows, wants)
	}
	for i, want := range wants {
		if report.Rows[i] != want {
			t.Errorf("row %d is %+v, want %+v", i, report.Rows[i], want)
		}
	}

	lines := strings.Split(strings.TrimSpace(report.String()), "\n")
	if !strings.HasPrefix(lines[0], "timer changes of this process for 10s, one call in 64 counted, on 10 processors") {
		t.Errorf("the text begins %q", lines[0])
	}
	table := lines[len(lines)-len(wants)-1:]
	for i, want := range [][]string{
		{"site", "due", "in", "changes/s", "walk", "every"},
		{"redis_read_deadline", "98ms", "1000", "108ms"},
		{"redis_read_deadline", "250ms", "1000", "260ms"},
		{"client_timer", "1ms", "1", "10.001s"},
		{"exchange_read_deadline", "30s", "100000", "30.0001s"},
		{"h1_ping_timer", "stop", "500000", "-"},
	} {
		if got := strings.Join(strings.Fields(table[i]), " "); got != strings.Join(want, " ") {
			t.Errorf("line %d of the table is %q, want %q", i, got, strings.Join(want, " "))
		}
	}
}

// Every step holds the horizons up to it, and a horizon past the last, or
// longer than any mean counts, has a place too.
func TestTimerCensusReportStepsHoldEveryHorizon(t *testing.T) {
	counts := &timerCensusReportCounts{}
	site := TimerCensusSiteH3PingTimer
	horizons := []time.Duration{-time.Second, 0, 1<<63 - 1}
	for _, step := range timerCensusReportSteps {
		horizons = append(horizons, step, step+1)
	}
	for _, horizon := range horizons {
		counts.add(site, horizon, false, 64)
	}
	changeCount := int64(0)
	for step := range counts.moves[site] {
		cell := &counts.moves[site][step]
		changeCount += cell.changeCount.Load()
		mean := time.Duration(cell.horizonMicros.Load()/cell.changeCount.Load()) * time.Microsecond
		if step < len(timerCensusReportSteps) && timerCensusReportSteps[step] < mean ||
			0 < step && mean < timerCensusReportSteps[step-1] {
			t.Errorf("step %d holds a mean of %s", step, mean)
		}
	}
	if want := int64(64 * len(horizons)); changeCount != want {
		t.Errorf("%d changes counted, want %d", changeCount, want)
	}

	// a timer due in the past is due now, and the longest horizons are cut
	// before they are summed, so no count of them overflows a mean
	counts = &timerCensusReportCounts{}
	counts.add(site, -time.Second, false, 1_000_000)
	counts.add(site, 1<<63-1, false, 1_000_000)
	report := newTimerCensusReport(counts, time.Second, 64, 1)
	if len(report.Rows) != 2 || report.Rows[0].Horizon != 0 || report.Rows[1].Horizon != timerCensusReportMaxHorizon {
		t.Errorf("the horizons at the ends are reported as %+v, want 0 and %s", report.Rows, timerCensusReportMaxHorizon)
	}
}

// A report counts only between its start and its finish, every way a change
// is counted, into no metric series. Its text names sites and numbers alone.
func TestTimerCensusReportCountsUntilItsFinish(t *testing.T) {
	// nothing in this package counts at the h3 heartbeat but tests
	site := TimerCensusSiteH3PingTimer
	seriesCount := func() float64 {
		count := float64(0)
		for _, horizon := range timerCensusHorizonNames {
			count += testutil.ToFloat64(timerCensusModifications.WithLabelValues(site.String(), horizon))
		}
		return count
	}
	seriesBefore := seriesCount()
	countEach := func() {
		CountTimerReset(site, 40*time.Millisecond)
		CountTimerDeadlineAfter(site, 40*time.Millisecond)
		CountTimerDeadline(site, time.Now().Add(time.Hour))
		RecordTimerChange(site, 40*time.Millisecond, false, 64)
		CountTimerStop(site)
		CountTimerDeadline(site, time.Time{})
	}
	countEach()
	finish, err := StartTimerCensusReport(1)
	if err != nil {
		t.Fatal(err)
	}
	countEach()
	report := finish()
	countEach()

	moves, stops := float64(0), float64(0)
	for _, row := range report.Rows {
		if row.Site != site {
			// another goroutine of the test process
			continue
		}
		if row.Stop {
			stops += row.Rate * report.Duration.Seconds()
		} else {
			moves += row.Rate * report.Duration.Seconds()
		}
	}
	if moves < 66.9 || 67.1 < moves || stops < 1.9 || 2.1 < stops {
		t.Errorf("counted %v moves and %v stops, want 67 and 2", moves, stops)
	}
	if series := seriesCount(); series != seriesBefore {
		t.Errorf("the metric counted %v changes of a report", series-seriesBefore)
	}
	line := regexp.MustCompile(`^[a-z0-9_]+ +(stop +[0-9]+ +-|[0-9a-zµ.]+ +[0-9]+ +[0-9a-zµ.]+)$`)
	_, table, found := strings.Cut(report.String(), "changes/s  walk every\n")
	if !found {
		t.Fatalf("no table in %q", report.String())
	}
	for _, row := range strings.Split(strings.TrimSpace(table), "\n") {
		if !line.MatchString(strings.TrimRight(row, " ")) {
			t.Errorf("a line holds more than a site and numbers: %q", row)
		}
	}
}

// One census runs in a process: a report is refused while another report or
// the settings' census runs, and leaves it running. A sample period that is
// not a power of two is refused too.
func TestTimerCensusReportRunsAlone(t *testing.T) {
	finish, err := StartTimerCensusReport(1)
	if err != nil {
		t.Fatal(err)
	}
	running := activeTimerCensus.Load()
	if _, err := StartTimerCensusReport(1); !errors.Is(err, ErrTimerCensusRunning) {
		t.Errorf("a second report started with %v", err)
	}
	if activeTimerCensus.Load() != running {
		t.Error("the refused report replaced the running one")
	}
	finish()
	if activeTimerCensus.Load() != nil {
		t.Error("a finished report left a census installed")
	}

	census := startTestTimerCensus(t, 1)
	if _, err := StartTimerCensusReport(1); !errors.Is(err, ErrTimerCensusRunning) {
		t.Errorf("a report started beside the settings' census with %v", err)
	}
	site := TimerCensusSiteH3PingTimer
	before := census.counts(site)
	CountTimerStop(site)
	census.requireCounted(t, "the census a report was refused for", site, before, "stop", 1)
	activeTimerCensus.Store(nil)

	for _, samplePeriod := range []int{0, -64, 48} {
		if _, err := StartTimerCensusReport(samplePeriod); err == nil || errors.Is(err, ErrTimerCensusRunning) {
			t.Errorf("a sample period of %d gave %v", samplePeriod, err)
		}
	}
	if activeTimerCensus.Load() != nil {
		t.Error("a refused sample period installed a census")
	}
}
