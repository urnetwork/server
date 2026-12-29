package controller

// Google Play purchases with no account identifiers, reported by the
// customer's signed-in app (owner 2026-12-08, "Yes, bind via signed-in app";
// play_purchase_binding_controller.go), against the test database. A
// subscription bought on the Play Store's own pages, or with a Play promo
// code, names no network, and the verify endpoint refused it unless it used
// the welcome offer: the customer paid and got no Pro, and the data plan
// bought that way got no data (class X of factury support/pro-uncredited-1208).
// These drive the real VerifyPlayPurchase and PlayWebhook against the fake
// Android Publisher API (play_webhook_test.go). The hermetic tests in
// play_purchase_binding_test.go pin the rules without a database.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

var playSignedInBindingTestSkus = map[string]*Sku{
	"supporter_monthly": {
		FeeFraction:    0.15,
		PriceAmountUsd: 5.0,
		Supporter:      true,
	},
	"monthly_transfer_synthetic": {
		FeeFraction:                   0.15,
		PriceAmountUsd:                10.0,
		BalanceByteCountHumanReadable: "100GiB",
		Supporter:                     false,
	},
}

// A purchase as Play reports one bought outside the app's billing flow: no
// account identifiers.
func playSignedInBindingTestSubscription(productId string, startTime time.Time, expiryTime time.Time, orderId string) *PlaySubscription {
	return &PlaySubscription{
		LineItems: []*PlaySubscriptionPurchaseLineItem{
			{
				ProductId:  productId,
				ExpiryTime: expiryTime.UTC().Format(time.RFC3339),
			},
		},
		StartTime:            startTime.UTC().Format(time.RFC3339),
		SubscriptionState:    "SUBSCRIPTION_STATE_ACTIVE",
		AcknowledgementState: "ACKNOWLEDGEMENT_STATE_PENDING",
		LatestOrderId:        orderId,
	}
}

func playSignedInBindingTestReport(t testing.TB, clientSession *session.ClientSession, productId string, purchaseToken string) string {
	t.Helper()
	result, err := VerifyPlayPurchase(
		&VerifyPlayPurchaseArgs{
			ProductId:     productId,
			PurchaseToken: purchaseToken,
		},
		clientSession,
	)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

// The binding of a token: its network, its offer, and how many rows.
func playSignedInBindingTestBinding(t testing.TB, ctx context.Context, purchaseToken string) (networkId server.Id, offer string, rowCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_id, offer FROM play_purchase_binding WHERE purchase_token = $1`,
			purchaseToken,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&networkId, &offer))
				rowCount += 1
			}
		})
	})
	return
}

// The support records of a token: their network and details.
func playSignedInBindingTestUnfulfillable(t testing.TB, ctx context.Context, purchaseToken string) (networkIds []server.Id, detailsList []map[string]any) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, details
				FROM payment_reconciliation_event
				WHERE store = $1 AND action = $2 AND evidence = $3
				ORDER BY event_time ASC
			`,
			model.SubscriptionMarketGoogle,
			model.PaymentReconcileActionCreditUnfulfillable,
			purchaseToken,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId *server.Id
				var detailsJson *string
				server.Raise(result.Scan(&networkId, &detailsJson))
				if networkId != nil {
					networkIds = append(networkIds, *networkId)
				}
				details := map[string]any{}
				if detailsJson != nil {
					server.Raise(json.Unmarshal([]byte(*detailsJson), &details))
				}
				detailsList = append(detailsList, details)
			}
		})
	})
	return
}

// The defect: a UR Pro subscription bought on the Play Store's subscription
// page, reported by the customer's signed-in app, was refused. It is bound to
// the reporting network and credited (Pro now), its next month's renewal the
// RTDN webhook delivers credits the same network through the binding, and
// another network's report answers wrong_network, moves nothing, and is
// recorded once for support.
func TestVerifyPlayUnlinkedPurchaseBindsToTheSignedInNetworkDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		env := newPlayWebhookTestEnv(t, playSignedInBindingTestSkus)
		clientSession, networkId := verifyTestSession(ctx, t, "playsignedin")
		otherSession, otherNetworkId := verifyTestSession(ctx, t, "playsignedinother")

		now := server.NowUtc()
		purchaseToken := "play-signed-in-" + server.NewId().String()
		env.subscriptions[purchaseToken] = playSignedInBindingTestSubscription(
			"supporter_monthly",
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
			"GPA.0000-0000-0000-00001",
		)

		connect.AssertEqual(t, playSignedInBindingTestReport(t, clientSession, "supporter_monthly", purchaseToken), VerifyPurchaseStatusCredited)
		boundNetworkId, offer, rowCount := playSignedInBindingTestBinding(t, ctx, purchaseToken)
		connect.AssertEqual(t, rowCount, 1)
		connect.AssertEqual(t, boundNetworkId, networkId)
		connect.AssertEqual(t, offer, model.PlayPurchaseBindingSignedInReport)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketGoogle), 1)

		// a replay credits nothing twice
		connect.AssertEqual(t, playSignedInBindingTestReport(t, clientSession, "supporter_monthly", purchaseToken), VerifyPurchaseStatusAlreadyCredited)

		// another account on the same device reports it: never moved
		for range 3 {
			connect.AssertEqual(t, playSignedInBindingTestReport(t, otherSession, "supporter_monthly", purchaseToken), VerifyPurchaseStatusWrongNetwork)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, otherNetworkId)), 0)
		networkIds, detailsList := playSignedInBindingTestUnfulfillable(t, ctx, purchaseToken)
		connect.AssertEqual(t, networkIds, []server.Id{otherNetworkId})
		connect.AssertEqual(t, detailsList[0]["reason"], "bound_to_another_network")
		connect.AssertEqual(t, detailsList[0]["bound_network"], networkId.String())

		// the next month: Play charges and the RTDN names no network; the
		// binding does
		renewed := playSignedInBindingTestSubscription(
			"supporter_monthly",
			now.Add(-time.Hour),
			now.Add(60*24*time.Hour),
			"GPA.0000-0000-0000-00001..0",
		)
		renewed.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		env.subscriptions[purchaseToken] = renewed
		webhookSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId()})
		_, err := PlayWebhook(env.webhookArgs(t, "supporter_monthly", purchaseToken), webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, playSignedInBindingTestRenewalRows(t, ctx, networkId, purchaseToken), 2)
		connect.AssertEqual(t, playSignedInBindingTestRenewalRows(t, ctx, otherNetworkId, purchaseToken), 0)
	})
}

// The supporter renewal rows of a purchase token on a network.
func playSignedInBindingTestRenewalRows(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string) (rowCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1 AND purchase_token = $2 AND market = $3 AND 0 < net_revenue_nano_cents`,
			networkId,
			purchaseToken,
			model.SubscriptionMarketGoogle,
		).Scan(&rowCount))
	})
	return
}

// A data plan bought outside the app's billing flow (a 2024 data plan still
// renews this way with no account) binds like UR Pro: the reporting network
// gets the plan's data, and no Pro.
func TestVerifyPlayUnlinkedDataPlanBindsToTheSignedInNetworkDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayWebhookTestEnv(t, playSignedInBindingTestSkus)
		clientSession, networkId := verifyTestSession(ctx, t, "playsignedindata")

		now := server.NowUtc()
		purchaseToken := "play-signed-in-data-" + server.NewId().String()
		env.subscriptions[purchaseToken] = playSignedInBindingTestSubscription(
			"monthly_transfer_synthetic",
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
			"GPA.0000-0000-0000-00002",
		)

		connect.AssertEqual(t, playSignedInBindingTestReport(t, clientSession, "monthly_transfer_synthetic", purchaseToken), VerifyPurchaseStatusCredited)
		boundNetworkId, offer, rowCount := playSignedInBindingTestBinding(t, ctx, purchaseToken)
		connect.AssertEqual(t, rowCount, 1)
		connect.AssertEqual(t, boundNetworkId, networkId)
		connect.AssertEqual(t, offer, model.PlayPurchaseBindingSignedInReport)

		var dataBytes model.ByteCount
		var proBalances int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT COALESCE(SUM(start_balance_byte_count), 0), COUNT(*) FILTER (WHERE pro)
					FROM transfer_balance
					WHERE network_id = $1 AND purchase_token = $2 AND $3 < end_time
				`,
				networkId,
				purchaseToken,
				server.NowUtc(),
			).Scan(&dataBytes, &proBalances))
		})
		connect.AssertEqual(t, dataBytes, 100*model.Gib)
		connect.AssertEqual(t, proBalances, 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		connect.AssertEqual(t, playSignedInBindingTestReport(t, clientSession, "monthly_transfer_synthetic", purchaseToken), VerifyPurchaseStatusAlreadyCredited)
	})
}
