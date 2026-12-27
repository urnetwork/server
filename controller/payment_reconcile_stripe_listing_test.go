package controller

// The Stripe invoice listing leg of the hourly reconcile
// (reconcileStripeInvoices): an invoice paid long after it was made, and an
// invoice whose credit fails on every pass. Both drive the hourly reconcile's
// entry point against the fake Stripe API, whose invoice listing serves, as
// Stripe does, only the invoices made since the listing's created[gte]. Needs
// the test database and redis (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// An invoice paid days after Stripe made it (a Smart Retry, a bank debit
// that clears late, a manual payment inside the manual-payment grace) was
// listed by no pass: the run whose window held its creation found it unpaid,
// and the later ones list only the invoices made since their watermark. Its
// lost invoice.paid credited nothing. The listing reads the invoice.paid
// events since the watermark and credits it through the webhook's path. An
// invoice made inside the window is the invoice listing's, and its event is
// passed over.
func TestPaymentReconcileStripeCreditsLatePaidInvoice(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilelatepaid", server.NewId())
		lateInvoiceId := "in_synthetic_late_paid"
		lateCreated := now.Add(-3 * 24 * time.Hour)
		lateInvoice := map[string]any{
			"id":          lateInvoiceId,
			"object":      "invoice",
			"status":      "paid",
			"total":       1000,
			"amount_paid": 1000,
			"created":     lateCreated.Unix(),
		}
		stripeEnv.fullInvoices[lateInvoiceId] = stripeTestFullInvoice(
			lateInvoiceId, "sub_synthetic_late_paid", networkId,
			lateCreated, lateCreated.Add(30*24*time.Hour),
			"active", false,
		)
		// a paid invoice of no subscription, made inside the window: each look
		// at it reads it from Stripe, and it is never credited
		recentInvoiceId := "in_synthetic_recent_pack"
		recentInvoice := map[string]any{
			"id":          recentInvoiceId,
			"object":      "invoice",
			"status":      "paid",
			"total":       500,
			"amount_paid": 500,
			"created":     now.Add(-10 * time.Minute).Unix(),
		}
		stripeEnv.fullInvoices[recentInvoiceId] = map[string]any{
			"id":          recentInvoiceId,
			"status":      "paid",
			"amount_paid": 500,
			"lines": map[string]any{
				"data": []map[string]any{{"type": "invoiceitem"}},
			},
		}
		stripeEnv.listInvoices = []map[string]any{recentInvoice, lateInvoice}
		stripeEnv.events = []map[string]any{
			{
				"id":      "evt_synthetic_recent_pack_paid",
				"object":  "event",
				"type":    "invoice.paid",
				"created": now.Add(-5 * time.Minute).Unix(),
				"data":    map[string]any{"object": recentInvoice},
			},
			{
				"id":      "evt_synthetic_late_paid",
				"object":  "event",
				"type":    "invoice.paid",
				"created": now.Add(-20 * time.Minute).Unix(),
				"data":    map[string]any{"object": lateInvoice},
			},
		}
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe, now.Add(-time.Hour)), nil)
		options := &PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}}

		result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		ledgerNetworkId, credited := model.GetStripeInvoiceNetworkId(ctx, lateInvoiceId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, ledgerNetworkId, networkId)
		connect.AssertEqual(t, result.Credited, 1)
		_, open := stripeTestActiveRenewalEnd(ctx, networkId, lateInvoiceId)
		connect.AssertEqual(t, open, true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		// the invoice made inside the window was read once, by the invoice
		// listing, and its event passed over
		connect.AssertEqual(t, stripeEnv.invoiceReadCount(recentInvoiceId), 1)
		connect.AssertEqual(t, stripeEnv.eventListRequests.Load(), int64(1))
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Before(now), false)

		// the next run lists the event again (its overlap), and credits
		// nothing more
		again, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Errors, 0)
		connect.AssertEqual(t, again.Credited, 0)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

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
