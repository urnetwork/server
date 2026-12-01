//go:build sidecar_pending

package handlers

import (
	"crypto/x509"
	"time"
)

// Testing_InstallAppleComputeVerifier lets the external test mount api.Routes
// with one synthetic App Store trust anchor. Both mounted handlers still run
// the standard signature, certificate, identity and claim checks.
func Testing_InstallAppleComputeVerifier(root *x509.Certificate, bundleId string, appAppleId int64, environment string, productId string) func() {
	verifier := newAppleNotificationVerifier(&appleNotificationConfig{
		BundleId: bundleId, AppAppleId: appAppleId, Environments: []string{environment}, ProductIds: []string{productId},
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
