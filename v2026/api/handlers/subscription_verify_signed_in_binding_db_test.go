package handlers

// The verify endpoint end to end for an App Store purchase without an
// appAccountToken (owner 2026-12-08, "bind via signed-in check"): the
// signed-in app's report binds the purchase to its network only when Apple's
// signed transaction checks out, against the pinned roots, for this app's
// bundle and an accepted environment. The controller's database tests
// (controller/apple_signed_in_binding_db_test.go) cover the binding rules.

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func TestVerifyAppleTransactionBindsOnlyApplesSignedTokenlessPurchaseDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Millisecond)
		chain := newAppleTestCertificateChain(t, now, now.Add(24*time.Hour))
		verifier := newAppleNotificationVerifier(
			&appleNotificationConfig{
				BundleId:     "network.ur",
				AppAppleId:   6741000606,
				Environments: []string{"Production"},
				ProductIds:   []string{"supporter_yearly_26"},
			},
			[]*x509.Certificate{chain.rootCertificate},
			func() time.Time { return now },
		)
		previousVerifier := subscriptionAppleVerifierFunc
		subscriptionAppleVerifierFunc = func() *appleNotificationVerifier { return verifier }
		defer func() { subscriptionAppleVerifierFunc = previousVerifier }()

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "handlersignedin", userId)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    userId,
		})

		originalTransactionId := "handler-signed-in-original-" + server.NewId().String()
		transactionId := "handler-signed-in-" + server.NewId().String()
		// the plain yearly trial bought in Apple's sheet: no appAccountToken
		claims := func(bundleId string, environment string) gojwt.MapClaims {
			return gojwt.MapClaims{
				"signedDate":            now.UnixMilli(),
				"bundleId":              bundleId,
				"environment":           environment,
				"transactionId":         transactionId,
				"originalTransactionId": originalTransactionId,
				"productId":             "supporter_yearly_26",
				"purchaseDate":          now.Add(-time.Hour).UnixMilli(),
				"expiresDate":           now.Add(30 * 24 * time.Hour).UnixMilli(),
				"price":                 int64(0),
				"currency":              "USD",
				"offerType":             int64(1),
				"offerDiscountType":     "FREE_TRIAL",
				"inAppOwnershipType":    "PURCHASED",
				"transactionReason":     "PURCHASE",
			}
		}
		report := func(signedTransaction string) string {
			result, err := verifyAppleTransaction(
				&controller.VerifyAppleTransactionArgs{SignedTransaction: signedTransaction},
				clientSession,
			)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}

		// another app's transaction, another environment's, and one from a
		// chain not rooted at Apple's bind nothing
		connect.AssertEqual(t, report(chain.sign(t, claims("other.bundle", "Production"))), controller.VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, report(chain.sign(t, claims("network.ur", "Sandbox"))), controller.VerifyPurchaseStatusInvalid)
		untrustedChain := newAppleTestCertificateChain(t, now, now.Add(24*time.Hour))
		connect.AssertEqual(t, report(untrustedChain.sign(t, claims("network.ur", "Production"))), controller.VerifyPurchaseStatusInvalid)
		_, bound := model.GetAppleOfferCodeBindingNetworkId(ctx, originalTransactionId)
		connect.AssertEqual(t, bound, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		// Apple's signed transaction of this app binds to the signed-in
		// network and credits it
		connect.AssertEqual(t, report(chain.sign(t, claims("network.ur", "Production"))), controller.VerifyPurchaseStatusCredited)
		boundNetworkId, bound := model.GetAppleOfferCodeBindingNetworkId(ctx, originalTransactionId)
		connect.AssertEqual(t, bound, true)
		connect.AssertEqual(t, boundNetworkId, networkId)
		creditedNetworkId, credited := model.GetAppleTransactionNetworkId(ctx, transactionId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, creditedNetworkId, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
