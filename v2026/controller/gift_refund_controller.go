package controller

// Refunds and disputes of a gift order's card payment, as the Stripe webhook
// meets them (mmm/GIFTOFPRIVACY.md §5, decision 16; model/gift_refund_model.go):
//
//   - refund.created and charge.refunded on a gift order's charge
//     (stripeHandleRefund): the order's unredeemed codes are voided by the
//     amount refunded, ⌊cumulative refunded / unit price⌋ in all, the highest
//     code first, partial refunds included; a redeemed code's year never
//     ends. A refunded total worth more than the unredeemed codes is recorded
//     as refund_unmatched, which the payment monitor reports, naming the order;
//   - charge.dispute.created and charge.dispute.funds_withdrawn: every
//     unredeemed code is voided at once; redeemed years continue;
//   - charge.dispute.closed lost: the redeemed codes' years end too, and the
//     order is refunded (event revoked: the dispute was counted disputed when
//     it opened);
//   - charge.dispute.closed won: exactly the codes the dispute voided, and the
//     years it ended, come back, and the order is paid again. An order still
//     pending, never fulfilled because the dispute came first, is fulfilled
//     now (stripeFulfillWonDisputeGiftCheckoutInConn): the hourly reconciler does
//     not fulfil it while the dispute holds the funds, and its window may
//     have passed since.
//
// A friend's email that came due while its code was void was withdrawn by the
// delivery (GiftCardFriendTemplate). When the code comes back (a won dispute,
// or a crypto payment credited again), that email is owed again under a new
// key (giftReoweFriendEmailsInTx).
//
// An order paid with Gamma is final sale (the owner, 2026-11-14): it has no
// card charge, so no refund or dispute should ever name it, and one that did
// voids nothing, ends nothing and is recorded for an operator
// (gift_final_sale), never applied as a refund (model.ErrGiftOrderFinalSale).

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// stripeGiftOrderIdForPaymentIntent is the gift order a payment intent's
// checkout session paid for, nil when it paid for none.
func stripeGiftOrderIdForPaymentIntent(ctx context.Context, paymentIntentId string) (*server.Id, error) {
	if paymentIntentId == "" {
		return nil, nil
	}
	sessionId, err := stripeCheckoutSessionIdForPaymentIntent(ctx, paymentIntentId)
	if err != nil || sessionId == "" {
		return nil, err
	}
	return model.GetGiftOrderIdForStripeSession(ctx, sessionId), nil
}

// stripeGiftRefundInTx applies one refund of a gift order's charge (its id and
// amount), or the opening of a dispute (action disputed; its id), in
// stripeHandleRefund's transaction, writing what it did into the event's
// details. Returns the event's action: refund_unmatched when more was
// refunded than the unredeemed codes were worth.
func stripeGiftRefundInTx(
	tx server.PgTx,
	ctx context.Context,
	giftOrderId server.Id,
	refundId string,
	action string,
	amount int,
	details map[string]any,
	now time.Time,
) string {
	details["gift_order"] = giftOrderId.String()
	if model.GiftOrderFinalSaleInTx(tx, ctx, giftOrderId) {
		// paid with Gamma: final sale, and there is no card charge to refund
		// or dispute. Nothing is voided; an operator looks.
		details["reason"] = giftFinalSaleReason
		glog.Errorf("[gift]%s %s names gift order %s, which was paid with Gamma: final sale, nothing is voided\n", action, refundId, giftOrderId)
		return model.PaymentReconcileActionRefundUnmatched
	}
	if action == model.PaymentReconcileActionDisputed {
		voided := model.DisputeGiftOrderCodesInTx(tx, ctx, giftOrderId, refundId, now)
		details["voided_codes"] = len(voided)
		return action
	}
	outcome := model.RefundGiftOrderCodesInTx(tx, ctx, giftOrderId, refundId, int64(amount), now)
	if outcome == nil {
		details["reason"] = "gift_order_not_found"
		return model.PaymentReconcileActionRefundUnmatched
	}
	if outcome.FinalSale {
		details["reason"] = giftFinalSaleReason
		return model.PaymentReconcileActionRefundUnmatched
	}
	details["voided_codes"] = len(outcome.VoidedCodeIds)
	details["refunded_cents"] = outcome.RefundedCents
	details["order_refunded"] = outcome.OrderRefunded
	if outcome.Unfulfilled {
		details["unfulfilled"] = true
	}
	if outcome.Exceeds {
		// every unredeemed code is void, and what was refunded beyond them is
		// for an operator
		details["reason"] = "refund_exceeds_unredeemed_codes"
		glog.Errorf("[gift]refund %s of gift order %s is worth more than its unredeemed codes; every one is void\n", refundId, giftOrderId)
		return model.PaymentReconcileActionRefundUnmatched
	}
	return action
}

// stripeHandleGiftDisputeClosed is charge.dispute.closed for a gift order's
// charge, won or lost, as the webhook meets it
// (stripeHandleGiftDisputeClosedInConn); a failure answers non-2xx so Stripe
// delivers it again.
func stripeHandleGiftDisputeClosed(
	dispute *StripeEventDisputeObject,
	chargeId string,
	giftOrderId server.Id,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if _, err := stripeHandleGiftDisputeClosedInConn(nil, dispute, chargeId, giftOrderId, clientSession, stripeDisputeWonWebhookAudit); err != nil {
		return nil, err
	}
	return &StripeWebhookResult{}, nil
}

// stripeHandleGiftDisputeClosedInConn is a gift order's dispute closed, won or
// lost, once per dispute and outcome (the stripe_refund ledger, keyed
// won/<dispute> or lost/<dispute>), with its event (dispute_won, or revoked for
// the years a loss ended), in one transaction, on the caller's session (nil
// selects the outer acquisition boundary): the webhook's, or the payment
// reconciliation's won-dispute pass on the run's one session. The audit names
// the path that found a won close. An error is a failure a retry can change.
func stripeHandleGiftDisputeClosedInConn(
	connOwner server.PgConn,
	dispute *StripeEventDisputeObject,
	chargeId string,
	giftOrderId server.Id,
	clientSession *session.ClientSession,
	audit stripeDisputeWonAudit,
) (*stripeDisputeWonOutcome, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()
	won := dispute.Status == stripeDisputeStatusWon
	ledgerId := model.StripeRefundLedgerDisputeLostPrefix + dispute.Id
	action := model.PaymentReconcileActionRevoked
	if won {
		ledgerId = model.StripeRefundLedgerDisputeWonPrefix + dispute.Id
		action = model.PaymentReconcileActionDisputeWon
	}

	handled := false
	var networkIds []server.Id
	outcome := &stripeDisputeWonOutcome{}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		handled = false
		networkIds = nil
		outcome = &stripeDisputeWonOutcome{}
		// after a clawback in flight, so the codes it voided are read below
		// (model.LockStripeDisputeInTx)
		model.LockStripeDisputeInTx(tx, ctx, dispute.Id)
		ledgerTag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO stripe_refund (refund_id, charge_id, action)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
			`,
			ledgerId,
			chargeId,
			action,
		))
		if ledgerTag.RowsAffected() == 0 {
			glog.Infof("[gift]dispute %s closed %s already processed; ignoring redelivery\n", dispute.Id, dispute.Status)
			return
		}
		handled = true

		details := map[string]any{
			"charge":     chargeId,
			"event_type": "charge.dispute.closed",
			"status":     dispute.Status,
			"gift_order": giftOrderId.String(),
		}
		if won {
			details["source"] = audit.source
		}
		eventAction := action
		if model.GiftOrderFinalSaleInTx(tx, ctx, giftOrderId) {
			// paid with Gamma: final sale, with no card charge to dispute.
			// Nothing is restored or ended; an operator looks.
			details["reason"] = giftFinalSaleReason
			glog.Errorf("[gift]dispute %s closed %s names gift order %s, which was paid with Gamma: final sale, nothing changes\n", dispute.Id, dispute.Status, giftOrderId)
			eventAction = model.PaymentReconcileActionRefundUnmatched
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE stripe_refund SET action = $2 WHERE refund_id = $1`,
				ledgerId,
				eventAction,
			))
			outcome.reason = giftFinalSaleReason
		} else if won {
			if restoration := model.WinGiftOrderDisputeInTx(tx, ctx, giftOrderId, dispute.Id); restoration != nil {
				restoredCodes, restoredYears := giftRestorationCounts(restoration)
				details["restored_codes"] = restoredCodes
				details["restored_years"] = restoredYears
				details["reowed_emails"] = giftReoweFriendEmailsInTx(ctx, tx, restoration, "dispute/"+dispute.Id, now)
				networkIds = restoration.NetworkIds
				outcome.restored = 0 < restoredCodes+restoredYears
			}
		} else {
			details["reason"] = "dispute_lost"
			if loss := model.LoseGiftOrderDisputeInTx(tx, ctx, giftOrderId, dispute.Id, now); loss != nil {
				details["voided_codes"] = len(loss.VoidedCodeIds)
				details["ended_years"] = len(loss.EndedCodeIds)
				networkIds = loss.EndedNetworkIds
			}
		}
		runId := audit.runId
		if runId == (server.Id{}) {
			runId = server.NewId()
		}
		server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
			RunId:    runId,
			Store:    model.SubscriptionMarketStripe,
			Action:   eventAction,
			Evidence: dispute.Id,
			Details:  details,
		}))
		outcome.handled = true
	}, server.TxReadCommitted, server.OptNoRetry())

	if handled {
		if won {
			countStripeDisputeWon(audit.source, outcome.restored)
		}
		for _, networkId := range networkIds {
			model.UpdateProNetworkInConn(connOwner, ctx, networkId)
		}
		glog.Infof("[gift]dispute %s of gift order %s closed %s (found by the %s)\n", dispute.Id, giftOrderId, dispute.Status, audit.source)
	}
	if won {
		// every delivery tries, so a failure is answered non-2xx and the next
		// delivery fulfils it
		if err := stripeFulfillWonDisputeGiftCheckoutInConn(connOwner, ctx, giftOrderId, audit); err != nil {
			glog.Errorf("[gift]dispute %s of gift order %s was won; the order could not be fulfilled: %s\n", dispute.Id, giftOrderId, err)
			return nil, err
		}
	}
	return outcome, nil
}

// stripeFulfillWonDisputeGiftCheckoutInConn fulfils a card gift order still
// pending whose charge's dispute was won, on the caller's session (nil selects
// the outer acquisition boundary): the dispute came before the order was
// fulfilled, and the hourly reconciler does not fulfil an order while a
// dispute holds its funds (payment_reconcile_gift.go). The order's session is
// read from Stripe, and the order fulfilled through the webhook's path when
// the session is complete and paid and its charge holds the money, the
// dispute aside. Any other order is left as it is. An error is a failure a
// retry can change.
func stripeFulfillWonDisputeGiftCheckoutInConn(connOwner server.PgConn, ctx context.Context, giftOrderId server.Id, audit stripeDisputeWonAudit) error {
	order := model.GetGiftOrderInConn(connOwner, ctx, giftOrderId)
	if order == nil || order.Rail != model.GiftRailStripe || order.Status != model.GiftOrderStatusPending || order.StripeSessionId == "" {
		return nil
	}
	checkoutSession, found, err := stripeReconcileFetchCheckoutSession(ctx, order.StripeSessionId)
	if err != nil {
		return err
	}
	if !found || checkoutSession.Status != "complete" || checkoutSession.Metadata[giftStripeMetadataOrderId] != giftOrderId.String() {
		glog.Infof("[gift]checkout %s of gift order %s, whose dispute was won, is not its complete checkout (found %t): nothing to fulfil\n", order.StripeSessionId, giftOrderId, found)
		return nil
	}
	checkoutComplete := checkoutSession.completedObject()
	if !stripeCheckoutSessionPaid(checkoutComplete) {
		return nil
	}
	charge, err := stripeCheckoutSessionCharge(checkoutSession)
	if err != nil {
		return err
	}
	undisputed := *charge
	undisputed.Disputed = false
	if state := giftCheckoutChargeState(&undisputed); state != giftCheckoutChargeKept {
		glog.Infof("[gift]checkout %s of gift order %s, whose dispute was won, has its charge %s %s: not fulfilled\n", order.StripeSessionId, giftOrderId, charge.Id, state)
		return nil
	}
	outcome, err := stripeFulfillGiftCheckoutInConn(connOwner, ctx, checkoutComplete, giftCheckoutAudit{runId: audit.runId, leg: audit.leg})
	if err != nil {
		return err
	}
	glog.Infof("[gift]checkout %s of gift order %s, whose dispute was won: %s\n", order.StripeSessionId, giftOrderId, outcome)
	return nil
}

// The reason a refund or dispute event records when it names a gift order
// paid with Gamma, which is final sale: nothing was voided or ended.
const giftFinalSaleReason = "gift_final_sale"

// The unredeemed codes a restoration made good again, and the redeemed codes'
// years it put back.
func giftRestorationCounts(restoration *model.GiftRestoration) (codes int, years int) {
	for _, code := range restoration.Codes {
		if code.Year {
			years += 1
		} else {
			codes += 1
		}
	}
	return
}

// giftReoweFriendEmailsInTx owes again, in the transaction that restored
// them, the friends' emails of restored codes that came due while the code was
// void: the delivery withdrew each when it was due. Each is owed under a new
// key, the original's with "/restored/<restoreKey>", due now. The recipient's
// latest email decides, under whichever key owed it (one owed again after an
// earlier restoration included): one sent, or not due yet, is left to the
// outbox. The outbox removes a finished message about a week after it was
// added; for a recipient with none left, the first due time decides, once the
// order's cards were rendered (before that no friend's email was owed yet).
// Returns how many it owed.
func giftReoweFriendEmailsInTx(
	ctx context.Context,
	tx server.PgTx,
	restoration *model.GiftRestoration,
	restoreKey string,
	now time.Time,
) (reowed int) {
	if restoration == nil || restoration.Order == nil || restoration.Order.Delivery != model.GiftDeliveryThem {
		return 0
	}
	order := restoration.Order
	states := model.GetGiftFriendEmailStatesInTx(tx, ctx, order.GiftOrderId)
	for _, code := range restoration.Codes {
		// a redeemed code's friend has their code
		if code.Year || code.N < 0 || len(order.Recipients) <= code.N {
			continue
		}
		recipient := strings.TrimSpace(order.Recipients[code.N])
		if recipient == "" {
			continue
		}
		withdrawn := false
		if state := states[code.N]; state != nil {
			withdrawn = state.SentTime == nil && state.AbandonTime != nil && !state.AbandonTime.Before(code.VoidTime)
		} else if order.PdfReady {
			due := giftFriendDueTime(order)
			withdrawn = !due.Before(code.VoidTime) && !now.Before(due)
		}
		if !withdrawn {
			continue
		}
		if addAccountMessageInTx(ctx, tx, &accountMessage{
			key:      giftFriendEmailKey(order.GiftOrderId, code.N) + "/restored/" + restoreKey,
			userAuth: recipient,
			template: &GiftCardFriendTemplate{
				GiftOrderId:    order.GiftOrderId,
				RecipientIndex: code.N,
			},
		}) {
			reowed += 1
		}
	}
	return
}

// When an order's friends' emails were first due, as the delivery owed them
// once it was paid (giftFriendDeliverTime): 9:00 on its send date in the
// buyer's zone, or when it was paid when that was later or it has no send
// date.
func giftFriendDueTime(order *model.GiftOrder) time.Time {
	paidTime := order.CreateTime
	if order.PaidTime != nil {
		paidTime = *order.PaidTime
	}
	return giftFriendDeliverTime(order, paidTime)
}
