//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "testing"

// TIER-5's person-visible purchase rules: credits in $5 steps at a dollar each, only through URnetwork's own
// checkout, with §9.11's limits stopping a purchase before any money moves.
func TestE2eUserTier5(t *testing.T) {
	runUserTierCredits(t)
}
