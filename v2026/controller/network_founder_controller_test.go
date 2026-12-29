package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// Pro (Founder) in the api and the emails (model/network_founder_model.go).
// Pure; the database test of the balance is network_founder_balance_db_test.go.

// Every entry of the subscription details names the plan: Pro, or Pro
// (Founder) while the network holds it.
func TestApplySubscriptionPlanLabel(t *testing.T) {
	result := &SubscriptionDetailsResult{
		Subscriptions: []*SubscriptionDetail{
			{Store: model.SubscriptionMarketStripe, Plan: model.SubscriptionTypeSupporter},
			{Store: model.SubscriptionMarketApple, Plan: model.SubscriptionTypeSupporter},
		},
	}
	applySubscriptionPlanLabel(result, false)
	for _, detail := range result.Subscriptions {
		connect.AssertEqual(t, detail.PlanLabel, "Pro")
		connect.AssertEqual(t, detail.Founder, false)
		connect.AssertEqual(t, detail.Plan, model.SubscriptionTypeSupporter)
	}
	applySubscriptionPlanLabel(result, true)
	for _, detail := range result.Subscriptions {
		connect.AssertEqual(t, detail.PlanLabel, "Pro (Founder)")
		connect.AssertEqual(t, detail.Founder, true)
	}
}

// A Founder's subscription emails name its plan UR Pro (Founder); everyone
// else's keep UR Pro, word for word as before.
func TestSubscriptionEmailsNameTheFounderPlan(t *testing.T) {
	end := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		template Template
		want     string
	}{
		{&SubscriptionPaymentFailedTemplate{AmountDue: 4000, Currency: "usd"}, "We tried to renew your UR Pro subscription"},
		{&SubscriptionPaymentFailedTemplate{AmountDue: 4000, Currency: "usd", Founder: true}, "We tried to renew your UR Pro (Founder) subscription"},
		{&SubscriptionPaymentFailedTemplate{Final: true, AmountDue: 4000, Currency: "usd", Founder: true}, "for your UR Pro (Founder) renewal"},
		{&SubscriptionEndedTemplate{}, "Your UR Pro subscription through Google Play was not renewed"},
		{&SubscriptionEndedTemplate{Founder: true}, "Your UR Pro (Founder) subscription through Google Play was not renewed"},
		{&ProEndingTemplate{TermEndTime: end.Add(-manualPaymentGracePeriod), EndTime: end, Asset: model.SubscriptionMarketZcash}, "Your UR Pro year, paid in Zcash"},
		{&ProEndingTemplate{TermEndTime: end.Add(-manualPaymentGracePeriod), EndTime: end, Asset: model.SubscriptionMarketZcash, Founder: true}, "Your UR Pro (Founder) year, paid in Zcash"},
	} {
		_, bodyHtml, bodyText, err := RenderEmailTemplate(c.template)
		if err != nil {
			t.Fatal(err)
		}
		normalText := strings.Join(strings.Fields(bodyText), " ")
		if !strings.Contains(normalText, c.want) || !strings.Contains(bodyHtml, c.want) {
			t.Errorf("%s lacks %q:\n%s", c.template.Name(), c.want, normalText)
		}
	}
	subject, _, _, err := RenderEmailTemplate(&SubscriptionEndedTemplate{Founder: true})
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, subject, "Your UR Pro (Founder) subscription ended")
	// a data plan's notice never names a Pro plan
	subject, _, _, err = RenderEmailTemplate(&SubscriptionEndedTemplate{DataOnly: true, Founder: true})
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, subject, "Your URnetwork data subscription ended")
}
