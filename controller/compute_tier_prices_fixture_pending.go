//go:build sidecar_pending

package controller

// The compute providers a test's price list and tier grants name.

import (
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
)

// Enables ids' adapters here for the price list and the tiers' grants until the
// returned func runs. Each provider's gate and price reads are still the ledger host's own rows, which the test
// writes: with none, its shapes stay unpriced.
func Testing_UseComputeTierProviders(t testing.TB, ids ...computeservice.ComputeProviderId) func() {
	t.Helper()
	if !testing.Testing() {
		panic("the synthetic compute providers require a test binary")
	}
	previous := computeTierProviderSettings
	computeTierProviderSettings = func() *computeservice.ComputeProviderSettings {
		settings := previous()
		for _, id := range ids {
			settings.ProviderEnvironments[id] = append(settings.ProviderEnvironments[id], settings.Environment)
		}
		return settings
	}
	return func() { computeTierProviderSettings = previous }
}
