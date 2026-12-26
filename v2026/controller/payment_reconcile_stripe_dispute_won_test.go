package controller

// The refund leg's won-dispute pass (payment_reconcile_stripe_dispute_won.go):
// a dispute whose clawback the stripe_refund ledger holds is read from Stripe
// until it closes, and a won close whose webhook never arrived gives back
// exactly what the clawback took, through the webhook's own path. Before, the
// leg skipped a won dispute and nothing read a clawed-back dispute's close
// again: when charge.dispute.closed was missed, the window or the data pack
// stayed cut though the customer's payment stood (owner, 2026-12-08: "it is
// not ok for us to not deliver the product when people pay for it"). Every
// network, charge and dispute is synthetic. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One real reconciliation run of the Stripe store, with no store error.
func stripeDisputeWonTestRun(t testing.TB, ctx context.Context) *PaymentReconcileRunResult {
	result, err := RunPaymentReconciliationWithOptions(
		reconcileTestSession(t, ctx),
		&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Errors, 0)
	return result
}

// The network's Pro cycle grants still running at now.
func stripeDisputeWonTestRunningGrants(t testing.TB, ctx context.Context, networkId server.Id) int {
	now := server.NowUtc()
	_, grants := proCycleTestBalances(t, ctx, networkId)
	running := 0
	for _, grant := range grants {
		if grant.startTime.Before(now) && now.Before(grant.endTime) {
			running += 1
		}
	}
	return running
}

// Both of a dispute's webhooks were missed: the leg claws back the paid window
// when the funds leave (the dispute listing), and once Stripe reads the
// dispute won, the next run gives the window, its Pro and its cycle's grant
// back as charge.dispute.closed would have, once. A later run reads the
// closed dispute no more.
func TestPaymentReconcileStripeDisputeWonRestoresAMissedWebhook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		setProCycleTestData(t, 10*model.Tib)
		stripeEnv := newStripeReconcileTestEnv(t)

		invoiceId := "in_synthetic_dispute_won_missed"
		chargeId := "ch_synthetic_dispute_won_missed"
		disputeId := "dp_synthetic_dispute_won_missed"
		networkId, windowEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "disputewonmissed", invoiceId, chargeId, 500, 0, true)
		connect.AssertEqual(t, stripeDisputeWonTestRunningGrants(t, ctx, networkId), 1)
		dispute := map[string]any{"id": disputeId, "object": "dispute", "charge": chargeId, "amount": 500, "status": "needs_response"}
		stripeEnv.disputes = []map[string]any{dispute}

		// the funds left and no webhook said so
		stripeDisputeWonTestRun(t, ctx)
		_, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open, false)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)

		// Stripe decides the dispute for us, and its close never arrives
		dispute["status"] = stripeDisputeStatusWon
		stripeDisputeWonTestRun(t, ctx)

		end, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		if !open || !end.Equal(windowEnd) {
			t.Fatalf("after the won dispute the window is cut to %s (open %t); want it back to %s", end.Format(time.RFC3339), open, windowEnd.Format(time.RFC3339))
		}
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		connect.AssertEqual(t, stripeDisputeWonTestRunningGrants(t, ctx, networkId), 1)
		action, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, model.StripeRefundLedgerDisputeWonPrefix+disputeId)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, action, model.PaymentReconcileActionDisputeWon)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionDisputeWon, disputeId), 1)

		// closed: the next run reads it no more, and nothing changes
		reads := stripeEnv.disputeReadRequests.Load()
		stripeDisputeWonTestRun(t, ctx)
		connect.AssertEqual(t, stripeEnv.disputeReadRequests.Load(), reads)
		end, open = stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open && end.Equal(windowEnd), true)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionDisputeWon, disputeId), 1)
	})
}

// A data pack's dispute whose won close was missed: the codes the clawback
// voided are live again and the balance it ended gets its paid end back, with
// its bytes, exactly as the won webhook restores them.
func TestPaymentReconcileStripeDisputeWonRestoresADataPackMissedWebhook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		prevMessageSender := GetAWSMessageSender()
		SetMessageSender(&mockAWSMessageSender{SendMessageFunc: func(string, Template, ...any) error { return nil }})
		t.Cleanup(func() { SetMessageSender(prevMessageSender) })

		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)
		sessionId := "cs_synthetic_dispute_won_pack"
		chargeId := "ch_synthetic_dispute_won_pack"
		disputeId := "dp_synthetic_dispute_won_pack"
		paymentIntentId := "pi_synthetic_dispute_won_pack"
		// line 0 redeemed into the network, line 1 emailed and unredeemed
		connect.AssertEqual(t, CreateBalanceCode(
			ctx, 1*model.Tib, 30*24*time.Hour, model.UsdToNanoCents(5.00),
			stripeCheckoutPurchaseEventId(sessionId, 0), "synthetic-record", "buyer@synthetic.example", &networkId,
		), nil)
		connect.AssertEqual(t, CreateBalanceCode(
			ctx, 1*model.Tib, 30*24*time.Hour, model.UsdToNanoCents(5.00),
			stripeCheckoutPurchaseEventId(sessionId, 1), "synthetic-record", "buyer@synthetic.example", nil,
		), nil)
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		balance := balances[0]
		codeLive := func(line int) bool {
			var cancelTime *time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT cancel_time FROM transfer_balance_code WHERE purchase_event_id = $1`,
					stripeCheckoutPurchaseEventId(sessionId, line),
				).Scan(&cancelTime))
			})
			return cancelTime == nil
		}

		stripeEnv.charges[chargeId] = map[string]any{
			"id":              chargeId,
			"object":          "charge",
			"status":          "succeeded",
			"paid":            true,
			"payment_intent":  paymentIntentId,
			"amount":          1000,
			"amount_refunded": 0,
			"disputed":        true,
		}
		stripeEnv.checkoutResponse = map[string]any{"data": []map[string]any{{"id": sessionId}}, "has_more": false}
		dispute := map[string]any{"id": disputeId, "object": "dispute", "charge": chargeId, "amount": 1000, "status": "needs_response"}
		stripeEnv.disputes = []map[string]any{dispute}

		stripeDisputeWonTestRun(t, ctx)
		connect.AssertEqual(t, codeLive(1), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 0)

		dispute["status"] = stripeDisputeStatusWon
		stripeDisputeWonTestRun(t, ctx)

		connect.AssertEqual(t, codeLive(1), true)
		balances = model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceId, balance.BalanceId)
		connect.AssertEqual(t, balances[0].EndTime.Equal(balance.EndTime), true)
		connect.AssertEqual(t, balances[0].BalanceByteCount, balance.BalanceByteCount)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionDisputeWon, disputeId), 1)
	})
}

// Stripe does not order its deliveries, and an operator can resend an old
// event: a dispute's charge.dispute.created delivered after its won close was
// processed claws back nothing, since the money is ours and the dispute is
// over. Before, the clawback read only the dispute's own ledger key, cut the
// window, and nothing would give it back: the won close was already
// processed, so its key closed the dispute for the won-dispute pass too.
func TestStripeDisputeFundsAfterItsWinClawBackNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newStripeDisputeWonFixture(t, "disputefundsafterwin")
		fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
		connect.AssertEqual(t, fixture.wonEvents(t), 1)

		fixture.deliver(t, "charge.dispute.created", "needs_response")
		fixture.deliver(t, "charge.dispute.funds_withdrawn", "needs_response")

		connect.AssertEqual(t, activeRenewalCount(t, fixture.ctx, fixture.networkId, model.SubscriptionMarketStripe), 1)
		connect.AssertEqual(t, model.IsProNetworkFresh(fixture.ctx, fixture.networkId), true)
	})
}

// The transactions waiting on the dispute's lock (model.LockStripeDisputeInTx)
// in this database: a bigint advisory lock shows its key's high 32 bits as
// classid and its low 32 bits as objid.
func stripeDisputeWonTestLockWaiters(ctx context.Context, disputeId string) (waiters int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT COUNT(*) FROM pg_locks
			WHERE locktype = 'advisory'
			  AND NOT granted
			  AND objsubid = 1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)
			`,
			model.StripeDisputeLockKey(disputeId),
		).Scan(&waiters))
	})
	return
}

// A dispute's won close delivered while its clawback is in flight (Stripe
// delivers in no order and retries, an operator can resend an event, and the
// refund leg's listing claws back beside the webhooks) waits for the
// clawback, then gives back what it took. Before, neither saw the other's
// uncommitted rows: the close found nothing to give back and recorded the
// dispute won, the clawback committed after it, and the won close's ledger
// key kept the won-dispute pass from reading the dispute again, so the window
// stayed cut though Stripe returned the money. The clawback's transaction
// waits, through a test fault, until the close has finished or waits on the
// dispute's lock, and fails the test rather than hang when it does neither
// in time (a close that blocks somewhere else).
func TestStripeDisputeWonCloseWaitsForItsClawbackInFlight(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newStripeDisputeWonFixture(t, "disputewoninflight")
		closeEvent := stripeWebhookEvent(t, "charge.dispute.closed", map[string]any{
			"id":     fixture.disputeId,
			"charge": fixture.chargeId,
			"amount": 4000,
			"status": stripeDisputeStatusWon,
		})
		closeSession := reconcileTestSession(t, fixture.ctx)
		closeDone := make(chan error, 1)
		started := false
		stalled := false
		stripeDisputeClawbackFault = func(disputeId string) {
			if started || disputeId != fixture.disputeId {
				return
			}
			started = true
			go func() {
				_, err := StripeWebhook(closeEvent, closeSession)
				closeDone <- err
			}()
			deadline := time.Now().Add(2 * time.Minute)
			for {
				select {
				case err := <-closeDone:
					// the close ran beside the clawback
					closeDone <- err
					return
				default:
				}
				if 0 < stripeDisputeWonTestLockWaiters(fixture.ctx, fixture.disputeId) {
					// the close waits for the clawback to commit
					return
				}
				if deadline.Before(time.Now()) {
					stalled = true
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		t.Cleanup(func() {
			stripeDisputeClawbackFault = nil
		})

		fixture.deliver(t, "charge.dispute.funds_withdrawn", "needs_response")
		connect.AssertEqual(t, <-closeDone, nil)
		connect.AssertEqual(t, started, true)
		connect.AssertEqual(t, stalled, false)

		connect.AssertEqual(t, activeRenewalCount(t, fixture.ctx, fixture.networkId, model.SubscriptionMarketStripe), 1)
		connect.AssertEqual(t, model.IsProNetworkFresh(fixture.ctx, fixture.networkId), true)
		connect.AssertEqual(t, fixture.wonEvents(t), 1)
	})
}
