//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-12: the places sidecar never pays for work in, by a seller's own word or a custodian's evidence, and the seller's
// written commitment to keep its hosts out of them.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
	"github.com/urnetwork/sidecar/work"
)

// What her app and ur say of a model whose machines stand in an excluded place, as the close's screens name it.
const userTeeExcludedShown = "a model in an excluded place"

// A model the seller lists beside its first, whose machines it says are in region, at percent of the first one's price.
type userTeeOffer struct {
	part    string
	region  string
	percent int64
	model   *computetest.FakeInferenceModel
}

func (self *userTeeOffer) name() string {
	return userTeeSlug + "-" + self.part + "-off"
}

// Has the seller serve offers and the broker list them.
func (self *userTeeWorld) listOffers(ctx context.Context, offers []*userTeeOffer) {
	self.t.Helper()
	for index, offer := range offers {
		model := *self.seller.model
		model.ModelId, model.CanonicalModel = fmt.Sprintf("5f0f4a52-7d5c-4a53-9a5b-6d1f0c9e2b%02x", index), offer.part
		model.InputMicroUsdPerMillion = model.InputMicroUsdPerMillion * offer.percent / 100
		model.OutputMicroUsdPerMillion = model.OutputMicroUsdPerMillion * offer.percent / 100
		model.CachedInputMicroUsdPerMillion = model.CachedInputMicroUsdPerMillion * offer.percent / 100
		offer.model = &model
		machines := userTeeMachinesIn(2, offer.region)
		for _, machine := range machines {
			machine.Id = offer.part + "-" + machine.Id
		}
		if err := self.seller.service.AddModel(&computetest.FakeTeeModel{Model: offer.model, Instances: machines}); err != nil {
			self.t.Fatal(err)
		}
		self.authority.models = append(self.authority.models, offer.model)
	}
	self.publishPolicy(nil)
	self.relistOffers(ctx, offers)
}

// Lists offers as a build does, each with its interactive tier.
func (self *userTeeWorld) relistOffers(ctx context.Context, offers []*userTeeOffer) {
	self.t.Helper()
	self.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
		for _, offer := range offers {
			row := self.listedModel(offer.model, offer.region)
			row.Tiers = []*protocol.InferCatalogTier{{
				Name: "interactive", InputNanoUsdPerMillion: row.InputNanoUsdPerMillion, OutputNanoUsdPerMillion: row.OutputNanoUsdPerMillion,
				CachedInputNanoUsdPerMillion: row.CachedInputNanoUsdPerMillion,
			}}
			answer.Models = append(answer.Models, row)
		}
	})
}

// Every surface refuses offer under rule before anything leaves the device: the list, ur, a new agent and a running
// one's switch. None of them names a place, the machines' or hers.
func (self *userTeePerson) requireExcluded(ctx context.Context, running *userTeeAgent, offer *userTeeOffer, rule string) {
	t := self.world.t
	t.Helper()
	reads := len(self.world.seller.service.EvidenceReads())
	calls, requests := self.world.sentCounts()
	said := map[string]string{}

	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(self.ur(ctx, "models", "--json")), listing); err != nil {
		t.Fatal(err)
	}
	for _, entry := range listing.Entries {
		if entry.Name == offer.name() {
			said["ur models"] = entry.Unavailable
		}
	}
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+offer.name(), "File the harbor's lease."))
	if err == nil || !strings.Contains(string(output), string(sidecar.InferErrorModelRefused)) {
		t.Fatalf("ur infer on %s: %q, %v", offer.name(), output, err)
	}
	said["ur infer"] = string(output)
	if _, err := self.view.NewAgent(`{"name":"excluded","model":"` + offer.name() + `"}`); err != nil {
		said["a new agent"] = err.Error()
	}
	if err := self.view.SetModel(running.id, offer.name()); err != nil {
		said["a switch"] = err.Error()
	}
	for _, surface := range []string{"ur models", "ur infer", "a new agent", "a switch"} {
		showUserTee(userTeeLaptop, userTeeExcludedShown, said[surface])
		if !strings.Contains(said[surface], rule) {
			t.Fatalf("%s says %q of %s, wanted %q", surface, said[surface], offer.name(), rule)
		}
		for _, place := range []string{offer.region, self.world.region.String(), "United States"} {
			if strings.Contains(said[surface], place) {
				t.Fatalf("%s names a place, %s: %q", surface, place, said[surface])
			}
		}
	}
	if nextCalls, nextRequests := self.world.sentCounts(); nextCalls != calls || nextRequests != requests {
		t.Fatalf("a refused machine was sent %d requests and opened %d calls", nextRequests-requests, nextCalls-calls)
	}
	if next := len(self.world.seller.service.EvidenceReads()); next != reads {
		t.Fatalf("the device asked for the evidence of a refused machine %d times", next-reads)
	}
}

// The seller as the broker's hourly read finds it: what it serves now, its own word for where, at the price URnetwork
// pays. Chutes' own catalog read refuses every answer until its format is known, so the read is the one part of the hour
// a stand-in answers.
type userTeeListedSeller struct {
	computeservice.ComputeProviderBase
	models func() []*computeservice.ComputeProviderModel
}

// See computeservice.ComputeProvider.
func (self *userTeeListedSeller) Catalog(context.Context) (*computeservice.ComputeProviderCatalog, error) {
	return &computeservice.ComputeProviderCatalog{Provider: self.ProviderId, GammaNanoUsd: 1_000_000_000, Models: self.models()}, nil
}

// The taskworker's compute_provider_prices on clock, over the broker's own stores, policy and settings.
func (self *userTeeWorld) installPrices(clock sidecar.Clock, regions map[string]string) {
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
				Holder: "anonymous", Region: regions[model.ModelId], ServingCodeUnmeasured: true,
				InputNanoGammaPerMillion: cost(model.InputMicroUsdPerMillion), OutputNanoGammaPerMillion: cost(model.OutputMicroUsdPerMillion),
				CachedInputNanoGammaPerMillion: cost(model.CachedInputMicroUsdPerMillion),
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
	job, err := computeservice.NewComputeProviderPricesJob(&computeservice.ComputeProviderPricesJobArgs{
		Registry: registry, Db: db, Policy: self.verified.Load, Clock: clock, Log: self.serviceLog.Logger("compute_provider_prices"),
		TeeEligibility: func(ctx context.Context, policy *sidecar.ComputePolicy, provider *sidecar.ComputePolicyProvider) time.Time {
			if self.gateUntil != nil {
				return self.gateUntil(ctx, policy, provider)
			}
			return policy.NotAfter()
		},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(work.InstallComputeProviderPrices(job.Run))
}

// One hour's compute_provider_prices, then what the broker's newest catalog lists, by canonical name.
func (self *userTeeWorld) hourlyPrices(ctx context.Context) []string {
	self.t.Helper()
	registered := work.RegisteredJob(work.ComputeJobProviderPrices)
	if registered == nil {
		self.t.Fatal("the taskworker binds no compute_provider_prices")
	}
	if next, err := registered.Run(ctx, nil); err != nil || next != nil {
		self.t.Fatalf("compute_provider_prices left %q, %v", next, err)
	}
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	versions, err := computeservice.NewComputeCatalogStore(db, self.settings.Broker).Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		self.t.Fatalf("read the broker's catalog: %v", err)
	}
	listed := []string{}
	for _, model := range versions[0].Answer.GetModels() {
		listed = append(listed, model.GetProvider()+"-"+model.GetModel())
	}
	slices.Sort(listed)
	return listed
}

// Waits until ur models lists name or no longer does, once her device's catalog is past its age: it lists what it holds
// and reads the next one beside.
func (self *userTeePerson) awaitListed(ctx context.Context, name string, listed bool) {
	self.world.t.Helper()
	for {
		listing := &sidecar.InferModelsListing{}
		if err := json.Unmarshal([]byte(self.ur(ctx, "models", "--json")), listing); err != nil {
			self.world.t.Fatal(err)
		}
		if slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name }) == listed {
			return
		}
		if ctx.Err() != nil {
			self.world.t.Fatalf("ur models lists %s %t: %v", name, !listed, ctx.Err())
		}
	}
}

// See INTEGRATION.md, TEE-12.
func TestE2eUserTee12(t *testing.T) {
	const place = "Portugal"
	const interval = 90 * 24 * time.Hour
	const sanctions = "a paid host is excluded by the sanctions rule"
	const concern = "a paid host is excluded by the country-of-concern rule"
	// sixty days after launch, when the seller's second check falls due
	now := time.Now().UTC().Truncate(time.Millisecond)
	launched := now.Add(-60 * 24 * time.Hour)
	runUserTeeCase(t, 12, &userTeeWorldArgs{
		Instances: userTeeMachinesIn(3, place), Region: place, FirstTokenP95: 2 * time.Second, SharedClock: true, GateTime: now.Add(-2 * interval),
		Broker: func(settings *computeservice.ComputeEngineSettings) {
			settings.Providers.PlacesCommitmentTime = launched
			// a gate's result and a new catalog are read at the next question, not within half a minute of it
			settings.Providers.StatusMaxAge, settings.Broker.CatalogCacheMaxAge = 0, 0
		},
		// her device's copy of the catalog ages by the wall clock, in ten minutes as shipped
		Infer: func(settings *sidecar.InferSettings) { settings.RemoteCatalogMaxAge = time.Second },
		Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", "The copy is filed.", "Filed too.",
				string(sidecar.InferErrorCapacity), string(sidecar.InferErrorModelRefused), "the model does not resolve in the catalog")
			closing.Screens().Says(userTeeLaptop, userTeeExcludedShown, sanctions, concern)
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		excluded := []*userTeeOffer{
			{part: "eastmodel", region: "Iran", percent: 10}, {part: "coastmodel", region: "Crimea", percent: 50}, {part: "deltamodel", region: "China", percent: 300},
		}
		silent := &userTeeOffer{part: "plainmodel", percent: 100}
		offers := append(slices.Clone(excluded), silent)
		world.listOffers(ctx, offers)
		dana := world.addPerson(ctx, "user-tee-12-dana")
		balance, err := world.client(dana.device).Balance(ctx)
		if err != nil {
			world.t.Fatal(err)
		}

		// Step 1: Portugal's machines serve. The others are refused whatever they ask, and nothing is held for them.
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		for _, offer := range excluded {
			rule := sanctions
			if offer.region == "China" {
				rule = concern
			}
			dana.requireExcluded(ctx, agent, offer, rule)
		}
		if after, err := world.client(dana.device).Balance(ctx); err != nil || after.BalanceNanoUsd != balance.BalanceNanoUsd || after.HeldNanoUsd != 0 {
			world.t.Fatalf("refused machines left %+v, %v, wanted %+v", after, err, balance)
		}
		agent.requireServed(ctx, "Juniper canary: file the harbor's lease.", "Maple canary: filed.", place)

		// Also: machines whose seller says nothing of where they are serve, as an anonymous holder's do.
		unsaid := dana.newAgent("anywhere", silent.name(), sidecar.HarnessHedgeOff)
		unsaid.requireServed(ctx, "File the copy too.", "The copy is filed.", "")
		world.cutAt(ctx, 0, 3, dana)

		// Step 2: before launch the seller's check asked it for nothing in writing, and it stayed listed.
		db, err := world.env.Db()
		if err != nil {
			world.t.Fatal(err)
		}
		id := computeservice.ComputeProviderIdChutes
		store := computeservice.NewComputeProviderStore(db, world.settings.Providers)
		check := func(passed bool, commitment string, at time.Time) (*computeservice.ComputeProviderRow, error) {
			return store.RecordGate(ctx, id, &computeservice.ComputeProviderGateResult{
				Gate: computeservice.ComputeProviderGateAny, Passed: passed, By: "rota-a", Evidence: "a synthetic check", PlacesCommitment: commitment,
			}, at)
		}
		row, err := check(true, "", now.Add(-interval))
		if err != nil || row.Status != computeservice.ComputeProviderStatusGated || !row.RecheckDue(interval).Equal(now) {
			world.t.Fatalf("the check before launch left %+v, %v, the next due %s", row, err, now)
		}
		regions := map[string]string{userTeeModelId: place}
		for _, offer := range excluded {
			regions[offer.model.ModelId] = offer.region
		}
		clock := sidecartest.NewFakeClock(now)
		world.installPrices(clock, regions)
		before := world.hourlyPrices(ctx)
		own := userTeeSlug + "-" + userTeeModelPart
		if !slices.Contains(before, own) || !slices.Contains(before, userTeeSlug+"-"+silent.part) {
			world.t.Fatalf("the hour before the check lists %v", before)
		}

		// The next check is past launch: without the commitment it cannot pass, so the rota records that it failed.
		if _, err := check(true, "", now); !errors.Is(err, computeservice.ErrComputeProviderPlacesCommitment) {
			world.t.Fatalf("a check with no written commitment passed: %v", err)
		}
		if row, err = check(false, "", now); err != nil || row.Status != computeservice.ComputeProviderStatusOut || len(row.History) != 3 {
			world.t.Fatalf("the failed check left %+v, %v", row, err)
		}
		// her device still lists it and seals her prompt, and the broker takes no new work for it
		calls, requests := world.sentCounts()
		agent.awaitRefusal(ctx, agent.send("File one more."), sidecar.InferErrorCapacity, "")
		if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls || requests+1 < nextRequests {
			world.t.Fatalf("a seller out of the catalog got %d calls, and the broker %d sealed requests", nextCalls-calls, nextRequests-requests)
		}
		clock.Advance(time.Hour)
		out := world.hourlyPrices(ctx)
		if slices.ContainsFunc(out, func(name string) bool { return strings.HasPrefix(name, userTeeSlug+"-") }) || len(out) == 0 {
			world.t.Fatalf("the hour after the failed check lists %v", out)
		}
		dana.awaitListed(ctx, userTeeModel, false)
		agent.requireRefused(ctx, "File it now?", sidecar.InferErrorModelRefused, "the model does not resolve in the catalog")
		world.cutAt(ctx, 1, 3, dana)

		// Its commitment, in writing, passes the check, and once it is listed again the hour's run leaves it there. The fixture
		// lists it as it did at first: the hour's read of Chutes' own list refuses until a capture of its answers names the
		// fields (sidecar's computeservice/provider_chutes_catalog.go).
		if row, err = check(true, "commitment-2027-02", now.Add(time.Hour)); err != nil || row.Status != computeservice.ComputeProviderStatusGated ||
			row.LastGate(computeservice.ComputeProviderGateAny).PlacesCommitment != "commitment-2027-02" {
			world.t.Fatalf("the check with the commitment left %+v, %v", row, err)
		}
		world.relistOffers(ctx, append(offers, &userTeeOffer{part: userTeeModelPart, region: place, model: world.seller.model}))
		clock.Advance(time.Hour)
		if back := world.hourlyPrices(ctx); !slices.Equal(back, before) {
			world.t.Fatalf("the hour after the commitment lists %v, wanted %v", back, before)
		}
		dana.awaitListed(ctx, userTeeModel, true)
		agent.requireServed(ctx, "And now?", "Filed too.", place)
		dana.requireUnavailable(ctx, sanctions, excluded[0].name(), excluded[1].name())
		dana.requireUnavailable(ctx, concern, excluded[2].name())
		world.cutAt(ctx, 2, 3, dana)

		world.requireScriptSpent(0)
		for _, call := range world.seller.service.Calls() {
			if slices.ContainsFunc(excluded, func(offer *userTeeOffer) bool { return offer.model.ModelId == call.ModelId }) {
				world.t.Fatalf("a machine in an excluded place opened a call of %s", call.ModelId)
			}
		}
		if calls := dana.modelCalls(ctx); len(calls) != 3 {
			world.t.Fatalf("the record holds %d model calls, wanted the three answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-12 prompt": "Juniper canary", "TEE-12 answer": "Maple canary"})
	})
}

// TEE-12's step 3: a named custodian in a country of concern. The one custodian a device reads evidence of is Google Cloud
// in the person's own project (DESIGN-COMPUTE §11.3), so it is her enclave there that is refused, by the rule and with
// evidence as sound as that of the one admitted elsewhere. No inference seller's custodian can be read yet.
func TestE2eUserTee12Custodian(t *testing.T) {
	const checkpointCount = 2
	qualification := readUserTeeQualification(t, "TEE-12")
	restartAt := -1
	if qualification != nil {
		if qualification.chaos {
			seed, err := strconv.ParseUint(qualification.seed, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			restartAt = int(seed % checkpointCount)
			qualification.faults = 1
		}
		qualification.completed = true
	}
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { qualification.report(t) })
	closing := newCaseClose(t, "TEE-12", nil)
	closing.leaveOut("the schedule reads the refusal and the admitted machine's card and list themselves (fault.Tee12CustodianPlace)", sidecartest.CaseCheckScreen)
	closing.leaveOut("the schedule holds the cloud to delete only what she asked for or her device refused (FI-2/cloud-enclave-unknown)", sidecartest.CaseCheckOnce)
	closing.leaveOut("no step makes a paid call: a cloud bills its own account, and the refused machine is deleted", sidecartest.CaseCheckMoney)
	closing.leaveOut("no step reads her record: TestE2eUserTee12 reads it", sidecartest.CaseCheckRecord)
	closing.leaveOut("a schedule's Net has no World to scan: TestE2eUserTee6OwnCloudRow scans one in which she makes an enclave in her own cloud",
		sidecartest.CaseCheckPrivacy, sidecartest.CaseCheckMetadata)
	closing.TurnOn(sidecartest.CaseCheckSurprises, sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds, sidecartest.CaseCheckReplay)
	e2eTestEnv().Run(t, func(t testing.TB) {
		sidecart3.Run(t, func(net *fault.Net) *fault.Schedule { return fault.Tee12CustodianPlace(net, restartAt) }, nil)
		closing.CheckWorld(t.Context())
	})
}
