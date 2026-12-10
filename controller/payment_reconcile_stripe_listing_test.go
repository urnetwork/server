package controller

// The Stripe invoice listing leg of the hourly reconcile
// (reconcileStripeInvoices): an invoice whose credit fails on every pass. It
// drives the hourly reconcile's entry point against the fake Stripe API. Needs
// the test database and redis (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// An invoice whose credit fails on every pass -- here its subscription names
// a network id that does not parse -- held the Stripe watermark forever: each
// failure is an error, no pass completed without one, every later pass listed
// a longer window, and the store's errors never cleared. The failure is
// retried for a day of hourly runs (PaymentReconcileSettings
// .StripeCreditErrorRetryRuns, 24), each an error that holds the watermark;
// the run that spends the last retry records the invoice once as
// credit_unfulfillable (credit_error), and the watermark moves past it. The
// runs are an hour and five minutes apart on the run's clock.
func TestPaymentReconcileStripeCreditErrorRetryEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		start := server.NowUtc().Truncate(time.Second)

		invoiceId := "in_synthetic_malformed_destination"
		created := start.Add(-30 * time.Minute)
		stripeEnv.listInvoices = []map[string]any{{
			"id":          invoiceId,
			"object":      "invoice",
			"status":      "paid",
			"total":       1000,
			"amount_paid": 1000,
			"created":     created.Unix(),
		}}
		invoice := stripeTestFullInvoice(
			invoiceId, "sub_synthetic_malformed_destination", server.NewId(),
			created, created.Add(30*24*time.Hour),
			"active", false,
		)
		invoice["subscription"].(map[string]any)["metadata"] = map[string]any{"network_id": "x"}
		stripeEnv.fullInvoices[invoiceId] = invoice
		initialWatermark := start.Add(-2 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe, initialWatermark), nil)

		// no time budget: the runs' clock moves an hour at a time
		settings := DefaultPaymentReconcileSettings()
		settings.RunTimeBudget = 0
		runErrors := []int{}
		for i := range 25 {
			runTime := start.Add(time.Duration(i) * 65 * time.Minute)
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{
				Stores:   []string{model.SubscriptionMarketStripe},
				Settings: settings,
				clock:    func() time.Time { return runTime },
			})
			connect.AssertEqual(t, err, nil)
			runErrors = append(runErrors, result.Errors)
		}

		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		if !watermark.After(created) {
			t.Fatalf("after 25 hourly runs the watermark is %s, not past the failing invoice's creation at %s", watermark, created)
		}
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable, invoiceId), 1)
		disposition := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable, invoiceId)
		connect.AssertEqual(t, len(disposition), 1)
		connect.AssertEqual(t, disposition[0]["reason"], "credit_error")
		connect.AssertEqual(t, disposition[0]["leg"], "credit")
		connect.AssertEqual(t, disposition[0]["error_runs"], float64(24))
		// 23 runs failed with the error, the 24th recorded the disposition,
		// and the 25th, past the invoice, had nothing left to fail
		for i, errorCount := range runErrors {
			wantErrorCount := 0
			if i < 23 {
				wantErrorCount = 1
			}
			if errorCount != wantErrorCount {
				t.Fatalf("run %d had %d errors, want %d (runs: %v)", i, errorCount, wantErrorCount, runErrors)
			}
		}
		_, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, false)
	})
}
