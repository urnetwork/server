package controller

// The won-dispute pass of the Stripe refund leg: the repair of a won dispute
// whose close never reached the server (owner, 2026-12-08: "it is not ok for
// us to not deliver the product when people pay for it").
//
// A dispute's clawback (stripeHandleRefundInConn, from its funds webhook or
// the refund leg's dispute listing) ends the window its charge's invoice paid
// for, voids and ends what its Checkout purchase bought, or voids a gift
// order's unredeemed codes, and the stripe_refund ledger keeps it under the
// dispute id. Only charge.dispute.closed gave any of it back: when that
// webhook was missed, the refund leg skipped the won dispute, and nothing read
// a clawed-back dispute's close again, so the customer's payment stood and
// what it bought stayed cut.
//
// decision table (the dispute as GET /v1/disputes/{id} reads it -> action):
//
//	won                       -> what the clawback took comes back through the
//	    webhook's own path (stripeRestoreWonDisputeInConn), gated by the won
//	    close's ledger key (won/<dispute>), so the webhook and the pass restore
//	    once between them: a subscription's window with its Pro and its cycle's
//	    grant, a data pack's codes and balances, a gift order's codes and years.
//	    The dispute_won event, in the restore's transaction and this run,
//	    says source reconcile, and urnetwork_payment_reconcile_dispute_won_total
//	    counts it under source reconcile (the taskworker dashboard's won-dispute
//	    panel): each one is a won close whose webhook was missed
//	lost, warning_closed, or any other close that is not won
//	                          -> nothing comes back: the clawback stands.
//	    Recorded once (dispute_closed), so the pass reads it no more
//	needs_response, under_review, warning_needs_response, warning_under_review
//	                          -> nothing yet: read again next run
//	the read fails, or names another dispute or charge
//	                          -> the dispute's error; read again next run
//
// Bounds. The pass reads the disputes the ledger holds a clawback of,
// processed within StripeDisputeWonLookback (180 days) and with no close
// recorded (model.ListStripeDisputeClawbacksAwaitingCloseInConn), at most
// StripeDisputeWonMaxReads (100) a run, the oldest clawback first, each one
// read of the dispute (and for a won one the reads of the webhook's path) from
// the refund leg's budget. It only reads Stripe. A dry run reads the same and
// records would_restore and dispute_closed rows tagged dry_run, and restores
// nothing.

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/model"
)

// The store calls the webhook's path makes for a won dispute beyond its read
// of the dispute: the charge, its Checkout session or the invoice its payment
// intent paid where it names none, then the invoice and its subscription.
const stripeDisputeWonPathCalls = 5

var paymentReconcileDisputeWon = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "dispute_won_total",
	Help:      "Won Stripe disputes this process processed, once per dispute, by source (webhook: charge.dispute.closed; reconcile: the hourly reconciliation's won-dispute pass read the close from Stripe because its webhook was missed) and whether what the dispute's clawback took came back (restored: true or false; false when nothing was clawed back or the dispute_won event's reason says why not). A reconcile find means a won dispute's webhook was missed.",
}, []string{"source", "restored"})

func init() {
	prometheus.MustRegister(paymentReconcileDisputeWon)
	// every series at zero, so a first count is an increase
	for _, source := range []string{stripeDisputeWonSourceWebhook, stripeDisputeWonSourceReconcile} {
		for _, restored := range []bool{false, true} {
			paymentReconcileDisputeWon.WithLabelValues(source, strconv.FormatBool(restored))
		}
	}
}

// Counts one won close processed (stripeRestoreWonDisputeInConn,
// stripeHandleGiftDisputeClosedInConn).
func countStripeDisputeWon(source string, restored bool) {
	paymentReconcileDisputeWon.WithLabelValues(source, strconv.FormatBool(restored)).Inc()
}

// Whether a dispute status is a close: won, lost, an inquiry closed, or a
// status Stripe ends a dispute with that this server does not know. The open
// statuses are read again.
func stripeDisputeClosed(status string) bool {
	switch status {
	case "needs_response", "under_review", "warning_needs_response", "warning_under_review", "":
		return false
	}
	return true
}

// reconcileStripeDisputesWon is the won-dispute pass (the file header), in the
// refund leg. false when the leg's budget ran out before it read every
// dispute it listed.
func (self *paymentReconcileRun) reconcileStripeDisputesWon() bool {
	store := model.SubscriptionMarketStripe
	settings := self.runSettings()
	if settings.StripeDisputeWonLookback <= 0 || settings.StripeDisputeWonMaxReads <= 0 {
		return true
	}
	clawbacks, more := model.ListStripeDisputeClawbacksAwaitingCloseInConn(
		self.connOwner,
		self.clientSession.Ctx,
		self.now.Add(-settings.StripeDisputeWonLookback),
		settings.StripeDisputeWonMaxReads,
	)
	if more {
		// read by later runs, as the earlier ones close
		self.storeDetail(store)["dispute_won_more"] = true
	}
	for _, clawback := range clawbacks {
		if !self.isolatePurchase(store, nil, clawback.DisputeId, func() bool {
			return self.reconcileStripeDisputeWon(clawback)
		}) {
			return false
		}
	}
	return true
}

// reconcileStripeDisputeWon reads one clawed-back dispute and acts on its
// close (the decision table). false when the budget ran out before anything
// was acted on.
func (self *paymentReconcileRun) reconcileStripeDisputeWon(clawback *model.StripeDisputeClawback) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe
	self.examine(store)
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, clawback.DisputeId)
	}
	if !self.spend(store) {
		return false
	}
	// a transient failure is sent once more (payment_reconcile_retry.go)
	dispute, err := paymentReconcileStoreCall(self, store, func() (*StripeEventDisputeObject, error) {
		return stripeFetchDispute(ctx, clawback.DisputeId)
	})
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			clawback.DisputeId,
			map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "step": "dispute_won"},
		)
		return true
	}
	if dispute == nil || dispute.Id != clawback.DisputeId || dispute.Charge != clawback.ChargeId {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			clawback.DisputeId,
			map[string]any{"error": "Stripe returned another or a malformed dispute", "leg": paymentReconcileLegRefunds, "step": "dispute_won"},
		)
		return true
	}
	if !stripeDisputeClosed(dispute.Status) {
		// still open: read again next run
		return true
	}
	details := map[string]any{
		"leg":    paymentReconcileLegRefunds,
		"status": dispute.Status,
		"charge": dispute.Charge,
	}
	if dispute.Status != stripeDisputeStatusWon {
		// the clawback stands; once, so the pass reads it no more
		self.recordOnce(store, model.PaymentReconcileActionDisputeClosed, nil, dispute.Id, details)
		return true
	}

	if self.dryRun {
		self.record(store, model.PaymentReconcileActionWouldRestore, nil, dispute.Id, details)
		return true
	}
	for range stripeDisputeWonPathCalls {
		if !self.spend(store) {
			return false
		}
	}
	// the webhook's path reads before it writes, so a transient failure of its
	// reads is sent once more with nothing written; a write refused (an
	// ownership refusal) rolled back whole and is the dispute's error, read
	// again next run (payment_reconcile_retry.go)
	outcome, err := paymentReconcileStoreCall(self, store, func() (*stripeDisputeWonOutcome, error) {
		return stripeRestoreWonDisputeInConn(
			self.connOwner,
			self.clientSession,
			dispute,
			stripeDisputeWonAudit{
				source: stripeDisputeWonSourceReconcile,
				runId:  self.runId,
				leg:    paymentReconcileLegRefunds,
			},
		)
	})
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			dispute.Id,
			map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "step": "dispute_won"},
		)
		return true
	}
	if outcome.handled {
		// the restore's own dispute_won event is the audit row, in this run
		self.countDisputeWonRestored(store, outcome.restored)
	}
	return true
}

// Counts one won close the pass processed, in the run's result and the
// heartbeat's store details.
func (self *paymentReconcileRun) countDisputeWonRestored(store string, restored bool) {
	summary := self.storeResult(store)
	summary.DisputesWon += 1
	self.storeDetail(store)["disputes_won"] = summary.DisputesWon
	if restored {
		summary.DisputesRestored += 1
		self.storeDetail(store)["disputes_restored"] = summary.DisputesRestored
	}
}
