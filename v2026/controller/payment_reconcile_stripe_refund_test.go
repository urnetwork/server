package controller

// The Stripe refund leg (payment_reconcile_stripe_refunds.go): a refund or a
// dispute whose webhooks never reached the server ends what it bought at the
// next reconcile run, through the webhook's own gate. Before the leg, an
// active subscription whose invoice was refunded or disputed stayed Pro for
// the whole paid window: the open-renewal leg reads the charge only for a
// subscription canceled inside its paid period (owner, 2026-12-09: "Fix our
// reconciliation to remove subs that have been refunded").

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// A network with a Stripe window credited from invoiceId, its subscription
// still active, and the charge chargeId that paid amount cents with
// amountRefunded given back.
func stripeRefundLegTestNetwork(
	t testing.TB,
	ctx context.Context,
	stripeEnv *stripeReconcileTestEnv,
	name string,
	invoiceId string,
	chargeId string,
	amount int64,
	amountRefunded int64,
	disputed bool,
) (networkId server.Id, windowEnd time.Time) {
	now := server.NowUtc().Truncate(time.Second)
	periodStart := now.Add(-3 * 24 * time.Hour)
	periodEnd := now.Add(27 * 24 * time.Hour)
	windowEnd = periodEnd.Add(manualPaymentGracePeriod)
	networkId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	credited, err := stripeCreditInvoicePaid(ctx, networkId, invoiceId, model.UsdToNanoCents(3.5), periodStart, windowEnd)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
	stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
		invoiceId, "sub_"+invoiceId, networkId, periodStart, periodEnd, "active", false,
	)
	charge := stripeTestCharge(chargeId, amount, amountRefunded, disputed)
	charge["invoice"] = invoiceId
	stripeEnv.charges[chargeId] = charge
	return networkId, windowEnd
}

// A refund every delivery of whose webhooks failed: the subscription is still
// active and its invoice still paid, so only the refund says the money went
// back. The run ends exactly the refunded invoice's window, records the
// refund in the ledger and the operator stream as the webhook would, and the
// next run finds it in the ledger and reads nothing more. Before the leg the
// window stayed open to its paid end and the network stayed Pro.
func TestPaymentReconcileStripeRefundLegEndsUnprocessedRefund(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		invoiceId := "in_synthetic_refund_leg_full"
		chargeId := "ch_synthetic_refund_leg_full"
		refundId := "re_synthetic_refund_leg_full"
		networkId, _ := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegfull", invoiceId, chargeId, 500, 500, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		stripeEnv.refunds = []map[string]any{
			{"id": refundId, "object": "refund", "charge": chargeId, "amount": 500, "status": "succeeded"},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		_, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open, false)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
		action, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, refundId)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, action, model.PaymentReconcileActionRefunded)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionEnded), 1)

		// the next run finds the refund in the ledger: no charge read
		chargeReads := stripeEnv.chargeRequests.Load()
		again, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Errors, 0)
		connect.AssertEqual(t, again.Ended, 0)
		connect.AssertEqual(t, stripeEnv.chargeRequests.Load(), chargeReads)
	})
}

// A dispute whose funds were withdrawn ends the window as charge.dispute.created
// would. What gave nothing back ends nothing: a partial refund (the charge
// keeps part of what it took, as the webhook rules), a refund that failed or
// was canceled, an inquiry, and a dispute won before anything was clawed back.
func TestPaymentReconcileStripeRefundLegEndsOnlyWhatWasGivenBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		disputedNetworkId, _ := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegdispute", "in_synthetic_leg_dispute", "ch_synthetic_leg_dispute", 500, 0, true)
		partialNetworkId, partialEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegpartial", "in_synthetic_leg_partial", "ch_synthetic_leg_partial", 500, 200, false)
		failedNetworkId, failedEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegfailed", "in_synthetic_leg_failed", "ch_synthetic_leg_failed", 500, 0, false)
		inquiryNetworkId, inquiryEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundleginquiry", "in_synthetic_leg_inquiry", "ch_synthetic_leg_inquiry", 500, 0, true)
		wonNetworkId, wonEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegwon", "in_synthetic_leg_won", "ch_synthetic_leg_won", 500, 0, true)
		stripeEnv.refunds = []map[string]any{
			{"id": "re_synthetic_leg_partial", "object": "refund", "charge": "ch_synthetic_leg_partial", "amount": 200, "status": "succeeded"},
			{"id": "re_synthetic_leg_failed", "object": "refund", "charge": "ch_synthetic_leg_failed", "amount": 500, "status": "failed"},
		}
		stripeEnv.disputes = []map[string]any{
			{"id": "dp_synthetic_leg_dispute", "object": "dispute", "charge": "ch_synthetic_leg_dispute", "amount": 500, "status": "needs_response"},
			{"id": "dp_synthetic_leg_inquiry", "object": "dispute", "charge": "ch_synthetic_leg_inquiry", "amount": 500, "status": "warning_needs_response"},
			{"id": "dp_synthetic_leg_won", "object": "dispute", "charge": "ch_synthetic_leg_won", "amount": 500, "status": "won"},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)

		_, disputedOpen := stripeTestActiveRenewalEnd(ctx, disputedNetworkId, "in_synthetic_leg_dispute")
		connect.AssertEqual(t, disputedOpen, false)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, disputedNetworkId), false)
		disputedAction, disputedProcessed := model.GetStripeRefundLedgerActionInConn(nil, ctx, "dp_synthetic_leg_dispute")
		connect.AssertEqual(t, disputedProcessed, true)
		connect.AssertEqual(t, disputedAction, model.PaymentReconcileActionDisputed)

		for _, kept := range []struct {
			networkId server.Id
			invoiceId string
			windowEnd time.Time
		}{
			{networkId: partialNetworkId, invoiceId: "in_synthetic_leg_partial", windowEnd: partialEnd},
			{networkId: failedNetworkId, invoiceId: "in_synthetic_leg_failed", windowEnd: failedEnd},
			{networkId: inquiryNetworkId, invoiceId: "in_synthetic_leg_inquiry", windowEnd: inquiryEnd},
			{networkId: wonNetworkId, invoiceId: "in_synthetic_leg_won", windowEnd: wonEnd},
		} {
			end, open := stripeTestActiveRenewalEnd(ctx, kept.networkId, kept.invoiceId)
			if !open || !end.Equal(kept.windowEnd) {
				t.Fatalf("%s: window cut to %s, open %t; want it whole to %s", kept.invoiceId, end, open, kept.windowEnd)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, kept.networkId), true)
		}
		// the partial refund is on the ledger for the operator, as the webhook
		// records it; the failed refund, the inquiry and the won dispute are not
		_, partialProcessed := model.GetStripeRefundLedgerActionInConn(nil, ctx, "re_synthetic_leg_partial")
		connect.AssertEqual(t, partialProcessed, true)
		for _, untouched := range []string{"re_synthetic_leg_failed", "dp_synthetic_leg_inquiry", "dp_synthetic_leg_won"} {
			_, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, untouched)
			connect.AssertEqual(t, processed, false)
		}
	})
}

// A refunded Stripe invoice ends only its own window: a make-good year the
// network holds (market manual) keeps it Pro.
func TestPaymentReconcileStripeRefundLegKeepsMakeGood(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		invoiceId := "in_synthetic_refund_leg_makegood"
		chargeId := "ch_synthetic_refund_leg_makegood"
		networkId, _ := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegmakegood", invoiceId, chargeId, 500, 500, false)
		now := server.NowUtc().Truncate(time.Second)
		makeGoodStart := now.Add(-24 * time.Hour)
		makeGoodEnd := now.Add(365 * 24 * time.Hour)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          makeGoodStart,
			EndTime:            makeGoodEnd,
			NetRevenue:         0,
			SubscriptionMarket: model.SubscriptionMarketManual,
			PaidEndTime:        &makeGoodEnd,
		}), nil)
		stripeEnv.refunds = []map[string]any{
			{"id": "re_synthetic_refund_leg_makegood", "object": "refund", "charge": chargeId, "amount": 500, "status": "succeeded"},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		_, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open, false)
		// the make-good year is whole, and the network is still Pro
		makeGoodOpen := false
		for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
			if renewal.Market == model.SubscriptionMarketManual && renewal.EndTime.Equal(makeGoodEnd) {
				makeGoodOpen = true
			}
		}
		connect.AssertEqual(t, makeGoodOpen, true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
	})
}

// A dry run reads the same and records the would_end, and writes nothing: no
// ledger row, no end, no checkpoint.
func TestPaymentReconcileStripeRefundLegDryRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		invoiceId := "in_synthetic_refund_leg_dry"
		chargeId := "ch_synthetic_refund_leg_dry"
		refundId := "re_synthetic_refund_leg_dry"
		networkId, windowEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundlegdry", invoiceId, chargeId, 500, 500, false)
		stripeEnv.refunds = []map[string]any{
			{"id": refundId, "object": "refund", "charge": chargeId, "amount": 500, "status": "succeeded"},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{DryRun: true, Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionWouldEnd), 1)
		end, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open, true)
		connect.AssertEqual(t, end.Equal(windowEnd), true)
		_, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, refundId)
		connect.AssertEqual(t, processed, false)
		_, checkpointed := model.GetPaymentReconcileCheckpointInConn(nil, ctx, model.SubscriptionMarketStripe, paymentReconcileLegRefunds)
		connect.AssertEqual(t, checkpointed, false)
	})
}

// A goodwill marker (payment_goodwill_model.go) pins the refunded invoice's
// window: the refund leg handles the refund through the webhook's gate, and
// the end leaves the pinned window whole, so the network stays Pro until the
// marker's until.
func TestPaymentReconcileStripeRefundLegKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		invoiceId := "in_synthetic_refund_leg_goodwill"
		chargeId := "ch_synthetic_refund_leg_goodwill"
		refundId := "re_synthetic_refund_leg_goodwill"
		networkId, windowEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "refundleggoodwill", invoiceId, chargeId, 500, 500, false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &model.PaymentGoodwill{
				Store:         model.SubscriptionMarketStripe,
				NetworkId:     networkId,
				TransactionId: invoiceId,
				Until:         windowEnd,
				Reason:        "synthetic goodwill",
			}))
		})
		stripeEnv.refunds = []map[string]any{
			{"id": refundId, "object": "refund", "charge": chargeId, "amount": 500, "status": "succeeded"},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
		end, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open, true)
		connect.AssertEqual(t, end.Equal(windowEnd), true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		_, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, refundId)
		connect.AssertEqual(t, processed, true)
	})
}
