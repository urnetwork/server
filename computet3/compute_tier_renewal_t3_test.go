//go:build sidecar_pending

package computet3

// Another compute plan from the next renewal, on the private stack's PostgreSQL and Redis (DESIGN-COMPUTE §48.6): nothing
// is charged when it is chosen; each renewal charges once, at the plan that Stripe's invoice was made with; a change
// before a renewal holds from it, and one while a renewal is under way from the one after; of two changes at once one is
// made; and a change can be taken back. Stripe's own requests are server/controller's compute_stripe_tier_renewal_test.go.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A subscription as Stripe holds it: the plan its price is of, its month, and what each of its invoices was for.
type computeT3Subscription struct {
	payerId operator.Id
	price   sidecar.ComputeTier
	start   time.Time
	end     time.Time
	// made when the month ended, at the price of then, and not charged so far
	draft sidecar.ComputeTier
	paid  []sidecar.ComputeTier
	ended bool
}

type computeT3Renewals struct {
	stateLock     sync.Mutex
	subscriptions map[string]*computeT3Subscription
	changeCount   int
	// called at the next change, before Stripe makes it
	during func()
	// the next change is made and its answer lost
	lose bool
}

var computeT3Renewal = &computeT3Renewals{subscriptions: map[string]*computeT3Subscription{}}

var errComputeT3AnswerLost = errors.New("the synthetic Stripe's answer was lost")

// The host's Stripe takes a change from the next renewal, as server's does.
func (self *computeT3RenewFake) TierAtRenewal(ctx context.Context, request *controller.ComputeStripeTierRenewalRequest) (*controller.ComputeStripeTierRenewalAnswer, error) {
	return computeT3Renewal.change(request)
}

func (self *computeT3Renewals) change(request *controller.ComputeStripeTierRenewalRequest) (*controller.ComputeStripeTierRenewalAnswer, error) {
	self.stateLock.Lock()
	during := self.during
	self.during = nil
	self.stateLock.Unlock()
	if during != nil {
		during()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subscription := self.subscriptions[request.SubscriptionId]
	switch {
	case subscription == nil || subscription.ended:
		return &controller.ComputeStripeTierRenewalAnswer{Moved: true}, nil
	case subscription.payerId != request.MemberId:
		return &controller.ComputeStripeTierRenewalAnswer{Payer: true}, nil
	case subscription.price == request.Tier:
		return &controller.ComputeStripeTierRenewalAnswer{StartTime: subscription.end}, nil
	case subscription.price != request.RenewsTier:
		return &controller.ComputeStripeTierRenewalAnswer{Moved: true}, nil
	}
	subscription.price = request.Tier
	self.changeCount += 1
	if self.lose {
		self.lose = false
		return nil, errComputeT3AnswerLost
	}
	return &controller.ComputeStripeTierRenewalAnswer{StartTime: subscription.end}, nil
}

func (self *computeT3Renewals) changes() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.changeCount
}

// One network with a plan on Stripe.
type computeT3Monthly struct {
	*computeT3Plans
	t            testing.TB
	stripe       *computeT3Stripe
	subscription *computeT3Subscription
}

// A network whose month of tier has just been paid.
func newComputeT3Monthly(t3 *computeT3, tier sidecar.ComputeTier) *computeT3Monthly {
	plans := newComputeT3Plans(t3)
	_, stripe := newComputeT3Checkout(t3)
	computeT3SpendableSale.open(plans.networkId)
	start := plans.clock.Now()
	monthly := &computeT3Monthly{computeT3Plans: plans, t: t3.t, stripe: stripe, subscription: &computeT3Subscription{
		payerId: plans.payerId, price: tier, start: start, end: start.AddDate(0, 1, 0), paid: []sidecar.ComputeTier{tier},
	}}
	computeT3Renewal.stateLock.Lock()
	computeT3Renewal.subscriptions[plans.ref("card")] = monthly.subscription
	computeT3Renewal.stateLock.Unlock()
	plans.subscribed("card", tier)
	if !plans.invoicePaid("card", tier, start) {
		t3.t.Fatal("the first month credited nothing")
	}
	return monthly
}

func (self *computeT3Monthly) ask(tier sidecar.ComputeTier, renews sidecar.ComputeTier) *controller.ComputeCheckoutRequest {
	return &controller.ComputeCheckoutRequest{NetworkId: self.networkId, MemberId: self.payerId, Tier: tier, AtRenewal: true, RenewsTier: renews}
}

// The change made, holding from start, with nothing credited and no page.
func (self *computeT3Monthly) changed(label string, request *controller.ComputeCheckoutRequest, start time.Time) {
	self.t.Helper()
	months := self.months()
	answer := self.checkout(self.stripe, request)
	if answer.Refusal != "" || !answer.Changed || answer.Session != nil || !answer.StartTime.Equal(start) {
		self.t.Fatalf("%s: %+v, want it from %s", label, answer, start)
	}
	if self.months() != months {
		self.t.Fatalf("%s: a month was credited at the change", label)
	}
}

func (self *computeT3Monthly) refused(label string, request *controller.ComputeCheckoutRequest, refusal controller.ComputeCheckoutRefusal) {
	self.t.Helper()
	changes := computeT3Renewal.changes()
	if answer := self.checkout(self.stripe, request); answer.Refusal != refusal || answer.Changed || answer.Session != nil {
		self.t.Fatalf("%s: %+v, want %s", label, answer, refusal)
	}
	if computeT3Renewal.changes() != changes {
		self.t.Fatalf("%s: Stripe changed the plan", label)
	}
}

// The network is told next, from start; zero for no change that waits.
func (self *computeT3Monthly) waits(label string, next sidecar.ComputeTier, start time.Time) {
	self.t.Helper()
	told, from, err := controller.ComputeTierNextOf(self.env, self.t3.ctx, self.settings, self.tier())
	if err != nil || told != next || !from.Equal(start) {
		self.t.Fatalf("%s: %q waits from %s, %v; want %q from %s", label, told, from, err, next, start)
	}
}

// The month ends: Stripe makes the renewal's invoice at the price it has, and the next month begins.
func (self *computeT3Monthly) monthEnds() {
	self.clock.AdvanceTo(self.subscription.end)
	computeT3Renewal.stateLock.Lock()
	defer computeT3Renewal.stateLock.Unlock()
	self.subscription.draft = self.subscription.price
	self.subscription.start, self.subscription.end = self.subscription.end, self.subscription.end.AddDate(0, 1, 0)
}

// The hour is over: the invoice is charged as it was made, and its event delivered twice.
func (self *computeT3Monthly) charged() {
	self.t.Helper()
	self.clock.Advance(time.Hour)
	computeT3Renewal.stateLock.Lock()
	tier, start := self.subscription.draft, self.subscription.start
	self.subscription.draft = 0
	self.subscription.paid = append(self.subscription.paid, tier)
	computeT3Renewal.stateLock.Unlock()
	if !self.invoicePaid("card", tier, start) || self.invoicePaid("card", tier, start) {
		self.t.Fatalf("the renewal of %s wasn't credited once", tier.Name())
	}
}

// What was charged, a month each, and the plan in force.
func (self *computeT3Monthly) want(label string, paid ...sidecar.ComputeTier) {
	self.t.Helper()
	tier := self.tier()
	if !slices.Equal(self.subscription.paid, paid) || self.months() != int64(len(paid)) || tier == nil ||
		controller.ComputeTierOfLevel(tier.Tier) != paid[len(paid)-1] || !tier.PeriodEnd.Equal(self.subscription.end) {
		self.t.Fatalf("%s: charged %v, %d months credited, the plan %+v; want %v", label, self.subscription.paid, self.months(), tier, paid)
	}
}

// A larger and a smaller plan, chosen in the month: nothing now, the renewal once at the new one, and nothing waits
// after it.
func TestComputeTierRenewalChangesBeforeTheRenewal(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		for _, move := range []struct{ from, to sidecar.ComputeTier }{
			{sidecar.ComputeTierPro, sidecar.ComputeTierMini}, {sidecar.ComputeTierMini, sidecar.ComputeTierUltra},
		} {
			monthly := newComputeT3Monthly(t3, move.from)
			end := monthly.subscription.end
			monthly.waits("before", 0, time.Time{})
			monthly.clock.AdvanceTo(end.Add(-time.Minute))
			monthly.changed("the change", monthly.ask(move.to, move.from), end)
			monthly.waits("after", move.to, end)
			monthly.want("in the month", move.from)
			// asked again after a lost answer, it is made already
			changes := computeT3Renewal.changes()
			monthly.changed("the change again", monthly.ask(move.to, move.from), end)
			if computeT3Renewal.changes() != changes {
				t.Fatal("one change was made twice")
			}
			monthly.monthEnds()
			monthly.charged()
			monthly.want("renewed", move.from, move.to)
			monthly.waits("renewed", 0, time.Time{})
		}
	})
}

// A change after the month ended and before its invoice is charged: that renewal is the old plan's, and the one after it
// the new plan's, each charged once.
func TestComputeTierRenewalChangesWhileARenewalIsUnderWay(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
		monthly.monthEnds()
		monthly.changed("the change", monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), monthly.subscription.end)
		monthly.waits("under way", sidecar.ComputeTierMini, monthly.subscription.end)
		monthly.charged()
		monthly.want("the renewal under way", sidecar.ComputeTierPro, sidecar.ComputeTierPro)
		monthly.waits("in the new month", sidecar.ComputeTierMini, monthly.subscription.end)
		monthly.monthEnds()
		monthly.charged()
		monthly.want("the one after it", sidecar.ComputeTierPro, sidecar.ComputeTierPro, sidecar.ComputeTierMini)
		// and right after a renewal, a change holds from the next one
		monthly.changed("back", monthly.ask(sidecar.ComputeTierPro, sidecar.ComputeTierMini), monthly.subscription.end)
		monthly.want("nothing charged", sidecar.ComputeTierPro, sidecar.ComputeTierPro, sidecar.ComputeTierMini)
	})
}

// A change that waits is changed again and taken back: the renewal is charged once, at the plan in force.
func TestComputeTierRenewalTakenBack(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
		end := monthly.subscription.end
		monthly.changed("to Mini", monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), end)
		monthly.changed("to Ultra", monthly.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), end)
		monthly.waits("changed again", sidecar.ComputeTierUltra, end)
		monthly.changed("taken back", monthly.ask(sidecar.ComputeTierPro, sidecar.ComputeTierUltra), end)
		monthly.waits("taken back", 0, time.Time{})
		monthly.monthEnds()
		monthly.charged()
		monthly.want("renewed", sidecar.ComputeTierPro, sidecar.ComputeTierPro)
	})
}

// Two changes at once, each from what its person saw: one is made, and the other refused and told to look again.
func TestComputeTierRenewalOfTwoAtOnceMakesOne(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
		end, changes := monthly.subscription.end, computeT3Renewal.changes()
		type result struct {
			answer *controller.ComputeCheckoutAnswer
			err    error
		}
		second := make(chan *result, 1)
		computeT3Renewal.stateLock.Lock()
		computeT3Renewal.during = func() {
			go func() {
				answer, err := controller.ComputeCheckout(monthly.env, t3.ctx, monthly.settings, computeT3Secrets{}, monthly.stripe, monthly.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierPro))
				second <- &result{answer: answer, err: err}
			}()
		}
		computeT3Renewal.stateLock.Unlock()
		monthly.changed("the first", monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), end)
		// the second waits for the first by the clock
		for done := false; !done; {
			select {
			case other := <-second:
				if other.err != nil || other.answer.Refusal != controller.ComputeCheckoutRefusalPlanMoved || other.answer.Changed {
					t.Fatalf("the second: %+v, %v", other.answer, other.err)
				}
				done = true
			case <-time.After(10 * time.Millisecond):
				monthly.clock.Advance(monthly.settings.TierChangeLockPollTime)
			}
		}
		if made := computeT3Renewal.changes() - changes; made != 1 {
			t.Fatalf("%d changes were made", made)
		}
		monthly.waits("after both", sidecar.ComputeTierMini, end)
		monthly.monthEnds()
		monthly.charged()
		monthly.want("renewed", sidecar.ComputeTierPro, sidecar.ComputeTierMini)
	})
}

// A change that Stripe made and nobody heard of is recorded by the next try, which makes no second one, and by the
// subscription's own event.
func TestComputeTierRenewalOutlastsALostAnswer(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		for _, heard := range []string{"asked again", "the event"} {
			monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
			end, changes := monthly.subscription.end, computeT3Renewal.changes()
			request := monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
			computeT3Renewal.stateLock.Lock()
			computeT3Renewal.lose = true
			computeT3Renewal.stateLock.Unlock()
			if _, err := controller.ComputeCheckout(monthly.env, t3.ctx, monthly.settings, computeT3Secrets{}, monthly.stripe, request); !errors.Is(err, errComputeT3AnswerLost) {
				t.Fatalf("%s: a lost answer: %v", heard, err)
			}
			if heard == "the event" {
				if err := controller.ComputeTierRenewalRecord(monthly.env, t3.ctx, monthly.settings, monthly.networkId, monthly.ref("card"), sidecar.ComputeTierMini, end); err != nil {
					t.Fatal(err)
				}
			} else {
				monthly.changed(heard, request, end)
			}
			monthly.waits(heard, sidecar.ComputeTierMini, end)
			if made := computeT3Renewal.changes() - changes; made != 1 {
				t.Fatalf("%s: %d changes were made", heard, made)
			}
		}
	})
}

// A plan that is set to end renews no plan: a change saw one renew is refused, and one that saw it end has it renew.
// After it ended there is nothing to change.
func TestComputeTierRenewalAfterAStop(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
		end := monthly.subscription.end
		monthly.changed("a change", monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), end)
		state := func(state model.ComputeTierState) {
			if err := controller.ComputeTierChanged(monthly.env, t3.ctx, monthly.settings, &controller.ComputeTierChange{
				NetworkId: monthly.networkId, Market: model.ComputeMarketStripe, MarketRef: monthly.ref("card"), State: state,
			}); err != nil {
				t.Fatal(err)
			}
		}
		state(model.ComputeTierStateEnding)
		monthly.waits("stopped", 0, time.Time{})
		monthly.refused("a change that saw it renew", monthly.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierMini), controller.ComputeCheckoutRefusalPlanMoved)
		// Stripe says the same of it
		computeT3Renewal.stateLock.Lock()
		monthly.subscription.price = 0
		computeT3Renewal.stateLock.Unlock()
		monthly.changed("renewing again", monthly.ask(sidecar.ComputeTierMini, 0), end)
		monthly.waits("renewing again", sidecar.ComputeTierMini, end)
		state(model.ComputeTierStateEnded)
		monthly.refused("after the end", monthly.ask(sidecar.ComputeTierPro, sidecar.ComputeTierMini), controller.ComputeCheckoutRefusalPlanMoved)
	})
}

// Refused with nothing changed: a store's plan, another member's, a larger plan while none is sold, and one past the
// limits that hold for the same change today. A smaller plan, and the plan in force, can always be gone back to.
func TestComputeTierRenewalRefusals(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		monthly := newComputeT3Monthly(t3, sidecar.ComputeTierPro)
		end := monthly.subscription.end
		other := monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro)
		other.MemberId = server.NewId()
		monthly.refused("another member", other, controller.ComputeCheckoutRefusalPlanPayer)
		monthly.changed("to Ultra", monthly.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierPro), end)
		computeT3SpendableSale.enclaves(monthly.networkId, false)
		monthly.changed("back while none is sold", monthly.ask(sidecar.ComputeTierPro, sidecar.ComputeTierUltra), end)
		monthly.refused("Ultra while none is sold", monthly.ask(sidecar.ComputeTierUltra, sidecar.ComputeTierPro), controller.ComputeCheckoutRefusalPlansClosed)
		monthly.changed("Mini while none is sold", monthly.ask(sidecar.ComputeTierMini, sidecar.ComputeTierPro), end)
		monthly.changed("and Pro again", monthly.ask(sidecar.ComputeTierPro, sidecar.ComputeTierMini), end)

		store := newComputeT3Plans(t3)
		computeT3SpendableSale.open(store.networkId)
		store.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierPro, store.clock.Now(), true)
		request := &controller.ComputeCheckoutRequest{NetworkId: store.networkId, MemberId: store.payerId, Tier: sidecar.ComputeTierMini, AtRenewal: true, RenewsTier: sidecar.ComputeTierPro}
		if answer := store.checkout(monthly.stripe, request); answer.Refusal != controller.ComputeCheckoutRefusalPlanInStore || answer.Changed {
			t.Fatalf("a store's plan: %+v", answer)
		}
	})
}
