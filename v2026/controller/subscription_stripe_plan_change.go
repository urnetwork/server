package controller

// A card plan changes from monthly to yearly (owner, 2026-12-22: "Pay the
// difference now"). The customer first sees the exact amount
// (StripePlanChangePreview): the year's price less the unused days of the month
// already paid for. Confirming it (StripePlanChange) charges the plan's card, and
// the same subscription goes on as the yearly one: one plan, one renewal.
//
// Stripe works the amount out for the second the preview names
// (docs.stripe.com/billing/subscriptions/prorations). The same second gives the
// same amount, so it is worked out once more before the charge, and when it is
// not the amount the customer saw, nothing is charged (quote_expired).
//
// The change is a pending update
// (docs.stripe.com/billing/subscriptions/pending-updates): the monthly plan stays
// as it is until the change's invoice is paid. When the card is declined, the
// invoice is voided, which drops the change. When the customer has to confirm the
// payment, with the bank or with a way to pay that is not a card (Klarna, Cash App
// Pay, Amazon Pay), it waits for that at Stripe's page for the invoice, for up to 23
// hours. Its paid invoice is credited like any other (stripeCreditInvoicePaidInTx).
//
// A month that Stripe charged nothing for its running days, since they were moved
// (subscription_stripe_paid_ahead.go), has nothing to take off: the year costs its
// full price and starts after the month.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// "<unix seconds> <amount> <currency>" on a subscription: the preview whose change
// was confirmed. A request sent again finds its own change done.
const stripeMetadataPlanChange = "plan_change"

// How long an amount can be confirmed.
const stripePlanChangeQuoteTtl = 30 * time.Minute

// How long a second tap waits for the first one's charge.
const stripePlanChangeInFlightTimeout = 20 * time.Second
const stripePlanChangeInFlightPoll = 500 * time.Millisecond

const (
	StripePlanChangeStatusChanged = "changed"
	// the customer confirms the payment, at ConfirmUrl
	StripePlanChangeStatusConfirm = "confirm"
)

const (
	// there is no plan to change (Reason): the client opens the usual checkout
	PurchaseErrorCodePlanChangeUnavailable = "plan_change_unavailable"
	// a payment was started, and Stripe has not said how it ended
	PurchaseErrorCodePaymentUnknown = "payment_unknown"
)

const (
	stripePlanChangeReasonNoCardPlan    = "no_card_plan"
	stripePlanChangeReasonAlreadyYearly = "already_yearly"
	stripePlanChangeReasonPastDue       = "past_due"
)

const (
	stripePlanChangeNoCardPlanMessage    = "There is no monthly card plan to change."
	stripePlanChangeAlreadyYearlyMessage = "You already have the yearly plan, so no new payment was made."
	stripePlanChangePastDueMessage       = "The last payment for your plan didn't go through. Pay it first, then change to yearly."
	stripePlanChangeQuoteExpiredMessage  = "The amount has changed. Check the new amount before you pay."
	stripePlanChangeDeclinedMessage      = "Your payment didn't go through, and nothing was charged. Try again, or pay another way."
	stripePlanChangeUnknownMessage       = "We couldn't tell whether your payment went through. Check your plan in a few minutes before you pay again."
)

type StripePlanChangeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// no_card_plan, already_yearly or past_due
	Reason string `json:"reason,omitempty"`
}

type StripePlanChangePreviewArgs struct {
	// yearly
	Plan string `json:"plan"`
}

type StripePlanChangePreviewResult struct {
	// what the card is charged when the change is confirmed
	AmountDue *SubscriptionPrice `json:"amount_due,omitempty"`
	// the year's price, and what is taken off for the unused days of the month,
	// which would have ended at CreditEndTime
	Price         *SubscriptionPrice `json:"price,omitempty"`
	Credit        *SubscriptionPrice `json:"credit,omitempty"`
	CreditEndTime *time.Time         `json:"credit_end_time,omitempty"`
	// when the year ends and renews, and for how much
	EndTime    *time.Time         `json:"end_time,omitempty"`
	RenewPrice *SubscriptionPrice `json:"renew_price,omitempty"`
	// goes back with the confirmation, with AmountDue
	ProrationTime *time.Time             `json:"proration_time,omitempty"`
	Error         *StripePlanChangeError `json:"error,omitempty"`
}

type StripePlanChangeArgs struct {
	// yearly
	Plan string `json:"plan"`
	// as the preview answered them
	ProrationTime *time.Time         `json:"proration_time"`
	AmountDue     *SubscriptionPrice `json:"amount_due"`
}

type StripePlanChangeResult struct {
	// changed | confirm
	Status string `json:"status,omitempty"`
	// Stripe's page where the customer confirms the payment
	ConfirmUrl string                 `json:"confirm_url,omitempty"`
	Error      *StripePlanChangeError `json:"error,omitempty"`
}

func stripePlanChangeStartFailed() *StripePlanChangeError {
	return &StripePlanChangeError{Code: PurchaseErrorCodeStartFailed, Message: purchaseStartFailedMessage}
}

func stripePlanChangeUnknown() *StripePlanChangeError {
	return &StripePlanChangeError{Code: PurchaseErrorCodePaymentUnknown, Message: stripePlanChangeUnknownMessage}
}

func stripePlanChangeQuoteExpired() *StripePlanChangeError {
	return &StripePlanChangeError{Code: PurchaseErrorCodeQuoteExpired, Message: stripePlanChangeQuoteExpiredMessage}
}

// stripePlanChange is a monthly card plan that can become yearly.
type stripePlanChange struct {
	sub           *stripeCustomerSubscription
	itemId        string
	yearlyPriceId string
}

// StripePlanChangePreview answers POST /subscription/stripe/plan-change/preview.
// It changes nothing.
func StripePlanChangePreview(args *StripePlanChangePreviewArgs, clientSession *session.ClientSession) (*StripePlanChangePreviewResult, error) {
	change, refusal, err := stripePlanChangeForSession(args.Plan, clientSession)
	if err != nil {
		return nil, err
	}
	if refusal == nil && change.sub.cadence() != SubscriptionCadenceMonthly {
		refusal = &StripePlanChangeError{Code: PurchaseErrorCodeAlreadySubscribed, Message: stripePlanChangeAlreadyYearlyMessage, Reason: stripePlanChangeReasonAlreadyYearly}
	}
	if refusal != nil {
		return &StripePlanChangePreviewResult{Error: refusal}, nil
	}
	ctx := clientSession.Ctx
	now := server.NowUtc()
	prorationTime := now.Truncate(time.Second)
	quote, err := change.quote(ctx, prorationTime)
	if err != nil {
		glog.Errorf("[stripe]plan change: no amount for subscription %s: %s\n", change.sub.Id, err)
		return &StripePlanChangePreviewResult{Error: stripePlanChangeStartFailed()}, nil
	}
	startTime := now
	if end := model.GetPaidProCoverEndBeside(ctx, clientSession.ByJwt.NetworkId, quote.givenBack, now); end != nil {
		startTime = *end
	}
	endTime := startTime.Add(quote.length).Truncate(time.Second)
	result := &StripePlanChangePreviewResult{
		AmountDue:     stripeExactAmount(quote.amountDue, quote.currency),
		Price:         stripeExactAmount(quote.price, quote.currency),
		EndTime:       &endTime,
		RenewPrice:    stripeExactAmount(quote.renewPrice, quote.currency),
		ProrationTime: &prorationTime,
	}
	if quote.givenBack != nil {
		result.Credit = stripeExactAmount(quote.credit, quote.currency)
		result.CreditEndTime = &quote.givenBack.PaidEndTime
	}
	return result, nil
}

// StripePlanChange answers POST /subscription/stripe/plan-change: it charges the
// amount the customer confirmed, once, however often the request comes.
func StripePlanChange(args *StripePlanChangeArgs, clientSession *session.ClientSession) (*StripePlanChangeResult, error) {
	refused := func(refusal *StripePlanChangeError) (*StripePlanChangeResult, error) {
		return &StripePlanChangeResult{Error: refusal}, nil
	}
	if args.ProrationTime == nil || args.AmountDue == nil {
		return refused(&StripePlanChangeError{Code: PurchaseErrorCodeInvalidRequest, Message: "proration_time and amount_due are required."})
	}
	change, refusal, err := stripePlanChangeForSession(args.Plan, clientSession)
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return refused(refusal)
	}
	prorationTime := args.ProrationTime.UTC()
	stamp := fmt.Sprintf("%d %d %s", prorationTime.Unix(), args.AmountDue.AmountMicros, args.AmountDue.Currency)
	if change.sub.cadence() != SubscriptionCadenceMonthly {
		if change.sub.Metadata[stripeMetadataPlanChange] == stamp {
			// this request, sent again
			return &StripePlanChangeResult{Status: StripePlanChangeStatusChanged}, nil
		}
		return refused(&StripePlanChangeError{Code: PurchaseErrorCodeAlreadySubscribed, Message: stripePlanChangeAlreadyYearlyMessage, Reason: stripePlanChangeReasonAlreadyYearly})
	}

	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if age := server.NowUtc().Sub(prorationTime); age < -time.Minute || stripePlanChangeQuoteTtl < age {
		return refused(stripePlanChangeQuoteExpired())
	}
	quote, err := change.quote(ctx, prorationTime)
	if err != nil {
		glog.Errorf("[stripe]plan change: no amount for subscription %s: %s\n", change.sub.Id, err)
		return refused(stripePlanChangeStartFailed())
	}
	if *stripeExactAmount(quote.amountDue, quote.currency) != *args.AmountDue {
		return refused(stripePlanChangeQuoteExpired())
	}

	paid, err := change.charge(ctx, prorationTime, stamp)
	if err != nil {
		var stripeErr *stripe.Error
		if errors.As(err, &stripeErr) && 400 <= stripeErr.HTTPStatusCode && stripeErr.HTTPStatusCode < 500 && stripeErr.HTTPStatusCode != http.StatusConflict {
			// Stripe refused it: nothing changed and nothing was charged
			glog.Errorf("[stripe]plan change: subscription %s (network %s): %s\n", change.sub.Id, networkId, err)
			return refused(stripePlanChangeStartFailed())
		}
		glog.Errorf("[stripe]plan change: subscription %s (network %s), not known whether it was charged: %s\n", change.sub.Id, networkId, err)
		return refused(stripePlanChangeUnknown())
	}
	switch stripePlanChangeOutcomeOf(paid) {
	case stripePlanChangePaid:
		clearSubscriptionDetailsCached(ctx, networkId)
		if _, err := stripeCreditInvoiceWithOnboarding(&StripeEventInvoiceObject{
			Id:            paid.ID,
			Total:         int(paid.Total),
			Currency:      string(paid.Currency),
			BillingReason: string(paid.BillingReason),
		}, clientSession); err != nil {
			// invoice.paid credits it, and Stripe repeats that until it does
			glog.Infof("[stripe]plan change: invoice %s is paid and not credited yet: %s\n", paid.ID, err)
		}
		glog.Infof("[stripe]plan change: subscription %s of network %s is yearly now (invoice %s)\n", change.sub.Id, networkId, paid.ID)
		return &StripePlanChangeResult{Status: StripePlanChangeStatusChanged}, nil
	case stripePlanChangeConfirm:
		if confirmUrl := stripeHostedInvoiceUrlAllowed(paid.HostedInvoiceURL); confirmUrl != "" {
			return &StripePlanChangeResult{Status: StripePlanChangeStatusConfirm, ConfirmUrl: confirmUrl}, nil
		}
		// nowhere to confirm it
	case stripePlanChangeProcessing:
		return refused(stripePlanChangeUnknown())
	}
	if paid.Status != stripe.InvoiceStatusVoid {
		if _, err := stripeClient().Invoices.VoidInvoice(paid.ID, &stripe.InvoiceVoidInvoiceParams{Params: stripe.Params{Context: ctx}}); err != nil {
			// its page can still take a payment
			glog.Errorf("[stripe]plan change: the declined invoice %s of subscription %s could not be voided: %s\n", paid.ID, change.sub.Id, err)
			return refused(stripePlanChangeUnknown())
		}
	}
	glog.Infof("[stripe]plan change: the card of subscription %s (network %s) was declined; it stays monthly\n", change.sub.Id, networkId)
	return refused(&StripePlanChangeError{Code: PurchaseErrorCodeCardDeclined, Message: stripePlanChangeDeclinedMessage})
}

// stripePlanChangeForSession finds the network's card plan, monthly or yearly, or
// says why there is none to change. It answers "no card plan" only where a new
// card plan is sold (stripeNewSubscriptionRefusal).
func stripePlanChangeForSession(plan string, clientSession *session.ClientSession) (change *stripePlanChange, refusal *StripePlanChangeError, returnErr error) {
	if strings.ToLower(strings.TrimSpace(plan)) != model.PlanYearly {
		return nil, &StripePlanChangeError{Code: PurchaseErrorCodeInvalidRequest, Message: "Unknown plan."}, nil
	}
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
		return nil, nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId

	noCardPlan := &StripePlanChangeError{Code: PurchaseErrorCodePlanChangeUnavailable, Message: stripePlanChangeNoCardPlanMessage, Reason: stripePlanChangeReasonNoCardPlan}
	customerId, invoiceId := stripeSubscriptionHandles(clientSession)
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()
	sub, err := stripeFindSubscription(lookupCtx, customerId, invoiceId)
	if err == nil && stripeSheetWithoutCard(sub) {
		// a payment sheet that was left: not a plan, and it can stand before one
		// bought in another way
		sub, err = stripeFindSubscription(lookupCtx, "", invoiceId)
	}
	switch {
	case errors.Is(err, errStripeNoSubscription), errors.Is(err, errStripeInvoiceNoSubscription):
		return nil, noCardPlan, nil
	case err != nil:
		glog.Infof("[stripe]plan change: could not read the card plan of network %s: %s\n", networkId, err)
		return nil, stripePlanChangeStartFailed(), nil
	case !stripeSubscriptionBilling(sub.Status) || stripeSheetWithoutCard(sub):
		return nil, noCardPlan, nil
	case sub.Status == stripeSubscriptionStatusPastDue:
		return nil, &StripePlanChangeError{Code: PurchaseErrorCodeAlreadySubscribed, Message: stripePlanChangePastDueMessage, Reason: stripePlanChangeReasonPastDue}, nil
	case len(sub.Items.Data) != 1 || sub.Items.Data[0].Id == "" || sub.cadence() == "":
		glog.Errorf("[stripe]plan change: subscription %s of network %s is no plain monthly or yearly plan\n", sub.Id, networkId)
		return nil, stripePlanChangeStartFailed(), nil
	}
	change = &stripePlanChange{sub: sub, itemId: sub.Items.Data[0].Id}
	if sub.cadence() == SubscriptionCadenceMonthly {
		tier := stripePlanChangeTier(ctx, networkId, sub)
		change.yearlyPriceId, err = StripePriceIdForTier(tier, model.PlanYearly)
		if err != nil {
			glog.Errorf("[stripe]plan change: no yearly price for tier %s: %s\n", tier.Name, err)
			return nil, &StripePlanChangeError{Code: PurchaseErrorCodePlanUnavailable, Message: "That plan is not available."}, nil
		}
	}
	return change, nil, nil
}

// Whether the subscription is a payment sheet's that never got a card, or whose
// card was refused, which stripeSubscriptionBlocksNewPurchase counts as none.
func stripeSheetWithoutCard(sub *stripeCustomerSubscription) bool {
	return sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending &&
		(stripeIdFromRaw(sub.DefaultPaymentMethod) == "" || stripeCardCheckRefusedStamp(sub.Metadata[stripeMetadataCardCheck]))
}

// The price tier the plan was bought at: the year costs what it costs there.
func stripePlanChangeTier(ctx context.Context, networkId server.Id, sub *stripeCustomerSubscription) *model.ProPriceTier {
	pro := model.Pro()
	price := sub.Items.Data[0].Price
	for _, name := range []string{
		sub.Metadata[stripeMetadataPriceTier],
		pro.PriceTierForPrice(model.PlanMonthly, float64(price.UnitAmount)/100, 0),
		model.GetLatestSubscriptionPriceTier(ctx, networkId),
	} {
		if tier := pro.PriceTierByName(name); tier != nil {
			return tier
		}
	}
	return pro.DefaultPriceTier()
}

// stripePlanChangeQuote is what Stripe charges for the change, in the currency's
// smallest unit.
type stripePlanChangeQuote struct {
	currency   string
	amountDue  int64
	price      int64
	renewPrice int64
	credit     int64
	// the month whose unused days are taken off, nil for none
	givenBack *model.ProPeriodGivenBack
	// of the period the change pays for
	length time.Duration
}

func (self *stripePlanChange) quote(ctx context.Context, prorationTime time.Time) (*stripePlanChangeQuote, error) {
	details := &stripe.InvoiceCreatePreviewSubscriptionDetailsParams{
		Items: []*stripe.InvoiceCreatePreviewSubscriptionDetailsItemParams{{
			ID:    stripe.String(self.itemId),
			Price: stripe.String(self.yearlyPriceId),
		}},
		ProrationBehavior: stripe.String("always_invoice"),
		CancelAtPeriodEnd: stripe.Bool(false),
	}
	if self.sub.Status == string(stripe.SubscriptionStatusTrialing) {
		details.TrialEndNow = stripe.Bool(true)
	} else {
		details.ProrationDate = stripe.Int64(prorationTime.Unix())
	}
	preview, err := stripeClient().Invoices.CreatePreview(&stripe.InvoiceCreatePreviewParams{
		Params:              stripe.Params{Context: ctx},
		Subscription:        stripe.String(self.sub.Id),
		SubscriptionDetails: details,
	})
	if err != nil {
		return nil, err
	}
	if preview.Lines == nil || preview.Lines.HasMore {
		return nil, errors.New("the preview has no whole list of lines")
	}
	quote := &stripePlanChangeQuote{currency: string(preview.Currency), amountDue: preview.AmountDue}
	for _, line := range preview.Lines.Data {
		if line == nil || line.Period == nil || line.Parent == nil {
			return nil, errors.New("the preview has a line of no period or kind")
		}
		details := line.Parent.SubscriptionItemDetails
		switch {
		case details != nil && !details.Proration:
			if 0 < quote.length {
				return nil, errors.New("the preview bills two periods")
			}
			quote.renewPrice = line.Amount
			quote.price = line.Amount
			for _, discount := range line.DiscountAmounts {
				quote.price -= discount.Amount
			}
			quote.length = time.Unix(line.Period.End, 0).Sub(time.Unix(line.Period.Start, 0))
		case line.Amount < 0:
			quote.credit -= line.Amount
			quote.givenBack = &model.ProPeriodGivenBack{
				Market:      model.SubscriptionMarketStripe,
				StartTime:   time.Unix(line.Period.Start, 0).UTC(),
				PaidEndTime: time.Unix(line.Period.End, 0).UTC(),
			}
		}
	}
	if stripeSalesPlanForPeriod(time.Time{}, time.Time{}.Add(quote.length)) != model.PlanYearly {
		return nil, fmt.Errorf("the preview bills %s, not a year", quote.length)
	}
	return quote, nil
}

// charge asks Stripe for the change and returns its invoice as it is afterwards.
// The same request gives the same change (Stripe's idempotency key).
func (self *stripePlanChange) charge(ctx context.Context, prorationTime time.Time, stamp string) (*stripe.Invoice, error) {
	params := &stripe.SubscriptionParams{
		Params: stripe.Params{
			Context:        ctx,
			IdempotencyKey: stripe.String(fmt.Sprintf("plan-change-%s-%s-%s", self.sub.Id, self.yearlyPriceId, strings.ReplaceAll(stamp, " ", "-"))),
		},
		Items: []*stripe.SubscriptionItemsParams{{
			ID:    stripe.String(self.itemId),
			Price: stripe.String(self.yearlyPriceId),
		}},
		ProrationBehavior: stripe.String("always_invoice"),
		PaymentBehavior:   stripe.String("pending_if_incomplete"),
		// a plan that was canceled renews again: the customer buys the yearly one
		CancelAtPeriodEnd: stripe.Bool(false),
		Metadata: map[string]string{
			stripeMetadataPlan:       model.PlanYearly,
			stripeMetadataPlanChange: stamp,
		},
	}
	if self.sub.Status == string(stripe.SubscriptionStatusTrialing) {
		params.TrialEndNow = stripe.Bool(true)
	} else {
		params.ProrationDate = stripe.Int64(prorationTime.Unix())
	}
	var updated *stripe.Subscription
	for waitEnd := time.Now().Add(stripePlanChangeInFlightTimeout); ; {
		var err error
		updated, err = stripeClient().Subscriptions.Update(self.sub.Id, params)
		if err == nil {
			break
		}
		if stripeErrorStatus(err) != http.StatusConflict || waitEnd.Before(time.Now()) {
			return nil, err
		}
		// a second tap, while the first is being charged
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(stripePlanChangeInFlightPoll):
		}
	}
	if updated.LatestInvoice == nil || updated.LatestInvoice.ID == "" {
		return nil, errors.New("Stripe answered the change without its invoice")
	}
	// the answer to a repeated request is the first one's: read the invoice
	read := &stripe.InvoiceParams{Params: stripe.Params{Context: ctx}}
	read.AddExpand("payments.data.payment.payment_intent")
	paid, err := stripeClient().Invoices.Get(updated.LatestInvoice.ID, read)
	if err != nil {
		// not a refusal of the change: unwrap to nothing the caller reads as one
		return nil, fmt.Errorf("read the invoice of the change: %v", err)
	}
	if paid.BillingReason != stripeInvoiceBillingReasonSubscriptionUpdate {
		return nil, fmt.Errorf("the change's invoice %s was made for %s", paid.ID, paid.BillingReason)
	}
	return paid, nil
}

type stripePlanChangeOutcome int

const (
	stripePlanChangeDeclined stripePlanChangeOutcome = iota
	stripePlanChangePaid
	stripePlanChangeConfirm
	stripePlanChangeProcessing
)

// What became of the change's invoice. Only a payment that Stripe says needs
// another card, or that is over, is a declined one. One that Stripe left unconfirmed
// (requires_confirmation: a saved Klarna, whose customer is there to confirm it) is
// never taken by itself: it is confirmed at the invoice's page.
func stripePlanChangeOutcomeOf(paid *stripe.Invoice) stripePlanChangeOutcome {
	switch paid.Status {
	case stripe.InvoiceStatusPaid:
		return stripePlanChangePaid
	case stripe.InvoiceStatusVoid:
		return stripePlanChangeDeclined
	}
	outcome := stripePlanChangeProcessing
	if paid.Payments == nil {
		return outcome
	}
	for _, payment := range paid.Payments.Data {
		if payment == nil || payment.Payment == nil || payment.Payment.PaymentIntent == nil {
			continue
		}
		switch payment.Payment.PaymentIntent.Status {
		case stripe.PaymentIntentStatusRequiresAction, stripe.PaymentIntentStatusRequiresConfirmation:
			return stripePlanChangeConfirm
		case stripe.PaymentIntentStatusRequiresPaymentMethod, stripe.PaymentIntentStatusCanceled:
			outcome = stripePlanChangeDeclined
		}
	}
	return outcome
}

// stripeExactAmount is a Stripe amount in the currency's smallest unit, 0
// included.
func stripeExactAmount(amount int64, currency string) *SubscriptionPrice {
	unit := int64(math.Pow10(6 - stripeCurrencyExponent(currency)))
	return &SubscriptionPrice{AmountMicros: amount * unit, Currency: strings.ToUpper(currency)}
}
