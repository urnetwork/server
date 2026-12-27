package work

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
)

// The watch counts every issue the daily schedule did not make, by hand or
// out of its window, and exports each front host's key end, 0 for a host of
// the inventory with none; its gauges go once the run is older than their
// TTL.
func TestPlatformAuthWatchCountsUnscheduledIssues(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	daily := time.Date(2026, 12, 10, 0, 25, 0, 0, time.UTC)
	keyEnd := daily.Add(72 * time.Hour)
	dependencies := &platformAuthWatchDependencies{
		issues: func(ctx context.Context, since time.Time) []*model.PlatformAuthIssue {
			return []*model.PlatformAuthIssue{
				{Host: "test-edge-1", IssueTime: daily, Schedule: model.PlatformAuthScheduleDaily, IssuerHost: "test-issuer", NotAfter: keyEnd},
				// by hand
				{Host: "test-edge-1", IssueTime: daily.Add(3 * time.Hour), Schedule: model.PlatformAuthScheduleManual, IssuerHost: "test-issuer", NotAfter: keyEnd},
				// labeled daily, out of its window
				{Host: "test-edge-2", IssueTime: daily.Add(5 * time.Hour), Schedule: model.PlatformAuthScheduleDaily, IssuerHost: "test-other", NotAfter: keyEnd},
			}
		},
		hostKeyEnds: func(ctx context.Context) map[string]time.Time {
			return map[string]time.Time{"test-edge-1": keyEnd}
		},
		hosts: func() ([]string, error) {
			return []string{"test-edge-1", "test-edge-3"}, nil
		},
		now: func() time.Time { return now },
	}
	platformAuthWatchObservations.nowForTest = func() time.Time { return now }
	defer func() { platformAuthWatchObservations.nowForTest = nil }()
	result, err := runPlatformAuthWatch(context.Background(), DefaultPlatformAuthWatchSettings(), platformauth.DefaultIssueSettings(), dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if result.Issues != 3 || result.Unscheduled != 2 || result.Hosts != 2 {
		t.Fatalf("result %+v", result)
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(platformAuthWatchObservations)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			name := family.GetName()
			for _, label := range metric.GetLabel() {
				name += "/" + label.GetValue()
			}
			values[name] = metric.GetGauge().GetValue()
		}
	}
	for name, want := range map[string]float64{
		"urnetwork_taskworker_platform_auth_unscheduled_issues":                    2,
		"urnetwork_taskworker_platform_auth_key_end_timestamp_seconds/test-edge-1": float64(keyEnd.Unix()),
		"urnetwork_taskworker_platform_auth_key_end_timestamp_seconds/test-edge-3": 0,
		"urnetwork_taskworker_platform_auth_watch_run_timestamp_seconds":           float64(now.Unix()),
	} {
		if got, ok := values[name]; !ok || got != want {
			t.Errorf("%s = %v (%t), want %v", name, got, ok, want)
		}
	}
	// older than its TTL, the run exports nothing
	platformAuthWatchObservations.nowForTest = func() time.Time { return now.Add(DefaultPlatformAuthWatchSettings().ObservationTtl) }
	if count, err := testutil.GatherAndCount(registry); err != nil || count != 0 {
		t.Fatalf("a stale run exported %d series (%v)", count, err)
	}
}

// The watch's gauges push under the stats push's grouping: no label of theirs
// is one the push reserves, which would stop every metric of the taskworker.
func TestPlatformAuthWatchLabelsAreNotReserved(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	platformAuthWatchObservations.nowForTest = func() time.Time { return now }
	defer func() { platformAuthWatchObservations.nowForTest = nil }()
	observePlatformAuthWatch(1, map[string]time.Time{"test-edge-1": now.Add(time.Hour)}, now, time.Hour)
	registry := prometheus.NewRegistry()
	registry.MustRegister(platformAuthWatchObservations)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 3 {
		t.Fatalf("%d families", len(families))
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if slices.Contains(server.StatsPushReservedLabelNames(), label.GetName()) {
					t.Errorf("%s has the reserved label %s", family.GetName(), label.GetName())
				}
			}
		}
	}
}
