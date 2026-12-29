package controller

// App Store offer-code purchases Apple charged outside the welcome offer's
// rules (owner 2026-12-08, "Yes, credit every paid one";
// apple_offer_code_binding_controller.go), against the test database. A
// customer redeemed the welcome offer's code after the offer expired: Apple
// charged the discounted year, and the verify endpoint answered invalid
// ("welcome offer expired before the purchase"), so the app finished the
// transaction and the network never got Pro. These drive
// VerifyAppleTransactionClaims, the exact input the api/handlers pinned-root
// verifier hands it, and ProcessAppleNotification for the renewal. The
// hermetic tests in apple_offer_code_binding_test.go pin the rules without a
// database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A network issued the welcome offer with an App Store code ten days ago,
// valid five days, so the offer expired five days ago and is unredeemed.
func chargedOfferCodeTestNetwork(t testing.TB, ctx context.Context, name string) (*session.ClientSession, server.Id) {
	t.Helper()
	clientSession, networkId := verifyTestSession(ctx, t, name)
	added, err := model.LoadAppleOfferCodePool(ctx, []*model.AppleOfferCode{
		{Code: "SYNTHETIC-EXPIRED-" + networkId.String(), ExpiresAt: server.NowUtc().Add(30 * 24 * time.Hour)},
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, added, 1)
	_, created, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
		NetworkId:          networkId,
		IssuedBy:           model.OnboardingOfferIssuedByInApp,
		Surface:            model.OnboardingOfferSurfaceEmailLink,
		Tier:               "standard",
		PercentOff:         25,
		MonthsFree:         3,
		Validity:           5 * 24 * time.Hour,
		AppleOfferCodePool: true,
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, created, true)
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_onboarding_offer SET issued_at = $2, expires_at = $3 WHERE network_id = $1`,
			networkId,
			now.Add(-10*24*time.Hour),
			now.Add(-5*24*time.Hour),
		))
	})
	return clientSession, networkId
}

// The redemption of the welcome offer's code as the redeem sheet produces it:
// no appAccountToken, offerType 3, the offer's reference name, the discounted
// first year's price.
func chargedOfferCodeTestClaims(
	originalTransactionId string,
	transactionId string,
	purchaseTime time.Time,
	expiresTime time.Time,
	priceMilliunits int64,
) map[string]any {
	return map[string]any{
		"transactionId":         transactionId,
		"originalTransactionId": originalTransactionId,
		"productId":             signedInBindingTestYearlyProductId,
		"purchaseDate":          float64(purchaseTime.UnixMilli()),
		"expiresDate":           float64(expiresTime.UnixMilli()),
		"price":                 float64(priceMilliunits),
		"currency":              "USD",
		"environment":           "Production",
		"inAppOwnershipType":    "PURCHASED",
		"transactionReason":     "PURCHASE",
		"offerType":             float64(appleOfferTypeOfferCode),
		"offerIdentifier":       model.OnboardingAppleOfferReferenceNameDefault,
	}
}

// The defect: the welcome offer's code redeemed after the offer expired,
// charged by Apple, was refused, and the network never got Pro. Reported by
// the signed-in app it is bound to that network and credited, the offer stays
// unredeemed, and the next year's renewal the webhook delivers credits the
// same network.
func TestAppleChargedOfferCodeAfterTheOfferExpiredIsCreditedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		clientSession, networkId := chargedOfferCodeTestNetwork(t, ctx, "chargedoffercode")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("charged")
		redemptionTransactionId := transactionIdPrefix + "1"
		renewalTransactionId := transactionIdPrefix + "2"
		year := 365 * 24 * time.Hour
		redemption := chargedOfferCodeTestClaims(
			originalTransactionId,
			redemptionTransactionId,
			now.Add(-time.Hour),
			now.Add(-time.Hour).Add(year),
			29990,
		)

		connect.AssertEqual(t, signedInBindingTestReport(t, redemption, clientSession), VerifyPurchaseStatusCredited)
		boundNetworkId, bound, bindingRowCount := signedInBindingTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, bound, true)
		connect.AssertEqual(t, boundNetworkId, networkId)
		connect.AssertEqual(t, bindingRowCount, 1)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, redemptionTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
		// the rules decide what is offered: the late charge redeems nothing
		offer := model.GetOnboardingOffer(ctx, networkId)
		connect.AssertEqual(t, offer != nil, true)
		connect.AssertEqual(t, offer.RedeemedAt == nil, true)

		// a replay credits nothing twice
		connect.AssertEqual(t, signedInBindingTestReport(t, redemption, clientSession), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, signedInBindingTestRenewalRowCount(t, ctx, redemptionTransactionId), 1)

		// the next year's renewal names no network either; the binding does
		renewal := chargedOfferCodeTestClaims(
			originalTransactionId,
			renewalTransactionId,
			now.Add(-time.Minute),
			now.Add(-time.Minute).Add(year),
			39990,
		)
		delete(renewal, "offerType")
		delete(renewal, "offerIdentifier")
		renewal["transactionReason"] = "RENEWAL"
		processed, err := ProcessAppleNotification(ctx, signedInBindingTestRenewalNotification(renewal), signedInBindingTestProductIds)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, processed, true)
		creditedNetworkId, credited = model.GetAppleTransactionNetworkId(ctx, renewalTransactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
	})
}

// A free code redeemed after the offer expired charged nothing: it stays
// refused, with no binding, no credit and no redemption.
func TestAppleFreeOfferCodeAfterTheOfferExpiredStaysRefusedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setOfferCodeCycleTestReferenceName(t)
		clientSession, networkId := chargedOfferCodeTestNetwork(t, ctx, "freeoffercode")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("free")
		redemption := chargedOfferCodeTestClaims(
			originalTransactionId,
			transactionIdPrefix+"1",
			now.Add(-time.Hour),
			now.Add(30*24*time.Hour),
			0,
		)

		connect.AssertEqual(t, signedInBindingTestReport(t, redemption, clientSession), VerifyPurchaseStatusInvalid)
		_, bound, _ := signedInBindingTestBinding(t, ctx, originalTransactionId)
		connect.AssertEqual(t, bound, false)
		_, credited := model.GetAppleTransactionNetworkId(ctx, transactionIdPrefix+"1")
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// A transaction Apple refunded, reported with the session network's own
// account token, credits nothing: the gate refuses a revoked transaction on
// every path, and the endpoint answers invalid.
func TestAppleRevokedTransactionWithTheSessionTokenIsNotCreditedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, networkId := verifyTestSession(ctx, t, "revokedowntoken")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("revoked")
		claims := signedInBindingTestClaims(
			originalTransactionId,
			transactionIdPrefix+"1",
			signedInBindingTestMonthlyProductId,
			now.Add(-2*time.Hour),
			now.Add(30*24*time.Hour),
			4990,
			"PURCHASE",
		)
		claims["appAccountToken"] = networkId.String()
		claims["revocationDate"] = float64(now.Add(-time.Hour).UnixMilli())

		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusInvalid)
		_, credited := model.GetAppleTransactionNetworkId(ctx, transactionIdPrefix+"1")
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
	})
}
