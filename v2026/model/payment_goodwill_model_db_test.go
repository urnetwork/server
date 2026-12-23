package model

// Database-backed tests of the goodwill marker (payment_goodwill_model.go) at
// the shared end core every "store says it is already over" path goes through:
// the reconcile's network-scoped end and the refund and revocation webhooks'
// end on any network. Needs the test database (server.DefaultTestEnv). Every
// network and transaction is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// An App Store window of transactionId on a new network, from a day ago to
// ends, with its Pro marker balance, as the credit path writes them.
func goodwillTestWindow(t testing.TB, ctx context.Context, name string, transactionId string, ends time.Time) server.Id {
	networkId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	startTime := server.NowUtc().Add(-24 * time.Hour)
	seedEndWindowTestRows(t, ctx, networkId, SubscriptionMarketApple, "", transactionId, startTime, []endWindowTestRow{
		{endTime: ends, netRevenue: UsdToNanoCents(4.0)},
	})
	return networkId
}

// Writes a goodwill marker in its own transaction.
func goodwillTestMark(t testing.TB, ctx context.Context, networkId server.Id, transactionId string, until time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		connect.AssertEqual(t, AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &PaymentGoodwill{
			Store:         SubscriptionMarketApple,
			NetworkId:     networkId,
			TransactionId: transactionId,
			Until:         until,
			Reason:        "synthetic-goodwill",
		}), nil)
	})
}

// The latest end of the network's open App Store rows of transactionId; zero
// when none is open.
func goodwillTestOpenEnd(ctx context.Context, networkId server.Id, transactionId string) time.Time {
	var endTime *time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT max(end_time) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND transaction_id = $3 AND end_time > now()`,
			networkId,
			SubscriptionMarketApple,
			transactionId,
		).Scan(&endTime))
	})
	if endTime == nil {
		return time.Time{}
	}
	return *endTime
}

// A marker keeps its transaction's window from the reconcile's end and from
// the webhooks' end on any network; the window keeps its end and the network
// its Pro. A marker on another network keeps nothing here, and a transaction
// beside a kept one in the same scope still ends.
func TestEndReconciledEntitlementKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		ends := server.NowUtc().Add(200 * 24 * time.Hour).Truncate(time.Microsecond)

		keptId := goodwillTestWindow(t, ctx, "goodwillmodelkept", "synthetic-goodwill-kept", ends)
		goodwillTestMark(t, ctx, keptId, "synthetic-goodwill-kept", ends)
		UpdateProNetwork(ctx, keptId)

		ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, keptId, SubscriptionMarketApple, []string{"synthetic-goodwill-kept"}, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)
		endedNetworkIds := EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, []string{"synthetic-goodwill-kept"}, server.NowUtc())
		connect.AssertEqual(t, len(endedNetworkIds), 0)
		connect.AssertEqual(t, goodwillTestOpenEnd(ctx, keptId, "synthetic-goodwill-kept").Equal(ends), true)
		connect.AssertEqual(t, IsProNetwork(ctx, keptId), true)

		// a marker on another network keeps nothing on this one
		otherId := goodwillTestWindow(t, ctx, "goodwillmodelother", "synthetic-goodwill-other", ends)
		goodwillTestMark(t, ctx, keptId, "synthetic-goodwill-other", ends)
		ended, err = EndReconciledEntitlementForNetworkTransactions(ctx, otherId, SubscriptionMarketApple, []string{"synthetic-goodwill-other"}, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		connect.AssertEqual(t, goodwillTestOpenEnd(ctx, otherId, "synthetic-goodwill-other").IsZero(), true)

		// a scope of a kept and an unkept transaction ends only the unkept one
		mixedId := goodwillTestWindow(t, ctx, "goodwillmodelmixed", "synthetic-goodwill-mixed-kept", ends)
		seedEndWindowTestRows(t, ctx, mixedId, SubscriptionMarketApple, "", "synthetic-goodwill-mixed-ended", server.NowUtc().Add(-2*time.Hour), []endWindowTestRow{
			{endTime: ends.Add(time.Hour), netRevenue: UsdToNanoCents(4.0)},
		})
		goodwillTestMark(t, ctx, mixedId, "synthetic-goodwill-mixed-kept", ends)
		ended, err = EndReconciledEntitlementForNetworkTransactions(ctx, mixedId, SubscriptionMarketApple, []string{"synthetic-goodwill-mixed-kept", "synthetic-goodwill-mixed-ended"}, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		connect.AssertEqual(t, goodwillTestOpenEnd(ctx, mixedId, "synthetic-goodwill-mixed-kept").Equal(ends), true)
		connect.AssertEqual(t, goodwillTestOpenEnd(ctx, mixedId, "synthetic-goodwill-mixed-ended").IsZero(), true)
	})
}

// The latest marker decides: a later marker whose until has passed lifts the
// goodwill, and the window ends as any other. A marker that has run out keeps
// nothing either.
func TestEndReconciledEntitlementGoodwillLatestMarkerDecides(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		ends := server.NowUtc().Add(200 * 24 * time.Hour).Truncate(time.Microsecond)

		liftedId := goodwillTestWindow(t, ctx, "goodwillmodellifted", "synthetic-goodwill-lifted", ends)
		goodwillTestMark(t, ctx, liftedId, "synthetic-goodwill-lifted", ends)
		goodwillTestMark(t, ctx, liftedId, "synthetic-goodwill-lifted", server.NowUtc().Add(-time.Minute))
		var goodwills []*PaymentGoodwill
		server.Tx(ctx, func(tx server.PgTx) {
			goodwills = GetPaymentGoodwillsInTx(tx, ctx, SubscriptionMarketApple, &liftedId, []string{"synthetic-goodwill-lifted"})
		})
		connect.AssertEqual(t, len(goodwills), 1)
		connect.AssertEqual(t, goodwills[0].Until.Before(server.NowUtc()), true)
		connect.AssertEqual(t, goodwills[0].Reason, "synthetic-goodwill")
		ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, liftedId, SubscriptionMarketApple, []string{"synthetic-goodwill-lifted"}, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)

		pastId := goodwillTestWindow(t, ctx, "goodwillmodelpast", "synthetic-goodwill-past", ends)
		goodwillTestMark(t, ctx, pastId, "synthetic-goodwill-past", server.NowUtc().Add(-time.Hour))
		endedNetworkIds := EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, []string{"synthetic-goodwill-past"}, server.NowUtc())
		connect.AssertEqual(t, endedNetworkIds, []server.Id{pastId})
	})
}

// A Google Play window of purchaseToken on a new network, from a day ago to
// ends, with its Pro marker balance, as the credit path writes them.
func goodwillTestPlayWindow(t testing.TB, ctx context.Context, name string, purchaseToken string, ends time.Time) server.Id {
	networkId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	startTime := server.NowUtc().Add(-24 * time.Hour)
	paidEndTime := ends.Add(-24 * time.Hour)
	seedEndWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, purchaseToken, "", startTime, []endWindowTestRow{
		{endTime: ends, paidEndTime: &paidEndTime, netRevenue: UsdToNanoCents(3.5)},
	})
	return networkId
}

// The latest end of the network's open Google Play rows of purchaseToken;
// zero when none is open.
func goodwillTestPlayOpenEnd(ctx context.Context, networkId server.Id, purchaseToken string) time.Time {
	var endTime *time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT max(end_time) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND purchase_token = $3 AND end_time > now()`,
			networkId,
			SubscriptionMarketGoogle,
			purchaseToken,
		).Scan(&endTime))
	})
	if endTime == nil {
		return time.Time{}
	}
	return *endTime
}

// Writes a Play goodwill marker in its own transaction.
func goodwillTestMarkPlay(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string, orderId string, until time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		connect.AssertEqual(t, AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &PaymentGoodwill{
			Store:         SubscriptionMarketGoogle,
			NetworkId:     networkId,
			PurchaseToken: purchaseToken,
			OrderId:       orderId,
			Until:         until,
			Reason:        "synthetic-goodwill",
		}), nil)
	})
}

// A Play marker names its purchase and order, and keeps the purchase's window
// from the purchase-token-scoped ends: the network's (the renewal poll's and
// the reconcile's end of a purchase Play reports over, and the voided order's
// end) and the revocation webhook's on any network. A marker of another
// purchase keeps nothing, and the window ends once the latest marker of its
// order has run out.
func TestEndReconciledEntitlementKeepsAPlayGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		ends := server.NowUtc().Add(20 * 24 * time.Hour).Truncate(time.Microsecond)

		keptToken := "synthetic-goodwill-play-kept"
		keptOrder := "GPA.0000-0000-0000-60006"
		keptId := goodwillTestPlayWindow(t, ctx, "goodwillmodelplaykept", keptToken, ends)
		goodwillTestMarkPlay(t, ctx, keptId, keptToken, keptOrder, ends)
		UpdateProNetwork(ctx, keptId)
		var goodwills []*PaymentGoodwill
		server.Tx(ctx, func(tx server.PgTx) {
			goodwills = GetPlayPaymentGoodwillsInTx(tx, ctx, &keptId, keptToken)
		})
		connect.AssertEqual(t, len(goodwills), 1)
		connect.AssertEqual(t, goodwills[0].OrderId, keptOrder)
		connect.AssertEqual(t, goodwills[0].PurchaseToken, keptToken)
		connect.AssertEqual(t, goodwills[0].TransactionId, "")

		ended, err := EndReconciledEntitlementForNetworkPurchaseToken(ctx, keptId, SubscriptionMarketGoogle, keptToken, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)
		connect.AssertEqual(t, len(EndReconciledEntitlementForPurchaseToken(ctx, SubscriptionMarketGoogle, keptToken, server.NowUtc())), 0)
		voidEnded, err := EndVoidedPlayPurchaseInConn(nil, ctx, keptId, keptToken, &PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     SubscriptionMarketGoogle,
			NetworkId: &keptId,
			Action:    PaymentReconcileActionRefunded,
			Evidence:  keptOrder,
			Details:   map[string]any{"purchase_token": keptToken, "ended": true},
		}, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, voidEnded, false)
		connect.AssertEqual(t, PlayOrderVoidedInConn(nil, ctx, keptOrder), true)
		connect.AssertEqual(t, goodwillTestPlayOpenEnd(ctx, keptId, keptToken).Equal(ends), true)
		connect.AssertEqual(t, IsProNetwork(ctx, keptId), true)

		// a marker of another purchase keeps nothing of this one
		otherToken := "synthetic-goodwill-play-other"
		otherId := goodwillTestPlayWindow(t, ctx, "goodwillmodelplayother", otherToken, ends)
		goodwillTestMarkPlay(t, ctx, otherId, "synthetic-goodwill-play-third", "GPA.0000-0000-0000-60007", ends)
		ended, err = EndReconciledEntitlementForNetworkPurchaseToken(ctx, otherId, SubscriptionMarketGoogle, otherToken, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		connect.AssertEqual(t, goodwillTestPlayOpenEnd(ctx, otherId, otherToken).IsZero(), true)

		// the latest marker of the order lifts it, and the window ends
		goodwillTestMarkPlay(t, ctx, keptId, keptToken, keptOrder, server.NowUtc().Add(-time.Minute))
		endedNetworkIds := EndReconciledEntitlementForPurchaseToken(ctx, SubscriptionMarketGoogle, keptToken, server.NowUtc())
		connect.AssertEqual(t, endedNetworkIds, []server.Id{keptId})
		connect.AssertEqual(t, goodwillTestPlayOpenEnd(ctx, keptId, keptToken).IsZero(), true)
	})
}
