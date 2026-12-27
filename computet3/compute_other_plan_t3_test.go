//go:build sidecar_pending

package computet3

// A compute plan bought where another store already bills one, on the private stack's PostgreSQL (DESIGN-COMPUTE §48.6;
// "Paying is always easy", 2026-12-22): the payment credits its month at once and once, however often and in whichever
// order its notices come; the paid days the other plan had left move the new plan's next bill by exactly as many, so
// nobody loses one and no month is billed twice by us; the other's renewal is turned off where its store lets us, else
// left to its holder; a store that fails is tried again and loses nothing; and a refund, an end and a closure each find
// both plans. The stores' own requests are server/controller's compute_plan_stores_test.go.

import (
	"context"
	"errors"
	"fmt"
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

// A fake of the stores' subscriptions, by reference: when each bills next, whether it renews, and how long its Pro
// lasts. Each answers a state as the stores do, so a repeated call changes nothing. A test sets how many calls of one
// fail first.
type computeT3PlanStores struct {
	stateLock sync.Mutex
	nextBill  map[string]time.Time
	stopped   map[string]bool
	proEnd    map[string]time.Time
	failures  map[string]int
	// called once a move of the reference's bill is made, before its answer
	moved     map[string]func()
	moveCount map[string]int
}

var errComputeT3Store = errors.New("the synthetic store did not answer")

func (self *computeT3PlanStores) failed(marketRef string) bool {
	if self.failures[marketRef] <= 0 {
		return false
	}
	self.failures[marketRef] -= 1
	return true
}

func (self *computeT3PlanStores) StopRenewal(ctx context.Context, market model.ComputeMarket, marketRef string) (model.ComputeOtherPlanStop, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if market == model.ComputeMarketAppStore {
		return model.ComputeOtherPlanStopHolder, nil
	}
	if self.failed(marketRef) {
		return 0, errComputeT3Store
	}
	self.stopped[marketRef] = true
	return model.ComputeOtherPlanStopDone, nil
}

func (self *computeT3PlanStores) MoveNextBill(ctx context.Context, move *controller.ComputePlanMove) (*controller.ComputePlanMoveAnswer, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.failed(move.MarketRef) {
		return nil, errComputeT3Store
	}
	bill, ok := self.nextBill[move.MarketRef]
	if !ok {
		bill = move.From
	}
	if bill.Equal(move.From) {
		self.nextBill[move.MarketRef] = move.To
		self.moveCount[move.MarketRef] += 1
		if made := self.moved[move.MarketRef]; made != nil {
			delete(self.moved, move.MarketRef)
			made()
		}
	} else if !bill.Equal(move.To) {
		return &controller.ComputePlanMoveAnswer{NextBillTime: bill}, nil
	}
	return &controller.ComputePlanMoveAnswer{NextBillTime: move.To, Moved: true}, nil
}

func (self *computeT3PlanStores) ExtendPro(ctx context.Context, networkId operator.Id, marketRef string, tier sidecar.ComputeTier, end time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.proEnd[marketRef].Before(end) {
		self.proEnd[marketRef] = end
	}
	return nil
}

func (self *computeT3PlanStores) fail(marketRef string, count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failures[marketRef] = count
}

func (self *computeT3PlanStores) onMoved(marketRef string, made func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.moved[marketRef] = made
}

func (self *computeT3PlanStores) bills(marketRef string) (time.Time, int, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.nextBill[marketRef], self.moveCount[marketRef], self.stopped[marketRef]
}

func (self *computeT3PlanStores) billed(marketRef string, next time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.nextBill[marketRef] = next
}

var (
	computeT3PlanStoresOnce sync.Once
	computeT3PlanStore      = &computeT3PlanStores{
		nextBill: map[string]time.Time{}, stopped: map[string]bool{}, proEnd: map[string]time.Time{}, failures: map[string]int{}, moveCount: map[string]int{},
		moved: map[string]func(){},
	}
)

// One network and the subscriptions it buys, each under references of its own.
type computeT3Plans struct {
	*computeT3Renewing
}

func newComputeT3Plans(t3 *computeT3) *computeT3Plans {
	// closing a network gives back what Stripe was paid
	registerComputeT3Refunds()
	computeT3PlanStoresOnce.Do(func() {
		controller.RegisterComputePlanStores(computeT3PlanStore)
	})
	return &computeT3Plans{newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()).Truncate(time.Second))}
}

func (self *computeT3Plans) ref(name string) string {
	return name + "_t3_" + self.networkId.String()
}

// A store's paid period of its subscription, as its notification does both parts: the month's grant under its own
// reference, then the plan's report.
func (self *computeT3Plans) storePaid(market model.ComputeMarket, name string, tier sidecar.ComputeTier, start time.Time, renews bool) *controller.ComputeStoreSubscriptionAnswer {
	self.t3.t.Helper()
	period := fmt.Sprintf("%s_%d", self.ref(name), start.Unix())
	self.credit(&controller.ComputeCreditRequest{
		NetworkId: self.networkId, Kind: model.ComputeLotKindSubscription, Market: market, MarketRef: period, AmountNanoUsd: computeT3Usd(5),
	})
	answer, err := controller.ComputeMonthlyStoreReport(self.env, self.t3.ctx, self.settings, &controller.ComputeStoreSubscriptionReport{
		NetworkId: self.networkId, Market: market, StoreRef: self.ref(name), NextTier: tier, Renews: renews,
		Tier: tier, PeriodStart: start, PeriodEnd: start.AddDate(0, 1, 0),
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return answer
}

// The completion of a Stripe plan's checkout.
func (self *computeT3Plans) subscribed(name string, tier sidecar.ComputeTier) {
	self.t3.t.Helper()
	err := controller.ComputeMonthlySubscribed(self.env, self.t3.ctx, self.settings, &controller.ComputeMonthlySubscription{
		NetworkId: self.networkId, PayerMemberId: self.payerId, Tier: tier,
		StripeCustomerId: "cus_t3_" + self.payerId.String(), StripeSubscriptionId: self.ref(name),
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
}

// The paid invoice of a Stripe plan's period: whether it credited.
func (self *computeT3Plans) invoicePaid(name string, tier sidecar.ComputeTier, start time.Time) bool {
	self.t3.t.Helper()
	answer, _, err := controller.ComputeMonthlyGrant(self.env, self.t3.ctx, self.settings, &controller.ComputeMonthlyGrantRequest{
		NetworkId: self.networkId, PaymentIntentId: fmt.Sprintf("pi_%s_%d", self.ref(name), start.Unix()), Tier: tier, EnclavePrice: computeT3TierEnclavePrice{},
		SubscriptionId: self.ref(name), PeriodStart: start, PeriodEnd: start.AddDate(0, 1, 0),
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return answer.Credited
}

// One pass of the other plans' work.
func (self *computeT3Plans) sweep() *controller.ComputeOtherPlanRunResult {
	self.t3.t.Helper()
	result, err := controller.ComputeOtherPlanRun(self.env, self.t3.ctx, self.settings)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	if result == nil {
		return &controller.ComputeOtherPlanRunResult{}
	}
	return result
}

func (self *computeT3Plans) tier() *model.ComputeTier {
	self.t3.t.Helper()
	row, err := model.ComputeTierGet(self.env, self.t3.ctx, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return row
}

func (self *computeT3Plans) other(name string) *model.ComputeOtherPlan {
	self.t3.t.Helper()
	var found *model.ComputeOtherPlan
	err := self.t3.db.Tx(self.t3.ctx, func(tx operator.DbTx) error {
		others, err := model.ComputeOtherPlansInTx(self.env, self.t3.ctx, tx, self.networkId, false)
		found = nil
		for _, other := range others {
			if other.MarketRef == self.ref(name) {
				found = other
			}
		}
		return err
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return found
}

func (self *computeT3Plans) told() *controller.ComputeOtherPlanState {
	self.t3.t.Helper()
	state, err := controller.ComputeOtherPlanOf(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return state
}

// The network's months credited.
func (self *computeT3Plans) months() int64 {
	self.t3.t.Helper()
	return self.t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND kind = $2`, self.networkId, int16(model.ComputeLotKindSubscription))
}

// Fails unless the network's plan is market's subscription name, paid until end.
func (self *computeT3Plans) wantPlan(label string, market model.ComputeMarket, name string, end time.Time) {
	self.t3.t.Helper()
	state, tier := self.state().Monthly, self.tier()
	if state.Market != market || tier == nil || tier.Market != market || tier.MarketRef != self.ref(name) || !tier.PeriodEnd.Equal(end) {
		self.t3.t.Fatalf("%s: the plan %+v, the tier %+v, want %s %s until %s", label, state, tier, market, name, end)
	}
}

// A plan bought on Stripe 12 days into an App Store month: its month is credited at once, its next bill moves by the
// days the App Store's had left, whichever of its completion and invoice comes first and however often each comes; the
// App Store's renewal is its holder's; and if it renews once more, that month is credited once and moves the bill again.
func TestComputePlanOverTheAppStoreKeepsEveryDay(t *testing.T) {
	for _, invoiceFirst := range []bool{false, true} {
		runComputeT3(t, func(t3 *computeT3) {
			t := t3.t
			plans := newComputeT3Plans(t3)
			appleStart := plans.clock.Now()
			appleEnd := appleStart.AddDate(0, 1, 0)
			plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, true)
			plans.clock.Advance(12 * 24 * time.Hour)
			start := plans.clock.Now()
			end := start.AddDate(0, 1, 0)
			steps := []func(){
				func() { plans.subscribed("sub", sidecar.ComputeTierPro) },
				func() { plans.invoicePaid("sub", sidecar.ComputeTierPro, start) },
			}
			if invoiceFirst {
				slices.Reverse(steps)
			} else {
				// the checkout is done and not paid for: nothing is told, moved or turned off
				steps[0]()
				if plans.told() != nil || plans.sweep().DueCount != 0 {
					t.Fatal("the App Store's plan is told of before the payment")
				}
			}
			for range 3 {
				for _, step := range steps {
					step()
				}
			}
			if plans.months() != 2 {
				t.Fatalf("invoice first %v: %d months credited, want 2", invoiceFirst, plans.months())
			}
			plans.wantPlan("paid", model.ComputeMarketStripe, "sub", end)
			if state := plans.state().Monthly; !state.On || state.PayerMemberId == nil || *state.PayerMemberId != plans.payerId || state.Tier != sidecar.ComputeTierPro {
				t.Fatalf("invoice first %v: the plan %+v", invoiceFirst, state)
			}
			if told := plans.told(); told == nil || told.Market != model.ComputeMarketAppStore || told.Renewal != controller.ComputeOtherPlanRenewalOn || !told.PeriodEnd.Equal(appleEnd) {
				t.Fatalf("the App Store's plan told as %+v", told)
			}
			if result := plans.sweep(); result.MovedCount != 1 || result.StoppedCount != 0 {
				t.Fatalf("the sweep: %+v", result)
			}
			moved := end.Add(appleEnd.Sub(start))
			plans.wantPlan("moved", model.ComputeMarketStripe, "sub", moved)
			// every notice again, and the sweep
			for range 3 {
				for _, step := range steps {
					step()
				}
				plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, true)
				plans.sweep()
				plans.clock.Advance(time.Minute)
			}
			if bill, count, _ := computeT3PlanStore.bills(plans.ref("sub")); !bill.Equal(moved) || count != 1 || plans.months() != 2 {
				t.Fatalf("repeated notices: next bill %s after %d moves, %d months", bill, count, plans.months())
			}
			if computeT3Renew.wasCancelled(plans.ref("sub")) {
				t.Fatal("the new plan was cancelled")
			}
			// the holder did not end it in time: the App Store billed again
			plans.clock.AdvanceTo(appleEnd.Add(time.Minute))
			plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleEnd, true)
			plans.sweep()
			again := moved.Add(appleEnd.AddDate(0, 1, 0).Sub(appleEnd))
			plans.wantPlan("the App Store billed again", model.ComputeMarketStripe, "sub", again)
			if plans.months() != 3 {
				t.Fatalf("%d months credited, want 3", plans.months())
			}
			// its renewal off, its paid days are told until they are over
			if _, err := controller.ComputeMonthlyStoreReport(plans.env, t3.ctx, plans.settings, &controller.ComputeStoreSubscriptionReport{
				NetworkId: plans.networkId, Market: model.ComputeMarketAppStore, StoreRef: plans.ref("apple"), NextTier: sidecar.ComputeTierMini,
				Tier: sidecar.ComputeTierMini, PeriodStart: appleEnd, PeriodEnd: appleEnd.AddDate(0, 1, 0),
			}); err != nil {
				t.Fatal(err)
			}
			if told := plans.told(); told == nil || told.Renewal != controller.ComputeOtherPlanRenewalOff {
				t.Fatalf("turned off by its holder, told as %+v", told)
			}
			plans.clock.AdvanceTo(appleEnd.AddDate(0, 1, 0))
			if told := plans.told(); told != nil {
				t.Fatalf("over, and still told as %+v", told)
			}
			plans.wantPlan("the App Store's over", model.ComputeMarketStripe, "sub", again)
		})
	}
}

// A plan bought in a store while Stripe bills one: Stripe's renewal is turned off by us, never cancelled, and the
// store's next bill moves past its paid days. A store's older plan heard of only after moves the bill as well and never
// takes the plan's place.
func TestComputePlanOverStripeTurnsItsRenewalOff(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		stripeStart := plans.clock.Now()
		stripeEnd := stripeStart.AddDate(0, 1, 0)
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, stripeStart)
		plans.clock.Advance(20 * 24 * time.Hour)
		start := plans.clock.Now()
		end := start.AddDate(0, 1, 0)
		if answer := plans.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierPro, start, true); !answer.Recorded || !answer.Concurrent {
			t.Fatalf("Play's over Stripe's: %+v", answer)
		}
		if told := plans.told(); told == nil || told.Market != model.ComputeMarketStripe || told.Renewal != controller.ComputeOtherPlanRenewalStopping {
			t.Fatalf("Stripe's plan told as %+v", told)
		}
		if result := plans.sweep(); result.StoppedCount != 1 || result.MovedCount != 1 {
			t.Fatalf("the sweep: %+v", result)
		}
		moved := end.Add(stripeEnd.Sub(start))
		plans.wantPlan("moved", model.ComputeMarketGooglePlay, "play", moved)
		if _, _, stopped := computeT3PlanStore.bills(plans.ref("sub")); !stopped || computeT3Renew.wasCancelled(plans.ref("sub")) {
			t.Fatal("Stripe's renewal was not turned off, or its paid days were cancelled")
		}
		if told := plans.told(); told == nil || told.Renewal != controller.ComputeOtherPlanRenewalOff || !told.PeriodEnd.Equal(stripeEnd) {
			t.Fatalf("Stripe's plan after told as %+v", told)
		}
		// Stripe ends it at its period's end, which leaves the new plan as it is
		plans.clock.AdvanceTo(stripeEnd)
		if err := controller.ComputeMonthlyEnded(plans.env, t3.ctx, plans.settings, plans.ref("sub")); err != nil {
			t.Fatal(err)
		}
		plans.wantPlan("Stripe's ended", model.ComputeMarketGooglePlay, "play", moved)
		// an App Store plan bought before Play's, whose notification comes only now
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierUltra, start.Add(-24*time.Hour), true)
		plans.sweep()
		late := moved.Add(start.Add(-24*time.Hour).AddDate(0, 1, 0).Sub(start))
		plans.wantPlan("an older plan heard of late", model.ComputeMarketGooglePlay, "play", late)
	})
}

// A store that fails keeps what is owed: its tries wait longer each time, a person is asked to end the plan themselves
// and URnetwork told once; when it answers again the bill moves by every day owed, once.
func TestComputePlanMoveOutlastsAFailingStore(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		playStart := plans.clock.Now()
		playEnd := playStart.AddDate(0, 1, 0)
		plans.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierMini, playStart, true)
		plans.clock.Advance(24 * time.Hour)
		start := plans.clock.Now()
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, start)
		computeT3PlanStore.fail(plans.ref("play"), 9)
		computeT3PlanStore.fail(plans.ref("sub"), 9)
		tries := 0
		for minute := 0; minute < 8*60 && plans.other("play").NextTryTime != nil; minute += 1 {
			tries += plans.sweep().FailedCount
			if row := plans.other("play"); row.TryCount == plans.settings.OtherPlanAskTryCount && plans.told().Renewal != controller.ComputeOtherPlanRenewalOn {
				t.Fatalf("after %d tries told as %+v", row.TryCount, plans.told())
			}
			plans.clock.Advance(time.Minute)
		}
		if tries != 9 {
			t.Fatalf("%d failed tries, want 9: %+v", tries, plans.other("play"))
		}
		if alarms := plans.metrics.Value("urnetwork_compute_alarms_total", controller.ComputeAlarmOtherPlan); alarms != 1 {
			t.Fatalf("%v alarms, want 1", alarms)
		}
		bill, count, _ := computeT3PlanStore.bills(plans.ref("sub"))
		if want := start.AddDate(0, 1, 0).Add(playEnd.Sub(start)); !bill.Equal(want) || count != 1 {
			t.Fatalf("the next bill is %s after %d moves, want %s", bill, count, want)
		}
		plans.wantPlan("moved at last", model.ComputeMarketStripe, "sub", bill)
		if _, _, stopped := computeT3PlanStore.bills(plans.ref("play")); !stopped || plans.told().Renewal != controller.ComputeOtherPlanRenewalOff {
			t.Fatal("Play's renewal was not turned off at last")
		}
	})
}

// The process ends after the store moved the bill and before the ledger heard of it: the next one asks for the same state,
// the store answers that it holds it, and the days count once.
func TestComputePlanMoveOutlastsACrash(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		appleStart := plans.clock.Now()
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, true)
		plans.clock.Advance(12 * 24 * time.Hour)
		start := plans.clock.Now()
		end := start.AddDate(0, 1, 0)
		plans.subscribed("sub", sidecar.ComputeTierPro)
		plans.invoicePaid("sub", sidecar.ComputeTierPro, start)
		crashCtx, crash := context.WithCancel(t3.ctx)
		defer crash()
		computeT3PlanStore.onMoved(plans.ref("sub"), crash)
		if _, err := controller.ComputeOtherPlanRun(plans.env, crashCtx, plans.settings); !errors.Is(err, context.Canceled) {
			t.Fatalf("the run that ended: %v", err)
		}
		moved := end.Add(appleStart.AddDate(0, 1, 0).Sub(start))
		if bill, count, _ := computeT3PlanStore.bills(plans.ref("sub")); !bill.Equal(moved) || count != 1 {
			t.Fatalf("the store bills next at %s after %d moves, want %s", bill, count, moved)
		}
		// the ledger has not heard
		plans.wantPlan("after the crash", model.ComputeMarketStripe, "sub", end)
		for range 3 {
			plans.sweep()
			plans.clock.Advance(time.Minute)
		}
		plans.wantPlan("the next process", model.ComputeMarketStripe, "sub", moved)
		if bill, count, _ := computeT3PlanStore.bills(plans.ref("sub")); !bill.Equal(moved) || count != 1 || plans.months() != 2 {
			t.Fatalf("the bill %s after %d moves, %d months", bill, count, plans.months())
		}
		if row := plans.other("apple"); row.MoveTo != nil || row.NextTryTime != nil {
			t.Fatalf("work is left: %+v", row)
		}
	})
}

// A third plan bought while a move is under way, its store silent for days or its answer lost: the new plan is owed what
// was left of both others when they were taken over, so every paid day of the three counts, once.
func TestComputePlanTakenOverWithAMoveUnderWay(t *testing.T) {
	for _, crashed := range []bool{false, true} {
		runComputeT3(t, func(t3 *computeT3) {
			t := t3.t
			plans := newComputeT3Plans(t3)
			appleStart := plans.clock.Now()
			paidDays := appleStart.AddDate(0, 1, 0).Sub(appleStart)
			plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, false)
			plans.clock.Advance(10 * 24 * time.Hour)
			subStart := plans.clock.Now()
			paidDays += subStart.AddDate(0, 1, 0).Sub(subStart)
			plans.subscribed("sub", sidecar.ComputeTierMini)
			plans.invoicePaid("sub", sidecar.ComputeTierMini, subStart)
			if crashed {
				crashCtx, crash := context.WithCancel(t3.ctx)
				defer crash()
				computeT3PlanStore.onMoved(plans.ref("sub"), crash)
				if _, err := controller.ComputeOtherPlanRun(plans.env, crashCtx, plans.settings); !errors.Is(err, context.Canceled) {
					t.Fatalf("the run that ended: %v", err)
				}
			} else {
				computeT3PlanStore.fail(plans.ref("sub"), 1)
				if result := plans.sweep(); result.FailedCount != 1 {
					t.Fatalf("a silent store: %+v", result)
				}
			}
			plans.clock.Advance(5 * 24 * time.Hour)
			playStart := plans.clock.Now()
			paidDays += playStart.AddDate(0, 1, 0).Sub(playStart)
			plans.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierPro, playStart, true)
			for range 4 {
				plans.sweep()
				plans.clock.Advance(time.Minute)
			}
			plans.wantPlan("the third plan", model.ComputeMarketGooglePlay, "play", appleStart.Add(paidDays))
			if bill, _, _ := computeT3PlanStore.bills(plans.ref("play")); !bill.Equal(appleStart.Add(paidDays)) {
				t.Fatalf("Play bills next at %s, want %s", bill, appleStart.Add(paidDays))
			}
			if _, _, stopped := computeT3PlanStore.bills(plans.ref("sub")); !stopped || plans.months() != 3 {
				t.Fatalf("Stripe's renewal off %t, %d months credited", stopped, plans.months())
			}
		})
	}
}

// The new plan's month is refunded while it still renews: the other plan, paid for, is the network's again until its
// days are over, a late notice of the refunded month changes nothing, and the next month the store bills is the plan's.
func TestComputePlanRefundedGivesWayToThePaidOne(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		stripeStart := plans.clock.Now()
		stripeEnd := stripeStart.AddDate(0, 1, 0)
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, stripeStart)
		plans.clock.Advance(10 * 24 * time.Hour)
		start := plans.clock.Now()
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierPro, start, true)
		plans.sweep()
		moved := start.AddDate(0, 1, 0).Add(stripeEnd.Sub(start))
		plans.wantPlan("paid and moved", model.ComputeMarketAppStore, "apple", moved)
		plans.clock.Advance(24 * time.Hour)
		refund := &controller.ComputeTierChange{
			NetworkId: plans.networkId, Market: model.ComputeMarketAppStore, MarketRef: plans.ref("apple"), Tier: sidecar.ComputeTierPro,
			PeriodStart: start, PeriodEnd: start.AddDate(0, 1, 0), State: model.ComputeTierStateEnded,
		}
		for range 2 {
			if err := controller.ComputeTierChanged(plans.env, t3.ctx, plans.settings, refund); err != nil {
				t.Fatal(err)
			}
			plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierPro, start, true)
			plans.sweep()
			plans.wantPlan("refunded", model.ComputeMarketStripe, "sub", stripeEnd)
		}
		if told := plans.told(); told == nil || told.Market != model.ComputeMarketAppStore || told.Renewal != controller.ComputeOtherPlanRenewalOn {
			t.Fatalf("the App Store still bills it, told as %+v", told)
		}
		// Stripe's days are over, and the App Store bills when it was moved to
		plans.clock.AdvanceTo(moved)
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierPro, moved, true)
		plans.sweep()
		plans.wantPlan("its next month", model.ComputeMarketAppStore, "apple", moved.AddDate(0, 1, 0))
	})
}

// A refund of the other plan's month after its days moved the new plan's bill takes none of them back: the bill stands
// where its store holds it. TestComputePlanEndsLeaveTheOther has the refund that comes before the move.
func TestComputePlanOtherRefundedAfterTheMove(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		appleStart := plans.clock.Now()
		appleEnd := appleStart.AddDate(0, 1, 0)
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, false)
		plans.clock.Advance(5 * 24 * time.Hour)
		start := plans.clock.Now()
		plans.subscribed("sub", sidecar.ComputeTierPro)
		plans.invoicePaid("sub", sidecar.ComputeTierPro, start)
		plans.sweep()
		moved := start.AddDate(0, 1, 0).Add(appleEnd.Sub(start))
		if err := controller.ComputeTierChanged(plans.env, t3.ctx, plans.settings, &controller.ComputeTierChange{
			NetworkId: plans.networkId, Market: model.ComputeMarketAppStore, MarketRef: plans.ref("apple"), Tier: sidecar.ComputeTierMini,
			PeriodStart: appleStart, PeriodEnd: appleEnd, State: model.ComputeTierStateEnded,
		}); err != nil {
			t.Fatal(err)
		}
		plans.sweep()
		plans.wantPlan("refunded after the move", model.ComputeMarketStripe, "sub", moved)
		if bill, count, _ := computeT3PlanStore.bills(plans.ref("sub")); !bill.Equal(moved) || count != 1 {
			t.Fatalf("Stripe bills next at %s after %d moves, want %s", bill, count, moved)
		}
		if told := plans.told(); told != nil {
			t.Fatalf("a refunded plan that bills no more is told as %+v", told)
		}
	})
}

// The plan billed again before its store could be asked: every day is owed from the bill that stands now.
func TestComputePlanMoveAfterItsPlanBilledAgain(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		plans := newComputeT3Plans(t3)
		appleStart := plans.clock.Now()
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, false)
		plans.clock.Advance(10 * 24 * time.Hour)
		start := plans.clock.Now()
		end := start.AddDate(0, 1, 0)
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, start)
		plans.clock.AdvanceTo(end)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, end)
		computeT3PlanStore.billed(plans.ref("sub"), end.AddDate(0, 1, 0))
		for range 2 {
			plans.sweep()
			plans.clock.Advance(time.Minute)
		}
		plans.wantPlan("moved from the bill that stands", model.ComputeMarketStripe, "sub", end.AddDate(0, 1, 0).Add(appleStart.AddDate(0, 1, 0).Sub(start)))
	})
}

// The new plan's end, by its holder or a refund, leaves the network the other one while it lives; a refund of the other
// before its days are moved past owes none.
func TestComputePlanEndsLeaveTheOther(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		bought := func() (*computeT3Plans, time.Time) {
			plans := newComputeT3Plans(t3)
			appleStart := plans.clock.Now()
			plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierUltra, appleStart, true)
			plans.clock.Advance(5 * 24 * time.Hour)
			plans.subscribed("sub", sidecar.ComputeTierMini)
			plans.invoicePaid("sub", sidecar.ComputeTierMini, plans.clock.Now())
			return plans, appleStart
		}
		plans, appleStart := bought()
		plans.sweep()
		if err := controller.ComputeMonthlyEnded(plans.env, t3.ctx, plans.settings, plans.ref("sub")); err != nil {
			t.Fatal(err)
		}
		plans.wantPlan("Stripe's ended", model.ComputeMarketAppStore, "apple", appleStart.AddDate(0, 1, 0))
		if state := plans.state().Monthly; !state.On || state.Tier != sidecar.ComputeTierUltra || plans.other("apple") != nil || plans.told() != nil {
			t.Fatalf("the App Store's plan again: %+v", state)
		}
		// and its next month is the plan's
		plans.clock.AdvanceTo(appleStart.AddDate(0, 1, 0))
		if answer := plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierUltra, plans.clock.Now(), true); !answer.Recorded || answer.Concurrent {
			t.Fatalf("its next month: %+v", answer)
		}

		// the App Store refunds its month before the sweep: no day of it is owed
		plans, appleStart = bought()
		start := plans.clock.Now()
		refund := &controller.ComputeTierChange{
			NetworkId: plans.networkId, Market: model.ComputeMarketAppStore, MarketRef: plans.ref("apple"), Tier: sidecar.ComputeTierUltra,
			PeriodStart: appleStart, PeriodEnd: appleStart.AddDate(0, 1, 0), State: model.ComputeTierStateEnded,
		}
		for range 2 {
			if err := controller.ComputeTierChanged(plans.env, t3.ctx, plans.settings, refund); err != nil {
				t.Fatal(err)
			}
		}
		plans.sweep()
		plans.wantPlan("the other refunded", model.ComputeMarketStripe, "sub", start.AddDate(0, 1, 0))

		// a moved period is still found by the refund that names it as it was sold
		plans, appleStart = bought()
		start = plans.clock.Now()
		plans.sweep()
		if err := controller.ComputeMonthlyEnded(plans.env, t3.ctx, plans.settings, plans.ref("sub")); err != nil {
			t.Fatal(err)
		}
		plans.clock.Advance(time.Minute)
		playStart := plans.clock.Now()
		plans.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierMini, playStart, false)
		plans.sweep()
		if err := controller.ComputeTierChanged(plans.env, t3.ctx, plans.settings, &controller.ComputeTierChange{
			NetworkId: plans.networkId, Market: model.ComputeMarketGooglePlay, MarketRef: plans.ref("play"), Tier: sidecar.ComputeTierMini,
			PeriodStart: playStart, PeriodEnd: playStart.AddDate(0, 1, 0), State: model.ComputeTierStateEnded,
		}); err != nil {
			t.Fatal(err)
		}
		plans.wantPlan("Play's refunded", model.ComputeMarketAppStore, "apple", appleStart.AddDate(0, 1, 0))
	})
}

// A plan that was off and is bought again in its store is the network's plan once more, and the one it takes over from
// is turned off.
func TestComputePlanBoughtAgainIsTheNewest(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		appleStart := plans.clock.Now()
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, appleStart, false)
		plans.clock.Advance(24 * time.Hour)
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, plans.clock.Now())
		plans.sweep()
		until := plans.tier().PeriodEnd
		plans.clock.AdvanceTo(appleStart.AddDate(0, 1, 3))
		again := plans.clock.Now()
		if answer := plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierPro, again, true); !answer.Recorded || !answer.Concurrent {
			t.Fatalf("bought again: %+v", answer)
		}
		plans.sweep()
		plans.wantPlan("bought again", model.ComputeMarketAppStore, "apple", again.AddDate(0, 1, 0).Add(until.Sub(again)))
		if _, _, stopped := computeT3PlanStore.bills(plans.ref("sub")); !stopped || plans.other("apple") != nil || plans.other("sub") == nil {
			t.Fatal("Stripe's plan was not left to end")
		}
	})
}

// A closure covers both plans: it is refused until its read names the other plan's store subscription too, then stops
// Stripe's other plan at once and the other plans' work.
func TestComputeClosureStopsEveryPlan(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		plans.subscribed("sub", sidecar.ComputeTierMini)
		plans.invoicePaid("sub", sidecar.ComputeTierMini, plans.clock.Now())
		plans.clock.Advance(24 * time.Hour)
		plans.storePaid(model.ComputeMarketGooglePlay, "play", sidecar.ComputeTierMini, plans.clock.Now(), true)
		plans.clock.Advance(24 * time.Hour)
		plans.storePaid(model.ComputeMarketGooglePlay, "second", sidecar.ComputeTierMini, plans.clock.Now(), true)
		read, err := controller.ComputeStoreSubscriptionsOf(plans.env, t3.ctx, plans.settings, plans.networkId)
		if err != nil || !slices.Contains(read.GooglePlayPurchaseTokens, plans.ref("play")) || !slices.Contains(read.GooglePlayPurchaseTokens, plans.ref("second")) {
			t.Fatalf("the read: %+v %v", read, err)
		}
		short := *read
		short.GooglePlayPurchaseTokens = []string{plans.ref("second")}
		if _, err := controller.ComputeCloseNetwork(plans.env, t3.ctx, plans.settings, plans.networkId, &short); !errors.Is(err, controller.ErrComputeCloseStoresChanged) {
			t.Fatalf("a closure that did not ask Play of the other plan: %v", err)
		}
		if answer, err := controller.ComputeCloseNetwork(plans.env, t3.ctx, plans.settings, plans.networkId, read); err != nil || !answer.Closed {
			t.Fatalf("the closure: %+v %v", answer, err)
		}
		if !computeT3Renew.wasCancelled(plans.ref("sub")) {
			t.Fatal("Stripe's other plan still bills")
		}
		if result := plans.sweep(); result.DueCount != 0 {
			t.Fatalf("a closed network's work: %+v", result)
		}
	})
}

// A compute plan a store bills is sold on Stripe as any other is: the checkout opens a session, never a refusal that
// sends the person to the store.
func TestComputeCheckoutSellsOverAStoresPlan(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		plans := newComputeT3Plans(t3)
		clocked, stripe := newComputeT3Checkout(t3)
		computeT3SpendableSale.open(plans.networkId)
		plans.storePaid(model.ComputeMarketAppStore, "apple", sidecar.ComputeTierMini, plans.clock.Now(), true)
		for _, tier := range []sidecar.ComputeTier{sidecar.ComputeTierMini, sidecar.ComputeTierPro} {
			answer := clocked.checkout(stripe, &controller.ComputeCheckoutRequest{NetworkId: plans.networkId, MemberId: plans.payerId, Tier: tier})
			if answer.Refusal != "" || answer.Session == nil || answer.Session.Url == "" {
				t.Fatalf("%s over the App Store's: %+v", tier, answer)
			}
		}
	})
}

// A purchase past a limit is told the most that works now, or when one works again.
func TestComputeCheckoutOffersWhatWorksNow(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		clocked, stripe := newComputeT3Checkout(t3)
		networkId := server.NewId()
		computeT3SpendableSale.open(networkId)
		clocked.purchase(networkId, computeT3Usd(60), nil)
		answer := clocked.checkout(stripe, &controller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: server.NewId(), Credits: 75})
		if answer.Refusal != controller.ComputeCheckoutRefusalDailyLimit || answer.MaxNanoUsd != computeT3Usd(40) || answer.RetryTime != nil {
			t.Fatalf("$75 with $40 left today: %+v", answer)
		}
		if fits := clocked.checkout(stripe, &controller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: server.NewId(), Credits: 40}); fits.Refusal != "" {
			t.Fatalf("the amount offered is refused: %+v", fits)
		}
		clocked.purchase(networkId, computeT3Usd(40), nil)
		answer = clocked.checkout(stripe, &controller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: server.NewId(), Credits: 5})
		tomorrow := model.ComputeUtcDay(clocked.clock.Now()).Add(24 * time.Hour)
		if answer.Refusal != controller.ComputeCheckoutRefusalDailyLimit || answer.MaxNanoUsd != 0 || answer.RetryTime == nil || !answer.RetryTime.Equal(tomorrow) {
			t.Fatalf("a full day: %+v", answer)
		}
	})
}
