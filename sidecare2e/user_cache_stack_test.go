//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of CACHE-11 to 15 (INTEGRATION.md's CACHE family): the direct fixture's broker, ledger and enrolled
// devices, with a provider whose models speak Messages and Responses, keep a prompt cache and charge for its writes.
// No seller this build registers speaks either API: all three take Chat Completions. So the provider's two halves are
// stand-ins (infer_provider_form_testhooks.go and computeservice's provider_form_testhooks.go), and the gateway, router,
// salts, request writers, authorization, settlement, ledger and record around them are the release's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cacheStackMarkedPart      = "cache-marked"
	cacheStackMarkedModel     = "engy-" + cacheStackMarkedPart + "-off"
	cacheStackBreakpointPart  = "cache-breakpoints"
	cacheStackBreakpointModel = "engy-" + cacheStackBreakpointPart + "-off"
)

// The provider's prices, windows and money of one case. Prices are in micro-USD per million tokens, and the catalog
// lists the same ones in nano-USD.
type cacheStackSettings struct {
	InputPrice     int64
	ReadPrice      int64
	WritePrice     int64
	LongWritePrice int64
	OutputPrice    int64
	ContextWindow  int64
	MaxOutput      int64
	// What the network is given to spend, and the spending hotkey's balance at the provider.
	FundingNanoUsd     int64
	ProviderMicroUsd   int64
	Lifetime           time.Duration
	LongLifetime       time.Duration
	BreakpointLifetime time.Duration
	// The tokens the Messages provider's template adds after a request's last marker.
	OpeningTokens int64
	StepTimeout   time.Duration
	// Whether her devices' own Harness waits on the case's clock (cacheStackClock).
	HarnessClock bool
	// Edits each device's settings before it starts, after the world's own changes; nil leaves them.
	Device func(world *cacheStackWorld, device *sidecar.SidecarSettings)
	// Edits, after Device, the settings of the first device alone, which is the one she works on; nil leaves them.
	Laptop func(device *sidecar.SidecarSettings)
	// Whether the world has a model inside verified hardware beside the provider's two (teeComputeWorld). Its instances
	// each keep a cache by themselves, for the prices above but a write's, which costs what any input does.
	Tee bool
	// The signed policy's cache priors and its cap on a program's burst of runs, and how long past its signing it stands;
	// 0 leaves the fixture's.
	Priors         []sidecar.ComputePolicyCachePrior
	BurstCap       time.Duration
	PolicyLifetime time.Duration
	// Whether the Messages model reads a deferred tool where a result refers to it, as Anthropic's does, and not where it
	// is listed (computetest.FakePrefixCacheSettings.DeferredOutsidePrefix).
	DeferredOutsidePrefix bool
}

// CACHE-12's and CACHE-15's prices: a write at 1.25 and 2 times the input's, a read at 0.1.
func defaultCacheStackSettings() *cacheStackSettings {
	return &cacheStackSettings{
		InputPrice: 1_000_000, ReadPrice: 100_000, WritePrice: 1_250_000, LongWritePrice: 2_000_000, OutputPrice: 5_000_000,
		ContextWindow: 64_000, MaxOutput: 4_000,
		FundingNanoUsd: 50 * directFixtureFunding, ProviderMicroUsd: 100_000_000,
		Lifetime: 5 * time.Minute, LongLifetime: time.Hour, BreakpointLifetime: 30 * time.Minute,
		StepTimeout: 15 * time.Minute,
	}
}

// Counts the settlements the broker answered. A served call's settlement is sent before its answer ends, and is on the
// ledger once this has counted it.
type cacheStackSettles struct {
	next  http.RoundTripper
	count *sidecar.MonitorValue[int]
}

// Counts the settlements the broker has taken.
func (self *cacheStackSettles) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.next.RoundTrip(request)
	if err == nil && request.URL.Path == "/v1/infer/settle" && response.StatusCode == http.StatusOK {
		self.count.Update(func(count int) int { return count + 1 })
	}
	return response, err
}

// Waits for the broker to have answered count settlements.
func (self *cacheStackSettles) await(t testing.TB, ctx context.Context, count int) {
	t.Helper()
	for {
		settled, changed := self.count.Get()
		if count <= settled {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the broker answered %d settlements, want %d: %v", settled, count, ctx.Err())
		}
	}
}

// One case's world: its direct world and the settlements its callers sent.
type cacheStackWorld struct {
	*directComputeWorld
	// The world around it where its settings ask for a model inside verified hardware, or nil.
	tee      *teeComputeWorld
	settings *cacheStackSettings
	settles  *cacheStackSettles
	// The world's clock as a Harness waits on it. Moving it moves the broker's, the router's and the provider's too.
	harnessClock *cacheStackClock
}

// Runs run over a world whose provider answers by respond.
func runCacheStackCase(t *testing.T, settings *cacheStackSettings, respond func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn,
	run func(ctx context.Context, world *cacheStackWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledgerWorld := newComputeLedgerWorld(t)
		defer ledgerWorld.Close()
		ctx, cancel := ledgerWorld.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		clock := &directFixtureClock{}
		world := &cacheStackWorld{settings: settings, settles: &cacheStackSettles{count: sidecar.NewMonitorValue(0)}, harnessClock: newCacheStackClock(clock)}
		extension := world.extend(t, clock, respond)
		if settings.Tee {
			world.tee = newTeeComputeWorld(t, ctx, ledgerWorld, world.teeSettings(clock, extension))
			world.directComputeWorld = world.tee.directComputeWorld
			defer func() {
				if t.Failed() {
					world.tee.logCalls()
				}
			}()
			answerTeeCalls(t, world.tee.chutes, respond)
		} else {
			world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledgerWorld, clock, extension)
		}
		run(ctx, world)
	})
}

// The world with a model inside verified hardware, at the settings' prices, over extension's direct half.
func (self *cacheStackWorld) teeSettings(clock *directFixtureClock, extension *directComputeExtension) *teeComputeWorldSettings {
	settings := defaultTeeComputeWorldSettings()
	settings.Clock, settings.Direct = clock, extension
	settings.ContextWindow, settings.MaxOutput = self.settings.ContextWindow, self.settings.MaxOutput
	settings.InputMicroUsdPerMillion, settings.OutputMicroUsdPerMillion = self.settings.InputPrice, self.settings.OutputPrice
	settings.CachedInputMicroUsdPerMillion = self.settings.ReadPrice
	settings.AccountMicroUsd, settings.FundingNanoUsd = self.settings.ProviderMicroUsd, self.settings.FundingNanoUsd
	settings.withInstanceCache()
	return settings
}

// Gives each of the world's instances a prompt cache of its own, which the catalog's row names.
func (self *teeComputeWorldSettings) withInstanceCache() {
	self.Cache = computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheChatCompletions)
	self.Cache.Scope = computetest.FakePrefixCacheScopeInstance
	self.CatalogModel = func(model *protocol.InferCatalogModel) {
		model.Tools = true
		// automatic, with no price for a write
		model.Cache = &protocol.InferCatalogCache{
			Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC, MinPrefixTokens: self.Cache.MinimumTokenCount,
			StepTokens: self.Cache.StepTokenCount, HonorsSalt: true, ReportsCached: true, BillsCached: true,
			Affinity: protocol.InferCatalogCacheAffinity_INFER_CATALOG_CACHE_AFFINITY_CLIENT_PINNING,
		}
	}
}

// Answers every call that reaches an instance of service by respond, which reads the request as the instance opened it.
// Several answers wait at once, each written once its request is open, so calls that go together all find one.
func answerTeeCalls(t testing.TB, service *computetest.FakeTeeService, respond func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn) {
	t.Helper()
	var script func() error
	script = func() error {
		turn := &computetest.FakeTeeTurn{Usage: &computetest.FakeInferenceUsage{}}
		turn.OnOpen = func(body []byte) {
			if err := script(); err != nil {
				t.Errorf("script the next answer: %v", err)
			}
			answer := respond(&computetest.FakeInferenceCall{Api: sidecar.InferApiChatCompletions, Body: body})
			if answer == nil {
				t.Errorf("the model has no answer for %.600s", body)
				turn.ErrorStatus = http.StatusInternalServerError
				return
			}
			turn.Text, turn.Usage, turn.Stall = strings.Join(answer.Deltas, ""), answer.Usage, answer.Stall
			for _, call := range answer.ToolCalls {
				turn.ToolCalls = append(turn.ToolCalls, &computetest.FakeTeeToolCall{Id: call.Id, Name: call.Name, Arguments: call.Arguments})
			}
		}
		return service.Script(turn)
	}
	for range 8 {
		if err := script(); err != nil {
			t.Fatal(err)
		}
	}
}

// The world's changes to the direct fixture.
func (self *cacheStackWorld) extend(t testing.TB, clock *directFixtureClock,
	respond func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn) *directComputeExtension {
	t.Helper()
	settings := self.settings
	apis := map[string]sidecar.InferApiForm{cacheStackMarkedPart: sidecar.InferApiMessages, cacheStackBreakpointPart: sidecar.InferApiResponses}
	marked := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheMessages)
	marked.Lifetime, marked.LongLifetime, marked.OpeningTokenCount = settings.Lifetime, settings.LongLifetime, settings.OpeningTokens
	marked.DeferredOutsidePrefix = settings.DeferredOutsidePrefix
	breakpoints := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheResponses)
	breakpoints.Explicit, breakpoints.Lifetime = true, settings.BreakpointLifetime
	caches := map[sidecar.InferApiForm]*computetest.FakePrefixCache{}
	for api, cacheSettings := range map[sidecar.InferApiForm]*computetest.FakePrefixCacheSettings{
		sidecar.InferApiMessages: marked, sidecar.InferApiResponses: breakpoints,
	} {
		cache, err := computetest.NewFakePrefixCache(cacheSettings, clock)
		if err != nil {
			t.Fatal(err)
		}
		caches[api] = cache
	}
	return &directComputeExtension{
		balanceMicroUsd: settings.ProviderMicroUsd,
		policy: func(policy *sidecar.ComputePolicy) {
			if 0 < len(settings.Priors) || 0 < settings.BurstCap {
				policy.Cache = &sidecar.ComputePolicyCache{BurstSeconds: uint32(settings.BurstCap / time.Second), Priors: settings.Priors}
			}
			if 0 < settings.PolicyLifetime {
				policy.NotAfterMs = clock.Now().Add(settings.PolicyLifetime).UnixMilli()
			}
		},
		device: func(device *sidecar.SidecarSettings) {
			if settings.HarnessClock {
				device.Harness.SetClockForTest(self.harnessClock)
			}
			if settings.Device != nil {
				settings.Device(self, device)
			}
		},
		laptop: settings.Laptop,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Apis = []sidecar.InferApiForm{sidecar.InferApiMessages, sidecar.InferApiResponses}
			args.Caches, args.Respond = caches, respond
			args.Models = []*computetest.FakeInferenceModel{}
			for _, part := range []string{cacheStackMarkedPart, cacheStackBreakpointPart} {
				model := &computetest.FakeInferenceModel{
					ModelId: part, ContextWindow: settings.ContextWindow, MaxOutput: settings.MaxOutput,
					InputMicroUsdPerMillion: settings.InputPrice, CachedInputMicroUsdPerMillion: settings.ReadPrice,
					OutputMicroUsdPerMillion: settings.OutputPrice, CacheWriteMicroUsdPerMillion: settings.WritePrice, ZeroRetention: true,
				}
				if part == cacheStackMarkedPart {
					model.CacheLongWriteMicroUsdPerMillion = settings.LongWritePrice
				}
				args.Models = append(args.Models, model)
			}
		},
		catalog: func(model *protocol.InferCatalogModel) {
			model.ContextWindow, model.MaxOutput, model.Tools = settings.ContextWindow, settings.MaxOutput, true
			model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion = settings.InputPrice*1000, settings.OutputPrice*1000
			model.CachedInputNanoUsdPerMillion = settings.ReadPrice * 1000
			model.Cache = &protocol.InferCatalogCache{
				Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_MARKED, MinPrefixTokens: 1024, StepTokens: 1,
				Lifetimes:     []*protocol.InferCatalogCacheLifetime{{Seconds: int64(settings.Lifetime.Seconds()), WriteNanoUsdPerMillion: settings.WritePrice * 1000}},
				ReportsCached: true, BillsCached: true, ReadRenews: true,
			}
			switch model.Model {
			case cacheStackMarkedPart:
				model.Cache.Lifetimes = append(model.Cache.Lifetimes, &protocol.InferCatalogCacheLifetime{
					Seconds: int64(settings.LongLifetime.Seconds()), WriteNanoUsdPerMillion: settings.LongWritePrice * 1000,
				})
			case cacheStackBreakpointPart:
				model.Cache.StepTokens, model.Cache.ReadRenews = 128, false
				model.Cache.Lifetimes[0].Seconds = int64(settings.BreakpointLifetime.Seconds())
				model.Cache.RoutingKey = protocol.InferCatalogCacheRoutingKey_INFER_CATALOG_CACHE_ROUTING_KEY_PROMPT_CACHE_KEY
			}
		},
		adapters: func(provider *computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			constructor, err := computeservice.ComputeFormProviderForTest(&computeservice.ComputeFormProviderTestArgs{Apis: apis, ReceiptKey: provider.ReceiptKey()})
			if err != nil {
				return nil, err
			}
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{computeservice.ComputeProviderIdEngy: constructor}, nil
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			half, err := sidecar.NewInferFormHalfForTest(&sidecar.InferFormHalfForTestArgs{
				Provider: string(computeservice.ComputeProviderIdEngy), Apis: apis, ReceiptKey: self.provider.ReceiptKey(), Clock: clock,
			})
			if err != nil {
				t.Fatal(err)
			}
			args.Halves = map[string]sidecar.InferProviderHalf{string(computeservice.ComputeProviderIdEngy): half}
			// the release's keeper settles each call at the broker
			args.Settlement, args.SettleAtBroker, args.Clock = nil, true, clock
			broker := *args.BrokerHttp
			self.settles.next = broker.Transport
			if self.settles.next == nil {
				self.settles.next = http.DefaultTransport
			}
			broker.Transport = self.settles
			args.BrokerHttp = &broker
		},
	}
}

// Enrolls dana's devices, the first the one she works on, each with its record bound to her member vault. The first
// device's router is installed on it, and the provider's disclosure is published and not yet acknowledged.
func (self *cacheStackWorld) addDana(ctx context.Context, name string, count int) ([]*directComputeCaller, []*sidecar.SidecarRecord) {
	self.t.Helper()
	var callers []*directComputeCaller
	if self.tee != nil {
		// Dana, who owns the network, also signs its compute policy: a call may go to a machine whose place is unproved
		callers = self.tee.addTeeCallers(ctx, name, count)
	} else {
		callers = self.addCallersWithFunding(ctx, name, count, self.settings.FundingNanoUsd)
	}
	records := []*sidecar.SidecarRecord{}
	for _, caller := range callers {
		running := caller.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err == nil {
			err = record.PrepareDirectWrites(ctx)
		}
		if err != nil {
			self.t.Fatalf("bind the record on %s: %v", caller.device.Name, err)
		}
		records = append(records, record)
	}
	if err := callers[0].InstallOnDevice(); err != nil {
		self.t.Fatal(err)
	}
	publishUserDirectDisclosure(self.t, ctx, self.directComputeWorld, callers[0], 2)
	if self.tee != nil {
		// the broker follows the newest signed policy, as Dana's devices do
		newest, err := callers[0].policyDevice.Gate.PolicyCurrent()
		if err != nil {
			self.t.Fatal(err)
		}
		self.tee.verified.Store(newest)
	}
	return callers, records
}

// How many calls the world's models have taken.
func (self *cacheStackWorld) callCount() int {
	count := len(self.provider.Calls())
	if self.tee != nil {
		count += len(self.tee.chutes.Calls())
	}
	return count
}

// The broker stops ahead of at, between two of dana's calls, and comes back on its stores. It answers her device nothing
// while it is down, and calls counts none. The charges a case reads afterwards show whether a call was lost or charged
// twice.
func cutCacheBroker(ctx context.Context, world *directComputeWorld, calls func() int, dana *directComputeCaller, at string) {
	t := world.t
	t.Helper()
	generation, before := world.Block(worldBlockComputeLedger).RunCount(), calls()
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if err := dana.Broker.Get(ctx, "/v1/catalog", &protocol.InferCatalogAnswer{}, 1024*1024); err == nil {
		t.Fatal("the broker answered while it was stopped")
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	world.awaitCaller(ctx, dana.device)
	if world.Block(worldBlockComputeLedger).RunCount() != generation+1 || calls() != before {
		t.Fatal("the broker did not come back once, with no call made while it was down")
	}
	t.Logf("the broker was down ahead of %s and came back on its stores", at)
}

// Dana's app on her desktop, over the daemon her terminal uses, which tells it of running.
func openCacheStackApp(t testing.TB, ctx context.Context, cli *userGatewayCli, running *sidecar.Sidecar) *sdk.Sidecar {
	t.Helper()
	identity := running.Identity()
	for _, method := range []*sidecar.DaemonMethod{sidecar.DaemonEventsMethod(cli.daemon.Events()), {
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			status := running.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	}} {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range cli.env {
		if directory, ok := strings.CutPrefix(entry, "XDG_RUNTIME_DIR="); ok {
			t.Setenv("XDG_RUNTIME_DIR", directory)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = cli.instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatalf("open the app on Dana's daemon: %v", err)
	}
	t.Cleanup(func() { closeUserStartSelectionRemote(t, app) })
	if err := s5Wait(ctx, func() error {
		if id := app.GetSidecarId(); id == nil || id.String() != identity.SidecarId.String() {
			return errors.New("the app has not read the daemon's device")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app
}

// Dana's app on running's own Harness, over the daemon her terminal uses. The app is this process, and only it may read
// or write her standing instructions.
func openCacheStackHarness(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, router sidecar.InferRouter) *sdk.SidecarHarness {
	t.Helper()
	cli := newUserGatewayCli(t, ctx, executable, running, router)
	instructions := sidecar.HarnessInstructionsDaemonMethods(func(_ context.Context, call *sidecar.DaemonCall) bool {
		return int(call.Hello.PeerPid) != os.Getpid()
	})
	for _, method := range append(cli.daemon.HarnessMethods(), instructions...) {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	view, err := openCacheStackApp(t, ctx, cli, running).NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// Dana turns off independent review of the agents nobody watches (§49.10), whose calls would come on top of the ones a
// case counts.
func turnOffCacheReviews(t testing.TB, view *sdk.SidecarHarness) {
	t.Helper()
	preview := &sidecar.HarnessReviewerPreview{}
	if read, err := view.ReviewerPreview("", "", "none"); err != nil || json.Unmarshal([]byte(read), preview) != nil || preview.Choice.On ||
		preview.Summary != "Turn off independent review for unattended runs?" {
		t.Fatalf("the app shows another review switch: %s, %v", read, err)
	}
	if err := view.SetReviewer("", "", "none", preview.Quote, true); err != nil {
		t.Fatalf("turn off independent review in the app: %v", err)
	}
	chosen := &sidecar.HarnessReviewers{}
	if read, err := view.Reviewers(); err != nil || json.Unmarshal([]byte(read), chosen) != nil || chosen.Default.On {
		t.Fatalf("the review switch stayed on: %s, %v", read, err)
	}
}

// Dana's standing instructions of about tokens, which every agent of hers carries in its head, written in her app; none
// for 0.
func writeCacheStanding(t testing.TB, view *sdk.SidecarHarness, tokens int) {
	t.Helper()
	held := &sidecar.HarnessInstructions{}
	if read, err := view.Instructions(); err != nil || json.Unmarshal([]byte(read), held) != nil {
		t.Fatalf("read the standing instructions in the app: %s, %v", read, err)
	}
	text := strings.Builder{}
	for line := 1; text.Len() < 4*tokens; line++ {
		fmt.Fprintf(&text, "Rule %d of Dana's rehearsal handbook: name the scene, the hall and the hour.\n", line)
	}
	if held.Text == text.String() {
		return
	}
	if err := view.SetInstructions(held.VaultId.String(), held.Text, text.String(), true); err != nil {
		t.Fatalf("write the standing instructions in the app: %v", err)
	}
	if read, err := view.Instructions(); err != nil || json.Unmarshal([]byte(read), held) != nil || held.Text != text.String() {
		t.Fatalf("the app shows other standing instructions than Dana wrote: %v", err)
	}
}

// One scheduled run of a CACHE case (10.9): its seed, whether it cuts a service, and the cuts it verified.
type cacheStackRun struct {
	name      string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// The scheduled run the environment names, or a plain run at the default seed.
func readCacheStackRun(t testing.TB, name string) *cacheStackRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &cacheStackRun{name: name, seed: 42}
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s requires the default stack variant, a canonical decimal seed and an explicit chaos mode", name)
	}
	return &cacheStackRun{name: name, seed: seed, chaos: chaos == "1"}
}

// Prints the qualification line of a run that finished, with exactly one verified cut where chaos asked for it.
func (self *cacheStackRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.completed || self.faults != wantFaults {
		t.Fatalf("%s completed=%t and verified %d cuts, want %d", self.name, self.completed, self.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		userCaseOf(self.name), strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// The broker's log holds none of a call's content, each under the name a finding is reported by.
func (self *cacheStackWorld) checkDirectLog(forbidden map[string]string) {
	self.t.Helper()
	if self.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
		self.t.Fatal("the broker produced no captured log lines")
	}
	for name, value := range forbidden {
		self.serviceLog.Forbid(name, []byte(value))
	}
	if findings := self.serviceLog.Scan(); len(findings) != 0 {
		self.t.Fatalf("the broker's log holds a call's content: %v", findings)
	}
}
