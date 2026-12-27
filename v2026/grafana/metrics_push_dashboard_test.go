package grafana

import (
	"strings"
	"testing"
)

// The services overview shows the metrics pushes (2026-12-03: nine of ten
// taskworkers had no metrics for hours, and nothing showed their size or that
// they were refused): what the grafana fronts measure of every service, which
// is there when a process has no metrics of its own, and what a process says of
// its own registry. Nothing in them names a process but by host.
func TestServicesOverviewShowsTheMetricsPushes(t *testing.T) {
	dashboard := readTestDashboard(t, "services-overview.json")
	var rowY int
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && strings.HasPrefix(panel.Title, "metrics pushes") {
			rowY = panel.GridPos.Y
		}
	}
	if rowY == 0 {
		t.Fatal("no metrics pushes row")
	}
	for metric, title := range map[string]string{
		// the fronts' (warp grafana/push_metrics.go)
		"urnetwork_stats_push_body_bytes":       "largest push body, against the limit",
		"urnetwork_stats_push_body_limit_bytes": "largest push body, against the limit",
		"urnetwork_stats_push_series":           "most series in a push",
		"urnetwork_stats_push_rejected_total":   "pushes refused / min by service and reason",
		"urnetwork_stats_push_accepted_total":   "pushes refused / min by service and reason",
		"urnetwork_stats_push_refused_sources":  "processes that push and have every push refused",
		"urnetwork_stats_push_sources":          "processes that push and have every push refused",
		// the process's own (grafana.go)
		"urnetwork_metrics_registry_series":     "registry series of the largest process",
		"urnetwork_metrics_registry_push_bytes": "push bytes of the largest process",
		"urnetwork_build_info":                  "hosts reporting each service block",
	} {
		found := false
		for _, panel := range dashboard.Panels {
			if panel.Title != title {
				continue
			}
			if panel.GridPos.Y <= rowY || panel.Description == "" {
				t.Errorf("panel %q is outside the row or has no description", title)
			}
			for _, target := range panel.Targets {
				if strings.Contains(target.Expr, metric+"{") {
					found = true
					if !strings.Contains(target.Expr, `env="$env"`) {
						t.Errorf("panel %q mixes environments: %q", title, target.Expr)
					}
				}
			}
		}
		if !found {
			t.Errorf("panel %q does not show %s", title, metric)
		}
	}
	// a size is the largest process's, never a sum over them
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, metric := range []string{"urnetwork_stats_push_body_bytes", "urnetwork_stats_push_series", "urnetwork_metrics_registry_series", "urnetwork_metrics_registry_push_bytes"} {
				if strings.Contains(target.Expr, metric+"{") && !strings.HasPrefix(target.Expr, "max by (") {
					t.Errorf("panel %q does not show the largest: %q", panel.Title, target.Expr)
				}
			}
		}
	}
}
