package controller

import (
	"testing"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026/model"
)

// The biller renews a plan paid with Gamma only with renewal on and a plan to
// renew; the turn-off beside a new plan keys off the same answer.
func TestGammaAccountRenews(t *testing.T) {
	tests := []struct {
		name    string
		account *model.GammaAccount
		want    bool
	}{
		{"never paid with gamma", nil, false},
		{"renewal on", &model.GammaAccount{AutoRenew: true, RenewPlan: model.SolanaPlanYearly}, true},
		{"renewal off", &model.GammaAccount{AutoRenew: false, RenewPlan: model.SolanaPlanYearly}, false},
		{"renewal on, no plan paid yet", &model.GammaAccount{AutoRenew: true}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := gammaAccountRenews(test.account); got != test.want {
				t.Fatalf("renews = %t, want %t", got, test.want)
			}
		})
	}
}

// Before, a card plan that was canceled for the end of its period refused a new one
// until then, and one whose last payment failed for as long as Stripe retried it.
func TestStripeSubscriptionBlocksNewPurchase(t *testing.T) {
	card := &stripe.PaymentMethod{ID: "pm_1"}
	pending := map[string]string{stripeMetadataPaymentSheet: stripePaymentSheetPending}
	attached := map[string]string{stripeMetadataPaymentSheet: stripePaymentSheetAttached}
	open := func(reason stripe.InvoiceBillingReason) *stripe.Invoice {
		return &stripe.Invoice{ID: "in_1", Status: stripe.InvoiceStatusOpen, BillingReason: reason}
	}
	const periodEnd = 1_800_000_000
	until := func(cancelAt int64) *stripe.Subscription {
		return &stripe.Subscription{
			Status:   stripe.SubscriptionStatusActive,
			CancelAt: cancelAt,
			Items:    &stripe.SubscriptionItemList{Data: []*stripe.SubscriptionItem{{CurrentPeriodEnd: periodEnd}}},
		}
	}

	tests := []struct {
		name string
		sub  *stripe.Subscription
		want bool
	}{
		{"nil", nil, false},
		{"active checkout subscription", &stripe.Subscription{Status: stripe.SubscriptionStatusActive}, true},
		{"trialing yearly", &stripe.Subscription{Status: stripe.SubscriptionStatusTrialing, Metadata: attached}, true},
		{"past due", &stripe.Subscription{Status: stripe.SubscriptionStatusPastDue}, false},
		{"paid sheet before its webhook", &stripe.Subscription{Status: stripe.SubscriptionStatusActive, Metadata: pending, DefaultPaymentMethod: card}, true},
		{"abandoned yearly sheet in trial", &stripe.Subscription{Status: stripe.SubscriptionStatusTrialing, Metadata: pending}, false},
		{"incomplete monthly sheet", &stripe.Subscription{Status: stripe.SubscriptionStatusIncomplete, Metadata: pending}, false},
		{"its first payment still being taken", &stripe.Subscription{Status: stripe.SubscriptionStatusActive, LatestInvoice: open(stripe.InvoiceBillingReasonSubscriptionCreate)}, false},
		{"its renewal still being taken", &stripe.Subscription{Status: stripe.SubscriptionStatusActive, LatestInvoice: open(stripe.InvoiceBillingReasonSubscriptionCycle)}, true},
		{"canceled for the end of its period", &stripe.Subscription{Status: stripe.SubscriptionStatusActive, CancelAtPeriodEnd: true}, false},
		{"canceled for the period's last day", until(periodEnd), false},
		{"canceled for a day after its next charge", until(periodEnd + 1), true},
		{"a trial canceled for its end", &stripe.Subscription{Status: stripe.SubscriptionStatusTrialing, Metadata: attached, CancelAtPeriodEnd: true}, false},
		{"past due, canceled for the end of its period", &stripe.Subscription{Status: stripe.SubscriptionStatusPastDue, CancelAtPeriodEnd: true}, false},
		{"canceled", &stripe.Subscription{Status: stripe.SubscriptionStatusCanceled, DefaultPaymentMethod: card}, false},
		{"incomplete expired", &stripe.Subscription{Status: stripe.SubscriptionStatusIncompleteExpired}, false},
		{"unpaid", &stripe.Subscription{Status: stripe.SubscriptionStatusUnpaid}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := stripeSubscriptionBlocksNewPurchase(test.sub); got != test.want {
				t.Fatalf("block = %t, want %t", got, test.want)
			}
		})
	}
}
