package grafana

import (
	"strings"
	"testing"
)

// An account deletion that ended a renewal and then stopped
// (controller/network_remove_stopped.go) is counted per hour, and the panel
// tells support how to find the network and finish the deletion.
func TestApiDashboardShowsTheStoppedAccountDeletions(t *testing.T) {
	panel := dashboardPanelById(readTestDashboard(t, "api.json"), 178)
	if panel == nil {
		t.Fatal("the api dashboard has no panel of stopped account deletions")
	}
	if panel.Type != "timeseries" || len(panel.Targets) != 1 ||
		panel.Targets[0].Expr != `sum(increase(urnetwork_account_deletion_stopped_after_renewal_end_total{env="$env",service="api",instance!=""}[1h]))` {
		t.Fatalf("the stopped account deletions must be counted per hour: %+v", panel)
	}
	for _, want := range []string{
		// the log line's words
		"account deletion stopped after ending a renewal",
		"names the network", "made again finishes it",
	} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the panel does not say %q", want)
		}
	}
}
