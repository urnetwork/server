//go:build sidecar_pending && sidecar_testhooks

package controller

// What reads this process's policy (compute_policy.go, compute_tier_prices.go) on Postgres: compute_provider_prices' run
// under a policy that the process stops knowing, and the API's price list.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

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

// The API's price list names a private model only while the process holds a verified policy that pins it: it reads the
// installed policy and its gate at each request (CACHE-20). sidecare2e's TestComputeTierPolicyListsPinnedPrivateModels
// asks the same over HTTP.
func TestComputeTierPriceListReadsTheInstalledPolicy(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		db, err := store.env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()})
		if err != nil {
			tb.Fatal(err)
		}
		unverified := fake.NewPolicy(1)
		pinned := unverified.Provider(string(computeservice.ComputeProviderIdChutes))
		now := time.Now()
		if err := computeservice.NewComputeCatalogStore(db, computeservice.DefaultComputeBrokerSettings()).Publish(store.ctx, &computeservice.ComputeCatalogVersion{
			Version: 1, PublishedTime: now, ExposureTime: now,
			Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Models: []*protocol.InferCatalogModel{{
				Provider: pinned.Id, Model: pinned.Models[0].Model, ProviderModelId: pinned.Models[0].ProviderModelId,
				Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(pinned.Label), ServingCodeUnmeasured: true,
				Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: 131072, MaxOutput: 8192, Modalities: []string{"text"},
				InputNanoUsdPerMillion: 480_000_000, CachedInputNanoUsdPerMillion: 48_000_000, OutputNanoUsdPerMillion: 1_920_000_000,
			}}},
		}); err != nil {
			tb.Fatal(err)
		}
		signed, err := fake.Sign(unverified, computetest.FakePolicySignerPolicy)
		if err != nil {
			tb.Fatal(err)
		}
		verifier, err := fake.Verifier(false)
		if err != nil {
			tb.Fatal(err)
		}
		verified, err := verifier.Verify(signed.Document, signed.Signature, now)
		if err != nil {
			tb.Fatal(err)
		}
		listed := func() int {
			tb.Helper()
			source, err := ComputeTierPriceListSource(store.env)
			if err != nil {
				tb.Fatal(err)
			}
			list, err := source.PriceList(store.ctx)
			if err != nil {
				tb.Fatal(err)
			}
			return len(list.Models)
		}
		if count := listed(); count != 0 {
			tb.Fatalf("without a policy the list names %d private models", count)
		}
		remove := InstallComputeTierPolicy(&ComputeTierPolicy{
			Policy: func() *sidecar.ComputePolicy { return verified },
			TeeEligibility: func(context.Context, *sidecar.ComputePolicy, *sidecar.ComputePolicyProvider) time.Time {
				return verified.NotAfter()
			},
		})
		defer remove()
		if count := listed(); count != 1 {
			tb.Fatalf("under the installed policy the list names %d private models, want the pinned one", count)
		}
		remove()
		if count := listed(); count != 0 {
			tb.Fatalf("after the policy's removal the list names %d private models", count)
		}
	})
}
