//go:build sidecar_pending

package computet3

// Coverage for historical saved cards, tier grants and cancellations.
// New metered purchases are covered by compute_paygo_t3_test.go.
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

// A fake Stripe for auto-renew: each network's top-ups answer its planned outcomes in order (succeeded once they run
// out), a key sent again answers what it answered first, as Stripe's idempotency does, and every new charge, detach,
// cancel and plan checkout is recorded.
type computeT3RenewFake struct {
	stateLock sync.Mutex
	plans     map[operator.Id][]controller.ComputeOffSessionOutcome
	keys      map[string]*controller.ComputeOffSessionAnswer
	charges   map[operator.Id][]*controller.ComputeOffSessionCharge
	detached  []string
	cancelled []string
	// cancels to refuse before the next one is made
	cancelFailures int
	tiers          []*controller.ComputeStripeTierRequest
	// what a network's changes of tier in place come to, a change where none is set
	changes map[operator.Id]func(ctx context.Context) *controller.ComputeStripeTierAnswer
	intents int
}

func (self *computeT3RenewFake) CardFingerprint(ctx context.Context, paymentMethodId string) (string, error) {
	return "fp_" + paymentMethodId, nil
}

func (self *computeT3RenewFake) ChargeOffSession(ctx context.Context, charge *controller.ComputeOffSessionCharge) (*controller.ComputeOffSessionAnswer, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if answer, ok := self.keys[charge.IdempotencyKey]; ok {
		return answer, nil
	}
	outcome := controller.ComputeOffSessionSucceeded
	if plan := self.plans[charge.NetworkId]; 0 < len(plan) {
		outcome, self.plans[charge.NetworkId] = plan[0], plan[1:]
	}
	self.intents += 1
	answer := &controller.ComputeOffSessionAnswer{Outcome: outcome, PaymentIntentId: fmt.Sprintf("pi_t3_top_up_%d", self.intents)}
	self.keys[charge.IdempotencyKey] = answer
	self.charges[charge.NetworkId] = append(self.charges[charge.NetworkId], charge)
	return answer, nil
}

// Record the requested tier and distinguish a subscription change from a new checkout.
func (self *computeT3RenewFake) TierCheckout(ctx context.Context, request *controller.ComputeStripeTierRequest) (*controller.ComputeStripeTierAnswer, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tiers = append(self.tiers, request)
	if change := self.changes[request.NetworkId]; change != nil && request.ReplacesSubscriptionId != "" {
		return change(ctx), nil
	}
	if request.ReplacesSubscriptionId != "" {
		return &controller.ComputeStripeTierAnswer{Changed: true}, nil
	}
	return &controller.ComputeStripeTierAnswer{Session: &controller.ComputeStripeCheckoutSession{
		SessionId: "cs_t3_tier", Url: "https://checkout.stripe.com/c/pay/cs_t3_tier", ExpireTime: time.Now().Add(time.Hour),
	}}, nil
}

// The test catalog's cheapest verified cpu-1, $0.006 an hour, so a tier's mail enclave month is $4.38 (§48.5).
type computeT3TierEnclavePrice struct{}

// Offer the fixture price only for the cpu-1 shape.
func (self computeT3TierEnclavePrice) EnclaveHourNanoUsd(env operator.Env, ctx context.Context, shapeId string) (int64, bool, error) {
	return 6_000_000, shapeId == "cpu-1", nil
}

func (self *computeT3RenewFake) CancelSubscription(ctx context.Context, subscriptionId string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < self.cancelFailures {
		self.cancelFailures -= 1
		return errors.New("stripe does not answer")
	}
	self.cancelled = append(self.cancelled, subscriptionId)
	return nil
}

// Has Stripe answer the next count cancels with an error.
func (self *computeT3RenewFake) failCancels(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cancelFailures = count
}

func (self *computeT3RenewFake) DetachCard(ctx context.Context, paymentMethodId string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.detached = append(self.detached, paymentMethodId)
	return nil
}

// Sets what networkId's changes of tier in place come to.
func (self *computeT3RenewFake) onChange(networkId operator.Id, change func(ctx context.Context) *controller.ComputeStripeTierAnswer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.changes[networkId] = change
}

// Plans networkId's next top-ups' outcomes.
func (self *computeT3RenewFake) plan(networkId operator.Id, outcomes ...controller.ComputeOffSessionOutcome) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.plans[networkId] = append(self.plans[networkId], outcomes...)
}

// The top-ups sent for networkId, each a new key.
func (self *computeT3RenewFake) sent(networkId operator.Id) []*controller.ComputeOffSessionCharge {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*controller.ComputeOffSessionCharge{}, self.charges[networkId]...)
}

func (self *computeT3RenewFake) wasDetached(card string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Contains(self.detached, card)
}

func (self *computeT3RenewFake) wasCancelled(subscriptionId string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Contains(self.cancelled, subscriptionId)
}

// A payer check whose refusals a test sets: every member may buy but those refused.
type computeT3Payers struct {
	stateLock sync.Mutex
	refused   map[operator.Id]bool
}

func (self *computeT3Payers) MayBuy(env operator.Env, ctx context.Context, networkId operator.Id, memberId operator.Id) (bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.refused[memberId], nil
}

func (self *computeT3Payers) refuse(memberId operator.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refused[memberId] = true
}

// A notifier recording each notice owed and each hint, by network.
type computeT3Notices struct {
	stateLock sync.Mutex
	notices   map[operator.Id][]*controller.ComputeNotice
	hints     map[operator.Id]int
}

func (self *computeT3Notices) NoticeInTx(env operator.Env, ctx context.Context, tx operator.DbTx, notice *controller.ComputeNotice) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, owed := range self.notices[notice.NetworkId] {
		if owed.Key == notice.Key {
			return nil
		}
	}
	self.notices[notice.NetworkId] = append(self.notices[notice.NetworkId], notice)
	return nil
}

func (self *computeT3Notices) HintDevices(env operator.Env, ctx context.Context, networkId operator.Id) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hints[networkId] += 1
	return nil
}

// The kinds owed networkId, in order.
func (self *computeT3Notices) kinds(networkId operator.Id) []controller.ComputeNoticeKind {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	kinds := []controller.ComputeNoticeKind{}
	for _, notice := range self.notices[networkId] {
		kinds = append(kinds, notice.Kind)
	}
	return kinds
}

func (self *computeT3Notices) hintCount(networkId operator.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.hints[networkId]
}

// Registered once a test binary: the registries take one each.
var (
	computeT3RenewOnce sync.Once
	computeT3Renew     = &computeT3RenewFake{
		plans: map[operator.Id][]controller.ComputeOffSessionOutcome{}, keys: map[string]*controller.ComputeOffSessionAnswer{},
		charges: map[operator.Id][]*controller.ComputeOffSessionCharge{},
		changes: map[operator.Id]func(ctx context.Context) *controller.ComputeStripeTierAnswer{},
	}
	computeT3PayerCheck = &computeT3Payers{refused: map[operator.Id]bool{}}
	computeT3Notifier   = &computeT3Notices{notices: map[operator.Id][]*controller.ComputeNotice{}, hints: map[operator.Id]int{}}
)

// The fakes registered, and the ledger's keys.
func computeT3RenewRegister() {
	computeT3RenewOnce.Do(func() {
		controller.RegisterComputeStripeRenew(computeT3Renew)
		controller.RegisterComputeAutoRenewPayers(computeT3PayerCheck)
		controller.RegisterComputeNotifier(computeT3Notifier)
		controller.RegisterComputeLedgerSecrets(computeT3Secrets{})
	})
}

// One network with a fake clock, its payer and its card.
type computeT3Renewing struct {
	*computeT3Clocked
	networkId server.Id
	payerId   server.Id
	card      string
}

// A network whose first purchase, by its payer's card, was 8 days before now, so the new account's limits are behind
// it: its balance is that purchase's $10.
func newComputeT3Renewing(t3 *computeT3, now time.Time) *computeT3Renewing {
	computeT3RenewRegister()
	clocked := newComputeT3Clocked(t3, now.Add(-8*24*time.Hour))
	renewing := &computeT3Renewing{computeT3Clocked: clocked, networkId: server.NewId(), payerId: server.NewId(), card: "pm_t3_" + server.NewId().String()}
	clocked.purchase(renewing.networkId, computeT3Usd(10), clocked.payer("fp_"+renewing.card))
	clocked.clock.AdvanceTo(now)
	return renewing
}

// The payer saves the card for threshold with T, P and L, as a pack's checkout with threshold on does.
func (self *computeT3Renewing) saveCard(belowNanoUsd int64, packCredits int64, monthLimitNanoUsd int64) {
	self.t3.t.Helper()
	err := controller.ComputeCardSavedForAutoRenew(self.env, self.t3.ctx, &controller.ComputeCardSaved{
		NetworkId: self.networkId, PayerMemberId: self.payerId, Mode: model.ComputeAutoRenewModeThreshold,
		StripeCustomerId: "cus_t3_" + self.payerId.String(), StripePaymentMethodId: self.card, PaymentIntentId: "pi_t3_saved",
		BelowNanoUsd: belowNanoUsd, PackCredits: packCredits, MonthLimitNanoUsd: monthLimitNanoUsd,
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
}

// Spends amount: a settled charge, booked, so the account's settled falls by it.
func (self *computeT3Renewing) spend(amount int64) {
	self.t3.t.Helper()
	now := self.clock.Now()
	catalogId := "chutes-qwen3.8-27b-tee-high"
	op := &model.ComputeOp{
		OpKey: server.NewId(), NetworkId: self.networkId, State: model.ComputeOpStateSettled, Kind: model.ComputeChargeKindInference,
		SubjectRef: server.NewId(), SidecarId: server.NewId(), CatalogId: &catalogId, Provider: 1, StartTime: now,
		HoldNanoUsd: amount, ReserveNanoUsd: amount,
		Outcome: &model.ComputeOpOutcome{Units: model.ComputeUnits{InputTokens: 1000, OutputTokens: 100}, AmountNanoUsd: amount, CostNanoUsd: amount * 5 / 6, EndTime: now, SettleTime: now},
	}
	if inserted, _, err := model.ComputeOpInsertSettled(self.env, self.t3.ctx, self.settings, op); err != nil || !inserted {
		self.t3.t.Fatalf("the spend's row: %v %v", inserted, err)
	}
	if _, err := controller.ComputeBook(self.env, self.t3.ctx, self.settings, model.ComputeOpShard(self.settings, self.networkId)); err != nil {
		self.t3.t.Fatal(err)
	}
}

// One run of compute_auto_renew, the whole pass.
func (self *computeT3Renewing) run() {
	self.t3.t.Helper()
	var cursor *operator.Id
	for {
		result, err := controller.ComputeAutoRenewRun(self.env, self.t3.ctx, self.settings, cursor)
		if err != nil {
			self.t3.t.Fatal(err)
		}
		if result.Cursor == nil {
			return
		}
		cursor = result.Cursor
	}
}

// The account's settled balance.
func (self *computeT3Renewing) settled() int64 {
	self.t3.t.Helper()
	return self.t3.queryInt(`SELECT settled_nano_usd FROM compute_account WHERE network_id = $1`, self.networkId)
}

// Both modes as they stand.
func (self *computeT3Renewing) state() *controller.ComputeAutoRenewState {
	self.t3.t.Helper()
	state, err := controller.ComputeAutoRenew(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return state
}

// The network's Stripe lots of a top-up's PaymentIntents.
func (self *computeT3Renewing) topUpLots() int64 {
	self.t3.t.Helper()
	return self.t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND market_ref LIKE 'pi_t3_top_up_%'`, self.networkId)
}

// A chargeback's suspension charges no saved card: a network below T with threshold on, one of its Stripe lots charged
// back, is passed over, its threshold left on for the review that lifts the suspension (§9.9, §9.11).
func TestChargebackChargesNoCard(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		renewing.saveCard(0, 0, 0)
		disputed := "pi_test_disputed_" + renewing.networkId.String()
		renewing.credit(&controller.ComputeCreditRequest{
			NetworkId: renewing.networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketStripe,
			MarketRef: disputed, AmountNanoUsd: computeT3Usd(10), PayerHash: renewing.payer("fp_" + renewing.card),
		})
		if reversed := renewing.reverse(model.ComputeMarketStripe, disputed, true); !reversed.Reversed {
			t.Fatalf("the chargeback: %+v", reversed)
		}
		renewing.spend(computeT3Usd(6))
		if stored, _ := renewing.states(); stored != model.ComputeAccountStateSuspended || renewing.settled() != computeT3Usd(4) {
			t.Fatalf("after the chargeback: %s, %d settled", stored, renewing.settled())
		}
		renewing.run()
		if sent := computeT3Renew.sent(renewing.networkId); len(sent) != 0 {
			t.Fatalf("a charged-back network's card was charged: %+v", sent)
		}
		if renewing.settled() != computeT3Usd(4) || renewing.topUpLots() != 0 || renewing.state().Threshold.On {
			t.Fatalf("after the run: %d settled, %d lots, %+v", renewing.settled(), renewing.topUpLots(), renewing.state().Threshold)
		}
	})
}

// A retired threshold row cannot initiate a charge, even when the balance
// falls below its old trigger. Coverage for metered purchases, suspension,
// payer loss and retries now lives in compute_paygo_t3_test.go.
func TestThresholdNoLongerChargesASavedCard(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Date(2027, time.January, 12, 12, 0, 0, 0, time.UTC)
		t3.mustExec(model.ComputeChargePartitionStatement(now))
		renewing := newComputeT3Renewing(t3, now)
		renewing.saveCard(0, 0, 0)
		renewing.spend(computeT3Usd(6))
		renewing.run()
		if len(computeT3Renew.sent(renewing.networkId)) != 0 || renewing.topUpLots() != 0 || renewing.settled() != computeT3Usd(4) {
			t.Fatal("an obsolete threshold still charged a card")
		}
	})
}

// A tier's monthly period grants once and its remaining credit carries.
func TestMonthlyGrantCreditedOnceAndCarriedOver(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		subscriptionId := "sub_t3_" + renewing.networkId.String()
		subscribe := &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierPro,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: subscriptionId,
		}
		for i := 0; i < 2; i += 1 {
			if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, subscribe); err != nil {
				t.Fatal(err)
			}
		}
		if state := renewing.state().Monthly; !state.On || state.Credits != 15 || state.Tier != sidecar.ComputeTierPro || state.Market != model.ComputeMarketStripe {
			t.Fatalf("the plan: %+v", state)
		}
		grant := func(intentId string) *controller.ComputeCreditAnswer {
			t.Helper()
			answer, grant, err := controller.ComputeMonthlyGrant(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlyGrantRequest{
				NetworkId: renewing.networkId, PaymentIntentId: intentId, Tier: sidecar.ComputeTierPro, EnclavePrice: computeT3TierEnclavePrice{},
			})
			if err != nil || !grant.EnclavePriced || grant.GrantNanoUsd != computeT3Usd(19.38) {
				t.Fatalf("the grant: %+v %v", grant, err)
			}
			return answer
		}
		first := grant("pi_t3_month_1")
		if !first.Credited || first.Lot.Kind != model.ComputeLotKindSubscription || first.Lot.ExpireTime != nil {
			t.Fatalf("the first month: %+v", first)
		}
		if again := grant("pi_t3_month_1"); again.Credited {
			t.Fatal("a month delivered twice credited twice")
		}
		renewing.clock.Advance(31 * 24 * time.Hour)
		if next := grant("pi_t3_month_2"); !next.Credited {
			t.Fatal("the next month was not credited")
		}
		if renewing.settled() != computeT3Usd(10+2*19.38) {
			t.Fatalf("the balance after two months: %d", renewing.settled())
		}
	})
}

// A change of tier in place is recorded whatever becomes of the request that asked for it: a phone that hangs up while
// Stripe makes the change leaves the plan renewing as the new tier, not the old one, which it can then go back to; and
// a card that does not pay is a refusal of its own, card_declined, the plan as it was (D-BAL-8, §48.6).
func TestTierChangeOutlivesItsRequest(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		_, checkout := newComputeT3Checkout(t3)
		computeT3SpendableSale.open(renewing.networkId)
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierPro,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: "sub_t3_change_" + renewing.networkId.String(),
		}); err != nil {
			t.Fatal(err)
		}
		timed := &computeT3TimedEnv{Env: renewing.env}
		move := func(ctx context.Context, tier sidecar.ComputeTier) *controller.ComputeCheckoutAnswer {
			t.Helper()
			answer, err := controller.ComputeCheckout(timed, ctx, renewing.settings, computeT3Secrets{}, checkout, &controller.ComputeCheckoutRequest{
				NetworkId: renewing.networkId, MemberId: renewing.payerId, Tier: tier,
			})
			if err != nil {
				t.Fatalf("the change to %s: %v", tier.Name(), err)
			}
			return answer
		}
		renewsAs := func(want sidecar.ComputeTier) {
			t.Helper()
			if state := renewing.state().Monthly; !state.On || state.Tier != want {
				t.Fatalf("the plan: %+v, want %s", state, want.Name())
			}
		}
		computeT3Renew.onChange(renewing.networkId, func(ctx context.Context) *controller.ComputeStripeTierAnswer {
			return &controller.ComputeStripeTierAnswer{Declined: true}
		})
		if answer := move(t3.ctx, sidecar.ComputeTierUltra); answer.Refusal != controller.ComputeCheckoutRefusalCardDeclined || answer.Changed || answer.Session != nil {
			t.Fatalf("a declined change: %+v", answer)
		}
		renewsAs(sidecar.ComputeTierPro)
		request, hangUp := context.WithCancel(t3.ctx)
		defer hangUp()
		computeT3Renew.onChange(renewing.networkId, func(ctx context.Context) *controller.ComputeStripeTierAnswer {
			hangUp()
			deadline, bounded := ctx.Deadline()
			if ctx.Err() != nil || !bounded {
				t.Errorf("the change at Stripe ends with its request, or is unbounded: %v", ctx.Err())
			}
			// what it read before asking Stripe counts against its time, or it could outlast its lock
			if last := timed.lastTx(); last.IsZero() || !deadline.Before(last.Add(renewing.settings.TierChangeTimeout)) {
				t.Errorf("the change's time ends at %s, begun after its reads at %s", deadline, last)
			}
			return &controller.ComputeStripeTierAnswer{Changed: true}
		})
		if answer := move(request, sidecar.ComputeTierUltra); !answer.Changed || answer.Refusal != "" {
			t.Fatalf("the change of a request that ended: %+v", answer)
		}
		renewsAs(sidecar.ComputeTierUltra)
		if answer := move(t3.ctx, sidecar.ComputeTierPro); !answer.Changed || answer.Refusal != "" {
			t.Fatalf("back again: %+v", answer)
		}
		renewsAs(sidecar.ComputeTierPro)
	})
}

// A plan set to end at its month's end is not on already: chosen again, itself or another, it renews, and shows so before
// Stripe's own event comes. It stays ending where the card is declined or another member pays for it; and one that renews
// is refused as on already, with nothing asked of Stripe (§48.6).
func TestTierSetToEndRenewsOnceChosenAgain(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		_, checkout := newComputeT3Checkout(t3)
		computeT3SpendableSale.open(renewing.networkId)
		subscriptionId := "sub_t3_ending_" + renewing.networkId.String()
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierPro,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: subscriptionId,
		}); err != nil {
			t.Fatal(err)
		}
		start := renewing.clock.Now().Truncate(time.Second)
		if answer, _, err := controller.ComputeMonthlyGrant(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlyGrantRequest{
			NetworkId: renewing.networkId, PaymentIntentId: "pi_t3_ending", Tier: sidecar.ComputeTierPro, EnclavePrice: computeT3TierEnclavePrice{},
			SubscriptionId: subscriptionId, PeriodStart: start, PeriodEnd: start.Add(30 * 24 * time.Hour),
		}); err != nil || !answer.Credited {
			t.Fatalf("the month's grant: %+v %v", answer, err)
		}
		asked := 0
		choose := func(tier sidecar.ComputeTier, stripe *controller.ComputeStripeTierAnswer) *controller.ComputeCheckoutAnswer {
			t.Helper()
			computeT3Renew.onChange(renewing.networkId, func(ctx context.Context) *controller.ComputeStripeTierAnswer {
				asked += 1
				return stripe
			})
			answer, err := controller.ComputeCheckout(renewing.env, t3.ctx, renewing.settings, computeT3Secrets{}, checkout, &controller.ComputeCheckoutRequest{
				NetworkId: renewing.networkId, MemberId: renewing.payerId, Tier: tier,
			})
			if err != nil {
				t.Fatalf("%s chosen: %v", tier.Name(), err)
			}
			return answer
		}
		require := func(step string, on bool, state model.ComputeTierState, next sidecar.ComputeTier) {
			t.Helper()
			plan := renewing.state().Monthly
			row, err := model.ComputeTierGet(renewing.env, t3.ctx, renewing.networkId)
			if err != nil || row == nil || row.State != state || row.Tier != model.ComputeTierLevelPro || plan.On != on || plan.Tier != next {
				t.Fatalf("%s: the plan %+v and its month %+v, %v, want on %t as %s, %s", step, plan, row, err, on, next.Name(), state)
			}
		}
		cancel := func(next sidecar.ComputeTier) {
			t.Helper()
			if err := controller.ComputeMonthlyStateChanged(renewing.env, t3.ctx, renewing.settings, subscriptionId, model.ComputeTierStateEnding, 0); err != nil {
				t.Fatal(err)
			}
			require("cancelled", false, model.ComputeTierStateEnding, next)
		}
		changed := &controller.ComputeStripeTierAnswer{Changed: true}

		if answer := choose(sidecar.ComputeTierPro, changed); answer.Refusal != controller.ComputeCheckoutRefusalMonthlyOn || asked != 0 {
			t.Fatalf("a plan that renews, chosen: %+v after %d asks of Stripe", answer, asked)
		}
		cancel(sidecar.ComputeTierPro)
		if answer := choose(sidecar.ComputeTierPro, &controller.ComputeStripeTierAnswer{Held: true}); answer.Refusal != controller.ComputeCheckoutRefusalMonthlyOn || answer.Changed {
			t.Fatalf("a plan another member pays for: %+v", answer)
		}
		if answer := choose(sidecar.ComputeTierUltra, &controller.ComputeStripeTierAnswer{Declined: true}); answer.Refusal != controller.ComputeCheckoutRefusalCardDeclined || answer.Changed {
			t.Fatalf("a larger plan on a declined card: %+v", answer)
		}
		require("neither changed it", false, model.ComputeTierStateEnding, sidecar.ComputeTierPro)
		if answer := choose(sidecar.ComputeTierPro, changed); !answer.Changed || answer.Refusal != "" || asked != 3 {
			t.Fatalf("the same plan chosen again: %+v after %d asks of Stripe, want 3", answer, asked)
		}
		require("the same plan", true, model.ComputeTierStateActive, sidecar.ComputeTierPro)
		cancel(sidecar.ComputeTierPro)
		if answer := choose(sidecar.ComputeTierMini, changed); !answer.Changed || answer.Refusal != "" {
			t.Fatalf("a smaller plan: %+v", answer)
		}
		require("a smaller plan", true, model.ComputeTierStateActive, sidecar.ComputeTierMini)
	})
}

// An environment that keeps when its last transaction began.
type computeT3TimedEnv struct {
	operator.Env
	stateLock sync.Mutex
	last      time.Time
}

type computeT3TimedDb struct {
	db  operator.Db
	env *computeT3TimedEnv
}

func (self *computeT3TimedEnv) Db() (operator.Db, error) {
	db, err := self.Env.Db()
	if err != nil {
		return nil, err
	}
	return &computeT3TimedDb{db: db, env: self}, nil
}

func (self *computeT3TimedEnv) lastTx() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.last
}

func (self *computeT3TimedDb) Db(ctx context.Context, callback func(conn operator.DbConn) error, options ...operator.DbOption) error {
	return self.db.Db(ctx, callback, options...)
}

func (self *computeT3TimedDb) Tx(ctx context.Context, callback func(tx operator.DbTx) error, options ...operator.DbOption) error {
	self.env.stateLock.Lock()
	self.env.last = time.Now()
	self.env.stateLock.Unlock()
	return self.db.Tx(ctx, callback, options...)
}

// Two devices change the plan at once: the second asks Stripe only once what Stripe did for the first is recorded, so
// the same tier asked twice is one change, refused as on already, and another tier moves the plan from where the first
// left it (D-BAL-8, §48.6).
func TestTierChangesOfTwoDevicesAreMadeInTurn(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		_, checkout := newComputeT3Checkout(t3)
		computeT3SpendableSale.open(renewing.networkId)
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: "sub_t3_turns_" + renewing.networkId.String(),
		}); err != nil {
			t.Fatal(err)
		}
		type moved struct {
			answer *controller.ComputeCheckoutAnswer
			err    error
		}
		move := func(tier sidecar.ComputeTier) moved {
			answer, err := controller.ComputeCheckout(renewing.env, t3.ctx, renewing.settings, computeT3Secrets{}, checkout, &controller.ComputeCheckoutRequest{
				NetworkId: renewing.networkId, MemberId: renewing.payerId, Tier: tier,
			})
			return moved{answer, err}
		}
		renewsAs := func(want sidecar.ComputeTier) {
			t.Helper()
			if state := renewing.state().Monthly; !state.On || state.Tier != want {
				t.Errorf("the plan: %+v, want %s", state, want.Name())
			}
		}
		for _, c := range []struct {
			first, second, before sidecar.ComputeTier
			sent                  int
			refusal               controller.ComputeCheckoutRefusal
		}{
			{sidecar.ComputeTierPro, sidecar.ComputeTierPro, sidecar.ComputeTierMini, 1, controller.ComputeCheckoutRefusalMonthlyOn},
			{sidecar.ComputeTierUltra, sidecar.ComputeTierMini, sidecar.ComputeTierPro, 2, ""},
		} {
			second, sent := make(chan moved, 1), 0
			computeT3Renew.onChange(renewing.networkId, func(ctx context.Context) *controller.ComputeStripeTierAnswer {
				sent += 1
				if sent == 1 {
					// the other device asks while the first's change is at Stripe, and waits for its record
					waiting := len(renewing.clock.PendingTimers())
					go func() { second <- move(c.second) }()
					if err := renewing.clock.AwaitTimers(ctx, waiting+1); err != nil {
						t.Errorf("the second device does not wait: %v", err)
					}
					renewsAs(c.before)
				} else {
					renewsAs(c.first)
				}
				return &controller.ComputeStripeTierAnswer{Changed: true}
			})
			if first := move(c.first); first.err != nil || !first.answer.Changed {
				t.Fatalf("the first device's %s: %+v", c.first.Name(), first)
			}
			renewing.clock.Advance(renewing.settings.TierChangeLockPollTime)
			last := <-second
			if last.err != nil || last.answer.Refusal != c.refusal || last.answer.Changed == (c.refusal != "") || sent != c.sent {
				t.Fatalf("the second device's %s: %+v, after %d changes sent", c.second.Name(), last, sent)
			}
			renewsAs(c.second)
		}
	})
}

// Turning threshold off before a run sends nothing; a top-up already sent and not final is still credited when its
// money is; and once the plan has ended, an invoice paid before still grants its month.
func TestTurningOffCancelsOnlyUnsentCharges(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		renewing.saveCard(0, 0, 0)
		renewing.spend(computeT3Usd(6))
		// A delivery for money taken before the threshold retirement must
		// still credit its lot. There is no new charge to send.
		renewing.run()
		if len(computeT3Renew.sent(renewing.networkId)) != 0 {
			t.Fatal("retired mode sent a charge")
		}
		intentId := "pi_t3_top_up_before_retirement"
		if answer, err := controller.ComputeTopUpCredit(renewing.env, t3.ctx, renewing.settings, &controller.ComputeTopUpCreditRequest{
			NetworkId: renewing.networkId, PaymentIntentId: intentId, AmountNanoUsd: computeT3Usd(20),
		}); err != nil || !answer.Credited {
			t.Fatalf("the sent top-up's money: %+v %v", answer, err)
		}
		// the plan
		subscriptionId := "sub_t3_off_" + renewing.networkId.String()
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: subscriptionId,
		}); err != nil {
			t.Fatal(err)
		}
		if err := controller.ComputeMonthlyEnded(renewing.env, t3.ctx, renewing.settings, subscriptionId); err != nil {
			t.Fatal(err)
		}
		if state := renewing.state(); state.Monthly.On {
			t.Fatalf("the plan ended: %+v", state.Monthly)
		}
		if answer, _, err := controller.ComputeMonthlyGrant(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlyGrantRequest{
			NetworkId: renewing.networkId, PaymentIntentId: "pi_t3_paid_before_off", Tier: sidecar.ComputeTierMini,
		}); err != nil || !answer.Credited {
			t.Fatalf("the month paid before: %+v %v", answer, err)
		}
	})
}

// Another Stripe subscription takes the plan's place only once the one before it is cancelled: while Stripe does not
// answer the cancel, the row goes on naming the one it may still bill, and the completion delivered again cancels it.
func TestReplacedSubscriptionIsNeverLeftBilling(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		first, second := "sub_t3_first_"+renewing.networkId.String(), "sub_t3_second_"+renewing.networkId.String()
		subscribe := func(subscriptionId string, tier sidecar.ComputeTier) error {
			return controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
				NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: tier,
				StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: subscriptionId,
			})
		}
		if err := subscribe(first, sidecar.ComputeTierMini); err != nil {
			t.Fatal(err)
		}
		computeT3Renew.failCancels(1)
		if err := subscribe(second, sidecar.ComputeTierUltra); err == nil {
			t.Fatal("a plan replaced one Stripe did not cancel")
		}
		if state := renewing.state().Monthly; !state.On || state.Tier != sidecar.ComputeTierMini || computeT3Renew.wasCancelled(first) {
			t.Fatalf("the plan Stripe did not cancel: %+v", state)
		}
		for range 2 {
			if err := subscribe(second, sidecar.ComputeTierUltra); err != nil {
				t.Fatal(err)
			}
		}
		if state := renewing.state().Monthly; !state.On || state.Tier != sidecar.ComputeTierUltra || !computeT3Renew.wasCancelled(first) || computeT3Renew.wasCancelled(second) {
			t.Fatalf("the plan that replaced it: %+v", state)
		}
	})
}

// A store's compute subscription is the network's monthly plan as its store reports it (§9.5, §9.8): GET auto-renew
// shows its store and plan; a Stripe plan subscribing over it is cancelled at once, so no network holds two; a Play
// subscription over an App Store one takes the row and its replacement moves it along its chain, the replaced token's
// end changing nothing; it turns off when it stops renewing; and a closed account records nothing.
func TestStoreSubscriptionIsTheNetworksPlan(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		storeRef := func() string {
			var ref *string
			err := t3.db.Db(t3.ctx, func(conn operator.DbConn) error {
				rows, err := conn.Query(t3.ctx, `SELECT store_ref FROM compute_auto_renew WHERE network_id = $1 AND mode = $2`, renewing.networkId, int16(model.ComputeAutoRenewModeMonthly))
				if err != nil {
					return err
				}
				defer rows.Close()
				if rows.Next() {
					return rows.Scan(&ref)
				}
				return rows.Err()
			})
			if err != nil || ref == nil {
				t.Fatalf("the plan's store subscription: %v %v", ref, err)
			}
			return *ref
		}
		original := "2000000000000001"
		if answer := renewing.storeReport(model.ComputeMarketAppStore, original, "", sidecar.ComputeTierPro, true); !answer.Recorded || answer.Concurrent || answer.Closed {
			t.Fatalf("an App Store plan: %+v", answer)
		}
		if state := renewing.state(); !state.Monthly.On || state.Monthly.Market != model.ComputeMarketAppStore || state.Monthly.Credits != 15 ||
			state.Monthly.PayerMemberId != nil || storeRef() != original {
			t.Fatalf("the App Store plan shown: %+v", state.Monthly)
		}
		over := "sub_t3_over_store_" + renewing.networkId.String()
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: over,
		}); err != nil {
			t.Fatal(err)
		}
		if state := renewing.state(); !computeT3Renew.wasCancelled(over) || state.Monthly.Market != model.ComputeMarketAppStore || storeRef() != original {
			t.Fatalf("a Stripe plan over the store's: cancelled %v, %+v", computeT3Renew.wasCancelled(over), state.Monthly)
		}
		tokenA, tokenB := "token-t3-a-"+renewing.networkId.String(), "token-t3-b-"+renewing.networkId.String()
		if answer := renewing.storeReport(model.ComputeMarketGooglePlay, tokenA, "", sidecar.ComputeTierMini, true); !answer.Recorded || !answer.Concurrent {
			t.Fatalf("Play's over the App Store's: %+v", answer)
		}
		if answer := renewing.storeReport(model.ComputeMarketGooglePlay, tokenB, tokenA, sidecar.ComputeTierUltra, true); !answer.Recorded || answer.Concurrent {
			t.Fatalf("a Play replacement: %+v", answer)
		}
		if answer := renewing.storeReport(model.ComputeMarketGooglePlay, tokenA, "", sidecar.ComputeTierMini, false); answer.Recorded {
			t.Fatalf("the replaced token's end: %+v", answer)
		}
		if state := renewing.state(); !state.Monthly.On || state.Monthly.Market != model.ComputeMarketGooglePlay || state.Monthly.Credits != 70 || state.Monthly.Tier != sidecar.ComputeTierUltra || storeRef() != tokenB {
			t.Fatalf("after the replacement: %+v", state.Monthly)
		}
		if answer := renewing.storeReport(model.ComputeMarketGooglePlay, tokenB, "", sidecar.ComputeTierUltra, false); !answer.Recorded {
			t.Fatalf("the plan stopping: %+v", answer)
		}
		if state := renewing.state(); state.Monthly.On || state.Monthly.Market != model.ComputeMarketGooglePlay || storeRef() != tokenB {
			t.Fatalf("a stopped plan: %+v", state.Monthly)
		}
		t3.mustExec(`UPDATE compute_account SET state = $2 WHERE network_id = $1`, renewing.networkId, int16(model.ComputeAccountStateClosed))
		if answer := renewing.storeReport(model.ComputeMarketGooglePlay, tokenB, "", sidecar.ComputeTierUltra, true); !answer.Closed || answer.Recorded {
			t.Fatalf("a closed account's report: %+v", answer)
		}
		closedOver := "sub_t3_closed_" + renewing.networkId.String()
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: closedOver,
		}); err != nil {
			t.Fatal(err)
		}
		if state := renewing.state(); state.Monthly.On || !computeT3Renew.wasCancelled(closedOver) {
			t.Fatalf("a Stripe plan for a closed account: cancelled %v, %+v", computeT3Renew.wasCancelled(closedOver), state.Monthly)
		}
	})
}

// compute_tier holds the period the network's plan paid for (§48.17): a Stripe invoice's grant records its tier and
// period, active; a failed payment puts it in retry; the next period's grant moves it forward and an older one's
// changes nothing; the subscription's end ends it. A store's report records the tier its period paid for, apart from
// the plan that renews next, and a report naming no period changes only the state.
func TestComputeTierRecordsTheNetworksPaidPeriod(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		renewing := newComputeT3Renewing(t3, computeT3Midday(time.Now().UTC()))
		tierOf := func(networkId server.Id) *model.ComputeTier {
			t.Helper()
			row, err := model.ComputeTierGet(renewing.env, t3.ctx, networkId)
			if err != nil {
				t.Fatal(err)
			}
			return row
		}
		subscriptionId := "sub_t3_tier_" + renewing.networkId.String()
		if err := controller.ComputeMonthlySubscribed(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlySubscription{
			NetworkId: renewing.networkId, PayerMemberId: renewing.payerId, Tier: sidecar.ComputeTierPro,
			StripeCustomerId: "cus_t3_" + renewing.payerId.String(), StripeSubscriptionId: subscriptionId,
		}); err != nil {
			t.Fatal(err)
		}
		if row := tierOf(renewing.networkId); row != nil {
			t.Fatalf("a tier before its first invoice: %+v", row)
		}
		start := renewing.clock.Now().Truncate(time.Second)
		end := start.Add(30 * 24 * time.Hour)
		grant := func(intentId string, periodStart time.Time, periodEnd time.Time) {
			t.Helper()
			if answer, _, err := controller.ComputeMonthlyGrant(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlyGrantRequest{
				NetworkId: renewing.networkId, PaymentIntentId: intentId, Tier: sidecar.ComputeTierPro, EnclavePrice: computeT3TierEnclavePrice{},
				SubscriptionId: subscriptionId, PeriodStart: periodStart, PeriodEnd: periodEnd,
			}); err != nil || !answer.Credited {
				t.Fatalf("the grant of %s: %+v %v", intentId, answer, err)
			}
		}
		want := func(row *model.ComputeTier, tier model.ComputeTierLevel, market model.ComputeMarket, ref string, periodStart time.Time, periodEnd time.Time, state model.ComputeTierState) {
			t.Helper()
			if row == nil || row.Tier != tier || row.Market != market || row.MarketRef != ref || !row.PeriodStart.Equal(periodStart) || !row.PeriodEnd.Equal(periodEnd) || row.State != state {
				t.Fatalf("the tier: %+v, want %d %s %s %s..%s %d", row, tier, market, ref, periodStart, periodEnd, state)
			}
		}
		grant("pi_t3_tier_1", start, end)
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, start, end, model.ComputeTierStateActive)
		if err := controller.ComputeMonthlyPaymentFailed(renewing.env, t3.ctx, renewing.settings, subscriptionId, "in_t3_tier_failed"); err != nil {
			t.Fatal(err)
		}
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, start, end, model.ComputeTierStateRetry)
		// Replaying the earlier paid event does not recover an unpaid renewal.
		if answer, _, err := controller.ComputeMonthlyGrant(renewing.env, t3.ctx, renewing.settings, &controller.ComputeMonthlyGrantRequest{
			NetworkId: renewing.networkId, PaymentIntentId: "pi_t3_tier_1", Tier: sidecar.ComputeTierPro, EnclavePrice: computeT3TierEnclavePrice{},
			SubscriptionId: subscriptionId, PeriodStart: start, PeriodEnd: end,
		}); err != nil || answer.Credited {
			t.Fatalf("replayed grant: %+v %v", answer, err)
		}
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, start, end, model.ComputeTierStateRetry)
		renewing.clock.Advance(30 * 24 * time.Hour)
		grant("pi_t3_tier_2", end, end.Add(30*24*time.Hour))
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, end, end.Add(30*24*time.Hour), model.ComputeTierStateActive)
		grant("pi_t3_tier_old", start, end)
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, end, end.Add(30*24*time.Hour), model.ComputeTierStateActive)
		if err := controller.ComputeMonthlyEnded(renewing.env, t3.ctx, renewing.settings, subscriptionId); err != nil {
			t.Fatal(err)
		}
		want(tierOf(renewing.networkId), model.ComputeTierLevelPro, model.ComputeMarketStripe, subscriptionId, end, end.Add(30*24*time.Hour), model.ComputeTierStateEnded)
		if state := renewing.state(); state.Monthly.On {
			t.Fatalf("an ended subscription's plan: %+v", state.Monthly)
		}

		// a store's
		store := newComputeT3Renewing(t3, renewing.clock.Now())
		original := "2000000000000077"
		storeStart := store.clock.Now().Truncate(time.Second)
		storeEnd := storeStart.Add(30 * 24 * time.Hour)
		report := func(report *controller.ComputeStoreSubscriptionReport) *controller.ComputeStoreSubscriptionAnswer {
			t.Helper()
			report.NetworkId, report.Market, report.StoreRef = store.networkId, model.ComputeMarketAppStore, original
			answer, err := controller.ComputeMonthlyStoreReport(store.env, t3.ctx, store.settings, report)
			if err != nil {
				t.Fatal(err)
			}
			return answer
		}
		if answer := report(&controller.ComputeStoreSubscriptionReport{
			NextTier: sidecar.ComputeTierUltra, Renews: true, Tier: sidecar.ComputeTierMini, PeriodStart: storeStart, PeriodEnd: storeEnd,
		}); !answer.Recorded {
			t.Fatalf("the App Store plan: %+v", answer)
		}
		want(tierOf(store.networkId), model.ComputeTierLevelMini, model.ComputeMarketAppStore, original, storeStart, storeEnd, model.ComputeTierStateActive)
		if state := store.state(); state.Monthly.Tier != sidecar.ComputeTierUltra {
			t.Fatalf("the plan that renews next: %+v", state.Monthly)
		}
		report(&controller.ComputeStoreSubscriptionReport{NextTier: sidecar.ComputeTierUltra, Renews: true, State: model.ComputeTierStateRetry})
		want(tierOf(store.networkId), model.ComputeTierLevelMini, model.ComputeMarketAppStore, original, storeStart, storeEnd, model.ComputeTierStateRetry)
		report(&controller.ComputeStoreSubscriptionReport{NextTier: sidecar.ComputeTierUltra, Renews: false})
		want(tierOf(store.networkId), model.ComputeTierLevelMini, model.ComputeMarketAppStore, original, storeStart, storeEnd, model.ComputeTierStateEnding)
		if row := tierOf(renewing.networkId); row.State != model.ComputeTierStateEnded {
			t.Fatalf("another network's report moved this one: %+v", row)
		}
	})
}
