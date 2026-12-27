//go:build sidecar_pending

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// Has the fake keep a subscription's metadata as Stripe does: an update's is added to what it has, and a key with an empty
// value is taken off. The fake puts the update's in its place, which an update of the price alone would not outlast. A
// repeat under a key used before is answered from the kept answer and changes nothing. While declines is true, the card
// fails what an update invoices, and the update changes nothing.
func (self *testComputeTierRenewal) keepMetadata(declines *bool) {
	handler := self.fake.server.Config.Handler
	self.fake.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/subscriptions/"+testComputeRenewalSubscription {
			handler.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		w.Header().Set("Content-Type", "application/json")
		if values, _ := url.ParseQuery(string(body)); declines != nil && *declines && values.Get("proration_behavior") == "always_invoice" {
			w.WriteHeader(http.StatusPaymentRequired)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "message": "synthetic"}})
			return
		}
		self.fake.stateLock.Lock()
		had, _ := self.fake.subscriptionObjects[testComputeRenewalSubscription]["metadata"].(map[string]any)
		count := len(self.fake.updates[testComputeRenewalSubscription])
		self.fake.stateLock.Unlock()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		self.fake.stateLock.Lock()
		defer self.fake.stateLock.Unlock()
		if recorder.Code != http.StatusOK || len(self.fake.updates[testComputeRenewalSubscription]) == count {
			w.WriteHeader(recorder.Code)
			w.Write(recorder.Body.Bytes())
			return
		}
		object := maps.Clone(self.fake.subscriptionObjects[testComputeRenewalSubscription])
		metadata := maps.Clone(had)
		given, _ := object["metadata"].(map[string]any)
		for key, value := range given {
			if value == "" {
				delete(metadata, key)
			} else {
				metadata[key] = value
			}
		}
		object["metadata"] = metadata
		self.fake.subscriptionObjects[testComputeRenewalSubscription] = object
		json.NewEncoder(w).Encode(object)
	})
}

// Asks for tier today.
func (self *testComputeTierRenewal) today(tier sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierAnswer {
	self.t.Helper()
	answer, err := self.instance.TierCheckout(context.Background(), testComputeTierMove(self.networkId, self.payerId, testComputeRenewalSubscription, tier))
	if err != nil || answer.Session != nil {
		self.t.Fatalf("%s today: %+v, %v", tier.Name(), answer, err)
	}
	return answer
}

// What Stripe charges at the renewal is tier: the subscription names it, at its price, and is between no two plans.
func (self *testComputeTierRenewal) renewsAs(label string, tier sidecar.ComputeTier) {
	self.t.Helper()
	updates := self.updates()
	self.fake.stateLock.Lock()
	defer self.fake.stateLock.Unlock()
	metadata, _ := self.fake.subscriptionObjects[testComputeRenewalSubscription]["metadata"].(map[string]any)
	price := updates[len(updates)-1].Get("items[0][price_data][unit_amount]")
	if metadata["compute_tier"] != tier.String() || price != testComputeTierCents(tier) || metadata["compute_tier_step"] != nil {
		self.t.Fatalf("%s: it renews as %v at %s cents, step %v; want %s", label, metadata["compute_tier"], price, metadata["compute_tier_step"], tier.Name())
	}
}

func testComputeTierCents(tier sidecar.ComputeTier) string {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return strconv.FormatInt(product.PriceNanoUsd/computeStripeNanoUsdPerCent, 10)
}

// A larger plan waits for the renewal, and a plan is asked for today: Stripe is first given the price that the month was
// paid at, with nothing invoiced, and then invoices the difference from there, once. From the waiting plan's price it would
// invoice nothing, or too little.
func TestComputeStripeTierTodayIsChargedFromWhatWasPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, today := range []sidecar.ComputeTier{sidecar.ComputeTierUltra, sidecar.ComputeTierPro} {
			renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierMini)
			renewal.keepMetadata(nil)
			renewal.changed("Ultra from the renewal", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), map[string]string{"metadata[compute_tier_paid]": "mini"})
			count := len(renewal.updates())
			move := testComputeTierMove(renewal.networkId, renewal.payerId, testComputeRenewalSubscription, today)
			if answer, err := renewal.instance.TierCheckout(context.Background(), move); err != nil || !answer.Changed || answer.Session != nil {
				tb.Fatalf("%s today: %+v, %v", today.Name(), answer, err)
			}
			updates := renewal.updates()[count:]
			if len(updates) != 2 {
				tb.Fatalf("%s today: %d updates, want the paid price and then the plan", today.Name(), len(updates))
			}
			for i, want := range []map[string]string{
				{"proration_behavior": "none", "items[0][price_data][unit_amount]": testComputeTierCents(sidecar.ComputeTierMini), "metadata[compute_tier]": ""},
				{"proration_behavior": "always_invoice", "items[0][price_data][unit_amount]": testComputeTierCents(today), "metadata[compute_tier]": today.String(),
					"metadata[compute_tier_from]": "mini", "metadata[compute_tier_paid]": today.String()},
			} {
				for key, value := range want {
					if got := updates[i].Get(key); got != value {
						tb.Errorf("%s today, update %d: %s = %q, want %q", today.Name(), i, key, got, value)
					}
				}
			}
			// asked again, its answer lost, it charges nothing more
			if answer, err := renewal.instance.TierCheckout(context.Background(), move); err != nil || !answer.Changed {
				tb.Fatalf("%s asked again: %+v, %v", today.Name(), answer, err)
			}
			if again := len(renewal.updates()) - count; again != 2 {
				tb.Fatalf("%s asked again: %d updates in all", today.Name(), again)
			}
		}
	})
}

// A change from the next renewal that Stripe made and nobody recorded is recorded by the subscription's own event, with
// the day it holds from.
func TestComputeStripeTierThatWaitsIsRecordedByItsEvent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierMini)
		renewal.keepMetadata(nil)
		ledger := model.DefaultComputeLedgerSettings()
		if err := sidecarcontroller.ComputeMonthlySubscribed(renewal.env, ctx, ledger, &sidecarcontroller.ComputeMonthlySubscription{
			NetworkId: renewal.networkId, PayerMemberId: renewal.payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_synthetic_renew", StripeSubscriptionId: testComputeRenewalSubscription,
		}); err != nil {
			tb.Fatal(err)
		}
		tier := &model.ComputeTier{
			NetworkId: renewal.networkId, Tier: sidecarcontroller.ComputeTierLevelOf(sidecar.ComputeTierMini), Market: model.ComputeMarketStripe,
			MarketRef: testComputeRenewalSubscription, PeriodStart: renewal.start, PeriodEnd: renewal.end, State: model.ComputeTierStateActive,
		}
		db, err := renewal.env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		if err := db.Tx(ctx, func(tx operator.DbTx) error {
			return model.ComputeTierPutInTx(renewal.env, ctx, tx, tier, server.NowUtc())
		}); err != nil {
			tb.Fatal(err)
		}
		renewal.changed("Ultra from the renewal", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), nil)
		waits := func(label string, want sidecar.ComputeTier) {
			tb.Helper()
			next, start, err := sidecarcontroller.ComputeTierNextOf(renewal.env, ctx, ledger, tier)
			if err != nil || next != want || want != 0 && !start.Equal(renewal.end) {
				tb.Fatalf("%s: %q waits from %s, %v; want %q from %s", label, next, start, err, want, renewal.end)
			}
		}
		waits("not recorded", 0)
		event := testComputeRenewEvent("customer.subscription.updated", map[string]any{
			"id": testComputeRenewalSubscription, "object": "subscription", "status": "active", "metadata": renewal.metadata(sidecar.ComputeTierUltra),
		})
		if handled, _, err := renewal.instance.Webhook(ctx, event); err != nil || !handled {
			tb.Fatalf("the event: handled %t, %v", handled, err)
		}
		waits("the event", sidecar.ComputeTierUltra)
	})
}

// The card is declined for a plan of today while another one waits: nothing is charged, the plan that waited still does, and
// the next try is charged from what the month was paid at all the same.
func TestComputeStripeTierTodayDeclinedLeavesThePlanThatWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierMini)
		declines := false
		renewal.keepMetadata(&declines)
		renewal.changed("Ultra from the renewal", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), nil)
		for _, tier := range []sidecar.ComputeTier{sidecar.ComputeTierPro, sidecar.ComputeTierUltra} {
			declines = true
			if answer := renewal.today(tier); !answer.Declined || answer.Changed {
				tb.Fatalf("%s with a card that fails: %+v", tier.Name(), answer)
			}
			renewal.renewsAs(tier.Name()+" declined", sidecar.ComputeTierUltra)
		}
		for _, form := range renewal.updates() {
			if form.Get("proration_behavior") != "none" {
				tb.Fatalf("something was invoiced: %v", form)
			}
		}
		declines = false
		count := len(renewal.updates())
		if answer := renewal.today(sidecar.ComputeTierUltra); !answer.Changed || answer.Declined {
			tb.Fatalf("with a card that pays: %+v", answer)
		}
		updates := renewal.updates()[count:]
		if len(updates) != 2 || updates[0].Get("items[0][price_data][unit_amount]") != testComputeTierCents(sidecar.ComputeTierMini) ||
			updates[1].Get("proration_behavior") != "always_invoice" || updates[1].Get("metadata[compute_tier_from]") != "mini" {
			tb.Fatalf("with a card that pays: %v", updates)
		}
		renewal.renewsAs("paid", sidecar.ComputeTierUltra)
	})
}

// A plan asked for today, a change from the next renewal in its place, and the first one again, all within minutes: the third
// is made, and not answered from what Stripe kept of the first.
func TestComputeStripeTierTodayIsMadeAgainAfterAChangeAtTheRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		// Ultra is paid: Pro, Ultra kept after all, Pro
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierUltra)
		renewal.keepMetadata(nil)
		renewal.today(sidecar.ComputeTierPro)
		renewal.renewsAs("Pro", sidecar.ComputeTierPro)
		renewal.changed("Ultra kept", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierPro), map[string]string{"metadata[compute_tier_paid]": "ultra"})
		renewal.renewsAs("Ultra kept", sidecar.ComputeTierUltra)
		renewal.today(sidecar.ComputeTierPro)
		renewal.renewsAs("Pro again", sidecar.ComputeTierPro)

		// Mini is paid and Ultra waits: Mini, Ultra at the renewal, Mini
		renewal = newTestComputeTierRenewal(tb, sidecar.ComputeTierMini)
		renewal.keepMetadata(nil)
		renewal.changed("Ultra waits", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), nil)
		renewal.today(sidecar.ComputeTierMini)
		renewal.renewsAs("Mini", sidecar.ComputeTierMini)
		renewal.changed("Ultra waits again", renewal.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), map[string]string{"metadata[compute_tier_paid]": "mini"})
		renewal.today(sidecar.ComputeTierMini)
		renewal.renewsAs("Mini again", sidecar.ComputeTierMini)
		for _, form := range renewal.updates() {
			if form.Get("proration_behavior") != "none" {
				tb.Fatalf("something was invoiced: %v", form)
			}
		}
	})
}

// While a change of today may still run at Stripe, its answer lost, a change from the next renewal changes nothing: what the
// month is paid at isn't known. Once it is over, the change is made. Another subscription's is none of its business.
func TestComputeStripeTierRenewalWaitsForAChangeOfToday(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		renewal := newTestComputeTierRenewal(tb, sidecar.ComputeTierMini)
		renewal.keepMetadata(nil)
		clock, err := renewal.env.Clock()
		if err != nil {
			tb.Fatal(err)
		}
		redis, err := renewal.env.Redis()
		if err != nil {
			tb.Fatal(err)
		}
		begin := func(subscriptionId string) {
			tb.Helper()
			if _, err := model.ComputeTierAttemptBegin(ctx, redis, renewal.networkId, &model.ComputeTierAttempt{
				AttemptId: server.NewId(), SubscriptionId: subscriptionId, From: "mini", To: "ultra", TimeMs: clock.Now().UnixMilli(),
			}, renewal.instance.settings.TierChangeRepeatTime); err != nil {
				tb.Fatal(err)
			}
		}
		toPro := renewal.ask(sidecar.ComputeTierPro, sidecar.ComputeTierMini)
		begin(testComputeRenewalSubscription)
		if answer, err := renewal.instance.TierAtRenewal(ctx, toPro); err == nil || len(renewal.updates()) != 0 {
			tb.Fatalf("while a change may be under way: %+v, %d updates", answer, len(renewal.updates()))
		}
		clock.(*sidecartest.FakeClock).Advance(renewal.instance.deps.Ledger.TierChangeLockTime)
		renewal.changed("once it is over", toPro, map[string]string{"metadata[compute_tier_paid]": "mini"})
		if standing, err := model.ComputeTierAttemptStanding(ctx, redis, renewal.networkId); err != nil || standing != nil {
			tb.Fatalf("the change of today stands: %+v, %v", standing, err)
		}
		begin("sub_synthetic_other")
		renewal.changed("another subscription's", renewal.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), nil)
		if standing, err := model.ComputeTierAttemptStanding(ctx, redis, renewal.networkId); err != nil || standing == nil {
			tb.Fatalf("another subscription's change was ended: %v", err)
		}
	})
}
