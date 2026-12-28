package controller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The invoice of a plan that changed lists the unused days of the old plan first.
// Every reader takes the period it bills from the new plan's line. Before, the
// credit found no subscription in it, the sales notice called it a monthly plan,
// and a purchase report answered the old month's end.
func TestInvoiceOfAPlanChangeBillsItsNewPeriod(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	monthEnd, yearEnd := now.Add(20*24*time.Hour), now.Add(365*24*time.Hour)
	invoiceJson, err := json.Marshal(map[string]any{
		"id": "in_synthetic", "status": "paid", "billing_reason": "subscription_update", "total": 3667, "amount_paid": 3667, "currency": "usd",
		"lines": map[string]any{"data": []map[string]any{
			{"type": "invoiceitem", "proration": true, "amount": -333, "period": map[string]any{"start": now.Unix(), "end": monthEnd.Unix()}, "price": map[string]any{"recurring": map[string]any{"interval": "month"}}},
			{"type": "subscription", "proration": false, "amount": 4000, "subscription": "sub_synthetic", "period": map[string]any{"start": now.Unix(), "end": yearEnd.Unix()}, "price": map[string]any{"recurring": map[string]any{"interval": "year"}}},
		}},
	})
	connect.AssertEqual(t, err, nil)

	var expanded StripeInvoiceExpanded
	connect.AssertEqual(t, json.Unmarshal(invoiceJson, &expanded), nil)
	billed := stripeBilledLine(expanded.Lines.Data)
	if billed == nil || billed.Period.End != yearEnd.Unix() || *billed.Subscription != "sub_synthetic" {
		t.Fatalf("the billed line is %+v", billed)
	}
	connect.AssertEqual(t, *stripeLinesGiveBack(expanded.Lines.Data), model.ProPeriodGivenBack{Market: model.SubscriptionMarketStripe, StartTime: now, PaidEndTime: monthEnd})
	connect.AssertEqual(t, stripeLinesGiveBack(expanded.Lines.Data[1:]), (*model.ProPeriodGivenBack)(nil))

	var sales stripeSalesInvoice
	connect.AssertEqual(t, json.Unmarshal(invoiceJson, &sales), nil)
	connect.AssertEqual(t, sales.interval(), "year")
	_, end, ok := sales.linePeriod()
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, end, yearEnd.Unix())

	var report stripeVerifyInvoice
	connect.AssertEqual(t, json.Unmarshal(invoiceJson, &report), nil)
	connect.AssertEqual(t, report.paidThrough().Equal(yearEnd), true)
}

// Only a payment Stripe says needs another card, or that is over, was declined:
// anything else open may still be paid.
func TestPlanChangeOutcome(t *testing.T) {
	for _, entry := range []struct {
		status  stripe.InvoiceStatus
		payment stripe.PaymentIntentStatus
		want    stripePlanChangeOutcome
	}{
		{stripe.InvoiceStatusPaid, stripe.PaymentIntentStatusSucceeded, stripePlanChangePaid},
		{stripe.InvoiceStatusVoid, stripe.PaymentIntentStatusCanceled, stripePlanChangeDeclined},
		{stripe.InvoiceStatusOpen, stripe.PaymentIntentStatusRequiresPaymentMethod, stripePlanChangeDeclined},
		{stripe.InvoiceStatusOpen, stripe.PaymentIntentStatusRequiresAction, stripePlanChangeConfirm},
		{stripe.InvoiceStatusOpen, stripe.PaymentIntentStatusRequiresConfirmation, stripePlanChangeConfirm},
		{stripe.InvoiceStatusOpen, stripe.PaymentIntentStatusProcessing, stripePlanChangeProcessing},
		{stripe.InvoiceStatusOpen, "", stripePlanChangeProcessing},
		{stripe.InvoiceStatusDraft, "", stripePlanChangeProcessing},
	} {
		invoice := &stripe.Invoice{Status: entry.status}
		if entry.payment != "" {
			invoice.Payments = &stripe.InvoicePaymentList{Data: []*stripe.InvoicePayment{{
				Payment: &stripe.InvoicePaymentPayment{PaymentIntent: &stripe.PaymentIntent{Status: entry.payment}},
			}}}
		}
		if outcome := stripePlanChangeOutcomeOf(invoice); outcome != entry.want {
			t.Errorf("an invoice %s with a payment %q reads as %d, want %d", entry.status, entry.payment, outcome, entry.want)
		}
	}
}
