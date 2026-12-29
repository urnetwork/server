//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-9: no single provider stands in front of a run. A refused call moves to the provider Dana named and to no other,
// and a call that is slow to answer in a run she attends is sent once more, to that provider alone.
//
// Three sellers list one model. Engy is the real adapter's own provider. SayGM answers and signs as engy does, since
// the release refuses SayGM until it signs its usage per request (G-PROV-saygm); everything past the two adapters is
// the release's. The third is a seller the policy lists and Dana never names.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	parEngyModel  = directFixtureModel
	parSaygmModel = "saygm-" + directFixtureModelPart + "-off"
	// a seller no part of the build knows but the signed policy
	parThirdSeller = "thirdseller"
	parThirdModel  = parThirdSeller + "-" + directFixtureModelPart + "-off"
	// the same model in a TEE, under another label
	parTeeModel   = "chutes-" + directFixtureModelPart + "-off"
	parTeeModelId = "5f0c6f0e-0000-4000-8000-000000000009"

	parSellerWindow = 128 * 1024
	parSellerOutput = 32 * 1024
	// what the catalog says of a prompt under 8K tokens, and what the device waits where the catalog says nothing
	parCatalogDelay  = 2 * time.Second
	parFallbackDelay = 30 * time.Second
	// a first token this late is slower than the catalog's figure, so the device's own is told from it
	parSlowToken = 3 * time.Second

	parSellerFunding = 100_000_000_000
	parSellerBalance = 1_000_000_000
)

// The case's sellers beside the shared surfaces.
type parSellers struct {
	*parStack
	compute *directComputeWorld
	caller  *directComputeCaller
	clock   *parClock
	engy    *computetest.FakeInferenceProvider
	saygm   *computetest.FakeInferenceProvider
	third   *computetest.FakeInferenceProvider
}

// The model each seller lists, at $1 a million tokens either way.
func parSellerModels() []*computetest.FakeInferenceModel {
	return []*computetest.FakeInferenceModel{{ModelId: directFixtureModelPart, ContextWindow: parSellerWindow, MaxOutput: parSellerOutput,
		InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 1_000_000, ZeroRetention: true}}
}

// One seller beside engy, on a host of its own.
func newParSeller(t testing.TB, clock *directFixtureClock, signer *directFixtureSigner, id computeservice.ComputeProviderId) *directFixtureSeller {
	t.Helper()
	provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
		Clock: clock, Seed: t.Name() + " " + string(id), Host: "api." + string(id) + ".example",
		Senders: []*computetest.FakeBtauthSigner{signer.key}, Models: parSellerModels(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &directFixtureSeller{id: id, provider: provider}
}

// The direct world's changes: the sellers, the policy's figures and texts, and the laptop's local model.
func parSellerExtension(t testing.TB, engine *parEngine) *directComputeExtension {
	return &directComputeExtension{
		balanceMicroUsd: parSellerBalance,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Models = append(parSellerModels(), &computetest.FakeInferenceModel{ModelId: directFixtureOther, ContextWindow: parSellerWindow,
				MaxOutput: parSellerOutput, InputMicroUsdPerMillion: 2_000_000, OutputMicroUsdPerMillion: 2_000_000, ZeroRetention: true})
		},
		sellers: func(clock *directFixtureClock, signer *directFixtureSigner) []*directFixtureSeller {
			return []*directFixtureSeller{
				newParSeller(t, clock, signer, computeservice.ComputeProviderIdSaygm), newParSeller(t, clock, signer, parThirdSeller),
			}
		},
		adapters: func(*computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			saygm, err := computeservice.ComputeReceiptProviderForTest(computeservice.ComputeProviderIdSaygm)
			if err != nil {
				return nil, err
			}
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{computeservice.ComputeProviderIdSaygm: saygm}, nil
		},
		policy: func(policy *sidecar.ComputePolicy) {
			for _, direct := range policy.Direct.Providers {
				for _, model := range direct.Models {
					model.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-01", FirstTokenP95: sidecar.InferEffortTimings{
						Off: sidecar.InferFirstTokenTimes{Under8K: parCatalogDelay.Milliseconds()}}}
				}
			}
			third := *policy.Disclosure(directFixtureDisclosure)
			third.Id = "inference:" + parThirdSeller
			policy.Disclosures = append(policy.Disclosures, &third)
		},
		catalog: func(model *protocol.InferCatalogModel) {
			model.ContextWindow, model.MaxOutput, model.Tools = parSellerWindow, parSellerOutput, true
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			args.Halves = map[string]sidecar.InferProviderHalf{}
			for _, seller := range []string{string(computeservice.ComputeProviderIdSaygm), parThirdSeller} {
				half, err := sidecar.NewInferReceiptHalfForTest(seller, nil)
				if err != nil {
					t.Fatal(err)
				}
				args.Halves[seller] = half
			}
			// each call settles as the release settles it, through the broker's own route
			args.Settlement, args.SettleAtBroker = nil, true
			args.Engine, args.Manifest = engine, engine.device.Manifest()
		},
		device: func(core *sidecar.SidecarSettings) {
			core.UserRoot = userStoreLabelRoot
			parHoldRuns(core)
		},
	}
}

// What one case's remote models come from.
type parRemote struct {
	compute *directComputeWorld
	caller  *directComputeCaller
	stack   *parStack
	clock   *parClock
}

// The remote models as the sellers' steps use them.
func (self *parRemote) sellers() *parSellers {
	return &parSellers{parStack: self.stack, compute: self.compute, caller: self.caller, clock: self.clock,
		engy: self.compute.provider, saygm: self.compute.sellers[0].provider, third: self.compute.sellers[1].provider}
}

// Runs a case with Dana's laptop, its daemon and her two surfaces over the compute world open makes.
func withParRemote(t *testing.T, closing *caseClose, timeout time.Duration, open func(ctx context.Context, ledger *computeLedgerWorld, engine *parEngine) *parRemote,
	run func(t testing.TB, ctx context.Context, remote *parRemote)) {
	t.Helper()
	requireUserSdkFixture(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable, binDir := parExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		clock, engine := newParClock(), newParEngine(t, []*sidecar.InferManifestModel{parModel("par", 200*1024)})
		// newComputeLedgerWorld's world with the laptop on the case's clock, which only the world's settings can give it
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		settings.T3.Sidecar.DeviceClock = clock
		closing.join(settings)
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()
		remote := open(ctx, world, engine)
		remote.clock = clock
		if err := remote.caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		stack := &parStack{world: world.World, laptop: remote.caller.device, engine: engine,
			gate: &parEvsGate{}, privacy: world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
		remote.stack = stack
		captureUserRecordEvs(t, world.World, stack.privacy, stack.authorization, stack.gate.wrap)
		stack.laptopRecord = prepareUserBotFileRecord(ctx, t, stack.laptop.Sidecar())
		stack.vaultId = remote.caller.vaultId
		stack.workspace = t.TempDir()
		stack.harness(t).SetHost(userBotFileWorkspace(stack.workspace))
		stack.workspace = stack.harness(t).WorkspaceParentForTest()
		stack.methods = append(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), sidecar.DaemonComputeDisclosureMethods(nil)...)
		stack.openDesktop(ctx, t, gitBinary, executable, binDir)
		defer stack.reportRuns(t)
		stack.turnReviewOff(ctx, t)
		run(t, ctx, remote)
	})
}

// Runs the case over the three sellers, with what configure changes of them and of Dana's laptop.
func withParSellers(t *testing.T, closing *caseClose, timeout time.Duration, run func(t testing.TB, ctx context.Context, sellers *parSellers),
	configure ...func(*directComputeExtension)) {
	t.Helper()
	withParRemote(t, closing, timeout, func(ctx context.Context, ledger *computeLedgerWorld, engine *parEngine) *parRemote {
		extension := parSellerExtension(ledger.t, engine)
		// the same model is listed in a TEE too, under another label, and no case here may call it
		sellers := extension.policy
		extension.policy = func(policy *sidecar.ComputePolicy) {
			sellers(policy)
			policy.Provider("chutes").Models = []*sidecar.ComputePolicyModel{{Model: directFixtureModelPart, ProviderModelId: parTeeModelId}}
		}
		// the broker lists a TEE model only under a policy it verified
		var verified atomic.Pointer[sidecar.ComputePolicy]
		extension.deps = func(deps *computeservice.ComputeEngineDeps) { deps.Policy = verified.Load }
		extension.models = func(_ context.Context, world *directComputeWorld) []*protocol.InferCatalogModel {
			verifier, err := world.fakePolicy.Verifier(false)
			if err != nil {
				ledger.t.Fatal(err)
			}
			policy, err := verifier.Verify(world.policy.Document, world.policy.Signature, world.clock.Now())
			if err != nil {
				ledger.t.Fatal(err)
			}
			verified.Store(policy)
			return []*protocol.InferCatalogModel{{
				Provider: "chutes", Model: directFixtureModelPart, ProviderModelId: parTeeModelId,
				Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(sidecar.ComputeLabelAp), ServingCodeUnmeasured: true,
				Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: parSellerWindow, MaxOutput: parSellerOutput,
				InputNanoUsdPerMillion: 1_000_000_000, OutputNanoUsdPerMillion: 1_000_000_000, Modalities: []string{"text"}, Tools: true,
			}}
		}
		for _, change := range configure {
			change(extension)
		}
		compute := newExtendedDirectComputeWorld(ledger.t, ctx, ledger, &directFixtureClock{}, extension)
		return &parRemote{compute: compute, caller: compute.addCallersWithFunding(ctx, "dana-sellers", 1, parSellerFunding)[0]}
	}, func(t testing.TB, ctx context.Context, remote *parRemote) { run(t, ctx, remote.sellers()) })
}

// A private text the broker's log may not hold either.
func (self *parSellers) canary(label string) string {
	text := self.parStack.canary(label)
	self.compute.serviceLog.Forbid(label, []byte(text))
	return text
}

// No private text of the case reached the services' stores, what they carried or the broker's log.
func (self *parSellers) checkServices(t testing.TB) {
	t.Helper()
	self.engine.check(t)
	for _, finding := range self.compute.serviceLog.Scan() {
		t.Errorf("the broker's log holds %s", finding.Needle)
	}
	self.checkPrivacy(t)
}

// One answer, whose output tokens are what it costs.
func parSellerTurn(answer string, outputTokens uint64) *computetest.FakeInferenceTurn {
	return &computetest.FakeInferenceTurn{Deltas: []string{answer}, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: outputTokens}}
}

// The refusal of a provider with no room.
func parSellerBusy() *computetest.FakeInferenceTurn {
	return &computetest.FakeInferenceTurn{ErrorStatus: 429, ErrorBody: `{"error":{"message":"no capacity now","type":"rate_limit"}}`}
}

// An answer whose first token waits for the test.
func parSellerHeld(turn *computetest.FakeInferenceTurn) (*computetest.FakeInferenceTurn, *computetest.ScriptedStall) {
	stall := computetest.NewScriptedStall(0)
	turn.Stall = stall
	return turn, stall
}

// Opens an agent on engy's model from the desktop app.
func (self *parSellers) open(t testing.TB, name, more string) sidecar.HarnessAgent {
	t.Helper()
	return self.openOn(t, name, parEngyModel, more)
}

// Opens an agent on any model from the desktop app.
func (self *parSellers) openOn(t testing.TB, name, model, more string) sidecar.HarnessAgent {
	t.Helper()
	agentId, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q%s}`, name, model, more))
	if err != nil {
		t.Fatalf("open %s in the desktop app: %v", name, err)
	}
	return userBotFileAgent(t, self.laptop.Sidecar(), agentId)
}

// Dana's prompt in the desktop app.
func (self *parSellers) prompt(t testing.TB, agent sidecar.HarnessAgent, text string) {
	t.Helper()
	if err := self.view.Prompt(agent.Id().String(), text); err != nil {
		t.Fatalf("prompt %s in the desktop app: %v", agent.Name(), err)
	}
}

// Waits for the answer Dana reads, which names the model of the provider that gave it.
func (self *parSellers) answered(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, answer, model string) {
	t.Helper()
	said := self.events.await(ctx, t, "the answer "+answer, agent.Id(), 1, parSaid(answer))
	if named := said[0].Message().Model(); named != model {
		t.Fatalf("the answer's badge names %q, want %s", named, model)
	}
	userBot4Idle(ctx, t, agent)
}

// The calls each seller took so far, by any end.
type parSellerCounts struct{ engy, saygm, third int }

// How many calls each seller has had.
func (self *parSellers) counts() parSellerCounts {
	return parSellerCounts{len(self.engy.Calls()), len(self.saygm.Calls()), len(self.third.Calls())}
}

// The sellers took exactly the calls named since before, and the broker authorized one call for each.
func (self *parSellers) checkCalls(t testing.TB, label string, before parSellerCounts, engy, saygm int) {
	t.Helper()
	now := self.counts()
	if now.engy-before.engy != engy || now.saygm-before.saygm != saygm || now.third != 0 {
		t.Fatalf("%s: engy took %d calls, SayGM %d and the third %d, want %d, %d and none",
			label, now.engy-before.engy, now.saygm-before.saygm, now.third, engy, saygm)
	}
	for _, seller := range []*computetest.FakeInferenceProvider{self.engy, self.saygm, self.third} {
		if refusals := seller.Refusals(); len(refusals) != 0 {
			t.Fatalf("%s: %s refused a request the case never scripted: %+v", label, seller.Host(), refusals[0])
		}
	}
	refused := self.compute.refusedAuthorizations()
	if authorized := int(self.compute.authorizeCount.Load()) - len(refused); authorized != now.engy+now.saygm {
		t.Fatalf("%s: the broker authorized %d calls and the sellers took %d; it refused %q", label, authorized, now.engy+now.saygm, refused)
	}
	for _, answer := range refused {
		// the clock the case moves is the laptop's alone, so the next call's nonce can be ahead of the broker's clock: the
		// laptop then asks once more with the time the refusal carries, and nothing was authorized
		if !strings.Contains(answer, `"reason":"nonce"`) {
			t.Fatalf("%s: the broker refused an authorization: %s", label, answer)
		}
	}
	for _, call := range slices.Concat(self.engy.Calls(), self.saygm.Calls()) {
		if call.DeclaredModel != directFixtureModelPart {
			t.Fatalf("%s: a call went to the model %s", label, call.DeclaredModel)
		}
	}
}

// Whether a usage event tells that the call moved, in these words.
func parMoved(note string) func(event *sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		shown := ""
		return event.Type == sidecar.HarnessEventUsage && event.Decode("providerMove", &shown) && shown == note
	}
}

// The waits for a first token the desktop app showed of an agent, each as it ended.
func (self *parSellers) hedgeWaits(agent sidecar.HarnessAgent) []*sidecar.HarnessWaitRecord {
	records := []*sidecar.HarnessWaitRecord{}
	self.events.of(agent.Id(), func(event *sidecar.HarnessEvent) bool {
		record := &sidecar.HarnessWaitRecord{}
		if event.Type == sidecar.HarnessEventWait && event.Decode("wait", record) && record.Row == "K-5" && record.Phase == sidecar.HarnessWaitPhaseEnd {
			records = append(records, record)
		}
		return false
	})
	return records
}

// The last wait for a first token lasted want, up to the slack a loaded machine adds to a measured one.
func (self *parSellers) checkHedgeWait(t testing.TB, label string, agent sidecar.HarnessAgent, want, slack time.Duration) {
	t.Helper()
	waits := self.hedgeWaits(agent)
	if len(waits) == 0 {
		t.Fatalf("%s: no wait for a first token was shown", label)
	}
	last := waits[len(waits)-1]
	// the wait starts just after its call does, and its deadline counts from the call
	if delay := last.Deadline.Sub(last.Started); delay < want-500*time.Millisecond || want+slack < delay {
		t.Fatalf("%s: the hedge waited %s, want %s", label, delay, want)
	}
	if lasted := time.Duration(last.DurationMs) * time.Millisecond; lasted < want-500*time.Millisecond {
		t.Fatalf("%s: the copy went after %s, before the %s it was to wait", label, lasted, want)
	}
}

// Dana acknowledges a provider's disclosure in the terminal, its whole text shown first.
func (self *parSellers) acknowledge(ctx context.Context, t testing.TB, id string) {
	t.Helper()
	list, err := self.laptop.Sidecar().ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool { return view.Id == id })
	if index < 0 {
		t.Fatalf("the device lists no disclosure %s", id)
	}
	output, err := answerUserCliPrompt(t, self.terminal.command(ctx, self.terminal.executable, "disclosures", "ack", id),
		strings.TrimSpace(list.Disclosures[index].TerminalText()), `type "I understand"`, sidecar.HarnessDisclosureAcknowledgment, nil)
	if err != nil || !bytes.Contains(output, []byte("acknowledged "+id)) {
		t.Fatalf("acknowledge %s: %q, %v", id, output, err)
	}
}

// Dana's change of her models key in the terminal, which shows it before her yes.
func (self *parSellers) setModels(ctx context.Context, t testing.TB, shown string, args ...string) {
	t.Helper()
	terminal := self.openTerminal(ctx, t, append([]string{"models", "set"}, args...)...)
	if asked := terminal.await(ctx, t, "set the models key?"); !strings.Contains(asked, shown) {
		t.Fatalf("ur models set %v asked before it showed %q:\n%s", args, shown, asked)
	}
	terminal.send(t, "y")
	terminal.finish(ctx, t)
}

// The same change refused after Dana's yes, with the reason shown.
func (self *parSellers) refuseModels(ctx context.Context, t testing.TB, reason string, args ...string) {
	t.Helper()
	terminal := self.openTerminal(ctx, t, append([]string{"models", "set"}, args...)...)
	terminal.await(ctx, t, "set the models key?")
	terminal.send(t, "y")
	terminal.await(ctx, t, reason)
	terminal.fails(ctx, t)
}

// The alternates Dana's models key names for engy's model, as her desktop app reads them.
func (self *parSellers) alternates(t testing.TB) []string {
	t.Helper()
	encoded, err := self.desktop.Models().Settings()
	if err != nil {
		t.Fatal(err)
	}
	settings := &sidecar.InferModelsSettings{}
	if err := json.Unmarshal([]byte(encoded), settings); err != nil {
		t.Fatal(err)
	}
	return settings.Alternates[parEngyModel]
}

// Before anything is called: what Dana may name as an alternate, and that no agent's process may name one.
func parSellerNames(ctx context.Context, t testing.TB, sellers *parSellers) {
	t.Helper()
	sellers.acknowledge(ctx, t, directFixtureDisclosure)
	sellers.acknowledge(ctx, t, "inference:"+parThirdSeller)
	sellers.setModels(ctx, t, `egress default: unset -> auto:us`, "--egress=auto:us")

	catalog, err := sellers.desktop.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{parEngyModel, parSaygmModel, parThirdModel, parTeeModel} {
		if !strings.Contains(catalog, name) {
			t.Fatalf("the desktop app's catalog does not list %s", name)
		}
	}
	name := "--alternate=" + parEngyModel + "="
	sellers.refuseModels(ctx, t, "inference:saygm", name+parSaygmModel)
	sellers.refuseModels(ctx, t, "with the same label, tier and effort", name+parTeeModel)
	sellers.refuseModels(ctx, t, "a different remote provider", name+"engy-"+directFixtureOther+"-off")
	sellers.acknowledge(ctx, t, "inference:saygm")

	// a harness's process, and so whatever an agent runs in it, may not name one even with a terminal to say yes at
	runs, err := sellers.laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", `"$0" "$@"; exit $?`, sellers.terminal.executable, "models", "set", name+parSaygmModel)
	cmd.Dir, cmd.Env = sellers.terminal.home, sellers.terminal.env
	underHarness := sellers.followTerminal(t, cmd)
	underHarness.await(ctx, t, "set the models key?")
	process, err := sidecar.SystemProcessTable().Process(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: sidecar.NewId(), Harness: "codex", ProcessId: process.Identity.Pid,
		ProcessStartMillis: process.Identity.StartMillis}); err != nil {
		t.Fatal(err)
	}
	underHarness.send(t, "y")
	underHarness.await(ctx, t, sidecar.ErrDaemonMethodPersonOnly.Error())
	underHarness.fails(ctx, t)
	if named := sellers.alternates(t); len(named) != 0 {
		t.Fatalf("a refused change named the alternates %v", named)
	}
	sellers.setModels(ctx, t, "alternates "+parEngyModel+":  -> "+parSaygmModel, name+parSaygmModel)
	if named := sellers.alternates(t); !slices.Equal(named, []string{parSaygmModel}) {
		t.Fatalf("Dana's models key names the alternates %v", named)
	}
	sellers.checkCalls(t, "before the first prompt", parSellerCounts{}, 0, 0)
}

// Step 1: a busy provider's call goes at once to the one Dana named, and the next goes back.
func parSellerMoves(ctx context.Context, t testing.TB, sellers *parSellers, agent sidecar.HarnessAgent) {
	t.Helper()
	before := sellers.counts()
	ask, moved, back := sellers.canary("PAR-9 busy prompt"), sellers.canary("PAR-9 moved answer"), sellers.canary("PAR-9 engy answer")
	sellers.engy.Script(parSellerBusy())
	sellers.saygm.Script(parSellerTurn(moved, 200))
	terminal := sellers.openTerminal(ctx, t, "harness", "--agent="+agent.Name())
	terminal.send(t, ask)
	terminal.await(ctx, t, moved)
	sellers.answered(ctx, t, agent, moved, parSaygmModel)
	terminal.send(t, "/quit")
	shown := terminal.finish(ctx, t)
	for _, line := range []string{"SayGM answered: engy was busy", parSaygmModel} {
		if !strings.Contains(shown, line) {
			t.Fatalf("the terminal did not show %q", line)
		}
	}
	sellers.events.await(ctx, t, "the note that SayGM answered", agent.Id(), 1, parMoved("SayGM answered: engy was busy"))
	sellers.checkCalls(t, "the moved call", before, 1, 1)
	sellers.checkSameRequest(t, sellers.engy.Calls()[before.engy], sellers.saygm.Calls()[before.saygm])
	if retries := sellers.retries(agent); len(retries) != 0 {
		t.Fatalf("the moved call backed off first: %v", retries)
	}
	if dials := sellers.caller.egress.dialed(); len(dials) != 2 || dials[0].country != "us" || dials[1].country != "us" ||
		dials[0].host != sellers.engy.Host() || dials[1].host != sellers.saygm.Host() {
		t.Fatalf("the two calls left by %+v, want the exit in the country Dana chose for each", dials)
	}

	sellers.engy.Script(parSellerTurn(back, 200))
	sellers.prompt(t, agent, "And now? "+sellers.canary("PAR-9 second prompt"))
	sellers.answered(ctx, t, agent, back, parEngyModel)
	sellers.checkCalls(t, "engy with room again", before, 2, 1)
}

// The waits before each retry the desktop app showed of an agent, in milliseconds.
func (self *parSellers) retries(agent sidecar.HarnessAgent) []int64 {
	delays := []int64{}
	self.events.of(agent.Id(), func(event *sidecar.HarnessEvent) bool {
		var delay int64
		if event.Type == sidecar.HarnessEventAutoRetryStart && event.Decode("delayMs", &delay) {
			delays = append(delays, delay)
		}
		return false
	})
	return delays
}

var parSaltLine = regexp.MustCompile(`\[ur:[0-9a-f]+\]`)

// Two sellers were sent one request: only the caller value and the salt, which each call has of its own, may differ.
func (self *parSellers) checkSameRequest(t testing.TB, first, second *computetest.FakeInferenceCall) {
	t.Helper()
	read := func(call *computetest.FakeInferenceCall) map[string]any {
		request := map[string]any{}
		if err := json.Unmarshal(parSaltLine.ReplaceAll(call.Body, nil), &request); err != nil {
			t.Fatal(err)
		}
		delete(request, "user")
		return request
	}
	if a, b := read(first), read(second); !reflect.DeepEqual(a, b) {
		for field := range a {
			if !reflect.DeepEqual(a[field], b[field]) {
				t.Errorf("the two sellers' requests differ in %s: %.300v and %.300v", field, a[field], b[field])
			}
		}
		t.Fatalf("the alternate was sent another request, of %d fields against %d", len(b), len(a))
	}
}

// Step 2: with no alternate named a refused call waits and tries engy again, then asks Dana, who may take another
// provider once or always.
func parSellerRemoved(ctx context.Context, t testing.TB, sellers *parSellers, agent sidecar.HarnessAgent) {
	t.Helper()
	if err := sellers.desktop.Models().SetSettings(fmt.Sprintf(`{"alternates":{%q:[]}}`, parEngyModel)); err != nil {
		t.Fatalf("remove the alternate in the desktop app: %v", err)
	}
	if named := sellers.alternates(t); len(named) != 0 {
		t.Fatalf("Dana's models key still names %v", named)
	}
	retries, asked := 0, 0
	refuse := func(ask, answer, choice string) {
		t.Helper()
		before := sellers.counts()
		sellers.engy.Script(parSellerBusy(), parSellerBusy(), parSellerBusy(), parSellerBusy())
		sellers.saygm.Script(parSellerTurn(answer, 200))
		sellers.prompt(t, agent, ask)
		choose := func(title, value string, options ...string) {
			t.Helper()
			asked++
			event := sellers.events.await(ctx, t, "the question "+title, agent.Id(), asked, func(event *sidecar.HarnessEvent) bool {
				return event.Type == sidecar.HarnessEventUiRequest
			})[asked-1]
			request := event.UiRequest()
			if request == nil || request.Method != sidecar.HarnessUiSelect || request.Title != title || !slices.Equal(request.Options, options) {
				t.Fatalf("Dana was asked %+v, want %q of %q", request, title, options)
			}
			sellers.checkCalls(t, "while Dana is asked "+title, before, 4, 0)
			if err := sellers.view.RespondUi(request.Id, fmt.Sprintf(`{"value":%q}`, value)); err != nil {
				t.Fatal(err)
			}
		}
		choose(parEngyModel+" failed: "+string(sidecar.InferErrorCapacity), sidecar.HarnessFailureAnotherProvider,
			sidecar.HarnessFailureRetry, sidecar.HarnessFailureAnotherModel, sidecar.HarnessFailureLocal, sidecar.HarnessFailureAnotherProvider)
		choose(sidecar.HarnessFailureAnotherProvider, parSaygmModel, parSaygmModel, parThirdModel)
		choose("Use "+parSaygmModel+" for "+parEngyModel+"?", choice, "once", "always")
		sellers.answered(ctx, t, agent, answer, parSaygmModel)
		sellers.checkCalls(t, "the provider Dana picked "+choice, before, 4, 1)
		retries += 3
		delays := sellers.retries(agent)
		if len(delays) != retries {
			t.Fatalf("the refused call was tried again %d times, want 3", len(delays)-retries+3)
		}
		for i, delay := range delays[retries-3:] {
			// 2 s, doubling, with up to a quarter's jitter (§7.4)
			if want := int64(2000) << i; delay < want*3/4 || want*5/4 < delay {
				t.Fatalf("retry %d waited %d ms, want about %d", i+1, delay, want)
			}
		}
	}

	refuse(sellers.canary("PAR-9 refused prompt"), sellers.canary("PAR-9 once answer"), "once")
	if named := sellers.alternates(t); len(named) != 0 {
		t.Fatalf("taking a provider once named the alternates %v", named)
	}
	before, back := sellers.counts(), sellers.canary("PAR-9 after once")
	sellers.engy.Script(parSellerTurn(back, 200))
	sellers.prompt(t, agent, sellers.canary("PAR-9 prompt after once"))
	sellers.answered(ctx, t, agent, back, parEngyModel)
	sellers.checkCalls(t, "the call after a provider taken once", before, 1, 0)

	refuse(sellers.canary("PAR-9 refused again"), sellers.canary("PAR-9 always answer"), "always")
	if named := sellers.alternates(t); !slices.Equal(named, []string{parSaygmModel}) {
		t.Fatalf("taking a provider always named the alternates %v", named)
	}
}

// Step 3's short prompt: engy is silent for the catalog's two seconds, so SayGM gets one copy and answers first.
func parSellerHedges(ctx context.Context, t testing.TB, sellers *parSellers, agent sidecar.HarnessAgent) {
	t.Helper()
	before, answer := sellers.counts(), sellers.canary("PAR-9 hedged answer")
	slow, engyHeld := parSellerHeld(parSellerTurn(sellers.canary("PAR-9 late answer"), 200))
	quick, saygmHeld := parSellerHeld(parSellerTurn(answer, 19_000))
	defer engyHeld.Release()
	defer saygmHeld.Release()
	sellers.engy.Script(slow)
	sellers.saygm.Script(quick)
	terminal := sellers.openTerminal(ctx, t, "harness", "--agent="+agent.Name())
	terminal.send(t, sellers.canary("PAR-9 hedged prompt"))
	awaitParStall(ctx, t, engyHeld, "engy's call")
	awaitParStall(ctx, t, saygmHeld, "SayGM's copy")
	sellers.checkHedgeWait(t, "a short prompt", agent, parCatalogDelay, 0)
	// both stay silent for longer than another hedge would wait
	sellers.clock.advance(2 * parCatalogDelay)
	sellers.checkCalls(t, "both sellers silent", before, 1, 1)
	saygmHeld.Release()
	terminal.await(ctx, t, "hedges 1 ($0.02)")
	sellers.answered(ctx, t, agent, answer, parSaygmModel)
	terminal.send(t, "/quit")
	terminal.finish(ctx, t)
	sellers.awaitClosed(ctx, t, sellers.engy, before.engy)
	sellers.checkCalls(t, "the hedged call", before, 1, 1)
	sellers.checkSameRequest(t, sellers.engy.Calls()[before.engy], sellers.saygm.Calls()[before.saygm])
}

// Waits for a seller to see its call canceled, for which it bills nothing.
func (self *parSellers) awaitClosed(ctx context.Context, t testing.TB, seller *computetest.FakeInferenceProvider, index int) {
	t.Helper()
	for {
		ended := seller.CallEnded()
		if call := seller.Calls()[index]; call.State == computetest.FakeInferenceCallClosed {
			if call.ChargeMicro != 0 || len(call.Receipts) != 0 {
				t.Fatalf("%s billed a canceled call: %+v", seller.Host(), call)
			}
			return
		} else if call.State != computetest.FakeInferenceCallInProgress {
			t.Fatalf("the call %s lost ended %s, want canceled", seller.Host(), call.State)
		}
		select {
		case <-ended:
		case <-ctx.Done():
			t.Fatalf("%s's lost call was never canceled: %v", seller.Host(), ctx.Err())
		}
	}
}

// Step 3's long prompt: the catalog says nothing of 40K tokens, so the copy waits the device's own thirty seconds,
// and engy, which answers first, is the one kept.
func parSellerLongPrompt(ctx context.Context, t testing.TB, sellers *parSellers, agent sidecar.HarnessAgent) {
	t.Helper()
	before, answer := sellers.counts(), sellers.canary("PAR-9 long answer")
	slow, engyHeld := parSellerHeld(parSellerTurn(answer, 200))
	quick, saygmHeld := parSellerHeld(parSellerTurn(sellers.canary("PAR-9 unread copy"), 200))
	defer engyHeld.Release()
	defer saygmHeld.Release()
	sellers.engy.Script(slow)
	sellers.saygm.Script(quick)
	// four bytes a token
	sellers.prompt(t, agent, sellers.canary("PAR-9 long prompt")+strings.Repeat(" The archive's next page follows.", 40_000*4/33))
	awaitParStall(ctx, t, engyHeld, "engy's long call")
	awaitParStall(ctx, t, saygmHeld, "SayGM's copy of the long call")
	sellers.checkHedgeWait(t, "a 40K-token prompt", agent, parFallbackDelay, 0)
	engyHeld.Release()
	sellers.answered(ctx, t, agent, answer, parEngyModel)
	sellers.awaitClosed(ctx, t, sellers.saygm, before.saygm)
	sellers.checkCalls(t, "the long call", before, 1, 1)
	sellers.checkSameRequest(t, sellers.engy.Calls()[before.engy], sellers.saygm.Calls()[before.saygm])
	// this agent has every tool, and none of them tells of alternates or can name one
	if body := sellers.engy.Calls()[before.engy].Body; !bytes.Contains(body, []byte(sidecar.HarnessToolAgentLaunch)) ||
		bytes.Contains(bytes.ToLower(body), []byte("alternate")) {
		t.Fatal("the agent's tools tell it of provider alternates")
	}
	if moves := sellers.events.of(agent.Id(), func(event *sidecar.HarnessEvent) bool {
		note := ""
		return event.Decode("providerMove", &note)
	}); len(moves) != 0 {
		t.Fatal("the run noted a move though engy's own answer was kept")
	}
}

// Step 4: runs of a program no one attends, started from the terminal, hedge only where the program says so.
func parSellerAlone(ctx context.Context, t testing.TB, sellers *parSellers, beside sidecar.HarnessAgent) {
	t.Helper()
	store, err := sellers.laptop.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	for _, hedge := range []sidecar.HarnessHedge{sidecar.HarnessHedgeAuto, sidecar.HarnessHedgeOn, sidecar.HarnessHedgeOff} {
		before, name := sellers.counts(), "nightly-"+string(hedge)
		answer := sellers.canary("PAR-9 " + name + " answer")
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "The nightly digest", Entry: name, Trusted: true,
			Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: name, Model: parEngyModel, Hedge: hedge,
				Profile: sidecar.HarnessProfileLocal, Tools: []string{"read"}, Instructions: sellers.canary("PAR-9 " + name + " prompt")}}}}
		if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
		userBot4Flush(ctx, t, sellers.laptopRecord)
		sellers.turnProgramReviewOff(ctx, t, program.Id.String())
		slow, engyHeld := parSellerHeld(parSellerTurn(answer, 200))
		defer engyHeld.Release()
		sellers.engy.Script(slow)
		if hedge == sidecar.HarnessHedgeOn {
			sellers.saygm.Script(parSellerTurn(answer, 200))
		}
		started := parStartedAgent.FindStringSubmatch(sellers.openTerminal(ctx, t, "program", "run", program.Id.String()).finish(ctx, t))
		if started == nil {
			t.Fatal("ur program run named no agent")
		}
		awaitParStall(ctx, t, engyHeld, name+"'s call")
		agent := sellers.child(t, started[1])
		if sellers.harness(t).UiBroker().Attached(agent.Run().Id()) {
			t.Fatalf("someone attends %s", name)
		}
		if hedge == sidecar.HarnessHedgeOn {
			userBot4Idle(ctx, t, agent)
			sellers.awaitClosed(ctx, t, sellers.engy, before.engy)
			sellers.checkCalls(t, name, before, 1, 1)
			continue
		}
		if hedge == sidecar.HarnessHedgeOff {
			if sellers.hedgeWaiting(t, agent) {
				t.Fatal("a run that never hedges waits for a first token to hedge")
			}
			sellers.clock.advance(parSlowToken)
		} else {
			sellers.passFirstToken(ctx, t, agent)
		}
		// another run's whole call passes meanwhile, so a copy sent now would have been authorized by its end
		sellers.engy.Script(parSellerTurn("Still here beside "+name+".", 200))
		sellers.prompt(t, beside, "Are you there beside "+name+"?")
		sellers.answered(ctx, t, beside, "Still here beside "+name+".", parEngyModel)
		sellers.checkCalls(t, name+" while engy is silent", before, 2, 0)
		engyHeld.Release()
		userBot4Idle(ctx, t, agent)
		sellers.checkCalls(t, name, before, 2, 0)
	}
}

// Whether agent's run waits for a first token at this moment.
func (self *parSellers) hedgeWaiting(t testing.TB, agent sidecar.HarnessAgent) bool {
	t.Helper()
	return slices.ContainsFunc(self.harness(t).RunWaits(agent.Run().Id()).Open, func(record *sidecar.HarnessWaitRecord) bool { return record.Row == "K-5" })
}

// Moves the clock past the wait for a first token of agent, which no one attends. The seller holds its answer a little
// before the laptop starts to time the call, so the clock moves only once the wait shows that it does.
func (self *parSellers) passFirstToken(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, agent.Name()+"'s wait for a first token", func(context.Context) (bool, error) { return self.hedgeWaiting(t, agent), nil })
	self.clock.advance(parSlowToken)
	awaitPassiveVaultT3(t, ctx, agent.Name()+"'s wait for a first token to pass", func(context.Context) (bool, error) { return !self.hedgeWaiting(t, agent), nil })
}

// Step 3's measured wait: after fifty short calls the hedge waits the device's own p95, not the catalog's figure.
func parSellerMeasured(ctx context.Context, t testing.TB, sellers *parSellers, agent, unhedged sidecar.HarnessAgent) {
	t.Helper()
	before := sellers.counts()
	defer func() {
		if t.Failed() {
			sizes := []int{}
			for _, call := range sellers.engy.Calls() {
				sizes = append(sizes, len(call.Body))
			}
			t.Logf("the requests engy took, in bytes: %v", sizes)
		}
	}()
	// a device measures each prompt size on its own, so the readings are shared out and no conversation grows long
	readers := []sidecar.HarnessAgent{unhedged}
	for i := range 4 {
		readers = append(readers, sellers.open(t, fmt.Sprintf("readings-%d", i+2), `,"tools":["read"],"hedge":"off"`))
	}
	// no one attends this one, so its slow calls are timed and never sent twice
	alone, err := sellers.harness(t).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "slow-readings", Model: parEngyModel, Tools: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		answer := fmt.Sprintf("Reading %d is in.", i+1)
		turn := parSellerTurn(answer, 200)
		if i%12 != 0 {
			reader := readers[i%len(readers)]
			sellers.engy.Script(turn)
			sellers.prompt(t, reader, fmt.Sprintf("Take reading %d.", i+1))
			sellers.answered(ctx, t, reader, answer, parEngyModel)
			continue
		}
		// every twelfth is slow, five in all, so the p95 is one of them
		held, stall := parSellerHeld(turn)
		sellers.engy.Script(held)
		if err := alone.Prompt(ctx, fmt.Sprintf("Take reading %d.", i+1), nil); err != nil {
			t.Fatal(err)
		}
		awaitParStall(ctx, t, stall, "a slow reading")
		sellers.passFirstToken(ctx, t, alone)
		stall.Release()
		userBot4Idle(ctx, t, alone)
	}
	// none of these agents sends a call twice, so all fifty went to engy alone though SayGM is named
	sellers.checkCalls(t, "fifty short calls", before, 50, 0)
	for _, reader := range readers {
		if waits := sellers.hedgeWaits(reader); len(waits) != 0 {
			t.Fatal("an agent whose hedge is off waited to send one")
		}
	}

	before = sellers.counts()
	answer := sellers.canary("PAR-9 measured answer")
	slow, engyHeld := parSellerHeld(parSellerTurn(sellers.canary("PAR-9 measured late answer"), 200))
	defer engyHeld.Release()
	sellers.engy.Script(slow)
	sellers.saygm.Script(parSellerTurn(answer, 200))
	sellers.prompt(t, agent, sellers.canary("PAR-9 measured prompt"))
	sellers.answered(ctx, t, agent, answer, parSaygmModel)
	sellers.checkHedgeWait(t, "after fifty calls", agent, parSlowToken, 2*time.Second)
	sellers.awaitClosed(ctx, t, sellers.engy, before.engy)
	sellers.checkCalls(t, "the measured hedge", before, 1, 1)
}

// Each seller's finished calls are charged once, at the usage it signed, and nothing else is but what the case names
// beside them, in nano-USD. A call a seller refused or the laptop cut settles at that seller's own figure, nothing: the
// ledger holds at most one empty charge for it.
func parSellerLedger(ctx context.Context, t testing.TB, sellers *parSellers, beside ...int64) {
	t.Helper()
	charges, total, unserved := map[string]int64{}, int64(0), 0
	for i, amount := range beside {
		charges[fmt.Sprintf("beside %d", i)] = amount
		total += amount
	}
	for _, call := range slices.Concat(sellers.engy.Calls(), sellers.saygm.Calls()) {
		switch call.State {
		case computetest.FakeInferenceCallFinished:
			if len(call.Receipts) != 1 || call.ChargeMicro <= 0 {
				t.Fatalf("a finished call left %d receipts and a charge of %d", len(call.Receipts), call.ChargeMicro)
			}
			charges[call.RequestId] = call.ChargeMicro * 1000
			total += call.ChargeMicro * 1000
		case computetest.FakeInferenceCallClosed, computetest.FakeInferenceCallFailed:
			if call.ChargeMicro != 0 {
				t.Fatalf("a call that ended %s was billed", call.State)
			}
			unserved++
		default:
			t.Fatalf("a call was left %s", call.State)
		}
	}
	client := sellers.compute.client(sellers.laptop)
	awaitPassiveVaultT3(t, ctx, "each seller's own charge", func(ctx context.Context) (bool, error) {
		balance, err := client.Balance(ctx)
		if err != nil {
			return false, nil
		}
		if balance.BalanceNanoUsd < parSellerFunding-total {
			return false, fmt.Errorf("the network was charged %d nano-USD, past its sellers' %d", parSellerFunding-balance.BalanceNanoUsd, total)
		}
		return balance.BalanceNanoUsd == parSellerFunding-total, nil
	})
	// the broker's job writes the settled charges a person reads, which nothing here runs by itself
	sellers.compute.bookNetworks(ctx, sellers.laptop.Sidecar().Identity().NetworkId)
	counted, amounts := 0, map[int64]int{}
	for _, amount := range charges {
		amounts[amount]++
	}
	for cursor := ""; ; {
		page, err := client.Charges(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range page.Charges {
			if entry.Charge != nil && entry.Charge.AmountNanoUsd == 0 {
				if unserved--; unserved < 0 || entry.Charge.Units != (sidecar.ComputeUnits{}) || entry.Charge.AbsorbedNanoUsd != 0 || entry.Charge.OverrunNanoUsd != 0 {
					t.Fatalf("the ledger holds an empty charge for no call that ended unserved: %+v", entry.Charge)
				}
				continue
			}
			if entry.Charge == nil || entry.Charge.AbsorbedNanoUsd != 0 || amounts[entry.Charge.AmountNanoUsd] == 0 {
				t.Fatalf("the ledger holds a charge no seller made: %+v", entry.Charge)
			}
			amounts[entry.Charge.AmountNanoUsd]--
			counted++
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if counted != len(charges) {
		t.Fatalf("the ledger holds %d charges for the sellers' %d finished calls", counted, len(charges))
	}
}

// The signed run names the provider that answered each call, and each call's request rebuilds to the hash recorded.
func parSellerRecord(ctx context.Context, t testing.TB, sellers *parSellers, agent sidecar.HarnessAgent, want []string) {
	t.Helper()
	userBot4Flush(ctx, t, sellers.laptopRecord)
	reader := sellers.laptopRecord.SessionReader()
	view, err := reader.Open(ctx, sellers.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatalf("open the signed run: %v", err)
	}
	named, exits := []string{}, map[string]bool{}
	for i, call := range view.Calls {
		if call.Body == nil || call.Body.GetRoute() != sidecar.RecordModelCallRouteDirect {
			t.Fatalf("call %d has no signed direct receipt", i+1)
		}
		named = append(named, call.Body.GetModel())
		exits[call.Body.GetExit()] = true
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call,
			OtherRun: func(ctx context.Context, runId sidecar.Id) (*sidecar.SessionRunView, error) {
				return reader.Open(ctx, sellers.vaultId, runId)
			}})
		if err != nil {
			t.Fatalf("rebuild call %d: %v", i+1, err)
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || !bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
			t.Fatalf("call %d, to %s, rebuilt as %s, exact=%t, %s against the recorded %s: %q", i+1, call.Body.GetModel(), rebuilt.Check, rebuilt.Exact,
				hex.EncodeToString(rebuilt.RequestSha256[:]), hex.EncodeToString(rebuilt.CallSha256), rebuilt.Fault)
		}
	}
	if !slices.Equal(named, want) {
		t.Fatalf("the signed run names the models %q, want %q", named, want)
	}
	if len(exits) != 1 {
		t.Fatalf("the run's calls left by the exits %v, want the one Dana's choice gives", exits)
	}
}
