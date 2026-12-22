//go:build sidecar_pending

package handlers

import (
	"crypto/x509"
	"testing"
	"time"
)

// Testing_InstallAppleComputeVerifier lets the external test mount api.Routes
// with one synthetic App Store trust anchor, accepting the products named.
// Both mounted handlers still run the standard signature, certificate,
// identity and claim checks.
func Testing_InstallAppleComputeVerifier(root *x509.Certificate, bundleId string, appAppleId int64, environment string, productIds ...string) func() {
	if !testing.Testing() {
		panic("the synthetic App Store verifier requires a test binary")
	}
	verifier := newAppleNotificationVerifier(&appleNotificationConfig{
		BundleId: bundleId, AppAppleId: appAppleId, Environments: []string{environment}, ProductIds: productIds,
	}, []*x509.Certificate{root}, time.Now)
	previousNotification := defaultAppleNotificationVerifier
	previousReport := subscriptionAppleVerifierFunc
	defaultAppleNotificationVerifier = func() *appleNotificationVerifier { return verifier }
	subscriptionAppleVerifierFunc = defaultAppleNotificationVerifier
	return func() {
		subscriptionAppleVerifierFunc = previousReport
		defaultAppleNotificationVerifier = previousNotification
	}
}
