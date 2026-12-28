package controller

// A card plan bought while the network has Pro it already paid for (owner,
// 2026-12-22: a payment is always taken). The customer pays at the checkout as
// for any card plan. The credit then starts the paid period where the Pro
// already paid for ends (model.PaidProCoverEndInTx), as a coin plan's does, and
// turns the other plan's renewal off (crypto_other_plan.go). This file moves the
// card plan's next charge to the end of the days it bought.
//
// Stripe moves a charge with trial_end and no proration
// (docs.stripe.com/billing/subscriptions/billing-cycle, "Change the billing
// period using a trial period"). Until that date Stripe calls the subscription
// trialing, and it makes an invoice of $0 for the change. Neither is a free
// trial: the update stamps the date and the paid invoice on the subscription
// (stripeMetadataPaidAhead), and what reads a trial asks stripePaidAheadInvoice
// first. The $0 invoice credits nothing.
//
// A waiting period can still move up: RebaseQueuedGiftYears starts it when the
// Pro before it ends early (a refund). So the task checks again until the period
// has started, and Stripe's date follows.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// "<unix seconds> <invoice id>" on a subscription whose next charge the server
// moved to the end of the days that invoice paid for.
const stripeMetadataPaidAhead = "paid_ahead"

// Stripe takes a trial_end up to two years ahead. A later one is set in steps.
const stripePaidAheadMax = 700 * 24 * time.Hour
const stripePaidAheadExtendAfter = 30 * 24 * time.Hour

func stripePaidAheadValue(chargeAt int64, invoiceId string) string {
	return fmt.Sprintf("%d %s", chargeAt, invoiceId)
}

// stripePaidAheadInvoice is the invoice that paid for the days before trialEnd,
// "" when trialEnd ends a free trial, or there is none. A date someone else set
// since is not the server's.
func stripePaidAheadInvoice(metadata map[string]string, trialEnd int64) string {
	chargeAt, invoiceId, ok := strings.Cut(metadata[stripeMetadataPaidAhead], " ")
	if !ok || trialEnd <= 0 || chargeAt != strconv.FormatInt(trialEnd, 10) {
		return ""
	}
	return invoiceId
}

type MoveStripeRenewalArgs struct {
	NetworkId      server.Id `json:"network_id"`
	SubscriptionId string    `json:"subscription_id"`
	// an invoice of the card plan that goes on after the period, which need not be
	// SubscriptionId: the period is a failed renewal's that was paid late
	PlanInvoiceId string `json:"plan_invoice_id,omitempty"`
	// the paid invoice whose period waits
	InvoiceId  string    `json:"invoice_id"`
	CreditTime time.Time `json:"credit_time"`
	// the date the check before this one set, unix seconds; 0 for none
	ChargeAt int64 `json:"charge_at,omitempty"`
}

type MoveStripeRenewalResult struct {
	ChargeAt int64 `json:"charge_at,omitempty"`
	// check again after this long; 0 for done
	Again time.Duration `json:"again,omitempty"`
}

// scheduleMoveStripeRenewalInTx runs with the credit of a card period that
// waits, in its transaction. The first check comes a little later: the webhook
// that credits still reads the subscription, for a free trial that was charged.
// planInvoiceId is "" but for a failed renewal that was paid after another card plan
// was (MoveStripeRenewalArgs).
func scheduleMoveStripeRenewalInTx(tx server.PgTx, clientSession *session.ClientSession, credit *stripeInvoiceCredit, invoiceId string, planInvoiceId string, creditTime time.Time) {
	scheduleMoveStripeRenewalAt(tx, clientSession, &MoveStripeRenewalArgs{
		NetworkId:      credit.networkId,
		SubscriptionId: credit.subscriptionId,
		PlanInvoiceId:  planInvoiceId,
		InvoiceId:      invoiceId,
		CreditTime:     creditTime,
	}, creditTime.Add(otherRenewalCheckMin))
}

func scheduleMoveStripeRenewalAt(tx server.PgTx, clientSession *session.ClientSession, args *MoveStripeRenewalArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		MoveStripeRenewal,
		args,
		clientSession,
		task.RunOnce("move_stripe_renewal", args.InvoiceId),
		task.RunAt(runAt),
		task.MaxTime(5*time.Minute),
	)
}

// The subscription whose next charge moves.
func (self *MoveStripeRenewalArgs) movedSubscriptionId(ctx context.Context) (string, error) {
	if self.PlanInvoiceId == "" {
		return self.SubscriptionId, nil
	}
	sub, err := stripeSubscriptionFromInvoice(ctx, self.PlanInvoiceId)
	if err != nil {
		return "", err
	}
	return sub.Id, nil
}

// MoveStripeRenewal sets the subscription's next charge to the end of the period
// its invoice paid for. Safe to run again.
func MoveStripeRenewal(args *MoveStripeRenewalArgs, clientSession *session.ClientSession) (*MoveStripeRenewalResult, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()
	age := now.Sub(args.CreditTime)
	result := &MoveStripeRenewalResult{ChargeAt: args.ChargeAt}

	term := model.GetProTerm(ctx, args.NetworkId, model.SubscriptionMarketStripe, args.InvoiceId)
	if term == nil || !now.Before(term.PaidEndTime) || !term.StartTime.Before(term.EndTime) {
		// over, or its payment went back
		return result, nil
	}
	// never before the paid end
	chargeAt := term.PaidEndTime.Add(time.Second - time.Nanosecond).Unix()
	if chargeAt != args.ChargeAt {
		moveCtx, cancel := context.WithTimeout(ctx, 3*subscriptionStoreLookupTimeout)
		set := int64(0)
		subscriptionId, err := args.movedSubscriptionId(moveCtx)
		if err == nil {
			set, err = stripeMoveNextCharge(moveCtx, subscriptionId, args.InvoiceId, chargeAt, now)
		}
		cancel()
		if err != nil {
			glog.Infof("[stripe]could not move the next charge of subscription %s after invoice %s (network %s): %s\n", subscriptionId, args.InvoiceId, args.NetworkId, err)
			cryptoPayOtherRenewals.WithLabelValues(model.SubscriptionMarketStripe, "failed").Inc()
			if otherRenewalReportAfter <= age {
				reportRenewalLeftOn(ctx, args.NetworkId, model.SubscriptionMarketStripe, args.CreditTime)
			}
			result.Again = min(max(age/4, otherRenewalCheckMin), otherRenewalRetryMax)
			return result, nil
		}
		clearSubscriptionDetailsCached(ctx, args.NetworkId)
		result.ChargeAt = set
		if set < chargeAt {
			result.Again = stripePaidAheadExtendAfter
			return result, nil
		}
	}
	if untilStart := term.StartTime.Sub(now); 0 < untilStart {
		result.Again = min(untilStart+otherRenewalCheckMin, otherRenewalCheckMax)
	}
	return result, nil
}

// MoveStripeRenewalPost schedules the next check.
func MoveStripeRenewalPost(
	args *MoveStripeRenewalArgs,
	result *MoveStripeRenewalResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if 0 < result.Again {
		next := *args
		next.ChargeAt = result.ChargeAt
		scheduleMoveStripeRenewalAt(tx, clientSession, &next, server.NowUtc().Add(result.Again))
	}
	return nil
}

// stripeMoveNextCharge moves the subscription's next charge to chargeAt, or as
// far as Stripe allows, and returns the date it stands for. A subscription that
// charges nothing more is left as it is, and so is one whose period already ends
// later, unless the server set that date for this invoice.
func stripeMoveNextCharge(ctx context.Context, subscriptionId string, invoiceId string, chargeAt int64, now time.Time) (set int64, err error) {
	subscriptionUrl := fmt.Sprintf("%s/v1/subscriptions/%s", stripeApiBaseUrl, url.PathEscape(subscriptionId))
	sub, err := server.HttpGetRequireStatusOk[*stripeCustomerSubscription](
		ctx,
		subscriptionUrl,
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeCustomerSubscription],
	)
	if err != nil {
		return 0, err
	}
	if sub == nil || sub.Id != subscriptionId {
		return 0, errors.New("Stripe returned another or a malformed subscription")
	}
	if !stripeSubscriptionBilling(sub.Status) || sub.Status == stripeSubscriptionStatusPastDue {
		// over, or a later charge of its own is being retried
		return chargeAt, nil
	}
	end := sub.periodEnd()
	if end == nil {
		return 0, fmt.Errorf("subscription %s has no period", subscriptionId)
	}
	set = min(chargeAt, now.Add(stripePaidAheadMax).Unix())
	mine := stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) == invoiceId
	if end.Unix() == set || !mine && set < end.Unix() {
		return set, nil
	}

	form := url.Values{
		"trial_end":          []string{strconv.FormatInt(set, 10)},
		"proration_behavior": []string{"none"},
		fmt.Sprintf("metadata[%s]", stripeMetadataPaidAhead): []string{stripePaidAheadValue(set, invoiceId)},
	}
	if sub.CancelAtPeriodEnd {
		// it still ends with its period, which is now longer
		form.Set("cancel_at_period_end", "true")
	}
	if sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending {
		// its card has paid: the sheet is done, and is never taken for a trial
		// that waits for a card
		form.Set(fmt.Sprintf("metadata[%s]", stripeMetadataPaymentSheet), stripePaymentSheetAttached)
	}
	updated, err := server.HttpPostForm[*stripeCustomerSubscription](
		ctx,
		subscriptionUrl,
		form,
		stripeAuthHeader,
		server.HttpResponseRequireStatusOk[*stripeCustomerSubscription](
			server.ResponseJsonObject[*stripeCustomerSubscription],
		),
	)
	if err != nil {
		return 0, err
	}
	if updated == nil || updated.TrialEnd != set {
		return 0, fmt.Errorf("Stripe did not confirm the next charge of subscription %s", subscriptionId)
	}
	glog.Infof("[stripe]moved the next charge of subscription %s to %s, the end of the days invoice %s paid for\n", subscriptionId, time.Unix(set, 0).UTC().Format(time.RFC3339), invoiceId)
	cryptoPayOtherRenewals.WithLabelValues(model.SubscriptionMarketStripe, "charge_moved").Inc()
	return set, nil
}
