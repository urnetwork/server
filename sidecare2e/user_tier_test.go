//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "testing"

// TIER-1. On Pro alone, a remote model, a web search and an enclave the balance can't cover each open the plans with the
// smallest that covers it chosen, once a day; the plan taken lets both actions go on, and a local model never asks.
func TestE2eUserTier1(t *testing.T) {
	runUserTierNoPlan(t)
}

// TIER-2. A spent compute plan's refusal offers the next one, sold where the plan was sold, with the old month's unused
// part given back once.
func TestE2eUserTier2(t *testing.T) {
	runUserTierUpgrade(t)
}

// TIER-3. At Compute Ultra a refused call offers credits where the build may sell them, and elsewhere says when the
// month's 70 credits renew.
func TestE2eUserTier3(t *testing.T) {
	runUserTierRenewal(t)
}

// TIER-4. The plan sheet comes only for a call the balance can't cover: never for a local model, an agent's own
// budget or a wait for open holds, and once a day after Not now.
func TestE2eUserTier4(t *testing.T) {
	runUserTierNeeded(t)
}

// TIER-5's person-visible purchase rules: credits in $5 steps at a dollar each, only through URnetwork's own
// checkout, with §9.11's limits stopping a purchase before any money moves.
func TestE2eUserTier5(t *testing.T) {
	runUserTierCredits(t)
}
