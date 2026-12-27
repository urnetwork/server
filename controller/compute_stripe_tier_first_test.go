//go:build sidecar_pending

package controller

// A network's first compute plan is one open page (compute_stripe_tier_first.go; owner decision 1601), and two that were
// paid all the same are one plan that renews and one entry on support's list (compute_stripe_tier_twice.go). Against the
// fake Stripe; the core's own lock is not taken, as where Redis has lost it.

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

const testComputeSessionsRequest = "POST /v1/checkout/sessions"

func (self *testComputePayOnce) request(memberId server.Id, tier sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierRequest {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return &sidecarcontroller.ComputeStripeTierRequest{
		NetworkId: self.networkId, MemberId: memberId, Tier: tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
	}
}

// Stripe as the instance reaches it from here on, but for each ask to close a page: closed is given the page and the
// call that passes the ask on, and where it answers false the answer is lost, as a 503.
func (self *testComputePayOnce) onClose(closed func(sessionId string, pass func()) bool) {
	self.t.Helper()
	target, err := url.Parse(self.rail.Url())
	if err != nil {
		self.t.Fatal(err)
	}
	pass := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, closes := strings.CutSuffix(r.URL.Path, "/expire")
		if !closes {
			pass.ServeHTTP(w, r)
			return
		}
		answer := (*httptest.ResponseRecorder)(nil)
		ask := func() {
			answer = httptest.NewRecorder()
			pass.ServeHTTP(answer, r)
		}
		if !closed(path[strings.LastIndex(path, "/")+1:], ask) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if answer == nil {
			ask()
		}
		w.Header().Set("Content-Type", answer.Header().Get("Content-Type"))
		w.WriteHeader(answer.Code)
		w.Write(answer.Body.Bytes())
	}))
	self.t.Cleanup(proxy.Close)
	self.instance.settings.ApiUrl = proxy.URL
}

func (self *testComputePayOnce) requireJustPaid(step string, memberId server.Id, tier sidecar.ComputeTier) {
	self.t.Helper()
	answer := self.ask(memberId, tier, "")
	if !answer.JustPaid || answer.Session != nil || answer.Changed || answer.Declined || answer.Held {
		self.t.Fatalf("%s: %+v, want that a plan was just paid", step, answer)
	}
}

// Whether the page takes no payment any more.
func (self *testComputePayOnce) requireClosed(step string, sessionId string) {
	self.t.Helper()
	if intentId, err := self.rail.CompleteCheckout(sessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err == nil {
		self.t.Fatalf("%s: the page %s still took the payment %s", step, sessionId, intentId)
	}
}

// A page that Stripe can't be made to say is closed stays the only one: the request fails and nothing opens beside it.
// One that closed although the answer was lost is closed, and the new one opens.
func TestComputeFirstPlanOpensNothingBesideAPageThatMayBeOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "first-uncertain")
		first := self.ask(self.payerId, sidecar.ComputeTierMini, "").Session
		if first == nil {
			tb.Fatal("no page to pay")
		}
		opened := self.rail.RequestCount(testComputeSessionsRequest)
		self.onClose(func(string, func()) bool { return false })
		if answer, err := self.instance.TierCheckout(self.ctx, self.request(self.payerId, sidecar.ComputeTierPro)); err == nil {
			tb.Fatalf("a page beside one that may be open: %+v", answer)
		}
		if got := self.rail.RequestCount(testComputeSessionsRequest); got != opened {
			tb.Fatalf("%d pages were opened beside one that may be open", got-opened)
		}
		if again := self.ask(self.payerId, sidecar.ComputeTierMini, "").Session; again == nil || again.SessionId != first.SessionId {
			tb.Fatalf("the page left open is %+v, want %s", again, first.SessionId)
		}

		self.onClose(func(_ string, pass func()) bool {
			pass()
			return false
		})
		next := self.ask(self.payerId, sidecar.ComputeTierPro, "").Session
		if next == nil || next.SessionId == first.SessionId {
			tb.Fatalf("closed, the answer lost: %+v, want a new page", next)
		}
		self.requireClosed("closed, the answer lost", first.SessionId)
	})
}

// The page is paid between the look and its closing, or before it, and no event has come: whoever asks, for whichever
// tier, is told so. Nothing is sold, and nobody's plan is changed by a request that did not know of it.
func TestComputeFirstPlanJustPaidSellsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "first-just-paid")
		const mini, pro, ultra = sidecar.ComputeTierMini, sidecar.ComputeTierPro, sidecar.ComputeTierUltra
		first := self.ask(self.payerId, mini, "").Session
		if first == nil {
			tb.Fatal("no page to pay")
		}
		opened := self.rail.RequestCount(testComputeSessionsRequest)
		self.onClose(func(sessionId string, _ func()) bool {
			if _, err := self.rail.CompleteCheckout(sessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
				tb.Errorf("paying %s: %v", sessionId, err)
			}
			return true
		})
		self.requireJustPaid("paid as it was to be closed", self.otherId, ultra)
		for _, memberId := range []server.Id{self.payerId, self.otherId} {
			for _, tier := range []sidecar.ComputeTier{mini, ultra} {
				self.requireJustPaid("paid and unheard", memberId, tier)
				self.emptyRedis()
				self.requireJustPaid("paid and unheard, Redis emptied", memberId, tier)
			}
		}
		if got := self.rail.RequestCount(testComputeSessionsRequest); got != opened {
			tb.Fatalf("the plan paid for was sold again on %d pages", got-opened)
		}
		self.deliver(false, "checkout.session.completed", "invoice.paid")
		row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
		if err != nil || row == nil {
			tb.Fatalf("the plan paid for: %+v %v", row, err)
		}
		self.requireTier("the plan paid for", row.MarketRef, mini)
		self.requirePaid(row.MarketRef, "the plan paid for", testComputePayOnceCents(mini))
		if waiting := servermodel.ListPaidTwice(self.ctx, 10); len(waiting) != 0 {
			tb.Fatalf("one plan is on support's list: %+v", waiting)
		}
		// the plan is known now, and moves as any other
		self.change(pro, row.MarketRef)
	})
}

// Two devices ask at one moment and Redis holds no lock: the same offer is one page, and two offers are two pages of
// which one can be paid.
func TestComputeFirstPlanAskedTwiceAtOnceIsOnePage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		type answer struct {
			answer *sidecarcontroller.ComputeStripeTierAnswer
			err    error
		}
		atOnce := func(self *testComputePayOnce, requests ...*sidecarcontroller.ComputeStripeTierRequest) []string {
			tb.Helper()
			answers := make(chan answer, len(requests))
			for _, request := range requests {
				go func() {
					got, err := self.instance.TierCheckout(self.ctx, request)
					answers <- answer{got, err}
				}()
			}
			sessionIds := []string{}
			for range requests {
				got := <-answers
				if got.err != nil || got.answer.Session == nil {
					tb.Fatalf("asked at once: %+v %v, want a page to pay", got.answer, got.err)
				}
				sessionIds = append(sessionIds, got.answer.Session.SessionId)
			}
			return sessionIds
		}
		same := newTestComputePayOnce(tb, "first-at-once")
		request := same.request(same.payerId, sidecar.ComputeTierPro)
		if pages := atOnce(same, request, request, request); len(slices.Compact(pages)) != 1 || same.rail.RequestCount(testComputeSessionsRequest) != 1 {
			tb.Fatalf("the same plan asked for at once is the pages %v", pages)
		}

		other := newTestComputePayOnce(tb, "first-at-once-other")
		pages := atOnce(other, other.request(other.payerId, sidecar.ComputeTierMini), other.request(other.otherId, sidecar.ComputeTierUltra))
		paid := 0
		for _, sessionId := range pages {
			if _, err := other.rail.CompleteCheckout(sessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err == nil {
				paid += 1
			}
		}
		if paid != 1 {
			tb.Fatalf("%d of the pages %v took a payment, want one", paid, pages)
		}
	})
}

// A request that has no turn asks Stripe nothing and opens nothing.
func TestComputeFirstPlanWithoutItsTurnOpensNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newTestComputePayOnce(tb, "first-busy")
		previous := paymentPageSettingsFunc
		defer func() { paymentPageSettingsFunc = previous }()
		paymentPageSettingsFunc = func() *paymentPageSettings {
			settings := defaultPaymentPageSettings()
			settings.WaitTimeout = 200 * time.Millisecond
			return settings
		}
		if err := paymentPageAlone(self.ctx, paymentPageComputePlan, self.networkId, func() {
			if answer, err := self.instance.TierCheckout(self.ctx, self.request(self.payerId, sidecar.ComputeTierPro)); err == nil {
				tb.Fatalf("without its turn: %+v", answer)
			}
		}); err != nil {
			tb.Fatal(err)
		}
		if opened := self.rail.RequestCount(testComputeSessionsRequest); opened != 0 {
			tb.Fatalf("%d pages were opened without a turn", opened)
		}
		if answer := self.ask(self.payerId, sidecar.ComputeTierPro, ""); answer.Session == nil {
			tb.Fatalf("once the turn is over: %+v", answer)
		}
	})
}

// Opens a page for request without a look at the others, as a request whose lock was lost, and pays it: the subscription.
func (self *testComputePayOnce) payUnseen(request *sidecarcontroller.ComputeStripeTierRequest) string {
	self.t.Helper()
	client, err := self.instance.client()
	if err != nil {
		self.t.Fatal(err)
	}
	config, err := self.instance.deps.Config()
	if err != nil {
		self.t.Fatal(err)
	}
	answer, err := self.instance.tierSession(self.ctx, client, config, request)
	if err != nil || answer.Session == nil {
		self.t.Fatalf("a page: %+v %v", answer, err)
	}
	if _, err := self.rail.CompleteCheckout(answer.Session.SessionId, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds)); err != nil {
		self.t.Fatal(err)
	}
	session, err := client.V1CheckoutSessions.Retrieve(self.ctx, answer.Session.SessionId, nil)
	if err != nil || session.Subscription == nil {
		self.t.Fatalf("the page paid: %+v %v", session, err)
	}
	return session.Subscription.ID
}

// The network's other plans whose stores have work to do.
func (self *testComputePayOnce) otherPlans() []*model.ComputeOtherPlan {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	var due []*model.ComputeOtherPlan
	if err := db.Tx(self.ctx, func(tx operator.DbTx) error {
		var err error
		due, err = model.ComputeOtherPlansDueInTx(self.env, self.ctx, tx, self.clock.Now().Add(time.Hour), 100)
		return err
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly); err != nil {
		self.t.Fatal(err)
	}
	return slices.DeleteFunc(due, func(plan *model.ComputeOtherPlan) bool { return plan.NetworkId != self.networkId })
}

// Two first plans were paid in spite of the one page, and their events come in either order, each twice. Both months'
// credit is the network's, one plan renews, the other's renewal is turned off at its period's end, and support finds the
// second payment on their list once, until they have decided. A plan bought to replace the first is not on it.
func TestComputeTwoFirstPlansPaidRenewOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const mini, pro = sidecar.ComputeTierMini, sidecar.ComputeTierPro
		listed := func(self *testComputePayOnce) []*servermodel.PaidTwice {
			return slices.DeleteFunc(servermodel.ListPaidTwice(self.ctx, 100), func(paidTwice *servermodel.PaidTwice) bool { return paidTwice.NetworkId != self.networkId })
		}
		for name, reversed := range map[string]bool{"paid-twice": false, "paid-twice-reversed": true} {
			self := newTestComputePayOnce(tb, name)
			first := self.payUnseen(self.request(self.payerId, mini))
			self.clock.Advance(time.Minute)
			second := self.payUnseen(self.request(self.otherId, pro))
			self.deliver(reversed, "checkout.session.completed", "invoice.paid")

			for subscriptionId, tier := range map[string]sidecar.ComputeTier{first: mini, second: pro} {
				if grants := self.granted(subscriptionId); !slices.Equal(grants, []int64{testComputeTierGrantNanoUsd(tier, testComputeCpu1HourNanoUsd)}) {
					tb.Fatalf("%s: %s credited %v", name, tier.Name(), grants)
				}
			}
			waiting := listed(self)
			if len(waiting) != 1 || waiting[0].SubscriptionId != second || waiting[0].FirstSubscriptionId != first || waiting[0].Plan != servermodel.PaidTwicePlanCompute ||
				!slices.Contains(self.rail.SubscriptionInvoices(second), waiting[0].InvoiceId) {
				tb.Fatalf("%s: support's list is %+v, want %s beside %s", name, waiting, second, first)
			}
			plans, err := sidecarcontroller.ComputeStripePlans(self.env, self.ctx, self.networkId)
			if err != nil || len(plans) != 2 || !slices.Contains(plans, first) || !slices.Contains(plans, second) {
				tb.Fatalf("%s: the network's plans on Stripe are %v, %v", name, plans, err)
			}
			row, err := model.ComputeTierGet(self.env, self.ctx, self.networkId)
			others := self.otherPlans()
			if err != nil || row == nil || len(others) != 1 || others[0].MarketRef == row.MarketRef || !others[0].Renews || others[0].Stop != model.ComputeOtherPlanStopOwed {
				tb.Fatalf("%s: the plan is %+v, %v, beside %+v, want one whose renewal is to be turned off", name, row, err, others)
			}
			// what the work of each minute asks of Stripe
			if err := self.instance.stopRenewal(self.ctx, others[0].MarketRef); err != nil {
				tb.Fatal(err)
			}
			for subscriptionId, ends := range map[string]bool{others[0].MarketRef: true, row.MarketRef: false} {
				if held := self.rail.Subscription(subscriptionId); held["cancel_at_period_end"] != ends || held["status"] != "active" {
					tb.Fatalf("%s: Stripe holds %s as %v, ending %v, want ending %t", name, subscriptionId, held["status"], held["cancel_at_period_end"], ends)
				}
			}
			if err := servermodel.DecidePaidTwice(self.ctx, second, "refunded"); err != nil {
				tb.Fatal(err)
			}
			// Stripe sends an event again after the decision
			if err := self.instance.tierPaidTwice(self.ctx, self.networkId.String()); err != nil {
				tb.Fatal(err)
			}
			if waiting := listed(self); len(waiting) != 0 {
				tb.Fatalf("%s: the list after the decision is %+v", name, waiting)
			}
		}

		self := newTestComputePayOnce(tb, "replaced-on-purpose")
		first := self.payUnseen(self.request(self.payerId, mini))
		self.clock.Advance(time.Minute)
		replaces := self.request(self.payerId, pro)
		replaces.ReplacesSubscriptionId = first
		second := self.payUnseen(replaces)
		if named := self.rail.Subscription(second)["metadata"].(map[string]string)[computeStripeMetadataTierReplaces]; named != first {
			tb.Fatalf("the plan bought to replace %s names %q", first, named)
		}
		self.deliver(false, "checkout.session.completed", "invoice.paid")
		if waiting := listed(self); len(waiting) != 0 {
			tb.Fatalf("a plan bought to replace another is on support's list: %+v", waiting)
		}
	})
}

// Which of a network's subscriptions are second payments: one that began while an earlier one ran, but not one bought to
// take that one's place, or the place of one that did, and not one after the earlier one was over.
func TestComputeStripePaidTwice(t *testing.T) {
	plan := func(id string, created int64, endedAt int64, replaces string) *stripe.Subscription {
		subscription := &stripe.Subscription{ID: id, Created: created, EndedAt: endedAt, Metadata: map[string]string{}}
		if replaces != "" {
			subscription.Metadata[computeStripeMetadataTierReplaces] = replaces
		}
		return subscription
	}
	for name, c := range map[string]struct {
		plans []*stripe.Subscription
		want  []string
	}{
		"none":                           {nil, nil},
		"one":                            {[]*stripe.Subscription{plan("a", 10, 0, "")}, nil},
		"two at once":                    {[]*stripe.Subscription{plan("b", 20, 0, ""), plan("a", 10, 0, "")}, []string{"b after a"}},
		"two of one second":              {[]*stripe.Subscription{plan("b", 10, 0, ""), plan("a", 10, 0, "")}, []string{"b after a"}},
		"three at once":                  {[]*stripe.Subscription{plan("a", 10, 0, ""), plan("b", 20, 0, ""), plan("c", 30, 0, "")}, []string{"b after a", "c after a"}},
		"the first ended before":         {[]*stripe.Subscription{plan("a", 10, 20, ""), plan("b", 20, 0, "")}, nil},
		"the first ended since":          {[]*stripe.Subscription{plan("a", 10, 25, ""), plan("b", 20, 0, "")}, []string{"b after a"}},
		"replaced on purpose":            {[]*stripe.Subscription{plan("a", 10, 0, ""), plan("b", 20, 0, "a")}, nil},
		"replaced twice":                 {[]*stripe.Subscription{plan("a", 10, 0, ""), plan("b", 20, 0, "a"), plan("c", 30, 0, "b")}, nil},
		"one more beside a replacement":  {[]*stripe.Subscription{plan("a", 10, 0, ""), plan("b", 20, 0, "a"), plan("c", 30, 0, "")}, []string{"c after a"}},
		"two that say they replace each": {[]*stripe.Subscription{plan("a", 10, 0, "b"), plan("b", 20, 0, "a")}, nil},
	} {
		got := []string{}
		for _, twice := range computeStripePaidTwice(c.plans) {
			got = append(got, twice.second.ID+" after "+twice.first.ID)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
