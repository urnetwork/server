package controller

// Hermetic tests (no database, no Stripe) of the yearly plan's free trial as
// the prices answer states it (GET /subscription/stripe/prices). The
// Stripe-billed apps print the trial on the plan card before the purchase
// starts, so the prices must carry the number the payment sheet and Checkout
// start the subscription with (stripePlanTrialDays).

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// The prices answer states the yearly plan's trial, the number the payment
// sheet and Checkout start the yearly subscription with. Before, only the pay
// sheet's answer named the trial, after the purchase had started: Windows,
// Linux and the Android Stripe builds printed a 14 of their own, and Apple's
// direct download promised none and said "billed today".
func TestStripePricesStateTheYearlyTrial(t *testing.T) {
	tier := &model.ProPriceTier{Name: model.PriceTierStandard, YearlyUsd: 40, MonthlyUsd: 5}
	result := stripePricesResult(tier, "price_yearly_test", "price_monthly_test", "pk_test")

	if result.YearlyTrialDays != StripeSubscriptionTrialDays {
		t.Fatalf("yearly trial days = %d, want %d", result.YearlyTrialDays, StripeSubscriptionTrialDays)
	}
	if want := stripePlanTrialDays(model.PlanYearly); result.YearlyTrialDays != want {
		t.Fatalf("yearly trial days = %d, the payment sheet and Checkout start %d", result.YearlyTrialDays, want)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(`"yearly_trial_days":%d`, StripeSubscriptionTrialDays); !strings.Contains(string(b), want) {
		t.Fatalf("prices json %s has no %s", b, want)
	}
	// what lets an app offer the year without the trial
	if want := `"yearly_skip_trial":true`; !strings.Contains(string(b), want) {
		t.Fatalf("prices json %s has no %s", b, want)
	}

	// the rest of the answer is the tier's, as before
	if result.Tier != model.PriceTierStandard ||
		result.Currency != model.PriceTierCurrency ||
		result.YearlyPriceId != "price_yearly_test" ||
		result.MonthlyPriceId != "price_monthly_test" ||
		result.YearlyUsd != 40 ||
		result.MonthlyUsd != 5 ||
		result.PublishableKey != "pk_test" ||
		result.OfferEligible ||
		result.OnboardingCouponId != "" ||
		result.Error != nil {
		t.Fatalf("prices = %+v", result)
	}
}

// Only the yearly plan carries the trial. The monthly plan, and anything that
// is not a plan name, start without one (the payment sheet then charges the
// first invoice through a PaymentIntent).
func TestStripePlanTrialDaysYearlyOnly(t *testing.T) {
	cases := []struct {
		plan string
		want int
	}{
		{model.PlanYearly, StripeSubscriptionTrialDays},
		{model.PlanMonthly, 0},
		{"", 0},
		// a Checkout item id is not a plan: Checkout maps it to one first
		{StripeItemProYearly, 0},
	}
	for _, c := range cases {
		if got := stripePlanTrialDays(c.plan); got != c.want {
			t.Errorf("stripePlanTrialDays(%q) = %d, want %d", c.plan, got, c.want)
		}
	}
}
