package controller

// The goodwill marker (model/payment_goodwill_model.go) through the composed
// reconcile run: the App Store status leg ends a window whose subscription the
// store reports over, except one a goodwill marker keeps. The App Store fake of
// payment_reconcile_controller_test.go answers the status reads. Needs the
// test database (server.DefaultTestEnv). Every network and transaction is
// synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The end of the network's App Store window of transactionId.
func appleGoodwillTestWindowEnd(t testing.TB, ctx context.Context, networkId server.Id, transactionId string) time.Time {
	var endTime time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT max(end_time) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND transaction_id = $3`,
			networkId,
			model.SubscriptionMarketApple,
			transactionId,
		).Scan(&endTime))
	})
	return endTime
}

// The reported shape: a year's window on one network that the owner left in
// place as goodwill after its subscription moved to a monthly plan on another
// account. When the subscription lapses, the status leg reads it as over and
// ended the year's window. With a goodwill marker the window and its Pro stay
// to their own end; a window of the same shape without a marker is ended, as
// before.
func TestPaymentReconcileAppleKeepsAGoodwillWindowItsSubscriptionLapsed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_yearly"})
		now := server.NowUtc().Truncate(time.Millisecond)
		purchaseTime := now.Add(-125 * 24 * time.Hour)
		expiresTime := now.Add(240 * 24 * time.Hour)

		lapsed := func(name string) (server.Id, string) {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			transactionId := "synthetic-goodwill-" + name
			appleTestCredit(t, ctx, networkId, transactionId, "supporter_yearly", purchaseTime, expiresTime)
			// the store's subscription is over: expired
			appleEnv.statuses[transactionId] = appleTestStatuses(t, 2, transactionId,
				appleTestTransactionClaims(t, networkId, transactionId, "supporter_yearly", purchaseTime, expiresTime))
			return networkId, transactionId
		}
		keptNetworkId, keptTransactionId := lapsed("goodwillkept")
		endedNetworkId, endedTransactionId := lapsed("goodwillended")
		keptEnd := appleGoodwillTestWindowEnd(t, ctx, keptNetworkId, keptTransactionId)
		connect.AssertEqual(t, keptEnd.After(now), true)

		// the goodwill marker, as the command writes it
		connect.AssertEqual(t, model.AddPaymentReconciliationEventInConn(nil, ctx, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketApple,
			NetworkId: &keptNetworkId,
			Action:    "goodwill",
			Evidence:  keptTransactionId,
			Details: map[string]any{
				"until":  keptEnd.UTC().Format(time.RFC3339Nano),
				"reason": "synthetic-goodwill",
			},
		}), nil)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		if result.Ended != 1 {
			t.Fatalf("the run ended %d windows, want only the window without a goodwill marker", result.Ended)
		}
		// the marked window runs to its own end, and its Pro stays
		connect.AssertEqual(t, appleGoodwillTestWindowEnd(t, ctx, keptNetworkId, keptTransactionId).Equal(keptEnd), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, keptNetworkId), true)
		// the window without one ended
		if !appleGoodwillTestWindowEnd(t, ctx, endedNetworkId, endedTransactionId).Before(server.NowUtc()) {
			t.Fatalf("the window without a goodwill marker was not ended")
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, endedNetworkId), false)
	})
}
