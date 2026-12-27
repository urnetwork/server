package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The providers dashboard's quality lookups panel
// (model/network_client_location_quality_pool.go): the find-providers2
// quality lookups by caller, by the plan of the lookup's network and by what
// served them, a counter each api, alt, proxy and taskworker process keeps for
// its own lookups.
const providersQualityLookupsMetric = "urnetwork_findproviders2_quality_lookups_total"

// One documented panel reads the quality lookups as a rate summed across the
// processes by every label, scoped to the env, and the metric stays internal.
func TestProvidersDashboardShowsTheQualityLookupsByPlan(t *testing.T) {
	dashboard := readTestDashboard(t, "providers.json")
	read := `sum by (lookup, plan, served) (rate(urnetwork_findproviders2_quality_lookups_total{env="$env"}[5m]))`
	panels := 0
	for _, panel := range dashboard.Panels {
		reads := false
		for _, target := range panel.Targets {
			if !strings.Contains(target.Expr, providersQualityLookupsMetric) {
				continue
			}
			reads = true
			// a recorded read stands for the raw query it records
			if rawEquivalent(target.Expr) != read {
				t.Errorf("panel %q reads the quality lookups as %s, want %s", panel.Title, target.Expr, read)
			}
		}
		if !reads {
			continue
		}
		panels += 1
		if !strings.Contains(panel.Description, "UR Pro") || !strings.Contains(panel.Description, "substituted") {
			t.Errorf("panel %q does not explain the plan rule and its substitution", panel.Title)
		}
	}
	if panels != 1 {
		t.Errorf("%d panels read the quality lookups, want 1", panels)
	}
	if slices.Contains(publicSafeMetrics, providersQualityLookupsMetric) {
		t.Errorf("%s is internal and must not be public-safe", providersQualityLookupsMetric)
	}
}
