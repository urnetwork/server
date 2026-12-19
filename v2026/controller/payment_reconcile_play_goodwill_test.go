package controller

// A Google Play window pinned by a goodwill marker (model/payment_goodwill_model.go)
// survives every purchase-token-scoped end: the Play refund leg and the voided
// purchase notification, the revocation webhook, and the renewal poll's end of
// a purchase Play reports over. Play's ends name the purchase, never a
// transaction, so a marker keyed on a transaction id could not pin a Play
// window, and each of these ended it (owner, 2026-12-10: "Extend to Play",
// keyed on the purchase token and order). Every purchase and order is
// synthetic; the store API is the fake of play_webhook_test.go.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Writes a Play goodwill marker as bringyourctl payments goodwill stores it:
// action goodwill of store google, the order that paid the window as its
// evidence, and the purchase token, the time it holds until and a reason in
// its details. Written as the row, so the test holds the stored shape.
func playGoodwillTestMark(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string, orderId string, until time.Time) {
	connect.AssertEqual(t, model.AddPaymentReconciliationEvent(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketGoogle,
		NetworkId: &networkId,
		Action:    model.PaymentReconcileActionGoodwill,
		Evidence:  orderId,
		Details: map[string]any{
			"until":          until.UTC().Format(time.RFC3339Nano),
			"reason":         "synthetic-goodwill",
			"purchase_token": purchaseToken,
		},
	}), nil)
}

// The latest end of the purchase's supporter windows on the network.
func playGoodwillTestWindowEnd(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string) time.Time {
	endTimes := renewalEndTimesForToken(ctx, networkId, model.SubscriptionMarketGoogle, purchaseToken)
	if len(endTimes) == 0 {
		t.Fatalf("no window of %s", purchaseToken)
	}
	return endTimes[len(endTimes)-1]
}

// Whether the order's void record says a goodwill marker kept the purchase.
func playGoodwillTestVoidKept(ctx context.Context, orderId string) (kept bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT EXISTS (
				SELECT 1 FROM payment_reconciliation_event
				WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
				  AND details LIKE '%"goodwill":true%'
			)
			`,
			model.SubscriptionMarketGoogle,
			model.PaymentReconcileActionRefunded,
			orderId,
		).Scan(&kept))
	})
	return
}

// Play voided the order that paid for a pinned window. The refund leg records
// the order voided and keeps the window and its Pro; its record says the
// marker kept it. Before the fix the leg ended the window.
func TestPaymentReconcilePlayVoidedKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-goodwill-voided"
		orderId := "GPA.0000-0000-0000-70007"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playgoodwillvoided", purchaseToken, orderId)
		windowEnd := playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken)
		playGoodwillTestMark(t, ctx, networkId, purchaseToken, orderId, windowEnd)
		playEnv.voidedPurchases = []map[string]any{{
			"kind":             "androidpublisher#voidedPurchase",
			"purchaseToken":    purchaseToken,
			"orderId":          orderId,
			"voidedTimeMillis": fmt.Sprintf("%d", server.NowUtc().UnixMilli()),
			"voidedSource":     2,
			"voidedReason":     0,
		}}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 1)
		connect.AssertEqual(t, playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken).Equal(windowEnd), true)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)
		connect.AssertEqual(t, playGoodwillTestVoidKept(ctx, orderId), true)
	})
}

// Play's voided purchase notification for the order that paid for a pinned
// window keeps it, as the leg does. Before the fix it ended the window at
// once.
func TestPlayWebhookVoidedPurchaseKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-goodwill-voided-webhook"
		orderId := "GPA.0000-0000-0000-70008"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playgoodwillvoidedwebhook", purchaseToken, orderId)
		windowEnd := playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken)
		playGoodwillTestMark(t, ctx, networkId, purchaseToken, orderId, windowEnd)
		data, err := json.Marshal(&PlayRtdnMessage{
			Version:     "1.0",
			PackageName: playEnv.packageName,
			VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{
				PurchaseToken: purchaseToken,
				OrderId:       orderId,
				ProductType:   1,
				RefundType:    1,
			},
		})
		connect.AssertEqual(t, err, nil)

		_, err = PlayWebhook(
			&PlayWebhookArgs{Message: &PlayWebhookMessage{Data: base64.StdEncoding.EncodeToString(data)}},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 1)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)
	})
}

// Play revoked a pinned purchase and then reports it over. The revocation
// webhook and the renewal poll's end of the expired purchase both keep the
// window and its Pro, which runs to its own end. Before the fix the revocation
// ended it.
func TestPlayWebhookRevokedKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-goodwill-revoked"
		orderId := "GPA.0000-0000-0000-70009"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playgoodwillrevoked", purchaseToken, orderId)
		windowEnd := playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken)
		playGoodwillTestMark(t, ctx, networkId, purchaseToken, orderId, windowEnd)

		playEnv.subscriptions[purchaseToken].SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		_, err := PlayWebhook(
			playWebhookArgsWithType(t, playEnv, "supporter_monthly", purchaseToken, playRtdnNotificationTypeRevoked),
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 1)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		connect.AssertEqual(
			t,
			countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketGoogle, model.PaymentReconcileActionRevoked, purchaseToken),
			0,
		)

		poll, err := PlaySubscriptionRenewal(&PlaySubscriptionRenewalArgs{
			NetworkId:      networkId,
			PackageName:    playEnv.packageName,
			SubscriptionId: "supporter_monthly",
			PurchaseToken:  purchaseToken,
		}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, poll.Terminal, true)
		connect.AssertEqual(t, poll.EntitlementEnded, false)
		connect.AssertEqual(t, playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken).Equal(windowEnd), true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
	})
}
