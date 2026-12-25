// A timer census an operator asks for, for a bounded time, with its result as
// a report (timer_census.go). It names the timers that set off the runtime's
// heap walks.
//
// A P walks its whole timer heap when the earliest deadline of a timer moved
// in that heap arrives, so what sets off walks is a short horizon together
// with a high rate. The metric's six horizon buckets can't tell a 100 ms
// deadline from a 250 ms one. A report keeps finer steps, each with its mean
// horizon, and orders its rows by how soon a processor's heap would be walked
// if the row's changes were the only ones.
//
// That time is an estimate: it spreads the changes evenly over the
// processors, and a counted call may have met a timer in no heap, whose move
// is an insert. If the heaps are walked far more often than the first rows
// say, a timer at no counted site moves.
//
// A report has its own counts, not the metric's, holds nothing but sites,
// horizons and rates, and only one census runs in a process at a time.
//
// Safe for concurrent use.
package server

import (
	"cmp"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"text/tabwriter"
	"time"
)

// A census can't start because one runs in the process.
var ErrTimerCensusRunning = errors.New("a timer census is already running in this process")

// The horizons a report keeps apart: a change belongs to the first step it
// does not exceed, or after the last. A deadline is read a little after it was
// set, so a round timeout falls just under its step.
var timerCensusReportSteps = [...]time.Duration{
	1 * time.Millisecond,
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	20 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	20 * time.Second,
	60 * time.Second,
}

// The longest horizon a mean counts in full, so that a sum can't overflow.
const timerCensusReportMaxHorizon = time.Hour

type timerCensusReportCell struct {
	changeCount atomic.Int64
	// the changes' horizons, summed in microseconds
	horizonMicros atomic.Int64
}

// The counts of a census taken for a report.
type timerCensusReportCounts struct {
	startTime time.Time
	// one more than the steps, for a longer horizon
	moves [timerCensusSiteCount][len(timerCensusReportSteps) + 1]timerCensusReportCell
	stops [timerCensusSiteCount]atomic.Int64
}

func (self *timerCensusReportCounts) add(site TimerCensusSite, d time.Duration, stop bool, count int) {
	if stop {
		self.stops[site].Add(int64(count))
		return
	}
	d = min(max(0, d), timerCensusReportMaxHorizon)
	step := 0
	for step < len(timerCensusReportSteps) && timerCensusReportSteps[step] < d {
		step += 1
	}
	cell := &self.moves[site][step]
	cell.changeCount.Add(int64(count))
	cell.horizonMicros.Add(int64(count) * d.Microseconds())
}

// The changes of one site in one step of horizons, or the site's stops.
type TimerCensusReportRow struct {
	Site TimerCensusSite
	// timers stopped and deadlines cleared, which set off no walk
	Stop bool
	// the mean horizon, zero for stops
	Horizon time.Duration
	// changes a second in the process
	Rate float64
	// how often a processor's heap would be walked if these were the only
	// changes: the mean wait for a processor's next one, then its horizon.
	// Zero for stops.
	WalkInterval time.Duration
}

// What a process's timer changes were over a while.
type TimerCensusReport struct {
	Duration time.Duration
	// one call in SamplePeriod was counted, as SamplePeriod calls
	SamplePeriod   int
	ProcessorCount int
	// the shortest walk interval first, then the stops, the highest rate
	// first. A site and step with no counted change has no row.
	Rows []TimerCensusReportRow
}

// StartTimerCensusReport counts this process's timer changes at the server's
// sites, one call in samplePeriod, a power of two, until the returned finish,
// which ends the census and returns its report. Call finish once.
// ErrTimerCensusRunning while a census runs. The connect service adds the
// connect library's and quic-go's sites (connect/timer_census.go).
func StartTimerCensusReport(samplePeriod int) (finish func() *TimerCensusReport, err error) {
	mask, err := timerCensusMask(samplePeriod)
	if err != nil {
		return nil, err
	}
	counts := &timerCensusReportCounts{
		startTime: time.Now(),
	}
	census := &timerCensus{
		mask:         mask,
		samplePeriod: samplePeriod,
		reportCounts: counts,
	}
	if !activeTimerCensus.CompareAndSwap(nil, census) {
		return nil, ErrTimerCensusRunning
	}
	return func() *TimerCensusReport {
		activeTimerCensus.CompareAndSwap(census, nil)
		return newTimerCensusReport(counts, time.Since(counts.startTime), samplePeriod, runtime.GOMAXPROCS(0))
	}, nil
}

func newTimerCensusReport(counts *timerCensusReportCounts, duration time.Duration, samplePeriod int, processorCount int) *TimerCensusReport {
	report := &TimerCensusReport{
		Duration:       duration,
		SamplePeriod:   samplePeriod,
		ProcessorCount: processorCount,
	}
	seconds := duration.Seconds()
	if seconds <= 0 {
		return report
	}
	stopRows := []TimerCensusReportRow{}
	for site := range timerCensusSiteCount {
		for step := range counts.moves[site] {
			cell := &counts.moves[site][step]
			changeCount := cell.changeCount.Load()
			if changeCount <= 0 {
				continue
			}
			rate := float64(changeCount) / seconds
			horizon := time.Duration(cell.horizonMicros.Load()/changeCount) * time.Microsecond
			wait := time.Duration(float64(processorCount) * float64(time.Second) / rate)
			report.Rows = append(report.Rows, TimerCensusReportRow{
				Site:         site,
				Horizon:      horizon,
				Rate:         rate,
				WalkInterval: wait + horizon,
			})
		}
		if stopCount := counts.stops[site].Load(); 0 < stopCount {
			stopRows = append(stopRows, TimerCensusReportRow{
				Site: site,
				Stop: true,
				Rate: float64(stopCount) / seconds,
			})
		}
	}
	slices.SortStableFunc(report.Rows, func(a TimerCensusReportRow, b TimerCensusReportRow) int {
		return cmp.Compare(a.WalkInterval, b.WalkInterval)
	})
	slices.SortStableFunc(stopRows, func(a TimerCensusReportRow, b TimerCensusReportRow) int {
		return cmp.Compare(b.Rate, a.Rate)
	})
	report.Rows = append(report.Rows, stopRows...)
	return report
}

// The report as text: what was counted, how to read it, and a table.
func (self *TimerCensusReport) String() string {
	var text strings.Builder
	fmt.Fprintf(
		&text,
		"timer changes of this process for %s, one call in %d counted, on %d processors\n"+
			"walk every: how often one processor's timer heap would be walked if the line's changes were the only ones\n"+
			"the first lines set off the walks; a stop sets off none\n\n",
		self.Duration.Round(10*time.Millisecond),
		self.SamplePeriod,
		self.ProcessorCount,
	)
	// a strings.Builder's writes don't fail
	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "site\tdue in\tchanges/s\twalk every\n")
	for _, row := range self.Rows {
		if row.Stop {
			fmt.Fprintf(table, "%s\tstop\t%.0f\t-\n", row.Site, row.Rate)
		} else {
			fmt.Fprintf(table, "%s\t%s\t%.0f\t%s\n", row.Site, row.Horizon.Round(100*time.Microsecond), row.Rate, row.WalkInterval.Round(100*time.Microsecond))
		}
	}
	table.Flush()
	return text.String()
}
