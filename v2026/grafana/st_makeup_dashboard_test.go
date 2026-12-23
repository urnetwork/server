// The automatic make-up panel on the taskworker dashboard
// (controller/st_makeup.go): it reads the make-up's series, the owed amounts from the newest plan, on the
// taskworker and names the alerts on them (warp grafana/alerting/sn-makeup.yml).
package grafana

import (
	"strings"
	"testing"
)

const stMakeupPanel = 220

func TestStMakeupPanelShape(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""}`
	panel := dashboardPanelById(dashboard, stMakeupPanel)
	if panel == nil {
		t.Fatalf("panel %d is missing", stMakeupPanel)
	}
	expressions := ""
	for _, target := range panel.Targets {
		expressions += target.Expr + "\n"
	}
	for _, metric := range []string{"urnetwork_st_makeup_topups_total", "urnetwork_st_makeup_failures_total", "urnetwork_st_makeup_owed_rao", "urnetwork_st_makeup_sample_timestamp_seconds"} {
		if !strings.Contains(expressions, metric+selector) {
			t.Errorf("panel %d does not read %s on the taskworker", stMakeupPanel, metric)
		}
	}
	if strings.Count(expressions, "{") != strings.Count(expressions, selector) {
		t.Errorf("panel %d has a selector other than the taskworker's: %s", stMakeupPanel, expressions)
	}
	for _, alert := range []string{"SnMakeupToppedUp", "SnMakeupNeedsOwner", "SnMakeupFailing"} {
		if !strings.Contains(panel.Description, alert) {
			t.Errorf("panel %d does not name the alert %s", stMakeupPanel, alert)
		}
	}
}
