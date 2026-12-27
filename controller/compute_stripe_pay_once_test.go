//go:build sidecar_pending

package controller

// One payment for one change of a compute tier on Stripe, whatever is lost, repeated or crossed (DESIGN-COMPUTE §48.6,
// D-BAL-8; TIER-2, TIER-8), against the fake Stripe that invoices as Stripe does: a change of price is prorated from the
// price the subscription has, never from what was paid for its period, and a second subscription is a second payment.
// Each test drives the requests of the network's members and hands compute's webhook the fake's events when, and in the
// order, it chooses.

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

// A network whose payer and another billing member buy and change its tier.
type testComputePayOnce struct {
	t         testing.TB
	ctx       context.Context
	instance  *ComputeServerStripe
	env       operator.Env
	rail      *computetest.FakeStripe
	clock     *sidecartest.FakeClock
	networkId server.Id
	payerId   server.Id
	otherId   server.Id
	// the fake's events handed to the webhook
	delivered map[string]bool
}

// A network with no tier on a fake Stripe, whose clock is the ledger's.
func newTestComputePayOnce(t testing.TB, name string) *testComputePayOnce {
	instance, _, env := newTestComputeRenew(t)
	envClock, err := env.Clock()
	if err != nil {
		t.Fatal(err)
	}
	clock := envClock.(*sidecartest.FakeClock)
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: name, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stores.Close() })
	instance.settings.ApiUrl = stores.Stripe.Url()
	instance.deps.ApiKey = func() (string, error) { return stores.Stripe.ApiKey(), nil }
	self := &testComputePayOnce{
		t: t, ctx: context.Background(), instance: instance, env: env, rail: stores.Stripe, clock: clock,
		networkId: server.NewId(), payerId: server.NewId(), otherId: server.NewId(), delivered: map[string]bool{},
	}
	servermodel.Testing_CreateNetwork(self.ctx, self.networkId, name+"-"+self.networkId.String()[24:], self.payerId)
	return self
}

// A card of the fake Stripe that pays or fails by behavior.
func testComputePayOnceCard(label string, behavior computetest.FakeStripeCardBehavior) *computetest.FakeStripeCard {
	return &computetest.FakeStripeCard{Label: label, Behavior: behavior}
}

// memberId asks for tier; replaces is the subscription the network's row names, "" while none is recorded.
func (self *testComputePayOnce) ask(memberId server.Id, tier sidecar.ComputeTier, replaces string) *sidecarcontroller.ComputeStripeTierAnswer {
	self.t.Helper()
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	answer, err := self.instance.TierCheckout(self.ctx, &sidecarcontroller.ComputeStripeTierRequest{
		NetworkId: self.networkId, MemberId: memberId, Tier: tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
		ReplacesSubscriptionId: replaces,
	})
	if err != nil {
		self.t.Fatalf("asking for %s: %v", tier.Name(), err)
	}
	return answer
}

// The same, which must change the subscription Stripe holds and open no Checkout.
func (self *testComputePayOnce) change(tier sidecar.ComputeTier, replaces string) {
	self.t.Helper()
	if answer := self.ask(self.payerId, tier, replaces); !answer.Changed || answer.Session != nil {
		self.t.Fatalf("asking for %s: %+v, want the plan changed in place", tier.Name(), answer)
	}
}

// Hands the webhook each event of kinds it has not had, the last first where reversed says so, and each twice.
func (self *testComputePayOnce) deliver(reversed bool, kinds ...string) {
	self.t.Helper()
	events := slices.Clone(self.rail.Events().All())
	if reversed {
		slices.Reverse(events)
	}
	for _, sent := range events {
		if self.delivered[sent.Id] || !slices.Contains(kinds, sent.Type) {
			continue
		}
		self.delivered[sent.Id] = true
		event := &StripeWebhookArgs{}
		if err := json.Unmarshal(sent.Body, event); err != nil {
			self.t.Fatal(err)
		}
		for range 2 {
			if handled, _, err := self.instance.Webhook(self.ctx, event); err != nil || !handled {
				self.t.Fatalf("%s: handled %t, %v", sent.Type, handled, err)
			}
		}
	}
}

// What the paid invoices of subscriptionId charged, in cents, in order.
func (self *testComputePayOnce) paid(subscriptionId string) []int64 {
	cents := []int64{}
	for _, invoiceId := range self.rail.SubscriptionInvoices(subscriptionId) {
		if invoice := self.rail.Invoice(invoiceId); invoice["status"] == "paid" {
			cents = append(cents, invoice["amount_paid"].(int64))
		}
	}
	return cents
}

// Fails the case where the subscription's payments so far are not want, in cents and in order.
func (self *testComputePayOnce) requirePaid(subscriptionId string, step string, want ...int64) {
	self.t.Helper()
	if got := self.paid(subscriptionId); !slices.Equal(got, want) {
		self.t.Fatalf("%s: the subscription's payments are %v cents, want %v", step, got, want)
	}
}

// A month of tier, in cents.
func testComputePayOnceCents(tier sidecar.ComputeTier) int64 {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return product.PriceNanoUsd / computeStripeNanoUsdPerCent
}

// The subscription's one item as the fake Stripe holds it.
func (self *testComputePayOnce) item(subscriptionId string) map[string]any {
	return self.rail.Subscription(subscriptionId)["items"].(map[string]any)["data"].([]any)[0].(map[string]any)
}

// The difference of two tiers' prices for the rest of subscriptionId's period, in cents.
func (self *testComputePayOnce) difference(subscriptionId string, from sidecar.ComputeTier, to sidecar.ComputeTier) int64 {
	item := self.item(subscriptionId)
	start, end := time.Unix(item["current_period_start"].(int64), 0), time.Unix(item["current_period_end"].(int64), 0)
	period, unused := end.Sub(start), end.Sub(self.clock.Now())
	cents := new(big.Int).Mul(big.NewInt(testComputePayOnceCents(to)-testComputePayOnceCents(from)), big.NewInt(int64(unused)))
	cents.Add(cents, big.NewInt(int64(period/2)))
	return cents.Quo(cents, big.NewInt(int64(period))).Int64()
}

// What a move made now credits (D-BAL-8): the two tiers' difference for the rest of the period, as the move is charged.
func (self *testComputePayOnce) moveCredit(subscriptionId string, from sidecar.ComputeTier, to sidecar.ComputeTier) int64 {
	item := self.item(subscriptionId)
	start, end := time.Unix(item["current_period_start"].(int64), 0), time.Unix(item["current_period_end"].(int64), 0)
	return sidecarcontroller.ComputeTierRestOfMonth(testComputeTierGrantNanoUsd(to, testComputeCpu1HourNanoUsd),
		testComputeTierGrantNanoUsd(from, testComputeCpu1HourNanoUsd), int64(end.Sub(start)), int64(end.Sub(self.clock.Now().Truncate(time.Millisecond))))
}

// The price Stripe renews subscriptionId at and the tier its metadata names.
func (self *testComputePayOnce) requireRenews(subscriptionId string, step string, tier sidecar.ComputeTier) {
	self.t.Helper()
	price := self.item(subscriptionId)["price"].(map[string]any)["unit_amount"]
	named := self.rail.Subscription(subscriptionId)["metadata"].(map[string]string)[computeStripeMetadataTier]
	if price != testComputePayOnceCents(tier) || named != tier.String() {
		self.t.Fatalf("%s: Stripe renews %v cents as %q, want %s", step, price, named, tier.Name())
	}
}

// The credit subscriptionId's paid invoices gave, each one's lot.
func (self *testComputePayOnce) granted(subscriptionId string) []int64 {
	self.t.Helper()
	client, err := self.instance.client()
	if err != nil {
		self.t.Fatal(err)
	}
	grants := []int64{}
	for _, invoiceId := range self.rail.SubscriptionInvoices(subscriptionId) {
		if self.rail.Invoice(invoiceId)["status"] != "paid" {
			continue
		}
		intentId, err := self.instance.invoiceIntent(self.ctx, client, invoiceId)
		if err != nil {
			self.t.Fatal(err)
		}
		lot, err := self.instance.lotOf(self.ctx, intentId)
		if err != nil {
			self.t.Fatal(err)
		}
		amount := int64(0)
		if lot != nil {
			amount = lot.AmountNanoUsd
		}
		grants = append(grants, amount)
	}
	return grants
}

// Fails the case where the network's row is not tier on subscriptionId.
func (self *testComputePayOnce) requireTier(step string, subscriptionId string, tier sidecar.ComputeTier) {
	self.t.Helper()
	row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
	if err != nil || row == nil || row.MarketRef != subscriptionId || row.Tier.String() != tier.String() {
		self.t.Fatalf("%s: the network's tier is %+v, %v, want %s on %s", step, row, err, tier.Name(), subscriptionId)
	}
}

// Pro moved to a tier in place, the answer lost and no event yet: whoever asks again pays nothing more. The payer is
// answered that the plan is changed, within the minutes a repeat is one change and after them, another member that the
// network has a plan, and a further tier moves the same subscription for the difference. The two invoices' events, the
// later first, then record one plan and each payment's credit once.
func TestComputeTierFromProIsPaidOnceWhoeverAsksAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "from-pro-once")
		customer, err := self.instance.ComputeStripeCustomer(self.ctx, self.networkId, self.payerId)
		if err != nil {
			tb.Fatal(err)
		}
		subscriptionId, err := self.rail.AddSubscription(customer, "prod_pro", 500, map[string]string{
			stripeMetadataNetworkId: self.networkId.String(), stripeMetadataProPayer: self.payerId.String(),
		}, testComputePayOnceCard("declines", computetest.FakeStripeCardDeclines))
		if err != nil {
			tb.Fatal(err)
		}
		self.clock.Advance(10 * 24 * time.Hour)
		// a declined card between: nothing is paid, and Pro stays Pro
		if answer := self.ask(self.payerId, sidecar.ComputeTierMini, ""); !answer.Declined {
			tb.Fatalf("a declined move from Pro: %+v", answer)
		}
		self.requirePaid(subscriptionId, "a declined move from Pro")
		if err := self.rail.SetSubscriptionCard(subscriptionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
			tb.Fatal(err)
		}
		self.change(sidecar.ComputeTierMini, "")
		first := self.paid(subscriptionId)
		if len(first) != 1 {
			tb.Fatalf("the move from Pro charged %v", first)
		}
		self.change(sidecar.ComputeTierMini, "")
		self.requirePaid(subscriptionId, "asked again at once", first...)
		redis, err := self.env.Redis()
		if err != nil {
			tb.Fatal(err)
		}
		// past the minutes the change is kept: Stripe's own search finds the plan
		if err := redis.Delete(self.ctx, []string{model.ComputeTierAttemptKey(self.networkId)}); err != nil {
			tb.Fatal(err)
		}
		self.change(sidecar.ComputeTierMini, "")
		if answer := self.ask(self.otherId, sidecar.ComputeTierMini, ""); !answer.Held || answer.Session != nil || answer.Changed {
			tb.Fatalf("another member asking for the plan the payer moved to: %+v", answer)
		}
		self.requirePaid(subscriptionId, "asked again later and by another member", first...)
		self.clock.Advance(24 * time.Hour)
		upgrade := self.difference(subscriptionId, sidecar.ComputeTierMini, sidecar.ComputeTierUltra)
		upgradeCredit := self.moveCredit(subscriptionId, sidecar.ComputeTierMini, sidecar.ComputeTierUltra)
		self.change(sidecar.ComputeTierUltra, "")
		self.requirePaid(subscriptionId, "a further tier", first[0], upgrade)
		self.deliver(true, "invoice.paid", "customer.subscription.updated")
		self.requireTier("the events, the later first", subscriptionId, sidecar.ComputeTierUltra)
		mini := testComputeTierGrantNanoUsd(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		if grants := self.granted(subscriptionId); len(grants) != 2 || !slices.Contains(grants, mini) || !slices.Contains(grants, upgradeCredit) {
			tb.Fatalf("the payments' credits are %v, want Compute Mini's %d and the move's %d", grants, mini, upgradeCredit)
		}
		self.change(sidecar.ComputeTierUltra, subscriptionId)
		self.requirePaid(subscriptionId, "asked again once recorded", first[0], upgrade)
	})
}

// A tier's Checkout is one page to pay. Asked again, by a phone whose answer was lost or another device, it is the same
// page; another tier, or another member, closes it before a page of their own opens; and one paid whose events have not
// come is the network's plan, never sold a second time.
func TestComputeTierCheckoutIsOnePayment(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "checkout-once")
		pays := testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)
		open := func(memberId server.Id, tier sidecar.ComputeTier) string {
			tb.Helper()
			answer := self.ask(memberId, tier, "")
			if answer.Session == nil || answer.Session.Url == "" || answer.Changed || answer.Session.ExpireTime.Before(self.clock.Now().Add(self.instance.settings.CheckoutReuseTime)) {
				tb.Fatalf("asking for %s: %+v, want a page to pay", tier.Name(), answer)
			}
			return answer.Session.SessionId
		}
		closed := func(step string, sessionId string) {
			tb.Helper()
			if intentId, err := self.rail.CompleteCheckout(sessionId, pays); err == nil {
				tb.Fatalf("%s: the page before it still took the payment %s", step, intentId)
			}
		}
		first := open(self.payerId, sidecar.ComputeTierMini)
		if again := open(self.payerId, sidecar.ComputeTierMini); again != first {
			tb.Fatalf("asked again, Checkout is the page %s beside %s", again, first)
		}
		self.clock.Advance(self.instance.settings.CheckoutExpireTime - self.instance.settings.CheckoutReuseTime + time.Minute)
		late := open(self.payerId, sidecar.ComputeTierMini)
		closed("a page about to end", first)
		higher := open(self.payerId, sidecar.ComputeTierUltra)
		closed("another tier", late)
		other := open(self.otherId, sidecar.ComputeTierUltra)
		closed("another member", higher)
		last := open(self.payerId, sidecar.ComputeTierPro)
		closed("the payer again", other)
		if _, err := self.rail.CompleteCheckout(last, pays); err != nil {
			tb.Fatal(err)
		}
		// paid, and nobody heard of it
		for _, memberId := range []server.Id{self.payerId, self.otherId} {
			if answer := self.ask(memberId, sidecar.ComputeTierPro, ""); !answer.JustPaid || answer.Session != nil || answer.Changed {
				tb.Fatalf("asked again for the plan just paid: %+v", answer)
			}
		}
		sessions := self.rail.RequestCount("POST /v1/checkout/sessions")
		self.deliver(true, "invoice.paid", "checkout.session.completed")
		row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
		if err != nil || row == nil {
			tb.Fatalf("the plan paid for: %+v %v", row, err)
		}
		self.requireTier("the plan paid for", row.MarketRef, sidecar.ComputeTierPro)
		self.requirePaid(row.MarketRef, "the plan paid for", testComputePayOnceCents(sidecar.ComputeTierPro))
		self.change(sidecar.ComputeTierPro, row.MarketRef)
		self.requirePaid(row.MarketRef, "asked again once recorded", testComputePayOnceCents(sidecar.ComputeTierPro))
		if opened := self.rail.RequestCount("POST /v1/checkout/sessions") - sessions; opened != 0 {
			tb.Fatalf("the plan paid for was sold again on %d pages", opened)
		}
	})
}

// A month is paid at one price. Moving down pays nothing and leaves the month as it was paid; moving back up to it
// before the renewal pays nothing either, however often, and past it only the difference from what was paid, with that
// difference's credit; a card declined then leaves the smaller plan renewing. The next month, paid at the smaller
// price, is moved up from there.
func TestComputeTierUndoneDowngradeIsNotPaidAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "undone-downgrade")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		pays := testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)
		if _, err := self.rail.CompleteCheckout(self.ask(self.payerId, pro, "").Session.SessionId, pays); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "checkout.session.completed", "invoice.paid")
		row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
		if err != nil || row == nil {
			tb.Fatalf("the plan: %+v %v", row, err)
		}
		subscriptionId, month := row.MarketRef, testComputePayOnceCents(pro)
		self.clock.Advance(10 * 24 * time.Hour)
		for _, tier := range []sidecar.ComputeTier{mini, pro, mini, pro, mini} {
			self.change(tier, subscriptionId)
			self.requireRenews(subscriptionId, "moved within the month to "+tier.Name(), tier)
			self.requirePaid(subscriptionId, "moved within the month to "+tier.Name(), month)
			self.clock.Advance(time.Hour)
		}
		// past what the month was paid at, first with a card that does not pay
		if err := self.rail.SetSubscriptionCard(subscriptionId, testComputePayOnceCard("declines", computetest.FakeStripeCardDeclines)); err != nil {
			tb.Fatal(err)
		}
		if answer := self.ask(self.payerId, ultra, subscriptionId); !answer.Declined || answer.Changed {
			tb.Fatalf("a declined move up: %+v", answer)
		}
		self.requireRenews(subscriptionId, "a declined move up", mini)
		self.requirePaid(subscriptionId, "a declined move up", month)
		if err := self.rail.SetSubscriptionCard(subscriptionId, pays); err != nil {
			tb.Fatal(err)
		}
		upgrade := self.difference(subscriptionId, pro, ultra)
		upgradeCredit := self.moveCredit(subscriptionId, pro, ultra)
		self.change(ultra, subscriptionId)
		self.requirePaid(subscriptionId, "moved past what was paid", month, upgrade)
		for _, tier := range []sidecar.ComputeTier{pro, mini, pro, ultra, mini} {
			self.change(tier, subscriptionId)
			self.requireRenews(subscriptionId, "moved within the month to "+tier.Name(), tier)
		}
		self.requirePaid(subscriptionId, "moved about below what was paid", month, upgrade)
		self.deliver(false, "invoice.paid", "customer.subscription.updated")
		self.requireTier("the month", subscriptionId, ultra)
		proGrant := testComputeTierGrantNanoUsd(pro, testComputeCpu1HourNanoUsd)
		if grants := self.granted(subscriptionId); len(grants) != 2 || grants[0] != proGrant || grants[1] != upgradeCredit {
			tb.Fatalf("the month's credits are %v, want %d and the move's %d", grants, proGrant, upgradeCredit)
		}

		// the next month is Compute Mini's, and a move up in it is paid from there
		end := time.Unix(self.item(subscriptionId)["current_period_end"].(int64), 0)
		self.clock.Advance(end.Sub(self.clock.Now()) + time.Second)
		if _, err := self.rail.RenewSubscription(subscriptionId); err != nil {
			tb.Fatal(err)
		}
		self.clock.Advance(24 * time.Hour)
		next := self.difference(subscriptionId, mini, pro)
		self.change(pro, subscriptionId)
		self.requirePaid(subscriptionId, "the next month", month, upgrade, testComputePayOnceCents(mini), next)
	})
}
