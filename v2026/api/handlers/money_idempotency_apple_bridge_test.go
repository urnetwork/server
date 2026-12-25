package handlers

// The bridge from the verify-apple-transaction route's idempotency test
// (money_idempotency_apple_route_db_test.go, package handlers_test), which
// serves the route through the api's real route table, to this package's
// App Store fixtures. Test code only; it uses nothing a server without the
// route's idempotency keys lacks, so the route test also runs against one.

import (
	"crypto/x509"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
)

// Points the route's App Store verifier at a synthetic chain until the test
// ends, and returns that chain's signature of a new transaction of the yearly
// plan, bought in Apple's sheet without an appAccountToken: a report of it
// binds the purchase to the signed-in network and credits it once.
func MoneyIdempotencyTestAppleTransaction(t testing.TB) string {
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
	t.Cleanup(func() { subscriptionAppleVerifierFunc = previousVerifier })
	return chain.sign(t, gojwt.MapClaims{
		"signedDate":            now.UnixMilli(),
		"bundleId":              "network.ur",
		"environment":           "Production",
		"transactionId":         "idempotency-" + server.NewId().String(),
		"originalTransactionId": "idempotency-original-" + server.NewId().String(),
		"productId":             "supporter_yearly_26",
		"purchaseDate":          now.Add(-time.Hour).UnixMilli(),
		"expiresDate":           now.Add(30 * 24 * time.Hour).UnixMilli(),
		"price":                 int64(0),
		"currency":              "USD",
		"offerType":             int64(1),
		"offerDiscountType":     "FREE_TRIAL",
		"inAppOwnershipType":    "PURCHASED",
		"transactionReason":     "PURCHASE",
	})
}
