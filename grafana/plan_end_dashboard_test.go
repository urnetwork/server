package grafana

import (
	"strings"
	"testing"

	"github.com/urnetwork/server/model"
)

// The billing dashboard's panel of the networks after their plan's end draws a
// line for each standing that the taskworker exports
// (model/network_plan_end_notice.go), so its description says what each means.
func TestBillingDashboardExplainsEveryStandingAfterAPlansEnd(t *testing.T) {
	panel := dashboardPanelById(readTestDashboard(t, "sidecar-billing.json"), 21)
	if panel == nil || len(panel.Targets) != 1 || !strings.Contains(panel.Targets[0].Expr, "urnetwork_plan_end_networks{") {
		t.Fatal("the billing dashboard has no panel of the networks after their plan's end")
	}
	for _, standing := range model.NetworkPlanEndStandings {
		if !strings.Contains(panel.Description, " "+strings.ToUpper(standing[:1])+standing[1:]+": ") {
			t.Errorf("the panel does not say what %s means", standing)
		}
	}
}
