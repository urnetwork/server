//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What OVR-1 to OVR-5 share: SayGM and engy as two direct sellers of the same models, a schedule the case moves over
// days, and each person's laptop with its daemon, its app and the real ur command.
//
// SayGM answers and signs as engy does, since the release refuses SayGM until it signs its usage per request
// (G-PROV-saygm). Everything past the two adapters is the release's: the broker prices each receipt, the ledger books
// the overrun, and the device's own keeper settles each call.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/mcp"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

const (
	// The model the agents call, an id SayGM also maps to it, the costlier one SayGM serves in its place, and the one an
	// agent's earlier work of the day ran on.
	userOvrFlash      = "deepseek-v4.1-flash"
	userOvrFlashAlias = "deepseek-v4.1-flash-1201"
	userOvrR2         = "deepseek-r2"
	userOvrEarlier    = "deepseek-v4.1"

	userOvrSaygmFlash  = "saygm-" + userOvrFlash + "-off"
	userOvrSaygmR2     = "saygm-" + userOvrR2 + "-off"
	userOvrEngyFlash   = "engy-" + userOvrFlash + "-off"
	userOvrEngyR2      = "engy-" + userOvrR2 + "-off"
	userOvrEngyEarlier = "engy-" + userOvrEarlier + "-off"

	userOvrCent = computeLedgerCredit / 100
	// One call's worst case: the whole window in and the longest answer out, at the model's prices.
	userOvrFlashWorst   = 65_536*100 + 4_096*400
	userOvrR2Worst      = 3 * computeLedgerCredit
	userOvrEarlierWorst = 99 * userOvrCent
	// userOvrServed's 1,000 input and 250 output tokens of the flash model.
	userOvrSmallCharge = 1_000*100 + 250*400
	// What SayGM asks for a call it serves with the costlier model.
	userOvrPastCharge = 2 * computeLedgerCredit
)

// What one case asks of the world.
type userOvrSettings struct {
	// The time the whole case may take.
	Timeout time.Duration
	// How long an app may take to tell its person of an overrun that has settled.
	HearTimeout time.Duration
	// The paid balance of a personal network.
	FundingNanoUsd int64
	// Changes the world before it starts.
	World func(settings *WorldSettings)
	// Serves a TEE model too, at Chutes, and lets every network use it and search.
	Tee bool
	// Puts web search in the world, with a payer of its own.
	Search bool
	// Signs SayGM's calls with a hotkey of its own, as each provider has one in a release (D-GAMMA-1). The broker counts
	// a day's failed receipts by hotkey, so with one key for both, two networks' failures at SayGM and a third's at engy
	// suspend a provider.
	OwnKeys bool
	// Ends the case in the shared close (10.3), which the case tells of its networks last of all (userOvrWorld.end).
	Close bool
}

// 10.3's five minutes, and a balance no case of one agent empties.
func defaultUserOvrSettings() *userOvrSettings {
	return &userOvrSettings{Timeout: 5 * time.Minute, HearTimeout: time.Minute, FundingNanoUsd: 100 * computeLedgerCredit}
}

// The two sellers over the ledger's own schedule.
type userOvrWorld struct {
	*directComputeWorld
	saygm *computetest.FakeInferenceProvider
	// the local model of every laptop
	local    *parEngine
	settings *userOvrSettings
	// nil in a world without them
	tee   *teeComputeWorld
	payer *userPay7Payer
	// the ur command under test
	executable string
	// the compute_overrun events of every device, over each start of it
	notices *userOvrNoticeCounts
	// nil in a case that does not end in the shared close
	closing *caseClose
}

// The models each seller lists, at the same prices.
func userOvrModels() []*computetest.FakeInferenceModel {
	return []*computetest.FakeInferenceModel{
		{ModelId: userOvrFlash, Aliases: []string{userOvrFlashAlias}, ContextWindow: 65_536, MaxOutput: 4_096,
			InputMicroUsdPerMillion: 100_000, OutputMicroUsdPerMillion: 400_000, ZeroRetention: true},
		{ModelId: userOvrR2, ContextWindow: 100_000, MaxOutput: 25_000,
			InputMicroUsdPerMillion: 20_000_000, OutputMicroUsdPerMillion: 40_000_000, ZeroRetention: true},
		{ModelId: userOvrEarlier, ContextWindow: 100_000, MaxOutput: 5_000,
			InputMicroUsdPerMillion: 9_800_000, OutputMicroUsdPerMillion: 2_000_000, ZeroRetention: true},
	}
}

// SayGM beside engy, the catalog at the sellers' own prices, and each device's settlement retried in milliseconds.
func userOvrExtension(t testing.TB, clock *directFixtureClock, engine *parEngine) *directComputeExtension {
	return &directComputeExtension{
		balanceMicroUsd: 1_000_000_000,
		provider:        func(args *computetest.FakeInferenceProviderArgs) { args.Models = userOvrModels() },
		sellers: func(clock *directFixtureClock, signer *directFixtureSigner) []*directFixtureSeller {
			provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
				Clock: clock, Seed: t.Name() + " saygm", Host: "api.saygm.example",
				Senders: []*computetest.FakeBtauthSigner{signer.key}, Models: userOvrModels(),
			})
			if err != nil {
				t.Fatal(err)
			}
			return []*directFixtureSeller{{id: computeservice.ComputeProviderIdSaygm, provider: provider}}
		},
		adapters: func(*computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			saygm, err := computeservice.ComputeReceiptProviderForTest(computeservice.ComputeProviderIdSaygm)
			if err != nil {
				return nil, err
			}
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{computeservice.ComputeProviderIdSaygm: saygm}, nil
		},
		catalog: func(row *protocol.InferCatalogModel) {
			for _, model := range userOvrModels() {
				if model.ModelId == row.Model {
					row.ContextWindow, row.MaxOutput, row.Tools = model.ContextWindow, model.MaxOutput, true
					row.InputNanoUsdPerMillion, row.OutputNanoUsdPerMillion = model.InputMicroUsdPerMillion*1_000, model.OutputMicroUsdPerMillion*1_000
				}
			}
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			half, err := sidecar.NewInferReceiptHalfForTest(string(computeservice.ComputeProviderIdSaygm), nil)
			if err != nil {
				t.Fatal(err)
			}
			args.Halves = map[string]sidecar.InferProviderHalf{string(computeservice.ComputeProviderIdSaygm): half}
			args.Engine, args.Manifest = engine, engine.device.Manifest()
			// nonces follow the clock the broker and the sellers read
			args.Clock = clock
		},
		device: func(core *sidecar.SidecarSettings) { core.UserRoot = userStoreLabelRoot },
	}
}

// What a chaos run adds to a case: the broker's answer to one of its first calls' authorizations or settlements is lost,
// and no budget may count that call twice.
func userOvrLostAnswer(stock *userVariantRun) sidecart3.T3ApiFault {
	return userLostBrokerAnswer(1+int(stock.Seed%3), "/v1/infer/")
}

// Runs one case over the two sellers. The broker, the ledger and the sellers read one schedule, which the case moves with
// advance; the devices keep wall time.
func runUserOvr(t *testing.T, name string, settings *userOvrSettings, run func(ctx context.Context, world *userOvrWorld)) {
	t.Helper()
	stock := newUserVariantRun(t, name, "default")
	requireUserSdkFixture(t)
	var closing *caseClose
	if settings.Close {
		closing = newCaseClose(t, name, nil)
	}
	executable, _ := parExecutable(t)
	notices := &userOvrNoticeCounts{deviceCounts: map[string]int{}}
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.CaseClose = closing
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(worldSettings, "")
		// a network's policy changes several times in one case
		worldSettings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		worldSettings.T3.Sidecar.EventTee = notices.hear
		if settings.World != nil {
			settings.World(worldSettings)
		}
		ledger := attachComputeLedgerWorld(t, NewWorld(t, worldSettings))
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := ledger.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		engine := newParEngine(t, []*sidecar.InferManifestModel{parModel("par", 200*1024)})
		clock := &directFixtureClock{schedule: ledger.clock, scheduleStart: ledger.clock.Now()}
		world := &userOvrWorld{local: engine, settings: settings, executable: executable, notices: notices, closing: closing}
		extension := userOvrExtension(t, clock, engine)
		if settings.OwnKeys {
			sellers := extension.sellers
			extension.sellers = func(clock *directFixtureClock, _ *directFixtureSigner) []*directFixtureSeller {
				own := &directFixtureSigner{key: computetest.NewFakeBtauthSigner(t.Name(), "private saygm hotkey")}
				made := sellers(clock, own)
				for _, seller := range made {
					seller.key = own.key
				}
				return made
			}
		}
		if settings.Tee {
			world.tee = newTeeComputeWorld(t, ctx, ledger, userOvrTeeSettings(clock, extension, settings))
			world.directComputeWorld = world.tee.directComputeWorld
			defer func() {
				if t.Failed() {
					world.tee.logCalls()
				}
			}()
		} else {
			world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledger, clock, extension)
		}
		world.saygm = world.sellers[0].provider
		if settings.Search {
			world.payer = newUserPay7Payer(ctx, world.directComputeWorld)
			world.takePolicy(ctx)
		}
		disturbed := stock.Disturb(t, ledger.World, 0, 1, userOvrLostAnswer(stock))
		run(ctx, world)
		disturbed()
		stock.Complete()
	})
}

// The rules a network of these cases starts with: its members search, and a TEE model may run where nothing proves the
// network is billed outside the EU.
const userOvrAclPolicy = `{"grants":[{"src":["autogroup:member"],"dst":["compute:search"],"allow":["query"]}],` +
	`"evidenceDefault":["device"],"compute":{"providers":["*"],"anonymous_eu":true}}`

// A TEE model with an agent's window beside the two sellers, on the case's schedule.
func userOvrTeeSettings(clock *directFixtureClock, extension *directComputeExtension, settings *userOvrSettings) *teeComputeWorldSettings {
	tee := defaultTeeComputeWorldSettings()
	tee.Clock, tee.Direct, tee.Timeout = clock, extension, settings.Timeout
	tee.ContextWindow, tee.MaxOutput = 65_536, 4_096
	tee.FundingNanoUsd, tee.AclPolicy = settings.FundingNanoUsd, userOvrAclPolicy
	// an agent declares its tools, whichever model it runs on
	tee.CatalogModel = func(row *protocol.InferCatalogModel) { row.Tools = true }
	return tee
}

// Gives a TEE world's broker the policy the payer signed, and starts the broker on it.
func (self *userOvrWorld) takePolicy(ctx context.Context) {
	t := self.t
	t.Helper()
	if self.tee == nil {
		return
	}
	verifier, err := self.fakePolicy.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(self.policy.Document, self.policy.Signature, self.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	self.tee.verified.Store(verified)
	self.restartBroker(ctx)
}

// Moves the broker, the ledger and the sellers to at.
func (self *userOvrWorld) advanceTo(at time.Time) {
	self.computeLedgerWorld.redis.followsClock.Store(true)
	self.computeLedgerWorld.clock.AdvanceTo(at)
}

// One answer of a seller, served and billed as named: an empty served model is the declared one.
func userOvrServed(answer, served string, inputTokens, outputTokens uint64) *computetest.FakeInferenceTurn {
	return &computetest.FakeInferenceTurn{Deltas: []string{answer}, ServedModel: served,
		Usage: &computetest.FakeInferenceUsage{InputTokens: inputTokens, OutputTokens: outputTokens}}
}

// An ordinary short answer of the declared model, which costs userOvrSmallCharge.
func userOvrAnswer(answer string) *computetest.FakeInferenceTurn {
	return userOvrServed(answer, "", 1_000, 250)
}

// The answer of the costlier model, billed at userOvrPastCharge.
func userOvrPast(answer string) *computetest.FakeInferenceTurn {
	return userOvrServed(answer, userOvrR2, 60_000, 20_000)
}

// What the subject's line counts in the period the schedule is in, charged and reserved.
func (self *userOvrWorld) counted(ctx context.Context, networkId, subjectId sidecar.Id, budget string, period computemodel.ComputeBudgetPeriod) (charged, reserved int64) {
	t := self.t
	t.Helper()
	redis, err := self.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	field, err := computemodel.ComputeBudgetPeriodField(period, self.computeLedgerWorld.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	read := func(prefix string) int64 {
		value, found, err := redis.HashGet(ctx, computemodel.ComputeBudgetKey(networkId, subjectId), prefix+budget+":"+field)
		if err != nil {
			t.Fatal(err)
		}
		count := int64(0)
		if found {
			if _, err := fmt.Sscan(string(value), &count); err != nil {
				t.Fatalf("read the %s counter %q: %v", budget, value, err)
			}
		}
		return count
	}
	return read("c:"), read("r:")
}

// The subject's line counts charged and holds reserved.
func (self *userOvrWorld) checkCounted(ctx context.Context, label string, networkId, subjectId sidecar.Id, budget string, period computemodel.ComputeBudgetPeriod, charged, reserved int64) {
	self.t.Helper()
	if gotCharged, gotReserved := self.counted(ctx, networkId, subjectId, budget, period); gotCharged != charged || gotReserved != reserved {
		self.t.Errorf("%s: the %s's %s counts %d charged and %d reserved, want %d and %d", label, budget, period, gotCharged, gotReserved, charged, reserved)
	}
}

// The holds the broker admitted for an agent's direct calls at provider, which has count of them.
func (self *userOvrWorld) holdsOf(agentId sidecar.Id, provider computeservice.ComputeProviderCode, count int) []computeservice.ComputeDirectHoldRequest {
	self.t.Helper()
	self.ledger.stateLock.Lock()
	defer self.ledger.stateLock.Unlock()
	holds := []computeservice.ComputeDirectHoldRequest{}
	for _, hold := range self.ledger.holds {
		if hold.AgentId != nil && *hold.AgentId == agentId && hold.Provider == provider {
			holds = append(holds, hold)
		}
	}
	if len(holds) != count {
		self.t.Fatalf("the broker admitted %d calls of the agent at provider %d, want %d", len(holds), provider, count)
	}
	return holds
}

// What a person's app shows of the providers' questions, on their laptop or their phone.
type userOvrScreen struct {
	t testing.TB
	// whose it is
	name    string
	compute *sdk.SidecarCompute
	// the provider of each compute_overrun the app heard, and how long it may take one to come
	heard       chan string
	hearTimeout time.Duration
}

// One person's laptop: the device, its daemon, the desktop app over it and the ur command.
type userOvrDesk struct {
	*userOvrScreen
	world *userOvrWorld
	// the member whose laptop it is
	memberId sidecar.Id
	caller   *directComputeCaller
	keeper   *sidecar.InferDirectSettlementKeeper
	terminal *userGatewayCli
	app      *sdk.Sidecar
	view     *sdk.SidecarHarness
	events   *parEvents
	// holds the folder of each of its agents
	folders string
	// the questions of its runs answered so far, by agent
	asked map[sidecar.Id]int
}

// The compute methods as ur daemon registers them (sidecar/cli/cmd_compute_methods.go, in the command's package): a
// caller with a harness process among its ancestors reads and answers no provider question.
func userOvrComputeMethods() []*sidecar.DaemonMethod {
	personal := func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Hello != nil && 0 < call.Hello.PeerPid && call.Sidecar != nil && !call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}
	methods := sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{Personal: personal})
	for index, method := range methods {
		if method.Name != sidecar.DaemonMethodComputeOverruns && method.Name != sidecar.DaemonMethodComputeAnswerOverrun {
			continue
		}
		guarded := *method
		handler := method.Handler
		guarded.Handler = func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			if !personal(ctx, call) {
				return nil, sidecar.ErrComputeProviderUnderHarness
			}
			return handler(ctx, call)
		}
		methods[index] = &guarded
	}
	return methods
}

// Hears each compute_overrun of an app.
type userOvrListener chan string

// See sdk.SidecarEventListener.
func (self userOvrListener) SidecarEventReceived(event *sdk.SidecarEvent) {
	if event.Kind == string(sidecar.SidecarEventComputeOverrun) {
		select {
		case self <- event.Outcome:
		default:
		}
	}
}

// Opens the laptop of the member memberId over caller, whose record is bound already.
func (self *userOvrWorld) openDesk(ctx context.Context, name string, memberId sidecar.Id, caller *directComputeCaller) *userOvrDesk {
	t := self.t
	t.Helper()
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatalf("install %s's direct route: %v", name, err)
	}
	if err := caller.InstallBroker(); err != nil {
		t.Fatalf("install %s's broker client: %v", name, err)
	}
	desk := &userOvrDesk{userOvrScreen: &userOvrScreen{t: t, name: name, heard: make(chan string, 64), hearTimeout: self.settings.HearTimeout}, world: self, memberId: memberId, caller: caller,
		keeper: caller.settleOnDevice(t, ctx, self.directComputeWorld), folders: t.TempDir(), asked: map[sidecar.Id]int{}}
	running := caller.core
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(desk.folders))
	if self.payer != nil {
		if err := running.InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
			PolicyStore: caller.policyDevice.Store, PolicyGate: caller.policyDevice.Gate, Pricing: &userPay1Pricing{client: caller.Broker},
			Broker: userPay7SearchBroker{client: caller.Broker}, Egress: userPay7Egress{parallel: self.payer.parallel},
			RootCAs: self.payer.parallel.RootCAs(), Clock: self.clock,
		}); err != nil {
			t.Fatalf("install %s's web search: %v", name, err)
		}
	}
	directory := ""
	desk.terminal, directory = safeDeskDaemon(ctx, t, self.executable, running,
		append(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), userOvrComputeMethods()...)...)
	// as ur daemon does, so what the device raises reaches the desktop app
	t.Cleanup(desk.terminal.daemon.Events().Attach(running))
	// the app's own socket name leads to the same daemon, from a folder beside the daemon's own ur
	instance, container := desk.terminal.instance, filepath.Join(directory, "app")
	if err := os.Mkdir(container, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "ur", instance+".sock"), filepath.Join(container, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, container
	if desk.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		t.Fatalf("open %s's app: %v", name, err)
	}
	t.Cleanup(desk.app.Close)
	hearCaseApp(t, desk.app)
	desk.compute = desk.app.Compute()
	listening := desk.app.AddEventListener(userOvrListener(desk.heard))
	t.Cleanup(listening.Close)
	if desk.view, err = desk.app.NewHarness(`{}`); err != nil {
		t.Fatalf("open %s's Harness view: %v", name, err)
	}
	desk.events = watchParEvents(t, desk.view)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%s's app showed:", name)
			desk.events.report(t)
		}
	})
	return desk
}

// The laptop's device.
func (self *userOvrDesk) core() *sidecar.Sidecar { return self.caller.core }

// Records the person's yes to the disclosure of every provider in the world.
func (self *userOvrDesk) acknowledge(ctx context.Context) {
	t := self.world.t
	t.Helper()
	ids := []string{directFixtureDisclosure, "inference:saygm"}
	if self.world.tee != nil {
		ids = append(ids, "inference:chutes")
	}
	if self.world.payer != nil {
		ids = append(ids, userToolSearchDisclosure)
	}
	for _, id := range ids {
		disclosure, err := self.caller.Disclosures.Disclosure(id)
		if err != nil {
			t.Fatalf("read the disclosure %s: %v", id, err)
		}
		if err := self.caller.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: id, Version: disclosure.Version(), Origin: sidecar.SidecarActConfirmed}); err != nil {
			t.Fatalf("record %s's yes to %s: %v", self.name, id, err)
		}
	}
}

// Opens an agent in the desktop app, or a new session of the one registered under name.
func (self *userOvrDesk) open(name, model string, tools ...string) sidecar.HarnessAgent {
	t := self.world.t
	t.Helper()
	spec := map[string]any{"name": name, "model": model}
	if 0 < len(tools) {
		spec["tools"] = tools
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := self.view.NewAgent(string(encoded))
	if err != nil {
		t.Fatalf("open %s in %s's app: %v", name, self.name, err)
	}
	return userBotFileAgent(t, self.core(), agentId)
}

// The folders the open runs work in.
func (self *userOvrDesk) workspaces() []string {
	t := self.world.t
	t.Helper()
	entries, err := os.ReadDir(self.folders)
	if err != nil {
		t.Fatal(err)
	}
	folders := []string{}
	for _, entry := range entries {
		folders = append(folders, filepath.Join(self.folders, entry.Name()))
	}
	return folders
}

// Ends an agent's session, which the next open of its name follows.
func (self *userOvrDesk) close(agent sidecar.HarnessAgent) {
	self.world.t.Helper()
	if err := self.view.Close(agent.Id().String()); err != nil {
		self.world.t.Fatalf("close %s in %s's app: %v", agent.Name(), self.name, err)
	}
}

// Writes to an agent in the desktop app.
func (self *userOvrDesk) prompt(agent sidecar.HarnessAgent, text string) {
	self.world.t.Helper()
	if err := self.view.Prompt(agent.Id().String(), text); err != nil {
		self.world.t.Fatalf("prompt %s in %s's app: %v", agent.Name(), self.name, err)
	}
}

// Waits for the answer the person reads, and for the run to end.
func (self *userOvrDesk) answered(ctx context.Context, agent sidecar.HarnessAgent, answer, model string) {
	t := self.world.t
	t.Helper()
	said := self.events.await(ctx, t, "the answer "+answer, agent.Id(), 1, parSaid(answer))
	if named := said[0].Message().Model(); named != model {
		t.Errorf("the answer's badge names %q, want %s", named, model)
	}
	userBot4Idle(ctx, t, agent)
}

// Waits for the next question of an agent's run.
func (self *userOvrDesk) question(ctx context.Context, agent sidecar.HarnessAgent) *sidecar.HarnessUiRequest {
	t := self.world.t
	t.Helper()
	self.asked[agent.Id()]++
	count := self.asked[agent.Id()]
	event := self.events.await(ctx, t, fmt.Sprintf("question %d of %s", count, agent.Name()), agent.Id(), count, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventUiRequest
	})[count-1]
	request := event.UiRequest()
	if request == nil || request.Method != sidecar.HarnessUiSelect {
		t.Fatalf("%s's app shows %+v, not a choice", self.name, request)
	}
	return request
}

// Waits for the question a failed call asks, which names the model, the code and words.
func (self *userOvrDesk) failure(ctx context.Context, agent sidecar.HarnessAgent, model string, code sidecar.InferErrorCode, words string) *sidecar.HarnessUiRequest {
	t := self.world.t
	t.Helper()
	request := self.question(ctx, agent)
	if title := model + " failed: " + string(code); request.Title != title || !strings.Contains(request.Message, words) {
		t.Fatalf("%s's app asks %q, %q, want %q and %q", self.name, request.Title, request.Message, title, words)
	}
	return request
}

// The person's choice in a run's question.
func (self *userOvrDesk) choose(request *sidecar.HarnessUiRequest, value string) {
	self.world.t.Helper()
	if err := self.view.RespondUi(request.Id, fmt.Sprintf(`{"value":%q}`, value)); err != nil {
		self.world.t.Fatalf("choose %q in %s's app: %v", value, self.name, err)
	}
}

// Closes a run's question without a choice, which ends the run.
func (self *userOvrDesk) dismiss(ctx context.Context, agent sidecar.HarnessAgent, request *sidecar.HarnessUiRequest) {
	self.world.t.Helper()
	if err := self.view.RespondUi(request.Id, `{"cancelled":true}`); err != nil {
		self.world.t.Fatalf("close the question in %s's app: %v", self.name, err)
	}
	userBot4Idle(ctx, self.world.t, agent)
}

// What the usage events of an agent's session said of its charges, in order.
func (self *userOvrDesk) charged(agent sidecar.HarnessAgent) []string {
	texts := []string{}
	self.events.of(agent.Id(), func(event *sidecar.HarnessEvent) bool {
		if note := event.DirectCharge(); note != nil {
			texts = append(texts, note.Text())
		}
		return false
	})
	return texts
}

// Waits until the laptop's keeper has every call's charge from the broker.
func (self *userOvrDesk) settled(ctx context.Context) {
	self.world.t.Helper()
	if err := self.keeper.AwaitKept(ctx, 0); err != nil {
		self.world.t.Fatalf("%s's laptop still waits for a charge: %v", self.name, err)
	}
}

// Runs ur on the laptop with no person at a terminal, and gives what it printed.
func (self *userOvrDesk) ur(ctx context.Context, args ...string) (string, error) {
	output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, args...))
	return string(output), err
}

// What ur prints on the laptop holds each line.
func (self *userOvrDesk) checkPrints(ctx context.Context, lines []string, args ...string) string {
	t := self.world.t
	t.Helper()
	output, err := self.ur(ctx, args...)
	if err != nil {
		t.Errorf("%s runs ur %s: %v: %s", self.name, strings.Join(args, " "), err, output)
		return output
	}
	for _, line := range lines {
		if !strings.Contains(output, line) {
			t.Errorf("ur %s on %s's laptop lacks %q:\n%s", strings.Join(args, " "), self.name, line, output)
		}
	}
	return output
}

// The registered id an agent's calls are billed to.
func (self *userOvrDesk) billed(ctx context.Context, agent sidecar.HarnessAgent) sidecar.Id {
	self.world.t.Helper()
	return userPay4AgentId(ctx, self.world.t, self.core(), agent)
}

// Calls model once for an agent outside its session, as work it did earlier, and settles it.
func (self *userOvrDesk) earlier(ctx context.Context, agentId sidecar.Id, model string, seller *computetest.FakeInferenceProvider, turn *computetest.FakeInferenceTurn) directFixtureResult {
	t := self.world.t
	t.Helper()
	runs, err := self.core().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "overrun-earlier"}); err != nil {
		t.Fatal(err)
	}
	request := directFixtureRequest()
	request.Model, request.RunId, request.AgentId = model, &runId, &agentId
	seller.Script(turn)
	result := callDirect(ctx, self.caller, request)
	self.settled(ctx)
	return result
}

// The provider's row of the question view as the app reads it, with the whole view.
func (self *userOvrScreen) overruns(ctx context.Context, provider string) (*sidecar.ComputeOverrunsView, *sidecar.ComputeProviderStatus) {
	t := self.t
	t.Helper()
	answer, err := self.compute.Overruns("")
	view := userOvrDecode[sidecar.ComputeOverrunsView](t, self.name+"'s provider questions", answer, err)
	index := slices.IndexFunc(view.Providers, func(status *sidecar.ComputeProviderStatus) bool { return status.Provider == provider })
	if index < 0 {
		t.Fatalf("%s's provider questions name no %s: %s", self.name, provider, answer)
	}
	return view, view.Providers[index]
}

// Waits for the app to hear compute_overrun of provider. An app that hears none says what its questions read as.
func (self *userOvrScreen) hears(ctx context.Context, provider string) {
	t := self.t
	t.Helper()
	select {
	case heard := <-self.heard:
		if heard != provider {
			t.Errorf("%s's app heard an overrun of %s, want %s", self.name, heard, provider)
		}
	case <-time.After(self.hearTimeout):
		_, status := self.overruns(ctx, provider)
		t.Fatalf("%s's app never heard the overrun of %s in %s, and reads %+v", self.name, provider, self.hearTimeout, status)
	case <-ctx.Done():
		t.Fatalf("%s's app never heard the overrun of %s: %v", self.name, provider, ctx.Err())
	}
}

// An agent on the laptop outside its Harness, over the shipped ur mcp. It ends with the case.
func (self *userOvrDesk) openMcp(ctx context.Context) *mcpclient.ClientSession {
	t := self.world.t
	t.Helper()
	server := mcp.NewMcpServer(mcp.DaemonOf(self.terminal.daemon), mcp.NewMcpServerSettings(sidecar.DefaultSidecarSettings(), sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	if err := self.terminal.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	command := self.terminal.command(ctx, self.terminal.executable, "mcp")
	command.WaitDelay = 5 * time.Second
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "laptop-agent", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect the agent on %s's laptop: %v", self.name, err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// What compute_balance tells an agent over ur mcp.
func userOvrMcpBalance(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) string {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "compute_balance", Arguments: map[string]any{}})
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("compute_balance over MCP: %+v, %v", reply, err)
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The network's balance as the laptop reads it.
func (self *userOvrDesk) checkBalance(ctx context.Context, label string, balance, held int64) {
	t := self.world.t
	t.Helper()
	answer, err := self.world.client(self.caller.device).Balance(ctx)
	if err != nil || answer.BalanceNanoUsd != balance || answer.HeldNanoUsd != held {
		t.Errorf("%s: the balance is %+v, %v, want %s with %s held", label, answer, err, sidecar.ComputeMoneyText(balance), sidecar.ComputeMoneyText(held))
	}
}

// Dana's own network: her laptop, and the phone she approves on.
type userOvrDana struct {
	*userPay4Devices
	desk *userOvrDesk
}

// Enrolls Dana's laptop and phone, funds her network and records her yes to both sellers.
func (self *userOvrWorld) openDana(ctx context.Context, name string) *userOvrDana {
	t := self.t
	t.Helper()
	enroll := func(ctx context.Context, name string, count int) []*directComputeCaller {
		return self.addCallersWithFunding(ctx, name, count, self.settings.FundingNanoUsd)
	}
	if self.tee != nil {
		enroll = self.tee.addTeeCallers
	}
	callers := enroll(ctx, name, 2)
	if self.payer != nil {
		self.acceptSearchTerms(ctx, callers[0].device)
	}
	devices := &userPay4Devices{directComputeWorld: self.directComputeWorld, laptop: callers[0], phone: callers[1],
		networkId: callers[0].device.Sidecar().Identity().NetworkId}
	devices.approval = userPayBudgetApprovals(ctx, self.computeLedgerWorld, devices.laptop.device, devices.phone.device)
	if err := devices.approval.records[0].PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the laptop's record: %v", err)
	}
	dana := &userOvrDana{userPay4Devices: devices, desk: self.openDesk(ctx, "Dana", devices.laptop.device.MemberId, devices.laptop)}
	dana.desk.acknowledge(ctx)
	return dana
}

// Accepts the network's web search clause, as its person does before the first search.
func (self *userOvrWorld) acceptSearchTerms(ctx context.Context, device *sidecart3.T3Device) {
	t := self.t
	t.Helper()
	settings := self.computeLedgerWorld.settings
	clause := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: "Synthetic web search clause."}
	t.Cleanup(handler.InstallComputeTermsPublicationForTest(settings, clause))
	if _, err := computeledger.ComputeRebuild(self.env, ctx, settings, device.Sidecar().Identity().NetworkId, self.inferenceBudgets); err != nil {
		t.Fatal(err)
	}
	if _, err := self.client(device).AcceptTerms(ctx, clause.Version); err != nil {
		t.Fatalf("accept the web search clause: %v", err)
	}
}

// Waits for an agent's latest run to end by itself, with nothing asked, naming words.
func (self *userOvrDesk) ended(ctx context.Context, agent sidecar.HarnessAgent, count int, words string) {
	t := self.world.t
	t.Helper()
	event := self.events.await(ctx, t, fmt.Sprintf("run %d of %s to end", count, agent.Name()), agent.Id(), count, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentSettled
	})[count-1]
	stop, message := "", ""
	event.Decode("stopReason", &stop)
	event.Decode("errorMessage", &message)
	if stop != string(sidecar.HarnessStopError) || !strings.Contains(message, words) {
		t.Fatalf("%s's run ended with %s, %q, want an error naming %q", agent.Name(), stop, message, words)
	}
}

// The person's answer to a provider's question in the app.
func (self *userOvrScreen) answer(ctx context.Context, provider, answer string) {
	t := self.t
	t.Helper()
	// the app shows the question before it takes a choice on it
	self.overruns(ctx, provider)
	if err := self.compute.AnswerOverrun(provider, answer); err != nil {
		t.Fatalf("%s answers %s about %s in the app: %v", self.name, answer, provider, err)
	}
}

// What the tool call callId told an agent's model.
func (self *userOvrDesk) told(ctx context.Context, agent sidecar.HarnessAgent, callId string) string {
	t := self.world.t
	t.Helper()
	event := self.events.await(ctx, t, "the answer to "+callId, agent.Id(), 1, func(event *sidecar.HarnessEvent) bool {
		id := ""
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &id) && id == callId
	})[0]
	return string(event.Field("result"))
}

// The approval a run waits for, once its app says so.
func (self *userOvrDesk) pendingApproval(ctx context.Context, agent sidecar.HarnessAgent, count int) sidecar.Id {
	t := self.world.t
	t.Helper()
	event := self.events.await(ctx, t, "the approval "+agent.Name()+" waits for", agent.Id(), count, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventApprovalPending
	})[count-1]
	text := ""
	if !event.Decode("approvalId", &text) {
		t.Fatalf("%s waits for an approval it does not name", agent.Name())
	}
	approvalId, err := sidecar.ParseId(text)
	if err != nil {
		t.Fatal(err)
	}
	return approvalId
}

// Asks an agent prompt, for which its remote model writes a plan and calls one tool. Gives what the tool told the model.
func (self *userOvrDesk) askTool(ctx context.Context, agent sidecar.HarnessAgent, seller *computetest.FakeInferenceProvider, prompt, callId, tool, arguments, answer string) string {
	t := self.world.t
	t.Helper()
	plan, call := userOvrAnswer(""), userOvrAnswer("")
	plan.Deltas, call.Deltas = nil, nil
	plan.ToolCalls = parPlans(t, "Answer "+callId).ToolCalls
	call.ToolCalls = []*computetest.ScriptedToolCall{{Id: callId, Name: tool, Arguments: arguments}}
	seller.Script(plan, call, userOvrAnswer(answer))
	self.prompt(agent, prompt)
	return self.told(ctx, agent, callId)
}

// Reads an answer of the app or the command, refusing a coded refusal in its place.
func userOvrDecode[T any](t testing.TB, label, answer string, err error) *T {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	refused := struct {
		Refusal json.RawMessage `json:"refusal"`
	}{}
	if json.Unmarshal([]byte(answer), &refused) == nil && 0 < len(refused.Refusal) && string(refused.Refusal) != "null" {
		t.Fatalf("%s was refused: %s", label, refused.Refusal)
	}
	decoded := new(T)
	if err := json.Unmarshal([]byte(answer), decoded); err != nil {
		t.Fatalf("%s answered %q: %v", label, answer, err)
	}
	return decoded
}
