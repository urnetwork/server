//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-8's Also: a model its provider runs on fewer than two machines pages the rota and is listed unavailable with its
// reason, the provider's gate and the other seller's model untouched (DESIGN-COMPUTE §4.3's E7). The count is the
// provider's own, in the catalog compute_provider_prices reads each hour.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// How her device says why a model takes no new work.
const userTeepFewInstances = "too few of its provider's machines serve it now"

// installPrices' job for the seller's model, its catalog counting the machines the seller serves now. Answers the
// metrics the monitor pages from.
func (self *userTeeWorld) installCountedPrices(clock sidecar.Clock) *sidecartest.FakeMetrics {
	self.t.Helper()
	id := computeservice.ComputeProviderIdChutes
	seller := &userTeeListedSeller{ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: id}, models: func() []*computeservice.ComputeProviderModel {
		models := []*computeservice.ComputeProviderModel{}
		for _, model := range self.authority.models {
			// the 1.20 markup back to the listed price
			cost := func(microUsd int64) int64 { return microUsd * 1000 * 5 / 6 }
			models = append(models, &computeservice.ComputeProviderModel{
				ModelId: model.ModelId, Label: sidecar.ComputeLabelAp, Efforts: []sidecar.InferEffort{sidecar.InferEffortOff},
				ContextWindow: userTeeWindow, MaxOutput: userTeeMaxOutput, Tools: true, Modalities: []sidecar.InferModality{sidecar.InferModalityText},
				Holder: "anonymous", Region: userTeeRegion, ServingCodeUnmeasured: true,
				InputNanoGammaPerMillion: cost(model.InputMicroUsdPerMillion), OutputNanoGammaPerMillion: cost(model.OutputMicroUsdPerMillion),
				CachedInputNanoGammaPerMillion: cost(model.CachedInputMicroUsdPerMillion),
				Capacity:                       int64(len(self.seller.service.Instances(model.ModelId))), CapacityKnown: true,
				Cache: &computeservice.ComputeProviderCache{
					Mode: sidecar.InferCacheModeAutomatic, MinPrefixTokens: 1024, StepTokens: 128, HonorsSalt: true, ReportsCached: true, BillsCached: true,
				},
			})
		}
		return models
	}}
	args := &computeservice.ComputeProviderRegistryArgs{Settings: self.settings.Providers, Db: self.env.Db, Policy: self.verified.Load, Clock: clock,
		HttpClient: self.provider.HttpClient(), HotkeySigner: self.signer, SecretFile: func(string) ([]byte, error) {
			return fmt.Appendf(nil, "engy:\n  receipt_keys: [%x]\n", self.provider.ReceiptKey()), nil
		}}
	if err := computeservice.SetComputeProviderRegistryTestAdapters(args, map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{
		id: func(*computeservice.ComputeProviderArgs) (computeservice.ComputeProvider, error) { return seller, nil },
	}); err != nil {
		self.t.Fatal(err)
	}
	registry, err := computeservice.NewComputeProviderRegistry(args)
	if err != nil {
		self.t.Fatal(err)
	}
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	metrics := sidecartest.NewFakeMetrics(nil)
	job, err := computeservice.NewComputeProviderPricesJob(&computeservice.ComputeProviderPricesJobArgs{
		Registry: registry, Db: db, Policy: self.verified.Load, Clock: clock, Log: self.serviceLog.Logger("compute_provider_prices"), Metrics: metrics,
		TeeEligibility: func(_ context.Context, policy *sidecar.ComputePolicy, _ *sidecar.ComputePolicyProvider) time.Time {
			return policy.NotAfter()
		},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(work.InstallComputeProviderPrices(job.Run))
	return metrics
}

// See INTEGRATION.md, TEEP-8's Also.
func runUserTeep8FewInstances(t *testing.T) {
	const prompt, answer = "Juniper canary: file the harbor's lease.", "Maple canary: filed."
	// what the monitor's compute-model-instances-low pages from
	const paged = "urnetwork_compute_models_unavailable"
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second}, answer, "Filed again.", userTeepFewInstances)
	runUserTeeCaseOf(t, "TEEP-8", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		ptest := world.addBeside(userTeePublishedText(t, userTeeDisclosure))
		dana := world.addPerson(ctx, "user-teep-8-few-dana")
		clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
		world.relistAsBuilt(ctx)
		metrics := world.installCountedPrices(clock)
		own := userTeeSlug + "-" + userTeeModelPart
		hour := func(want float64) {
			t.Helper()
			clock.Advance(time.Hour)
			if listed := world.hourlyPrices(ctx); !slices.Contains(listed, own) {
				t.Fatalf("the hour lists %v without %s", listed, own)
			}
			if got := metrics.Value(paged, userTeeSlug); got != want {
				t.Fatalf("the page reads %v models short of machines, wanted %v", got, want)
			}
		}
		hour(0)
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		world.cutAt(ctx, 0, 1, dana)

		// The provider keeps one machine of the model. The next read finds it, pages, and lists the model with the reason:
		// no new call reaches the machine left.
		for _, machine := range service.Instances(userTeeModelId)[1:] {
			machine.Withdraw()
		}
		hour(1)
		dana.awaitEntry(ctx, userTeeModel, "unavailable", func(entry *sidecar.InferModelsEntry) bool {
			return entry != nil && strings.Contains(entry.Unavailable, userTeepFewInstances)
		})
		if other := userTeepEntry(dana.urListing(ctx), userTeepOtherModel); other == nil || other.Unavailable != "" {
			t.Fatalf("the other seller's model is listed as %+v", other)
		}
		agent.requireRefused(ctx, "File it now?", sidecar.InferErrorModelRefused, userTeepFewInstances)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, userTeepFewInstances)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		statuses, err := computeservice.NewComputeProviderStore(db, world.settings.Providers).Statuses(ctx)
		if err != nil || statuses[computeservice.ComputeProviderIdChutes] != computeservice.ComputeProviderStatusGated {
			t.Fatalf("one model short of machines left the provider %s: %v", statuses[computeservice.ComputeProviderIdChutes], err)
		}
		world.reached("the model short of machines")

		// A second machine, and the model takes work at the next read.
		if _, err := service.AddInstance(userTeeModelId, &computetest.FakeTeeInstanceArgs{Id: "machine-back", Region: userTeeRegion}); err != nil {
			t.Fatal(err)
		}
		hour(0)
		dana.awaitEntry(ctx, userTeeModel, "back", func(entry *sidecar.InferModelsEntry) bool { return entry != nil && entry.Unavailable == "" })
		agent.requireServed(ctx, "And now?", "Filed again.", userTeeRegion)

		world.requireUntaken(ptest)
		if calls := len(world.provider.Calls()); calls != 0 {
			t.Fatalf("a model short of machines sent %d calls to a provider with no TEE", calls)
		}
		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-8 prompt": "Juniper canary", "TEEP-8 answer": "Maple canary"})
	})
}

func TestE2eFeatSignedPolicyInstances(t *testing.T) {
	runUserTeep8FewInstances(t)
}
