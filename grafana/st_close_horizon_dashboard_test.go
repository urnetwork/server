// The settlement close horizon panel on the taskworker dashboard
// (controller/st_close_horizon_metrics.go): it reads the taskworker whose report
// is newest, and names the alerts that warn and page on what it shows (warp
// grafana/alerting/sn-close-horizons.yml).
package grafana

import (
	"strings"
	"testing"
)

const stCloseHorizonPanel = 218

func TestStCloseHorizonPanelShape(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""}`
	panel := dashboardPanelById(dashboard, stCloseHorizonPanel)
	if panel == nil {
		t.Fatalf("panel %d is missing", stCloseHorizonPanel)
	}
	expressions := ""
	for _, target := range panel.Targets {
		expressions += target.Expr + "\n"
	}
	for _, metric := range []string{"urnetwork_st_close_horizon_timestamp_seconds", "urnetwork_st_close_horizon_remaining_ratio", "urnetwork_st_close_horizon_remaining_epochs", "urnetwork_st_close_horizon_sample_timestamp_seconds"} {
		if !strings.Contains(expressions, metric+selector) {
			t.Errorf("panel %d does not read %s on the taskworker", stCloseHorizonPanel, metric)
		}
	}
	if strings.Count(expressions, "{") != strings.Count(expressions, selector) {
		t.Errorf("panel %d has a selector other than the taskworker's: %s", stCloseHorizonPanel, expressions)
	}
	for _, alert := range []string{"SnCloseHorizonNear", "SnCloseHorizonCritical"} {
		if !strings.Contains(panel.Description, alert) {
			t.Errorf("panel %d does not name the alert %s", stCloseHorizonPanel, alert)
		}
	}
}

const stCloseRunwayPanel = 219

// The runway panel (controller/st_close_runway.go) reads the newest report's
// runway on the taskworker and names the alerts that warn and page on it.
func TestStCloseRunwayPanelShape(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""}`
	panel := dashboardPanelById(dashboard, stCloseRunwayPanel)
	if panel == nil {
		t.Fatalf("panel %d is missing", stCloseRunwayPanel)
	}
	expressions := ""
	for _, target := range panel.Targets {
		expressions += target.Expr + "\n"
	}
	for _, metric := range []string{"urnetwork_st_close_runway_epochs", "urnetwork_st_close_runway_highest_fee_epochs", "urnetwork_st_close_horizon_sample_timestamp_seconds"} {
		if !strings.Contains(expressions, metric+selector) {
			t.Errorf("panel %d does not read %s on the taskworker", stCloseRunwayPanel, metric)
		}
	}
	if strings.Count(expressions, "{") != strings.Count(expressions, selector) {
		t.Errorf("panel %d has a selector other than the taskworker's: %s", stCloseRunwayPanel, expressions)
	}
	for _, alert := range []string{"SnCloseRunwayLow", "SnCloseRunwayCritical"} {
		if !strings.Contains(panel.Description, alert) {
			t.Errorf("panel %d does not name the alert %s", stCloseRunwayPanel, alert)
		}
	}
}
