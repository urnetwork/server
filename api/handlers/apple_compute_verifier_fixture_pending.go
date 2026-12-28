//go:build sidecar_pending

package handlers

// A synthetic App Store for the notices and reports of a test that mounts api.Routes.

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
	return Testing_InstallAppleComputeVerifierAt(time.Now, root, bundleId, appAppleId, environment, productIds...)
}

// Testing_InstallAppleComputeVerifier with the store's own clock, for a case whose months pass on it: a notification is accepted only near the
// date it was signed.
func Testing_InstallAppleComputeVerifierAt(now func() time.Time, root *x509.Certificate, bundleId string, appAppleId int64, environment string, productIds ...string) func() {
	if !testing.Testing() {
		panic("the synthetic App Store verifier requires a test binary")
	}
	verifier := newAppleNotificationVerifier(&appleNotificationConfig{
		BundleId: bundleId, AppAppleId: appAppleId, Environments: []string{environment}, ProductIds: productIds,
	}, []*x509.Certificate{root}, now)
	previousNotification := defaultAppleNotificationVerifier
	previousReport := subscriptionAppleVerifierFunc
	defaultAppleNotificationVerifier = func() *appleNotificationVerifier { return verifier }
	subscriptionAppleVerifierFunc = defaultAppleNotificationVerifier
	return func() {
		subscriptionAppleVerifierFunc = previousReport
		defaultAppleNotificationVerifier = previousNotification
	}
}
