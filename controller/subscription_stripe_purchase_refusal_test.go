package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Fails unless the refusal names the limit and, for a wait that is known, the full
// minute after it, read between the two times.
func requireStripePurchaseRefusal(t testing.TB, name string, refusal *stripePurchaseRefusal, limit string, wait time.Duration, before time.Time, after time.Time) {
	t.Helper()
	if refusal == nil || refusal.Limit != limit {
		t.Fatalf("%s: refusal %+v, want one by the limit %q", name, refusal, limit)
	}
	if wait == 0 {
		if refusal.RetryAt != nil {
			t.Fatalf("%s: retry at %s, want none", name, refusal.RetryAt)
		}
		return
	}
	if refusal.RetryAt == nil {
		t.Fatalf("%s: no time to try again", name)
	}
	if earliest, latest := stripePurchaseRetryAt(before, wait), stripePurchaseRetryAt(after, wait); refusal.RetryAt.Before(earliest) || refusal.RetryAt.After(latest) {
		t.Fatalf("%s: retry at %s, want %s to %s", name, refusal.RetryAt, earliest, latest)
	}
}

// Every refusal of a purchase start says which limit refused it, the free trial's or
// one for every card purchase, and when to try again. Before, a client had only an
// English sentence, so ur.io showed "Could not start checkout" to a buyer whose free
// trial was refused, beside the button that pays at once.
func TestStripePurchaseRefusalNamesItsLimitAndTheTime(t *testing.T) {
	ctx := context.Background()
	installStripePurchaseTestAddresses(t)
	networkId := server.NewId()
	refuseWith := func(entry string, trial bool, err error) *stripePurchaseRefusal {
		budgets := installStripePurchaseTestBudgets(t, server.NowUtc())
		budgets.failWith(err)
		return newStripePurchaseStart(stripePurchaseTestSession(ctx, &networkId, "198.51.100.110:40000"), entry, &networkId, trial).
			budgetRefusal(ctx, defaultStripePurchaseStartSettings())
	}
	for _, c := range []struct {
		action string
		trial  bool
		window time.Duration
		wait   time.Duration
		limit  string
	}{
		{model.AccountActionStripeTrialStart, true, 24 * time.Hour, 11 * time.Hour, PurchaseLimitTrial},
		{model.AccountActionStripeTrialStartAddress, true, 24 * time.Hour, 3*time.Hour + 20*time.Second, PurchaseLimitTrial},
		// refused by the address's or the hourly limit, a trial start is refused as
		// every card purchase is
		{model.AccountActionStripePurchaseStartAddress, true, 24 * time.Hour, 5 * time.Hour, PurchaseLimitGeneral},
		{model.AccountActionStripePurchaseStart, true, time.Hour, 12 * time.Minute, PurchaseLimitGeneral},
		{model.AccountActionStripePurchaseStart, false, time.Hour, 12 * time.Minute, PurchaseLimitGeneral},
	} {
		for _, entry := range []string{stripePurchaseEntryCheckout, stripePurchaseEntryPaymentSheet} {
			before := server.NowUtc()
			refusal := refuseWith(entry, c.trial, &model.AccountActionBudgetRefusal{Action: c.action, Window: c.window, RetryAfter: c.wait})
			requireStripePurchaseRefusal(t, entry+" "+c.action, refusal, c.limit, c.wait, before, server.NowUtc())
		}
	}
	// another start holds the budgets: a moment, which has no time
	now := server.NowUtc()
	requireStripePurchaseRefusal(t, "busy", refuseWith(stripePurchaseEntryCheckout, true, model.ErrAccountActionBudgetsBusy), PurchaseLimitGeneral, 0, now, now)
}

// The time to try again is on a full minute, and never before the wait is over.
func TestStripePurchaseRetryAtIsNeverEarly(t *testing.T) {
	now := time.Date(2026, 12, 29, 17, 33, 23, 456, time.UTC)
	for _, c := range []struct {
		wait time.Duration
		want time.Time
	}{
		{time.Nanosecond, time.Date(2026, 12, 29, 17, 34, 0, 0, time.UTC)},
		{37 * time.Second, time.Date(2026, 12, 29, 17, 35, 0, 0, time.UTC)},
		{20*time.Hour + 37*time.Minute + 37*time.Second - 456, time.Date(2026, 12, 30, 14, 11, 0, 0, time.UTC)},
		{24 * time.Hour, time.Date(2026, 12, 30, 17, 34, 0, 0, time.UTC)},
	} {
		got := stripePurchaseRetryAt(now.In(time.FixedZone("", 8*60*60)), c.wait)
		if !got.Equal(c.want) || got.Location() != time.UTC {
			t.Errorf("after %s: %s, want %s", c.wait, got, c.want)
		}
		if got.Before(now.Add(c.wait)) {
			t.Errorf("after %s: %s is too early", c.wait, got)
		}
	}
}

// Both answers carry the limit and the time beside the code and the message, whose
// names and order stay, and a refusal by no limit reads as it did before them.
func TestStripePurchaseRefusalOnTheWire(t *testing.T) {
	retryAt := time.Date(2026, 12, 30, 14, 11, 0, 0, time.UTC)
	refusal := &stripePurchaseRefusal{
		Code:    PurchaseErrorCodeTooManyAttempts,
		Message: "Please try again in 21 hours.",
		Limit:   PurchaseLimitTrial,
		RetryAt: &retryAt,
	}
	const limited = `{"code":"too_many_attempts","message":"Please try again in 21 hours.","limit":"trial","retry_at":"2026-12-30T14:11:00Z"}`
	const plain = `{"code":"start_failed","message":"Could not start the payment. Please try again."}`
	for _, c := range []struct {
		name string
		err  any
		want string
	}{
		{"checkout", refusal.checkoutResult().Error, limited},
		{"payment sheet", refusal.paymentSheetResult().Error, limited},
		{"checkout, no limit", stripeCheckoutError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage).Error, plain},
		{"payment sheet, no limit", stripePaymentSheetError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage).Error, plain},
	} {
		wire, err := json.Marshal(c.err)
		if err != nil {
			t.Fatal(err)
		}
		if string(wire) != c.want {
			t.Errorf("%s: %s, want %s", c.name, wire, c.want)
		}
	}
}
