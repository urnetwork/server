//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the CACHE cases about one run's requests share: a device whose Harness its person drives through the desktop
// app's SDK over the daemon, a second device of hers that reads the run's signed record, and the scheduled leg's
// outage and report.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's Harness on one enrolled device and her other device as its reader.
type cache21Desk struct {
	t          testing.TB
	world      *World
	vaultId    sidecar.Id
	device     *sidecart3.T3Device
	reader     *sidecart3.T3Device
	record     *sidecar.SidecarRecord
	witness    *sidecar.SidecarRecord
	cli        *userGatewayCli
	app        *sdk.Sidecar
	view       *sdk.SidecarHarness
	events     <-chan string
	workspaces string
}

// Binds both devices' records over the member vault, starts the ordinary daemon over the first and opens the desktop
// app's Harness on it.
func newCache21Desk(ctx context.Context, t testing.TB, world *World, executable string, vaultId sidecar.Id,
	device, reader *sidecart3.T3Device) *cache21Desk {
	t.Helper()
	self := &cache21Desk{t: t, world: world, vaultId: vaultId, device: device, reader: reader, workspaces: t.TempDir()}
	self.record = prepareUserBotFileRecord(ctx, t, device.Sidecar())
	self.witness = prepareUserBotFileRecord(ctx, t, reader.Sidecar())
	harness, err := device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(self.workspaces))
	self.workspaces = harness.WorkspaceParentForTest()
	// The daemon knows its networks, so it can tell Dana's own act from a harness's.
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: device.Sidecar().Identity().NetworkId, Sidecar: device.Sidecar()}}
	}
	self.cli = newUserModelPolicyCli(t, ctx, executable, device.Sidecar(), sidecar.HarnessDaemonMethods(hosted)...)
	for _, entry := range self.cli.env {
		if value, ok := strings.CutPrefix(entry, "XDG_RUNTIME_DIR="); ok {
			t.Setenv("XDG_RUNTIME_DIR", value)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.cli.instance
	if self.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.app.Close)
	if self.view, err = self.app.NewHarness(`{}`); err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, self.view)
	t.Cleanup(stop)
	self.events = events
	return self
}

// Starts Dana's agent from the app, answering it as the device holds it.
func (self *cache21Desk) agent(spec *sidecar.HarnessAgentSpec) sidecar.HarnessAgent {
	self.t.Helper()
	encoded, err := json.Marshal(map[string]any{"name": spec.Name, "model": spec.Model, "tools": spec.Tools, "instructions": spec.Instructions})
	if err != nil {
		self.t.Fatal(err)
	}
	agentId, err := self.view.NewAgent(string(encoded))
	if err != nil {
		self.t.Fatalf("start %s from the app: %v", spec.Name, err)
	}
	return userBotFileAgent(self.t, self.device.Sidecar(), agentId)
}

// Starts Dana's agent on a Harness that runs commands in the agents' container, and opens it in the app by its name: the
// daemon's own start serves agents on her machine alone.
func (self *cache21Desk) enclaveAgent(ctx context.Context, spec *sidecar.HarnessAgentSpec) sidecar.HarnessAgent {
	self.t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		self.t.Fatal(err)
	}
	agent, err := harness.NewAgent(ctx, spec)
	if err != nil {
		self.t.Fatalf("start %s: %v", spec.Name, err)
	}
	encoded, err := json.Marshal(map[string]string{"name": spec.Name})
	if err != nil {
		self.t.Fatal(err)
	}
	if agentId, err := self.view.NewAgent(string(encoded)); err != nil || agentId != agent.Id().String() {
		self.t.Fatalf("the app did not open %s: %q, %v", spec.Name, agentId, err)
	}
	return agent
}

// What the app showed of one prompt, to the agent's settling: its own events, and its children's among them.
type cache21DeskTurn struct {
	events []*sidecar.HarnessEvent
}

// Prompts agent from the app and reads what it shows until the agent settles.
func (self *cache21Desk) prompt(ctx context.Context, agent sidecar.HarnessAgent, text string) *cache21DeskTurn {
	self.t.Helper()
	if err := self.view.Prompt(agent.Id().String(), text); err != nil {
		self.t.Fatalf("prompt %s: %v", agent.Name(), err)
	}
	return self.settled(ctx, agent)
}

// Reads what the app shows until agent settles.
func (self *cache21Desk) settled(ctx context.Context, agent sidecar.HarnessAgent) *cache21DeskTurn {
	self.t.Helper()
	turn := &cache21DeskTurn{}
	for {
		select {
		case line := <-self.events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				self.t.Fatalf("an event the app could not read: %v", err)
			}
			turn.events = append(turn.events, event)
			self.showed(line)
			if event.Type == sidecar.HarnessEventUiRequest {
				self.t.Fatalf("a run asked its person something the case does not answer: %s, after\n%s", line, turn.results())
			}
			if event.Agent != agent.Id().String() {
				continue
			}
			switch event.Type {
			case sidecar.HarnessEventAgentSettled:
				var end struct {
					StopReason string `json:"stopReason"`
				}
				if err := json.Unmarshal([]byte(line), &end); err != nil || end.StopReason != sidecar.HarnessStopEnded {
					self.t.Fatalf("%s did not finish its turn: %s", agent.Name(), line)
				}
				// the run says it settled a moment before it takes the next prompt
				userCacheAwaitIdle(self.t, ctx, agent)
				return turn
			}
		case <-ctx.Done():
			self.t.Fatalf("wait for %s: %v, %s", agent.Name(), ctx.Err(), turn.types())
		}
	}
}

// Gives a line the app showed to the case's close.
func (self *cache21Desk) showed(line string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(cache21DeskLaptop, cache21DeskView, line)
	}
}

// The turn's event types, which say where a run stopped without its content.
func (self *cache21DeskTurn) types() string {
	types := []string{}
	for _, event := range self.events {
		types = append(types, string(event.Type))
	}
	return strings.Join(types, " ")
}

// What each tool of the turn answered, the children's too, and every error an agent ended on, cut short: a failed case
// says from it which step went wrong.
func (self *cache21DeskTurn) results() string {
	const shown = 400
	cut := func(raw []byte) []byte { return raw[:min(len(raw), shown)] }
	results := []string{}
	for _, event := range self.events {
		var name, reason, problem string
		var failed bool
		var result json.RawMessage
		message := event.Message()
		switch {
		case event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolName", &name) && event.Decode("result", &result):
			event.Decode("isError", &failed)
			results = append(results, fmt.Sprintf("%s (failed %t): %s", name, failed, cut(result)))
		case event.Type == sidecar.HarnessEventAgentSettled && event.Decode("stopReason", &reason) && reason != sidecar.HarnessStopEnded:
			results = append(results, fmt.Sprintf("agent %s settled: %s", event.Agent, reason))
		case event.Type == sidecar.HarnessEventMessageEnd && message != nil && json.Unmarshal(message.Field("errorMessage"), &problem) == nil && problem != "":
			results = append(results, fmt.Sprintf("agent %s was answered with an error: %s", event.Agent, cut([]byte(problem))))
		}
	}
	return strings.Join(results, "\n")
}

// Every tool agent called did its work: a call the Harness refused would leave the turn's answers in place and prove
// nothing.
func (self *cache21DeskTurn) worked(t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	for _, event := range self.of(agent, sidecar.HarnessEventToolExecutionEnd) {
		var failed bool
		if !event.Decode("isError", &failed) || failed {
			t.Fatalf("a tool of %s did not do its work:\n%s", agent.Name(), self.results())
		}
	}
}

// The turn's events of one type from agent.
func (self *cache21DeskTurn) of(agent sidecar.HarnessAgent, eventType sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	events := []*sidecar.HarnessEvent{}
	for _, event := range self.events {
		if event.Type == eventType && event.Agent == agent.Id().String() {
			events = append(events, event)
		}
	}
	return events
}

// The text of the turn's last answer.
func (self *cache21DeskTurn) answer(agent sidecar.HarnessAgent) string {
	text := ""
	for _, event := range self.of(agent, sidecar.HarnessEventMessageEnd) {
		if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
			text = message.Text()
		}
	}
	return text
}

// The run as Dana's other device reads it from the signed record: its count calls by route and no others, each verified
// and rebuilt to the request it was made with.
func (self *cache21Desk) recordedRun(ctx context.Context, runId sidecar.Id, route string, count int) *sidecar.SessionRunView {
	self.t.Helper()
	userBot4Flush(ctx, self.t, self.record)
	run, err := self.witness.SessionReader().Open(ctx, self.vaultId, runId)
	if err != nil {
		self.t.Fatalf("read the signed run: %v", err)
	}
	if len(run.Calls) != count {
		self.t.Fatalf("the signed run holds %d calls, it made %d", len(run.Calls), count)
	}
	for i, call := range run.Calls {
		if call.Body == nil || call.Body.GetRoute() != route || call.WriterSidecarId != self.device.Sidecar().Identity().SidecarId {
			self.t.Fatalf("recorded call %d is not the device's own by the %s route", i+1, route)
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: run, Call: call})
		if err != nil {
			self.t.Fatalf("rebuild call %d: %v", i+1, err)
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil || !bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
			self.t.Fatalf("call %d rebuilt as %s, exact %t: %s", i+1, rebuilt.Check, rebuilt.Exact, rebuilt.Why)
		}
	}
	return run
}

// The runs of the helpers still open beside agent, which its turns launched.
func (self *cache21Desk) helperRuns(agent sidecar.HarnessAgent) []sidecar.Id {
	self.t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		self.t.Fatal(err)
	}
	runIds := []sidecar.Id{}
	for _, open := range harness.Agents() {
		if open.Id() != agent.Id() {
			runIds = append(runIds, open.Run().Id())
		}
	}
	return runIds
}

// The whole item of a tool result as the run's signed record holds it on the other device, its parts put back.
func (self *cache21Desk) recordedResult(run *sidecar.SessionRunView, toolCallId string) string {
	self.t.Helper()
	for _, node := range run.Nodes {
		if node.Body == nil || node.Invalid != nil || node.State != sidecar.RecordEntryLive {
			continue
		}
		restored, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
		if err != nil {
			self.t.Fatalf("restore a signed entry: %v", err)
		}
		entry := &sidecar.HarnessPiEntry{}
		if json.Unmarshal(restored, entry) != nil {
			continue
		}
		message := entry.Message()
		if message == nil || message.Role() != sidecar.HarnessPiRoleToolResult {
			continue
		}
		var callId string
		if json.Unmarshal(message.Field("toolCallId"), &callId) == nil && callId == toolCallId {
			return message.Text()
		}
	}
	self.t.Fatalf("the signed run holds no result of the call %s", toolCallId)
	return ""
}

// Closes the agent from the app and checks that its workspace went with it. The helpers it launched stay open for more
// work until they are closed too, which the app does only for the agents it opened itself.
func (self *cache21Desk) close(agent sidecar.HarnessAgent) {
	self.t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, open := range harness.Agents() {
		if open.Id() != agent.Id() {
			open.Close()
		}
	}
	if err := self.view.Close(agent.Id().String()); err != nil {
		self.t.Fatalf("close %s: %v", agent.Name(), err)
	}
	checkUserBotFileWorkspace(self.t, self.workspaces, false)
}

// The shared close of a CACHE case (INTEGRATION.md 10.3), made after its scheduled leg is read and before everything
// else. The checks it leaves out are the case's own, each with where the case makes it.
func newCache21DeskClose(t *testing.T, caseName, money string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseName, nil)
	closing.leaveOut("the case holds the calls the model took to the script's and to the run's, one for one", sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut("Dana's other device holds every signed call of each run and rebuilds its request (recordedRun, checkCache25Record)", sidecartest.CaseCheckRecord)
	return closing
}

const (
	cache21DeskLaptop      = "laptop"
	cache21DeskView        = "the app's view of the runs"
	cache21DeskSellerMoney = "the case holds the app's charges, the seller's prices and the ledger to the nano-USD (checkCharges)"
)

// One scheduled leg of a CACHE case (INTEGRATION.md 10.9): under chaos the hosted EVS block stops once, at the
// checkpoint its seed picks, while Dana's other device reads the run's signed record.
type cache21DeskStock struct {
	caseName  string
	seed      string
	seedValue uint64
	chaos     bool
	faults    int
	completed bool
}

// The scheduled leg the environment names, or nil for an ordinary run, which prints no line.
func readCache21DeskStock(t testing.TB, caseName string) *cache21DeskStock {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s requires the default stack variant, a canonical decimal seed and an explicit chaos mode", caseName)
	}
	self := &cache21DeskStock{caseName: caseName, seed: seedText, seedValue: seed, chaos: chaos == "1"}
	t.Cleanup(func() { self.report(t) })
	return self
}

// Reads the run's newest signed record file on the reader before and after an outage of the hosted EVS block, where the
// seed picks this one of the case's count checkpoints.
func (self *cache21DeskStock) at(ctx context.Context, desk *cache21Desk, runId sidecar.Id, checkpoint, count uint64) {
	if self == nil || self.seedValue%count != checkpoint {
		return
	}
	t := desk.t
	t.Helper()
	userBot4Flush(ctx, t, desk.record)
	run, err := desk.witness.SessionReader().Open(ctx, desk.vaultId, runId)
	if err != nil || len(run.Calls) == 0 {
		t.Fatalf("%s: read the signed run at checkpoint %d: %v", self.caseName, checkpoint, err)
	}
	newest := slices.MaxFunc(run.Calls, func(a, b *sidecar.SessionReadCall) int { return int(int64(a.Seq) - int64(b.Seq)) })
	entry, ok := desk.witness.Reader().Entry(desk.vaultId, newest.EntryId)
	if !ok || len(entry.Copies) == 0 {
		t.Fatalf("%s: the signed call at checkpoint %d names no EVS file", self.caseName, checkpoint)
	}
	source := entry.Copies[0]
	repo := desk.reader.Sidecar().EvsClient().Repo(desk.vaultId)
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadHead(window, &sidecar.EvsReadArgs{
			RefName: sidecar.RecordStreamRefName(source.StreamSidecarId), Path: source.Path, Fresh: true,
		}, &body)
		return info, body.Bytes(), err
	}
	before, signed, err := read()
	if err != nil || len(signed) == 0 || before.SignerSidecarId != desk.device.Sidecar().Identity().SidecarId {
		t.Fatalf("%s: the other device could not verify the signed call at checkpoint %d: %v", self.caseName, checkpoint, err)
	}
	if !self.chaos {
		return
	}
	block := desk.world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := desk.world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("%s: the other device did not see a retryable 503 with no bytes: %v", self.caseName, err)
	}
	if err := desk.world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	after, again, err := read()
	if err != nil || block.RunCount() != runs+1 || !bytes.Equal(signed, again) || after.PushId != before.PushId || after.CommitVersion != before.CommitVersion {
		t.Fatalf("%s: the signed call changed across the outage at checkpoint %d: %v", self.caseName, checkpoint, err)
	}
	self.faults += 1
	t.Logf("%s recovered the same signed call after one EVS outage at checkpoint %d", self.caseName, checkpoint)
}

// Marks the journey whole: the outages it made are those its leg asks for.
func (self *cache21DeskStock) finish(t testing.TB) {
	if self == nil {
		return
	}
	t.Helper()
	want := 0
	if self.chaos {
		want = 1
	}
	if self.faults != want {
		t.Fatalf("%s made %d EVS outages, wanted %d", self.caseName, self.faults, want)
	}
	self.completed = true
}

// Prints the qualification line of a leg that passed whole.
func (self *cache21DeskStock) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatalf("%s did not complete its scheduled journey", self.caseName)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseName, self.seed, self.chaos, self.faults)
}

// The ur binary the case drives: the one the runner built, linked where the CLI looks for its own name, else this
// checkout's.
func cache21DeskUr(t *testing.T) string {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		return buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	link := filepath.Join(t.TempDir(), "ur")
	if err := os.Symlink(executable, link); err != nil {
		t.Fatal(err)
	}
	return link
}
