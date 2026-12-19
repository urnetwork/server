package controller

// The tunables the card abuse tests (subscription_stripe_trial_abuse_db_test.go)
// run the trial card check with.

import (
	"testing"
	"time"
)

// The trial card check asks again after a millisecond rather than the
// default's seconds: the retries are driven by the fake's answers, never by
// the wait.
func installStripeTrialAbuseTestSettings(t testing.TB) {
	t.Helper()
	previous := stripeTrialCardAuthorizationSettingsFunc
	stripeTrialCardAuthorizationSettingsFunc = func() *stripeTrialCardAuthorizationSettings {
		settings := defaultStripeTrialCardAuthorizationSettings()
		settings.RetryDelay = time.Millisecond
		return settings
	}
	t.Cleanup(func() {
		stripeTrialCardAuthorizationSettingsFunc = previous
	})
}
