package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The api dashboard's row of the hosted proxies a plan does not have
// (model/hosted_proxy_refusal_counter.go): the refusals per hour by request,
// from every service that answers one. The description names each request the
// metric labels and what is counted elsewhere, and the query names no network.
func TestApiDashboardShowsTheHostedProxiesRefusedForThePlan(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the api dashboard must remain authenticated")
	}
	panel := dashboardPanelById(dashboard, 174)
	if panel == nil {
		t.Fatal("the api dashboard has no panel of the hosted proxies refused for the plan")
	}
	if panel.Type != "timeseries" || len(panel.Targets) != 1 ||
		panel.Targets[0].Expr != `sum by (request) (increase(urnetwork_hosted_proxy_plan_refusals_total{env="$env",instance!=""}[1h]))` ||
		panel.Targets[0].LegendFormat != "{{request}}" {
		t.Fatalf("the refusals must be counted per hour by request: %+v", panel)
	}
	for _, want := range []string{"create, ", "reissue, ", "fetch, ", "proxy_pro_required", "launch time", "not_in_plan", "Names no network"} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the refusals panel does not explain %q", want)
		}
	}
}
