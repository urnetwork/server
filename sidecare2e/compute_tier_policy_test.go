//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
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

// The API's plan and price list names a private model only while its process holds a verified policy that pins the
// model: none before one is installed, the pinned model alone under it, and none once it is removed.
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
		remove := controller.InstallComputeTierPolicy(&controller.ComputeTierPolicy{Policy: func() *sidecar.ComputePolicy { return policy }})
		defer remove()
		check("under the policy", pinned.Models[0].Model)
		remove()
		check("after its removal")
	})
}
