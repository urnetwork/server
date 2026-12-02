package controller

// An App Store offer-code redemption is a credit like any other: the subscriber
// holds its first cycle's data when the report is answered (PRO-GRANT-CYCLE.md).
// The binding credits at RepeatableRead, where the cycle is not granted
// (model.GrantProCycleInTx), so a redemption was Pro with none of the plan's
// data until the hourly sweep. Needs the test database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestAppleOfferCodeRedemptionHoldsItsCycleGrantAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		previousReferenceName := appleOfferReferenceNameFunc
		appleOfferReferenceNameFunc = func() string { return model.OnboardingAppleOfferReferenceNameDefault }
		t.Cleanup(func() { appleOfferReferenceNameFunc = previousReferenceName })

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "offercodecycle", server.NewId())
		offer, created, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
			NetworkId:      networkId,
			IssuedBy:       model.OnboardingOfferIssuedByInApp,
			Surface:        model.OnboardingOfferSurfaceEmailLink,
			Tier:           "standard",
			PercentOff:     25,
			MonthsFree:     3,
			Validity:       5 * 24 * time.Hour,
			AppleOfferCode: "SYNTHETIC-CYCLE",
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created, true)
		connect.AssertEqual(t, model.OnboardingOfferHasAppleCode(offer), true)

		purchaseTime := server.NowUtc().Truncate(time.Millisecond)
		claims := map[string]any{
			"transactionId":         "offer-code-cycle-tx-1",
			"originalTransactionId": "offer-code-cycle-original-1",
			"productId":             offerCodeTestProductId,
			"purchaseDate":          float64(purchaseTime.UnixMilli()),
			"expiresDate":           float64(purchaseTime.Add(365 * 24 * time.Hour).UnixMilli()),
			"price":                 float64(29990),
			"offerType":             float64(appleOfferTypeOfferCode),
			"offerIdentifier":       model.OnboardingAppleOfferReferenceNameDefault,
		}
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    server.NewId(),
		})
		report := func() string {
			result, err := VerifyAppleTransactionClaims(claims, []string{offerCodeTestProductId}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}

		connect.AssertEqual(t, report(), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		if got := proCycleTestActiveBytes(ctx, networkId); got != 10*model.Tib {
			t.Fatalf("the redemption is answered and the subscriber holds %d bytes, want the cycle's full grant %d", got, 10*model.Tib)
		}
		periods, grants := proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(periods), 1)
		connect.AssertEqual(t, len(grants), 1)
		connect.AssertEqual(t, grants[0].startTime.Equal(purchaseTime), true)

		// a repeated report and the hourly sweep grant nothing more
		connect.AssertEqual(t, report(), VerifyPurchaseStatusAlreadyCredited)
		grantedNetworkIds, _ := model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		connect.AssertEqual(t, len(grantedNetworkIds), 0)
		_, grants = proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(grants), 1)
	})
}
