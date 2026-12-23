package controller

// App Store Family Sharing grants (owner 2026-12-08, "Give family members
// Pro"; apple_family_grant_controller.go), against the test database. A
// family member's signed-in app reported the organizer's shared subscription
// and was refused, so family members never got Pro. These drive
// VerifyAppleTransactionClaims, the exact input the api/handlers pinned-root
// verifier hands it, and ProcessAppleNotification, the webhook's, and read
// the subscriptions snapshot the dashboard draws. The hermetic tests in
// apple_family_grant_test.go pin the rules without a database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A family member's copy of the yearly subscription as StoreKit signs it: no
// appAccountToken, the copy's own ids, the organizer's price.
func familyGrantDbTestClaims(
	originalTransactionId string,
	transactionId string,
	purchaseTime time.Time,
	expiresTime time.Time,
	transactionReason string,
) map[string]any {
	claims := signedInBindingTestClaims(
		originalTransactionId,
		transactionId,
		signedInBindingTestYearlyProductId,
		purchaseTime,
		expiresTime,
		39990,
		transactionReason,
	)
	claims["inAppOwnershipType"] = "FAMILY_SHARED"
	return claims
}

func familyGrantDbTestNotification(notificationType string, claims map[string]any) AppleNotificationDecodedPayload {
	return AppleNotificationDecodedPayload{
		NotificationType: notificationType,
		NotificationUUID: server.NewId().String(),
		SignedDate:       server.NowUtc().UnixMilli(),
		TransactionInfo:  claims,
	}
}

// The binding of a copy: its network and identifier.
func familyGrantDbTestBinding(t testing.TB, ctx context.Context, originalTransactionId string) (networkId server.Id, offerIdentifier string, rowCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_id, offer_identifier FROM apple_offer_code_binding WHERE original_transaction_id = $1`,
			originalTransactionId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&networkId, &offerIdentifier))
				rowCount += 1
			}
		})
	})
	return
}

// The defect: the family member's report was refused, so the network never
// got Pro. The copy binds to the reporting network and is granted Pro with
// the plan's data, as a family grant: no sale in the App Store ledger, no App
// Store subscription, and the snapshot counts it apart from the subscribers.
func TestAppleFamilyCopyReportedBySignedInAppIsGrantedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		clientSession, networkId := verifyTestSession(ctx, t, "familygranted")
		snapshotBefore := model.LoadSubscriptionMetricsSnapshot(ctx, server.NowUtc())

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("family")
		transactionId := transactionIdPrefix + "1"
		claims := familyGrantDbTestClaims(originalTransactionId, transactionId, now.Add(-time.Hour), now.Add(365*24*time.Hour), "PURCHASE")

		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		boundNetworkId, offerIdentifier, rowCount := familyGrantDbTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, rowCount, 1)
		connect.AssertEqual(t, boundNetworkId, networkId)
		connect.AssertEqual(t, offerIdentifier, model.AppleBindingFamilyShared)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		if got := proCycleTestActiveBytes(ctx, networkId); got != 10*model.Tib {
			t.Fatalf("the family member holds %d bytes, want the cycle's full Pro grant %d", got, 10*model.Tib)
		}
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketAppleFamily), 1)
		// never a sale
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
		_, credited := model.GetAppleTransactionNetworkId(ctx, transactionId)
		connect.AssertEqual(t, credited, false)

		snapshotAfter := model.LoadSubscriptionMetricsSnapshot(ctx, server.NowUtc())
		connect.AssertEqual(t, snapshotAfter.FamilyGrantAccounts, snapshotBefore.FamilyGrantAccounts+1)
		connect.AssertEqual(t, snapshotAfter.FamilyGrantsStarted[model.SubscriptionMetricsWindow24Hours], snapshotBefore.FamilyGrantsStarted[model.SubscriptionMetricsWindow24Hours]+1)
		connect.AssertEqual(t, snapshotAfter.ActiveAccounts[model.SubscriptionMetricsStoreDeduplicated], snapshotBefore.ActiveAccounts[model.SubscriptionMetricsStoreDeduplicated])
		connect.AssertEqual(t, snapshotAfter.ActiveAccounts[model.SubscriptionMarketApple], snapshotBefore.ActiveAccounts[model.SubscriptionMarketApple])

		// a replay grants nothing twice
		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketAppleFamily), 1)
	})
}

// The grant follows the organizer: the copy's renewal the webhook delivers is
// granted to the bound network, once, and the copy's REVOKE (the organizer
// stopped sharing, left the family or was refunded) ends it now.
func TestAppleFamilyGrantRenewsAndEndsWithTheOrganizerDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		clientSession, networkId := verifyTestSession(ctx, t, "familyrenews")

		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("familyrenew")
		firstTransactionId := transactionIdPrefix + "1"
		renewalTransactionId := transactionIdPrefix + "2"

		// the copy's first month ended five days ago; the app reports it late
		first := familyGrantDbTestClaims(originalTransactionId, firstTransactionId, now.Add(-35*day), now.Add(-5*day), "PURCHASE")
		connect.AssertEqual(t, signedInBindingTestReport(t, first, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		// the organizer renewed: Apple's DID_RENEW of the copy names no network;
		// its binding does
		renewal := familyGrantDbTestClaims(originalTransactionId, renewalTransactionId, now.Add(-5*day), now.Add(25*day), "RENEWAL")
		processed, err := ProcessAppleNotification(ctx, familyGrantDbTestNotification("DID_RENEW", renewal), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketAppleFamily), 1)
		_, credited := model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, credited, false)

		// a second delivery, and the app's report, grant nothing twice
		processed, err = ProcessAppleNotification(ctx, familyGrantDbTestNotification("DID_RENEW", renewal), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, false)
		connect.AssertEqual(t, signedInBindingTestReport(t, renewal, clientSession), VerifyPurchaseStatusAlreadyCredited)

		// the organizer stops sharing
		revoked := familyGrantDbTestClaims(originalTransactionId, renewalTransactionId, now.Add(-5*day), now.Add(25*day), "RENEWAL")
		revoked["revocationDate"] = float64(now.Add(-time.Minute).UnixMilli())
		_, err = ProcessAppleNotification(ctx, familyGrantDbTestNotification("REVOKE", revoked), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketAppleFamily), 0)
		events := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketAppleFamily, model.PaymentReconcileActionRevoked, renewalTransactionId)
		connect.AssertEqual(t, len(events), 1)
		connect.AssertEqual(t, events[0]["notification_type"], "REVOKE")

		// the revoked copy reported again is never granted
		connect.AssertEqual(t, signedInBindingTestReport(t, revoked, clientSession), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// The copy's EXPIRED (the organizer let the subscription lapse) ends the
// grant's store grace now.
func TestAppleFamilyGrantEndsOnExpiryDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		clientSession, networkId := verifyTestSession(ctx, t, "familyexpires")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("familyexpire")
		transactionId := transactionIdPrefix + "1"
		// the period ended 12 hours ago: the grant's store grace runs 12 more
		claims := familyGrantDbTestClaims(originalTransactionId, transactionId, now.Add(-30*24*time.Hour-12*time.Hour), now.Add(-12*time.Hour), "PURCHASE")
		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		_, err := ProcessAppleNotification(ctx, familyGrantDbTestNotification("EXPIRED", claims), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketAppleFamily), 0)
	})
}

// One copy binds to one network: another network's report answers
// wrong_network, is granted nothing and is recorded nowhere (a copy is not a
// payment).
func TestAppleFamilyCopyBindsToOneNetworkDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		clientSession, networkId := verifyTestSession(ctx, t, "familyone")
		otherSession, otherNetworkId := verifyTestSession(ctx, t, "familyother")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("familyone")
		transactionId := transactionIdPrefix + "1"
		claims := familyGrantDbTestClaims(originalTransactionId, transactionId, now.Add(-time.Hour), now.Add(365*24*time.Hour), "PURCHASE")

		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		for range 2 {
			connect.AssertEqual(t, signedInBindingTestReport(t, claims, otherSession), VerifyPurchaseStatusWrongNetwork)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, otherNetworkId, model.SubscriptionMarketAppleFamily), 0)
		boundNetworkId, _, rowCount := familyGrantDbTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, rowCount, 1)
		connect.AssertEqual(t, boundNetworkId, networkId)
		networkIds, _ := signedInBindingTestUnfulfillableEvents(t, ctx, transactionId)
		connect.AssertEqual(t, len(networkIds), 0)
	})
}
