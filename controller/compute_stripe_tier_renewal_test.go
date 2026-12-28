//go:build sidecar_pending

package controller

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

const testComputeRenewalSubscription = "sub_synthetic_renewal"

// One network's tier subscription at the fake, in a month that began ten days ago.
type testComputeTierRenewal struct {
	t         testing.TB
	instance  *ComputeServerStripe
	fake      *testComputeRenewFake
	env       operator.Env
	networkId server.Id
	payerId   server.Id
	start     time.Time
	end       time.Time
}

func newTestComputeTierRenewal(t testing.TB, tier sidecar.ComputeTier) *testComputeTierRenewal {
	instance, fake, env := newTestComputeRenew(t)
	self := &testComputeTierRenewal{t: t, instance: instance, fake: fake, env: env, networkId: server.NewId(), payerId: server.NewId()}
	self.start = server.NowUtc().AddDate(0, 0, -10).Truncate(time.Second)
	self.end = self.start.AddDate(0, 1, 0)
	// a test makes several, each with a name of its own
	servermodel.Testing_CreateNetwork(context.Background(), self.networkId, "compute-stripe-renewal-"+self.networkId.String()[24:], self.payerId)
	fake.stateLock.Lock()
	defer fake.stateLock.Unlock()
	fake.subscriptionObjects[testComputeRenewalSubscription] = map[string]any{
		"id": testComputeRenewalSubscription, "object": "subscription", "status": "active", "metadata": self.metadata(tier),
	}
	self.month(self.start, self.end)
	return self
}

func (self *testComputeTierRenewal) metadata(tier sidecar.ComputeTier) map[string]any {
	return map[string]any{
		"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": tier.String(),
		"compute_network_id": self.networkId.String(), "compute_member_id": self.payerId.String(),
	}
}

// Has the subscription be in the month from start to end. The caller holds the fake's lock.
func (self *testComputeTierRenewal) month(start time.Time, end time.Time) {
	self.fake.subscriptionObjects[testComputeRenewalSubscription]["items"] = map[string]any{"object": "list", "data": []any{map[string]any{
		"id": "si_synthetic_renewal", "object": "subscription_item", "current_period_start": start.Unix(), "current_period_end": end.Unix(),
	}}}
}

// Sets fields of the subscription.
func (self *testComputeTierRenewal) set(fields map[string]any) {
	self.fake.stateLock.Lock()
	defer self.fake.stateLock.Unlock()
	for key, value := range fields {
		self.fake.subscriptionObjects[testComputeRenewalSubscription][key] = value
	}
}

func (self *testComputeTierRenewal) ask(tier sidecar.ComputeTier, renews sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierRenewalRequest {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return &sidecarcontroller.ComputeStripeTierRenewalRequest{
		NetworkId: self.networkId, MemberId: self.payerId, SubscriptionId: testComputeRenewalSubscription, Tier: tier,
		ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd, RenewsTier: renews,
	}
}

func (self *testComputeTierRenewal) updates() []url.Values {
	self.fake.stateLock.Lock()
	defer self.fake.stateLock.Unlock()
	return append([]url.Values{}, self.fake.updates[testComputeRenewalSubscription]...)
}

// The change made in one update, from the end of the month, and charging nothing: want are the form's fields.
func (self *testComputeTierRenewal) changed(label string, request *sidecarcontroller.ComputeStripeTierRenewalRequest, want map[string]string) {
	self.t.Helper()
	count := len(self.updates())
	answer, err := self.instance.TierAtRenewal(context.Background(), request)
	if err != nil || answer.Moved || answer.Payer || !answer.StartTime.Equal(self.end) {
		self.t.Fatalf("%s: %+v, %v, want it from %s", label, answer, err, self.end)
	}
	updates := self.updates()
	if len(updates) != count+1 {
		self.t.Fatalf("%s: %d updates", label, len(updates)-count)
	}
	form := updates[count]
	for key, value := range map[string]string{
		"proration_behavior": "none", "items[0][id]": "si_synthetic_renewal", "items[0][price_data][product]": testComputeStripeProduct,
		"items[0][price_data][recurring][interval]": "month", "metadata[compute_tier]": request.Tier.String(),
		"metadata[compute_member_id]": self.payerId.String(), "metadata[compute_network_id]": self.networkId.String(),
		"items[0][price_data][unit_amount]": strconv.FormatInt(request.PriceNanoUsd/computeStripeNanoUsdPerCent, 10),
		"metadata[compute_tier_paid_end]":   strconv.FormatInt(self.end.Unix(), 10),
	} {
		if form.Get(key) != value {
			self.t.Errorf("%s: %s = %q, want %q", label, key, form.Get(key), value)
		}
	}
	for key, value := range want {
		if form.Get(key) != value {
			self.t.Errorf("%s: %s = %q, want %q", label, key, form.Get(key), value)
		}
	}
	// the billing date stays, and nothing is invoiced now
	for _, key := range []string{"billing_cycle_anchor", "trial_end", "proration_date"} {
		if form.Has(key) {
			self.t.Errorf("%s: the update has %s", label, key)
		}
	}
}

// Nothing of the subscription moved.
func (self *testComputeTierRenewal) unchanged(label string, request *sidecarcontroller.ComputeStripeTierRenewalRequest) *sidecarcontroller.ComputeStripeTierRenewalAnswer {
	self.t.Helper()
	count := len(self.updates())
	answer, err := self.instance.TierAtRenewal(context.Background(), request)
	if err != nil {
		self.t.Fatalf("%s: %v", label, err)
	}
	if len(self.updates()) != count {
		self.t.Fatalf("%s: the subscription was updated", label)
	}
	return answer
}

// A plan chosen for the next renewal is one update of the subscription's price with no proration, so Stripe invoices
// nothing at it. It can be changed again and taken back, and the metadata goes on naming the tier that was paid for.
func TestComputeStripeTierRenewalChargesNothingNow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierPro)
		toMini := renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
		renewal.changed("Pro to Mini", toMini, map[string]string{"metadata[compute_tier_from]": "pro", "metadata[compute_tier_paid]": "pro"})
		// the same request again, its answer lost
		if answer := renewal.unchanged("asked again", toMini); answer.Moved || !answer.StartTime.Equal(renewal.end) {
			tb.Fatalf("asked again: %+v", answer)
		}
		renewal.changed("Mini to Ultra", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), map[string]string{"metadata[compute_tier_from]": "mini", "metadata[compute_tier_paid]": "pro"})
		renewal.changed("taken back", renewal.ask(sidecar.ComputeTierPro, sidecar.ComputeTierUltra), map[string]string{"metadata[compute_tier_from]": "ultra", "metadata[compute_tier_paid]": "pro"})
		renewal.fake.stateLock.Lock()
		defer renewal.fake.stateLock.Unlock()
		if len(renewal.fake.sessionForms) != 0 || len(renewal.fake.intents) != 0 || len(renewal.fake.cancelled) != 0 {
			tb.Fatalf("%d pages, %d payments, cancelled %v", len(renewal.fake.sessionForms), len(renewal.fake.intents), renewal.fake.cancelled)
		}
	})
}

// What Stripe has now decides: a subscription that renews as another plan than the person saw, one set to end since, one
// that is over and one that is gone are left as they are, as is another member's.
func TestComputeStripeTierRenewalHoldsToWhatThePersonSaw(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierPro)
		if answer := renewal.unchanged("another plan", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini)); !answer.Moved {
			tb.Fatalf("another plan: %+v", answer)
		}
		other := renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
		other.MemberId = server.NewId()
		if answer := renewal.unchanged("another member", other); !answer.Payer {
			tb.Fatalf("another member: %+v", answer)
		}
		gone := renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
		gone.SubscriptionId = "sub_synthetic_gone"
		if answer := renewal.unchanged("a subscription that is gone", gone); !answer.Moved {
			tb.Fatalf("a subscription that is gone: %+v", answer)
		}
		renewal.set(map[string]any{"cancel_at_period_end": true})
		if answer := renewal.unchanged("one set to end", renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)); !answer.Moved {
			tb.Fatalf("one set to end: %+v", answer)
		}
		// seen as ending, it renews again, as the plan it was too
		renewal.changed("the end taken back", renewal.ask(sidecar.ComputeTierPro, 0), map[string]string{"cancel_at_period_end": "false"})
		renewal.set(map[string]any{"cancel_at_period_end": false, "status": "canceled"})
		if answer := renewal.unchanged("one that is over", renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)); !answer.Moved {
			tb.Fatalf("one that is over: %+v", answer)
		}
		// a price that isn't the tier's is refused before Stripe is asked
		cheap := renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierPro)
		cheap.PriceNanoUsd = computeStripeNanoUsdPerCent
		if _, err := renewal.instance.TierAtRenewal(context.Background(), cheap); err == nil {
			tb.Fatal("a tier was sold at another price")
		}
		foreign := renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
		foreign.NetworkId = server.NewId()
		if _, err := renewal.instance.TierAtRenewal(context.Background(), foreign); err == nil {
			tb.Fatal("another network's subscription was changed")
		}
	})
}

// The month ends between the read and the update: the new month was made at the old price, so the change holds from the
// renewal after it, and the metadata says what the new month is paid at.
func TestComputeStripeTierRenewalMeetsTheMonthsEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierPro)
		next := renewal.end.AddDate(0, 1, 0)
		handler, began := renewal.fake.server.Config.Handler, false
		renewal.fake.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/"+testComputeRenewalSubscription {
				renewal.fake.stateLock.Lock()
				if !began {
					began = true
					renewal.month(renewal.end, next)
				}
				renewal.fake.stateLock.Unlock()
			}
			handler.ServeHTTP(w, r)
		})
		answer, err := renewal.instance.TierAtRenewal(context.Background(), renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro))
		if err != nil || answer.Moved || !answer.StartTime.Equal(next) {
			tb.Fatalf("the change: %+v, %v, want it from %s", answer, err, next)
		}
		updates := renewal.updates()
		if len(updates) != 2 {
			tb.Fatalf("%d updates", len(updates))
		}
		for key, value := range map[string]string{
			"metadata[compute_tier]": "mini", "metadata[compute_tier_paid]": "pro", "proration_behavior": "none",
			"metadata[compute_tier_paid_start]": strconv.FormatInt(renewal.end.Unix(), 10), "metadata[compute_tier_paid_end]": strconv.FormatInt(next.Unix(), 10),
		} {
			if updates[1].Get(key) != value {
				tb.Errorf("%s = %q, want %q", key, updates[1].Get(key), value)
			}
		}
	})
}

// A renewal's invoice is made when the month ends and charged about an hour later, with the subscription's metadata as
// it is then. A plan changed within that hour is not what it charged: the month credited is the one whose price was
// paid, and the next renewal is the new plan's. Each is credited once.
func TestComputeStripeRenewalCreditsThePlanItCharged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierPro)
		ctx := context.Background()
		if err := sidecarcontroller.ComputeMonthlySubscribed(renewal.env, ctx, model.DefaultComputeLedgerSettings(), &sidecarcontroller.ComputeMonthlySubscription{
			NetworkId: renewal.networkId, PayerMemberId: renewal.payerId, Tier: sidecar.ComputeTierPro,
			StripeCustomerId: "cus_synthetic_renew", StripeSubscriptionId: testComputeRenewalSubscription,
		}); err != nil {
			tb.Fatal(err)
		}
		for i, month := range []struct {
			// what the metadata says when it is charged, and what it charged
			named sidecar.ComputeTier
			paid  sidecar.ComputeTier
			cents int64
		}{
			{named: sidecar.ComputeTierMini, paid: sidecar.ComputeTierPro, cents: 2999},
			{named: sidecar.ComputeTierUltra, paid: sidecar.ComputeTierMini, cents: 1499},
			{named: sidecar.ComputeTierUltra, paid: sidecar.ComputeTierUltra, cents: 9999},
		} {
			start := renewal.start.AddDate(0, i, 0)
			invoiceId, intentId := "in_synthetic_month_"+strconv.Itoa(i), "pi_synthetic_month_"+strconv.Itoa(i)
			renewal.fake.stateLock.Lock()
			renewal.fake.intents[intentId] = map[string]any{
				"id": intentId, "object": "payment_intent", "status": "succeeded", "amount": month.cents, "currency": "usd",
				"payment_method": map[string]any{"id": "pm_synthetic_renew", "object": "payment_method", "card": map[string]any{"fingerprint": "fp_synthetic_renew"}},
			}
			renewal.fake.invoiceIntent[invoiceId] = intentId
			renewal.fake.stateLock.Unlock()
			event := testComputeRenewEvent("invoice.paid", map[string]any{
				"id": invoiceId, "object": "invoice", "subtotal": month.cents, "currency": "usd", "billing_reason": "subscription_cycle",
				"lines": map[string]any{"object": "list", "data": []any{map[string]any{
					"amount": month.cents, "period": map[string]any{"start": start.Unix(), "end": start.AddDate(0, 1, 0).Unix()},
				}}},
				"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{
					"metadata": renewal.metadata(month.named), "subscription": testComputeRenewalSubscription,
				}},
			})
			for range 2 {
				if handled, _, err := renewal.instance.Webhook(ctx, event); err != nil || !handled {
					tb.Fatalf("month %d: handled %t, %v", i, handled, err)
				}
			}
			lot, err := renewal.instance.lotOf(ctx, intentId)
			if err != nil || lot == nil || lot.AmountNanoUsd != testComputeTierGrantNanoUsd(month.paid, testComputeCpu1HourNanoUsd) {
				tb.Fatalf("month %d, charged %d cents, credited %+v, %v", i, month.cents, lot, err)
			}
			tier, err := model.ComputeTierGet(renewal.env, ctx, renewal.networkId)
			if err != nil || tier == nil || sidecarcontroller.ComputeTierOfLevel(tier.Tier) != month.paid {
				tb.Fatalf("month %d: the plan %+v, %v, want %s", i, tier, err, month.paid.Name())
			}
		}
	})
}

// The subscription alone says which plan waits, so its own event records one whose answer was lost: none where it renews
// as what was paid for, where the month it names is over, and where it is set to end.
func TestComputeStripeTierWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierPro)
		client, err := renewal.instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		waits := func(label string, want sidecar.ComputeTier) {
			tb.Helper()
			subscription, err := client.V1Subscriptions.Retrieve(context.Background(), testComputeRenewalSubscription, nil)
			if err != nil {
				tb.Fatal(err)
			}
			renews, start, ok := computeStripeTierWaits(subscription, renewal.networkId)
			if renews != want || ok != (want != 0) || ok && !start.Equal(renewal.end) {
				tb.Fatalf("%s: %q from %s, %t; want %q", label, renews, start, ok, want)
			}
		}
		waits("no change", 0)
		renewal.changed("Pro to Mini", renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), nil)
		waits("a change", sidecar.ComputeTierMini)
		renewal.set(map[string]any{"cancel_at_period_end": true})
		waits("set to end", 0)
		renewal.set(map[string]any{"cancel_at_period_end": false})
		renewal.fake.stateLock.Lock()
		renewal.month(renewal.end, renewal.end.AddDate(0, 1, 0))
		renewal.fake.stateLock.Unlock()
		waits("the next month", 0)
	})
}
