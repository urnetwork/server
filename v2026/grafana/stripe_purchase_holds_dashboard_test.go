package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The api dashboard's card purchase holds and caps row
// (controller/subscription_stripe_card_hold.go and
// controller/subscription_stripe_purchase_limit.go, owner 2026-11-28): the
// card purchase starts refused per hour by entry and reason, beside the holds
// that bursts of declined cards placed per hour by subject, from the api,
// with no identity in the queries. The descriptions name every entry, reason
// and subject the metrics label, and the code each refusal answers.
func TestApiDashboardShowsCardPurchaseHoldsAndCaps(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the api dashboard must remain authenticated")
	}
	row := dashboardPanelById(dashboard, 109)
	refusals := dashboardPanelById(dashboard, 110)
	holds := dashboardPanelById(dashboard, 111)
	if row == nil || refusals == nil || holds == nil {
		t.Fatal("the api dashboard has no card purchase holds and caps panels")
	}
	if row.Type != "row" || row.GridPos.Y+row.GridPos.H != refusals.GridPos.Y {
		t.Fatalf("the holds and caps panels must sit under their row: %+v %+v", row.GridPos, refusals.GridPos)
	}
	if refusals.Type != "timeseries" || len(refusals.Targets) != 1 ||
		refusals.Targets[0].Expr != `sum by (entry, reason) (increase(urnetwork_subscription_stripe_purchase_refusals_total{env="$env",service="api",instance!=""}[1h]))` ||
		refusals.Targets[0].LegendFormat != "{{entry}} {{reason}}" {
		t.Fatalf("the refused card purchase starts must be counted per hour by entry and reason from the api: %+v", refusals)
	}
	if holds.Type != "timeseries" || len(holds.Targets) != 1 ||
		holds.Targets[0].Expr != `sum by (subject) (increase(urnetwork_subscription_stripe_card_holds_total{env="$env",service="api",instance!=""}[1h]))` ||
		holds.Targets[0].LegendFormat != "{{subject}}" {
		t.Fatalf("the card holds must be counted per hour by subject from the api: %+v", holds)
	}
	for _, want := range []string{
		"checkout ", "payment_sheet", "payment_intent ", "pay_data ", "gift",
		"hold_network", "hold_address", "network_hourly", "trial_network", "trial_address", "address, ", "busy",
		"too_many_attempts", "rate_limited", "24 hours",
	} {
		if !strings.Contains(refusals.Description, want) {
			t.Errorf("the refusals panel does not explain %q", want)
		}
	}
	for _, want := range []string{"network, ", "address, ", "24 hours", "48 hours", "never the network it names", "customer portal"} {
		if !strings.Contains(holds.Description, want) {
			t.Errorf("the holds panel does not explain %q", want)
		}
	}
	if refusals.GridPos.Y != holds.GridPos.Y || refusals.GridPos.X+refusals.GridPos.W != holds.GridPos.X {
		t.Fatalf("the refusals and the holds do not share a row: %+v %+v", refusals.GridPos, holds.GridPos)
	}
	for _, panel := range []*testPanel{refusals, holds} {
		for _, forbidden := range []string{"network_id", "customer_id", "address_hash", "email", "intent_id"} {
			if strings.Contains(panel.Targets[0].Expr, forbidden) {
				t.Errorf("panel %d query names %q", panel.Id, forbidden)
			}
		}
	}
}
