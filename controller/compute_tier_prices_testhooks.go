//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Offers a private integration child's own enclave provider in the API's price list.

package controller

import "github.com/urnetwork/sidecar/computeservice"

// Enables provider in environment for the price list, as the child enables it for its compute block. The caller restores
// it after the last price read.
func Testing_EnableComputeTierPriceProvider(provider computeservice.ComputeProviderId, environment string) func() {
	previous := computeTierProviderSettings
	computeTierProviderSettings = func() *computeservice.ComputeProviderSettings {
		settings := previous()
		settings.ProviderEnvironments[provider] = append(settings.ProviderEnvironments[provider], environment)
		return settings
	}
	return func() { computeTierProviderSettings = previous }
}
