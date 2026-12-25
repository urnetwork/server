//go:build sidecar_pending

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A yearly Pro a tier replaces is credited for its unused months, so its window ends as the tier's Pro opens and the
// tier's end leaves no Pro behind (§48.6, TIER-8). It is so whether the payer moves the subscription in place or
// another member's Checkout cancels it, and whichever of the Checkout's two events comes first. Pro its payer cancelled
// before, with nothing credited, keeps the year paid for.
func TestComputeTierEndsTheProItReplaced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, _ := newTestComputeRenew(tb)
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		card := &computetest.FakeStripeCard{Label: "replaced pro", Behavior: computetest.FakeStripeCardSucceeds}
		product, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierMini)
		for _, test := range []struct {
			name string
			// another member of the network buys the tier, through Checkout
			other bool
			// the Checkout's events reversed: the invoice's before the session's
			invoiceFirst bool
			// the payer cancelled Pro before the tier
			cancelled bool
			// Pro after the tier's end
			wantPro bool
		}{
			{name: "moved in place"},
			{name: "replaced at checkout", other: true},
			{name: "replaced at checkout, the invoice first", other: true, invoiceFirst: true},
			{name: "cancelled by its payer", cancelled: true, wantPro: true},
		} {
			clock := sidecartest.NewFakeClock(now.AddDate(0, -5, 0))
			stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: test.name, Clock: clock})
			if err != nil {
				tb.Fatal(err)
			}
			defer stores.Close()
			rail := stores.Stripe
			instance.settings.ApiUrl = rail.Url()
			instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
			networkId, payerId, otherId := server.NewId(), server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "replaced-"+networkId.String()[24:], payerId)
			customer, err := instance.ComputeStripeCustomer(ctx, networkId, payerId)
			if err != nil {
				tb.Fatal(err)
			}
			proId, proInvoiceId, err := rail.AddYearlySubscription(customer, "prod_pro", 4000, map[string]string{
				stripeMetadataNetworkId: networkId.String(), stripeMetadataProPayer: payerId.String(),
			}, card, time.Time{})
			if err != nil {
				tb.Fatal(err)
			}
			proStart := clock.Now()
			proEnd := proStart.AddDate(1, 0, 0)
			server.Tx(ctx, func(tx server.PgTx) {
				credited, err := stripeCreditInvoicePaidInTx(tx, ctx, &stripeInvoiceCredit{
					networkId: networkId, subscriptionId: proId, startTime: proStart, paidEndTime: proEnd, endTime: proEnd.Add(24 * time.Hour),
				}, &StripeEventInvoiceObject{Id: proInvoiceId}, model.UsdToNanoCents(40))
				if err != nil || !credited {
					tb.Fatalf("%s: the Pro year: %t %v", test.name, credited, err)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			clock.AdvanceTo(now)
			if test.cancelled {
				request, err := http.NewRequestWithContext(ctx, http.MethodDelete, rail.Url()+"/v1/subscriptions/"+proId, nil)
				if err != nil {
					tb.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+rail.ApiKey())
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					tb.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					tb.Fatalf("%s: the payer's cancel: HTTP %d", test.name, response.StatusCode)
				}
			}
			request := &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: networkId, MemberId: payerId, Tier: product.Tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
			}
			if test.other {
				request.MemberId = otherId
			}
			answer, err := instance.TierCheckout(ctx, request)
			if err != nil || answer.Changed == (test.other || test.cancelled) {
				tb.Fatalf("%s: the tier's checkout: %+v %v", test.name, answer, err)
			}
			kinds := []string{"invoice.paid"}
			if !answer.Changed {
				if _, err := rail.CompleteCheckout(answer.Session.SessionId, card); err != nil {
					tb.Fatal(err)
				}
				kinds = []string{"checkout.session.completed", "invoice.paid"}
				if test.invoiceFirst {
					kinds = []string{"invoice.paid", "checkout.session.completed"}
				}
			}
			open := func(market model.SubscriptionMarket) (transactionIds []string) {
				for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
					if renewal.Market == market {
						transactionIds = append(transactionIds, renewal.TransactionId)
					}
				}
				return transactionIds
			}
			// each event twice, as Stripe may deliver it, and Pro held after every one
			for _, kind := range append(kinds, kinds...) {
				event := &StripeWebhookArgs{}
				if err := json.Unmarshal(rail.Events().Last(kind).Body, event); err != nil {
					tb.Fatal(err)
				}
				if handled, _, err := instance.Webhook(ctx, event); err != nil || !handled {
					tb.Fatalf("%s: %s: %t %v", test.name, kind, handled, err)
				}
				if !model.IsProNetworkFresh(ctx, networkId) {
					tb.Fatalf("%s: a gap in Pro after %s", test.name, kind)
				}
			}
			tierInvoices := open(model.SubscriptionMarketComputeTier)
			if len(tierInvoices) != 1 {
				tb.Fatalf("%s: the tier's Pro periods %v", test.name, tierInvoices)
			}
			if kept := open(model.SubscriptionMarketStripe); (len(kept) == 1) != test.wantPro {
				tb.Fatalf("%s: the replaced Pro's open windows %v", test.name, kept)
			}
			if _, err := ComputeTierEndPro(ctx, tierInvoices...); err != nil {
				tb.Fatal(err)
			}
			if pro := model.IsProNetworkFresh(ctx, networkId); pro != test.wantPro {
				tb.Fatalf("%s: Pro after the tier's end is %t", test.name, pro)
			}
		}
	})
}

// A page of Pro's own Checkout can stay open while the network takes a compute tier, and be paid after it. The tier
// includes Pro, so that payment is given back whole and nothing of it renews, however often its event comes, also where
// the first delivery got no further than the cancellation. Pro paid before the tier, whose event comes again after it, was
// credited as the tier replaced it and is refunded nothing. Beside a tier that is ending, Pro runs on.
func TestComputeTierGivesBackProPaidBesideIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "pro-page")
		card := testComputePayOnceCard("pro page", computetest.FakeStripeCardSucceeds)
		customerId, err := self.instance.ComputeStripeCustomer(self.ctx, self.networkId, self.otherId)
		if err != nil {
			tb.Fatal(err)
		}
		const yearCents = 4000
		// another member pays a year of Pro, and Pro's own handler credits its invoice: its subscription and its event
		payPro := func() (string, *StripeWebhookArgs) {
			tb.Helper()
			proId, invoiceId, err := self.rail.AddYearlySubscription(customerId, "prod_pro", yearCents, map[string]string{
				stripeMetadataNetworkId: self.networkId.String(), stripeMetadataProPayer: self.otherId.String(),
			}, card, time.Time{})
			if err != nil {
				tb.Fatal(err)
			}
			sent := self.rail.Events().Last("invoice.paid")
			self.delivered[sent.Id] = true
			event := &StripeWebhookArgs{}
			if err := json.Unmarshal(sent.Body, event); err != nil {
				tb.Fatal(err)
			}
			start := self.clock.Now()
			end := start.AddDate(1, 0, 0)
			server.Tx(self.ctx, func(tx server.PgTx) {
				credited, err := stripeCreditInvoicePaidInTx(tx, self.ctx, &stripeInvoiceCredit{
					networkId: self.networkId, subscriptionId: proId, startTime: start, paidEndTime: end, endTime: end.Add(24 * time.Hour),
				}, &StripeEventInvoiceObject{Id: invoiceId}, model.UsdToNanoCents(yearCents/100))
				if err != nil || !credited {
					tb.Fatalf("the Pro year: %t %v", credited, err)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			return proId, event
		}
		paid := func(event *StripeWebhookArgs) {
			tb.Helper()
			if handled, _, err := self.instance.Webhook(self.ctx, event); err != nil || handled {
				tb.Fatalf("compute's branch took Pro's invoice from Pro's handler: %t %v", handled, err)
			}
			if err := self.instance.proPaid(self.ctx, event); err != nil {
				tb.Fatal(err)
			}
		}
		// Pro's subscription is status, refunds were made in all, and its windows open are open
		require := func(step string, proId string, status string, refunds int, open int) {
			tb.Helper()
			windows := 0
			for _, renewal := range model.GetActiveSubscriptionRenewals(self.ctx, self.networkId, model.SubscriptionTypeSupporter) {
				if renewal.Market == model.SubscriptionMarketStripe {
					windows += 1
				}
			}
			refunded := 0
			for _, sent := range self.rail.Events().All() {
				if sent.Type == "refund.created" {
					refunded += 1
				}
			}
			if got := self.rail.Subscription(proId)["status"]; got != status || refunded != refunds || windows != open {
				tb.Fatalf("%s: Pro is %v with %d windows open and %d refunds, want %s, %d and %d", step, got, windows, refunded, status, open, refunds)
			}
			if !model.IsProNetworkFresh(self.ctx, self.networkId) {
				tb.Fatalf("%s: the network has no Pro", step)
			}
		}

		before, beforeEvent := payPro()
		paid(beforeEvent)
		require("Pro with no tier beside it", before, "active", 0, 1)
		tierId := self.buy(sidecar.ComputeTierMini)
		paid(beforeEvent)
		require("Pro the tier replaced, its event again", before, "canceled", 0, 0)
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(before); !prorated || credit != yearCents {
			tb.Fatalf("Pro the tier replaced credits %d cents, prorated %t", credit, prorated)
		}

		beside, besideEvent := payPro()
		var refundErr error
		func() {
			// Stripe answers the cancellation, and nothing of the refund
			apiUrl := self.instance.settings.ApiUrl
			defer func() { self.instance.settings.ApiUrl = apiUrl }()
			self.cutRequests(func(form url.Values) bool {
				return form.Get("payment_intent") != ""
			})
			refundErr = self.instance.proPaid(self.ctx, besideEvent)
		}()
		if refundErr == nil {
			tb.Fatal("a refund Stripe never heard of ends the event")
		}
		require("Pro paid beside the tier, its refund lost", beside, "canceled", 0, 1)
		for range 2 {
			paid(besideEvent)
			require("Pro paid beside the tier", beside, "canceled", 1, 0)
		}
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(beside); prorated || credit != 0 {
			tb.Fatalf("Pro given back credits %d cents too, prorated %t", credit, prorated)
		}
		self.requirePlan("Pro paid beside the tier", tierId, sidecar.ComputeTierMini, sidecarmodel.ComputeTierStateActive, sidecar.ComputeTierMini)
		self.requirePaid(tierId, "Pro paid beside the tier", testComputePayOnceCents(sidecar.ComputeTierMini))

		self.endAtPeriodEnd(tierId)
		after, afterEvent := payPro()
		paid(afterEvent)
		require("Pro paid beside a tier that is ending", after, "active", 1, 1)

		// the tier is chosen again and renews, so that year of Pro would pay for what it includes
		self.change(sidecar.ComputeTierMini, tierId)
		require("a tier renewing again, before Stripe says so", after, "active", 1, 1)
		self.deliver(false, "customer.subscription.updated")
		require("Pro that was to follow a tier renewing again", after, "canceled", 2, 0)
		self.requirePlan("a tier renewing again", tierId, sidecar.ComputeTierMini, sidecarmodel.ComputeTierStateActive, sidecar.ComputeTierMini)
		self.requirePaid(tierId, "a tier renewing again", testComputePayOnceCents(sidecar.ComputeTierMini))
	})
}
