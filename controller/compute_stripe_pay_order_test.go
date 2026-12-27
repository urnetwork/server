//go:build sidecar_pending

package controller

// The orders a payment of a compute tier can come apart in (DESIGN-COMPUTE §48.6, D-BAL-8; TIER-2, TIER-8), each against
// the fake Stripe: Redis emptied while a page is open or a move under way, an ended plan's events come late or again, its
// payment's word come after its end or beside it, a move cut between its two updates, a change between a month's begin
// and its charge, and a move made in the month's last hour.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

// Loses everything Redis keeps of the network's changes of tier.
func (self *testComputePayOnce) emptyRedis() {
	self.t.Helper()
	if err := self.dropRedis(); err != nil {
		self.t.Fatal(err)
	}
}

func (self *testComputePayOnce) dropRedis() error {
	redis, err := self.env.Redis()
	if err != nil {
		return err
	}
	keys := []string{model.ComputeTierSessionKey(self.networkId), model.ComputeTierAttemptKey(self.networkId), model.ComputeTierLockKey(self.networkId)}
	return redis.Delete(self.ctx, keys)
}

// The payer buys tier at a Checkout and its events come: the subscription.
func (self *testComputePayOnce) buy(tier sidecar.ComputeTier) string {
	self.t.Helper()
	answer := self.ask(self.payerId, tier, "")
	if answer.Session == nil {
		self.t.Fatalf("buying %s: %+v, want a page to pay", tier.Name(), answer)
	}
	if _, err := self.rail.CompleteCheckout(answer.Session.SessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
		self.t.Fatal(err)
	}
	self.deliver(false, "checkout.session.completed", "invoice.paid")
	row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
	if err != nil || row == nil {
		self.t.Fatalf("the plan bought: %+v %v", row, err)
	}
	return row.MarketRef
}

// The payer pays for tier at a Checkout, and no event of it has come: the subscription.
func (self *testComputePayOnce) pay(tier sidecar.ComputeTier) string {
	self.t.Helper()
	answer := self.ask(self.payerId, tier, "")
	if answer.Session == nil {
		self.t.Fatalf("buying %s: %+v, want a page to pay", tier.Name(), answer)
	}
	if _, err := self.rail.CompleteCheckout(answer.Session.SessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
		self.t.Fatal(err)
	}
	event := &StripeWebhookArgs{}
	checkout := &struct {
		Subscription json.RawMessage `json:"subscription"`
	}{}
	if err := json.Unmarshal(self.rail.Events().Last("checkout.session.completed").Body, event); err != nil {
		self.t.Fatal(err)
	}
	if err := json.Unmarshal(event.Data.Object, checkout); err != nil {
		self.t.Fatal(err)
	}
	return stripeIdFromRaw(checkout.Subscription)
}

// No plan of the ended subscriptionId stands, renews or keeps the network's hosted store, and months of those it paid on
// tier are credited, each once.
func (self *testComputePayOnce) requireEnded(step string, subscriptionId string, tier sidecar.ComputeTier, months int) {
	self.t.Helper()
	row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
	if err != nil || row != nil && row.State != model.ComputeTierStateEnded {
		self.t.Fatalf("%s: the ended plan stands as %+v, %v", step, row, err)
	}
	servermodel.Testing_ExpireNetworkStorageHosting(self.networkId)
	if servermodel.GetNetworkStoragePlan(self.ctx, self.networkId).Hosted {
		self.t.Fatalf("%s: the ended plan keeps the network's hosted store", step)
	}
	if renews, err := sidecarcontroller.ComputeAutoRenew(self.env, self.ctx, self.instance.deps.Ledger, self.networkId); err != nil || renews.Monthly.On {
		self.t.Fatalf("%s: the ended plan renews as %+v, %v", step, renews, err)
	}
	grant, grants := testComputeTierGrantNanoUsd(tier, testComputeCpu1HourNanoUsd), self.granted(subscriptionId)
	credited := 0
	for _, amount := range grants {
		if amount == grant {
			credited += 1
		} else if amount != 0 {
			self.t.Fatalf("%s: the paid months credited %v, want %d each", step, grants, grant)
		}
	}
	if credited != months {
		self.t.Fatalf("%s: the paid months credited %v, want %d of them", step, grants, months)
	}
}

// The network's plan and its state are tier's and state's, renewing as next.
func (self *testComputePayOnce) requirePlan(step string, subscriptionId string, tier sidecar.ComputeTier, state model.ComputeTierState, next sidecar.ComputeTier) {
	self.t.Helper()
	self.requireTier(step, subscriptionId, tier)
	row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
	if err != nil || row.State != state {
		self.t.Fatalf("%s: the plan's state is %+v, %v, want %s", step, row, err, state)
	}
	renews, err := sidecarcontroller.ComputeAutoRenew(self.env, self.ctx, self.instance.deps.Ledger, self.networkId)
	if err != nil || !renews.Monthly.On || renews.Monthly.Tier != next {
		self.t.Fatalf("%s: the plan renews as %+v, %v, want %s", step, renews, err, next.Name())
	}
}

// Moves the clock to left before the end of subscriptionId's month.
func (self *testComputePayOnce) advanceToEnd(subscriptionId string, left time.Duration) {
	end := time.Unix(self.item(subscriptionId)["current_period_end"].(int64), 0)
	self.clock.Advance(end.Sub(self.clock.Now()) - left)
}

// Stripe as the instance reaches it from here on, but for the requests cut answers true for, which are answered 503 and
// never come to it.
func (self *testComputePayOnce) cutRequests(cut func(form url.Values) bool) {
	self.t.Helper()
	target, err := url.Parse(self.rail.Url())
	if err != nil {
		self.t.Fatal(err)
	}
	pass := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if form, err := url.ParseQuery(string(body)); err == nil && r.Method == http.MethodPost && cut(form) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		pass.ServeHTTP(w, r)
	}))
	self.t.Cleanup(proxy.Close)
	self.instance.settings.ApiUrl = proxy.URL
}

// Stripe as the instance reaches it from here on, with then run once, between Stripe's first answer to a read of path and
// its coming to the instance.
func (self *testComputePayOnce) afterRead(path string, then func()) {
	self.t.Helper()
	target, err := url.Parse(self.rail.Url())
	if err != nil {
		self.t.Fatal(err)
	}
	ran := atomic.Bool{}
	pass := httputil.NewSingleHostReverseProxy(target)
	pass.ModifyResponse = func(r *http.Response) error {
		if r.Request.Method == http.MethodGet && r.Request.URL.Path == path && ran.CompareAndSwap(false, true) {
			then()
		}
		return nil
	}
	proxy := httptest.NewServer(pass)
	self.t.Cleanup(proxy.Close)
	self.instance.settings.ApiUrl = proxy.URL
}

// A page to pay is open for an hour, and Redis may be emptied within it. The page is still the network's: the same ask is
// answered it, another member's closes it before their own opens, and one paid that nobody heard of is the plan, never
// sold a second time.
func TestComputeTierPageOutlivesRedis(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "page-redis")
		pays := testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)
		first := self.ask(self.payerId, sidecar.ComputeTierPro, "").Session
		self.emptyRedis()
		if again := self.ask(self.payerId, sidecar.ComputeTierPro, "").Session; first == nil || again == nil || again.SessionId != first.SessionId {
			tb.Fatalf("asked again with Redis emptied, Checkout is the page %+v beside %+v", again, first)
		}
		self.emptyRedis()
		other := self.ask(self.otherId, sidecar.ComputeTierPro, "").Session
		if other == nil || other.SessionId == first.SessionId {
			tb.Fatalf("another member's page: %+v", other)
		}
		self.clock.Advance(50 * time.Minute)
		if intentId, err := self.rail.CompleteCheckout(first.SessionId, pays); err == nil {
			tb.Fatalf("the page left open took the payment %s beside another member's", intentId)
		}
		if _, err := self.rail.CompleteCheckout(other.SessionId, pays); err != nil {
			tb.Fatal(err)
		}
		self.emptyRedis()
		sessions := self.rail.RequestCount("POST /v1/checkout/sessions")
		if answer := self.ask(self.payerId, sidecar.ComputeTierUltra, ""); !answer.JustPaid || answer.Session != nil || answer.Changed {
			tb.Fatalf("a tier for a network whose plan is just paid: %+v", answer)
		}
		if answer := self.ask(self.otherId, sidecar.ComputeTierPro, ""); !answer.JustPaid || answer.Session != nil || answer.Changed {
			tb.Fatalf("the plan just paid, asked for again: %+v", answer)
		}
		if opened := self.rail.RequestCount("POST /v1/checkout/sessions") - sessions; opened != 0 {
			tb.Fatalf("the plan paid for was sold again on %d pages", opened)
		}
	})
}

// Stripe sends an event late, or twice. Those of a plan that has ended leave the plan bought since as it is: it stays the
// network's, nothing cancels it, and each payment is credited once. The ended plan was a Checkout's, or one Pro moved to.
func TestComputeTierEventsOfAnEndedPlanChangeNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, fromPro := range []bool{false, true} {
			self := newTestComputePayOnce(tb, map[bool]string{false: "ended-checkout", true: "ended-from-pro"}[fromPro])
			ended := ""
			if fromPro {
				customer, err := self.instance.ComputeStripeCustomer(self.ctx, self.networkId, self.payerId)
				if err != nil {
					tb.Fatal(err)
				}
				ended, err = self.rail.AddSubscription(customer, "prod_pro", 500, map[string]string{
					stripeMetadataNetworkId: self.networkId.String(), stripeMetadataProPayer: self.payerId.String(),
				}, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds))
				if err != nil {
					tb.Fatal(err)
				}
				self.change(sidecar.ComputeTierMini, "")
				self.deliver(false, "invoice.paid", "customer.subscription.updated")
				self.requireTier("moved from Pro", ended, sidecar.ComputeTierMini)
			} else {
				ended = self.buy(sidecar.ComputeTierMini)
			}
			self.clock.Advance(24 * time.Hour)
			if err := self.instance.CancelSubscription(self.ctx, ended); err != nil {
				tb.Fatal(err)
			}
			self.deliver(false, "customer.subscription.deleted")
			bought := self.buy(sidecar.ComputeTierUltra)
			if bought == ended {
				tb.Fatalf("the plan bought again is the ended %s", ended)
			}
			before := len(self.granted(ended)) + len(self.granted(bought))
			self.delivered = map[string]bool{}
			self.deliver(true, "checkout.session.completed", "invoice.paid", "customer.subscription.updated", "customer.subscription.deleted")
			if status := self.rail.Subscription(bought)["status"]; status != "active" {
				tb.Fatalf("from Pro %t: the ended plan's events left the plan bought since %v", fromPro, status)
			}
			self.requirePlan("the ended plan's events again", bought, sidecar.ComputeTierUltra, model.ComputeTierStateActive, sidecar.ComputeTierUltra)
			self.requirePaid(bought, "the ended plan's events again", testComputePayOnceCents(sidecar.ComputeTierUltra))
			if after := len(self.granted(ended)) + len(self.granted(bought)); after != before {
				tb.Fatalf("%d payments before, %d after", before, after)
			}
		}
	})
}

// A plan may end before Stripe's word of its payment comes, or of its Checkout. The month paid is credited, once, in
// whatever order they come, and no plan stands: nothing would end it again, and the network would keep its hosted store.
func TestComputeTierPaidLateOfAnEndedPlanIsNoPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const completed, paid, deleted = "checkout.session.completed", "invoice.paid", "customer.subscription.deleted"
		for i, order := range []struct {
			name string
			// what came before the end, and what came after it, in turn
			before []string
			after  []string
			months int
		}{
			{"all after the end", nil, []string{deleted, completed, paid}, 1},
			{"the payment after the end", []string{completed}, []string{deleted, paid}, 1},
			{"the checkout after the end", []string{paid}, []string{deleted, completed}, 1},
			{"the renewal after the end", []string{completed, paid}, []string{deleted, paid}, 2},
		} {
			self := newTestComputePayOnce(tb, fmt.Sprintf("ended-late-%d", i))
			subscriptionId := self.pay(sidecar.ComputeTierMini)
			for _, kind := range order.before {
				self.deliver(false, kind)
			}
			if order.months == 2 {
				self.advanceToEnd(subscriptionId, 0)
				if _, err := self.rail.RenewSubscription(subscriptionId); err != nil {
					tb.Fatal(err)
				}
			}
			self.clock.Advance(time.Hour)
			if err := self.instance.CancelSubscription(self.ctx, subscriptionId); err != nil {
				tb.Fatal(err)
			}
			for _, kind := range order.after {
				self.deliver(false, kind)
			}
			self.requireEnded(order.name+", told once", subscriptionId, sidecar.ComputeTierMini, order.months)
			self.delivered = map[string]bool{}
			self.deliver(true, completed, paid, "customer.subscription.updated", deleted)
			self.requireEnded(order.name+", told again", subscriptionId, sidecar.ComputeTierMini, order.months)
		}
	})
}

// The payment of a plan that has ended may be heard of last, after that of the plan bought since and before that one's
// Checkout. It is credited, and the plan bought since stays the network's: no other event of it would bring it back.
func TestComputeTierPaidLateLeavesThePlanBoughtSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const completed, paid, deleted = "checkout.session.completed", "invoice.paid", "customer.subscription.deleted"
		self := newTestComputePayOnce(tb, "ended-late-bought")
		ended := self.pay(sidecar.ComputeTierMini)
		self.deliver(false, completed)
		self.clock.Advance(24 * time.Hour)
		if err := self.instance.CancelSubscription(self.ctx, ended); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, deleted)
		bought := self.pay(sidecar.ComputeTierUltra)
		// the last first: the payment of the plan bought since, then the ended one's
		self.deliver(true, paid)
		self.requireTier("the ended plan's payment, heard of last", bought, sidecar.ComputeTierUltra)
		self.deliver(false, completed)
		self.requirePlan("the Checkout of the plan bought since", bought, sidecar.ComputeTierUltra, model.ComputeTierStateActive, sidecar.ComputeTierUltra)
		for _, plan := range []struct {
			subscriptionId string
			tier           sidecar.ComputeTier
		}{{ended, sidecar.ComputeTierMini}, {bought, sidecar.ComputeTierUltra}} {
			want := []int64{testComputeTierGrantNanoUsd(plan.tier, testComputeCpu1HourNanoUsd)}
			if grants := self.granted(plan.subscriptionId); !slices.Equal(grants, want) {
				tb.Fatalf("the month of %s paid credited %v, want %v", plan.tier.Name(), grants, want)
			}
		}
	})
}

// The end of a plan may be heard of while its Checkout's completion or its payment is being recorded: after that event
// saw the subscription run, and before it recorded the plan. The end finds nothing to end then, and the event itself ends
// what it recorded.
func TestComputeTierEndedWhileItIsRecordedIsNoPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const completed, paid, deleted = "checkout.session.completed", "invoice.paid", "customer.subscription.deleted"
		for i, recording := range []struct {
			kind   string
			months int
		}{{completed, 0}, {paid, 1}} {
			self := newTestComputePayOnce(tb, fmt.Sprintf("ended-meanwhile-%d", i))
			subscriptionId := self.pay(sidecar.ComputeTierMini)
			ended := make(chan error, 1)
			self.afterRead("/v1/subscriptions/"+subscriptionId, func() {
				ended <- func() error {
					if err := self.instance.CancelSubscription(self.ctx, subscriptionId); err != nil {
						return err
					}
					event := &StripeWebhookArgs{}
					if err := json.Unmarshal(self.rail.Events().Last(deleted).Body, event); err != nil {
						return err
					}
					_, _, err := self.instance.Webhook(self.ctx, event)
					return err
				}()
			})
			self.deliver(false, recording.kind)
			select {
			case err := <-ended:
				if err != nil {
					tb.Fatalf("%s: the end heard of meanwhile: %v", recording.kind, err)
				}
			default:
				tb.Fatalf("%s: recorded without a look at the subscription", recording.kind)
			}
			self.requireEnded(recording.kind, subscriptionId, sidecar.ComputeTierMini, recording.months)
			self.deliver(false, completed, paid, "customer.subscription.updated", deleted)
			self.requireEnded(recording.kind+", then the others", subscriptionId, sidecar.ComputeTierMini, 1)
		}
	})
}

// The same, and the event that recorded the plan got no further: Stripe sends it again, to a server that sees the
// subscription ended. What its first delivery left recorded is ended then, since no other event will look at it.
func TestComputeTierRecordedAsItEndedIsEndedByTheRepeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const completed, paid, deleted = "checkout.session.completed", "invoice.paid", "customer.subscription.deleted"
		away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer away.Close()
		for i, recording := range []struct {
			kind   string
			months int
		}{{completed, 0}, {paid, 1}} {
			self := newTestComputePayOnce(tb, fmt.Sprintf("ended-cut-%d", i))
			tell := func(kind string) error {
				event := &StripeWebhookArgs{}
				if err := json.Unmarshal(self.rail.Events().Last(kind).Body, event); err != nil {
					return err
				}
				_, _, err := self.instance.Webhook(self.ctx, event)
				return err
			}
			subscriptionId := self.pay(sidecar.ComputeTierMini)
			ended := make(chan error, 1)
			self.afterRead("/v1/subscriptions/"+subscriptionId, func() {
				err := self.instance.CancelSubscription(self.ctx, subscriptionId)
				if err == nil {
					err = tell(deleted)
				}
				// nothing the event asks once it has recorded the plan is answered
				self.instance.settings.ApiUrl = away.URL
				ended <- err
			})
			if err := tell(recording.kind); err == nil {
				tb.Fatalf("%s: recorded to its end with Stripe away", recording.kind)
			}
			select {
			case err := <-ended:
				if err != nil {
					tb.Fatalf("%s: the end heard of meanwhile: %v", recording.kind, err)
				}
			default:
				tb.Fatalf("%s: cut short before it looked at the subscription", recording.kind)
			}
			self.instance.settings.ApiUrl = self.rail.Url()
			renews, err := sidecarcontroller.ComputeAutoRenew(self.env, self.ctx, self.instance.deps.Ledger, self.networkId)
			if err != nil {
				tb.Fatal(err)
			}
			row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
			if err != nil || !renews.Monthly.On && (row == nil || row.State == model.ComputeTierStateEnded) {
				tb.Fatalf("%s: the event cut short recorded no plan: %+v, %+v, %v", recording.kind, renews, row, err)
			}
			self.deliver(false, recording.kind)
			self.requireEnded(recording.kind+", sent again", subscriptionId, sidecar.ComputeTierMini, recording.months)
		}
	})
}

// A move past what the month was paid at is two updates. Cut between them, by a process that died or a Stripe that no
// longer answers, it leaves a price nobody asked for: the subscription's own event puts it back once the move can run no
// more, asked for again first it goes on from there, and either way what is charged is the difference, once.
func TestComputeTierMoveCutShortIsPutBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "cut-short")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		subscriptionId, month := self.buy(pro), testComputePayOnceCents(pro)
		self.clock.Advance(10 * 24 * time.Hour)
		self.change(mini, subscriptionId)
		self.deliver(false, "customer.subscription.updated")
		cutting := true
		self.cutRequests(func(form url.Values) bool {
			return cutting && form.Get("proration_behavior") == computeStripeProrationAlways
		})
		step := func() any {
			return self.rail.Subscription(subscriptionId)["metadata"].(map[string]string)[computeStripeMetadataTierStep]
		}
		cut := func() {
			tb.Helper()
			cutting = true
			product, _ := sidecar.ComputeStoreProductOfTier(nil, ultra)
			answer, err := self.instance.TierCheckout(self.ctx, &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: self.networkId, MemberId: self.payerId, Tier: ultra, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
				ReplacesSubscriptionId: subscriptionId,
			})
			if price := self.item(subscriptionId)["price"].(map[string]any)["unit_amount"]; err == nil || price != month || step() == "" {
				tb.Fatalf("a move cut short: %+v, %v, at %v cents with the mark %v", answer, err, price, step())
			}
			cutting = false
		}
		updated := func() error {
			tb.Helper()
			event := &StripeWebhookArgs{}
			if err := json.Unmarshal(self.rail.Events().Last("customer.subscription.updated").Body, event); err != nil {
				tb.Fatal(err)
			}
			_, _, err := self.instance.Webhook(self.ctx, event)
			return err
		}
		cut()
		if err := updated(); err == nil || step() == "" {
			tb.Fatalf("a move that may still be under way was put back: %v", err)
		}
		self.requirePlan("a move cut short", subscriptionId, pro, model.ComputeTierStateActive, mini)
		self.clock.Advance(self.instance.deps.Ledger.TierChangeLockTime)
		for range 2 {
			if err := updated(); err != nil || step() != "" {
				tb.Fatalf("a move cut short is not put back: %v", err)
			}
		}
		self.requireRenews(subscriptionId, "a move cut short, put back", mini)
		self.requirePlan("a move cut short, put back", subscriptionId, pro, model.ComputeTierStateActive, mini)
		self.requirePaid(subscriptionId, "a move cut short, put back", month)

		// the same move again within the minutes a repeat is one change, cut again, and then asked for once more
		cut()
		upgrade := self.difference(subscriptionId, pro, ultra)
		self.change(ultra, subscriptionId)
		self.requireRenews(subscriptionId, "asked for again", ultra)
		self.requirePaid(subscriptionId, "asked for again", month, upgrade)
		if err := updated(); err != nil || step() != "" {
			tb.Fatalf("the event of the move made after all: %v, the mark %v", err, step())
		}
		self.deliver(false, "invoice.paid")
		self.requirePlan("the move made after all", subscriptionId, ultra, model.ComputeTierStateActive, ultra)
	})
}

// The network's changes are made in turn by a lock in Redis, which Redis may lose. A whole move of another device then
// lands between what a move past the month's price read and its first update. The month's difference is charged once all
// the same: the other device's tier stands, at its own price, and the first is told so, or that it is asked for again.
func TestComputeTierMoveBesideAnotherIsPaidOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "beside")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		subscriptionId, month := self.buy(pro), testComputePayOnceCents(pro)
		self.clock.Advance(10 * 24 * time.Hour)
		self.change(mini, subscriptionId)
		settings := *self.instance.settings
		other := NewComputeServerStripe(&settings, &self.instance.deps)
		request := func(tier sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierRequest {
			product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
			return &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: self.networkId, MemberId: self.payerId, Tier: tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
				ReplacesSubscriptionId: subscriptionId,
			}
		}
		// the other device's move, made whole as the first one's first update is on its way
		crossing := sidecar.ComputeTier(0)
		var crossed *sidecarcontroller.ComputeStripeTierAnswer
		var crossErr error
		self.cutRequests(func(form url.Values) bool {
			if crossing != 0 && form.Get("metadata["+computeStripeMetadataTierStep+"]") != "" {
				tier := crossing
				crossing = 0
				if crossErr = self.dropRedis(); crossErr == nil {
					crossed, crossErr = other.TierCheckout(self.ctx, request(tier))
				}
			}
			return false
		})
		beside := func(tier sidecar.ComputeTier) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
			tb.Helper()
			crossing, crossed, crossErr = tier, nil, nil
			answer, err := self.instance.TierCheckout(self.ctx, request(ultra))
			if crossing != 0 || crossErr != nil || crossed == nil || !crossed.Changed {
				tb.Fatalf("the other device's move to %s: %+v, %v", tier.Name(), crossed, crossErr)
			}
			if step := self.rail.Subscription(subscriptionId)["metadata"].(map[string]string)[computeStripeMetadataTierStep]; step != "" {
				tb.Fatalf("beside a move to %s the plan is left between two tiers since %s", tier.Name(), step)
			}
			self.requireRenews(subscriptionId, "beside a move to "+tier.Name(), tier)
			return answer, err
		}
		if answer, err := beside(pro); err == nil {
			tb.Fatalf("a move beside one to another tier: %+v, want it asked for again", answer)
		}
		self.requirePaid(subscriptionId, "beside a move that charges nothing", month)

		self.change(mini, subscriptionId)
		upgrade := self.difference(subscriptionId, pro, ultra)
		if answer, err := beside(ultra); err != nil || !answer.Changed {
			tb.Fatalf("a move beside the same one: %+v, %v", answer, err)
		}
		self.requirePaid(subscriptionId, "the same move by two devices", month, upgrade)
		self.deliver(false, "invoice.paid", "customer.subscription.updated")
		self.requirePlan("the same move by two devices", subscriptionId, ultra, model.ComputeTierStateActive, ultra)
	})
}

// Stripe charges a renewal's invoice about an hour after the month begins, and copies the subscription's metadata then. A
// change of tier within that hour is the new month's, and the month paid is credited as what it was paid for.
func TestComputeTierRenewalIsCreditedAsWhatItPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "renewal-hour")
		const mini, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierUltra
		grantOf := func(tier sidecar.ComputeTier) int64 {
			return testComputeTierGrantNanoUsd(tier, testComputeCpu1HourNanoUsd)
		}
		subscriptionId := self.buy(ultra)
		self.change(mini, subscriptionId)
		renew := func(tier sidecar.ComputeTier) {
			tb.Helper()
			self.advanceToEnd(subscriptionId, 0)
			invoiceId, err := self.rail.BeginRenewal(subscriptionId)
			if err != nil {
				tb.Fatal(err)
			}
			self.clock.Advance(30 * time.Minute)
			self.change(tier, subscriptionId)
			self.clock.Advance(30 * time.Minute)
			if err := self.rail.FinalizeInvoice(invoiceId); err != nil {
				tb.Fatal(err)
			}
			self.deliver(false, "invoice.paid", "customer.subscription.updated")
		}
		// the downgrade is undone after the renewal: the month is Compute Mini's, and moved up from there
		renew(ultra)
		grants := self.granted(subscriptionId)
		if len(grants) != 3 || grants[0] != grantOf(ultra) || grants[1] != grantOf(mini) || grants[2] <= 0 || grantOf(ultra)-grantOf(mini) <= grants[2] {
			tb.Fatalf("the credits of a downgrade undone after its renewal are %v", grants)
		}
		self.requirePlan("undone after the renewal", subscriptionId, ultra, model.ComputeTierStateActive, ultra)
		// and a downgrade within the hour: the month is Compute Ultra's, paid and credited
		renew(mini)
		grants = self.granted(subscriptionId)
		if len(grants) != 4 || grants[3] != grantOf(ultra) {
			tb.Fatalf("the credits of a month paid at Compute Ultra, moved down before its charge, are %v", grants)
		}
		self.requirePlan("moved down before the charge", subscriptionId, ultra, model.ComputeTierStateActive, mini)
		self.requireRenews(subscriptionId, "moved down before the charge", mini)
	})
}

// A move up credits the part of the month it charges: in the last hour of a month an hour's credits for an hour's price,
// never another month's, and the month it is a part of is the one Stripe bills, whatever day it began.
func TestComputeTierMoveUpCreditsWhatItCharges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "last-hour")
		const mini, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierUltra
		now := self.clock.Now().UTC()
		// a month from the 31st ends on no 31st: a calendar month back from its end is not its start
		self.clock.AdvanceTo(time.Date(now.Year()+1, time.January, 31, 12, 0, 0, 0, time.UTC))
		subscriptionId := self.buy(mini)
		for _, left := range []time.Duration{20 * 24 * time.Hour, time.Hour} {
			self.advanceToEnd(subscriptionId, left)
			paidBefore, charge, credit := self.paid(subscriptionId), self.difference(subscriptionId, mini, ultra), self.moveCredit(subscriptionId, mini, ultra)
			self.change(ultra, subscriptionId)
			self.requirePaid(subscriptionId, "moved up", append(paidBefore, charge)...)
			self.deliver(false, "invoice.paid")
			if grants := self.granted(subscriptionId); grants[len(grants)-1] != credit || credit <= 0 {
				tb.Fatalf("a move up %s before the renewal, for %d cents, credits %v, want %d", left, charge, grants, credit)
			}
			self.requireTier("moved up", subscriptionId, ultra)
			self.change(mini, subscriptionId)
			self.advanceToEnd(subscriptionId, 0)
			if _, err := self.rail.RenewSubscription(subscriptionId); err != nil {
				tb.Fatal(err)
			}
			self.deliver(false, "invoice.paid")
		}
	})
}

// The metadata of a change made before it named its month, or read in the month before, leaves the month's start to be
// counted back from its end. A month that ends on March 31 began on February 28, not on a day of March, or a move within it
// would be credited more than it charged.
func TestComputeTierMoveUpCountsItsMonthBackByTheCalendar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "month-back")
		const mini, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierUltra
		start, end := time.Date(2027, time.February, 28, 12, 0, 0, 0, time.UTC), time.Date(2027, time.March, 31, 12, 0, 0, 0, time.UTC)
		changed := end.AddDate(0, 0, -20)
		part := func(to int64, from int64) int64 {
			return sidecarcontroller.ComputeTierRestOfMonth(to, from, int64(end.Sub(start)), int64(end.Sub(changed)))
		}
		want := part(testComputeTierGrantNanoUsd(ultra, testComputeCpu1HourNanoUsd), testComputeTierGrantNanoUsd(mini, testComputeCpu1HourNanoUsd))
		for _, renewal := range []*computeStripeRenewal{
			{tier: ultra, from: mini, changed: changed},
			{tier: ultra, from: mini, changed: changed, periodStart: time.Date(2027, time.January, 31, 12, 0, 0, 0, time.UTC), periodEnd: start},
		} {
			credit, err := self.instance.tierUpgradeGrant(self.env, self.ctx, renewal, end, part(testComputePayOnceCents(ultra), testComputePayOnceCents(mini)))
			if err != nil || credit != want {
				tb.Fatalf("a move up 20 days before March 31, its month %s to %s, credits %d, %v, want %d", renewal.periodStart, renewal.periodEnd, credit, err, want)
			}
		}
	})
}

// A card that does not pay a move leaves the plan as it is, with no word of a payment that failed; one that does not pay
// the renewal puts it in Stripe's retry, and the failure's event, come again once the month is paid, takes nothing back.
func TestComputeTierFailedPaymentIsTheRenewals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		InstallComputeNotices()
		self := newTestComputePayOnce(tb, "failed-payment")
		// the billing contact is told of want failed payments in all
		requireTold := func(step string, want int) {
			tb.Helper()
			told := 0
			server.Db(self.ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(self.ctx, `
					SELECT count(*) FROM account_message_outbox
					WHERE network_id = $1 AND template_name = 'compute_notice' AND template_json::jsonb->>'Kind' = $2
				`, self.networkId, string(sidecarcontroller.ComputeNoticeMonthlyFailed)).Scan(&told))
			})
			if told != want {
				tb.Fatalf("%s: the billing contact is told of %d failed payments, want %d", step, told, want)
			}
		}
		const mini, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierUltra
		subscriptionId := self.buy(mini)
		if err := self.rail.SetSubscriptionCard(subscriptionId, testComputePayOnceCard("declines", computetest.FakeStripeCardDeclines)); err != nil {
			tb.Fatal(err)
		}
		self.clock.Advance(24 * time.Hour)
		if answer := self.ask(self.payerId, ultra, subscriptionId); !answer.Declined {
			tb.Fatalf("a declined move up: %+v", answer)
		}
		if self.rail.Events().Last("invoice.payment_failed") == nil {
			tb.Fatal("Stripe sent no word of the declined move")
		}
		self.deliver(false, "invoice.payment_failed")
		self.requirePlan("a declined move up", subscriptionId, mini, model.ComputeTierStateActive, mini)
		requireTold("a declined move up", 0)
		self.advanceToEnd(subscriptionId, 0)
		invoiceId, err := self.rail.RenewSubscription(subscriptionId)
		if err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "invoice.payment_failed", "customer.subscription.updated")
		self.requirePlan("a declined renewal", subscriptionId, mini, model.ComputeTierStateRetry, mini)
		requireTold("a declined renewal", 1)
		if err := self.rail.RetryInvoice(invoiceId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
			tb.Fatal(err)
		}
		self.deliver(false, "invoice.paid", "customer.subscription.updated")
		self.requirePlan("the renewal paid", subscriptionId, mini, model.ComputeTierStateActive, mini)
		self.delivered = map[string]bool{}
		self.deliver(true, "invoice.payment_failed")
		self.requirePlan("the failure come again", subscriptionId, mini, model.ComputeTierStateActive, mini)
		requireTold("the failure come again", 1)
	})
}

// Two devices move the plan up at once, each from what it read, and Stripe charges the second from where the first left
// it: nothing for the same tier, the difference left for a higher one. What each invoice charged is what it credits, so
// the credit of the whole move is given once, whatever the second one's metadata says it moved from.
func TestComputeTierMovesThatCrossCreditWhatTheyCharged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		for _, first := range []sidecar.ComputeTier{ultra, pro} {
			self := newTestComputePayOnce(tb, "cross-"+first.String())
			subscriptionId := self.buy(mini)
			self.clock.Advance(10 * 24 * time.Hour)
			settings := *self.instance.settings
			other := NewComputeServerStripe(&settings, &self.instance.deps)
			crossed := false
			var crossErr error
			self.cutRequests(func(form url.Values) bool {
				if !crossed && form.Get("proration_behavior") == computeStripeProrationAlways {
					crossed = true
					if crossErr = self.dropRedis(); crossErr == nil {
						product, _ := sidecar.ComputeStoreProductOfTier(nil, first)
						_, crossErr = other.TierCheckout(self.ctx, &sidecarcontroller.ComputeStripeTierRequest{
							NetworkId: self.networkId, MemberId: self.payerId, Tier: first, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
							ReplacesSubscriptionId: subscriptionId,
						})
					}
				}
				return false
			})
			charges := []int64{testComputePayOnceCents(mini), self.difference(subscriptionId, mini, first), self.difference(subscriptionId, first, ultra)}
			credits := []int64{testComputeTierGrantNanoUsd(mini, testComputeCpu1HourNanoUsd), self.moveCredit(subscriptionId, mini, first), self.moveCredit(subscriptionId, first, ultra)}
			self.change(ultra, subscriptionId)
			if !crossed || crossErr != nil {
				tb.Fatalf("the other device's move to %s: %t, %v", first.Name(), crossed, crossErr)
			}
			self.requirePaid(subscriptionId, "beside a move to "+first.Name(), charges...)
			self.deliver(false, "invoice.paid", "customer.subscription.updated")
			got := self.granted(subscriptionId)
			for i, invoiceId := range self.rail.SubscriptionInvoices(subscriptionId) {
				// an invoice nothing was due of credits, if at all, under its own id
				lot, err := self.instance.lotOf(self.ctx, invoiceId)
				if err != nil {
					tb.Fatal(err)
				}
				if lot != nil {
					got[i] += lot.AmountNanoUsd
				}
			}
			if !slices.Equal(got, credits) {
				tb.Fatalf("beside a move to %s the payments of %v cents credit %v, want %v", first.Name(), charges, got, credits)
			}
			self.requirePlan("beside a move to "+first.Name(), subscriptionId, ultra, model.ComputeTierStateActive, ultra)
		}
	})
}

// A month may end while a move is on its way to Stripe. One past what the month was paid at stops there, its price put
// back, and asked for again it is charged from what the new month was paid at. A move down that lands in a new month finds
// it paid at the price it left, so a move back up charges nothing. A move up that does is charged, and credited, that
// whole month's difference.
func TestComputeTierMoveAsTheMonthEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "month-ends")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		subscriptionId := self.buy(pro)
		self.change(mini, subscriptionId)
		ending := false
		var endErr error
		self.cutRequests(func(form url.Values) bool {
			if ending && form.Get("items[0][price_data][unit_amount]") != "" {
				ending = false
				self.clock.Advance(2 * time.Minute)
				_, endErr = self.rail.RenewSubscription(subscriptionId)
			}
			return false
		})
		// asks for tier a minute before the month ends, and the request reaches Stripe a minute after
		ask := func(tier sidecar.ComputeTier) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
			tb.Helper()
			self.advanceToEnd(subscriptionId, time.Minute)
			ending = true
			product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
			answer, err := self.instance.TierCheckout(self.ctx, &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: self.networkId, MemberId: self.payerId, Tier: tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
				ReplacesSubscriptionId: subscriptionId,
			})
			if ending || endErr != nil {
				tb.Fatalf("the month did not end beside the move to %s: %v", tier.Name(), endErr)
			}
			if step := self.rail.Subscription(subscriptionId)["metadata"].(map[string]string)[computeStripeMetadataTierStep]; step != "" {
				tb.Fatalf("the move to %s left the plan between two tiers since %s", tier.Name(), step)
			}
			return answer, err
		}
		paid := []int64{testComputePayOnceCents(pro), testComputePayOnceCents(mini)}
		if answer, err := ask(ultra); err == nil {
			tb.Fatalf("a move past what an ended month was paid at: %+v, want it asked for again", answer)
		}
		self.requireRenews(subscriptionId, "a move as the month ends", mini)
		self.requirePaid(subscriptionId, "a move as the month ends", paid...)
		paid = append(paid, self.difference(subscriptionId, mini, ultra))
		self.change(ultra, subscriptionId)
		self.requirePaid(subscriptionId, "asked for again", paid...)

		paid = append(paid, testComputePayOnceCents(ultra))
		if answer, err := ask(mini); err != nil || !answer.Changed {
			tb.Fatalf("a move down as the month ends: %+v, %v", answer, err)
		}
		self.requireRenews(subscriptionId, "a move down as the month ends", mini)
		self.change(ultra, subscriptionId)
		self.requirePaid(subscriptionId, "a move back up in a month paid at it", paid...)

		self.change(mini, subscriptionId)
		self.advanceToEnd(subscriptionId, 0)
		if _, err := self.rail.RenewSubscription(subscriptionId); err != nil {
			tb.Fatal(err)
		}
		self.requireRenews(subscriptionId, "the month after", mini)
		if answer, err := ask(ultra); err != nil || !answer.Changed {
			tb.Fatalf("a move up as the month ends: %+v, %v", answer, err)
		}
		self.deliver(false, "invoice.paid", "customer.subscription.updated")
		whole := testComputeTierGrantNanoUsd(ultra, testComputeCpu1HourNanoUsd) - testComputeTierGrantNanoUsd(mini, testComputeCpu1HourNanoUsd)
		if grants := self.granted(subscriptionId); grants[len(grants)-1] <= whole/4*3 || whole < grants[len(grants)-1] {
			tb.Fatalf("a move up as the month ends credits %v, want nearly %d", grants, whole)
		}
		self.requirePlan("a move up as the month ends", subscriptionId, ultra, model.ComputeTierStateActive, ultra)
	})
}
