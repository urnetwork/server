//go:build sidecar_pending && sidecar_testhooks

package controller

// compute_provider_prices' run (compute_policy.go) under a policy that this process stops knowing, on Postgres.

import (
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// A policy that stops being confirmed once the run has begun: the run waits as one that begins without it does. Read as
// a policy that ended, it would publish the catalog without the policy's models.
func TestComputeProviderPricesRunStopsWhereThePolicyIsNoLongerConfirmed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		run, err := NewComputeProviderPricesRun(&ComputeProviderPricesArgs{
			Env: store.env, Clock: store.clock,
			// no seller is enabled, so the run reads none
			Registry: func(args *computeservice.ComputeProviderRegistryArgs) error {
				args.Settings = computeservice.DefaultComputeProviderSettings()
				return nil
			},
		})
		if err != nil {
			tb.Fatal(err)
		}
		readCount := 0
		defer InstallComputeTierPolicy(&ComputeTierPolicy{
			Policy: func() *sidecar.ComputePolicy { return nil },
			Current: func() (*sidecar.ComputePolicy, error) {
				readCount += 1
				if readCount == 1 {
					// the run's first look: one that ended is known
					return nil, sidecar.ErrComputePolicyNotCurrent
				}
				return nil, sidecar.ErrComputePolicyUnconfirmed
			},
		})()
		if err := run(store.ctx); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) || readCount < 2 {
			tb.Fatalf("a run whose policy is no longer confirmed: %v after %d reads", err, readCount)
		}
	})
}
