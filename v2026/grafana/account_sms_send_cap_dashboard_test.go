package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The api dashboard's account SMS send caps row (controller/aws_sms_send_cap.go,
// owner 2026-11-25 and 2026-11-26): the texts the send caps refused, per hour
// by service and cap, from every service that sends one. The description names
// each cap the refusal metric labels, the hourly and the daily ones, and the
// alert the panel backs, and the query names no number or account.
func TestApiDashboardShowsTheAccountSmsSendCapRefusals(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the api dashboard must remain authenticated")
	}
	panel := dashboardPanelById(dashboard, 108)
	if panel == nil {
		t.Fatal("the api dashboard has no account SMS send cap panel")
	}
	if panel.Type != "timeseries" || len(panel.Targets) != 1 ||
		panel.Targets[0].Expr != `sum by (service, cap) (increase(urnetwork_account_message_sms_cap_refusals_total{env="$env",instance!=""}[1h]))` ||
		panel.Targets[0].LegendFormat != "{{service}} {{cap}}" {
		t.Fatalf("the send cap refusals must be counted per hour by service and cap: %+v", panel)
	}
	for _, want := range []string{
		"global, ", "country, ", "global_daily, ", "country_daily, ",
		"trailing hour", "trailing 24 hours", "country ZZ",
		"AccountSmsSendCapRefusals", "warp grafana/alerting/account-sms-send-cap.yml",
		"never the number",
	} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the send cap panel does not explain %q", want)
		}
	}
	for _, forbidden := range []string{"phone", "number", "network_id", "user_auth"} {
		if strings.Contains(panel.Targets[0].Expr, forbidden) {
			t.Errorf("the send cap panel query names %q", forbidden)
		}
	}
}

// The same row's blocked countries panel (controller/aws_sms_blocked_country.go,
// owner 2026-11-25 and 2026-12-05): the texts refused unsent for a blocked
// destination country, per hour by service and source. The description names
// both sources, what an aws refusal means for the list, the code clients see,
// and the drift alert the panel backs, and the query names no number or
// account.
func TestApiDashboardShowsTheAccountSmsBlockedCountryRefusals(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	panel := dashboardPanelById(dashboard, 126)
	if panel == nil {
		t.Fatal("the api dashboard has no account SMS blocked country panel")
	}
	if panel.Type != "timeseries" || len(panel.Targets) != 1 ||
		panel.Targets[0].Expr != `sum by (service, source) (increase(urnetwork_account_message_sms_blocked_refusals_total{env="$env",instance!=""}[1h]))` ||
		panel.Targets[0].LegendFormat != "{{service}} {{source}}" {
		t.Fatalf("the blocked country refusals must be counted per hour by service and source: %+v", panel)
	}
	if row := dashboardPanelById(dashboard, 107); row == nil || !strings.Contains(row.Title, "controller/aws_sms_blocked_country.go") {
		t.Fatalf("the account SMS row does not name the blocked countries: %+v", row)
	}
	for _, want := range []string{
		"list, ", "aws, ", "spent no cap slot", "gave its cap slot back",
		"protect configuration", "add it to the list", "verify_sms_country_blocked",
		"AccountSmsBlockedCountryDrift", "warp grafana/alerting/account-sms-send-cap.yml",
		"never the number",
	} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the blocked country panel does not explain %q", want)
		}
	}
	for _, forbidden := range []string{"phone", "number", "network_id", "user_auth"} {
		if strings.Contains(panel.Targets[0].Expr, forbidden) {
			t.Errorf("the blocked country panel query names %q", forbidden)
		}
	}
}

// The same row's per-country panel (controller/aws_sms_send_cap.go, owner
// 2026-12-05): the texts a destination country's own caps refused, per hour by
// country and cap, beside the cap and blocked country panels. The description
// names both country caps and their values, that they are checked before the
// global ones, the code clients see, and the daily cap alert the panel backs.
func TestApiDashboardShowsTheAccountSmsCountryCapRefusals(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	panel := dashboardPanelById(dashboard, 127)
	if panel == nil {
		t.Fatal("the api dashboard has no account SMS country cap panel")
	}
	if panel.Type != "timeseries" || len(panel.Targets) != 1 ||
		panel.Targets[0].Expr != `sum by (country, cap) (increase(urnetwork_account_message_sms_country_cap_refusals_total{env="$env",instance!=""}[1h]))` ||
		panel.Targets[0].LegendFormat != "{{country}} {{cap}}" {
		t.Fatalf("the country cap refusals must be counted per hour by country and cap: %+v", panel)
	}
	capPanel := dashboardPanelById(dashboard, 108)
	if capPanel == nil || panel.GridPos.Y != capPanel.GridPos.Y {
		t.Fatalf("the country cap panel is not in the account SMS row: %+v", panel.GridPos)
	}
	for _, want := range []string{
		"country, ", "country_daily, ", "3 texts in the trailing hour", "10 texts in the trailing 24 hours",
		"checked before the global ones", "verify_sms_country_rate_limited",
		"AccountSmsCountryDailyCap", "warp grafana/alerting/account-sms-send-cap.yml",
		"never the number",
	} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the country cap panel does not explain %q", want)
		}
	}
	for _, want := range []string{"3 texts in the trailing hour", "10 texts in the trailing 24 hours"} {
		if !strings.Contains(capPanel.Description, want) {
			t.Errorf("the send cap panel does not give the country caps as %q", want)
		}
	}
	for _, forbidden := range []string{"phone", "number", "network_id", "user_auth"} {
		if strings.Contains(panel.Targets[0].Expr, forbidden) {
			t.Errorf("the country cap panel query names %q", forbidden)
		}
	}
}
