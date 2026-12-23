package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The idempotency merge (289d12cfc) registered three counters with no panel,
// which turned TestInternalDashboardsCoverEveryApplicationMetric red on main;
// the code exchange's replay (oauth/code_replay.go) added a fourth. Each one
// is read on its own service's internal dashboard, broken out by the label
// that says what its record did, so a retry storm, a store outage or a
// refused replay shows where an operator of that service looks.
func TestIdempotencyCountersAreReadByWhatTheirRecordDid(t *testing.T) {
	for _, c := range []struct {
		dashboard string
		metric    string
		grouping  string
	}{
		{"api.json", "urnetwork_http_idempotency_requests_total", "sum by (route, store, result) ("},
		{"api.json", "urnetwork_oauth_refresh_replays_total", "sum by (service, outcome) ("},
		{"api.json", "urnetwork_oauth_code_replays_total", "sum by (service, outcome) ("},
		{"connect.json", "urnetwork_connect_contract_create_requests_total", "sum by (service, result) ("},
	} {
		dashboard := readTestDashboard(t, c.dashboard)
		if slices.Contains(dashboard.Tags, PublicTag) {
			t.Fatalf("%s must stay internal", c.dashboard)
		}
		found := false
		for _, expression := range dashboardExpressions(dashboard) {
			if strings.Contains(expression, c.metric+`{env="$env"`) && strings.HasPrefix(expression, c.grouping) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no panel reading %s as %s", c.dashboard, c.metric, c.grouping)
		}
	}
}
