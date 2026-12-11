package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The domains dashboard reads every metric of the site watch
// (taskworker/work/site_watch_metrics.go), each scoped to the dashboard's env.
// It shows how long each target has gone without a success as the warp rules
// read it, the newest check's time less the newest success's, with lines at
// SiteDown's 10 minutes and SiteDownCritical's 30, and each certificate's
// days to expiry with a line at SiteCertExpiring's 14.
func TestDomainsDashboardCoversTheSiteWatch(t *testing.T) {
	dashboard := readTestDashboard(t, "domains.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the domains dashboard must stay internal")
	}
	expressions := dashboardExpressions(dashboard)
	for _, metric := range []string{
		"urnetwork_taskworker_site_watch_up",
		"urnetwork_taskworker_site_watch_status_code",
		"urnetwork_taskworker_site_watch_latency_seconds",
		"urnetwork_taskworker_site_watch_certificate_expiry_days",
		"urnetwork_taskworker_site_watch_check_timestamp_seconds",
		"urnetwork_taskworker_site_watch_success_timestamp_seconds",
		"urnetwork_taskworker_site_watch_run_timestamp_seconds",
		"urnetwork_taskworker_site_watch_checks_total",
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

	lines := func(panel testPanel) []float64 {
		values := []float64{}
		for _, step := range panel.FieldConfig.Defaults.Thresholds.Steps {
			if step.Value != nil {
				values = append(values, *step.Value)
			}
		}
		return values
	}
	downPanels := 0
	certificatePanels := 0
	for _, panel := range dashboard.Panels {
		if len(panel.Targets) != 1 {
			continue
		}
		expression := panel.Targets[0].Expr
		switch {
		case strings.Contains(expression, "urnetwork_taskworker_site_watch_success_timestamp_seconds"):
			downPanels += 1
			want := `max by (target) (urnetwork_taskworker_site_watch_check_timestamp_seconds{env="$env"}) - max by (target) (urnetwork_taskworker_site_watch_success_timestamp_seconds{env="$env"})`
			if expression != want || panel.FieldConfig.Defaults.Unit != "s" || !slices.Equal(lines(panel), []float64{600, 1800}) {
				t.Errorf("panel %q shows %s in %q with lines %v, want %s in s with lines at 600 and 1800", panel.Title, expression, panel.FieldConfig.Defaults.Unit, lines(panel), want)
			}
		case strings.Contains(expression, "urnetwork_taskworker_site_watch_certificate_expiry_days"):
			certificatePanels += 1
			if !strings.Contains(expression, "max by (target)") || !slices.Contains(lines(panel), 14) {
				t.Errorf("panel %q shows %s with lines %v, want the newest days by target with a line at 14", panel.Title, expression, lines(panel))
			}
		}
	}
	if downPanels != 2 || certificatePanels != 2 {
		t.Errorf("found %d time-without-success panels and %d certificate panels, want a stat and a time series of each", downPanels, certificatePanels)
	}
}
