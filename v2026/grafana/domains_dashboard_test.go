package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The domains dashboard is internal and reads every metric of the DNS and CT
// watches (taskworker/work/dns_watch_metrics.go and ct_watch_metrics.go), each
// scoped to the dashboard's env.
func TestDomainsDashboardCoversTheWatches(t *testing.T) {
	dashboard := readTestDashboard(t, "domains.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the domains dashboard must stay internal")
	}
	expressions := dashboardExpressions(dashboard)
	for _, metric := range []string{
		"urnetwork_taskworker_dns_watch_mismatches",
		"urnetwork_taskworker_dns_watch_unobserved",
		"urnetwork_taskworker_dns_watch_run_timestamp_seconds",
		"urnetwork_taskworker_ct_watch_unexpected_certificates",
		"urnetwork_taskworker_ct_watch_read_timestamp_seconds",
		"urnetwork_taskworker_ct_watch_run_timestamp_seconds",
		"urnetwork_taskworker_ct_watch_questions_total",
	} {
		found := false
		for _, expression := range expressions {
			if !strings.Contains(expression, metric) {
				continue
			}
			found = true
			if !strings.Contains(expression, metric+`{env="$env"}`) {
				t.Errorf("%s is read without the env: %s", metric, expression)
			}
		}
		if !found {
			t.Errorf("the domains dashboard does not read %s", metric)
		}
	}
}
