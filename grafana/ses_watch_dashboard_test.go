package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The domains dashboard reads every metric of the SES watch
// (taskworker/work/ses_watch_metrics.go), each scoped to the dashboard's env,
// and draws each rate as a percentage against the line where the warp rule
// warns and the line where AWS reviews the account.
func TestDomainsDashboardCoversTheSesWatch(t *testing.T) {
	dashboard := readTestDashboard(t, "domains.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the domains dashboard must stay internal")
	}
	expressions := dashboardExpressions(dashboard)
	for _, metric := range []string{
		"urnetwork_taskworker_ses_watch_bounce_rate",
		"urnetwork_taskworker_ses_watch_complaint_rate",
		"urnetwork_taskworker_ses_watch_datapoint_timestamp_seconds",
		"urnetwork_taskworker_ses_watch_success_timestamp_seconds",
		"urnetwork_taskworker_ses_watch_run_timestamp_seconds",
		"urnetwork_taskworker_ses_watch_reads_total",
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

	ratePanels := 0
	for _, panel := range dashboard.Panels {
		for _, c := range []struct {
			metric string
			warn   float64
			review float64
		}{
			{metric: "urnetwork_taskworker_ses_watch_bounce_rate", warn: 0.04, review: 0.05},
			{metric: "urnetwork_taskworker_ses_watch_complaint_rate", warn: 0.0008, review: 0.001},
		} {
			if len(panel.Targets) != 1 || !strings.Contains(panel.Targets[0].Expr, c.metric) {
				continue
			}
			ratePanels += 1
			defaults := panel.FieldConfig.Defaults
			lines := []float64{}
			for _, step := range defaults.Thresholds.Steps {
				if step.Value != nil {
					lines = append(lines, *step.Value)
				}
			}
			if defaults.Unit != "percentunit" || !slices.Equal(lines, []float64{c.warn, c.review}) {
				t.Errorf("panel %q shows %s in %q with lines %v, want percentunit with %v and %v", panel.Title, c.metric, defaults.Unit, lines, c.warn, c.review)
			}
		}
	}
	if ratePanels != 4 {
		t.Errorf("found %d rate panels, want a stat and a time series of each rate", ratePanels)
	}
}
