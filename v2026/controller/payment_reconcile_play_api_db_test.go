package controller

// A Play read retried after a transport failure (play_api.go,
// payment_reconcile_retry.go), through the composed reconcile run and the
// Play fake of play_webhook_test.go: the credit the read leads to is written
// once, however often the purchase is read. Needs the test database
// (server.DefaultTestEnv). Every network and token is synthetic.

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Answers a read by closing its connection with a reset, before any answer:
// the store got the request, the caller gets no answer.
func playApiTestResetConnection(t testing.TB, w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("the fake's response can't be hijacked")
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		tcpConn.SetLinger(0)
	}
	conn.Close()
}

// A paid Play purchase the reconciler credits: its renewal row covers now,
// and no balance was credited for it yet. Returns its network and token.
func playApiTestCreditablePurchase(t testing.TB, ctx context.Context, playEnv *playWebhookTestEnv, name string) (server.Id, string) {
	now := server.NowUtc().Truncate(time.Microsecond)
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	purchaseToken := "play-api-credit-" + name
	startTime := now.Add(-time.Hour)
	endTime := now.Add(30 * 24 * time.Hour)
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            endTime,
		PurchaseToken:      purchaseToken,
		SubscriptionMarket: model.SubscriptionMarketGoogle,
	}), nil)
	playEnv.subscriptions[purchaseToken] = playTestSubscription(networkId, "supporter_monthly", startTime, endTime)
	return networkId, purchaseToken
}

// The credit path's read of a purchase (its second read of the run) loses its
// connection to a reset after Play got it. The read is sent again, the run
// counts no error, and the purchase is credited once. The next run reads the
// purchase again and credits nothing more, and the credit path itself, run
// twice more after its credit committed (a retry of a call whose answer was
// lost after the write), credits nothing more: the credit is gated by the
// purchase's lock and its overlap check, not by how often the purchase is
// read. Before, a reset was never retried: the run counted a store error
// (leg "credit") and the purchase waited a run for its credit.
func TestPaymentReconcilePlayCreditIsWrittenOnceAcrossARetriedRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		setProCycleTestData(t, 10*model.Tib)
		playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})
		newSolanaReconcileTestEnv(t)
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

		networkId, purchaseToken := playApiTestCreditablePurchase(t, ctx, playEnv, "playapicreditonce")
		playEnv.subscriptionReadHook = func(w http.ResponseWriter, r *http.Request, token string, read int) bool {
			if token != purchaseToken || read != 2 {
				return false
			}
			playApiTestResetConnection(t, w)
			return true
		}

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		if errorCount := countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionError); result.Errors != 0 || errorCount != 0 {
			t.Fatalf("the run counted %d errors (%d google error events), want a reset read sent again to be no failure", result.Errors, errorCount)
		}
		if reads := playEnv.readCount(purchaseToken); reads < 3 {
			t.Fatalf("the purchase was read %d times, want the reset read sent again", reads)
		}
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].Pro, true)
		balanceId := balances[0].BalanceId

		playEnv.subscriptionReadHook = nil
		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		balances = model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceId, balanceId)

		clientSession := reconcileTestSession(t, ctx)
		for range 2 {
			_, err := PlaySubscriptionRenewal(
				&PlaySubscriptionRenewalArgs{
					NetworkId:      networkId,
					PackageName:    playEnv.packageName,
					SubscriptionId: "supporter_monthly",
					PurchaseToken:  purchaseToken,
				},
				clientSession,
			)
			connect.AssertEqual(t, err, nil)
		}
		balances = model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceId, balanceId)
	})
}
