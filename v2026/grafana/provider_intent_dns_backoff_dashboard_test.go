package grafana

import (
	"strings"
	"testing"
)

// The provider intent DNS back-off (model/provider_intent_model.go) has its
// own row on the connect dashboard: the failed trials beside the DNS-only ones,
// the ones backed off, and the runs a pass or a new app version ended, per
// minute by service and event, each event explained.
func TestConnectDashboardChartsProviderIntentDnsBackoff(t *testing.T) {
	dashboard := readTestDashboard(t, "connect.json")
	const rowTitle = "provider intent DNS back-off (model/provider_intent_model.go)"
	const title = "provider intent DNS back-off: trials / min by event"
	const expr = `sum by (service, event) (rate(urnetwork_provider_intent_attempts_total{env="$env",instance!="",event=~"failed|failed_dns|dns_backed_off|dns_backoff_passed|dns_backoff_app_version"}[$__rate_interval])) * 60`

	rowY := -1
	panels := []testPanel{}
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && panel.Title == rowTitle {
			rowY = panel.GridPos.Y
		}
		if panel.Title == title {
			panels = append(panels, panel)
		}
	}
	if rowY < 0 {
		t.Fatalf("missing the row %q", rowTitle)
	}
	if len(panels) != 1 {
		t.Fatalf("%d panels titled %q, want 1", len(panels), title)
	}
	panel := panels[0]
	if panel.GridPos.Y != rowY+1 {
		t.Errorf("panel %q sits at y=%d, want %d", title, panel.GridPos.Y, rowY+1)
	}
	if panel.FieldConfig.Defaults.Unit != "short" {
		t.Errorf("panel %q shows %q, want short", title, panel.FieldConfig.Defaults.Unit)
	}
	if len(panel.Targets) != 1 || panel.Targets[0].Expr != expr {
		t.Fatalf("panel %q reads %+v, want %s", title, panel.Targets, expr)
	}
	for _, word := range []string{"failed_dns", "dns_backed_off", "dns_backoff_passed", "dns_backoff_app_version", "dial_dns", "request_dns_timeout", "a day, then three days", "common-mode guard"} {
		if !strings.Contains(panel.Description, word) {
			t.Errorf("panel %q does not say what %q means", title, word)
		}
	}
}
