package controller

// The App Store subscription move of an account that is gone (support inbox
// 2489; apple_subscription_move_controller.go) against the test database: the
// deletion's own record, the guest nobody can reach, the restore that moves
// the paid window, the renewal webhook after the move, and the refusals that
// stay. The hermetic tests in
// apple_subscription_move_test.go pin the rules without a database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func appleMoveDbClaims(tokenNetworkId server.Id, originalTransactionId string, transactionId string, purchase time.Time) map[string]any {
	return map[string]any{
		"appAccountToken":       tokenNetworkId.String(),
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             "supporter_monthly_26",
		"purchaseDate":          float64(purchase.UnixMilli()),
		"expiresDate":           float64(purchase.Add(30 * 24 * time.Hour).UnixMilli()),
		"price":                 float64(4990),
		"currency":              "USD",
	}
}

func TestAppleRestoreMovesDeletedAccountSubscriptionDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		appleMoveDbLedgerStart(ctx, now.Add(-90*24*time.Hour))

		// the account the subscription was bought for, credited, then deleted
		// inside its paid period
		deletedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, deletedNetworkId, "applemovedeleted", server.NewId())
		originalTransactionId := "apple-move-orig-" + server.NewId().String()
		firstTransactionId := "apple-move-1-" + server.NewId().String()
		firstClaims := appleMoveDbClaims(deletedNetworkId, originalTransactionId, firstTransactionId, now.Add(-time.Hour))
		processed, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "SUBSCRIBED",
			Subtype:          "INITIAL_BUY",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  firstClaims,
		}, products)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)

		removal := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
			AppleTransactionIds: []string{firstTransactionId},
		}).Outcome
		connect.AssertEqual(t, removal.Outcome, model.RemoveNetworkRemoved)
		connect.AssertEqual(t, model.IsNetworkDeleted(ctx, deletedNetworkId), true)

		// the owner restores it from their new account: the rest of the paid
		// window moves there, and the deleted account's window ends
		clientSession, networkId := verifyTestSession(ctx, t, "applemovenew")
		result, err := VerifyAppleTransactionClaims(firstClaims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 0)
		connect.AssertEqual(
			t,
			countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionSubscriptionMoved, originalTransactionId),
			1,
		)

		// the same proof again: nothing moves or opens twice
		result, err = VerifyAppleTransactionClaims(firstClaims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)

		// another live account stays refused
		otherSession, otherNetworkId := verifyTestSession(ctx, t, "applemoveother")
		result, err = VerifyAppleTransactionClaims(firstClaims, products, otherSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), false)

		// the next renewal names the deleted account and credits the new one
		secondTransactionId := "apple-move-2-" + server.NewId().String()
		processed, err = ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "DID_RENEW",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  appleMoveDbClaims(deletedNetworkId, originalTransactionId, secondTransactionId, now),
		}, products)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, secondTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
	})
}

func TestAppleRestoreKeepsLiveAndUnrecordedAccountsPurchasesDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		clientSession, networkId := verifyTestSession(ctx, t, "applemovekeep")

		// a live account's purchase
		liveNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, liveNetworkId, "applemovelive", server.NewId())
		claims := appleMoveDbClaims(liveNetworkId, "apple-move-live-"+server.NewId().String(), "apple-move-live-tx-"+server.NewId().String(), now.Add(-time.Hour))
		result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusWrongNetwork)

		// a network that is not found but has no deletion record
		claims = appleMoveDbClaims(server.NewId(), "apple-move-unknown-"+server.NewId().String(), "apple-move-unknown-tx-"+server.NewId().String(), now.Add(-time.Hour))
		result, err = VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusWrongNetwork)

		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 0)
	})
}

// Apple refunds a purchase, and then its account is deleted. The proof the app still
// holds is from before the refund and says nothing of it, so the restore finds no
// window to move and opens none: the move opened the refunded period again.
func TestAppleRestoreAfterARefundOpensNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)

		deletedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, deletedNetworkId, "applemoverefund", server.NewId())
		transactionId := "apple-move-refund-1-" + server.NewId().String()
		claims := appleMoveDbClaims(deletedNetworkId, "apple-move-refund-"+server.NewId().String(), transactionId, now.Add(-time.Hour))
		notify := func(notificationType string) {
			_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
				NotificationType: notificationType,
				NotificationUUID: server.NewId().String(),
				SignedDate:       now.UnixMilli(),
				TransactionInfo:  claims,
			}, products)
			connect.AssertEqual(t, err, nil)
		}
		notify("SUBSCRIBED")
		connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 1)
		notify("REFUND")
		connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 0)
		removal := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{})
		connect.AssertEqual(t, removal.Outcome, model.RemoveNetworkRemoved)

		clientSession, networkId := verifyTestSession(ctx, t, "applemoverefunded")
		result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
	})
}

// appleMoveDbGuest is a guest nobody can reach: made 40 days before now, with no
// sign-in and no device signed in.
func appleMoveDbGuest(ctx context.Context, now time.Time) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network SET create_time = $2 WHERE network_id = $1`,
			networkId, now.Add(-40*24*time.Hour),
		))
	})
	return
}

// The App Store plan of a guest nobody can reach, from the purchase to the renewal
// after the move. The guest's row stays, so everything that resolved a move by the
// token's network being gone has to follow this one too: the next renewal went back
// to the guest.
func TestAppleRestoreMovesUnreachableGuestSubscriptionDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		appleMoveDbLedgerStart(ctx, now.Add(-90*24*time.Hour))

		guestNetworkId, guestUserId := appleMoveDbGuest(ctx, now)
		originalTransactionId := "apple-guest-orig-" + server.NewId().String()
		firstTransactionId := "apple-guest-1-" + server.NewId().String()
		claims := appleMoveDbClaims(guestNetworkId, originalTransactionId, firstTransactionId, now.Add(-20*24*time.Hour))
		processed, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "SUBSCRIBED",
			Subtype:          "INITIAL_BUY",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  claims,
		}, products)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), true)

		// while a device is signed in to it, the plan is the guest's
		clientSession, networkId := verifyTestSession(ctx, t, "appleguestnew")
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, guestNetworkId, server.NewId(), clientId, "test", "test")
		result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		// the phone is gone
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET active = false, auth_time = $2, deactivate_time = $3 WHERE client_id = $1`,
				clientId, now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour),
			))
		})
		result, err = VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, guestNetworkId, model.SubscriptionMarketApple), 0)
		connect.AssertEqual(
			t,
			countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionSubscriptionMoved, originalTransactionId),
			1,
		)

		// the renewal names the guest, which still exists
		renewalTransactionId := "apple-guest-2-" + server.NewId().String()
		processed, err = ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "DID_RENEW",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  appleMoveDbClaims(guestNetworkId, originalTransactionId, renewalTransactionId, now),
		}, products)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		creditedNetworkId, _ := model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, creditedNetworkId, networkId)

		// the guest's own report does not take it back
		guestSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: guestNetworkId, UserId: guestUserId})
		result, err = VerifyAppleTransactionClaims(claims, products, guestSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusWrongNetwork)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), false)
	})
}

// appleMoveDbCreditBeforeLedger is a credit of the handler that kept no ledger: its
// window names the app transaction and starts when the notification was handled.
func appleMoveDbCreditBeforeLedger(ctx context.Context, networkId server.Id, appTransactionId string, startTime time.Time, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            endTime,
			NetRevenue:         model.UsdToNanoCents(3.5),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      appTransactionId,
		}))
		model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
			NetworkId:         networkId,
			StartTime:         startTime,
			EndTime:           endTime,
			SubsidyNetRevenue: model.UsdToNanoCents(3.5),
			Pro:               true,
		})
	}, server.TxReadCommitted)
	model.UpdateProNetwork(ctx, networkId)
}

// appleMoveDbEndedCreditBeforeLedger is such a credit whose window was ended an hour
// before now.
func appleMoveDbEndedCreditBeforeLedger(t testing.TB, ctx context.Context, networkId server.Id, appTransactionId string, startTime time.Time, endTime time.Time, now time.Time) {
	appleMoveDbCreditBeforeLedger(ctx, networkId, appTransactionId, startTime, endTime)
	ended, err := model.EndReconciledEntitlementForNetworkTransactions(ctx, networkId, model.SubscriptionMarketApple, []string{appTransactionId}, now.Add(-time.Hour))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, ended, true)
	connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
}

// appleMoveDbLedgerStart gives the ledger its first row, at the time: a credit of an
// older purchase may have none.
func appleMoveDbLedgerStart(ctx context.Context, at time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, process_time)
				VALUES ($1, $2, $3, 'supporter_monthly_26', $4)
			`,
			"apple-ledger-start-"+server.NewId().String(), server.NewId(), server.NewId(), at,
		))
	})
}

// appleMoveDbRevenue is what the network's plans were recorded to have paid
func appleMoveDbRevenue(ctx context.Context, networkId server.Id) (total model.NanoCents) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(SUM(net_revenue_nano_cents), 0)::bigint FROM subscription_renewal WHERE network_id = $1`,
			networkId,
		).Scan(&total))
	})
	return
}

// A yearly plan from before 2026-08 was credited by the handler that kept no ledger:
// its window names the app transaction, and no ledger row names the transaction. The
// move must take that window along. Without it, the restore credited the year a
// second time, with its revenue and a sale to post, and the old account kept its Pro.
func TestAppleRestoreMovesAWindowFromBeforeTheLedgerDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)

		guestNetworkId, _ := appleMoveDbGuest(ctx, now)
		transactionId := "apple-before-ledger-" + server.NewId().String()
		appTransactionId := "app-transaction-" + server.NewId().String()
		claims := appleMoveDbClaims(guestNetworkId, "apple-before-ledger-orig-"+server.NewId().String(), transactionId, now.Add(-20*24*time.Hour))
		expiresTime := now.Add(10 * 24 * time.Hour)
		endTime := expiresTime.Truncate(time.Second).Add(SubscriptionGracePeriod)
		appleMoveDbCreditBeforeLedger(ctx, guestNetworkId, appTransactionId, now.Add(-20*24*time.Hour), endTime)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), true)
		revenue := func(networkId server.Id) model.NanoCents {
			return appleMoveDbRevenue(ctx, networkId)
		}

		clientSession, networkId := verifyTestSession(ctx, t, "applebeforeledger")
		result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, guestNetworkId, model.SubscriptionMarketApple), 0)
		connect.AssertEqual(t, revenue(networkId), model.NanoCents(0))
		connect.AssertEqual(t, revenue(guestNetworkId), model.UsdToNanoCents(3.5))

		// the ledger knows the credit from now on, and where it went
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, transactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, guestNetworkId)

		// a refund ends the moved window, and the proof from before the refund
		// opens no other
		_, err = ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "REFUND",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  claims,
		}, products)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		result, err = VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// The window of a credit from before the ledger was ended, and its transaction is
// restored from another account. Nothing in the ledger names that credit, so the
// restore credited the period a second time, with its revenue and a sale to post. No
// payment is credited twice: it opens nothing, and says so to support. The plan still
// moves, and its next renewal is the new account's.
func TestAppleEndedWindowFromBeforeTheLedgerIsNotCreditedAgainDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		purchaseTime := now.Add(-20 * 24 * time.Hour)
		appleMoveDbLedgerStart(ctx, now.Add(-10*24*time.Hour))
		endTime := now.Add(10 * 24 * time.Hour).Truncate(time.Second).Add(SubscriptionGracePeriod)

		guestNetworkId, _ := appleMoveDbGuest(ctx, now)
		appleMoveDbEndedCreditBeforeLedger(t, ctx, guestNetworkId, "app-transaction-"+server.NewId().String(), purchaseTime.Add(time.Minute), endTime, now)
		transactionId := "apple-ended-" + server.NewId().String()
		claims := appleMoveDbClaims(guestNetworkId, "apple-ended-orig-"+server.NewId().String(), transactionId, purchaseTime)
		clientSession, networkId := verifyTestSession(ctx, t, "appleendednew")
		for range 2 {
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
			connect.AssertEqual(t, appleMoveDbRevenue(ctx, networkId), model.NanoCents(0))
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionCreditUnfulfillable, transactionId), 1)
		}

		renewalTransactionId := "apple-ended-renewal-" + server.NewId().String()
		_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "DID_RENEW",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  appleMoveDbClaims(guestNetworkId, claims["originalTransactionId"].(string), renewalTransactionId, now),
		}, products)
		connect.AssertEqual(t, err, nil)
		creditedNetworkId, _ := model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, creditedNetworkId, networkId)
	})
}

// A restore moved a plan from before the ledger, whose window had ended, and credited
// nothing. The payment reconciler undid that within the hour: it asked only the new
// account for an earlier credit, found none, and credited the whole period with its
// revenue, whichever of its two readings of the App Store named the purchase. It
// credits nothing now. The renewal after it is credited to the new account, once.
func TestAppleReconcilerLeavesAMovedPurchaseOfUnknownCreditDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		products := []string{appleHistoryTestMonthly, appleHistoryTestYearly}
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		appleMoveDbLedgerStart(ctx, now.Add(-90*day))
		purchaseTime := now.Add(-200 * day)
		expiresTime := purchaseTime.AddDate(1, 0, 0)

		type movedPlan struct {
			guestNetworkId   server.Id
			networkId        server.Id
			appTransactionId string
			transactionId    string
			list             func(notificationType string, claims map[string]any)
		}
		plans := map[string]*movedPlan{}
		for _, leg := range []string{"history", "renewal"} {
			plan := &movedPlan{
				appTransactionId: "synthetic-moved-app-" + leg,
				transactionId:    "synthetic-moved-" + leg,
			}
			plan.guestNetworkId, _ = appleMoveDbGuest(ctx, now)
			plan.list = func(notificationType string, claims map[string]any) {
				if leg == "history" {
					env.add(t, notificationType, now.Add(-3*time.Hour), claims)
				} else {
					env.setActive(plan.appTransactionId, claims)
				}
			}
			appleMoveDbEndedCreditBeforeLedger(t, ctx, plan.guestNetworkId, plan.appTransactionId, purchaseTime.Add(time.Minute), expiresTime.Truncate(time.Second).Add(SubscriptionGracePeriod), now)
			claims := appleHistoryTestTransaction(t, &plan.guestNetworkId, plan.transactionId, appleHistoryTestYearly, purchaseTime, expiresTime)
			signedClaims, err := appleDecodeJwsPayload(appleTestJws(t, claims))
			connect.AssertEqual(t, err, nil)
			clientSession, networkId := verifyTestSession(ctx, t, "applemovedunknown"+leg)
			plan.networkId = networkId
			result, err := VerifyAppleTransactionClaims(signedClaims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
			plan.list("DID_CHANGE_RENEWAL_STATUS", claims)
			plans[leg] = plan
		}

		for range 2 {
			result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Credited, 0)
			connect.AssertEqual(t, result.Errors, 0)
		}
		for _, plan := range plans {
			_, credited := model.GetAppleTransactionNetworkId(ctx, plan.transactionId)
			connect.AssertEqual(t, credited, false)
			connect.AssertEqual(t, model.IsProNetwork(ctx, plan.networkId), false)
			connect.AssertEqual(t, appleMoveDbRevenue(ctx, plan.networkId), model.NanoCents(0))
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionCreditUnfulfillable, plan.transactionId), 1)

			renewal := appleHistoryTestTransaction(t, &plan.guestNetworkId, plan.transactionId+"-renewed", appleHistoryTestYearly, now.Add(-3*time.Hour), now.AddDate(1, 0, 0))
			renewal["originalTransactionId"] = plan.transactionId
			plan.list("DID_RENEW", renewal)
		}

		for _, credits := range []int{2, 0} {
			result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Credited, credits)
			connect.AssertEqual(t, result.Errors, 0)
		}
		for _, plan := range plans {
			creditedNetworkId, _ := model.GetAppleTransactionNetworkId(ctx, plan.transactionId+"-renewed")
			connect.AssertEqual(t, creditedNetworkId, plan.networkId)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, plan.networkId, model.SubscriptionMarketApple), 1)
			connect.AssertEqual(t, model.IsProNetwork(ctx, plan.networkId), true)
			connect.AssertEqual(t, model.IsProNetwork(ctx, plan.guestNetworkId), false)
		}
	})
}

// The payment reconciler is how a sale that nothing credited is still delivered,
// however old it is. What holds back a purchase that a restore moved holds back no
// other: one from before the ledger, on the account it always was on, is credited
// once, also when that account had another plan within its period, and so is one of a
// subscription whose other purchases moved.
func TestAppleReconcilerCreditsAnOldPurchaseThatNeverMovedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		appleMoveDbLedgerStart(ctx, now.Add(-90*day))
		purchaseTime := now.Add(-200 * day)

		networkIds := map[string]server.Id{}
		for _, name := range []string{"own", "beside-a-move"} {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-never-moved-"+name, server.NewId())
			networkIds["synthetic-never-moved-"+name] = networkId
			env.add(t, "DID_CHANGE_RENEWAL_STATUS", now.Add(-3*time.Hour), appleHistoryTestTransaction(t, &networkId, "synthetic-never-moved-"+name, appleHistoryTestYearly, purchaseTime, purchaseTime.AddDate(1, 0, 0)))
		}
		// a month of another subscription, credited before the ledger and ended
		appleMoveDbCreditBeforeLedger(ctx, networkIds["synthetic-never-moved-own"], "synthetic-never-moved-other-plan", purchaseTime.Add(20*day), purchaseTime.Add(50*day))
		// other accounts' purchases of the same subscription moved
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, model.MoveAppleSubscriptionInTx(tx, ctx, "synthetic-never-moved-beside-a-move", "synthetic-other-purchase", server.NewId(), server.NewId(), nil, now), true)
		}, server.TxReadCommitted)

		for _, credits := range []int{2, 0} {
			result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Credited, credits)
			connect.AssertEqual(t, result.Errors, 0)
		}
		for transactionId, networkId := range networkIds {
			creditedNetworkId, _ := model.GetAppleTransactionNetworkId(ctx, transactionId)
			connect.AssertEqual(t, creditedNetworkId, networkId)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		}
	})
}

// The account a purchase of unknown credit moved from takes it back when the account
// it went to is deleted. The move back credits nothing, and neither does the next
// report, which named the account's own purchase again and was credited as one.
func TestAppleMovedBackPurchaseOfUnknownCreditIsNotCreditedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		purchaseTime := now.Add(-20 * 24 * time.Hour)
		endTime := now.Add(10 * 24 * time.Hour).Truncate(time.Second).Add(SubscriptionGracePeriod)

		guestNetworkId, guestUserId := appleMoveDbGuest(ctx, now)
		appleMoveDbEndedCreditBeforeLedger(t, ctx, guestNetworkId, "app-transaction-"+server.NewId().String(), purchaseTime.Add(time.Minute), endTime, now)
		transactionId := "apple-moved-back-" + server.NewId().String()
		claims := appleMoveDbClaims(guestNetworkId, "apple-moved-back-orig-"+server.NewId().String(), transactionId, purchaseTime)
		clientSession, networkId := verifyTestSession(ctx, t, "applemovedback")
		result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)

		removal := model.RemoveNetworkWithStoreSnapshot(ctx, networkId, nil, &model.RemoveNetworkStoreSnapshot{})
		connect.AssertEqual(t, removal.Outcome, model.RemoveNetworkRemoved)
		guestSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: guestNetworkId, UserId: guestUserId})
		for range 2 {
			result, err := VerifyAppleTransactionClaims(claims, products, guestSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, model.IsProNetwork(ctx, guestNetworkId), false)
			connect.AssertEqual(t, appleMoveDbRevenue(ctx, guestNetworkId), model.UsdToNanoCents(3.5))
		}
		credited, creditedNetworkId, err := appleReconcileCreditTransaction(ctx, claims, products, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, creditedNetworkId, guestNetworkId)
	})
}

// A purchase the ledger was kept for and does not name was never credited. The
// restore that takes it from a guest nobody can reach credits it, once.
func TestAppleRestoreCreditsAnUncreditedPurchaseOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)
		appleMoveDbLedgerStart(ctx, now.Add(-90*24*time.Hour))

		guestNetworkId, _ := appleMoveDbGuest(ctx, now)
		claims := appleMoveDbClaims(guestNetworkId, "apple-uncredited-orig-"+server.NewId().String(), "apple-uncredited-"+server.NewId().String(), now.Add(-20*24*time.Hour))
		clientSession, networkId := verifyTestSession(ctx, t, "appleuncredited")
		for _, status := range []string{VerifyPurchaseStatusCredited, VerifyPurchaseStatusAlreadyCredited} {
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, status)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
		}
	})
}

// Support keeps a plan's window with a goodwill marker, and the plan then moves. The
// old account's window was kept by the marker while the new account's opened, so one
// payment gave Pro twice. The days were given to the person, for this plan: window
// and marker go to the account the plan moves to, and nothing stays behind.
func TestAppleRestoreMovesAGoodwillWindowOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Millisecond)

		for _, deleted := range []bool{false, true} {
			guestNetworkId, _ := appleMoveDbGuest(ctx, now)
			transactionId := "apple-goodwill-" + server.NewId().String()
			claims := appleMoveDbClaims(guestNetworkId, "apple-goodwill-orig-"+server.NewId().String(), transactionId, now.Add(-20*24*time.Hour))
			notify := func(notificationType string) {
				_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
					NotificationType: notificationType,
					NotificationUUID: server.NewId().String(),
					SignedDate:       now.UnixMilli(),
					TransactionInfo:  claims,
				}, products)
				connect.AssertEqual(t, err, nil)
			}
			notify("SUBSCRIBED")
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(model.AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &model.PaymentGoodwill{
					Store:         model.SubscriptionMarketApple,
					NetworkId:     guestNetworkId,
					TransactionId: transactionId,
					Until:         now.Add(10 * 24 * time.Hour),
					Reason:        "synthetic-goodwill",
				}))
			})
			if deleted {
				removal := model.RemoveNetworkWithStoreSnapshot(ctx, guestNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
					AppleTransactionIds: []string{transactionId},
				})
				connect.AssertEqual(t, removal.Outcome, model.RemoveNetworkRemoved)
			}

			name := "applegoodwillguest"
			if deleted {
				name = "applegoodwilldeleted"
			}
			clientSession, networkId := verifyTestSession(ctx, t, name)
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, guestNetworkId, model.SubscriptionMarketApple), 0)

			// the marker holds against a refund where the plan is now
			notify("REFUND")
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, guestNetworkId, model.SubscriptionMarketApple), 0)
		}
	})
}
