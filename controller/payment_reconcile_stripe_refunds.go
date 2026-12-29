package controller

// The Stripe refund leg of the payment reconciliation: the repair of a refund
// or a dispute whose webhook never ended what it bought (owner, 2026-12-09:
// "Fix our reconciliation to remove subs that have been refunded").
//
// A refund or a dispute reaches the server only through its webhooks
// (charge.refunded, refund.created, charge.dispute.*). The clawback
// (stripeHandleRefund) ends the window the refunded invoice paid for, or voids
// and ends what a Checkout purchase bought. When every delivery of a refund's
// webhooks failed, nothing ended it, and the open-renewal leg reads the
// charge only for a subscription canceled inside its paid period: an active
// subscription whose invoice was refunded, or disputed, stayed Pro for the
// whole window, and its revenue kept counting.
//
// decision table (Stripe object -> action):
//
//	refund succeeded or pending, not in the stripe_refund ledger -> its
//	    charge is read and the refund handled through the webhook's gate
//	    (stripeHandleRefundInConn): a full refund ends the window its invoice
//	    paid for, or what its Checkout purchase bought; a partial refund
//	    ends nothing (what the charge bought stays paid for) and is recorded
//	    with partial for the operator, as the webhook records it
//	refund or dispute of a person's own compute credit (a pack, a top-up, a
//	    plan's month, pay as you go), not in the ledger    -> its credit is
//	    reversed after the run (compute_stripe_reversal.go); one whose credit
//	    isn't written yet is read again by the next run
//	refund failed or canceled                              -> nothing: the
//	    money stayed with us
//	refund already in the ledger                           -> nothing, and no
//	    store call
//	dispute with the funds withdrawn (needs_response, under_review, lost),
//	    not in the ledger                                  -> handled through
//	    the same gate, as charge.dispute.created
//	inquiry (warning_*)                                    -> nothing: no funds
//	    left (charge.dispute.funds_withdrawn ends it if it becomes a dispute)
//	dispute won, never clawed back                         -> nothing: the
//	    money is ours again and nothing was cut
//	dispute clawed back (in the ledger), its close not recorded -> read by
//	    the won-dispute pass (payment_reconcile_stripe_dispute_won.go), first
//	    in every run: a won close gives back what the clawback took, through
//	    the webhook's path, when charge.dispute.closed was missed
//
// The ledger, keyed on the refund or dispute id inside the clawback's
// transaction, makes the leg and a late webhook one clawback between them.
// The end is scoped to the refunded invoice's renewal (or the purchase's
// codes and balances): a network's other subscriptions, its make-good years
// (market manual) and its other purchases keep their windows, and its Pro
// cycle grant ends only when no other supporter window is open.
//
// Every pass lists the refunds created within RefundLookback, newest first,
// then the disputes created within StripeDisputeLookback, so the leg never
// holds the store's watermark, which belongs to the invoice listing, and a
// refund that failed to process is read again by every pass while it is in
// the window. A pass the budget cuts short leaves a checkpoint the next run
// continues from.

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A refund as GET /v1/refunds lists it. charge and payment_intent are ids
// (never expanded here).
type stripeReconcileRefund struct {
	Id            string `json:"id"`
	Charge        string `json:"charge"`
	PaymentIntent string `json:"payment_intent"`
	Amount        int    `json:"amount"`
	// pending, requires_action, succeeded, failed or canceled
	Status string `json:"status"`
	// names the compute ledger's own refunds
	Metadata map[string]string `json:"metadata"`
}

type stripeReconcileRefundList struct {
	Data    []*stripeReconcileRefund `json:"data"`
	HasMore bool                     `json:"has_more"`
}

type stripeReconcileDisputeList struct {
	Data    []*StripeEventDisputeObject `json:"data"`
	HasMore bool                        `json:"has_more"`
}

// The refund statuses that gave no money back: the refund failed or was
// canceled, and the charge keeps what it took. A fact of Stripe's API.
func stripeRefundReturnedNothing(status string) bool {
	return status == "failed" || status == "canceled"
}

// The refund leg's checkpoint, written while a pass is in progress: a run left
// it before it listed everything since PassSince.
type stripeRefundsCheckpoint struct {
	// the refunds of the pass were created at or after it
	PassSince *time.Time `json:"pass_since,omitempty"`
	// when the pass in progress began
	PassStart *time.Time `json:"pass_start,omitempty"`
	// the last refund the pass handled; "" when it handled none yet
	RefundsAfter string `json:"refunds_after,omitempty"`
	// the pass listed every refund of its window and reads the disputes
	RefundsDone bool `json:"refunds_done,omitempty"`
	// the last dispute the pass handled; "" when it handled none yet
	DisputesAfter string `json:"disputes_after,omitempty"`
	// the run's refunds and disputes examined, for the operator
	Examined int `json:"examined"`
	// the run completed a pass
	Complete bool `json:"complete,omitempty"`
}

// reconcileStripeRefunds is the refund leg (see the file header).
func (self *paymentReconcileRun) reconcileStripeRefunds() {
	store := model.SubscriptionMarketStripe
	settings := self.runSettings()

	passSince := self.now.Add(-max(settings.RefundLookback, 0))
	passStart := self.now
	refundsAfter := ""
	refundsDone := false
	disputesAfter := ""
	checkpoint := &stripeRefundsCheckpoint{}
	resumed := self.readCheckpoint(store, paymentReconcileLegRefunds, checkpoint) &&
		checkpoint.PassSince != nil && checkpoint.PassStart != nil
	if resumed {
		// a pass a run left: the same window, after what it handled
		passSince = *checkpoint.PassSince
		passStart = *checkpoint.PassStart
		refundsAfter = checkpoint.RefundsAfter
		refundsDone = checkpoint.RefundsDone
		disputesAfter = checkpoint.DisputesAfter
	}

	// the won-dispute pass first, so a long listing never leaves its few reads
	// without budget (payment_reconcile_stripe_dispute_won.go); when the
	// budget runs out in it, the listing below finds none either and
	// continues from its checkpoint next run
	self.reconcileStripeDisputesWon()

	examinedBefore := self.storeResult(store).Examined
	complete := false
	restart := false

	// reads one listed page, after the object id after; ok false when the
	// page was not served (an error recorded, or the budget spent)
	listPage := func(after string, read func() (any, error)) (any, bool) {
		if !self.spend(store) {
			return nil, false
		}
		page, err := paymentReconcileStoreCall(self, store, read)
		if err != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				nil,
				"",
				map[string]any{"error": fmt.Sprintf("list: %s", err), "leg": paymentReconcileLegRefunds},
			)
			var statusErr *server.HttpStatusError
			if after != "" && errors.As(err, &statusErr) &&
				400 <= statusErr.StatusCode && statusErr.StatusCode < 500 &&
				statusErr.StatusCode != http.StatusTooManyRequests {
				// Stripe refuses to list after the checkpoint's object: the next
				// run begins the pass again rather than ask the same
				restart = true
			}
			return nil, false
		}
		return page, true
	}

	func() {
		for !refundsDone {
			listUrl := fmt.Sprintf(
				"%s/v1/refunds?%s",
				stripeApiBaseUrl,
				url.Values{
					"created[gte]": []string{fmt.Sprintf("%d", passSince.Unix())},
					"limit":        []string{"100"},
				}.Encode(),
			)
			pageUrl := listUrl
			if refundsAfter != "" {
				pageUrl = fmt.Sprintf("%s&starting_after=%s", listUrl, url.QueryEscape(refundsAfter))
			}
			page, ok := listPage(refundsAfter, func() (any, error) {
				return server.HttpGetRequireStatusOk[*stripeReconcileRefundList](
					self.clientSession.Ctx,
					pageUrl,
					stripeAuthHeader,
					server.ResponseJsonObject[*stripeReconcileRefundList],
				)
			})
			if !ok {
				return
			}
			refundList := page.(*stripeReconcileRefundList)
			for _, refund := range refundList.Data {
				if refund == nil || refund.Id == "" {
					continue
				}
				if !self.isolatePurchase(store, nil, refund.Id, func() bool {
					return self.reconcileStripeRefund(refund)
				}) {
					return
				}
				refundsAfter = refund.Id
			}
			if !refundList.HasMore || len(refundList.Data) == 0 {
				refundsDone = true
			}
		}

		disputeSince := self.now.Add(-max(settings.StripeDisputeLookback, 0))
		for {
			listUrl := fmt.Sprintf(
				"%s/v1/disputes?%s",
				stripeApiBaseUrl,
				url.Values{
					"created[gte]": []string{fmt.Sprintf("%d", disputeSince.Unix())},
					"limit":        []string{"100"},
				}.Encode(),
			)
			pageUrl := listUrl
			if disputesAfter != "" {
				pageUrl = fmt.Sprintf("%s&starting_after=%s", listUrl, url.QueryEscape(disputesAfter))
			}
			page, ok := listPage(disputesAfter, func() (any, error) {
				return server.HttpGetRequireStatusOk[*stripeReconcileDisputeList](
					self.clientSession.Ctx,
					pageUrl,
					stripeAuthHeader,
					server.ResponseJsonObject[*stripeReconcileDisputeList],
				)
			})
			if !ok {
				return
			}
			disputeList := page.(*stripeReconcileDisputeList)
			for _, dispute := range disputeList.Data {
				if dispute == nil || dispute.Id == "" {
					continue
				}
				if !self.isolatePurchase(store, nil, dispute.Id, func() bool {
					return self.reconcileStripeDispute(dispute)
				}) {
					return
				}
				disputesAfter = dispute.Id
			}
			if !disputeList.HasMore || len(disputeList.Data) == 0 {
				complete = true
				return
			}
		}
	}()

	next := &stripeRefundsCheckpoint{
		Examined: self.storeResult(store).Examined - examinedBefore,
		Complete: complete,
	}
	if !complete && !restart {
		next.PassSince = &passSince
		next.PassStart = &passStart
		next.RefundsAfter = refundsAfter
		next.RefundsDone = refundsDone
		next.DisputesAfter = disputesAfter
	}
	// a run that begins and completes its pass leaves nothing to continue,
	// and a checkpoint that says so is already the latest
	if resumed || next.PassStart != nil {
		self.writeCheckpoint(store, paymentReconcileLegRefunds, next)
	}
	self.publishPagedLeg(store, paymentReconcileLegRefunds, passStart, -1)
}

// reconcileStripeRefund examines one listed refund and handles it through the
// webhook's gate when no webhook did (the decision table above). false when
// the budget ran out before the refund was done: nothing of it was acted on.
func (self *paymentReconcileRun) reconcileStripeRefund(refund *stripeReconcileRefund) bool {
	store := model.SubscriptionMarketStripe
	self.examine(store)
	if refund.Charge == "" || stripeRefundReturnedNothing(refund.Status) {
		return true
	}
	if _, processed := model.GetStripeRefundLedgerActionInConn(self.connOwner, self.clientSession.Ctx, refund.Id); processed {
		// a webhook, or an earlier run, handled it
		return true
	}
	return self.reconcileStripeChargeReversal(
		refund.Id,
		refund.Charge,
		refund.Amount,
		model.PaymentReconcileActionRefunded,
		refund.Metadata[ComputeStripeMetadataRefund] != "",
	)
}

// reconcileStripeDispute examines one listed dispute and claws back what its
// charge bought when the funds left and no webhook did. false when the budget
// ran out before the dispute was done.
func (self *paymentReconcileRun) reconcileStripeDispute(dispute *StripeEventDisputeObject) bool {
	store := model.SubscriptionMarketStripe
	self.examine(store)
	if dispute.Charge == "" ||
		strings.HasPrefix(dispute.Status, stripeDisputeStatusInquiryPrefix) ||
		dispute.Status == stripeDisputeStatusWon {
		return true
	}
	if _, processed := model.GetStripeRefundLedgerActionInConn(self.connOwner, self.clientSession.Ctx, dispute.Id); processed {
		return true
	}
	return self.reconcileStripeChargeReversal(
		dispute.Id,
		dispute.Charge,
		dispute.Amount,
		model.PaymentReconcileActionDisputed,
		false,
	)
}

// Reads the charge a refund or dispute (reversalId) took money back from, and
// handles the reversal through the webhook's gate (stripeHandleRefundInConn),
// or in a dry run records what the gate would end. A dispute keeps nothing of
// the charge; a refund keeps what the charge still holds. byComputeLedger is a
// refund the compute ledger made itself. false when the budget ran out before
// anything was acted on.
func (self *paymentReconcileRun) reconcileStripeChargeReversal(
	reversalId string,
	chargeId string,
	amount int,
	action string,
	byComputeLedger bool,
) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketStripe
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, reversalId)
	}
	if !self.spend(store) {
		return false
	}
	// a transient failure is sent once more (payment_reconcile_retry.go)
	charge, err := paymentReconcileStoreCall(self, store, func() (*StripeEventChargeObject, error) {
		return stripeFetchCharge(ctx, chargeId)
	})
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			reversalId,
			map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "charge": chargeId},
		)
		return true
	}
	if charge == nil || charge.Id != chargeId {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			reversalId,
			map[string]any{"error": "Stripe returned another or a malformed charge", "leg": paymentReconcileLegRefunds, "charge": chargeId},
		)
		return true
	}
	if charge.neverCaptured() {
		// a released authorization: nothing was paid, so nothing ends
		return true
	}
	keepsPaidAmount := false
	if action == model.PaymentReconcileActionRefunded {
		keepsPaidAmount = charge.keepsPaidAmount(amount)
	}
	details := map[string]any{
		"leg":    paymentReconcileLegRefunds,
		"action": action,
		"charge": charge.Id,
	}
	if charge.Invoice != "" {
		details["invoice"] = charge.Invoice
		details["transaction_ids"] = []string{charge.Invoice}
	}
	if 0 < amount {
		details["amount"] = amount
	}

	if taken, done := self.reconcileStripeComputeOwn(charge, &stripeComputeReversal{
		charge: charge, reversalId: reversalId, action: action, amount: amount, details: details,
		own: &computeStripeReversal{
			ids: []string{reversalId}, chargeId: charge.Id, chargeback: action == model.PaymentReconcileActionDisputed,
			byLedger: byComputeLedger, partial: keepsPaidAmount,
		},
	}); taken || !done {
		return done
	}

	if self.dryRun {
		if keepsPaidAmount {
			// a partial refund ends nothing
			return true
		}
		var networkId *server.Id
		if charge.Invoice != "" {
			ledgerNetworkId, credited := model.GetStripeInvoiceNetworkIdInConn(self.connOwner, ctx, charge.Invoice)
			if !credited {
				// the gate would record the refund as unmatched and end nothing
				return true
			}
			networkId = &ledgerNetworkId
		}
		self.record(store, model.PaymentReconcileActionWouldEnd, networkId, reversalId, details)
		return true
	}

	invoiceId := charge.Invoice
	if invoiceId == "" && charge.PaymentIntent != "" {
		// the gate reads the Checkout session the charge was paid through, and
		// the invoice where there is none
		for range 2 {
			if !self.spend(store) {
				return false
			}
		}
		if !keepsPaidAmount && server.SidecarMg6Linked() {
			// what it billed, read here too
			if !self.spend(store) {
				return false
			}
			invoiceId, err = paymentReconcileStoreCall(self, store, func() (string, error) {
				return stripeInvoiceIdForPaymentIntent(ctx, charge.PaymentIntent)
			})
			if err != nil {
				self.record(
					store,
					model.PaymentReconcileActionError,
					nil,
					reversalId,
					map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "charge": charge.Id},
				)
				return true
			}
		}
	}
	if !keepsPaidAmount && server.SidecarMg6Linked() {
		if model.GetTeamCardPaymentInConn(self.connOwner, ctx, invoiceId) != nil {
			// the gate reads a Team's invoice and its subscription
			// (stripeReversedTeamPaymentInConn)
			for range 2 {
				if !self.spend(store) {
					return false
				}
			}
		}
		if networkId, credited := model.GetStripeInvoiceNetworkIdInConn(self.connOwner, ctx, invoiceId); credited &&
			stripeInvoiceBilledComputeInConn(self.connOwner, ctx, networkId, invoiceId) {
			// it billed compute credit, whose ledger waits for the run's end
			self.stripeCompute = append(self.stripeCompute, &stripeComputeReversal{
				networkId: networkId, charge: charge, invoiceId: invoiceId,
				reversalId: reversalId, action: action, amount: amount, details: details,
			})
			return true
		}
	}
	// the gate reads before it writes, so a transient failure of its read is
	// sent once more with nothing written (payment_reconcile_retry.go)
	type reversalOutcome struct {
		handled         bool
		endedNetworkIds []server.Id
	}
	outcome, err := paymentReconcileStoreCall(self, store, func() (*reversalOutcome, error) {
		handled, endedNetworkIds, err := stripeHandleRefundInConn(
			self.connOwner,
			self.clientSession,
			reversalId,
			charge.Id,
			charge.Invoice,
			charge.PaymentIntent,
			action,
			"reconcile",
			amount,
			keepsPaidAmount,
		)
		return &reversalOutcome{handled: handled, endedNetworkIds: endedNetworkIds}, err
	})
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			reversalId,
			map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "charge": charge.Id},
		)
		return true
	}
	if !outcome.handled {
		// a webhook got there first
		return true
	}
	// the evidence names a customer's purchase: it goes in the audit row
	// only, never the log
	for _, networkId := range outcome.endedNetworkIds {
		self.record(store, model.PaymentReconcileActionEnded, &networkId, reversalId, details)
	}
	return true
}
