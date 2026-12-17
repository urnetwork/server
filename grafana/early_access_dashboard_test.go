// Every early access metric is visible on a private operator panel.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

// Queries aggregate through the closed program and path labels only.
func TestEarlyAccessDashboard(t *testing.T) {
	dashboard := readTestDashboard(t, "early-access.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("beta counts must stay private")
	}
	expressions := strings.Join(dashboardExpressions(dashboard), "\n")
	for _, name := range []string{"waiting", "observed_seconds", "requests_total", "admissions_total", "leaves_total", "wait_days_sum", "wait_days_count"} {
		if !strings.Contains(expressions, "urnetwork_early_access_"+name) {
			t.Errorf("missing %s", name)
		}
	}
	for _, key := range []string{"network_id", "user_id", "request_time"} {
		if strings.Contains(expressions, key) {
			t.Errorf("individual identifier in panel: %s", key)
		}
	}
}
