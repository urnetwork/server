package grafana

import (
	"strings"
	"testing"
)

// Every campaign panel that shows a business number reads one fresh
// snapshot, so a stopped exporter shows no data instead of old counts.
func TestCampaignsDashboardReadsOneFreshSnapshot(t *testing.T) {
	dashboard := readTestDashboard(t, "campaigns.json")
	if dashboard.Uid != "urnetwork-campaigns" || dashboard.Title != "urnetwork / campaigns" {
		t.Fatalf("uid %q title %q", dashboard.Uid, dashboard.Title)
	}
	fresh := "topk(1, (urnetwork_campaign_snapshot_timestamp_seconds{env=\"$env\",service=\"taskworker\"} > time() - 1200) and (urnetwork_campaign_snapshot_timestamp_seconds{env=\"$env\",service=\"taskworker\"} <= time() + 30))"
	seen := map[string]bool{}
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, metric := range []string{"urnetwork_campaign_signups", "urnetwork_campaign_paid_accounts", "urnetwork_campaign_pro_unpaid_accounts"} {
				if strings.Contains(target.Expr, metric) {
					seen[metric] = true
				}
			}
			if panel.Type == "table" || panel.Type == "stat" && panel.Title != "refresh failures in a row" {
				if !strings.Contains(target.Expr, fresh) {
					t.Errorf("panel %q does not select one fresh snapshot: %s", panel.Title, target.Expr)
				}
			}
			if !strings.Contains(target.Expr, `env="$env"`) || !strings.Contains(target.Expr, `service="taskworker"`) {
				t.Errorf("panel %q is not scoped to the env's taskworker: %s", panel.Title, target.Expr)
			}
		}
	}
	for _, metric := range []string{"urnetwork_campaign_signups", "urnetwork_campaign_paid_accounts", "urnetwork_campaign_pro_unpaid_accounts"} {
		if !seen[metric] {
			t.Errorf("no panel reads %s", metric)
		}
	}
	table := dashboardPanelById(dashboard, 8)
	if table == nil || table.Type != "table" || len(table.Targets) != 3 {
		t.Fatal("missing the per-campaign table")
	}
	for _, label := range []string{"channel", "source", "medium", "campaign", "content"} {
		if !strings.Contains(table.Targets[0].Expr, label) {
			t.Errorf("the table drops the %s label", label)
		}
	}
}
