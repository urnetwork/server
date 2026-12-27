// Read the broker's compute prices for purchase and renewal decisions.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// The providers this deployment enables and what compute_gamma.yml says of their payment, a new copy each call. A pending
// test puts its own in place.
var computeTierProviderSettings = func() *computeservice.ComputeProviderSettings {
	settings := computeservice.DefaultComputeProviderSettings()
	if name, err := server.Env(); err == nil {
		settings.Environment = name
	}
	// a file that does not read leaves the providers it opens closed, and the others' prices stand
	treasury, err := ReadComputeTreasuryConfig(nil)
	if err != nil {
		glog.Errorf("[compute]%s did not read, so Chutes' prices are not offered: %v\n", computeservice.GammaTreasuryConfigFileName, err)
	}
	return settings.WithTreasury(treasury)
}

// What this process lists private models by, as the compute host's HostDeps give the broker (computehost).
type ComputeTierPolicy struct {
	// The newest immutable policy verified under the deployment's trust roots.
	Policy func() *sidecar.ComputePolicy
	// Policy with the reason where it answers none (sidecar.ComputePolicyFollower.Current). nil: Policy is always known.
	Current func() (*sidecar.ComputePolicy, error)
	// Under a production policy, until when each TEE provider's own gate passes. nil passes none.
	TeeEligibility computeservice.ComputeCatalogTeeEligibility
}

// What the newest install gave; nil lists no private model.
var computeTierPolicy atomic.Pointer[ComputeTierPolicy]

// Installs what the tiers' price list filters the broker's catalog by, the policy and gates the compute host serves
// GET /v1/catalog under, so the list names exactly the private models a device can reach. Until a process installs
// one, its list names none. Answers what removes it, which leaves a later install in place.
func InstallComputeTierPolicy(policy *ComputeTierPolicy) func() {
	computeTierPolicy.Store(policy)
	return func() {
		computeTierPolicy.CompareAndSwap(policy, nil)
	}
}

// The newest policy installed here, nil for none and while no current ticket confirms it. Taskworker's jobs read their
// provider hosts from it.
func InstalledComputePolicy() *sidecar.ComputePolicy {
	installed := computeTierPolicy.Load()
	if installed == nil || installed.Policy == nil {
		return nil
	}
	return installed.Policy()
}

// The policy installed here with the reason where it answers none: sidecar.ErrComputePolicyUnconfirmed where this process
// does not know the newest, sidecar.ErrComputePolicyNotCurrent where none stands.
func installedComputePolicyCurrent() (*sidecar.ComputePolicy, error) {
	installed := computeTierPolicy.Load()
	switch {
	case installed == nil:
		return nil, fmt.Errorf("%w: this process follows none", sidecar.ErrComputePolicyUnconfirmed)
	case installed.Current != nil:
		return installed.Current()
	case installed.Policy != nil:
		if policy := installed.Policy(); policy != nil {
			return policy, nil
		}
	}
	return nil, sidecar.ErrComputePolicyNotCurrent
}

// Until when the gate installed here passes provider under policy, the zero time for none.
func installedComputeTeeEligibility(ctx context.Context, policy *sidecar.ComputePolicy, provider *sidecar.ComputePolicyProvider) time.Time {
	installed := computeTierPolicy.Load()
	if installed == nil || installed.TeeEligibility == nil {
		return time.Time{}
	}
	return installed.TeeEligibility(ctx, policy, provider)
}

// Why this process does not know the newest policy, or nil where it does, one that has ended included: a writer of the
// catalog takes a model out for a policy that ended, and for one it has not read yet it writes nothing.
func computePolicyKnown() error {
	if _, err := installedComputePolicyCurrent(); errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		return err
	}
	return nil
}

// The local model's release data in place of this release's. nil: this release's. A pending test puts its own in place.
var computeTierLocalRelease atomic.Pointer[[]byte]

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
	args := &computeservice.ComputePriceListSourceArgs{Db: db, Registry: registry}
	if policy := computeTierPolicy.Load(); policy != nil {
		args.Policy, args.TeeEligibility = policy.Policy, policy.TeeEligibility
	}
	if local := computeTierLocalRelease.Load(); local != nil {
		args.Local = *local
	}
	return computeservice.NewComputePriceListSource(args)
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
