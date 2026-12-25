//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-5: the bench measures each model's hit rate on its own runs, the signed policy carries it, and Dana's device
// prices her runs and her picker with it. The bench's runs are real Harness runs on a device of its own, and the policy
// is built by the release's builder (user_cache_run_fixture_test.go holds the sellers).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"google.golang.org/protobuf/proto"
)

const (
	// The second seller of the same model: cheaper fresh input, and almost nothing off for cached input.
	userCache5Other           = "hippius"
	userCache5OtherModel      = userCache5Other + "-testmodel-off"
	userCache5OtherInput      = 800_000_000
	userCache5OtherCached     = 700_000_000
	userCache5Strength        = "strong"
	userCache5TaskInput       = 1_000_000
	userCache5TaskOutput      = 20_000
	userCache5BenchCalls      = 12
	userCache5ShortBenchCalls = 9
	userCache5ReleaseNote     = "The seller dropped its cache between calls while it moved machines."
	userCache5BaselineName    = "Fixture model"
)

// The bench's measured rates price Dana's first run of a program, and the seller her device names for code tasks. What
// that run used prices her second.
func TestE2eUserCache5(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "CACHE-5", "default")
	closing := newCaseClose(t, "CACHE-5", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		clock := &directFixtureClock{}
		seller := newUserCacheSeller(t, clock, nil)
		signUserCachePolicy(t, world, func(policy *sidecar.ComputePolicy) {
			other := policy.Provider(userCache5Other)
			other.Models = append(other.Models, &sidecar.ComputePolicyModel{Model: "testmodel", ProviderModelId: "fixture-other-testmodel"})
		})
		publishUserCacheListing(t, ctx, world, func(answer *protocol.InferCatalogAnswer) {
			index := slices.IndexFunc(answer.Models, func(model *protocol.InferCatalogModel) bool { return model.Provider == userTeeProvider })
			other := proto.Clone(answer.Models[index]).(*protocol.InferCatalogModel)
			other.Provider, other.ProviderModelId = userCache5Other, "fixture-other-testmodel"
			other.InputNanoUsdPerMillion, other.CachedInputNanoUsdPerMillion = userCache5OtherInput, userCache5OtherCached
			answer.Models = append(answer.Models, other)
		})

		// the bench runs both sellers over code and research, on its own device
		bench := newUserCache5Device(t, ctx, world, seller, clock, "cache-bench")
		runs := map[string][]harnessbench.CacheRun{}
		for _, task := range []struct {
			model, taskType string
			calls           int
			evicted         bool
		}{
			{model: userPolicyTee, taskType: string(sidecar.PickerBuild), calls: userCache5BenchCalls, evicted: false},
			{model: userPolicyTee, taskType: string(sidecar.PickerResearch), calls: userCache5BenchCalls, evicted: true},
			// too short to count, whatever it read
			{model: userPolicyTee, taskType: string(sidecar.PickerBuild), calls: userCache5ShortBenchCalls, evicted: true},
			{model: userCache5OtherModel, taskType: string(sidecar.PickerBuild), calls: userCache5BenchCalls, evicted: false},
			{model: userCache5OtherModel, taskType: string(sidecar.PickerResearch), calls: userCache5BenchCalls, evicted: false},
		} {
			usage := bench.run(t, ctx, task.model, task.calls, task.evicted)
			runs[task.model] = append(runs[task.model], harnessbench.CacheRun{TaskType: task.taskType, Strength: userCache5Strength, Calls: usage})
		}
		policy := bench.caller.policyDevice.Store.Newest()
		previous := []sidecar.InferBenchCache{{TaskType: string(sidecar.PickerResearch), Strength: userCache5Strength, InputTokens: 100, CachedTokens: 95}}
		changes := map[string]*sidecar.ComputePolicyModelChange{}
		for _, model := range []string{userPolicyTee, userCache5OtherModel} {
			entry := bench.entry(t, ctx, model)
			last := previous
			if model != userPolicyTee {
				last = nil
			}
			report, err := harnessbench.MeasureCache(nil, entry.Provider, "testmodel", entry.Remote.ProviderModelId, entry.Remote.Cache, runs[model], last)
			if err != nil {
				t.Fatal(err)
			}
			userCache5RequireReport(t, model, report, runs[model])
			note := ""
			if model == userPolicyTee {
				// research on this seller fell under the floor: the release stops and names why
				if _, err := report.PolicyChange(""); err == nil || !strings.Contains(err.Error(), string(sidecar.InferCacheMissProvider)) ||
					!strings.Contains(err.Error(), string(sidecar.PickerResearch)) {
					t.Fatalf("the bench let a rate under its floor through, or named no cause: %v", err)
				}
				note = userCache5ReleaseNote
			}
			if changes[model], err = report.PolicyChange(note); err != nil {
				t.Fatal(err)
			}
		}

		// the release builds the next policy from the reviewed changes, and its holders sign it
		built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: policy, Changes: &sidecar.ComputePolicyChangeSet{Models: []*sidecar.ComputePolicyModelChange{changes[userPolicyTee], changes[userCache5OtherModel]}},
		})
		if err != nil {
			t.Fatalf("build the policy that carries the bench's rates: %v", err)
		}
		signed, err := world.fakePolicy.Sign(built.Policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
		if err != nil {
			t.Fatal(err)
		}
		world.policy = signed
		world.tickets.Publish(signed)
		world.tickets.Sit(batch)

		// Dana's device verifies that policy, and `ur models` shows its rates
		dana := newUserCache5Device(t, ctx, world, seller, clock, "dana-cache-place")
		cli := newUserModelPolicyCli(t, ctx, executable, dana.core)
		output, err := cli.command(ctx, cli.executable, "models", "--json").Output()
		if err != nil {
			t.Fatalf("ur models: %v", err)
		}
		listed := &sidecar.InferModelsListing{}
		if err := json.Unmarshal(output, listed); err != nil {
			t.Fatal(err)
		}
		for model, change := range changes {
			index := slices.IndexFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == model })
			if index < 0 || !listed.Entries[index].Signed || !slices.Equal(listed.Entries[index].BenchCache, change.BenchCache) {
				t.Fatalf("ur models does not show %s with the bench's rates %+v:\n%s", model, change.BenchCache, userCacheClip(string(output)))
			}
		}

		// a code task as her release projects it: the bench's rate makes the seller with the cheaper cached input cheapest
		estimate := &sidecar.InferTaskEstimate{TaskType: string(sidecar.PickerBuild), Strength: userCache5Strength,
			InputTokens: userCache5TaskInput, OutputTokens: userCache5TaskOutput, Solved: 1}
		rates := map[string]float64{}
		for model, change := range changes {
			index := slices.IndexFunc(change.BenchCache, func(row sidecar.InferBenchCache) bool { return row.TaskType == estimate.TaskType })
			rates[model] = sidecar.InferCacheHitRate(change.BenchCache[index].CachedTokens, change.BenchCache[index].InputTokens)
		}
		userCache5RequirePicker(t, dana, changes, rates)
		listed = dana.place(t, ctx, nil, rates)
		if listed.TaskPlacement != userPolicyTee {
			t.Fatalf("a code task is cheapest on %q, want %s at the bench's rates %v", listed.TaskPlacement, userPolicyTee, rates)
		}

		// she saves a program and runs it on that seller. The run and its program have no history, so its record says what
		// it should cost at the bench's rate for code
		program := dana.save(t, ctx, listed.TaskPlacement)
		seller.busy(run, 2)
		placed, observed := dana.runProgram(t, ctx, program)
		userCache5RequirePlacement(t, "Dana's first run", placed, sidecar.InferPlacementFromBench, rates[userPolicyTee], &sidecar.InferUsage{
			InputTokens: userCache5TaskInput, OutputTokens: userCache5TaskOutput})
		if observed.CachedTokens != 0 || observed.InputTokens == 0 {
			t.Fatalf("Dana's first run read %d of %d input tokens from a cache its seller had dropped", observed.CachedTokens, observed.InputTokens)
		}

		// the first run read nothing from the cache, and the second is priced from what the first used
		placed, _ = dana.runProgram(t, ctx, program)
		userCache5RequirePlacement(t, "Dana's second run", placed, sidecar.InferPlacementFromProgram, 0, observed)
		// at that share the other seller is the cheaper one, though a run stays with the seller its person picked
		next := *estimate
		next.PreviousRun = observed
		second := dana.place(t, ctx, &next, map[string]float64{userPolicyTee: 0, userCache5OtherModel: 0})
		if second.TaskPlacement != userCache5OtherModel {
			t.Fatalf("a code task is cheapest on %q, want %s at her first run's share", second.TaskPlacement, userCache5OtherModel)
		}
		seller.requireAskedAgain(t, run)
		// neither seller takes credits: the bench's runs and Dana's cost their networks nothing here. Each of the bench's runs
		// is an agent of its own, and Dana's two are her one program's
		wallets := []*payWallet{}
		for _, person := range []struct {
			device     *userCache5Device
			agentCount int
		}{{device: bench, agentCount: bench.runs}, {device: dana, agentCount: 1}} {
			wallet := paySoloWallet(person.device.network, closing.tierNote(ctx, t, person.device.network), directFixtureFunding, 0, nil)
			wallet.statements = slices.Concat([]string{"repo_create(agents)"}, slices.Repeat([]string{"repo_create(agent)"}, person.agentCount), wallet.statements)
			wallets = append(wallets, wallet)
		}
		closing.expectWallets(ctx, t, wallets...)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A device whose Harness runs on the two sellers.
type userCache5Device struct {
	network *WorldNetwork
	seller  *userCacheSeller
	caller  *directComputeCaller
	core    *sidecar.Sidecar
	host    *sidecar.Harness
	app     *sdk.Sidecar
	view    *sdk.SidecarHarness
	record  *sidecar.SidecarRecord
	// its member's vault
	vaultId sidecar.Id
	runs    int
}

// Enrolls a network of one device on the world's newest policy.
func newUserCache5Device(t testing.TB, ctx context.Context, world *directComputeWorld, seller *userCacheSeller, clock sidecar.Clock, name string) *userCache5Device {
	t.Helper()
	network := newUserCacheNetwork(t, ctx, world, name, 1, func(_ int, settings *sidecar.SidecarSettings) {
		userCacheHarnessSettings(settings, clock)
	})
	core := network.callers[0].device.Sidecar()
	seller.install(t, ctx, world, network.callers[0], nil)
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	app := net6SdkApp(t, ctx, core, append(userCacheRunHarnessMethods(core), userCache5ProgramMethods(core)...))
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	return &userCache5Device{network: network.WorldNetwork, seller: seller, caller: network.callers[0], core: core, host: harness, app: app, view: view, record: network.records[0], vaultId: network.vaultId}
}

// The program methods ur daemon serves the app, over running's own programs and runs.
func userCache5ProgramMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return sidecar.NewDaemonProgramMethods(&sidecar.DaemonProgramArgs{
		List: func(context.Context, *sidecar.DaemonCall, string) (*sidecar.ProgramList, error) {
			return running.ProgramList()
		},
		Run: func(ctx context.Context, _ *sidecar.DaemonCall, _ string, args *sidecar.ProgramRunArgs) (*sidecar.ProgramRunResult, error) {
			runs, err := running.ProgramRun()
			if err != nil {
				return nil, err
			}
			return runs.Start(ctx, args)
		},
		HarnessAncestor: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || running.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		},
	})
}

// Saves a program of one agent that runs code tasks on model, as Dana confirms it.
func (self *userCache5Device) save(t testing.TB, ctx context.Context, model string) *userCache9Program {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	const name = "shelf-count"
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Counts the fixture store's shelves", Entry: name,
		Agents: []sidecar.ProgramAgent{{Role: "Counter", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Task: string(sidecar.PickerBuild), Instructions: "Count every shelf of the fixture's store.",
			// the run's calls are its own turns alone
			Hedge: sidecar.HarnessHedgeOff, Reviewer: &sidecar.HarnessReviewer{Model: "auto", On: false},
		}}}, Trusted: true}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save the program: %v", err)
	}
	userBot4Flush(ctx, t, self.record)
	return &userCache9Program{id: program.Id, name: name, app: self.app, harness: self.host}
}

// Runs program from the app on a seller that dropped its cache, and answers the placement the run's record starts with
// and the usage its call reported.
func (self *userCache5Device) runProgram(t testing.TB, ctx context.Context, program *userCache9Program) (*sidecar.InferRunPlacement, *sidecar.InferUsage) {
	t.Helper()
	self.seller.cache.EvictAll()
	self.seller.script(t, userCacheText("The shelves are counted."))
	agent := program.run(ctx, t)
	runId := agent.Run().Id()
	agent.Close()
	userBot4Flush(ctx, t, self.record)
	entries, err := readUserBot7Session(ctx, self.record.SessionReader(), self.vaultId, runId)
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range entries {
		if each.entry.Type() != sidecar.HarnessPiEntryModelChange {
			continue
		}
		placement := &sidecar.InferRunPlacement{}
		if err := json.Unmarshal(each.entry.Field("placement"), placement); err != nil {
			t.Fatalf("the run's first model change holds no placement: %v", err)
		}
		view, err := self.record.SessionReader().Open(ctx, self.vaultId, runId)
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Calls) != 1 || view.Calls[0].Body == nil {
			t.Fatalf("the program's run holds %d calls, want its one turn", len(view.Calls))
		}
		call := view.Calls[0].Body
		return placement, &sidecar.InferUsage{InputTokens: call.GetInputTokens(), CachedTokens: call.GetCacheReadTokens(), OutputTokens: call.GetOutputTokens()}
	}
	t.Fatalf("the run's %d entries hold no model change", len(entries))
	return nil, nil
}

// Requires a run on Dana's seller to be expected to use tokens, at a share of cached input that came from from.
func userCache5RequirePlacement(t testing.TB, name string, placed *sidecar.InferRunPlacement, from string, rate float64, tokens *sidecar.InferUsage) {
	t.Helper()
	nanoUsd := ((userCacheInputNanoUsd*(1-rate)+userCacheCachedNanoUsd*rate)*float64(tokens.InputTokens) + userCacheOutputNanoUsd*float64(tokens.OutputTokens)) / 1_000_000
	if placed.Provider != userTeeProvider || placed.From != from || placed.InputTokens != tokens.InputTokens || placed.OutputTokens != tokens.OutputTokens ||
		1 < math.Abs(float64(placed.CachedPpm)-rate*1_000_000) || 1 < math.Abs(float64(placed.CachedTokens)-rate*float64(tokens.InputTokens)) ||
		1 < math.Abs(float64(placed.NanoUsd)-nanoUsd) {
		t.Fatalf("%s is placed at %+v, want %.0f nano-USD for %d input and %d output tokens at a share of %.4f from %q", name, placed, nanoUsd,
			tokens.InputTokens, tokens.OutputTokens, rate, from)
	}
}

// Runs one agent for calls calls on model, the seller's cache dropped before each where evicted, and answers each call's
// usage as the device counted and labeled it.
func (self *userCache5Device) run(t testing.TB, ctx context.Context, model string, calls int, evicted bool) []*sidecar.InferUsage {
	t.Helper()
	self.runs += 1
	agent := newUserCacheAgent(t, self.view, self.host, fmt.Sprintf(`{"name":"bench-%d","model":%q}`, self.runs, model))
	events := newUserCacheEvents(t, agent)
	usage := []*sidecar.InferUsage{}
	for call := range calls {
		if evicted {
			self.seller.cache.EvictAll()
		}
		self.seller.script(t, userCacheText(fmt.Sprintf("Shelf %d is counted.", call)))
		for _, event := range userCachePrompt(t, ctx, self.view, agent, events, fmt.Sprintf("Count shelf %d of the fixture's store.", call)) {
			if event.Type != sidecar.HarnessEventUsage {
				continue
			}
			read := &sidecar.InferUsage{CacheMiss: event.CacheMiss()}
			if !event.Decode("inputTokens", &read.InputTokens) || !event.Decode("cachedTokens", &read.CachedTokens) || !event.Decode("outputTokens", &read.OutputTokens) {
				t.Fatalf("a call shows no counts: %s", userCacheEventText(event))
			}
			usage = append(usage, read)
		}
	}
	if len(usage) != calls {
		t.Fatalf("a run of %d calls shows %d", calls, len(usage))
	}
	agent.Close()
	return usage
}

// The model as the device's own catalog holds it.
func (self *userCache5Device) entry(t testing.TB, ctx context.Context, model string) *sidecar.InferCatalogEntry {
	t.Helper()
	router, err := self.core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := router.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resolution, err := catalog.Resolve(model, "")
	if err != nil {
		t.Fatal(err)
	}
	return resolution.Entry
}

// Prices a code task on the device's list, the release's own where estimate is nil, and requires each seller's cost per
// solved task to use its rate.
func (self *userCache5Device) place(t testing.TB, ctx context.Context, estimate *sidecar.InferTaskEstimate, rates map[string]float64) *sidecar.InferModelsListing {
	t.Helper()
	listing, err := self.core.InferModels(ctx, &sidecar.InferModelsFilter{Task: string(sidecar.PickerBuild), All: true, TaskEstimate: estimate}, nil)
	if err != nil {
		t.Fatal(err)
	}
	priced := 0
	for _, entry := range listing.Entries {
		rate, ok := rates[entry.Name]
		if !ok {
			continue
		}
		priced += 1
		want := userCache5Cost(entry.Name, rate)
		if entry.SolvedTaskNanoUsd == nil || math.Abs(*entry.SolvedTaskNanoUsd-want) > 1 {
			t.Fatalf("%s costs %v for a solved task at a share of %.4f, want %.0f nano-USD", entry.Name, userCache5Price(entry), rate, want)
		}
	}
	if priced != len(rates) {
		t.Fatalf("the device priced %d sellers, want %d", priced, len(rates))
	}
	return listing
}

// The entry's price of a solved task, for a failure.
func userCache5Price(entry *sidecar.InferModelsEntry) string {
	if entry.SolvedTaskNanoUsd == nil {
		return "nothing it can say"
	}
	return fmt.Sprintf("%.0f nano-USD", *entry.SolvedTaskNanoUsd)
}

// A code task's cost in nano-USD at a cached share: input at the two prices, and the output.
func userCache5Cost(model string, rate float64) float64 {
	fresh, cached := float64(userCacheInputNanoUsd), float64(userCacheCachedNanoUsd)
	if model == userCache5OtherModel {
		fresh, cached = userCache5OtherInput, userCache5OtherCached
	}
	return ((fresh*(1-rate)+cached*rate)*userCache5TaskInput + userCacheOutputNanoUsd*userCache5TaskOutput) / 1_000_000
}

// Requires one row for each task type the bench ran for ten calls or more: all their input counted, the share beside its
// ceiling, and the causes of what fell short.
func userCache5RequireReport(t testing.TB, model string, report *harnessbench.CacheReport, runs []harnessbench.CacheRun) {
	t.Helper()
	if len(report.Rows) != 2 {
		t.Fatalf("the bench reports %d rows for %s, want one for each of 2 task types", len(report.Rows), model)
	}
	for _, row := range report.Rows {
		input, cached, ceiling := uint64(0), uint64(0), uint64(0)
		for _, run := range runs {
			if run.TaskType != row.Measurement.TaskType || len(run.Calls) < 10 {
				continue
			}
			before := uint64(0)
			for _, call := range run.Calls {
				input, cached = input+call.InputTokens, cached+call.CachedTokens
				if 1024 <= before {
					// what the call before left, in the seller's steps of 128
					ceiling += before - before%128
				}
				before = call.InputTokens
			}
		}
		if row.Measurement.InputTokens != input || row.Measurement.CachedTokens != cached || row.Measurement.Strength != userCache5Strength ||
			row.HitRate != sidecar.InferCacheHitRate(cached, input) || row.Measurement.CeilingTokens != ceiling || row.Ceiling < row.HitRate {
			t.Fatalf("the bench reports %+v for %s, its runs counted %d input and %d cached tokens under a ceiling of %d", row, model, input, cached, ceiling)
		}
		dropped := model == userPolicyTee && row.Measurement.TaskType == string(sidecar.PickerResearch)
		if row.BelowFloor != dropped || (row.Misses[string(sidecar.InferCacheMissProvider)] != 0) != dropped {
			t.Fatalf("the bench reports %+v for %s's %s, whose cache was dropped: %t", row, model, row.Measurement.TaskType, dropped)
		}
	}
}

// The picker prices a finished code task through goodput's token classes at the same share: the release splits the
// projection's input by the bench's rate, and Dana's app, on that release, shows it in the picker beside the bench's own
// rates in Settings > Models.
func userCache5RequirePicker(t testing.TB, dana *userCache5Device, changes map[string]*sidecar.ComputePolicyModelChange, rates map[string]float64) {
	t.Helper()
	prices := map[string]sidecar.PickerClasses{
		userPolicyTee:        {Fresh: userCacheInputNanoUsd / 1_000_000, Read: userCacheCachedNanoUsd / 1_000_000, Output: userCacheOutputNanoUsd / 1_000_000},
		userCache5OtherModel: {Fresh: userCache5OtherInput / 1_000_000, Read: userCache5OtherCached / 1_000_000, Output: userCacheOutputNanoUsd / 1_000_000},
	}
	release := sidecar.PickerRelease{
		Version: "cache-fixture", Analysis: "cache-fixture", Baseline: userPolicyTee, BaselineName: userCache5BaselineName,
		PriceDate: "2026-12-17", PriceSource: "cache-fixture", Rates: sidecar.PickerReferenceRates(prices[userPolicyTee], 100_000_000),
		BaselineSetup: sidecar.PickerSetup{Provider: userTeeProvider, Serving: "fixture", Strength: userCache5Strength, Quantization: "fixture", Effort: "off"},
	}
	for _, model := range []string{userPolicyTee, userCache5OtherModel} {
		usage := sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: userCache5TaskInput, Output: userCache5TaskOutput}, ActiveMs: 700}
		draft := harnessbench.RecordedRun{ElapsedMs: 1000, Passed: true, Kept: []string{"answer"}, Calls: []harnessbench.RecordedCall{{Id: "answer", Usage: usage}}}
		projected, err := draft.ProjectTagEstimate(sidecar.PickerBuild, 1_000_000, harnessbench.TagCacheProfile{Change: changes[model], Strength: userCache5Strength}, harnessbench.TagCacheProfile{})
		if err != nil {
			t.Fatal(err)
		}
		release.Models = append(release.Models, sidecar.PickerModel{Id: model, Provider: strings.SplitN(model, "-", 2)[0], Route: "tee", Serving: "fixture",
			Price: sidecar.PickerPrice{NanoUsd: prices[model]}})
		release.Projections = append(release.Projections, sidecar.PickerProjection{Task: sidecar.PickerBuild, Combination: model, Source: "cache-fixture",
			Low: projected, Central: projected, High: projected})
	}
	dana.caller.policyDevice.Store.UseReleaseProjectionsForTest(t, &release)
	models := sdk.NewSidecarModelsForTest(t, dana.core)
	raw, err := models.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	settings := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), settings); err != nil {
		t.Fatal(err)
	}
	for model, change := range changes {
		index := slices.IndexFunc(settings.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == model })
		if index < 0 || !slices.Equal(settings.Entries[index].BenchCache, change.BenchCache) {
			t.Fatalf("Settings does not show %s with the bench's rates %+v:\n%s", model, change.BenchCache, userCacheClip(raw))
		}
	}
	if raw, err = models.Picker(string(sidecar.PickerBuild), true); err != nil {
		t.Fatalf("open the picker for code tasks: %v", err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(raw), picker); err != nil {
		t.Fatal(err)
	}
	for model, rate := range rates {
		row := picker.Entry(model)
		if row == nil {
			t.Fatalf("the picker for code tasks does not list %s", model)
		}
		// the release rounds the read part down to a whole token
		if want := userCache5Cost(model, rate); math.Abs(row.Tag.Worker.NanoUsdPerPass-want) > 1000 {
			t.Fatalf("the picker prices a finished task on %s at %.0f nano-USD, want %.0f at a share of %.4f", model, row.Tag.Worker.NanoUsdPerPass, want, rate)
		}
	}
	if len(picker.Recommendations) == 0 || picker.Recommendations[0] != userPolicyTee {
		t.Fatalf("the picker recommends %v for code tasks, want %s first", picker.Recommendations, userPolicyTee)
	}
}
