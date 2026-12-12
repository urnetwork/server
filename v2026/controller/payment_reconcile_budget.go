package controller

// The hourly payment reconciliation's budgets (payment_reconcile_controller.go).
//
// Each store's pass is one or more legs, and each leg has its own store API
// budget for the run: the Stripe store's gift orders, its invoice listing and
// its open renewals, and the Play store's data plans and its renewals, each
// separately; every other store is one leg. Before this, the whole store
// shared one budget of 500 calls, spent in leg order. From 2026-11-14 the
// Stripe invoice listing, whose watermark had stopped advancing, spent it every
// run, so the open-renewal check that ends a canceled or unpaid window ran
// short of calls, from 2026-12-01 ended nothing, and from 2026-12-03 never
// started: canceled trials kept Pro to their natural end. The Play renewal
// loop ran out the same way every run from 2026-11-14 and never reached the
// purchases whose windows end soonest, nor the lapsed ones.
//
// A leg whose work is larger than its budget is paged: it leaves a checkpoint
// (model.PaymentReconcileActionCheckpoint) where it stopped, and its next run
// continues there instead of starting again at the same place, so every store
// object is reached within a few runs whatever the backlog:
//
//   - the Stripe invoice listing walks a pass over the paid invoices made since
//     the watermark, then the invoice.paid events since it, newest first, and
//     resumes the pass where it stopped. The watermark advances to the pass's
//     start once the pass is complete without an error;
//   - the renewal legs (Stripe, Play) walk a cycle over the open renewals in a
//     stable order, and a new cycle starts once one is complete.
//
// The renewal legs' budget is sized to their whole work (one read per open
// subscription), so normally each run completes a cycle; the checkpoint is for
// a burst. A run also stops spending once its time budget has passed, so it
// writes its checkpoints and heartbeat well inside its task's time limit.
//
// Visibility. Every real leg run counts in
// urnetwork_payment_reconcile_leg_runs_total by whether it ran out of budget,
// with its calls in urnetwork_payment_reconcile_calls_total and its budget in
// urnetwork_payment_reconcile_budget_calls. The paged legs publish what they
// left for later runs (urnetwork_payment_reconcile_backlog_items) and when
// their current pass or cycle began
// (urnetwork_payment_reconcile_pass_start_timestamp_seconds). The warp alert
// PaymentReconcileBudgetExhausted reads the runs: a leg that ran out on every
// run for three hours. The run's heartbeat folds each leg's budget, calls and
// exhaustion into its store's details (legs).

import (
	"encoding/json"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The reconciliation's tunables. A new instance on every call of
// DefaultPaymentReconcileSettings.
type PaymentReconcileSettings struct {
	// Store API calls one leg may make in a run, for every leg but the renewal
	// legs: the Stripe invoice listing, the gift orders (which keep their own
	// smaller cap, giftCheckoutReconcileMaxCalls), the Play data plans, and each
	// store that is one leg. Work left over waits for the next run. 500, the
	// budget every store had; non-positive makes no calls.
	LegApiBudget int
	// Store API calls a renewal leg (Stripe's open renewals, Play's purchases)
	// may make in a run: about one per open subscription, so it fits the whole
	// work and a run normally completes a cycle (1404 open Stripe pairs and
	// about 1,000 Play calls on 2026-12-05). A larger cycle continues at the
	// next run from the leg's checkpoint. Non-positive makes no calls.
	RenewalLegApiBudget int
	// Renewal and event rows a leg reads per query: a store that is one leg
	// examines at most this many per run, and a renewal leg reads its cycle in
	// pages of this size.
	RowLimit int
	// How far back the App Store and Play legs re-check a subscription whose
	// last credited window has already ended. A renewal that neither its
	// notification nor a run inside the 48-hour reconcile window credited (a
	// refused notification, a store or credential outage longer than two days,
	// a billing retry or account hold that recovers weeks after expiry) is
	// still paid, and the store's status for the subscription names it. Within
	// this window the subscriber keeps being checked instead of being
	// forgotten two days after the lapse. A lapsed row can only be credited:
	// the end direction acts only on a window that is still open. 90 days.
	LapsedWindow time.Duration
	// The most credited coin receipts one run of a coin takes as gone from the
	// chain (cryptoReconcileVerify): their credits ended, or for a coin whose
	// credits stand (Bitcoin) their receipts marked orphaned. Real reorgs past
	// the final depth are near impossible; many receipts vanishing at once is
	// a wallet that was rebuilt or lost its history, and acting on its word
	// would be the outage, so more than this at once changes nothing and is an
	// error for an operator. 3. Non-positive takes no receipt as gone.
	CryptoMaxOrphansPerRun int
	// How long after its start a run may still spend store calls. Past it every
	// leg stops as if its budget had run out (budget_exhausted, deadline), so
	// the run writes its checkpoints and heartbeat well inside its task's
	// 30-minute limit, after which the task is canceled and writes nothing.
	// Non-positive sets no time budget.
	RunTimeBudget time.Duration
	// How far back the App Store's notification history leg reads on its
	// first pass, when it has no checkpoint yet: 180 days, as far back as the
	// App Store keeps the history. Later passes read from where the last
	// complete one ended. Non-positive reads only the overlap.
	AppleHistoryFirstLookback time.Duration
	// How far before the end of the last complete pass the next pass of the
	// App Store's notification history begins, so a notification the App
	// Store signed late in a pass's window is read again: a day.
	AppleHistoryOverlap time.Duration
	// The slack by which an App Store renewal of ours may start after a
	// transaction's purchase, and end before its expiry, and still cover the
	// transaction's period (model.HasAppleRenewalCoveringInConn): the history
	// leg hands an ended period to a person only when nothing covers it. The
	// windows written over the years, by the handler before the ledger and by
	// hand, start up to a day or so late and end up to a day early: 2 days
	// and 26 hours.
	AppleHistoryCoverStartSlack time.Duration
	AppleHistoryCoverEndSlack   time.Duration
	// How long after the App Store signed a notification the history leg
	// leaves its transaction to the webhook, so the reconciler never races a
	// notification being delivered: 10 minutes. The overlap reads it again
	// in a later pass. Non-positive acts at once.
	AppleHistoryCreditGrace time.Duration
	// A store call that failed transiently (a 5xx, an App Store error code
	// Apple documents as retryable, a transport failure before the request was
	// sent; payment_reconcile_retry.go) is sent once more after
	// StoreRetryDelay plus a random part of StoreRetryJitter: one bad answer
	// from a store is not a failed call. 4 s plus up to 4 s, so the retry
	// outlasts the store's bursts of failures (Play's come within about 3 s)
	// and the retries of many calls don't land together. Non-positive: no
	// wait, or no jitter.
	StoreRetryDelay  time.Duration
	StoreRetryJitter time.Duration
	// The most one run waits for retries, all stores together, so a store that
	// fails every call can't stall the run: past it a transient failure counts
	// at once. 120 s, a small part of the run's time budget: about 20 retries.
	// Non-positive retries nothing.
	StoreRetryMaxDelay time.Duration
	// How far back a store's refund leg reads on every pass
	// (payment_reconcile_stripe_refunds.go, payment_reconcile_play_voided.go):
	// the refunds created, or the orders voided, in the last 30 days. Every
	// refund a webhook processed is in its ledger and costs no store call, so
	// a pass reads little more than a page. A pass the budget cuts short is
	// continued by the next run from its checkpoint; a complete pass leaves
	// none. Play keeps 30 days of voided purchases. The Stripe refunds no
	// webhook ever processed are older and predate the ledger, and none bought
	// a window still open (read 2026-12-09): a pass reaching them would only
	// record each as unmatched at once, which the payment monitor reads as new
	// unmatched refunds.
	RefundLookback time.Duration
	// How far back the Stripe refund leg reads disputes on every pass: an
	// inquiry that becomes a dispute keeps its creation time, so a window from
	// the last pass would never see the change. Disputes are few, and the
	// ones already processed are in the ledger: 120 days, Stripe's longest
	// dispute window.
	StripeDisputeLookback time.Duration
	// How long after its clawback the refund leg's won-dispute pass
	// (payment_reconcile_stripe_dispute_won.go) keeps reading a clawed-back
	// dispute that has not closed: a dispute is usually decided within about
	// 75 days of its evidence, and one taken to pre-arbitration later. 180
	// days. Non-positive reads none.
	StripeDisputeWonLookback time.Duration
	// The most clawed-back disputes the won-dispute pass reads in a run, each
	// one store call (and a won one a few more, through the webhook's path),
	// the oldest clawback first. A closed dispute is not read again, so only
	// the disputes still open are read every run.
	// 100. Non-positive reads none.
	StripeDisputeWonMaxReads int
	// The bounded retry of a paid Stripe invoice whose credit fails
	// (stripeCreditErrorRetrySpent): each failure is an error that holds the
	// store's watermark, so the next pass lists the invoice again, until it
	// has failed in this many runs within StripeCreditErrorRetryLookback.
	// The run that spends the last retry records the invoice once as
	// credit_unfulfillable (credit_error), and the watermark moves past it.
	// 24, about a day of hourly runs, as the App Store's unknown_to_store
	// retry: a failure that clears within a day credits as usual. 1 or less
	// records the first failure at once.
	StripeCreditErrorRetryRuns int
	// How far back the runs that spent the retry are counted: 7 days, so a
	// failure seen again after a quiet week starts a new retry. Non-positive
	// counts every earlier run.
	StripeCreditErrorRetryLookback time.Duration
	// How long after its first record an x402 settlement_pending event waits
	// before the x402 leg reads its transaction on its chain
	// (payment_reconcile_x402_pending.go). By then the transaction has landed
	// or never will: the EVM authorization is quoted for 300 s, and a Solana
	// transaction expires with its blockhash in about a minute. 10 minutes.
	// Non-positive reads it at the next run.
	X402SettlementPendingDelay time.Duration
	// How long after its first record a settlement_pending transaction the
	// chain does not show (or cannot be asked about) may wait before it is
	// recorded once for support (credit_unfulfillable, reason
	// settlement_unconfirmed) and no longer read. Long past the delay it can
	// no longer land, so the money either never moved or moved under another
	// transaction the facilitator broadcast in its place, which only a person
	// can find; a day of hourly reads covers a chain source that answered
	// late. A transaction the chain shows but has not finalized, or one that
	// cannot be read (an error), is never handed over this way. 24 hours.
	// Non-positive records it at the first read that does not show it.
	X402SettlementPendingMaxAge time.Duration
}

func DefaultPaymentReconcileSettings() *PaymentReconcileSettings {
	return &PaymentReconcileSettings{
		LegApiBudget:        500,
		RenewalLegApiBudget: 2000,
		RowLimit:            1000,
		LapsedWindow:        90 * 24 * time.Hour,
		// credits left the chain at once beyond this: a wallet to check
		CryptoMaxOrphansPerRun: 3,
		RunTimeBudget:          20 * time.Minute,
		// the App Store keeps 180 days of notification history
		AppleHistoryFirstLookback:   180 * 24 * time.Hour,
		AppleHistoryOverlap:         24 * time.Hour,
		AppleHistoryCoverStartSlack: 2 * 24 * time.Hour,
		AppleHistoryCoverEndSlack:   26 * time.Hour,
		AppleHistoryCreditGrace:     10 * time.Minute,
		StoreRetryDelay:             4 * time.Second,
		StoreRetryJitter:            4 * time.Second,
		StoreRetryMaxDelay:          120 * time.Second,
		RefundLookback:              30 * 24 * time.Hour,
		StripeDisputeLookback:       120 * 24 * time.Hour,
		StripeDisputeWonLookback:    180 * 24 * time.Hour,
		StripeDisputeWonMaxReads:    100,
		// about a day of hourly runs
		StripeCreditErrorRetryRuns:     24,
		StripeCreditErrorRetryLookback: 7 * 24 * time.Hour,
		X402SettlementPendingDelay:     10 * time.Minute,
		X402SettlementPendingMaxAge:    24 * time.Hour,
	}
}

// The leg names: the leg label of the metrics, the details' legs, and the
// evidence of a checkpoint. A closed set.
const (
	// a store whose pass is one leg
	paymentReconcileLegAll = "all"
	// Stripe card gift orders still pending (payment_reconcile_gift.go)
	paymentReconcileLegGiftCheckouts = "gift_checkouts"
	// the Stripe listing of paid invoices since the watermark
	paymentReconcileLegInvoices = "invoices"
	// the open renewals of a store, read one by one
	paymentReconcileLegRenewals = "renewals"
	// Google Play data plans with a window open
	paymentReconcileLegDataPlans = "data_plans"
	// the App Store's notification history: every sale it notified, whatever
	// our records hold (payment_reconcile_apple_history.go)
	paymentReconcileLegHistory = "history"
	// the refunds, disputes and voided purchases a store lists, each handled
	// through its webhook's gate (payment_reconcile_stripe_refunds.go,
	// payment_reconcile_play_voided.go)
	paymentReconcileLegRefunds = "refunds"
)

// The legs of the stores that run their own (paymentReconcileStoreLeg.legs);
// every other store is paymentReconcileLegAll.
var paymentReconcileStoreOwnLegs = map[string][]string{
	model.SubscriptionMarketStripe: {
		paymentReconcileLegGiftCheckouts,
		paymentReconcileLegInvoices,
		paymentReconcileLegRenewals,
		paymentReconcileLegRefunds,
	},
	model.SubscriptionMarketGoogle: {
		paymentReconcileLegDataPlans,
		paymentReconcileLegRenewals,
		paymentReconcileLegRefunds,
	},
	// the App Store's latest renewal per network keeps the one leg it always
	// had (all), beside the notification history
	model.SubscriptionMarketApple: {
		paymentReconcileLegAll,
		paymentReconcileLegHistory,
	},
}

// The legs of a store.
func paymentReconcileLegNames(store string) []string {
	if legs, ok := paymentReconcileStoreOwnLegs[store]; ok {
		return legs
	}
	return []string{paymentReconcileLegAll}
}

// The budget label of urnetwork_payment_reconcile_leg_runs_total.
const (
	paymentReconcileBudgetWithin    = "within"
	paymentReconcileBudgetExhausted = "exhausted"
)

var paymentReconcileLegRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "leg_runs_total",
	Help:      "Real runs of each leg of the hourly payment reconciliation, by store, leg and budget: within (the leg finished its work for the run with calls to spare) or exhausted (it ran out of its store API budget or of the run's time budget, and left the rest for later runs). A leg exhausted on every run means its work has outgrown its budget.",
}, []string{"store", "leg", "budget"})

var paymentReconcileLegCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "calls_total",
	Help:      "Store API calls the hourly payment reconciliation spent, by store and leg, against the leg's per-run budget (urnetwork_payment_reconcile_budget_calls).",
}, []string{"store", "leg"})

var paymentReconcileLegBudget = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "budget_calls",
	Help:      "The store API calls each leg of the hourly payment reconciliation may spend in one run, by store and leg.",
}, []string{"store", "leg"})

var paymentReconcileLegBacklog = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "backlog_items",
	Help:      "Store objects a renewal leg of the hourly payment reconciliation left for later runs of its cycle when this process last ran it (open Stripe subscription invoices, Play purchases); 0 when the run completed the cycle.",
}, []string{"store", "leg"})

var paymentReconcileLegPassStart = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "pass_start_timestamp_seconds",
	Help:      "Unix time the current pass (the Stripe invoice listing) or cycle (a renewal leg) of a paged leg of the hourly payment reconciliation began, when this process last ran it. A pass or cycle older than an hour or two spans runs: its leg's work is larger than its budget.",
}, []string{"store", "leg"})

var paymentReconcileRunTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "run_timestamp_seconds",
	Help:      "Unix time this process last finished a real run of the hourly payment reconciliation: selects the process whose backlog_items and pass_start_timestamp_seconds are current.",
})

func init() {
	prometheus.MustRegister(
		paymentReconcileLegRuns,
		paymentReconcileLegCalls,
		paymentReconcileLegBudget,
		paymentReconcileLegBacklog,
		paymentReconcileLegPassStart,
		paymentReconcileRunTimestamp,
	)
	// every series at zero, so a first run is an increase
	settings := DefaultPaymentReconcileSettings()
	for _, store := range model.PaymentReconcileStores {
		for _, leg := range paymentReconcileLegNames(store) {
			paymentReconcileLegRuns.WithLabelValues(store, leg, paymentReconcileBudgetWithin)
			paymentReconcileLegRuns.WithLabelValues(store, leg, paymentReconcileBudgetExhausted)
			paymentReconcileLegCalls.WithLabelValues(store, leg)
			paymentReconcileLegBudget.WithLabelValues(store, leg).Set(float64(settings.legBudget(leg)))
		}
	}
}

// The budget of a leg.
func (self *PaymentReconcileSettings) legBudget(leg string) int {
	if leg == paymentReconcileLegRenewals {
		return max(self.RenewalLegApiBudget, 0)
	}
	return max(self.LegApiBudget, 0)
}

// One leg of a store's pass in a run (see the header).
type paymentReconcileLeg struct {
	store  string
	name   string
	budget int
	// whether the leg's store errors hold the store's watermark: the Stripe
	// watermark belongs to its invoice listing, so neither a gift order's
	// failure nor an open renewal's holds it
	holdsWatermark bool
	exhausted      bool
	// the run's time budget passed
	deadline bool
}

// The run's settings: its options' or the defaults (a run built by a test).
func (self *paymentReconcileRun) runSettings() *PaymentReconcileSettings {
	if self.settings == nil {
		self.settings = DefaultPaymentReconcileSettings()
	}
	return self.settings
}

// beginLeg starts a leg of store with its own budget; the leg before it ends.
func (self *paymentReconcileRun) beginLeg(store string, name string, holdsWatermark bool) {
	self.endLeg()
	budget := self.runSettings().legBudget(name)
	self.leg = &paymentReconcileLeg{
		store:          store,
		name:           name,
		budget:         budget,
		holdsWatermark: holdsWatermark,
	}
	self.budget = budget
}

// endLeg folds the current leg's budget, calls and exhaustion into its store's
// details, and counts a real run of it. No leg is current after it.
func (self *paymentReconcileRun) endLeg() {
	leg := self.leg
	if leg == nil {
		return
	}
	self.leg = nil
	calls := leg.budget - max(self.budget, 0)
	legDetail := map[string]any{
		"budget": leg.budget,
		"calls":  calls,
	}
	if leg.exhausted {
		legDetail["budget_exhausted"] = true
	}
	if leg.deadline {
		legDetail["deadline"] = true
	}
	detail := self.storeDetail(leg.store)
	legDetails, ok := detail["legs"].(map[string]any)
	if !ok {
		legDetails = map[string]any{}
		detail["legs"] = legDetails
	}
	legDetails[leg.name] = legDetail
	if self.dryRun {
		return
	}
	outcome := paymentReconcileBudgetWithin
	if leg.exhausted {
		outcome = paymentReconcileBudgetExhausted
	}
	paymentReconcileLegRuns.WithLabelValues(leg.store, leg.name, outcome).Inc()
	paymentReconcileLegCalls.WithLabelValues(leg.store, leg.name).Add(float64(calls))
	paymentReconcileLegBudget.WithLabelValues(leg.store, leg.name).Set(float64(leg.budget))
}

// Whether the run's time budget has passed.
func (self *paymentReconcileRun) pastDeadline() bool {
	if self.deadline.IsZero() {
		return false
	}
	clock := self.clock
	if clock == nil {
		clock = server.NowUtc
	}
	return !clock().Before(self.deadline)
}

// Counts one store error: in the run's errors and the store's, and in the
// errors that hold the store's watermark unless the current leg's never do.
func (self *paymentReconcileRun) countStoreError(store string) {
	self.errors += 1
	self.storeResult(store).Errors += 1
	if self.leg != nil && self.leg.store == store && !self.leg.holdsWatermark {
		return
	}
	if self.watermarkErrors == nil {
		self.watermarkErrors = map[string]int{}
	}
	self.watermarkErrors[store] += 1
}

// The store's errors so far that hold its watermark.
func (self *paymentReconcileRun) watermarkErrorCount(store string) int {
	return self.watermarkErrors[store]
}

// The time the store's watermark advances to when its pass completes: the
// start of a listing pass that spanned runs, or the run's start.
func (self *paymentReconcileRun) completedWatermarkTime(store string) time.Time {
	if watermarkTime, ok := self.watermarkTimes[store]; ok {
		return watermarkTime
	}
	return self.now
}

// Sets the time the store's watermark advances to when its pass completes.
func (self *paymentReconcileRun) setCompletedWatermarkTime(store string, watermarkTime time.Time) {
	if self.watermarkTimes == nil {
		self.watermarkTimes = map[string]time.Time{}
	}
	self.watermarkTimes[store] = watermarkTime
}

// readCheckpoint decodes the store leg's latest real checkpoint into
// checkpoint. false when the leg has none or it does not decode: the leg
// starts a new pass or cycle.
func (self *paymentReconcileRun) readCheckpoint(store string, leg string, checkpoint any) bool {
	detailsJson, ok := model.GetPaymentReconcileCheckpointInConn(self.connOwner, self.clientSession.Ctx, store, leg)
	if !ok || detailsJson == "" {
		return false
	}
	if err := json.Unmarshal([]byte(detailsJson), checkpoint); err != nil {
		glog.Errorf("[reconcile]%s: the %s checkpoint does not decode; a new pass starts: %s\n", store, leg, err)
		return false
	}
	return true
}

// writeCheckpoint records where the store leg's next run continues. A dry run
// writes none: it never moves a real run's place. A write that fails leaves
// the leg's previous checkpoint, from which the next run does some work again.
func (self *paymentReconcileRun) writeCheckpoint(store string, leg string, checkpoint any) {
	if self.dryRun {
		return
	}
	checkpointJson, err := json.Marshal(checkpoint)
	if err != nil {
		glog.Errorf("[reconcile]%s: could not encode the %s checkpoint: %s\n", store, leg, err)
		return
	}
	details := map[string]any{}
	if err := json.Unmarshal(checkpointJson, &details); err != nil {
		glog.Errorf("[reconcile]%s: could not encode the %s checkpoint: %s\n", store, leg, err)
		return
	}
	if err := addPaymentReconciliationEvent(self.connOwner, self.clientSession.Ctx, &model.PaymentReconciliationEvent{
		RunId:    self.runId,
		Store:    store,
		Action:   model.PaymentReconcileActionCheckpoint,
		Evidence: leg,
		Details:  details,
	}); err != nil {
		glog.Errorf("[reconcile]%s: could not record the %s checkpoint: %s\n", store, leg, err)
	}
}

// Publishes what a paged leg left for later runs, and when its pass or cycle
// began. backlog < 0 publishes no backlog (the invoice listing cannot count
// what it has not listed).
func (self *paymentReconcileRun) publishPagedLeg(store string, leg string, passStart time.Time, backlog int) {
	detail := self.storeDetail(store)
	detail[leg+"_pass_start"] = passStart.UTC().Format(time.RFC3339)
	if 0 <= backlog {
		detail[leg+"_backlog"] = backlog
	}
	if self.dryRun {
		return
	}
	paymentReconcileLegPassStart.WithLabelValues(store, leg).Set(float64(passStart.Unix()))
	if 0 <= backlog {
		paymentReconcileLegBacklog.WithLabelValues(store, leg).Set(float64(backlog))
	}
}
