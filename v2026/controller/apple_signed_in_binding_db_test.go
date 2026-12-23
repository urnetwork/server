package controller

// App Store purchases without an appAccountToken, reported by the network's
// signed-in app (owner 2026-12-08, "bind via signed-in check";
// apple_offer_code_binding_controller.go), against the test database. A
// customer whose welcome-offer code could not be used bought the plain yearly
// trial in Apple's sheet. That purchase names no network, so the notification
// webhook recorded it as unresolved and the verify endpoint refused it ("no
// account token and not an offer-code purchase"): no Pro in the trial, and
// the paid year it converts to refused as well. These drive
// VerifyAppleTransactionClaims, the exact input the api/handlers pinned-root
// verifier hands it, and ProcessAppleNotification, the webhook's. The
// hermetic tests in apple_offer_code_binding_test.go pin the rules without a
// database.

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const signedInBindingTestYearlyProductId = "supporter_yearly_26"
const signedInBindingTestMonthlyProductId = "supporter_monthly_26"

var signedInBindingTestProductIds = []string{
	signedInBindingTestYearlyProductId,
	signedInBindingTestMonthlyProductId,
}

// A subscription's identifiers, unique to the run.
func signedInBindingTestIds(name string) (originalTransactionId string, transactionIdPrefix string) {
	id := server.NewId().String()
	return "signed-in-" + name + "-original-" + id, "signed-in-" + name + "-" + id + "-"
}

// A transaction as StoreKit signs one bought in Apple's own sheet: no
// appAccountToken.
func signedInBindingTestClaims(
	originalTransactionId string,
	transactionId string,
	productId string,
	purchaseTime time.Time,
	expiresTime time.Time,
	priceMilliunits int64,
	transactionReason string,
) map[string]any {
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             productId,
		"purchaseDate":          float64(purchaseTime.UnixMilli()),
		"expiresDate":           float64(expiresTime.UnixMilli()),
		"price":                 float64(priceMilliunits),
		"currency":              "USD",
		"environment":           "Production",
		"inAppOwnershipType":    "PURCHASED",
		"transactionReason":     transactionReason,
	}
}

// The plain trial of the product: an introductory offer (offerType 1), free.
func signedInBindingTestTrialClaims(
	originalTransactionId string,
	transactionId string,
	productId string,
	purchaseTime time.Time,
	expiresTime time.Time,
) map[string]any {
	claims := signedInBindingTestClaims(originalTransactionId, transactionId, productId, purchaseTime, expiresTime, 0, "PURCHASE")
	claims["offerType"] = float64(1)
	claims["offerDiscountType"] = "FREE_TRIAL"
	return claims
}

func signedInBindingTestReport(t testing.TB, claims map[string]any, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, signedInBindingTestProductIds, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

func signedInBindingTestRenewalNotification(claims map[string]any) AppleNotificationDecodedPayload {
	return AppleNotificationDecodedPayload{
		NotificationType: "DID_RENEW",
		NotificationUUID: server.NewId().String(),
		SignedDate:       server.NowUtc().UnixMilli(),
		TransactionInfo:  claims,
	}
}

// The network the subscription is bound to, if any, and its binding rows.
func signedInBindingTestBinding(t testing.TB, ctx context.Context, originalTransactionId string) (networkId server.Id, bound bool, rowCount int) {
	networkId, bound = model.GetAppleOfferCodeBindingNetworkId(ctx, originalTransactionId)
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM apple_offer_code_binding WHERE original_transaction_id = $1`,
			originalTransactionId,
		).Scan(&rowCount))
	})
	return
}

// The App Store renewal rows a transaction's credits wrote.
func signedInBindingTestRenewalRowCount(t testing.TB, ctx context.Context, transactionId string) (rowCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM subscription_renewal WHERE transaction_id = $1 AND market = $2`,
			transactionId,
			model.SubscriptionMarketApple,
		).Scan(&rowCount))
	})
	return
}

// The network and details of the support records of a transaction.
func signedInBindingTestUnfulfillableEvents(t testing.TB, ctx context.Context, transactionId string) (networkIds []server.Id, detailsList []map[string]any) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, details
				FROM payment_reconciliation_event
				WHERE store = $1 AND action = $2 AND evidence = $3
				ORDER BY event_time ASC
			`,
			model.SubscriptionMarketApple,
			model.PaymentReconcileActionCreditUnfulfillable,
			transactionId,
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

// The defect: the plain trial bought in Apple's sheet, reported by the
// customer's signed-in app, was refused (invalid), so the app finished it and
// no network was ever credited. It is bound to the reporting network and
// credited, and the network is Pro for the trial.
func TestAppleTokenlessTrialReportedBySignedInAppIsBoundAndCreditedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		clientSession, networkId := verifyTestSession(ctx, t, "signedintrial")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("trial")
		trialTransactionId := transactionIdPrefix + "1"
		claims := signedInBindingTestTrialClaims(
			originalTransactionId,
			trialTransactionId,
			signedInBindingTestYearlyProductId,
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
		)

		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)

		boundNetworkId, bound, _ := signedInBindingTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, bound, true)
		connect.AssertEqual(t, boundNetworkId, networkId)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, trialTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
	})
}

// After the trial binds the subscription, its renewals are the bound
// network's: the conversion the notification webhook delivers, and a renewal
// the app reports, each credited once to that network.
func TestAppleSignedInBindingRenewalsCreditTheBoundNetworkDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		clientSession, networkId := verifyTestSession(ctx, t, "signedinrenew")

		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("renew")
		trialTransactionId := transactionIdPrefix + "1"
		conversionTransactionId := transactionIdPrefix + "2"
		renewalTransactionId := transactionIdPrefix + "3"

		trial := signedInBindingTestTrialClaims(
			originalTransactionId,
			trialTransactionId,
			signedInBindingTestMonthlyProductId,
			now.Add(-67*day),
			now.Add(-60*day),
		)
		connect.AssertEqual(t, signedInBindingTestReport(t, trial, clientSession), VerifyPurchaseStatusCredited)

		// the trial converts: Apple's DID_RENEW names no network either
		conversion := signedInBindingTestClaims(
			originalTransactionId,
			conversionTransactionId,
			signedInBindingTestMonthlyProductId,
			now.Add(-60*day),
			now.Add(-30*day),
			4990,
			"RENEWAL",
		)
		processed, err := ProcessAppleNotification(ctx, signedInBindingTestRenewalNotification(conversion), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, conversionTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
		// the app reports the same renewal afterwards: nothing twice
		connect.AssertEqual(t, signedInBindingTestReport(t, conversion, clientSession), VerifyPurchaseStatusAlreadyCredited)

		// the next renewal reaches the app first
		renewal := signedInBindingTestClaims(
			originalTransactionId,
			renewalTransactionId,
			signedInBindingTestMonthlyProductId,
			now.Add(-2*day),
			now.Add(28*day),
			4990,
			"RENEWAL",
		)
		connect.AssertEqual(t, signedInBindingTestReport(t, renewal, clientSession), VerifyPurchaseStatusCredited)
		creditedNetworkId, credited = model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		// and its webhook credits nothing twice
		processed, err = ProcessAppleNotification(ctx, signedInBindingTestRenewalNotification(renewal), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, false)

		for _, transactionId := range []string{trialTransactionId, conversionTransactionId, renewalTransactionId} {
			connect.AssertEqual(t, signedInBindingTestRenewalRowCount(t, ctx, transactionId), 1)
		}
		_, _, bindingRowCount := signedInBindingTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, bindingRowCount, 1)
	})
}

// A subscription bound to one network stays that network's: another network
// reporting it is answered wrong_network, credited nothing, and recorded once
// per transaction for support, however often it reports.
func TestAppleSignedInBindingRefusesAnotherNetworksSubscriptionDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		ownerSession, ownerNetworkId := verifyTestSession(ctx, t, "signedinowner")
		otherSession, otherNetworkId := verifyTestSession(ctx, t, "signedinother")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("elsewhere")
		trialTransactionId := transactionIdPrefix + "1"
		trial := signedInBindingTestTrialClaims(
			originalTransactionId,
			trialTransactionId,
			signedInBindingTestYearlyProductId,
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
		)
		connect.AssertEqual(t, signedInBindingTestReport(t, trial, ownerSession), VerifyPurchaseStatusCredited)

		for range 3 {
			connect.AssertEqual(t, signedInBindingTestReport(t, trial, otherSession), VerifyPurchaseStatusWrongNetwork)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, otherNetworkId)), 0)
		boundNetworkId, bound, bindingRowCount := signedInBindingTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, bound, true)
		connect.AssertEqual(t, boundNetworkId, ownerNetworkId)
		connect.AssertEqual(t, bindingRowCount, 1)
		creditedNetworkId, _ := model.GetAppleTransactionNetworkId(ctx, trialTransactionId)
		connect.AssertEqual(t, creditedNetworkId, ownerNetworkId)

		networkIds, detailsList := signedInBindingTestUnfulfillableEvents(t, ctx, trialTransactionId)
		connect.AssertEqual(t, networkIds, []server.Id{otherNetworkId})
		connect.AssertEqual(t, len(detailsList), 1)
		connect.AssertEqual(t, detailsList[0]["reason"], "bound_to_another_network")
		connect.AssertEqual(t, detailsList[0]["bound_network"], ownerNetworkId.String())
		connect.AssertEqual(t, detailsList[0]["original_transaction"], originalTransactionId)

		// the owner's own report of the same proof is unchanged
		connect.AssertEqual(t, signedInBindingTestReport(t, trial, ownerSession), VerifyPurchaseStatusAlreadyCredited)
	})
}

// Reports of one purchase, one after another and two at once, make one
// binding and one credit.
func TestAppleSignedInBindingReplayIsIdempotentDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		clientSession, networkId := verifyTestSession(ctx, t, "signedinreplay")
		now := server.NowUtc().Truncate(time.Millisecond)

		assertOneCredit := func(originalTransactionId string, transactionId string) {
			boundNetworkId, bound, bindingRowCount := signedInBindingTestBinding(t, ctx, originalTransactionId)
			connect.AssertEqual(t, bound, true)
			connect.AssertEqual(t, boundNetworkId, networkId)
			connect.AssertEqual(t, bindingRowCount, 1)
			creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, transactionId)
			connect.AssertEqual(t, credited, true)
			connect.AssertEqual(t, creditedNetworkId, networkId)
			connect.AssertEqual(t, signedInBindingTestRenewalRowCount(t, ctx, transactionId), 1)
		}

		// one after another
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("replay")
		claims := signedInBindingTestTrialClaims(
			originalTransactionId,
			transactionIdPrefix+"1",
			signedInBindingTestYearlyProductId,
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
		)
		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		assertOneCredit(originalTransactionId, transactionIdPrefix+"1")

		// two at once: the purchase result and the transaction listener, or two
		// devices of one account. This second subscription of the network has
		// its own window: subscription_renewal keys a network's window by its
		// start and end, so the first's exact window would update its row.
		concurrentOriginalTransactionId, concurrentTransactionIdPrefix := signedInBindingTestIds("concurrent")
		concurrentClaims := signedInBindingTestTrialClaims(
			concurrentOriginalTransactionId,
			concurrentTransactionIdPrefix+"1",
			signedInBindingTestYearlyProductId,
			now.Add(-2*time.Hour),
			now.Add(29*24*time.Hour),
		)
		start := make(chan struct{})
		var stateLock sync.Mutex
		statuses := []string{}
		errs := []error{}
		var workers sync.WaitGroup
		for range 2 {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				server.HandleError(func() {
					result, err := VerifyAppleTransactionClaims(concurrentClaims, signedInBindingTestProductIds, clientSession)
					stateLock.Lock()
					defer stateLock.Unlock()
					if err != nil {
						errs = append(errs, err)
						return
					}
					statuses = append(statuses, result.Status)
				}, func(err error) {
					stateLock.Lock()
					defer stateLock.Unlock()
					errs = append(errs, err)
				})
			}()
		}
		close(start)
		workers.Wait()
		connect.AssertEqual(t, errs, []error{})
		slices.Sort(statuses)
		connect.AssertEqual(t, statuses, []string{VerifyPurchaseStatusAlreadyCredited, VerifyPurchaseStatusCredited})
		assertOneCredit(concurrentOriginalTransactionId, concurrentTransactionIdPrefix+"1")
	})
}

// A subscription bound to an account that is deleted follows the move rules
// of a deleted account's purchase (apple_subscription_move_controller.go):
// the owner's restore from the account they sign in to now moves it there
// with the rest of its paid window, and its renewals follow.
func TestAppleSignedInBindingOfDeletedAccountMovesOnRestoreDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		deletedSession, deletedNetworkId := verifyTestSession(ctx, t, "signedindeleted")

		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("moved")
		firstTransactionId := transactionIdPrefix + "1"
		first := signedInBindingTestClaims(
			originalTransactionId,
			firstTransactionId,
			signedInBindingTestMonthlyProductId,
			now.Add(-29*day),
			now.Add(day),
			4990,
			"PURCHASE",
		)
		connect.AssertEqual(t, signedInBindingTestReport(t, first, deletedSession), VerifyPurchaseStatusCredited)

		outcome, _ := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
			AppleTransactionIds: []string{firstTransactionId},
		})
		connect.AssertEqual(t, outcome, model.RemoveNetworkRemoved)
		connect.AssertEqual(t, model.IsNetworkDeleted(ctx, deletedNetworkId), true)

		clientSession, networkId := verifyTestSession(ctx, t, "signedinrestore")
		connect.AssertEqual(t, signedInBindingTestReport(t, first, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
		connect.AssertEqual(
			t,
			countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionSubscriptionMoved, originalTransactionId),
			1,
		)
		// a move is no refusal
		networkIds, _ := signedInBindingTestUnfulfillableEvents(t, ctx, firstTransactionId)
		connect.AssertEqual(t, len(networkIds), 0)

		// the App Store charges the renewal ahead of its period
		renewalTransactionId := transactionIdPrefix + "2"
		renewal := signedInBindingTestClaims(
			originalTransactionId,
			renewalTransactionId,
			signedInBindingTestMonthlyProductId,
			now.Add(day),
			now.Add(31*day),
			4990,
			"RENEWAL",
		)
		processed, err := ProcessAppleNotification(ctx, signedInBindingTestRenewalNotification(renewal), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
	})
}
