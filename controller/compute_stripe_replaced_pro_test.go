//go:build sidecar_pending

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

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

// A network of testComputePayOnce whose other member pays years of Pro.
type testComputeBesidePro struct {
	*testComputePayOnce
	customerId string
}

// What the other member pays for a year of Pro, in cents.
const testComputeProYearCents = 4000

func newTestComputeBesidePro(t testing.TB, name string) *testComputeBesidePro {
	t.Helper()
	self := &testComputeBesidePro{testComputePayOnce: newTestComputePayOnce(t, name)}
	customerId, err := self.instance.ComputeStripeCustomer(self.ctx, self.networkId, self.otherId)
	if err != nil {
		t.Fatal(err)
	}
	self.customerId = customerId
	return self
}

// The other member pays a year of Pro ago, and Pro's own handler credits its invoice: its subscription and its event.
func (self *testComputeBesidePro) payPro(ago time.Duration) (string, *StripeWebhookArgs) {
	self.t.Helper()
	start := self.clock.Now().Add(-ago)
	proId, invoiceId, err := self.rail.AddYearlySubscription(self.customerId, "prod_pro", testComputeProYearCents, map[string]string{
		stripeMetadataNetworkId: self.networkId.String(), stripeMetadataProPayer: self.otherId.String(),
	}, testComputePayOnceCard("pro page", computetest.FakeStripeCardSucceeds), start)
	if err != nil {
		self.t.Fatal(err)
	}
	sent := self.rail.Events().Last("invoice.paid")
	self.delivered[sent.Id] = true
	event := &StripeWebhookArgs{}
	if err := json.Unmarshal(sent.Body, event); err != nil {
		self.t.Fatal(err)
	}
	end := start.AddDate(1, 0, 0)
	server.Tx(self.ctx, func(tx server.PgTx) {
		credited, err := stripeCreditInvoicePaidInTx(tx, self.ctx, &stripeInvoiceCredit{
			networkId: self.networkId, subscriptionId: proId, startTime: start, paidEndTime: end, endTime: end.Add(24 * time.Hour),
		}, &StripeEventInvoiceObject{Id: invoiceId}, model.UsdToNanoCents(testComputeProYearCents/100))
		if err != nil || !credited {
			self.t.Fatalf("the Pro year: %t %v", credited, err)
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	return proId, event
}

// Pro's paid invoice comes, after Pro's own handler has credited it.
func (self *testComputeBesidePro) tellPro(event *StripeWebhookArgs) {
	self.t.Helper()
	if handled, _, err := self.instance.Webhook(self.ctx, event); err != nil || handled {
		self.t.Fatalf("compute's branch took Pro's invoice from Pro's handler: %t %v", handled, err)
	}
	if err := self.instance.proPaid(self.ctx, event); err != nil {
		self.t.Fatal(err)
	}
}

// Pro's subscription is status, refunds were made in all, and its windows open are open.
func (self *testComputeBesidePro) requirePro(step string, proId string, status string, refunds int, open int) {
	self.t.Helper()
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
		self.t.Fatalf("%s: Pro is %v with %d windows open and %d refunds, want %s, %d and %d", step, got, windows, refunded, status, open, refunds)
	}
	if !model.IsProNetworkFresh(self.ctx, self.networkId) {
		self.t.Fatalf("%s: the network has no Pro", step)
	}
}

// A page of Pro's own Checkout can stay open while the network takes a compute tier, and be paid after it. The tier
// includes Pro, so that payment is given back whole and nothing of it renews, however often its event comes, also where
// the first delivery got no further than the cancellation. Pro paid before the tier, whose event comes again after it, was
// credited as the tier replaced it and is refunded nothing. Beside a tier that is ending, Pro runs on.
func TestComputeTierGivesBackProPaidBesideIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-page")
		before, beforeEvent := self.payPro(0)
		self.tellPro(beforeEvent)
		self.requirePro("Pro with no tier beside it", before, "active", 0, 1)
		tierId := self.buy(sidecar.ComputeTierMini)
		self.tellPro(beforeEvent)
		self.requirePro("Pro the tier replaced, its event again", before, "canceled", 0, 0)
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(before); !prorated || credit != testComputeProYearCents {
			tb.Fatalf("Pro the tier replaced credits %d cents, prorated %t", credit, prorated)
		}

		beside, besideEvent := self.payPro(0)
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
		self.requirePro("Pro paid beside the tier, its refund lost", beside, "canceled", 0, 1)
		for range 2 {
			self.tellPro(besideEvent)
			self.requirePro("Pro paid beside the tier", beside, "canceled", 1, 0)
		}
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(beside); prorated || credit != 0 {
			tb.Fatalf("Pro given back credits %d cents too, prorated %t", credit, prorated)
		}
		self.requirePlan("Pro paid beside the tier", tierId, sidecar.ComputeTierMini, sidecarmodel.ComputeTierStateActive, sidecar.ComputeTierMini)
		self.requirePaid(tierId, "Pro paid beside the tier", testComputePayOnceCents(sidecar.ComputeTierMini))

		self.endAtPeriodEnd(tierId)
		after, afterEvent := self.payPro(0)
		self.tellPro(afterEvent)
		self.requirePro("Pro paid beside a tier that is ending", after, "active", 1, 1)

		// the tier is chosen again and renews, so that year of Pro would pay for what it includes
		self.change(sidecar.ComputeTierMini, tierId)
		self.requirePro("a tier renewing again, before Stripe says so", after, "active", 1, 1)
		self.deliver(false, "customer.subscription.updated")
		self.requirePro("Pro that was to follow a tier renewing again", after, "canceled", 2, 0)
		self.requirePlan("a tier renewing again", tierId, sidecar.ComputeTierMini, sidecarmodel.ComputeTierStateActive, sidecar.ComputeTierMini)
		self.requirePaid(tierId, "a tier renewing again", testComputePayOnceCents(sidecar.ComputeTierMini))
	})
}

// The event that a tier renews again may come only once its next month is paid and recorded. The Pro paid to follow the
// tier, in the month before, is given back whole all the same, and nothing of it is credited.
func TestComputeTierRenewingAgainGivesBackProAfterItsRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-renewed-first")
		tierId, month := self.buy(sidecar.ComputeTierMini), testComputePayOnceCents(sidecar.ComputeTierMini)
		self.endAtPeriodEnd(tierId)
		proId, event := self.payPro(0)
		self.tellPro(event)
		self.requirePro("Pro paid to follow the tier", proId, "active", 0, 1)

		self.change(sidecar.ComputeTierMini, tierId)
		self.advanceToEnd(tierId, 0)
		if _, err := self.rail.RenewSubscription(tierId); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "invoice.paid")
		self.deliver(false, "customer.subscription.updated")
		self.requirePro("a tier renewed before Stripe said that it renews again", proId, "canceled", 1, 0)
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(proId); prorated || credit != 0 {
			tb.Fatalf("Pro given back credits %d cents too, prorated %t", credit, prorated)
		}
		self.requirePaid(tierId, "the month after", month, month)
	})
}

// Pro can be paid while a tier is bought: after its Checkout and before its first invoice's event, so that neither event
// finds the other. Whichever comes last sees both, and Pro is given back, never paid each year beside the tier.
func TestComputeTierGivesBackProPaidAsItIsBought(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-between")
		answer := self.ask(self.payerId, sidecar.ComputeTierMini, "")
		if _, err := self.rail.CompleteCheckout(answer.Session.SessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "checkout.session.completed")
		proId, event := self.payPro(0)
		self.tellPro(event)
		self.requirePro("Pro paid before the tier's invoice came", proId, "active", 0, 1)
		self.deliver(false, "invoice.paid")
		self.requirePro("the tier's invoice after it", proId, "canceled", 1, 0)
		self.tellPro(event)
		self.requirePro("Pro's event again", proId, "canceled", 1, 0)
	})
}

// An event may come days late, and the tier's next month may have begun by then. Pro paid within the tier's first month is
// a payment beside it all the same, refunded and never left as credit on a customer no plan of the network bills.
func TestComputeTierRefundsProWhoseEventCameAMonthLater(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-late")
		tierId := self.buy(sidecar.ComputeTierMini)
		self.advanceToEnd(tierId, time.Hour)
		proId, event := self.payPro(0)
		self.clock.Advance(2 * time.Hour)
		if _, err := self.rail.RenewSubscription(tierId); err != nil {
			tb.Fatal(err)
		}
		// the renewal is recorded and nothing beside it looked at, as where the process ended there
		row, err := sidecarmodel.ComputeTierGet(self.env, self.ctx, self.networkId)
		if err != nil || row == nil {
			tb.Fatalf("the tier: %+v %v", row, err)
		}
		item := self.item(tierId)
		if _, _, err := sidecarcontroller.ComputeMonthlyGrant(self.env, self.ctx, self.instance.deps.Ledger, &sidecarcontroller.ComputeMonthlyGrantRequest{
			NetworkId: self.networkId, PaymentIntentId: "pi_synthetic_second_month", Tier: sidecar.ComputeTierMini, SubscriptionId: tierId,
			PeriodStart: time.Unix(item["current_period_start"].(int64), 0).UTC(), PeriodEnd: time.Unix(item["current_period_end"].(int64), 0).UTC(),
			GrantSettings: self.instance.deps.TierGrant, EnclavePrice: self.instance.deps.TierEnclavePrice,
		}); err != nil {
			tb.Fatal(err)
		}
		if renewed, err := sidecarmodel.ComputeTierGet(self.env, self.ctx, self.networkId); err != nil || !row.PeriodStart.Before(renewed.PeriodStart) {
			tb.Fatalf("the tier's second month: %+v %v", renewed, err)
		}
		self.tellPro(event)
		self.requirePro("Pro whose event came a month later", proId, "canceled", 1, 0)
		if credit, prorated, _, _ := self.rail.SubscriptionCancelCredit(proId); prorated || credit != 0 {
			tb.Fatalf("Pro given back credits %d cents too, prorated %t", credit, prorated)
		}
	})
}

// Stripe pays an invoice first from what it owes the customer, such as the rest of a Pro replaced before, and only then
// from the card. Pro given back gives both back, each where it came from, and once however often its event comes.
func TestComputeTierGivesBackProPaidFromCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-credit")
		self.buy(sidecar.ComputeTierMini)
		client, err := self.instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		const owed, posts = 1500, "POST /v1/customers/{id}/balance_transactions"
		// as a pay-as-you-go block's unspent part is credited (§9.12), which is no Pro given back
		if _, err := client.V1CustomerBalanceTransactions.Create(self.ctx, &stripe.CustomerBalanceTransactionCreateParams{
			Customer: stripe.String(self.customerId), Amount: stripe.Int64(-owed), Currency: stripe.String(computeStripeCurrency),
			Metadata: map[string]string{
				ComputeStripeMetadataRefund: sidecarcontroller.ComputeRefundReasonSelfServe, computeStripeMetadataRefundLot: server.NewId().String(),
			},
		}); err != nil {
			tb.Fatal(err)
		}
		proId, event := self.payPro(0)
		if paid := self.paid(proId); len(paid) != 1 || paid[0] != testComputeProYearCents-owed {
			tb.Fatalf("the card paid %v cents of Pro's year", paid)
		}
		for range 2 {
			self.tellPro(event)
			self.requirePro("Pro paid from credit", proId, "canceled", 1, 0)
			if balance, err := self.rail.CustomerBalance(self.customerId); err != nil || balance != -owed {
				tb.Fatalf("Stripe owes the customer %d cents, %v, want %d", -balance, err, owed)
			}
		}
		if made := self.rail.RequestCount(posts); made != 2 {
			tb.Fatalf("the credit was given back in %d requests", made-1)
		}
		pro, err := client.V1Subscriptions.Retrieve(self.ctx, proId, nil)
		if err != nil || pro.LatestInvoice == nil {
			tb.Fatalf("Pro's invoice: %+v, %v", pro, err)
		}
		credits := self.rail.BalanceCredits(self.customerId)
		if len(credits) != 2 || credits[1].Amount != -owed || credits[1].Metadata[ComputeStripeMetadataRefund] != pro.LatestInvoice.ID ||
			credits[1].Metadata[computeStripeMetadataRefundLot] != "" {
			tb.Fatalf("the customer's credits: %+v", credits)
		}
	})
}

// A payer may dispute the payment of a Pro page before its refund is made, and Stripe refunds no disputed charge: their
// bank gives it back. That Pro's window ends all the same, and the tier's events beside it are no failure for good.
func TestComputeTierEndsProWhosePaymentIsDisputed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-disputed")
		tierId := self.buy(sidecar.ComputeTierMini)
		proId, event := self.payPro(0)
		target, err := url.Parse(self.rail.Url())
		if err != nil {
			tb.Fatal(err)
		}
		pass := httputil.NewSingleHostReverseProxy(target)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"charge_disputed","message":"synthetic"}}`))
				return
			}
			pass.ServeHTTP(w, r)
		}))
		defer proxy.Close()
		self.instance.settings.ApiUrl = proxy.URL
		for range 2 {
			self.tellPro(event)
			self.requirePro("Pro whose payment is disputed", proId, "canceled", 0, 0)
		}
		self.advanceToEnd(tierId, 0)
		if _, err := self.rail.RenewSubscription(tierId); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "invoice.paid")
		self.requirePlan("renewed beside the disputed Pro", tierId, sidecar.ComputeTierMini, sidecarmodel.ComputeTierStateActive, sidecar.ComputeTierMini)
	})
}

// A payer who cancels Pro may write any comment, also the words the server cancels Pro by. Pro paid before the tier keeps
// the year paid for, as any its payer cancelled, and is refunded nothing.
func TestComputeTierRefundsNoProItsPayerCancelled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputeBesidePro(tb, "pro-comment")
		proId, event := self.payPro(24 * time.Hour)
		client, err := self.instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := client.V1Subscriptions.Cancel(self.ctx, proId, &stripe.SubscriptionCancelParams{
			CancellationDetails: &stripe.SubscriptionCancelCancellationDetailsParams{Comment: stripe.String(computeStripeProBeside)},
		}); err != nil {
			tb.Fatal(err)
		}
		self.buy(sidecar.ComputeTierMini)
		self.tellPro(event)
		self.requirePro("Pro its payer cancelled", proId, "canceled", 0, 1)
	})
}
