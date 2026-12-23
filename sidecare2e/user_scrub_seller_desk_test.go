//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk of the SCRUB cases a person redacts at: Dana's desk of the SAFE family (user_safe_desk_test.go), with what she
// redacts with beside it, in the app and in ur. A case about where a value goes also has a seller, whose model with no TEE
// her agents run on over the real broker and the direct route. The seller keeps each request's bytes, so what a model was
// sent is what it holds. A case that tells a model with no TEE from one in a TEE has that provider's model too.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The seller's model as the seller lists it, and as an agent is started on it.
	scrubSellerPart  = "scrub-model"
	scrubSellerModel = "engy-" + scrubSellerPart + "-off"
	// What Dana's network pays its calls from.
	scrubSellerFunding = 20_000_000_000
)

// A marker as a model reads it, its kind and its 8 hex apart.
var scrubMarkerPattern = regexp.MustCompile(`\[REDACTED:([a-z0-9-]+):([0-9a-f]{8})\]`)

// See the file comment.
type scrubDesk struct {
	*safeDesk
	// nil at a desk whose agents run on the laptop's own model alone
	seller *cache21DeskSeller
	// a provider's model in a TEE at label AP, userPolicyTee; nil at a desk without one
	attested *computetest.ScriptedModel
	// where each of Dana's computers keeps its agents' workspaces
	workspaces map[*sidecart3.T3Device]string
	// the network's balance before its first call
	openingNanoUsd int64
}

// Why the shared close of a scrub desk's case leaves the privacy scan out.
const scrubCloseWatched = "the case scans the desk's traffic, stores and logs for what Dana redacts itself (watchSafePrivacy)"

// Runs a test at a desk of its own, whose agents run on the laptop's own model.
func withScrubDesk(t *testing.T, caseId, name string, run func(t testing.TB, ctx context.Context, desk *scrubDesk)) {
	t.Helper()
	runScrubDesk(t, &scrubDesk{}, &safeDeskArgs{Case: caseId, Privacy: scrubCloseWatched, Name: name}, run)
}

// Runs a test at a desk of its own with a seller, and with a provider's model in a TEE where attested says so.
func withScrubSellerDesk(t *testing.T, caseId, name string, attested bool, run func(t testing.TB, ctx context.Context, desk *scrubDesk)) {
	t.Helper()
	settings := DefaultSafeDeskSettings()
	// a seller's call takes its hold and its settlement over the services beside the answer
	settings.StepTimeout = 6 * time.Minute
	scrub := &scrubDesk{}
	if attested {
		model, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		scrub.attested = model
	}
	runScrubDesk(t, scrub, &safeDeskArgs{
		Case: caseId, Privacy: scrubCloseWatched, Money: "the case holds each of the seller's calls to its charge and the network's balance (checkCharges)",
		Name: name, Settings: settings,
		World: func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") },
		Device: func(name string, settings *sidecar.SidecarSettings) {
			scrub.seller.configureDirectDevice(name, settings)
		},
		Routed: func(ctx context.Context, t testing.TB, desk *safeDesk) {
			scrub.safeDesk = desk
			scrub.routeSeller(ctx, t)
		},
		Opened: scrub.openSeller,
	}, run)
}

// Runs a test at scrub, made with args and with what a person redacts with.
func runScrubDesk(t *testing.T, scrub *scrubDesk, args *safeDeskArgs, run func(t testing.TB, ctx context.Context, desk *scrubDesk)) {
	t.Helper()
	args.Methods = scrubDaemonMethods
	device := args.Device
	args.Device = func(name string, settings *sidecar.SidecarSettings) {
		userRedactSharing(settings)
		if device != nil {
			device(name, settings)
		}
	}
	withSafeDesk(t, args, func(t testing.TB, ctx context.Context, desk *safeDesk) {
		scrub.safeDesk, scrub.workspaces = desk, map[*sidecart3.T3Device]string{}
		for _, computer := range []*sidecart3.T3Device{desk.laptop, desk.spare} {
			harness, err := computer.Sidecar().Harness()
			if err != nil {
				t.Fatal(err)
			}
			scrub.workspaces[computer] = t.TempDir()
			harness.SetHost(userBotFileWorkspace(scrub.workspaces[computer]))
		}
		run(t, ctx, scrub)
	})
}

// What ur redact, ur redactions and the app's redactions call, with a harness's own process told apart as ur daemon
// does (cli's urSupportUnderHarness).
func scrubDaemonMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return sidecar.RedactionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Hello == nil || call.Hello.PeerPid <= 0 || running.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	})
}

// Starts the broker and the seller on the desk's world.
func (self *scrubDesk) openSeller(ctx context.Context, t testing.TB, world *World) {
	t.Helper()
	clock := &directFixtureClock{}
	self.seller = &cache21DeskSeller{
		models: []*cache21DeskModel{{part: scrubSellerPart, api: sidecar.InferApiChatCompletions, efforts: []string{"off"},
			inputPrice: 100_000, readPrice: 10_000, outputPrice: 100_000}},
		script: &cache21DeskScript{t: t}, settles: &cacheStackSettles{count: sidecar.NewMonitorValue(0)},
	}
	extension := self.seller.extend(t, clock)
	if caller := extension.caller; self.attested != nil {
		extension.caller = func(args *sidecar.EnrolledDirectInferTestArgs) {
			caller(args)
			args.TeePath = &userHumanProviderPath{model: self.attested}
		}
	}
	self.seller.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, attachComputeLedgerWorld(t, world), clock, extension)
	if self.attested != nil {
		installBotHiringTee(t, ctx, self.seller.directComputeWorld)
		self.widenAttested(ctx, t)
	}
}

// Lists the attested model with tools and a window that holds every tool of an agent the app starts.
func (self *scrubDesk) widenAttested(ctx context.Context, t testing.TB) {
	t.Helper()
	db, err := self.seller.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.seller.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the broker's catalog: %v", err)
	}
	version := versions[0]
	index := slices.IndexFunc(version.Answer.Models, func(model *protocol.InferCatalogModel) bool { return model.Provider == userTeeProvider })
	if index < 0 {
		t.Fatal("the catalog does not list the attested model")
	}
	version.Answer.Models[index].ContextWindow, version.Answer.Models[index].MaxOutput = cache21DeskSellerWindow, cache21DeskSellerMaxOutput
	version.Answer.Models[index].Tools = true
	version.Version++
	version.PublishedTime = self.seller.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := self.seller.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.seller.awaitBroker(ctx)
}

// Pays for the network's calls and routes both computers' agents to the seller, whose terms Dana accepts.
func (self *scrubDesk) routeSeller(ctx context.Context, t testing.TB) {
	t.Helper()
	self.seller.awaitApiProjection(ctx, self.spare)
	self.seller.paidLot(ctx, self.network.NetworkId, scrubSellerFunding)
	self.seller.ledger.allowNetwork(self.network.NetworkId)
	for _, computer := range []*sidecart3.T3Device{self.laptop, self.spare} {
		caller := self.seller.attachDirectCaller(ctx, computer)
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatalf("route Dana's computer to the seller: %v", err)
		}
		if err := caller.acknowledge(ctx); err != nil {
			t.Fatalf("accept the seller's terms: %v", err)
		}
	}
	balance, err := self.seller.client(self.laptop).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	self.openingNanoUsd = balance.BalanceNanoUsd
}

// An agent of Dana's with a workspace the test can put a repository into, as Dana does before she asks it anything.
type scrubAgent struct {
	*safeDeskAgent
	desk      *scrubDesk
	workspace string
}

// Runs the record's component on both of Dana's computers, as ur's daemon does: it shares her redaction list among her
// devices and rewrites the history behind a redaction.
func (self *scrubDesk) shareList(t testing.TB) {
	t.Helper()
	for computer, record := range map[*sidecart3.T3Device]*sidecar.SidecarRecord{self.laptop: self.laptopRecord, self.spare: self.spareRecord} {
		if _, err := computer.Sidecar().AddComponent(sidecar.NewRecordComponent(record)); err != nil {
			t.Fatalf("run the record's component: %v", err)
		}
	}
}

// Waits until both of Dana's computers have the redaction of entryId and hold no history without it. Her phone keeps no
// record of its own here, and may be waited for.
func (self *scrubDesk) awaitRewritten(ctx context.Context, t testing.TB, entryId string) {
	t.Helper()
	computers := []sidecar.Id{self.laptop.Sidecar().Identity().SidecarId, self.spare.Sidecar().Identity().SidecarId}
	awaitUserRedactProgress(ctx, t, self.desktop, "both computers", entryId, func(progress *sidecar.RedactionProgress) bool {
		return progress.LeftCount == 0 && (progress.Done || len(progress.WaitingFor) != 0 && !slices.ContainsFunc(progress.WaitingFor, func(holder sidecar.RedactionHolder) bool {
			return slices.Contains(computers, holder.SidecarId)
		}))
	})
}

// Starts an agent on model from the desktop app.
func (self *scrubDesk) start(t testing.TB, name, model string) *scrubAgent {
	t.Helper()
	before := scrubFolders(t, self.workspaces[self.laptop])
	agent := self.agentOn(t, name, model)
	return &scrubAgent{safeDeskAgent: agent, desk: self, workspace: scrubNewFolder(t, self.workspaces[self.laptop], before)}
}

// The folders in directory.
func scrubFolders(t testing.TB, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// The one folder of directory that was not among before.
func scrubNewFolder(t testing.TB, directory string, before []string) string {
	t.Helper()
	added := slices.DeleteFunc(scrubFolders(t, directory), func(name string) bool { return slices.Contains(before, name) })
	if len(added) != 1 {
		t.Fatalf("starting an agent made %d workspaces, not one", len(added))
	}
	return filepath.Join(directory, added[0])
}

// Dana puts a file into the workspace, at its path there.
func (self *scrubAgent) write(t testing.TB, path, text string) {
	t.Helper()
	file := filepath.Join(self.workspace, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Sends Dana's prompt for the seller's model to answer with answers, and answers what each tool call came back with once
// the agent settled. Every answer is taken: one left over says that a request was never made.
func (self *scrubAgent) ask(ctx context.Context, t testing.TB, text string, answers ...*cache21DeskAnswer) map[string]*safeDeskResult {
	t.Helper()
	self.desk.seller.script.add(answers...)
	results := self.work(ctx, t, text)
	self.took(t)
	return results
}

// Holds that the seller's model was asked for every answer it was given.
func (self *scrubAgent) took(t testing.TB) {
	t.Helper()
	if remaining := self.desk.seller.script.remaining(); remaining != 0 {
		self.desk.explain(t)
		t.Fatalf("the agent settled with %d answers of its model unused; its last events:\n%s", remaining, self.safeDeskAgent.desk.events.tail(8))
	}
}

// Dana reads the request on her phone, approves it there, and the agent says what became of its call. Answers the
// request as her phone read it.
func (self *scrubAgent) approve(ctx context.Context, t testing.TB, callId, say string) *sidecar.StoredApprovalRequest {
	t.Helper()
	desk, wait := self.desk, self.waits[callId]
	request := desk.request(ctx, t, wait, self.harness.Run().Tainted())
	desk.seller.script.add(scrubSay("Your call "+callId, say))
	approveUserRecordAction(ctx, t, desk.phone.app.GetApprovals(), desk.phoneRecord, desk.laptopRecord, desk.gate, wait.ApprovalId,
		sdk.SidecarDecisionApprove, desk.phone.app.Core().Identity().SidecarId, request)
	self.settled(ctx, t)
	self.took(t)
	if self.outcomes[callId] != sidecar.HarnessParkedRan {
		t.Fatalf("the call %s ended %q after Dana approved it", callId, self.outcomes[callId])
	}
	return request
}

// The seller's answer to a request that asks last: one tool call.
func scrubCall(t testing.TB, last, id, tool string, arguments any) *cache21DeskAnswer {
	t.Helper()
	return &cache21DeskAnswer{part: scrubSellerPart, last: last, calls: []*computetest.ScriptedToolCall{cache21DeskCall(t, id, tool, arguments)}}
}

// The seller's answer to a request that asks last: text alone, which ends the turn.
func scrubSay(last, text string) *cache21DeskAnswer {
	return &cache21DeskAnswer{part: scrubSellerPart, last: last, text: text}
}

// The text that passes the Harness's grade of a result (dueGrading), which an agent's own model is asked for once it
// answered a prompt that names a file it read: each criterion met, with a quote of the result, or of the file where facts
// are graded.
func scrubGradeText(t testing.TB, result, source string) string {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		quote := result
		if category == "faithfulness" {
			quote = source
		}
		rows = append(rows, map[string]any{"category": category, "criterion": "It does what Dana asked", "met": true, "evidence": quote})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The seller's model grades a result so.
func scrubGrade(t testing.TB, result, source string) *cache21DeskAnswer {
	t.Helper()
	return scrubSay(dueGrading, scrubGradeText(t, result, source))
}

// A scripted model grades a result so.
func scrubGradeTurn(t testing.TB, result, source string) *computetest.ScriptedTurn {
	t.Helper()
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: dueGrading}, Text: []string{scrubGradeText(t, result, source)}}
}

// The marker as an app draws it: by the list's own name for a value Dana redacted by hand, where a model reads the name of
// the rule that finds it. Both hold the same entry's id.
func scrubDrawn(t testing.TB, marker string) string {
	t.Helper()
	parts := strings.Split(marker, ":")
	if len(parts) != 3 {
		t.Fatalf("the marker is %q", marker)
	}
	return parts[0] + ":redact:" + parts[2]
}

// Dana redacts value in app, and answers what she is told of it and its marker on that computer. The list names the
// value as what she redacted, and its marker names rule where a rule finds the value, as a model needs to use it.
func scrubRedact(t testing.TB, app *sdk.Sidecar, value, rule string) (*sidecar.RedactionDecided, string) {
	t.Helper()
	encoded, err := app.Redactions().Redact([]byte(value))
	if err != nil {
		t.Fatalf("redact in the app: %v", err)
	}
	decided := &sidecar.RedactionDecided{}
	if err := json.Unmarshal([]byte(encoded), decided); err != nil || len(decided.EntryIds) != 1 {
		t.Fatalf("the app's answer to a redaction: %v\n%s", err, encoded)
	}
	entry := scrubEntry(t, scrubList(t, app), decided.EntryIds[0])
	if entry.Rule != "redact" || entry.State != sidecar.RedactionStateRedact || entry.DecidedBy != sidecar.RedactionDeciderYou {
		t.Fatalf("what Dana redacted is listed as %+v", entry)
	}
	return decided, "[REDACTED:" + rule + ":" + entry.Id[:8] + "]"
}

// Settings, Privacy, Redacted, as app shows it.
func scrubList(t testing.TB, app *sdk.Sidecar) *sidecar.RedactionListView {
	t.Helper()
	encoded, err := app.Redactions().List()
	if err != nil {
		t.Fatalf("the app's redactions: %v", err)
	}
	list := &sidecar.RedactionListView{}
	if err := json.Unmarshal([]byte(encoded), list); err != nil {
		t.Fatalf("the app's redactions: %v\n%s", err, encoded)
	}
	return list
}

// The list's entry of id.
func scrubEntry(t testing.TB, list *sidecar.RedactionListView, id string) *sidecar.RedactionEntry {
	t.Helper()
	index := slices.IndexFunc(list.Entries, func(entry *sidecar.RedactionEntry) bool { return entry.Id == id })
	if index < 0 {
		t.Fatalf("the app lists no entry %s among %d", id, len(list.Entries))
	}
	return list.Entries[index]
}

// The bodies the seller was sent, from the call at index from on.
func (self *scrubDesk) sent(from int) [][]byte {
	bodies := [][]byte{}
	for _, call := range self.seller.provider.Calls()[from:] {
		bodies = append(bodies, call.Body)
	}
	return bodies
}

// Every call to the seller settled once: what the apps showed is what the ledger took, with nothing left held.
func (self *scrubDesk) checkCharges(ctx context.Context, t testing.TB, events ...*safeDeskEvents) {
	t.Helper()
	calls := self.seller.provider.Calls()
	self.seller.settles.await(t, ctx, len(calls))
	self.seller.book(ctx, self.network.NetworkId, len(calls))
	shown := int64(0)
	for _, stream := range events {
		lines, _, _, dropped := stream.since(0)
		if dropped != 0 {
			t.Fatalf("the app's stream lost %d events", dropped)
		}
		for _, event := range lines {
			var charge int64
			if event.Type != sidecar.HarnessEventUsage {
				continue
			}
			if !event.Decode("chargeNanoUsd", &charge) || charge <= 0 {
				t.Fatalf("a call's %s names no charge", event.Type)
			}
			shown += charge
		}
	}
	balance, err := self.seller.client(self.laptop).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if spent := self.openingNanoUsd - balance.BalanceNanoUsd; balance.HeldNanoUsd != 0 || spent != shown || spent <= 0 {
		t.Errorf("%d calls: the apps showed %d nano-USD and the ledger took %d, with %d held", len(calls), shown, spent, balance.HeldNanoUsd)
	}
}

// Everything a value must not be in at a test's end: what a model was sent, what a screen or a terminal showed and what
// the record keeps. Each value is sought in every form the privacy scan knows.
type scrubAudit struct {
	capture *sidecartest.PrivacyCapture
	values  map[string]string
}

// An audit for values, each by the name a finding gives it.
func newScrubAudit(values map[string]string) *scrubAudit {
	audit := &scrubAudit{capture: sidecartest.NewPrivacyCapture(), values: values}
	for name, value := range values {
		audit.capture.Forbid(name, []byte(value))
	}
	return audit
}

// Keeps body, from source, for the end.
func (self *scrubAudit) add(source string, body []byte) {
	self.capture.Add(sidecartest.PrivacyClassLog, source, body)
}

// Keeps everything the app was sent of its agents.
func (self *scrubAudit) addEvents(source string, events *safeDeskEvents) {
	events.stateLock.Lock()
	lines := slices.Clone(events.raw)
	events.stateLock.Unlock()
	for _, line := range lines {
		self.add(source, []byte(line))
	}
}

// Keeps what run holds in the member's vault, as record reads it: each entry, each part put apart and each blob.
// Answers all of it.
func (self *scrubAudit) addRun(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id) []byte {
	t.Helper()
	view, err := record.SessionReader().Open(ctx, vaultId, runId)
	if err != nil {
		t.Fatalf("read the run's record: %v", err)
	}
	if len(view.Nodes) == 0 || len(view.Calls) == 0 {
		t.Fatalf("the record holds %d entries and %d model calls of the run", len(view.Nodes), len(view.Calls))
	}
	held := [][]byte{}
	for _, node := range view.Nodes {
		if node.Body == nil || node.Invalid != nil {
			t.Fatalf("an entry of the run does not read: state %v, %v", node.State, node.Invalid)
		}
		held = append(held, scrubMarshal(t, node.Body))
		for _, part := range node.PartBytes {
			held = append(held, part)
		}
	}
	for _, blob := range view.Blobs {
		if blob.Body == nil {
			t.Fatalf("a blob of the run does not read: state %v", blob.State)
		}
		held = append(held, blob.Body.GetContent())
	}
	for _, body := range held {
		self.add("the run's record", body)
	}
	return bytes.Join(held, []byte("\n"))
}

// Keeps every request, decision and verdict of the member's vault, as record reads it.
func (self *scrubAudit) addApprovals(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id) {
	t.Helper()
	reader := record.Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision, sidecar.RecordKindAutoVerdict)
	for _, entry := range entries {
		self.add("an approval's record", entry.Body)
	}
}

// Holds that no value stands in what was kept, and that the audit would have found one that did.
func (self *scrubAudit) check(t testing.TB) {
	t.Helper()
	for _, finding := range self.capture.Scan() {
		t.Errorf("a redacted value left: %v", finding)
	}
	control := newScrubAudit(self.values)
	planted := map[string]bool{}
	for name, value := range self.values {
		for form, body := range map[string]string{
			"raw": value, "hex": hex.EncodeToString([]byte(value)), "base64": base64.StdEncoding.EncodeToString([]byte(value)), "percent": url.QueryEscape("/" + value),
		} {
			source := name + " as " + form
			control.add(source, []byte("before "+body+" after"))
			planted[source] = false
		}
	}
	for _, finding := range control.capture.Scan() {
		planted[finding.Source] = true
	}
	for source, found := range planted {
		if !found {
			t.Errorf("the audit misses %s", source)
		}
	}
}

// A message as it is sealed.
func scrubMarshal(t testing.TB, message proto.Message) []byte {
	t.Helper()
	body, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// The rules an action's field 70 holds.
func scrubRules(action *protocol.CanonicalAction) []uint32 {
	return action.GetAuto().GetRules()
}
