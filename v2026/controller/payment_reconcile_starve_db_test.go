package controller

// Root-cause tests of the hourly reconcile's Stripe budget
// (payment_reconcile_budget.go). The store's legs shared one budget of store
// API calls, spent in order: the invoice listing, whose watermark had stopped
// advancing, spent it every run from 2026-11-14, and the open-renewal check
// that ends a canceled or unpaid window read the renewals latest-ending first
// until the budget ran out. Each run read the same ones, so the windows ending
// soonest, the trials, were never checked: 23 trials canceled on 2026-12-05
// kept Pro. These drive the hourly reconcile's entry point
// (RunPaymentReconciliationWithOptions) against a fake Stripe API, with every
// leg's budget set small, so the work is many times the budget. Needs the test
// database and redis (server.DefaultTestEnv).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Options of a Stripe-only run whose every leg has budget store calls.
func paymentReconcileStarveTestOptions(t testing.TB, budget int) *PaymentReconcileRunOptions {
	settings := DefaultPaymentReconcileSettings()
	settings.LegApiBudget = budget
	settings.RenewalLegApiBudget = budget
	return &PaymentReconcileRunOptions{
		Stores:   []string{model.SubscriptionMarketStripe},
		Settings: settings,
	}
}

// One open Stripe window the starvation tests credit, and the invoice that
// paid it.
type paymentReconcileStarveTestWindow struct {
	networkId server.Id
	invoiceId string
	// a trial canceled with nothing paid, whose window the reconcile must end
	canceledTrial bool
}

// Credits count paid months, active at Stripe, whose windows end latest (the
// 30-day manual-payment grace), and returns them. Each invoice is in the paid
// listing, credited.
func paymentReconcileStarveTestPaidMonths(
	t testing.TB,
	ctx context.Context,
	stripeEnv *stripeReconcileTestEnv,
	now time.Time,
	name string,
	count int,
) []*paymentReconcileStarveTestWindow {
	day := 24 * time.Hour
	windows := []*paymentReconcileStarveTestWindow{}
	for i := range count {
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("%spaid%d", name, i), server.NewId())
		invoiceId := fmt.Sprintf("in_synthetic_%s_paid_%d", name, i)
		periodStart := now.Add(-time.Duration(i+1) * day)
		periodEnd := periodStart.Add(30 * day)
		credited, err := stripeCreditInvoicePaid(ctx, networkId, invoiceId, model.UsdToNanoCents(3.5), periodStart, periodEnd.Add(manualPaymentGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, fmt.Sprintf("sub_synthetic_%s_paid_%d", name, i), networkId,
			periodStart, periodEnd, "active", false,
		)
		stripeEnv.listInvoices = append(stripeEnv.listInvoices, map[string]any{
			"id":          invoiceId,
			"object":      "invoice",
			"status":      "paid",
			"total":       500,
			"amount_paid": 500,
			"created":     periodStart.Unix(),
		})
		windows = append(windows, &paymentReconcileStarveTestWindow{networkId: networkId, invoiceId: invoiceId})
	}
	return windows
}

// Credits count 14-day trials whose subscriptions Stripe canceled with nothing
// paid, their windows ending soonest, and returns them. Their deletion's
// webhook never came, so only the reconcile ends them.
func paymentReconcileStarveTestCanceledTrials(
	t testing.TB,
	ctx context.Context,
	stripeEnv *stripeReconcileTestEnv,
	now time.Time,
	name string,
	count int,
) []*paymentReconcileStarveTestWindow {
	day := 24 * time.Hour
	windows := []*paymentReconcileStarveTestWindow{}
	for i := range count {
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("%strial%d", name, i), server.NewId())
		invoiceId := fmt.Sprintf("in_synthetic_%s_trial_%d", name, i)
		trialStart := now.Add(-time.Duration(i+1) * day)
		trialEnd := trialStart.Add(14 * day)
		stripeDeletedTestCreditTrial(t, ctx, networkId, invoiceId, trialStart, trialEnd)
		stripeEnv.fullInvoices[invoiceId] = stripeTestCanceledInvoice(
			invoiceId, fmt.Sprintf("sub_synthetic_%s_trial_%d", name, i), networkId,
			trialStart, trialEnd, stripeCancellationReasonRequested, 0, "",
		)
		stripeEnv.listInvoices = append(stripeEnv.listInvoices, map[string]any{
			"id":          invoiceId,
			"object":      "invoice",
			"status":      "paid",
			"total":       0,
			"amount_paid": 0,
			"created":     trialStart.Unix(),
		})
		windows = append(windows, &paymentReconcileStarveTestWindow{networkId: networkId, invoiceId: invoiceId, canceledTrial: true})
	}
	return windows
}

// With the work many times the budget, runs reach every open subscription in
// turn: each reads at most its budget, the canceled trials lose Pro within
// the runs a cycle takes, and the active subscriptions keep theirs. Before the
// fix the listing's page took one call of the store's budget and the
// open-renewal check spent the rest on the same latest-ending windows every
// run, so the canceled trials were never read, however many runs.
func TestPaymentReconcileStripeOverBudgetReachesEverySubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		const budget = 4

		windows := append(
			paymentReconcileStarveTestPaidMonths(t, ctx, stripeEnv, now, "starve", 9),
			paymentReconcileStarveTestCanceledTrials(t, ctx, stripeEnv, now, "starve", 3)...,
		)
		paidWindowEnds := map[string]string{}
		for _, window := range windows {
			connect.AssertEqual(t, model.IsProNetwork(ctx, window.networkId), true)
			paidWindowEnds[window.invoiceId] = stripeTestRenewalEnd(ctx, window.networkId, window.invoiceId)
		}

		// three runs read the twelve; two more for good measure
		runs := 5
		for range runs {
			readsBefore := stripeEnv.statusRequests.Load()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), paymentReconcileStarveTestOptions(t, budget))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			if reads := stripeEnv.statusRequests.Load() - readsBefore; budget < reads {
				t.Fatalf("a run read %d renewals' invoices with a budget of %d", reads, budget)
			}
		}

		unread := 0
		stillPro := 0
		for _, window := range windows {
			if stripeEnv.invoiceReadCount(window.invoiceId) == 0 {
				unread += 1
			}
			if window.canceledTrial {
				if model.IsProNetwork(ctx, window.networkId) {
					stillPro += 1
				}
				continue
			}
			// an active subscription's window is never cut
			connect.AssertEqual(t, model.IsProNetwork(ctx, window.networkId), true)
			connect.AssertEqual(t, stripeTestRenewalEnd(ctx, window.networkId, window.invoiceId), paidWindowEnds[window.invoiceId])
		}
		if unread != 0 || stillPro != 0 {
			t.Fatalf("after %d runs over budget, %d of %d open subscriptions were never read, and %d of 3 canceled trials kept Pro", runs, unread, len(windows), stillPro)
		}
	})
}

// A paid month canceled at period end keeps its window. While Stripe still
// bills it to the period's end (active, cancel_at_period_end), neither the
// webhook nor the reconcile touches it; deleted inside the paid period
// (canceled on request, nothing refunded), the webhook leaves the window the
// payment bought and the reconcile keeps it to the period's end.
func TestPaymentReconcileStripePaidCancelAtPeriodEndKeepsWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		const budget = 4

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "periodendcancel", server.NewId())
		subscriptionId := "sub_synthetic_period_end_cancel"
		invoiceId := "in_synthetic_period_end_cancel"
		chargeId := "ch_synthetic_period_end_cancel"
		periodStart := now.Add(-10 * day)
		periodEnd := periodStart.Add(30 * day)
		credited, err := stripeCreditInvoicePaid(ctx, networkId, invoiceId, model.UsdToNanoCents(3.5), periodStart, periodEnd.Add(manualPaymentGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		windowEnd := stripeTestRenewalEnd(ctx, networkId, invoiceId)
		stripeEnv.subscriptionInvoices[subscriptionId] = []map[string]any{
			stripeDeletedTestInvoice(invoiceId, subscriptionId, 500),
		}
		stripeEnv.charges[chargeId] = stripeTestCharge(chargeId, 500, 0, false)
		kept := func(step string) {
			if !model.IsProNetwork(ctx, networkId) {
				t.Fatalf("%s: the paid window lost Pro", step)
			}
			if end := stripeTestRenewalEnd(ctx, networkId, invoiceId); end != windowEnd {
				t.Fatalf("%s: the paid window was cut from %s to %s", step, windowEnd, end)
			}
		}
		reconcile := func() *PaymentReconcileRunResult {
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), paymentReconcileStarveTestOptions(t, budget))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			connect.AssertEqual(t, result.Ended, 0)
			return result
		}

		// the customer cancels at period end: Stripe still bills the month
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(invoiceId, subscriptionId, networkId, periodStart, periodEnd, "active", true)
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.updated", map[string]any{
			"id":                   subscriptionId,
			"object":               "subscription",
			"status":               "active",
			"cancel_at_period_end": true,
			"metadata":             map[string]any{"network_id": networkId.String()},
		})
		kept("cancel at period end")
		reconcile()
		kept("the reconcile of a cancel at period end")

		// the subscription is deleted inside its paid period, nothing refunded
		invoice := stripeTestCanceledInvoice(invoiceId, subscriptionId, networkId, periodStart, periodEnd, stripeCancellationReasonRequested, 500, chargeId)
		stripeEnv.fullInvoices[invoiceId] = invoice
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted",
			stripeDeletedTestSubscription(subscriptionId, networkId, now, time.Time{}, stripeCancellationReasonRequested))
		kept("the deletion's webhook")
		connect.AssertEqual(t, len(stripeDeletedTestEndedEvents(t, ctx, subscriptionId)), 0)
		result := reconcile()
		connect.AssertEqual(t, result.StoreResults[model.SubscriptionMarketStripe].CanceledPaidThrough, 1)
		kept("the reconcile of the deletion")
	})
}

// The invoice listing resumes a pass the budget cut short: each run continues
// after the last invoice the pass handled, over the same window, and once the
// pass completes the watermark advances to when it began. Before, each run
// started again at the newest invoice, so a listing larger than the budget
// read its newest invoices every run, never completed, and the watermark never
// moved: the Stripe watermark stayed at 2026-11-14 for three weeks.
func TestPaymentReconcileStripeListingResumesItsPass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		const budget = 4

		// six paid invoices of no subscription (each a call of the budget, and
		// never credited), two to a page: a pass is nine calls
		stripeEnv.listPageSize = 2
		invoiceIds := []string{}
		for i := range 6 {
			invoiceId := fmt.Sprintf("in_synthetic_listing_pack_%d", i)
			invoiceIds = append(invoiceIds, invoiceId)
			stripeEnv.listInvoices = append(stripeEnv.listInvoices, map[string]any{
				"id":          invoiceId,
				"object":      "invoice",
				"status":      "paid",
				"total":       1000,
				"amount_paid": 1000,
				"created":     now.Add(-time.Duration(i+1) * time.Hour).Unix(),
			})
			stripeEnv.fullInvoices[invoiceId] = map[string]any{
				"id":          invoiceId,
				"status":      "paid",
				"amount_paid": 1000,
				"lines": map[string]any{
					"data": []map[string]any{{"type": "invoiceitem"}},
				},
			}
		}
		priorWatermark := now.Add(-6 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe, priorWatermark), nil)

		runStarts := []time.Time{}
		for range 3 {
			runStarts = append(runStarts, server.NowUtc())
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), paymentReconcileStarveTestOptions(t, budget))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
		}

		// every invoice was read once: no run started the pass over
		for _, invoiceId := range invoiceIds {
			if reads := stripeEnv.invoiceReadCount(invoiceId); reads != 1 {
				t.Fatalf("after 3 runs over budget, invoice %s of the listing was read %d times, want 1", invoiceId, reads)
			}
		}
		// the pass completed, and the watermark is when it began: the invoices
		// made while it ran are in the next pass
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		if watermark.Before(runStarts[0]) || !watermark.Before(runStarts[1]) {
			t.Fatalf("the watermark is %s, want the first run's start (%s to %s)", watermark, runStarts[0], runStarts[1])
		}
	})
}
