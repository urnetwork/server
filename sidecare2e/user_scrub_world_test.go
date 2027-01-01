//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of the redaction cases (INTEGRATION.md's SCRUB-1 to SCRUB-5): Dana's desk, whose agents run on a scripted
// model of her own or on a seller's outside any TEE, her phone, which reads the record her desk signs, and the list of
// secret values the desk has met, which she answers for in her app and at her terminal.
//
// Each device runs its record's own component, as `ur daemon` and the app do: it shares the list once Dana has answered
// for a value, and rewrites what is sealed already (DESIGN-COMPUTE §37.6, §37.9). A value nobody has answered for goes to
// the model and is sealed as written until she answers (CO-75). user_scrub_share_test.go holds what needs more devices
// than these two.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userScrubListLetters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	userScrubListLower   = "abcdefghijklmnopqrstuvwxyz0123456789"
	userScrubListBase32  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	userScrubListHex     = "0123456789abcdef"
	userScrubListBase64  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

	// The devices, as the close names them.
	userScrubListLaptop = "laptop"
	userScrubListPhone  = "phone"

	// How long the desk of a remote case keeps its claim on a run, past the longest move of its clock twice over.
	userScrubListClaim = 18 * 24 * time.Hour

	// What a run's own check of its result opens with, a request no script of a case answers.
	userScrubListGrade = "Grade the result."

	// The review's group a redaction question stands in, as the person reads it.
	userScrubListWaiting = "Waiting on you"
)

// What a case's world is made with.
type userScrubListArgs struct {
	caseId string
	// The network's name.
	name string
	// Where a chaos run may cut the hosted store.
	checkpoints []string
	// The variables of the shell Dana started her agents from. Nil for none.
	environment func() []string
	// Whether her agents' model is a seller's outside any TEE, whose label is none. Else it is the laptop's own.
	remote bool
}

// Dana with her desk, her phone and her list.
type userScrubListDana struct {
	*userBot7Dana
	// Her app at her desk, signed in as she is. The tool desk's own app names no network, which the list needs.
	app *sdk.Sidecar
	// The laptop's own model, nil in a remote case.
	local *userParModel
	// The desk's clock in a remote case, which the case moves by days.
	days *userParClock
	// The seller of the remote model, nil in a local case.
	seller        *directComputeWorld
	opening       *sidecar.ComputeBalance
	moneyChecked  bool
	qualification *userParQualification
	// What Dana says beside each file she has read, which only her devices and her model may hold.
	errand string
}

// Runs a redaction case in its world.
func runUserScrubList(t *testing.T, args *userScrubListArgs, run func(ctx context.Context, t testing.TB, dana *userScrubListDana)) {
	t.Helper()
	qualification := userParQualificationFor(t, args.caseId, []string{"default"}, args.checkpoints...)
	t.Cleanup(func() { qualification.report(t) })
	closing := newCaseClose(t, args.caseId, nil)
	closing.leaveOut("the case reads every entry of Dana's signed record on her phone, its body and its messages (userScrubListDana.history)",
		sidecartest.CaseCheckRecord)
	if args.remote {
		closing.leaveOut("the case holds Dana's balance to the charge of each call the seller took (userScrubListDana.checkMoney)", sidecartest.CaseCheckMoney)
	} else {
		closing.leaveOut("the laptop's own model charges nothing, and the case buys nothing", sidecartest.CaseCheckMoney)
	}
	dana := &userScrubListDana{userBot7Dana: &userBot7Dana{closing: closing}, days: newUserParClock(), qualification: qualification}
	settings := defaultUserToolWorldSettings()
	settings.Name = args.name
	settings.Timeout = caseBound(args.caseId) - 15*time.Second
	settings.ConfigureWorld = func(world *WorldSettings) {
		closing.join(world)
		if args.remote {
			// the desk's clock moves by days, so a device needs api's own time for its next proof (QD-757), and evs's for a
			// push: what the desk writes of a new day, its inventory among it, would wait those days out else
			world.T3.Sidecar.DeviceClock, world.T3.Sidecar.DateAnswers = dana.days, true
			world.T3.Sidecar.EvsClock = sidecar.RealClock{}
		}
	}
	settings.DeskMethods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod {
		return append(sidecar.RedactionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		}), sidecar.DaemonSidecarEnrollmentMethod())
	}
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		if args.remote {
			dana.seller.configureDirectDevice(name, device)
			harness := *device.Harness
			// api and the hosted vault stay on their own time when the desk's clock moves by days, and the vault refuses a
			// renewal dated ahead of it, so no claim on a run falls due before the clock is back
			harness.SessionClaimDuration, harness.SessionClaimMaxDuration = userScrubListClaim, userScrubListClaim
			harness.SessionClaimRenewAfter = userScrubListClaim / 2
			device.Harness = &harness
			// nor can api give the desk a token of that later week in place of its seven-day one, which is still good at api
			refresh := *device.TokenRefreshSettings
			refresh.RefreshWindowStart, refresh.RefreshWindowEnd = 2, 2
			device.TokenRefreshSettings = &refresh
		}
		userRedactSharing(device)
		ingest, scrub := *device.Ingest, *device.Ingest.Scrub
		// the test's own process is no shell of Dana's
		scrub.Environment = func() []string { return nil }
		if args.environment != nil {
			scrub.Environment = args.environment
		}
		ingest.Scrub = &scrub
		device.Ingest = &ingest
	}
	if args.remote {
		settings.StartCompute = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, _ *userPublicNet) {
			if err := world.Start(worldBlockComputeLedger); err != nil {
				t.Fatalf("start compute: %v", err)
			}
			dana.seller = newExtendedDirectComputeWorld(t, ctx, world, &directFixtureClock{}, userScrubListSeller())
		}
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		dana.userToolWorld = world
		dana.app = dana.openApp(ctx, t)
		if _, err := world.desk.core.AddComponent(sidecar.NewRecordComponent(world.desk.record)); err != nil {
			t.Fatalf("run the record's component on the desk: %v", err)
		}
		dana.errand = closing.currentCapture().CanaryText("Dana's errand")
		if args.remote {
			dana.joinSeller(ctx, t)
		} else {
			dana.local = newUserParModel(t, sidecar.RealClock{})
			if err := world.desk.core.SetInferLocalEngine(dana.local); err != nil {
				t.Fatal(err)
			}
			defer dana.local.explain(t)
		}
		run(ctx, t, dana)
		if args.remote && !dana.moneyChecked {
			dana.checkMoney(ctx, t)
		}
		closing.Screens().Showed(userScrubListLaptop, "the app's view of the runs", world.desk.events.shown())
		closing.finish(ctx, t)
	})
}

// Opens Dana's app at her desk: she signs in, and it finds the laptop's daemon where every app of hers looks.
func (self *userScrubListDana) openApp(ctx context.Context, t testing.TB) *sdk.Sidecar {
	t.Helper()
	runtime := ""
	for _, variable := range self.desk.cli.env {
		if directory, named := strings.CutPrefix(variable, "XDG_RUNTIME_DIR="); named {
			runtime = directory
		}
	}
	jwt := session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, "dana", false, false).Testing_Sign()
	return openUserScrubApp(ctx, t, self.space, jwt, self.desk.core, runtime, userToolDeskInstance)
}

// One model of a seller's outside any TEE, as the case's agents call it.
func userScrubListSeller() *directComputeExtension {
	return &directComputeExtension{
		balanceMicroUsd: parSellerBalance,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Models = append(parSellerModels(), &computetest.FakeInferenceModel{ModelId: directFixtureOther, ContextWindow: parSellerWindow,
				MaxOutput: parSellerOutput, InputMicroUsdPerMillion: 2_000_000, OutputMicroUsdPerMillion: 2_000_000, ZeroRetention: true})
			// a delivery's reviewer and a run's check of its result ask the same seller, each at a time of its own
			args.Respond = func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
				if strings.Contains(string(call.Body), userParReviewAsk) {
					return userScrubListTurn(userParReviewPass)
				}
				if strings.Contains(string(call.Body), userScrubListGrade) {
					return userScrubListTurn("Noted.")
				}
				return nil
			}
		},
		catalog: func(model *protocol.InferCatalogModel) {
			model.ContextWindow, model.MaxOutput, model.Tools = parSellerWindow, parSellerOutput, true
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			// each call settles as the release settles it, through the broker's own route
			args.Settlement, args.SettleAtBroker = nil, true
		},
	}
}

// One answer of the seller's.
func userScrubListTurn(text string, calls ...*computetest.ScriptedToolCall) *computetest.FakeInferenceTurn {
	turn := &computetest.FakeInferenceTurn{ToolCalls: calls, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 20}}
	if text != "" {
		turn.Deltas = []string{text}
	}
	return turn
}

// Funds Dana's network and gives her desk the signed policy, the catalog and the way to the seller.
func (self *userScrubListDana) joinSeller(ctx context.Context, t testing.TB) {
	t.Helper()
	networkId, laptop := self.network.NetworkId, self.network.Owner()
	self.seller.ledger.allowNetwork(networkId)
	self.paidLot(ctx, networkId, parSellerFunding)
	caller := self.seller.attachDirectCaller(ctx, laptop)
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatalf("give the desk the seller's models: %v", err)
	}
	self.seller.confirmDirect(ctx, caller)
	var err error
	if self.opening, err = self.client(laptop).Balance(ctx); err != nil {
		t.Fatalf("read Dana's balance: %v", err)
	}
}

// Holds Dana's balance to the seller's calls: one charge a call, nothing held, and the balance down by their sum.
func (self *userScrubListDana) checkMoney(ctx context.Context, t testing.TB) {
	t.Helper()
	self.moneyChecked = true
	laptop, calls := self.network.Owner(), self.seller.provider.Calls()
	if refusals := self.seller.provider.Refusals(); len(refusals) != 0 {
		t.Errorf("the seller refused a request: %+v", refusals[0])
	}
	if self.seller.provider.Remaining() != 0 {
		t.Errorf("%d of the seller's answers were never asked for", self.seller.provider.Remaining())
	}
	var balance *sidecar.ComputeBalance
	unread := ""
	awaitPassiveVaultT3(t, ctx, "the ledger to settle each call", func(ctx context.Context) (bool, error) {
		next, err := self.client(laptop).Balance(ctx)
		if err != nil {
			// api answers 503 while the network's verified state loads, which the request itself starts
			if unread != err.Error() {
				unread = err.Error()
				t.Logf("Dana's balance does not read yet: %s", unread)
			}
			return false, nil
		}
		balance = next
		return balance.HeldNanoUsd == 0, nil
	})
	// the world runs no job by itself: this is compute_book's pass over what settled
	for self.bookNetworks(ctx, self.network.NetworkId) != 0 {
	}
	charges, charged := self.chargesByOperation(ctx, laptop), int64(0)
	for _, charge := range charges {
		charged += charge.AmountNanoUsd
	}
	if spent := self.opening.BalanceNanoUsd - balance.BalanceNanoUsd; len(calls) == 0 || len(charges) != len(calls) || charged != spent || spent <= 0 {
		t.Errorf("the seller took %d calls, the ledger holds %d charges of %d nano-USD and Dana's balance fell by %d", len(calls), len(charges), charged, spent)
	}
}

// The next answers of whichever model the case runs on: the first answers what holds asked, the text of a prompt, and
// each other the result of the call named.
type userScrubListAnswer struct {
	// A prompt's text, or a call's id where result is set.
	asked  string
	result bool
	text   string
	calls  []*computetest.ScriptedToolCall
	// Gets the call's result, in a local case.
	read func(result string)
}

// Scripts the model's answers, in the order they are asked for.
func (self *userScrubListDana) answers(answers ...*userScrubListAnswer) {
	for _, answer := range answers {
		if self.seller != nil {
			match := answer.asked
			if answer.result {
				// a call's id stands in quotes in the request that brings its result
				match = `"` + answer.asked + `"`
			}
			turn := userScrubListTurn(answer.text, answer.calls...)
			turn.Match = match
			self.seller.provider.Script(turn)
			continue
		}
		turn := userParText(answer.text)
		if len(answer.calls) != 0 {
			turn = userParCalls(answer.text, answer.calls...)
		}
		if !answer.result {
			self.local.onText(answer.asked, turn)
			continue
		}
		self.local.onResult(answer.asked, func(result string) *computetest.ScriptedTurn {
			if answer.read != nil {
				answer.read(result)
			}
			return turn
		})
	}
}

// The text of each request the model got since the first from of them, in order, without the runs' checks of their results.
func (self *userScrubListDana) requests(t testing.TB, from int) []string {
	t.Helper()
	texts := []string{}
	if self.seller != nil {
		for _, call := range self.seller.provider.Calls() {
			texts = append(texts, string(call.Body))
		}
	} else {
		for _, call := range self.local.answered() {
			parts := []string{}
			for _, message := range call.Request.Messages {
				parts = append(parts, message.Text())
			}
			texts = append(texts, strings.Join(parts, "\n"))
		}
	}
	texts = slices.DeleteFunc(texts, func(text string) bool { return strings.Contains(text, userScrubListGrade) })
	if len(texts) <= from {
		t.Fatalf("the model got %d requests, wanted more than %d", len(texts), from)
	}
	return texts[from:]
}

// Opens an agent in the app on the case's model, and answers it with its private folder.
func (self *userScrubListDana) agent(t testing.TB, name string, tools ...string) (sidecar.HarnessAgent, string) {
	t.Helper()
	spec := map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName, "tools": tools}
	if self.seller != nil {
		spec["model"], spec["hedge"] = directFixtureModel, sidecar.HarnessHedgeOff
	}
	return self.open(t, spec)
}

// Has agent read a file Dana put in its folder, and say said. The file reaches the model as its tool gives it.
func (self *userScrubListDana) reads(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, folder, file, text, said string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(folder, file), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	asked, call := "Read "+file+" for me, for the errand "+self.errand+".", "read-"+strings.ReplaceAll(file, ".", "-")
	self.answers(&userScrubListAnswer{asked: asked, calls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, call, "read", map[string]any{"path": file})}},
		&userScrubListAnswer{asked: call, result: true, text: said})
	self.prompt(ctx, t, agent, asked, sidecar.HarnessStopEnded)
}

// A Claude Code of Dana's that a case records: the hooks and the relay ur installed, started by a process of its own. The
// test is Dana's app too, so a hook the test itself started would make the app a harness's process, and the list
// refuses those.
type userScrubListClaude struct {
	recorded *userRecordHarness
	process  *userGateHarness
}

// Starts Claude Code on what ur installed for recorded.
func openUserScrubListClaude(ctx context.Context, t testing.TB, recorded *userRecordHarness) *userScrubListClaude {
	t.Helper()
	bin := filepath.Join(recorded.cli.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	launcher := &userGatewayCli{executable: filepath.Join(bin, "ur"), home: recorded.cli.home, instance: recorded.cli.instance, env: slices.Clone(recorded.cli.env)}
	installUserGateHarnesses(t, launcher)
	return &userScrubListClaude{recorded: recorded, process: startUserGateHarness(t, ctx, launcher, "claude", "claude", "--settings", recorded.settingsPath)}
}

// A command as Claude Code starts it, in the session's project.
func (self *userScrubListClaude) inProject(command ...string) []string {
	return append([]string{"/bin/sh", "-c", `cd "$0" && exec "$@"`, self.recorded.project}, command...)
}

// Runs the hook ur installed for event, with the fields Claude Code gives it.
func (self *userScrubListClaude) reports(t testing.TB, sessionId, event string, fields map[string]any) {
	t.Helper()
	words := strings.Fields(self.recorded.config.hookCommands[event])
	if !slices.Equal(words, []string{self.recorded.cli.executable, "hook", userRecordHarnessName, "--instance", self.recorded.cli.instance}) {
		t.Fatalf("the %s hook does not name the installed executable and instance: %v", event, words)
	}
	payload := map[string]any{"session_id": sessionId, "cwd": self.recorded.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.recorded.transcriptPath(sessionId)}
	maps.Copy(payload, fields)
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	reply := self.process.call(&userGateHarnessOrder{Op: "run", Argv: self.inProject(words...), Body: string(data)})
	if reply.Status == 0 && event == "SessionStart" && userRecordSessionContext([]byte(reply.Body), fields["source"]) {
		return
	}
	if reply.Status != 0 || reply.Body != "" {
		t.Fatalf("the %s hook ended with %d and %d bytes of output", event, reply.Status, len(reply.Body))
	}
}

// The names of the tools the session has of ur's relay.
func (self *userScrubListClaude) tools(t testing.TB) []string {
	t.Helper()
	config := self.recorded.config
	reply := self.process.mcp(self.inProject(append([]string{config.relay}, config.relayArgs...)...), "", "")
	return strings.Fields(reply.Body)
}

// Has the services' capture look for each value: none of them may ever see one (check 1).
func (self *userScrubListDana) forbid(values map[string]string) {
	for name, value := range values {
		self.closing.currentCapture().Forbid(name, []byte(value))
	}
}

// The list as Dana's app at the desk shows it, which may name no value in any form.
func (self *userScrubListDana) list(t testing.TB, values map[string]string) *sidecar.RedactionListView {
	t.Helper()
	raw, err := self.app.Redactions().List()
	if err != nil {
		t.Fatalf("read the redaction list in the app: %v", err)
	}
	userScrubListHoldsNone(t, "the app's redaction list", raw, values)
	view := &sidecar.RedactionListView{}
	if err := json.Unmarshal([]byte(raw), view); err != nil {
		t.Fatal(err)
	}
	return view
}

// Dana's apps, by the device each is on.
func (self *userScrubListDana) apps() map[string]*sdk.Sidecar {
	return map[string]*sdk.Sidecar{userScrubListLaptop: self.app, userScrubListPhone: self.phone.app}
}

// Waits until both devices say that the redaction of entryId is done, from placeCount places.
func (self *userScrubListDana) redacted(ctx context.Context, t testing.TB, entryId string, placeCount int) {
	t.Helper()
	done := fmt.Sprintf("Redacted from %d places on 2 devices", placeCount)
	for name, app := range self.apps() {
		if progress := awaitUserRedactProgress(ctx, t, app, name, entryId, func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != done {
			t.Errorf("the %s says %q, want %q", name, progress.Text(), done)
		}
		if listed, _ := userRedactList(t, app); listed.HistoryRewritePending || listed.DeviceOnly {
			t.Errorf("the %s still has earlier history to rewrite: %t, or keeps the list to itself: %t", name, listed.HistoryRewritePending, listed.DeviceOnly)
		}
	}
}

// Dana hides each value entries lists that she has not answered for, in her app at her desk, and waits until both her
// devices say that it left what was sealed before: at least one place of each.
func (self *userScrubListDana) hides(ctx context.Context, t testing.TB, entries []*sidecar.RedactionEntry) {
	t.Helper()
	answers := map[string]string{}
	for _, entry := range entries {
		if entry.State == sidecar.RedactionStateAsked {
			answers[entry.Id] = sidecar.RedactionAnswerRedact
		}
	}
	if decided := self.decides(t, self.app, answers); len(answers) == 0 || len(decided.EntryIds) != len(answers) || !decided.HistoryRewritePending {
		t.Fatalf("Dana's Redact for %d values answered %+v", len(answers), decided)
	}
	self.answered(ctx, t)
	for entryId := range answers {
		for name, app := range self.apps() {
			progress := awaitUserRedactProgress(ctx, t, app, name, entryId, func(progress *sidecar.RedactionProgress) bool { return progress.Done })
			if progress.PlaceCount == 0 || progress.LeftCount != 0 || progress.DeviceCount != 2 {
				t.Errorf("the %s says %q of the redaction of %s", name, progress.Text(), entryId[:8])
			}
		}
	}
}

// Dana's answers in one of her apps, by the entry each is about.
func (self *userScrubListDana) decides(t testing.TB, app *sdk.Sidecar, answers map[string]string) *sidecar.RedactionDecided {
	t.Helper()
	decisions := []*sidecar.RedactionDecision{}
	for entryId, answer := range answers {
		decisions = append(decisions, &sidecar.RedactionDecision{EntryId: entryId, Answer: answer})
	}
	encoded, err := json.Marshal(decisions)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.Redactions().Decide(string(encoded))
	if err != nil {
		t.Fatalf("answer the question in the app: %v", err)
	}
	decided := &sidecar.RedactionDecided{}
	if err := json.Unmarshal([]byte(raw), decided); err != nil {
		t.Fatal(err)
	}
	return decided
}

// What Dana reads at her terminal of the list, which may name no value either.
func (self *userScrubListDana) terminal(ctx context.Context, t testing.TB, values map[string]string) string {
	t.Helper()
	ended := self.desk.cli.converse(ctx, nil, "redactions")
	if ended.err != nil {
		t.Fatalf("ur redactions: %v\n%s", ended.err, ended.output)
	}
	userScrubListHoldsNone(t, "ur redactions", ended.output, values)
	return strings.ReplaceAll(ended.output, "\r\n", "\n")
}

// The review one of Dana's apps shows, and its rows about redactions, by the group each stands in.
func userScrubListReview(app *sdk.Sidecar) (*sidecar.ThreadReview, map[string][]*sidecar.ThreadReviewRow, error) {
	raw, err := app.Threads().List()
	if err != nil {
		return nil, nil, err
	}
	review := &sidecar.ThreadReview{}
	if err := json.Unmarshal([]byte(raw), review); err != nil {
		return nil, nil, err
	}
	rows := map[string][]*sidecar.ThreadReviewRow{}
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if row.What == "redacted" {
				rows[group.Name] = append(rows[group.Name], row)
			}
		}
	}
	return review, rows, nil
}

// Sends all that the desk recorded to its store.
func (self *userScrubListDana) publish(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatalf("publish the desk's record: %v", err)
	}
}

// Waits until both of Dana's devices list one open redaction question, titled title, and no work, while the desk sends
// what it records, and answers its row.
func (self *userScrubListDana) asked(ctx context.Context, t testing.TB, title string) *sidecar.ThreadReviewRow {
	t.Helper()
	return self.listsQuestion(ctx, t, title, self.desk.record.Flush)
}

// The same for a question both devices were told of, on a desk whose clock is days ahead of the store's, which takes
// nothing from it then.
func (self *userScrubListDana) stillAsked(ctx context.Context, t testing.TB, title string) *sidecar.ThreadReviewRow {
	t.Helper()
	return self.listsQuestion(ctx, t, title, func(context.Context) error { return nil })
}

// The wait of asked and stillAsked, which calls publish before each look.
func (self *userScrubListDana) listsQuestion(ctx context.Context, t testing.TB, title string, publish func(ctx context.Context) error) *sidecar.ThreadReviewRow {
	t.Helper()
	var shown *sidecar.ThreadReviewRow
	for _, device := range []struct {
		name string
		app  *sdk.Sidecar
	}{{name: userScrubListLaptop, app: self.app}, {name: userScrubListPhone, app: self.phone.app}} {
		last := ""
		var row *sidecar.ThreadReviewRow
		func() {
			defer func() {
				if row == nil {
					t.Logf("the %s's review ended as %s", device.name, last)
				}
			}()
			awaitPassiveVaultT3(t, ctx, "the question on the "+device.name, func(ctx context.Context) (bool, error) {
				if err := publish(ctx); err != nil {
					last = "not sent: " + err.Error()
					return false, err
				}
				review, rows, err := userScrubListReview(device.app)
				if err != nil {
					last = err.Error()
					return false, nil
				}
				last = fmt.Sprintf("%d questions, %d work, %v", review.Questions, review.Work, rows)
				waiting := rows[userScrubListWaiting]
				if review.Questions != 1 || review.Work != 0 || len(waiting) != 1 || waiting[0].Title != title {
					return false, nil
				}
				row = waiting[0]
				return true, nil
			})
		}()
		self.closing.Screens().Showed(device.name, "the review", row.Title)
		self.closing.Screens().Says(device.name, "the review", title)
		shown = row
	}
	return shown
}

// How many things the app says agent's run needs Dana for: none where it shows no activity.
func (self *userScrubListDana) needsYou(t testing.TB, agent sidecar.HarnessAgent) int {
	t.Helper()
	listed, err := self.desk.view.Agents()
	if err != nil {
		t.Fatalf("list the agents in the app: %v", err)
	}
	var rows []struct {
		Agent       string                      `json:"agent"`
		RunActivity *sidecar.HarnessRunActivity `json:"run_activity"`
	}
	if err := json.Unmarshal([]byte(listed), &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Agent != agent.Id().String() {
			continue
		}
		if row.RunActivity == nil || row.RunActivity.Activity == nil {
			return 0
		}
		return row.RunActivity.Activity.NeedsYou
	}
	t.Fatalf("the app does not list %s", agent.Name())
	return 0
}

// Has agent do as text asks, and says yes to the preference it proposes at its end, as the question shows it.
func (self *userScrubListDana) promptRemembering(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, text string) string {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, agent.Name()+" to be idle", func(context.Context) (bool, error) { return !agent.Running(), nil })
	from, id := self.desk.events.count(), agent.Id().String()
	if err := self.desk.view.Prompt(id, text); err != nil {
		t.Fatalf("prompt %s: %v", agent.Name(), err)
	}
	next := from
	asked := self.desk.events.await(ctx, t, "the question about the preference", &next, func(event *sidecar.HarnessEvent) bool {
		return event.Agent == id && event.Type == sidecar.HarnessEventUiRequest
	}).UiRequest()
	if asked == nil || asked.Method != sidecar.HarnessUiConfirm {
		t.Fatalf("%s asked %+v", agent.Name(), asked)
	}
	if err := self.desk.view.RespondUi(asked.Id, `{"confirmed":true}`); err != nil {
		t.Fatalf("say yes to the preference: %v", err)
	}
	self.settled(ctx, t, agent, from, sidecar.HarnessStopEnded)
	return asked.Title + "\n" + asked.Message
}

// Waits until neither device lists an open redaction question.
func (self *userScrubListDana) answered(ctx context.Context, t testing.TB) {
	t.Helper()
	for name, app := range self.apps() {
		awaitPassiveVaultT3(t, ctx, "no question left on the "+name, func(ctx context.Context) (bool, error) {
			if err := flushCaseRecord(ctx, self.desk.record); err != nil {
				return false, err
			}
			review, rows, err := userScrubListReview(app)
			return err == nil && review.Questions == 0 && len(rows[userScrubListWaiting]) == 0, nil
		})
	}
}

// All Dana's phone opens of her record once it holds what run answered last: every entry's body, and the messages of
// each run in runs.
func (self *userScrubListDana) history(ctx context.Context, t testing.TB, answer string, runs ...sidecar.Id) []*sidecartest.PrivacyItem {
	t.Helper()
	self.publish(ctx, t)
	items := []*sidecartest.PrivacyItem{}
	for index, runId := range runs {
		var entries []*userToolEntry
		awaitPassiveVaultT3(t, ctx, "the phone to read the run", func(step context.Context) (bool, error) {
			var err error
			entries, err = readUserToolSession(step, self.phoneRecord.SessionReader(), self.vaultId, runId)
			return 0 < len(entries) && (index != len(runs)-1 || slices.ContainsFunc(entries, func(entry *userToolEntry) bool {
				return entry.message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(entry.message.Text(), answer)
			})), err
		})
		for at, entry := range entries {
			body, err := json.Marshal(entry.message)
			if err != nil {
				t.Fatal(err)
			}
			items = append(items, &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: fmt.Sprintf("message %d of run %s", at, runId),
				Body: append(body, "\n"+entry.message.Text()...)})
		}
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read Dana's record on her phone: %v", err)
	}
	for _, entry := range reader.Entries(self.vaultId) {
		if entry.BodyInvalid {
			t.Errorf("entry %s of kind %d does not open on the phone", entry.EntryId, entry.Kind())
		}
		items = append(items, &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: fmt.Sprintf("entry %s of kind %d", entry.EntryId, entry.Kind()),
			Body: entry.Body})
	}
	return items
}

// What Dana's phone opens of a recorded session's run, by kind, once it holds an entry of each kind.
func (self *userScrubListDana) recorded(ctx context.Context, t testing.TB, runId sidecar.Id, kinds ...sidecar.RecordKind) map[sidecar.RecordKind]string {
	t.Helper()
	self.publish(ctx, t)
	texts := map[sidecar.RecordKind]string{}
	reader := self.phoneRecord.Reader()
	awaitPassiveVaultT3(t, ctx, "the phone to read the recorded session", func(step context.Context) (bool, error) {
		if err := reader.Sync(step, self.vaultId); err != nil {
			return false, err
		}
		clear(texts)
		rows, _ := reader.EntriesOfKinds(self.vaultId, 0, kinds...)
		for _, row := range rows {
			if !bytes.Equal(row.Header.Header.GetRunId(), runId.Bytes()) {
				continue
			}
			body := row.BodyBytes()
			if len(body) == 0 {
				return false, nil
			}
			texts[row.Kind()] += string(body)
		}
		return len(texts) == len(kinds), nil
	})
	return texts
}

// What the desk's app has shown since the event from, a line an event.
func (self *userScrubListDana) shownSince(from int) []string {
	events := self.desk.events
	events.stateLock.Lock()
	defer events.stateLock.Unlock()
	return slices.Clone(events.lines[from:])
}

// Each value joins the list once, however often it is met again (check 3): want names it by its rule and the run that
// met it first, or no run for one Dana gave herself.
func (self *userScrubListDana) listedOnce(t testing.TB, values map[string]string, want ...string) {
	t.Helper()
	const effect = "a value on the redaction list"
	for _, key := range want {
		self.closing.Effects().Did(effect, key)
	}
	self.closing.Effects().Read(effect, func(context.Context) ([]string, error) {
		view, keys := self.list(t, values), []string{}
		for _, entry := range view.Entries {
			run := "no run"
			if entry.FirstSeenRunId != nil {
				run = view.RunName(*entry.FirstSeenRunId)
			}
			keys = append(keys, entry.Rule+" in "+run)
		}
		return keys, nil
	})
}

// Makes a repo in the app that Dana shares with her devices, and answers its id once their keys are ready.
func (self *userScrubListDana) sharedRepo(ctx context.Context, t testing.TB, name string) *sdk.Id {
	t.Helper()
	repoId := userStoreCreateRepo(ctx, t, self.network, self.phone.app.GetEvs(), name)
	userStoreCatchUp(ctx, t, self.phone)
	awaitWorldRepoKeys(t, ctx, self.World, self.network, userDayRepoId(t, repoId))
	return repoId
}

// The call that writes a new file of a shared repo.
func userScrubListWrite(t testing.TB, id string, repoId *sdk.Id, path, content string) *computetest.ScriptedToolCall {
	t.Helper()
	return userToolScriptedCall(t, id, sidecar.HarnessToolEvsWrite, map[string]any{"repo": userDayRepoId(t, repoId).String(), "path": path,
		"content": content, "base_version": 0})
}

// The run at index of a case that has many.
func userScrubListRun(index int) string { return fmt.Sprintf("push-%d", index+1) }

// A run of Dana's as she exports it at her desk.
func (self *userScrubListDana) export(ctx context.Context, t testing.TB, runId sidecar.Id) string {
	t.Helper()
	exported, err := self.desk.record.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: runId, Confirmed: true})
	if err != nil {
		t.Fatalf("export run %s: %v", runId, err)
	}
	return string(bytes.Join(exported.Lines, []byte("\n")))
}

// ur run by a process of a harness on Dana's desk, which neither reads her list nor answers for her.
func (self *userScrubListDana) harnessRefused(ctx context.Context, t testing.TB, answers []userHumanPrompt, args ...string) {
	t.Helper()
	runs := self.desk.model.runs
	runId := newUserSafeRun(ctx, t, runs)
	shell := self.desk.cli.command(ctx, "/bin/sh", append([]string{"-c", `echo ready; read go; "$0" "$@"; echo "ur ended $?"`, self.desk.cli.executable}, args...)...)
	output, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err != nil {
			t.Fatalf("read the harness's process: %v", err)
		}
		if err := runs.SetProcess(ctx, runId, process.Identity); err != nil {
			t.Fatalf("record the harness's process: %v", err)
		}
	}, append([]userHumanPrompt{{prompt: "ready", answer: "go"}}, answers...)...)
	if err != nil || userPersonOnlyRefusals(output) != 1 || strings.Contains(output, "ur ended 0") {
		t.Errorf("ur %s in a harness answered %v: %s", strings.Join(args, " "), err, output)
	}
}

// Where items hold a value, in any form the privacy scan knows.
func userScrubListFound(items []*sidecartest.PrivacyItem, values map[string]string) []string {
	capture := sidecartest.NewPrivacyCapture()
	for name, value := range values {
		capture.Forbid(name, []byte(value))
	}
	found := []string{}
	for _, finding := range capture.ScanItems(items).Findings {
		found = append(found, finding.String())
	}
	return found
}

// Fails where text holds a value in any form.
func userScrubListHoldsNone(t testing.TB, what, text string, values map[string]string) {
	t.Helper()
	for _, found := range userScrubListFound([]*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: what, Body: []byte(text)}}, values) {
		t.Errorf("a value shows: %s", found)
	}
}

// Whether any of items holds text as written.
func userScrubListItemsHold(items []*sidecartest.PrivacyItem, text string) bool {
	return slices.ContainsFunc(items, func(item *sidecartest.PrivacyItem) bool { return strings.Contains(string(item.Body), text) })
}

// The marker that stands for an entry's value.
func userScrubListMarker(entry *sidecar.RedactionEntry) string {
	return fmt.Sprintf("[REDACTED:%s:%s]", entry.Rule, entry.Id[:8])
}

// The list's entries by the rule that found each, which every fixture here has one value for.
func userScrubListByRule(t testing.TB, view *sidecar.RedactionListView) map[string]*sidecar.RedactionEntry {
	t.Helper()
	entries := map[string]*sidecar.RedactionEntry{}
	for _, entry := range view.Entries {
		if entries[entry.Rule] != nil {
			t.Fatalf("the list holds two values of %s", entry.Rule)
		}
		entries[entry.Rule] = entry
	}
	return entries
}

// The list's questions still open.
func userScrubListOpen(view *sidecar.RedactionListView) []*sidecar.RedactionAsk {
	open := []*sidecar.RedactionAsk{}
	for _, ask := range view.Asks {
		if ask.Open() {
			open = append(open, ask)
		}
	}
	return open
}

// A synthetic value: count characters of alphabet that label alone decides, so a failed run repeats exactly, and no
// source file holds one.
func userScrubListText(label, alphabet string, count int) string {
	text := []byte{}
	for index := 0; len(text) < count; index++ {
		for _, value := range sha256.Sum256(fmt.Appendf(nil, "%s %d", label, index)) {
			text = append(text, alphabet[int(value)%len(alphabet)])
		}
	}
	return string(text[:count])
}

// A synthetic GitHub token.
func userScrubListToken(label string) string {
	return "ghp_" + userScrubListText(label, userScrubListLetters, 36)
}

// A synthetic PEM block of kind, and the first line of its body, by which it is looked for.
func userScrubListPem(kind string, lineCount int) (block, body string) {
	lines := []string{"-----BEGIN " + kind + "-----"}
	for index := range lineCount {
		lines = append(lines, userScrubListText(fmt.Sprintf("%s %d", kind, index), userScrubListBase64, 64))
	}
	return strings.Join(append(lines, "-----END "+kind+"-----"), "\n"), lines[1]
}

// SCRUB-1's file: one value of each kind of credential, one inside a longer base64 string and one percent-encoded,
// beside what only looks like one.
type userScrubListFixture struct {
	text string
	// Each value by the rule that finds it.
	values map[string]string
	// What no rule may take.
	controls map[string]string
}

// One made-up secret of each kind the list knows.
func newUserScrubListFixture() *userScrubListFixture {
	values := map[string]string{
		"github-pat":           userScrubListToken("fixture token"),
		"aws-access-token":     "AKIA" + userScrubListText("fixture id", userScrubListBase32, 16),
		"aws-secret-key":       userScrubListText("fixture half", userScrubListLetters, 40),
		"jwt":                  userScrubListJwt("fixture jwt"),
		"url-credential":       userScrubListText("fixture url", userScrubListLetters, 24),
		"signed-url":           userScrubListText("fixture signature", userScrubListHex, 64),
		"cookie":               userScrubListText("fixture cookie", userScrubListLetters, 32),
		"authorization-header": userScrubListText("fixture bearer", userScrubListLetters, 48),
		"high-entropy":         userScrubListText("fixture assignment", userScrubListLetters, 48),
	}
	certificate, body := userScrubListPem("CERTIFICATE", 3)
	controls := map[string]string{
		"a commit ID":               userScrubListText("fixture commit", userScrubListHex, 40),
		"a UUID":                    "3f2b8c1e-7a4d-4e6b-9c0f-5d1a2b3c4d5e",
		"AWS's own example key":     "AKIAIOSFODNN7EXAMPLE",
		"a placeholder":             "${API_KEY}",
		"a certificate's body line": body,
	}
	blob := base64.StdEncoding.EncodeToString([]byte("user=dana;mail=" + values["github-pat"] + ";scope=repo"))
	dsn := url.QueryEscape("postgres://app:" + values["url-credential"] + "@db.orbit.example/orders")
	return &userScrubListFixture{values: values, controls: controls, text: strings.Join([]string{
		"# orbit deploy notes",
		"archive " + blob,
		"aws profile orbit",
		"id " + values["aws-access-token"],
		"region us-west-2",
		"output json",
		values["aws-secret-key"],
		"",
		"session " + values["jwt"],
		"dsn " + dsn,
		"report https://files.orbit.example/report.csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Expires=300&X-Amz-Signature=" + values["signed-url"],
		"Cookie: orbit_session=" + values["cookie"] + "; theme=dark",
		"12:00:04 error: GET /v1/orders answered 401 with Authorization: Bearer " + values["authorization-header"],
		`build_secret = "` + values["high-entropy"] + `"`,
		"",
		"commit " + controls["a commit ID"],
		"trace " + controls["a UUID"],
		"docs " + controls["AWS's own example key"],
		"api_key = " + controls["a placeholder"],
		"",
		certificate,
		"",
	}, "\n")}
}

// A synthetic JWT: a real header, then a claim set and a signature that say nothing.
func userScrubListJwt(label string) string {
	encode := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	return encode(`{"alg":"HS256","typ":"JWT"}`) + "." + encode(`{"sub":"dana","iat":1700000000,"jti":"`+userScrubListText(label, userScrubListLower, 12)+`"}`) +
		"." + userScrubListText(label+" signature", userScrubListLetters, 43)
}
