package controller

// When a Stripe checkout's payment has cleared, so what it bought can be
// delivered (owner, 2026-11-13).
//
// Checkout completes a session as soon as the customer finishes it. With a
// card the money is in by then (payment_status paid). With a delayed method,
// a bank debit or transfer (ACH, SEPA, pay by bank), the session completes
// unpaid and the money arrives days later, or never: 35 of 45 data-pack
// checkouts offered such a method. checkout.session.completed used to fulfil
// every session it was sent, so a data pack paid by a debit that later failed
// was delivered for free. Now:
//
//   - a session is fulfilled only once it is paid: on checkout.session.completed
//     for a payment that cleared at once, and on
//     checkout.session.async_payment_succeeded for a delayed one, both through
//     stripeHandleCheckoutSessionCompleted, whose balance-code ledger (one
//     purchase event id per line) fulfils each line once, whichever of them,
//     and the client's report (VerifyStripeCheckout), arrives first;
//   - checkout.session.async_payment_failed fulfils nothing and records the
//     failure once per session for support, as a payment_failed
//     payment_reconciliation_event;
//   - between the two, nothing of the network's files is deleted for the end of
//     its plan (stripeKeepCheckoutPayment);
//   - a paid data pack's charge is read before its codes are made, and one
//     that gave the money back, or that a dispute holds, is not fulfilled
//     (see the charge's section below).
//
// A Pro checkout fulfils nothing here either way: its subscription credits on
// invoice.paid, which Stripe sends only for a paid invoice.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The payment status of a checkout session whose money is in. A session can
// also be unpaid (a delayed payment on its way) or no_payment_required (a
// trial, or a total of zero).
const stripeCheckoutPaymentStatusPaid = "paid"

// The payment status of a session that was completed and whose delayed payment
// is still to come.
const stripeCheckoutPaymentStatusUnpaid = "unpaid"

// What keeps the payments on their way. Replaceable only by hermetic tests (no
// database in that env); production never mutates them.
var (
	stripeAddUnpaidCheckout = model.AddNetworkCheckoutUnpaid
	stripeEndUnpaidCheckout = model.EndNetworkCheckoutUnpaid
)

// The networks a checkout session names: the one it was made for, and those in
// the metadata of compute's and the Teams' sessions.
func stripeCheckoutNetworkIds(checkout *StripeEventCheckoutCompleteObject) (networkIds []server.Id) {
	for _, named := range []string{checkout.ClientReferenceId, checkout.Metadata[computeStripeMetadataNetwork], checkout.Metadata[stripeMetadataNetworkId]} {
		if networkId, err := server.ParseId(named); err == nil && !slices.Contains(networkIds, networkId) {
			networkIds = append(networkIds, networkId)
		}
	}
	return
}

// Keeps that somebody paid for the network by a method whose money takes days,
// so that nothing of it is deleted meanwhile (model/network_payment_under_way.go),
// from the event that says so until the one that says that the money came or
// that none will. A payment that can't be kept fails the delivery, so Stripe
// delivers it again; one whose end can't be kept ends by itself, and must not
// hold up what the event is for. A gift pays for another's network.
func stripeKeepCheckoutPayment(ctx context.Context, stripeWebhook *StripeWebhookArgs) error {
	if stripeWebhook.Data == nil {
		return nil
	}
	switch stripeWebhook.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed":
	default:
		return nil
	}
	checkout := &StripeEventCheckoutCompleteObject{}
	if err := json.Unmarshal(stripeWebhook.Data.Object, checkout); err != nil {
		// its own handler says so
		return nil
	}
	if stripeGiftCheckout(checkout) {
		return nil
	}
	for _, networkId := range stripeCheckoutNetworkIds(checkout) {
		switch {
		case stripeWebhook.Type == "checkout.session.completed":
			if checkout.PaymentStatus != stripeCheckoutPaymentStatusUnpaid {
				continue
			}
			if err := stripeAddUnpaidCheckout(ctx, networkId, checkout.Id, server.NowUtc()); err != nil {
				return err
			}
		case stripeWebhook.Type == "checkout.session.async_payment_succeeded" && !stripeCheckoutSessionPaid(checkout):
		default:
			if err := stripeEndUnpaidCheckout(ctx, networkId, checkout.Id, stripeCheckoutSessionPaid(checkout), server.NowUtc()); err != nil {
				glog.Errorf("[sub]checkout %s: the end of its payment was not kept, so it counts as on its way until its time is over: %s\n", checkout.Id, err)
			}
		}
	}
	return nil
}

// Whether the session's payment cleared, so what it bought can be delivered.
func stripeCheckoutSessionPaid(checkoutComplete *StripeEventCheckoutCompleteObject) bool {
	return checkoutComplete.PaymentStatus == stripeCheckoutPaymentStatusPaid
}

// The durable record of a checkout's failed delayed payment. Replaceable only
// by hermetic tests (no database in that env); production never mutates it.
var stripeRecordCheckoutPaymentFailed = model.AddPaymentReconciliationEventOnce

// checkout.session.async_payment_failed: the delayed payment of a completed
// checkout failed. Nothing is fulfilled; the failure is recorded once per
// session (PaymentReconcileActionPaymentFailed) with what support needs to
// answer the customer: the session, its network when it names one, the amount
// and the customer's email. Answers 200 once the record is durable; a record
// that cannot be written fails the delivery, so Stripe delivers it again.
func stripeHandleCheckoutSessionAsyncPaymentFailed(
	checkout *StripeEventCheckoutCompleteObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if checkout.Id == "" {
		glog.Infof("[sub]checkout.session.async_payment_failed with no session id; ignoring\n")
		return &StripeWebhookResult{}, nil
	}
	var networkId *server.Id
	if checkout.ClientReferenceId != "" {
		if id, err := server.ParseId(checkout.ClientReferenceId); err == nil {
			networkId = &id
		}
	}
	customerEmail := ""
	if checkout.CustomerDetails != nil {
		customerEmail = checkout.CustomerDetails.Email
	}
	added, err := stripeRecordCheckoutPaymentFailed(clientSession.Ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketStripe,
		NetworkId: networkId,
		Action:    model.PaymentReconcileActionPaymentFailed,
		Evidence:  checkout.Id,
		Details: map[string]any{
			"reason":         "async_payment_failed",
			"leg":            "webhook",
			"mode":           checkout.Mode,
			"payment_status": checkout.PaymentStatus,
			"amount_total":   checkout.AmountTotal,
			"subscription":   checkout.Subscription,
			// for support only; it never picks an account
			"customer_email": customerEmail,
		},
	})
	if err != nil {
		glog.Errorf("[sub]checkout %s: could not record its failed delayed payment: %s\n", checkout.Id, err)
		return nil, err
	}
	if added {
		glog.Infof("[sub]checkout %s (network %v): its delayed payment failed; nothing was fulfilled\n", checkout.Id, networkId)
	}
	return &StripeWebhookResult{}, nil
}

// ----- a data pack's charge, read before its codes are made -----
//
// Paid is not enough to make a data pack's codes (owner follow-up to the
// 2026-12-09 audit). A refund or a dispute can take the money back before the
// checkout is fulfilled: a delayed payment method clears days later, and a
// fulfilment can fail and be retried. Their clawback (stripeHandleRefund) then
// finds no code to void, records refund_unmatched and spends the refund's
// ledger key, and a later delivery of the paid checkout (a
// checkout.session.completed retry, the client's report) made a live code
// from the old paid payload. So before any code is made, the session's
// charge, its payment intent's latest charge, is read from Stripe, as the
// gift paths read it (payment_reconcile_gift.go):
//
//	the charge holds its money, or part of it     -> fulfilled. A partial
//	    refund leaves what the charge bought paid for, as its clawback does
//	refunded in full                              -> never fulfilled; recorded
//	    once for support (store stripe, refunded, evidence the session)
//	disputed, and every dispute is an inquiry     -> fulfilled: no funds left,
//	    (warning_*) or won                           or they came back
//	disputed, a dispute withdrew the funds and    -> not fulfilled, with no
//	    is not closed                                record; a won close
//	                                                 fulfils it
//	                                                 (stripeHandleDisputeClosed),
//	                                                 and a lost one leaves it
//	disputed, a dispute lost                      -> never fulfilled; recorded
//	                                                 once, as a refund
//	Stripe cannot be read, or the charge has not  -> an error: the delivery
//	    succeeded                                    fails, and Stripe delivers
//	                                                 it again
//
// A refund that lands between the read and the commit of the code still finds
// no code; its refund_unmatched event names the session, for an operator.

// What a fulfilment of a checkout session did (stripeFulfillCheckoutSession).
type stripeCheckoutFulfilment string

const (
	// not paid yet: nothing is owed until the payment clears
	stripeCheckoutFulfilmentUnpaid stripeCheckoutFulfilment = "unpaid"
	// fulfilled, now or before, or nothing of it is fulfilled here (a Pro
	// plan's and a Team's invoice.paid credits it)
	stripeCheckoutFulfilmentFulfilled stripeCheckoutFulfilment = "fulfilled"
	// its charge gave the money back: never fulfilled
	stripeCheckoutFulfilmentRefused stripeCheckoutFulfilment = "refused"
	// a dispute withdrew its charge's funds: fulfilled if the dispute is won
	stripeCheckoutFulfilmentWaiting stripeCheckoutFulfilment = "waiting"
)

// What a charge's disputes say of its money (stripeChargeDisputesVerdict).
const (
	// no dispute kept the funds: each is an inquiry (warning_*), which takes
	// nothing, or was won, which gave them back
	stripeChargeDisputesClear = "clear"
	// a dispute withdrew the funds and has not closed: they may come back
	stripeChargeDisputesOpen = "open"
	// a dispute was lost: the funds are gone
	stripeChargeDisputesLost = "lost"
)

// Judges a charge's disputes. A status this server does not know is open: the
// funds are not known to be back.
func stripeChargeDisputesVerdict(disputes []*StripeEventDisputeObject) string {
	verdict := stripeChargeDisputesClear
	for _, dispute := range disputes {
		switch {
		case dispute.Status == stripeDisputeStatusLost:
			return stripeChargeDisputesLost
		case dispute.Status == stripeDisputeStatusWon:
		case strings.HasPrefix(dispute.Status, stripeDisputeStatusInquiryPrefix):
		default:
			verdict = stripeChargeDisputesOpen
		}
	}
	return verdict
}

// The statuses of a charge's disputes, for a record.
func stripeChargeDisputeStatuses(disputes []*StripeEventDisputeObject) []string {
	statuses := []string{}
	for _, dispute := range disputes {
		statuses = append(statuses, dispute.Status)
	}
	return statuses
}

// The disputes of a charge, GET /v1/disputes?charge=<id>. An error when the
// read fails, and when Stripe lists no dispute of the charge: the caller asks
// only of a disputed charge, so the money cannot be judged.
func stripeListChargeDisputes(ctx context.Context, chargeId string) ([]*StripeEventDisputeObject, error) {
	disputeList, err := server.HttpGetRequireStatusOk[*stripeReconcileDisputeList](
		ctx,
		fmt.Sprintf(
			"%s/v1/disputes?%s",
			stripeApiBaseUrl,
			url.Values{"charge": []string{chargeId}, "limit": []string{"100"}}.Encode(),
		),
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeReconcileDisputeList],
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the disputes of charge %s: %w", chargeId, err)
	}
	disputes := []*StripeEventDisputeObject{}
	if disputeList != nil {
		for _, dispute := range disputeList.Data {
			if dispute != nil && dispute.Charge == chargeId {
				disputes = append(disputes, dispute)
			}
		}
	}
	if len(disputes) == 0 {
		return nil, fmt.Errorf("charge %s is disputed, and Stripe lists no dispute of it", chargeId)
	}
	return disputes, nil
}

// What the charge of a paid data pack says of its fulfilment
// (stripeDataPackChargeVerdict). The ones that refuse it are the reasons of
// its record.
const (
	// the charge holds its money, or part of it: fulfil
	stripeDataPackChargeKept = "kept"
	// refunded in full: never fulfilled
	stripeDataPackChargeRefunded = "charge_refunded"
	// a dispute lost: never fulfilled
	stripeDataPackChargeDisputeLost = "dispute_lost"
	// a dispute withdrew the funds and has not closed: not fulfilled yet
	stripeDataPackChargeDisputeOpen = "dispute_open"
)

// Judges the charge of a paid data pack, with the verdict of its disputes
// when it is disputed ("" when they were not read, which is open). A partial
// refund keeps what the charge bought, as its clawback does
// (stripeHandleRefund).
func stripeDataPackChargeVerdict(charge *stripeReconcileCharge, disputesVerdict string) string {
	switch {
	case charge.Refunded || (0 < charge.Amount && charge.Amount <= charge.AmountRefunded):
		return stripeDataPackChargeRefunded
	case !charge.Disputed || disputesVerdict == stripeChargeDisputesClear:
		return stripeDataPackChargeKept
	case disputesVerdict == stripeChargeDisputesLost:
		return stripeDataPackChargeDisputeLost
	default:
		return stripeDataPackChargeDisputeOpen
	}
}

// Reads the charge that paid a data pack's checkout session, its payment
// intent's latest charge (stripeReconcileFetchCheckoutSession), with its
// disputes when it is disputed, and judges it (stripeDataPackChargeVerdict).
// details describe the charge for a record. An error when Stripe cannot be
// read, or the charge cannot be judged (none, or one that has not
// succeeded): nothing is fulfilled then.
func stripeReadDataPackCharge(ctx context.Context, sessionId string) (verdict string, details map[string]any, returnErr error) {
	checkoutSession, found, err := stripeReconcileFetchCheckoutSession(ctx, sessionId)
	if err != nil {
		return "", nil, err
	}
	if !found {
		return "", nil, fmt.Errorf("checkout session %s: Stripe does not know it", sessionId)
	}
	charge, err := stripeCheckoutSessionCharge(checkoutSession)
	if err != nil {
		return "", nil, fmt.Errorf("checkout session %s: %w", sessionId, err)
	}
	details = map[string]any{
		"charge":                 charge.Id,
		"charge_amount":          charge.Amount,
		"charge_amount_refunded": charge.AmountRefunded,
		"charge_disputed":        charge.Disputed,
	}
	if charge.Status != "succeeded" {
		return "", details, fmt.Errorf("checkout session %s: its charge %s is %q", sessionId, charge.Id, charge.Status)
	}
	disputesVerdict := ""
	refunded := stripeDataPackChargeVerdict(charge, stripeChargeDisputesClear) == stripeDataPackChargeRefunded
	if charge.Disputed && !refunded {
		// the flag stays on a charge whose dispute was an inquiry, or was
		// won: its disputes say whether the money is ours
		disputes, err := stripeListChargeDisputes(ctx, charge.Id)
		if err != nil {
			return "", details, err
		}
		disputesVerdict = stripeChargeDisputesVerdict(disputes)
		details["dispute_statuses"] = stripeChargeDisputeStatuses(disputes)
	}
	return stripeDataPackChargeVerdict(charge, disputesVerdict), details, nil
}

// The durable record of a data pack never fulfilled because its charge gave
// the money back. Replaceable only by hermetic tests (no database in that
// env); production never mutates it.
var stripeRecordDataPackNotFulfilled = model.AddPaymentReconciliationEventOnce

// Records, once per session, a paid data pack checkout whose charge gave the
// money back before it was fulfilled (verdict is why): a refunded event of
// store stripe whose evidence is the session, for support. The clawback's own
// event names the refund or the dispute; it found no code. A record that
// cannot be written is an error, so the delivery fails and Stripe delivers it
// again.
func stripeRecordDataPackRefusal(
	ctx context.Context,
	checkout *StripeEventCheckoutCompleteObject,
	verdict string,
	chargeDetails map[string]any,
) error {
	var networkId *server.Id
	if checkout.ClientReferenceId != "" {
		if id, err := server.ParseId(checkout.ClientReferenceId); err == nil {
			networkId = &id
		}
	}
	details := map[string]any{
		"reason":       verdict,
		"leg":          "checkout",
		"amount_total": checkout.AmountTotal,
	}
	maps.Copy(details, chargeDetails)
	added, err := stripeRecordDataPackNotFulfilled(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketStripe,
		NetworkId: networkId,
		Action:    model.PaymentReconcileActionRefunded,
		Evidence:  checkout.Id,
		Details:   details,
	})
	if err != nil {
		return fmt.Errorf("checkout %s: could not record that its charge gave the money back: %w", checkout.Id, err)
	}
	if added {
		glog.Infof("[sub]checkout %s is paid and its charge gave the money back (%s): never fulfilled\n", checkout.Id, verdict)
	}
	return nil
}
