//go:build sidecar_pending

package controller

// A compute tier set to end on Stripe's page, and what a choice of a plan makes of it (DESIGN-COMPUTE §48.6): it renews
// again, as the tier chosen, and nothing is paid that the choice would not have cost before. Against the fake Stripe.

import (
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
)

// The payer sets subscriptionId to end with its month, on Stripe's page, and the event comes.
func (self *testComputePayOnce) endAtPeriodEnd(subscriptionId string) {
	self.t.Helper()
	if err := self.rail.EndSubscriptionAtPeriodEnd(subscriptionId, true); err != nil {
		self.t.Fatal(err)
	}
	self.deliver(false, "customer.subscription.updated")
	self.requireEnds("cancelled", subscriptionId, true, model.ComputeTierStateEnding)
}

// Whether Stripe ends subscriptionId with its month, and the state recorded of the network's tier.
func (self *testComputePayOnce) requireEnds(step string, subscriptionId string, ends bool, state model.ComputeTierState) {
	self.t.Helper()
	row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
	if held := self.rail.Subscription(subscriptionId)["cancel_at_period_end"]; held != ends || err != nil || row == nil || row.State != state {
		self.t.Fatalf("%s: Stripe ends the plan with its month: %v, want %t; it is recorded as %+v, %v, want %s", step, held, ends, row, err, state)
	}
}

// A tier set to end renews again once its payer chooses a plan: the same one for nothing, a smaller one from the renewal,
// a larger one for the difference. Another member's choice, and one the card does not pay, leave it ending; and a tier
// that renews is not asked of Stripe again. The month after is billed as the last one chosen.
func TestComputeTierSetToEndRenewsOnceChosenAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "set-to-end")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		const updates = "POST /v1/subscriptions/{id}"
		tierId, month := self.buy(pro), testComputePayOnceCents(pro)
		self.clock.Advance(10 * 24 * time.Hour)

		self.endAtPeriodEnd(tierId)
		sent := self.rail.RequestCount(updates)
		for _, tier := range []sidecar.ComputeTier{pro, ultra} {
			if answer := self.ask(self.otherId, tier, tierId); !answer.Held || answer.Changed {
				tb.Fatalf("another member's choice of %s: %+v", tier.Name(), answer)
			}
		}
		if asked := self.rail.RequestCount(updates) - sent; asked != 0 {
			tb.Fatalf("another member's choices changed the plan %d times", asked)
		}
		self.requireEnds("another member's choice", tierId, true, model.ComputeTierStateEnding)

		for range 2 {
			self.change(pro, tierId)
		}
		if asked := self.rail.RequestCount(updates) - sent; asked != 1 {
			tb.Fatalf("the same plan chosen twice was asked of Stripe %d times, want once", asked)
		}
		self.deliver(false, "customer.subscription.updated")
		self.requireEnds("the same plan", tierId, false, model.ComputeTierStateActive)
		self.requireRenews(tierId, "the same plan", pro)
		self.requirePaid(tierId, "the same plan", month)

		self.endAtPeriodEnd(tierId)
		self.change(mini, tierId)
		self.deliver(false, "customer.subscription.updated")
		self.requireEnds("a smaller plan", tierId, false, model.ComputeTierStateActive)
		self.requireRenews(tierId, "a smaller plan", mini)
		self.requirePaid(tierId, "a smaller plan", month)

		// past what the month was paid at, which takes two updates: neither may lose the end while the card is declined
		self.endAtPeriodEnd(tierId)
		if err := self.rail.SetSubscriptionCard(tierId, testComputePayOnceCard("declines", computetest.FakeStripeCardDeclines)); err != nil {
			tb.Fatal(err)
		}
		if answer := self.ask(self.payerId, ultra, tierId); !answer.Declined || answer.Changed {
			tb.Fatalf("a larger plan on a declined card: %+v", answer)
		}
		self.deliver(false, "customer.subscription.updated")
		self.requireEnds("a declined card", tierId, true, model.ComputeTierStateEnding)
		self.requireRenews(tierId, "a declined card", mini)
		self.requirePaid(tierId, "a declined card", month)
		if err := self.rail.SetSubscriptionCard(tierId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
			tb.Fatal(err)
		}
		difference := self.difference(tierId, pro, ultra)
		self.change(ultra, tierId)
		self.deliver(false, "invoice.paid", "customer.subscription.updated")
		self.requireEnds("a larger plan", tierId, false, model.ComputeTierStateActive)
		self.requirePlan("a larger plan", tierId, ultra, model.ComputeTierStateActive, ultra)
		self.requirePaid(tierId, "a larger plan", month, difference)

		self.advanceToEnd(tierId, 0)
		if _, err := self.rail.RenewSubscription(tierId); err != nil {
			tb.Fatalf("the month after: %v", err)
		}
		self.requirePaid(tierId, "the month after", month, difference, testComputePayOnceCents(ultra))
	})
}

// The end taken back is the one the subscription has, at its period's end or at a time of its own, and Stripe is sent
// one of the two alone, since it refuses both; a subscription set to none is left as it is.
func TestComputeStripeTierRenewsTakesBackTheEndItHas(t *testing.T) {
	const periodEnd = 1_800_000_000
	for _, c := range []struct {
		name         string
		subscription *stripe.Subscription
		atPeriodEnd  bool
		atTime       bool
	}{
		{name: "none", subscription: &stripe.Subscription{}},
		{name: "at its period's end", subscription: &stripe.Subscription{CancelAtPeriodEnd: true, CancelAt: periodEnd}, atPeriodEnd: true},
		{name: "at a time of its own", subscription: &stripe.Subscription{CancelAt: periodEnd}, atTime: true},
	} {
		params := &stripe.SubscriptionUpdateParams{}
		took := computeStripeTierRenews(params, c.subscription)
		atPeriodEnd := params.CancelAtPeriodEnd != nil && !*params.CancelAtPeriodEnd
		atTime := len(params.UnsetFields) == 1 && params.UnsetFields[0] == stripe.SubscriptionUpdateParamsUnsetFieldCancelAt
		if took != (c.atPeriodEnd || c.atTime) || atPeriodEnd != c.atPeriodEnd || atTime != c.atTime || params.CancelAt != nil {
			t.Errorf("an end set %s: took %t, at the period's end %t, at a time %t", c.name, took, atPeriodEnd, atTime)
		}
	}
	for previous, want := range map[string]bool{
		"": false, "{}": false, `{"cancel_at_period_end":false,"cancel_at":null}`: false,
		`{"cancel_at_period_end":true,"cancel_at":1800000000}`: true, `{"cancel_at":1800000000}`: true,
	} {
		if got := computeStripeEndTakenBack([]byte(previous)); got != want {
			t.Errorf("an update from %q: %t, want %t", previous, got, want)
		}
	}
}
