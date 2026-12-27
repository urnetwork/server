//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Which private models the API's plan and price list names, by the policy its process holds.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// policy signed by fake's signer and verified as a host verifies its newest one at now.
func computeTierVerifiedPolicy(t testing.TB, fake *computetest.FakeComputePolicy, policy *sidecar.ComputePolicy, now time.Time) *sidecar.ComputePolicy {
	t.Helper()
	signed, err := fake.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := fake.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(signed.Document, signed.Signature, now)
	if err != nil {
		t.Fatalf("verify the signed policy: %v", err)
	}
	return verified
}

// The API's plan and price list names a private model only while its process holds a verified policy that pins the
// model and the model's provider passes its gate: none before one is installed or under one nobody verified, the pinned
// model alone under it, and none once it is removed.
func TestComputeTierPolicyListsPinnedPrivateModels(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()})
		if err != nil {
			t.Fatal(err)
		}
		policy := fake.NewPolicy(1)
		pinned := policy.Provider(string(computeservice.ComputeProviderIdChutes))
		rows := []*protocol.InferCatalogModel{}
		for _, name := range []string{pinned.Models[0].Model, "unpinned-model"} {
			rows = append(rows, &protocol.InferCatalogModel{
				Provider: pinned.Id, Model: name, ProviderModelId: pinned.Models[0].ProviderModelId,
				Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(pinned.Label), ServingCodeUnmeasured: true,
				Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: 131072, MaxOutput: 8192, Modalities: []string{"text"},
				InputNanoUsdPerMillion: 480_000_000, CachedInputNanoUsdPerMillion: 48_000_000, OutputNanoUsdPerMillion: 1_920_000_000,
			})
		}
		rows[1].ProviderModelId = "test/unpinned-model"
		now := world.clock.Now()
		if err := computeservice.NewComputeCatalogStore(db, computeservice.DefaultComputeBrokerSettings()).Publish(ctx, &computeservice.ComputeCatalogVersion{
			Version: 1, PublishedTime: now, ExposureTime: now,
			Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Models: rows},
		}); err != nil {
			t.Fatal(err)
		}
		check := func(phase string, want ...string) {
			t.Helper()
			status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/compute/tiers", "", nil)
			if err != nil || status != http.StatusOK {
				t.Fatalf("%s: GET /compute/tiers answered %d, %v", phase, status, err)
			}
			tiers, list := &sidecar.ComputeTiers{}, &computemodel.ComputePriceList{}
			if json.Unmarshal(body, tiers) != nil || json.Unmarshal(tiers.PriceList, list) != nil || len(list.Models) != len(want) {
				t.Fatalf("%s: the list names %d private models, want %v", phase, len(list.Models), want)
			}
			for index, name := range want {
				if list.Models[index].Model != name {
					t.Fatalf("%s: the list names %s, want %s", phase, list.Models[index].Model, name)
				}
			}
		}
		check("without a policy")
		verified := computeTierVerifiedPolicy(t, fake, policy, time.Now())
		gate := func(context.Context, *sidecar.ComputePolicy, *sidecar.ComputePolicyProvider) time.Time {
			return verified.NotAfter()
		}
		install := func(policy *sidecar.ComputePolicy, gate computeservice.ComputeCatalogTeeEligibility) func() {
			return controller.InstallComputeTierPolicy(&controller.ComputeTierPolicy{
				Policy: func() *sidecar.ComputePolicy { return policy }, TeeEligibility: gate,
			})
		}
		defer install(policy, gate)()
		check("under a policy nobody verified")
		defer install(verified, nil)()
		check("before the provider passes its gate")
		remove := install(verified, gate)
		defer remove()
		check("under the policy", pinned.Models[0].Model)
		remove()
		check("after its removal")
	})
}
