package controller

// The per-leg budgets of the hourly payment reconciliation
// (payment_reconcile_budget.go), on a run built without the database.

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

func paymentReconcileBudgetTestRun(settings *PaymentReconcileSettings) *paymentReconcileRun {
	return &paymentReconcileRun{
		now:          time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC),
		dryRun:       true,
		settings:     settings,
		storeDetails: map[string]map[string]any{},
		storeResults: map[string]*PaymentReconcileStoreResult{},
	}
}

// A leg that runs out of its budget leaves the store's next leg its own: the
// Stripe listing spending its calls no longer leaves the open-renewal check
// none. The heartbeat details name each leg's budget, calls and exhaustion.
func TestPaymentReconcileLegsHaveTheirOwnBudgets(t *testing.T) {
	settings := DefaultPaymentReconcileSettings()
	settings.LegApiBudget = 2
	settings.RenewalLegApiBudget = 3
	run := paymentReconcileBudgetTestRun(settings)
	store := model.SubscriptionMarketStripe

	run.beginLeg(store, paymentReconcileLegInvoices, true)
	connect.AssertEqual(t, run.spend(store), true)
	connect.AssertEqual(t, run.spend(store), true)
	connect.AssertEqual(t, run.spend(store), false)
	run.beginLeg(store, paymentReconcileLegRenewals, false)
	for range 3 {
		connect.AssertEqual(t, run.spend(store), true)
	}
	connect.AssertEqual(t, run.spend(store), false)
	run.endLeg()

	legs := run.storeDetails[store]["legs"].(map[string]any)
	connect.AssertEqual(t, legs[paymentReconcileLegInvoices], map[string]any{"budget": 2, "calls": 2, "budget_exhausted": true})
	connect.AssertEqual(t, legs[paymentReconcileLegRenewals], map[string]any{"budget": 3, "calls": 3, "budget_exhausted": true})
	connect.AssertEqual(t, run.storeResult(store).BudgetExhausted, true)
}

// Past the run's time budget no leg spends a call, whatever budget it has
// left, and the leg says so; before it, the budget alone decides.
func TestPaymentReconcileRunStopsSpendingAtItsTimeBudget(t *testing.T) {
	run := paymentReconcileBudgetTestRun(DefaultPaymentReconcileSettings())
	now := run.now
	run.deadline = now.Add(20 * time.Minute)
	run.clock = func() time.Time { return now }
	store := model.SubscriptionMarketGoogle

	run.beginLeg(store, paymentReconcileLegRenewals, true)
	connect.AssertEqual(t, run.spend(store), true)
	now = run.deadline
	connect.AssertEqual(t, run.spend(store), false)
	run.endLeg()

	legs := run.storeDetails[store]["legs"].(map[string]any)
	connect.AssertEqual(t, legs[paymentReconcileLegRenewals], map[string]any{
		"budget":           DefaultPaymentReconcileSettings().RenewalLegApiBudget,
		"calls":            1,
		"budget_exhausted": true,
		"deadline":         true,
	})
}

// The Stripe watermark is its invoice listing's: an error of the gift or the
// open-renewal leg is the store's error, but it does not hold the watermark,
// so a renewal that keeps failing cannot stop the listing's passes from
// advancing it. An error of the listing, or of a store that is one leg, does.
func TestPaymentReconcileOnlyWatermarkLegErrorsHoldTheWatermark(t *testing.T) {
	run := paymentReconcileBudgetTestRun(DefaultPaymentReconcileSettings())
	stripe := model.SubscriptionMarketStripe

	run.beginLeg(stripe, paymentReconcileLegRenewals, false)
	run.countStoreError(stripe)
	connect.AssertEqual(t, run.watermarkErrorCount(stripe), 0)
	run.beginLeg(stripe, paymentReconcileLegInvoices, true)
	run.countStoreError(stripe)
	connect.AssertEqual(t, run.watermarkErrorCount(stripe), 1)
	run.endLeg()
	// a store's returned error, after its legs
	run.countStoreError(stripe)
	connect.AssertEqual(t, run.watermarkErrorCount(stripe), 2)
	connect.AssertEqual(t, run.storeResult(stripe).Errors, 3)

	apple := model.SubscriptionMarketApple
	run.beginLeg(apple, paymentReconcileLegAll, true)
	run.countStoreError(apple)
	connect.AssertEqual(t, run.watermarkErrorCount(apple), 1)
}

// A real leg run counts once by whether it ran out, with its calls; a dry run
// counts nothing.
func TestPaymentReconcileLegRunsAreCounted(t *testing.T) {
	store := model.SubscriptionMarketApple
	leg := paymentReconcileLegAll
	exhausted := func() float64 {
		return testutil.ToFloat64(paymentReconcileLegRuns.WithLabelValues(store, leg, paymentReconcileBudgetExhausted))
	}
	within := func() float64 {
		return testutil.ToFloat64(paymentReconcileLegRuns.WithLabelValues(store, leg, paymentReconcileBudgetWithin))
	}
	calls := func() float64 {
		return testutil.ToFloat64(paymentReconcileLegCalls.WithLabelValues(store, leg))
	}
	exhaustedBefore, withinBefore, callsBefore := exhausted(), within(), calls()

	settings := DefaultPaymentReconcileSettings()
	settings.LegApiBudget = 1
	for _, dryRun := range []bool{true, false} {
		run := paymentReconcileBudgetTestRun(settings)
		run.dryRun = dryRun
		run.beginLeg(store, leg, true)
		run.spend(store)
		run.spend(store)
		run.endLeg()
		run.beginLeg(store, leg, true)
		run.endLeg()
	}
	connect.AssertEqual(t, exhausted()-exhaustedBefore, float64(1))
	connect.AssertEqual(t, within()-withinBefore, float64(1))
	connect.AssertEqual(t, calls()-callsBefore, float64(1))
}
