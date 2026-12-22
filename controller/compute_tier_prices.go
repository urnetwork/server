// Read the broker's compute prices for purchase and renewal decisions.
package controller

import (
	"context"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// The providers this deployment enables, a new copy each call. A pending test puts its own in place.
var computeTierProviderSettings = func() *computeservice.ComputeProviderSettings {
	settings := computeservice.DefaultComputeProviderSettings()
	if name, err := server.Env(); err == nil {
		settings.Environment = name
	}
	return settings
}

// The API and renewal workers share the broker's gated seller registry.
// Prices are read from the ledger host. No provider request is made.
func ComputeTierPriceListSource(env operator.Env) (*computeservice.ComputePriceListSource, error) {
	db, err := env.Db()
	if err != nil {
		return nil, err
	}
	registry, err := computeservice.NewComputeProviderRegistry(&computeservice.ComputeProviderRegistryArgs{Settings: computeTierProviderSettings(), Db: env.Db})
	if err != nil {
		return nil, err
	}
	return computeservice.NewComputePriceListSource(&computeservice.ComputePriceListSourceArgs{Db: db, Registry: registry})
}

// Re-evaluate the current retail offer on each store and Stripe period.
type computeServerTierEnclavePrice struct{}

// A missing verified shape means a credits-only grant. A failed read
// defers the grant for the next delivery of this period.
func (self computeServerTierEnclavePrice) EnclaveHourNanoUsd(env operator.Env, ctx context.Context, shapeId string) (int64, bool, error) {
	source, err := ComputeTierPriceListSource(env)
	if err != nil {
		return 0, false, err
	}
	return source.EnclaveHourNanoUsd(ctx, shapeId)
}
