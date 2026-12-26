package controller

// The Google Play refund leg (payment_reconcile_play_voided.go): an order Play
// voided ends the window it paid for, and the credit gate never credits that
// window again while Play still reports the purchase active. Before the leg a
// refund without a revocation, a chargeback, or a refund Google made on its
// own left the network Pro for the whole window: the renewal leg ends a
// purchase only once Play reports it over (owner, 2026-12-09: "Fix our
// reconciliation to remove subs that have been refunded").

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A Play environment with the reconcile's Play store on, and a network with
// one supporter purchase credited through the renewal path, its line item's
// latest successful order orderId.
func playVoidedTestPurchase(
	t testing.TB,
	ctx context.Context,
	name string,
	purchaseToken string,
	orderId string,
) (*playWebhookTestEnv, server.Id) {
	setPlayTestProcessEnv(t)
	playEnv := newPlayWebhookTestEnv(t, playRevokeTestSupporterSkus())
	previousHasCredentials := playReconcileHasCredentials
	playReconcileHasCredentials = func() bool { return true }
	t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	now := server.NowUtc()
	sub := playTestSubscription(networkId, "supporter_monthly", now.Add(-2*24*time.Hour), now.Add(28*24*time.Hour))
	sub.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	sub.LineItems[0].LatestSuccessfulOrderId = orderId
	sub.LatestOrderId = orderId
	playEnv.subscriptions[purchaseToken] = sub
	result, err := PlaySubscriptionRenewal(&PlaySubscriptionRenewalArgs{
		NetworkId:      networkId,
		PackageName:    playEnv.packageName,
		SubscriptionId: "supporter_monthly",
		PurchaseToken:  purchaseToken,
	}, session.Testing_CreateClientSession(ctx, nil))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Renewed, true)
	connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
	return playEnv, networkId
}

// The supporter windows of the purchase open at now.
func playVoidedTestOpenWindows(ctx context.Context, networkId server.Id, purchaseToken string) int {
	open := 0
	now := server.NowUtc()
	for _, endTime := range renewalEndTimesForToken(ctx, networkId, model.SubscriptionMarketGoogle, purchaseToken) {
		if now.Before(endTime) {
			open += 1
		}
	}
	return open
}

// Play refunded the order that paid for the open window and kept the purchase
// active, as a refund without a revocation does. The run ends the window and
// records the order voided; the next run and the renewal poll, which still
// read the purchase active with that order, credit nothing and hold nothing.
// Before the leg the window stayed open; with an end and no record, the next
// poll credited it afresh, since an ended window leaves the purchase's credit
// history.
func TestPaymentReconcilePlayVoidedEndsRefundedWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-voided-refunded"
		orderId := "GPA.0000-0000-0000-10001"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playvoidedrefund", purchaseToken, orderId)
		playEnv.voidedPurchases = []map[string]any{{
			"kind":             "androidpublisher#voidedPurchase",
			"purchaseToken":    purchaseToken,
			"orderId":          orderId,
			"voidedTimeMillis": fmt.Sprintf("%d", server.NowUtc().UnixMilli()),
			"voidedSource":     1,
			"voidedReason":     1,
		}}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)

		again, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Errors, 0)
		connect.AssertEqual(t, again.Credited, 0)
		connect.AssertEqual(t, again.Ended, 0)
		poll, err := PlaySubscriptionRenewal(&PlaySubscriptionRenewalArgs{
			NetworkId:      networkId,
			PackageName:    playEnv.packageName,
			SubscriptionId: "supporter_monthly",
			PurchaseToken:  purchaseToken,
		}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, poll.Renewed, false)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)

		// the next renewal is a new order: the gate credits it as usual
		renewed := playEnv.subscriptions[purchaseToken]
		renewed.LineItems[0].ExpiryTime = server.NowUtc().Add(58 * 24 * time.Hour).UTC().Format(time.RFC3339)
		renewed.LineItems[0].LatestSuccessfulOrderId = "GPA.0000-0000-0000-10001..0"
		renewed.LatestOrderId = "GPA.0000-0000-0000-10001..0"
		next, err := PlaySubscriptionRenewal(&PlaySubscriptionRenewalArgs{
			NetworkId:      networkId,
			PackageName:    playEnv.packageName,
			SubscriptionId: "supporter_monthly",
			PurchaseToken:  purchaseToken,
		}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, next.Renewed, true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
	})
}

// An earlier order of the purchase voided while a later order paid for the
// open window: the window is kept, and the order is recorded for the operator.
func TestPaymentReconcilePlayVoidedKeepsWindowALaterOrderPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-voided-earlier"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playvoidedearlier", purchaseToken, "GPA.0000-0000-0000-20002..1")
		playEnv.voidedPurchases = []map[string]any{{
			"kind":             "androidpublisher#voidedPurchase",
			"purchaseToken":    purchaseToken,
			"orderId":          "GPA.0000-0000-0000-20002..0",
			"voidedTimeMillis": fmt.Sprintf("%d", server.NowUtc().UnixMilli()),
			"voidedSource":     0,
			"voidedReason":     1,
		}}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 1)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, "GPA.0000-0000-0000-20002..0"), true)
	})
}

// Play's voided purchase notification ends the window at once, as the leg
// would, and a redelivery does nothing more.
func TestPlayWebhookVoidedPurchaseEndsRefundedWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-voided-webhook"
		orderId := "GPA.0000-0000-0000-30003"
		playEnv, networkId := playVoidedTestPurchase(t, ctx, "playvoidedwebhook", purchaseToken, orderId)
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
		args := &PlayWebhookArgs{Message: &PlayWebhookMessage{Data: base64.StdEncoding.EncodeToString(data)}}

		for range 2 {
			_, err = PlayWebhook(args, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 0)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
		}
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)
	})
}

// A Play environment with the reconcile's Play store on, selling the poll
// tests' products (play_subscription_renewal_poll_test.go), and a network
// with one data plan purchase credited through the renewal path, its line
// item's latest successful order orderId.
func playVoidedTestDataPlan(
	t testing.TB,
	ctx context.Context,
	name string,
	purchaseToken string,
	orderId string,
) (*playWebhookTestEnv, server.Id) {
	setPlayTestProcessEnv(t)
	playEnv := newPlayPollTestEnv(t)
	previousHasCredentials := playReconcileHasCredentials
	playReconcileHasCredentials = func() bool { return true }
	t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

	networkId := newPlayPollTestNetwork(ctx, name)
	now := server.NowUtc()
	sub := playTestSubscription(networkId, playPollTestDataProductId, now.Add(-2*24*time.Hour), now.Add(28*24*time.Hour))
	sub.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	sub.LineItems[0].LatestSuccessfulOrderId = orderId
	sub.LatestOrderId = orderId
	playEnv.subscriptions[purchaseToken] = sub
	result, err := PlaySubscriptionRenewal(
		playVoidedTestDataPlanPollArgs(networkId, playEnv.packageName, purchaseToken),
		session.Testing_CreateClientSession(ctx, nil),
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Renewed, true)
	connect.AssertEqual(t, playVoidedTestOpenDataWindows(ctx, networkId, purchaseToken), 1)
	connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
	return playEnv, networkId
}

// The renewal poll of the data plan purchase.
func playVoidedTestDataPlanPollArgs(networkId server.Id, packageName string, purchaseToken string) *PlaySubscriptionRenewalArgs {
	return &PlaySubscriptionRenewalArgs{
		NetworkId:      networkId,
		PackageName:    packageName,
		SubscriptionId: playPollTestDataProductId,
		PurchaseToken:  purchaseToken,
	}
}

// The data windows of the purchase open at now: its balances with data and no
// Pro.
func playVoidedTestOpenDataWindows(ctx context.Context, networkId server.Id, purchaseToken string) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT count(*)
			FROM transfer_balance
			WHERE network_id = $1
			  AND purchase_token = $2
			  AND NOT pro
			  AND 0 < start_balance_byte_count
			  AND start_time <= $3
			  AND $3 < end_time
			`,
			networkId,
			purchaseToken,
			server.NowUtc(),
		).Scan(&count))
	})
	return
}

// Play refunded the order that paid for a data plan's open window and kept the
// purchase active. The run ends the data window and records the order voided;
// the next run and the renewal poll, which still read the purchase active with
// that order, credit nothing. Before the fix the order was only recorded
// (owner, 2026-12-10: "End it now"), and the refunded data window ran to its
// end.
func TestPaymentReconcilePlayVoidedEndsDataPlanWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-voided-data-plan"
		orderId := "GPA.0000-0000-0000-40004"
		playEnv, networkId := playVoidedTestDataPlan(t, ctx, "playvoideddataplan", purchaseToken, orderId)
		playEnv.voidedPurchases = []map[string]any{{
			"kind":             "androidpublisher#voidedPurchase",
			"purchaseToken":    purchaseToken,
			"orderId":          orderId,
			"voidedTimeMillis": fmt.Sprintf("%d", server.NowUtc().UnixMilli()),
			"voidedSource":     1,
			"voidedReason":     1,
		}}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, playVoidedTestOpenDataWindows(ctx, networkId, purchaseToken), 0)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)

		again, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Errors, 0)
		connect.AssertEqual(t, again.Credited, 0)
		connect.AssertEqual(t, again.Ended, 0)
		poll, err := PlaySubscriptionRenewal(
			playVoidedTestDataPlanPollArgs(networkId, playEnv.packageName, purchaseToken),
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, poll.Renewed, false)
		connect.AssertEqual(t, playVoidedTestOpenDataWindows(ctx, networkId, purchaseToken), 0)
	})
}

// Play's voided purchase notification ends a data plan's refunded window at
// once, as the leg would; a redelivery does nothing more, and the next poll
// credits nothing.
func TestPlayWebhookVoidedPurchaseEndsDataPlanWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		purchaseToken := "play-voided-data-plan-webhook"
		orderId := "GPA.0000-0000-0000-50005"
		playEnv, networkId := playVoidedTestDataPlan(t, ctx, "playvoideddataplanwebhook", purchaseToken, orderId)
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
		args := &PlayWebhookArgs{Message: &PlayWebhookMessage{Data: base64.StdEncoding.EncodeToString(data)}}

		for range 2 {
			_, err = PlayWebhook(args, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, playVoidedTestOpenDataWindows(ctx, networkId, purchaseToken), 0)
		}
		connect.AssertEqual(t, model.PlayOrderVoidedInConn(nil, ctx, orderId), true)

		poll, err := PlaySubscriptionRenewal(
			playVoidedTestDataPlanPollArgs(networkId, playEnv.packageName, purchaseToken),
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, poll.Renewed, false)
		connect.AssertEqual(t, playVoidedTestOpenDataWindows(ctx, networkId, purchaseToken), 0)
	})
}
