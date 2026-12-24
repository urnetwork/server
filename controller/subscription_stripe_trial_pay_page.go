package controller

// A yes to the question after a refused free trial
// (subscription_stripe_trial_question.go) when the way to pay is not a card.
//
// A card is charged with the yes. Klarna, Cash App Pay, Amazon Pay and Link may ask
// the customer to confirm a payment on a page of theirs, and Stripe hands a payment
// that is made without that page back unconfirmed. It takes one at once only as
// off_session, which says that the customer is not there
// (docs.stripe.com/payments/klarna/set-up-future-payments): here the customer has
// just tapped the button. So nothing is charged with their yes. It opens Stripe
// Checkout for the same plan at the same price, where they confirm it, or pay in
// another way:
//
//   - A page takes one payment, and a question has one page: a second tap, or a
//     request sent again, gets the one that is open. Nothing unfinished is left at
//     Stripe that could take a payment as well.
//   - The plan the page starts names the refused trial, as the one a card pays for
//     does. So the report of the trial and a later yes answer for it.
//   - A no closes the page, and so do the hourly sweep, a day after the refusal, and
//     a card plan bought elsewhere (stripeCloseProCheckouts).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// stripeTrialPayPages are the pages a question opened.
type stripeTrialPayPages struct {
	// the one that can still be paid on, nil for none
	open *stripe.CheckoutSession
	// how many are paid or expired
	overCount int
}

// Whether a yes opens a page instead of charging what the trial was refused with.
func (self *stripeRefusedTrial) paysOnPage() bool {
	return self.card != nil && !stripeTrialMethodIsCard(self.card)
}

// readPayPages reads the question's pages. Before the customer's subscriptions are
// read: the plan of a page that is paid by now is then among those.
func (self *stripeRefusedTrial) readPayPages(ctx context.Context) error {
	params := &stripe.CheckoutSessionListParams{Customer: stripe.String(self.customerId)}
	params.Context = ctx
	pages := stripeTrialPayPages{}
	iter := stripeClient().CheckoutSessions.List(params)
	for iter.Next() {
		page := iter.CheckoutSession()
		switch {
		case page.Metadata[stripeMetadataRefusedTrial] != self.sub.ID:
		case page.Status == stripe.CheckoutSessionStatusOpen:
			pages.open = page
		default:
			pages.overCount += 1
		}
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("list the pages of the refused trial %s: %w", self.sub.ID, err)
	}
	self.pages = pages
	return nil
}

// The answer that sends the customer to the page, nil for one that has no address.
func stripeTrialPayPageAnswer(page *stripe.CheckoutSession) *StripeTrialAnswerResult {
	if !strings.HasPrefix(page.URL, "https://") {
		return nil
	}
	return &StripeTrialAnswerResult{Status: StripeTrialAnswerStatusConfirm, ConfirmUrl: page.URL}
}

// openPayPage makes the page, once: a second tap gets the same one. No card is
// charged by it, whatever Stripe answers.
func (self *stripeRefusedTrial) openPayPage(ctx context.Context, networkId server.Id) (*stripe.CheckoutSession, error) {
	params := &stripe.CheckoutSessionParams{
		Params: stripe.Params{
			Context:        ctx,
			IdempotencyKey: stripe.String(fmt.Sprintf("trial-answer-page-%s-%d", self.sub.ID, self.pages.overCount)),
		},
		Mode:     stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		Customer: stripe.String(self.customerId),
		// how the payment finds its network (StripeCreateCheckoutSession)
		ClientReferenceID: stripe.String(networkId.String()),
		LineItems: []*stripe.CheckoutSessionLineItemParams{{
			Price:    stripe.String(self.sub.Items.Data[0].Price.ID),
			Quantity: stripe.Int64(1),
		}},
		SubscriptionData: &stripe.CheckoutSessionSubscriptionDataParams{
			BillingMode: &stripe.CheckoutSessionSubscriptionDataBillingModeParams{
				Type: stripeClassicBillingMode().Type,
			},
			Metadata: self.planMetadata(),
		},
		Metadata: map[string]string{stripeMetadataRefusedTrial: self.sub.ID},
	}
	if !stripeCheckoutApplyUiMode(params, StripeUiModeHosted, false, stripeCheckoutUrls()) {
		return nil, errors.New("the checkout urls are not configured")
	}
	couponId, err := self.planCouponId()
	if err != nil {
		return nil, err
	}
	if couponId != "" {
		params.Discounts = []*stripe.CheckoutSessionDiscountParams{{Coupon: stripe.String(couponId)}}
	}
	return stripeOnceInFlight(ctx, func() (*stripe.CheckoutSession, error) {
		return stripeClient().CheckoutSessions.New(params)
	})
}

// closePayPage closes the open page, so that nobody can pay on it anymore. Stripe
// refuses that for a page that was finished.
func (self *stripeRefusedTrial) closePayPage(ctx context.Context) error {
	if self.pages.open == nil {
		return nil
	}
	if err := stripeCheckoutCyclingExpire(ctx, self.pages.open.ID); err != nil {
		return fmt.Errorf("close the page %s of the refused trial %s: %w", self.pages.open.ID, self.sub.ID, err)
	}
	glog.Infof("[stripe]trial question: closed the page %s of the refused trial %s\n", self.pages.open.ID, self.sub.ID)
	self.pages.open = nil
	self.pages.overCount += 1
	return nil
}

// endLeftPayment ends the plan of a page that is over when its first payment waits for
// the customer, so that only the next page can take one. false for a plan that is
// paid, or whose payment is under way.
func (self *stripeRefusedTrial) endLeftPayment(ctx context.Context, paid *stripe.Subscription) (ended bool, err error) {
	if paid.Status != stripe.SubscriptionStatusIncomplete {
		return false, nil
	}
	invoice, _, err := stripeTrialAnswerInvoice(ctx, paid)
	if err != nil {
		return false, err
	}
	if !stripePaymentWaitsForCustomer(invoice) {
		return false, nil
	}
	if err := stripeEndUnpaidAnswer(ctx, paid, invoice); err != nil {
		return false, err
	}
	// what lets the card go looks at the plans that still bill
	paid.Status = stripe.SubscriptionStatusCanceled
	return true, nil
}

// Whether nothing is taken for the invoice unless the customer does something: each of
// its payments still has to be confirmed, or is over.
func stripePaymentWaitsForCustomer(invoice *stripe.Invoice) bool {
	if invoice.Status == stripe.InvoiceStatusVoid {
		return true
	}
	if invoice.Status == stripe.InvoiceStatusPaid || invoice.Payments == nil {
		return false
	}
	waits := false
	for _, payment := range invoice.Payments.Data {
		if payment == nil || payment.Payment == nil || payment.Payment.PaymentIntent == nil {
			return false
		}
		switch payment.Payment.PaymentIntent.Status {
		case stripe.PaymentIntentStatusRequiresPaymentMethod,
			stripe.PaymentIntentStatusRequiresConfirmation,
			stripe.PaymentIntentStatusRequiresAction,
			stripe.PaymentIntentStatusCanceled:
			waits = true
		default:
			return false
		}
	}
	return waits
}
