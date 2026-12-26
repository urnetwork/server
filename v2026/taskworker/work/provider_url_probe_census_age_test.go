package work

import (
	"context"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The observers' freshness bound, spelled out so the tests pin the value the
// monitor (SIGNALS.md §2.19f) and the egress probes dashboard accept.
const urlProbeFleetCensusObserverFreshness = 3 * time.Minute

// Each taskworker pushes its own registry, and a dashboard reads a census
// series as its max across them. Returns that max for every series, keyed by
// name and sorted labels.
func urlProbeFleetMaxAcrossProcesses(t *testing.T, gatherers ...prometheus.Gatherer) map[string]float64 {
	t.Helper()
	fleetMax := map[string]float64{}
	for _, gatherer := range gatherers {
		families, err := gatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			for _, metric := range family.Metric {
				labels := []string{}
				for _, label := range metric.Label {
					labels = append(labels, label.GetName()+"="+label.GetValue())
				}
				sort.Strings(labels)
				key := family.GetName() + "{" + strings.Join(labels, ",") + "}"
				if value, seen := fleetMax[key]; !seen || metric.GetGauge().GetValue() > value {
					fleetMax[key] = metric.GetGauge().GetValue()
				}
			}
		}
	}
	return fleetMax
}

func urlProbeFleetTestRegistry(collector prometheus.Collector) *prometheus.Registry {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	return registry
}

// Only shard 0's owner refreshes the global census, and shard 0 moves between
// taskworkers from pass to pass. A former owner kept publishing the census it
// computed when it last ran shard 0, so its old oldest-due age and overdue
// count won the max across taskworkers over the current owner's census of a
// minute ago. Synctest's clock makes both ages exact.
func TestUrlProbeFleetCensusOfAFormerShardZeroOwnerLeavesTheFleetMax(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		former := newProviderUrlProbeFleetCollector()
		former.snapshot.Store(&providerUrlProbeFleetSnapshot{observedAt: now.Add(-14 * time.Minute), fleet: model.ProviderUrlProbeFleet{
			Eligible: 900, Due: 800, Overdue: 800, Warming: 100, RunsNeeded: 8000, SuccessesNeeded: 8000, SecurityExceptions: 70,
			OldestDueSeconds: 65000, CohortStartedAtSeconds: float64(now.Add(-time.Hour).Unix()),
			MatureEligible: 900, MatureRunsNeeded: 8000,
		}})
		current := newProviderUrlProbeFleetCollector()
		currentObservedAt := now.Add(-63 * time.Second)
		current.snapshot.Store(&providerUrlProbeFleetSnapshot{observedAt: currentObservedAt, fleet: model.ProviderUrlProbeFleet{
			Eligible: 100, Due: 3, Complete: 96, QuotaComplete: 97, Overdue: 2, Warming: 2, RunsNeeded: 5, SuccessesNeeded: 5, SecurityExceptions: 1,
			OldestDueSeconds: 87, CohortStartedAtSeconds: float64(now.Add(-2 * time.Hour).Unix()),
			MatureEligible: 98, MatureQuotaComplete: 96, MatureRunsNeeded: 4,
		}})

		fleetMax := urlProbeFleetMaxAcrossProcesses(t, urlProbeFleetTestRegistry(former), urlProbeFleetTestRegistry(current))
		for key, want := range map[string]float64{
			"urnetwork_url_probe_oldest_due_seconds{}":                           87,
			"urnetwork_url_probe_fleet{state=eligible}":                          100,
			"urnetwork_url_probe_fleet{state=overdue}":                           2,
			"urnetwork_url_probe_fleet{state=security_pending}":                  1,
			"urnetwork_url_probe_fleet{state=runs_needed}":                       5,
			"urnetwork_url_probe_admission_cohort{cohort=mature,state=eligible}": 98,
			"urnetwork_url_probe_cohort_started_timestamp_seconds{}":             float64(now.Add(-2 * time.Hour).Unix()),
			"urnetwork_url_probe_fleet_observed_timestamp_seconds{}":             float64(currentObservedAt.UnixNano()) / float64(time.Second),
		} {
			if got, present := fleetMax[key]; !present || got != want {
				t.Errorf("the max of %s across taskworkers is %v (present %t), want the current owner's %v", key, got, present, want)
			}
		}
	})
}

// A census, and the census read behind it, is published while its comparison
// clock is at most three minutes old, and not after. The generation goes
// whole: no state outlives its clock, and the read keeps only its capability.
// The retained generation stays in memory, and a new census publishes again.
func TestUrlProbeFleetCensusAgesOutAfterThreeMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readRegistry := prometheus.NewPedanticRegistry()
		readMetrics := newProviderUrlProbeFleetReadCollector(readRegistry)
		collector := newProviderUrlProbeFleetCollector()
		collector.readMetrics = readMetrics
		collector.refreshMetrics = newProviderUrlProbeFleetRefreshCollectors(prometheus.NewRegistry())
		censusRegistry := urlProbeFleetTestRegistry(collector)
		census := func(context.Context, time.Time, *server.DbReadObservation) model.ProviderUrlProbeFleet {
			return model.ProviderUrlProbeFleet{Eligible: 10, Complete: 9, QuotaComplete: 9, Warming: 1, OldestDueSeconds: 30}
		}
		// 12 fleet states, oldest due, the clock, the cohort start, 9 cohort
		// cells and the cohort contract; the read capability, 10 read states,
		// 8 phase event counts and 8 phase clocks.
		const fullCensus, fullRead, idleRead = 25, 27, 1
		expect := func(when string, wantCensus int, wantRead int) {
			t.Helper()
			censusSeries := len(urlProbeFleetMaxAcrossProcesses(t, censusRegistry))
			readSeries := len(urlProbeFleetMaxAcrossProcesses(t, readRegistry))
			if censusSeries != wantCensus || readSeries != wantRead {
				t.Fatalf("%s: the census published %d series and its read %d, want %d and %d", when, censusSeries, readSeries, wantCensus, wantRead)
			}
		}

		if err := collector.refreshRead(t.Context(), time.Now(), census); err != nil {
			t.Fatal(err)
		}
		expect("fresh", fullCensus, fullRead)
		time.Sleep(urlProbeFleetCensusObserverFreshness)
		expect("exactly three minutes old", fullCensus, fullRead)
		time.Sleep(time.Second)
		expect("three minutes and a second old", 0, idleRead)
		if collector.snapshot.Load() == nil || readMetrics.snapshot.Load() == nil {
			t.Fatal("aging out of the scrape dropped the retained census or read")
		}
		if err := collector.refreshRead(t.Context(), time.Now(), census); err != nil {
			t.Fatal(err)
		}
		expect("a new census", fullCensus, fullRead)
	})
}
