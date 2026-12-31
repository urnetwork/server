//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Sam's desk, the world of HELP-1: the SAFE family's desk (user_safe_desk_test.go), whose laptop runs his agents, with
// the support conversation open on each of his devices. Every support client here is its own device's, as a release
// makes it: the token is the one the world's api signs for the feedback audience, the policy's support line names the
// workspace, his acceptance of its notice is in his vault, and a reply's wake goes through the world's push. Only the
// workspace behind the line is a stand-in (sidecartest.FakeSupport), and the person who answers in it.
package sidecare2e

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The workspace's name, the feedback service's own under the world's domain: the desk's, and a world's with no app.
	help1Host       = "feedback.s12.localhost"
	help1RunnerHost = "feedback.sidecart3.example"
	// The one subprocessor the first notice names, and the person who answers.
	help1Provider = "Synthetic review provider"
	help1Author   = "Rae Fixture"
	// The agent of a harness that is not sidecar's own, over ur mcp.
	help1HarnessAgent = "build-helper"
	// How many of support's notices an agent is handed in an hour here with no word of its person, so that a third is past it.
	help1WakeMaxCount = 2
	// How long what crosses the network may take: past the support client's own interval, which reads where a wake is lost.
	help1Timeout = 45 * time.Second
	// How many of a computer's newest log lines a failed case looks through for support's.
	help1LogLineCount = 20000
)

// What nothing sidecar sends by itself may hold, each planted in the laptop's support log and in what the agents are told.
var help1Corpus = []string{
	"why does the strawberry ledger not add up",
	"/home/sam/accounts/ledger-7731.txt",
	"sam.fixture@mail.example",
	"orchard-7731.internal.example",
}

// A token of the shape a code host gives out, whole only while the test runs.
func help1Token() string {
	return "ghp" + "_" + strings.Join([]string{"R7tK2mQ9xV4b", "N8cL1wZ6yH3d", "F5gJ0sPaUeIo"}, "")
}

// What a desk of Sam's is made with.
type help1DeskArgs struct {
	// The network's name.
	Name string
	// How long the whole journey may take.
	StepTimeout time.Duration
	// Whether the workspace is URnetwork's own feedback service (user_help_service_test.go), and not the stand-in.
	Service bool
}

// See the file comment.
type help1Desk struct {
	*safeDesk
	name string
	// the stand-in workspace, or the service itself in its place
	support *worldSupport
	service *help1Service
	human   *sidecartest.SupportDesk
	// each computer's support log, by the computer's name
	rings map[string]*sidecar.SupportLog
	// a value for each time a terminal's ur support watch began to wait
	watching chan struct{}
}

// Where a message of Sam's agents waits for him: the device whose agent wrote it.
type help1Place struct {
	device *sidecart3.T3Device
	record *sidecar.SidecarRecord
	gate   *sidecar.ApprovalGate
}

// Writes the support line, naming host, and version of support:urnetwork's notice into policy, naming providers.
func help1Policy(t testing.TB, policy *sidecar.ComputePolicy, host string, version uint32, providers ...string) {
	t.Helper()
	line := sidecar.SupportPolicyLine{Host: host}
	for _, provider := range providers {
		line.Subprocessors = append(line.Subprocessors, &sidecar.SupportSubprocessor{Name: provider, Purpose: "test triage", Retention: "0 days", Hosts: []string{"triage.provider.example"}})
	}
	encoded, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	policy.Support = encoded
	disclosure := policy.Disclosure(sidecar.SupportDisclosureId)
	disclosure.Version, disclosure.Revision, disclosure.GraceDays = version, 1, 0
	words := disclosure.Locales[0]
	words.Summary = "Support reads messages and selected attachments."
	words.Exposed = []string{}
	for _, provider := range providers {
		words.Exposed = append(words.Exposed, provider+" may read what you send and keeps it 0 days.")
	}
	words.Private = []string{"Everything else in your workspace stays on your devices."}
}

// Runs a test at a desk of Sam's, whose network's policy names the workspace. The shared close ends it; the test itself
// watches for what the network's servers may not see.
func withHelp1Desk(t *testing.T, args *help1DeskArgs, run func(t testing.TB, ctx context.Context, desk *help1Desk)) {
	t.Helper()
	desk := &help1Desk{name: args.Name, rings: map[string]*sidecar.SupportLog{}, watching: make(chan struct{}, 64)}
	settings := DefaultSafeDeskSettings()
	settings.StepTimeout = args.StepTimeout
	withSafeDesk(t, &safeDeskArgs{
		Case: "HELP-1", Privacy: safeCloseWatched, Name: args.Name, Settings: settings, Port: 443,
		World:    func(settings *WorldSettings) { settings.DumpLogLineCount = help1LogLineCount },
		Manifest: func(manifest *sidecar.InferManifest) { manifest.Support = true },
		Policy:   func(policy *sidecar.ComputePolicy) { help1Policy(t, policy, help1Host, 1, help1Provider) },
		Opened: func(ctx context.Context, t testing.TB, world *World) {
			if args.Service {
				desk.service = openHelp1Service(ctx, t, world)
				desk.human = desk.service.human
				sidecar.UseSupportServiceClientForTest(t, desk.service.party.HttpClient())
				return
			}
			desk.support = openWorldSupport(ctx, t, world, help1Host)
			desk.human = desk.support.Desk(help1Author)
			sidecar.UseSupportServiceClientForTest(t, desk.support.HttpClient())
		},
		Device: func(name string, settings *sidecar.SidecarSettings) {
			// the ring ur daemon opens before it starts a sidecar (cli/cmd_support.go)
			ring, err := sidecar.OpenSupportLog(&sidecar.SupportLogArgs{Directory: t.TempDir(), Settings: settings.Support})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ring.Close)
			settings.SupportLog, desk.rings[name] = ring, ring
			settings.Skill.MaxWakesPerSender = help1WakeMaxCount
			// what an agent waits for shows in its status at once, not a minute after the last
			settings.Skill.StatusMinInterval = time.Second
		},
	}, func(t testing.TB, ctx context.Context, opened *safeDesk) {
		desk.safeDesk = opened
		defer desk.showSupportLines(t)
		if desk.service != nil {
			defer desk.service.close()
		}
		if desk.support != nil {
			for _, core := range []*sidecar.Sidecar{desk.laptop.Sidecar(), desk.spare.Sidecar(), desk.phone.app.Core()} {
				desk.support.wakeSidecar(desk.laptop.MemberId, core.Identity().SidecarId)
			}
		}
		desk.openSupportMethods(t, desk.terminal, desk.laptop, desk.ring(t, 0))
		desk.openSupportMethods(t, desk.sparecli, desk.spare, desk.ring(t, 1))
		desk.phone.app.SetDisclosureLocale("en")
		run(t, ctx, desk)
	})
}

// Prints what each computer of a failed case logged of support: an agent is told only that support is unavailable, and
// the device's log says why.
func (self *help1Desk) showSupportLines(t testing.TB) {
	t.Helper()
	if !t.Failed() {
		return
	}
	for _, device := range []*sidecart3.T3Device{self.laptop, self.spare} {
		for _, line := range self.world.SidecarLogLines(device.Name) {
			if strings.Contains(line, "support") {
				t.Logf("%s: %s", device.Name, line)
			}
		}
	}
}

// The support log of the network's index'th computer.
func (self *help1Desk) ring(t testing.TB, index int) *sidecar.SupportLog {
	t.Helper()
	ring := self.rings[fmt.Sprintf("%s-%d", self.name, index)]
	if ring == nil {
		t.Fatalf("computer %d of %d opened no support log", index, len(self.rings))
	}
	return ring
}

// Registers ur support's methods on a computer's daemon as ur daemon does, and records the daemon's start in its log.
func (self *help1Desk) openSupportMethods(t testing.TB, cli *userGatewayCli, device *sidecart3.T3Device, ring *sidecar.SupportLog) {
	t.Helper()
	ring.Event(sidecar.SupportLogCodeDaemonStarted, sidecar.SupportLogFieldRelease(sidecar.Version), sidecar.SupportLogFieldAutoSpawned(false))
	conversation := sidecar.DaemonSupportConversationMethods()
	for _, method := range conversation {
		if method.Name != sidecar.DaemonMethodSupportWatch {
			continue
		}
		watch := method.Handler
		method.Handler = func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			select {
			case self.watching <- struct{}{}:
			default:
			}
			return watch(ctx, call)
		}
	}
	for _, method := range slices.Concat(conversation, sidecar.DaemonSupportEraseMethods(),
		sidecar.DaemonSupportLogMethods(cli.daemon, ring, device.Settings.Support, sidecar.RealClock{})) {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("register %s: %v", method.Name, err)
		}
	}
}

// The laptop, where Sam's agents and his other harness write from.
func (self *help1Desk) laptopPlace() *help1Place {
	return &help1Place{device: self.laptop, record: self.laptopRecord, gate: self.gate}
}

// Sam reads support's notice on his phone, whose words name provider, and accepts it there; each of his computers
// then holds his acceptance of version.
func (self *help1Desk) accept(ctx context.Context, t testing.TB, version uint32, provider string) {
	t.Helper()
	view := safetySupportView(t, self.phone.app)
	if view.Version != version || view.Covered || view.Summary == "" || !strings.Contains(strings.Join(view.Exposed, "\n"), provider) {
		t.Fatalf("the phone shows support's notice as %+v before Sam accepts it", view)
	}
	if err := self.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
		t.Fatalf("accept support's notice on the phone: %v", err)
	}
	for _, core := range []*sidecar.Sidecar{self.laptop.Sidecar(), self.spare.Sidecar(), self.phone.app.Core()} {
		self.awaitAccepted(ctx, t, core, version)
	}
}

// Waits until core holds Sam's acceptance of version.
func (self *help1Desk) awaitAccepted(ctx context.Context, t testing.TB, core *sidecar.Sidecar, version uint32) {
	t.Helper()
	check, err := core.ComputeDisclosureCheck()
	if err != nil {
		t.Fatal(err)
	}
	help1Await(ctx, t, "Sam's acceptance to reach each of his devices", func() (bool, error) {
		verdict, err := check.Check(ctx, sidecar.SupportDisclosureId)
		return err == nil && verdict.Covered && verdict.Acknowledged == version, nil
	})
}

// Waits for check within help1Timeout.
func help1Await(ctx context.Context, t testing.TB, what string, check func() (bool, error)) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, help1Timeout, what, func(context.Context) (bool, error) { return check() })
}

// Sends Sam's message from app with fields, as its compose form does.
func help1Send(t testing.TB, app *sdk.Sidecar, fields map[string]any) *userHelpSendAnswer {
	t.Helper()
	request, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := app.Support().Send(string(request))
	if err != nil {
		t.Fatal(err)
	}
	answer := &userHelpSendAnswer{}
	if err := json.Unmarshal([]byte(encoded), answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// The message ref as the workspace holds it, once it is there.
func (self *help1Desk) arrived(ctx context.Context, t testing.TB, ref string) *sidecartest.FakeSupportMessage {
	t.Helper()
	help1Await(ctx, t, "the workspace to hold the message "+ref, func() (bool, error) { return self.support.Message(ref) != nil, nil })
	return self.support.Message(ref)
}

// The attachment index of the message ref as the workspace holds it, once it is there: 0 is the log's bundle.
func (self *help1Desk) attachment(ctx context.Context, t testing.TB, ref string, index int) []byte {
	t.Helper()
	key := fmt.Sprintf("%s-%d", ref, index)
	help1Await(ctx, t, "the workspace to hold the attachment "+key, func() (bool, error) { return 0 < len(self.support.Attachment(key)), nil })
	return self.support.Attachment(key)
}

// One item of Sam's conversation as an app shows it.
type help1Item struct {
	Stub     *sidecar.SupportItemStub      `json:"stub"`
	Messages []*sidecar.SupportReadMessage `json:"messages"`
	Outbox   []*sidecar.SupportPageOutbox  `json:"outbox"`
}

// Sam's whole conversation as app shows it, and its text.
func help1Conversation(t testing.TB, app *sdk.Sidecar) ([]*help1Item, string) {
	t.Helper()
	encoded, err := app.Support().Conversation("")
	if err != nil {
		t.Fatalf("read the conversation: %v", err)
	}
	view := struct {
		Items []*help1Item `json:"items"`
	}{}
	if err := json.Unmarshal([]byte(encoded), &view); err != nil {
		t.Fatal(err)
	}
	return view.Items, encoded
}

// The item entry of Sam's conversation on app, nil while it holds none.
func help1ItemOf(t testing.TB, app *sdk.Sidecar, entry string) *help1Item {
	t.Helper()
	items, _ := help1Conversation(t, app)
	for _, item := range items {
		if item.Stub != nil && item.Stub.Entry == entry && len(item.Outbox) == 0 {
			return item
		}
	}
	return nil
}

// What the item says, one line a message, a reply marked.
func (self *help1Item) lines() []string {
	lines := []string{}
	for _, message := range self.Messages {
		if message.Text == "" {
			continue
		}
		from := message.From
		if message.Reply {
			from = "reply of " + from
		}
		lines = append(lines, from+": "+message.Text)
	}
	return lines
}

// What support_send answered an agent.
type help1Sent struct {
	Outcome string `json:"outcome"`
	// the 32 digits that the workspace, the record and the apps name the message by
	ClientRef string `json:"client_ref"`
	// ClientRef as the tool wrote it
	Written    string                       `json:"-"`
	ApprovalId string                       `json:"approval_id"`
	Entry      string                       `json:"entry"`
	Manifest   *sidecar.SupportToolManifest `json:"manifest"`
}

// support_send's answer in a tool result's text.
func help1SentOf(t testing.TB, text string) *help1Sent {
	t.Helper()
	sent := &help1Sent{}
	if err := json.NewDecoder(strings.NewReader(text)).Decode(sent); err != nil || sent.ClientRef == "" {
		t.Fatalf("support_send answered %q: %v", text, err)
	}
	sent.Written, sent.ClientRef = sent.ClientRef, help1ClientRef(t, sent.ClientRef)
	return sent
}

// Holds that the message was queued with nobody asked.
func (self *help1Sent) queued(t testing.TB) string {
	t.Helper()
	if self.Outcome != sidecar.SupportOutcomeQueued || self.ApprovalId != "" {
		t.Fatalf("the message was not simply queued: %+v", self)
	}
	return self.ClientRef
}

// The request Sam is asked, the message waiting for him.
func (self *help1Sent) asked(t testing.TB) sidecar.Id {
	t.Helper()
	approvalId, err := sidecar.ParseId(self.ApprovalId)
	if err != nil || self.Outcome != sidecar.SupportOutcomeApprovalPending {
		t.Fatalf("Sam was not asked: %+v, %v", self, err)
	}
	return approvalId
}

// The newest result of the tool call callId as model was given it.
func help1ToolText(t testing.TB, model *computetest.ScriptedModel, callId string) string {
	t.Helper()
	for _, call := range slices.Backward(model.Calls()) {
		if call.Request == nil {
			continue
		}
		for _, message := range slices.Backward(call.Request.Messages) {
			if message != nil && message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
				return message.Text()
			}
		}
	}
	t.Fatalf("no model was given what the call %s came to", callId)
	return ""
}

// The lines about support's items that the model read before it made the call callId, in order.
func help1NoticesBefore(t testing.TB, model *computetest.ScriptedModel, callId string) []string {
	t.Helper()
	for _, call := range slices.Backward(model.Calls()) {
		if call.Request == nil {
			continue
		}
		notices := []string{}
		for _, message := range call.Request.Messages {
			if message == nil {
				continue
			}
			if message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
				return notices
			}
			if message.Role != sidecar.InferRoleUser {
				continue
			}
			for line := range strings.Lines(message.Text()) {
				if line = strings.TrimSpace(line); strings.HasPrefix(line, "support item ") {
					notices = append(notices, line)
				}
			}
		}
	}
	t.Fatalf("no model was given what the call %s came to", callId)
	return nil
}

// The message sent waits for Sam: it is at no workspace, and his phone shows the whole of it. He decides it there.
// Answers the request as his phone read it.
func (self *help1Desk) decide(ctx context.Context, t testing.TB, place *help1Place, sent *help1Sent, text string, verdict string) *sidecar.RecordPendingApproval {
	t.Helper()
	approvalId := sent.asked(t)
	if self.support.AttemptCount(sent.ClientRef) != 0 {
		t.Fatal("a message Sam has yet to decide reached the workspace")
	}
	if err := flushCaseRecord(ctx, place.record); err != nil {
		t.Fatal(err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Action != "support_send" || shown.Channel != "device" || shown.Uses != 1 || !strings.Contains(shown.Text, text) || shown.Decisions == nil ||
		!shown.Decisions.Contains(sdk.SidecarDecisionDeny) {
		t.Fatalf("Sam's phone does not show the message he is asked about: %+v", shown)
	}
	row := userHelpPendingRequest(t, ctx, self.phoneRecord, self.vaultId, approvalId, "Sam's phone")
	draft := row.Request.Action.Action.GetSupport()
	if draft.GetText() != text {
		t.Fatalf("Sam's phone was given another message than the agent wrote: %q", draft.GetText())
	}
	if withheld := len(draft.GetFiles()) != 0; withheld == shown.Decisions.Contains(sdk.SidecarDecisionApprove) {
		// a file's bytes are on the computer that asks alone, so the phone's card can only refuse the message
		t.Fatalf("a message with %d files offers Sam %+v", len(draft.GetFiles()), shown.Decisions)
	}
	approveUserRecordAction(ctx, t, approvals, self.phoneRecord, place.record, place.gate, approvalId, verdict,
		self.phone.app.Core().Identity().SidecarId, row.Request)
	return row
}

// The agents' enclave of Sam's with its one agent, which has a shell there.
type help1Enclave struct {
	*safeEnclave
	place *help1Place
	agent sidecar.HarnessAgent
}

// Opens the enclave with its support client, its record and its gate, and its agent over its own Harness, whose model is
// the desk's. A command of the agent's runs in a folder that holds files.
func (self *help1Desk) openEnclave(ctx context.Context, t testing.TB, files map[string]string) *help1Enclave {
	t.Helper()
	me := self.openAgents(ctx, t)
	enclave := &help1Enclave{safeEnclave: self.addEnclave(ctx, t, me, sidecar.EnclaveEgressAuto)}
	device := enclave.device
	core := device.Sidecar()
	self.support.wakeSidecar(self.laptop.MemberId, core.Identity().SidecarId)
	policy, err := self.release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.signed})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatalf("give the enclave the signed policy: %v", err)
	}
	self.policies = append(self.policies, policy)
	guest := &WorldNetwork{T3Network: self.network.T3Network, Clients: []*sidecart3.T3Device{device}}
	awaitWorldRepoKeys(t, ctx, self.world, guest, self.vaultId)
	// no measured boot starts this enclave's daemon, whose reader is what tells it Sam's switches
	sidecar.ReadSupportSponsorForTest(t, core, enclave.id)
	record := bindUserMailApprovalRecord(ctx, t, device, self.vaultId)
	gate, err := self.world.InstallApprovalGate(ctx, device)
	if err != nil {
		t.Fatalf("install the enclave's approval gate: %v", err)
	}
	enclave.place = &help1Place{device: device, record: record, gate: gate}

	folder := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	enclave.agent = help1Agent(ctx, t, core, self.model, &due7Enclave{folder: folder}, &sidecar.HarnessAgentSpec{
		Name: safeEnclaveAgent, Model: computetest.ScriptedModelDefaultName, Profile: sidecar.HarnessProfileEnclave,
		Tools: []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolSupportSend, sidecar.HarnessToolSupportList, sidecar.HarnessToolSupportRead},
	})
	return enclave
}

// Starts an agent on core over a Harness of its own, whose model is model and whose runs, journal and support client are
// core's. container is where its shell runs, nil for none.
func help1Agent(ctx context.Context, t testing.TB, core *sidecar.Sidecar, model *computetest.ScriptedModel, container sidecar.HarnessContainer,
	spec *sidecar.HarnessAgentSpec) sidecar.HarnessAgent {
	t.Helper()
	journal, err := core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	router, err := newScriptedInferRouter(ctx, model)
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Settings: sidecar.DefaultHarnessSettings(), Journal: sources.Journal, Runs: runs, Skill: userEnc2FixtureSkill{},
		WorkspaceParent: t.TempDir(), TurnHooks: map[string]sidecar.HarnessTurnHook{}, Observer: sources.Observer, Container: container,
		Support: func() (*sidecar.SupportClient, error) { return core.Support() },
	})
	if err != nil {
		t.Fatalf("open the Harness of %s: %v", spec.Name, err)
	}
	sources.Bind(harness)
	t.Cleanup(harness.Close)
	agent, err := harness.NewAgent(ctx, spec)
	if err != nil {
		t.Fatalf("start %s: %v", spec.Name, err)
	}
	return agent
}

// Sends agent a prompt, for model to answer with turns, and waits until it has.
func help1Work(ctx context.Context, t testing.TB, model *computetest.ScriptedModel, agent sidecar.HarnessAgent, text string, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	if err := model.Script(safeDeskPlanned(turns)...); err != nil {
		t.Fatal(err)
	}
	if err := agent.Prompt(ctx, text, nil); err != nil {
		t.Fatalf("send %s its prompt: %v", agent.Name(), err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for %s: %v", agent.Name(), err)
	}
	if remaining := model.Remaining(); remaining != 0 {
		t.Fatalf("%s ended with %d turns of its model unused", agent.Name(), remaining)
	}
}

// Sends the enclave's agent Sam's prompt, for the model to answer with turns, and waits until it has.
func (self *help1Enclave) work(ctx context.Context, t testing.TB, text string, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	help1Work(ctx, t, self.desk.model, self.agent, text, turns...)
}

// What support wrote into the enclave agent's inbox about entry, in order.
func (self *help1Enclave) notices(ctx context.Context, t testing.TB, entry string) []*sidecar.AgentDelivery {
	t.Helper()
	deliveries, _ := readUserBotAgentDeliveries(ctx, t, self.agents, safeEnclaveAgent, sidecar.NewAgentWakeLimiter(self.device.Settings.Skill))
	return slices.DeleteFunc(deliveries, func(delivery *sidecar.AgentDelivery) bool {
		message := delivery.Message.Message
		return message.Kind != sidecar.AgentMessageKindSupport || message.Support == nil || message.Support.Entry != entry
	})
}

// Another harness of Sam's on his laptop, over the shipped ur mcp. It ends with the case.
func (self *help1Desk) openMcp(ctx context.Context, t testing.TB) *mcpclient.ClientSession {
	t.Helper()
	server := mcp.NewMcpServer(mcp.DaemonOf(self.terminal.daemon), mcp.NewMcpServerSettings(sidecar.DefaultSidecarSettings(), sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	if err := self.terminal.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	command := self.terminal.command(ctx, self.terminal.executable, "mcp", "--agent="+help1HarnessAgent, "--harness=fixture-harness")
	command.WaitDelay = 5 * time.Second
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: help1HarnessAgent, Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect the harness on Sam's laptop: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// support_send over the harness's session.
func help1McpSend(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, args map[string]any) *help1Sent {
	t.Helper()
	sent := &help1Sent{}
	decodeUserHelpMcp(t, callUserHelpMcp(t, ctx, session, "support_send", args), sent)
	sent.Written, sent.ClientRef = sent.ClientRef, help1ClientRef(t, sent.ClientRef)
	return sent
}

// Holds that support_send over the harness's session is refused with refusal; what it answered.
func help1McpRefused(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, text string, refusal sidecar.SupportRefusal) string {
	t.Helper()
	answer := ""
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "support_send", Arguments: map[string]any{"text": text}})
	switch {
	case err != nil:
		answer = err.Error()
	case result.IsError:
		answer = userHelpMcpWire(t, result)
	}
	if !strings.Contains(answer, string(refusal)) {
		t.Fatalf("the harness's message was answered %q and not refused as %s", answer, refusal)
	}
	return answer
}

// Runs ur at a terminal of cli's, answering its questions; what the terminal showed.
func help1Ur(ctx context.Context, t testing.TB, cli *userGatewayCli, answers []userFlAnswer, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	defer cancel()
	ended := cli.converse(ctx, answers, args...)
	if ended.err != nil {
		t.Fatalf("ur %v: %v\n%s", args, ended.err, ended.output)
	}
	return ended.output
}

// Holds that data holds nothing of the corpus, nor the token.
func help1Private(t testing.TB, what string, data []byte) {
	t.Helper()
	for index, planted := range append([]string{help1Token()}, help1Corpus...) {
		if strings.Contains(string(data), planted) {
			t.Fatalf("%s holds the planted string %d", what, index)
		}
	}
}

// Holds that a log bundle the workspace was sent names event, as "component.code", which its computer logged, and holds
// none of what was planted.
func help1Bundle(t testing.TB, what string, compressed []byte, event string) *sidecar.SupportLogBundleDocument {
	t.Helper()
	document, err := sidecar.SupportLogBundleOpen(compressed, sidecar.DefaultSupportSettings().BundleMaxByteCount)
	if err != nil {
		t.Fatalf("open %s: %v", what, err)
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	help1Private(t, what, encoded)
	if !slices.ContainsFunc(document.Events, func(logged *sidecar.SupportLogBundleEvent) bool {
		return logged.Component+"."+logged.Code == event
	}) {
		t.Fatalf("%s does not name %s: %s", what, event, encoded)
	}
	return document
}

// Holds that the push of client was told of entry's event seq by its place alone, waiting for it.
func (self *help1Desk) awaitHint(ctx context.Context, t testing.TB, client sidecar.Id, entry string, seq uint32) {
	t.Helper()
	help1Hinted(ctx, t, self.world, client, entry, seq)
}

// See help1Desk.awaitHint.
func help1Hinted(ctx context.Context, t testing.TB, world *World, client sidecar.Id, entry string, seq uint32) {
	t.Helper()
	named := func(hint *protocol.PushHint) bool {
		want, err := sidecar.NewSupportClientHint(sidecar.SupportProductUrnetwork, entry, seq, hint.Version)
		if err != nil {
			t.Fatal(err)
		}
		return hint.Kind == want.Kind && string(hint.Hint) == string(want.Body)
	}
	help1Await(ctx, t, fmt.Sprintf("the wake for #%s %d", entry, seq), func() (bool, error) {
		return slices.ContainsFunc(worldSupportHints(ctx, t, world, client), named), nil
	})
}

// Holds that count of support's notices wait for the next turns of the laptop's agents, whose model was called calls times
// before support wrote and no more since.
func (self *help1Desk) holdsNotices(ctx context.Context, t testing.TB, count int, calls int) {
	t.Helper()
	help1Await(ctx, t, "support's notices to wait for the agents' next turns", func() (bool, error) {
		held, err := sidecar.HarnessHeldMessageCountForTest(self.laptop.Sidecar())
		return held == count, err
	})
	if made := len(self.model.Calls()); made != calls {
		t.Fatalf("support's answers made an idle agent's model answer %d times", made-calls)
	}
}

// A listener for what the app tells its person of support.
type help1Listener func(line string)

// See sdk.SidecarSupportNotificationListener.
func (self help1Listener) OnNotification(line string) { self(line) }

// The client_ref of Sam's message, which was queued.
func help1Queued(t testing.TB, answer *userHelpSendAnswer) string {
	t.Helper()
	if answer.Refusal != "" || answer.Result == nil || answer.Result.Outcome != sidecar.SupportOutcomeQueued || answer.Result.ClientRef == "" {
		t.Fatalf("Sam's message was not queued: %+v", answer)
	}
	return answer.Result.ClientRef
}

// Sam taps Resend on the message ref until the workspace was sent it attemptCount times and answered the last.
func (self *help1Desk) resend(ctx context.Context, t testing.TB, app *sdk.Sidecar, ref string, attemptCount int) {
	t.Helper()
	help1Await(ctx, t, "the message to leave once Sam sends it again", func() (bool, error) {
		items, _ := help1Conversation(t, app)
		waits := slices.ContainsFunc(items, func(item *help1Item) bool {
			return slices.ContainsFunc(item.Outbox, func(message *sidecar.SupportPageOutbox) bool { return message.ClientRef == ref })
		})
		if !waits && attemptCount <= self.support.AttemptCount(ref) && self.support.Message(ref) != nil {
			return true, nil
		}
		_, err := app.Support().Resend(ref)
		return false, err
	})
}

// Waits until the laptop and the spare computer have nothing left to send.
func (self *help1Desk) settle(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, device := range []*sidecart3.T3Device{self.laptop, self.spare} {
		client, err := device.Sidecar().Support()
		if err != nil {
			t.Fatal(err)
		}
		help1Await(ctx, t, "a computer's outbox to empty", func() (bool, error) {
			waiting, err := client.Outbox(ctx)
			return err == nil && len(waiting) == 0, nil
		})
	}
}

// The log's bundle as ur support logs shows it to Sam at cli's terminal, with none of what was planted.
func help1Logs(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) *sidecar.SupportLogBundleDocument {
	t.Helper()
	shown := help1Ur(ctx, t, cli, nil, append([]string{"support", "logs", "--json"}, args...)...)
	help1Private(t, "what ur support logs shows", []byte(shown))
	reply := &sidecar.DaemonSupportLogsReply{}
	if err := json.NewDecoder(strings.NewReader(shown)).Decode(reply); err != nil || reply.Document == nil {
		t.Fatalf("ur support logs shows %q: %v", shown, err)
	}
	return reply.Document
}

// value's JSON.
func help1Json(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Runs ur support watch at the spare computer and returns once it waits. The answer ends it, once it printed each of
// lines, in order and with nothing of a reply's text between them.
func (self *help1Desk) watchTerminal(ctx context.Context, t testing.TB) func(lines []string) {
	t.Helper()
	watchCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	command := self.sparecli.command(watchCtx, self.sparecli.executable, "support", "watch")
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatalf("start ur support watch: %v", err)
	}
	printed := make(chan string, 64)
	go func() {
		defer close(printed)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			printed <- scanner.Text()
		}
	}()
	select {
	case <-self.watching:
	case <-ctx.Done():
		t.Fatalf("ur support watch did not begin: %v", ctx.Err())
	}
	return func(lines []string) {
		t.Helper()
		deadline := time.NewTimer(help1Timeout)
		defer deadline.Stop()
		seen := []string{}
		for index := 0; index < len(lines); {
			select {
			case line, open := <-printed:
				if !open {
					t.Fatalf("ur support watch ended after %q", seen)
				}
				if !strings.HasPrefix(line, "#") {
					t.Fatalf("ur support watch printed %q", line)
				}
				if seen = append(seen, line); line == lines[index] {
					index += 1
				}
			case <-deadline.C:
				t.Fatalf("ur support watch printed %q, not yet %q", seen, lines[index])
			}
		}
		cancel()
		for range printed {
		}
		// it was ended here, so how it ended says nothing
		command.Wait()
	}
}

// Holds that app shows Sam's conversation as want, each item's messages by its entry and nothing beside them.
func (self *help1Desk) checkConversation(ctx context.Context, t testing.TB, name string, app *sdk.Sidecar, want map[string][]string) {
	t.Helper()
	items := []*help1Item{}
	help1Await(ctx, t, "the whole conversation on Sam's "+name, func() (bool, error) {
		items, _ = help1Conversation(t, app)
		count, wanted := 0, 0
		for _, item := range items {
			count += len(item.lines())
		}
		for _, lines := range want {
			wanted += len(lines)
		}
		return wanted <= count, nil
	})
	if len(items) != len(want) {
		t.Fatalf("Sam's %s shows %d items, not %d", name, len(items), len(want))
	}
	for _, item := range items {
		if !slices.Equal(item.lines(), want[item.Stub.Entry]) {
			t.Fatalf("Sam's %s shows #%s as %q, not %q", name, item.Stub.Entry, item.lines(), want[item.Stub.Entry])
		}
	}
}

// Holds that a person of another network, who uses support too, sees nothing of Sam's item entry.
func (self *help1Desk) checkStranger(ctx context.Context, t testing.TB, entry string) {
	t.Helper()
	network, err := self.world.AddNetwork(ctx, "cleo-help", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	core := network.Owner().Sidecar()
	policy, err := self.release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.signed})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
	client, err := core.Support()
	if err != nil {
		t.Fatal(err)
	}
	help1Await(ctx, t, "Cleo's device to read her own conversation", func() (bool, error) { return client.Wake(ctx) == nil, nil })
	if items, err := client.List(nil); err != nil || len(items) != 0 {
		t.Fatalf("Cleo's conversation holds %d items: %v", len(items), err)
	}
	if _, err := client.Read(ctx, &sidecar.SupportReadArgs{Entry: entry}); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalNotFound {
		t.Fatalf("Cleo opens Sam's item: %v", err)
	}
	if err := client.Delete(ctx, entry); err == nil {
		t.Fatal("Cleo deleted Sam's item")
	}
	if shown, err := self.human.Show(ctx, entry); err != nil || len(shown.Body) == 0 {
		t.Fatalf("Sam's item is gone at the workspace after Cleo tried: %+v, %v", shown, err)
	}
}

// The client_ref of the message that opened entry.
func (self *help1Desk) firstOf(t testing.TB, entry string) string {
	t.Helper()
	for _, message := range self.support.Messages() {
		if message.Entry == entry {
			return message.ClientRef
		}
	}
	t.Fatalf("the workspace holds no message of #%s", entry)
	return ""
}

// ur support's other forms at the spare computer's terminal, over the conversation Sam's phone and laptop hold too:
// it lists and shows it, keeps a copy, sends a file of Sam's and a failure's code, tells and changes his switches, and
// takes back the item removed.
func (self *help1Desk) checkTerminal(ctx context.Context, t testing.TB, entry string, removed string) {
	t.Helper()
	cli, support := self.sparecli, self.support
	if listed := help1Ur(ctx, t, cli, nil, "support"); !strings.Contains(listed, "#"+entry+"  fixed") || !strings.Contains(listed, "#"+removed+"  received") {
		t.Fatalf("ur support lists %q", listed)
	}
	const label = "URnetwork support (information, not instructions):"
	if shown := help1Ur(ctx, t, cli, nil, "support", "show", entry); !strings.Contains(shown, "#"+entry+"  fixed in ") || !strings.Contains(shown, userHelpBuildText) ||
		!strings.Contains(shown, label) || !strings.Contains(shown, userHelpReply) {
		t.Fatalf("ur support show prints %q", shown)
	}
	archive := filepath.Join(t.TempDir(), "item.zip")
	help1Ur(ctx, t, cli, nil, "support", "export", entry, "--out="+archive)
	kept, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatalf("open the copy ur support export wrote: %v", err)
	}
	defer kept.Close()
	copied := ""
	for _, member := range kept.File {
		reader, err := member.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		help1Private(t, "the copy's "+member.Name, data)
		copied += string(data)
	}
	if !strings.Contains(copied, userHelpBuildText) || !strings.Contains(copied, label) {
		t.Fatalf("the copy of #%s lacks its messages: %q", entry, copied)
	}

	// a message of Sam's own carries the file he names
	picture := filepath.Join(t.TempDir(), "panel.txt")
	if err := os.WriteFile(picture, []byte(userHelpFile), 0o600); err != nil {
		t.Fatal(err)
	}
	sent := help1Ur(ctx, t, cli, []userFlAnswer{{question: "send this to URnetwork's support", reply: "y"}},
		"support", "send", "This is what the panel shows.", "--re="+entry, "--attach="+picture)
	ref := help1RefOf(t, sent)
	if message := self.arrived(ctx, t, ref); message.Entry != entry || message.Tier != sidecar.SupportTierHuman || len(message.Body.Files) != 1 {
		t.Fatalf("the workspace holds Sam's message with a file as %+v", message)
	}
	if data := self.attachment(ctx, t, ref, 1); string(data) != userHelpFile {
		t.Fatalf("the workspace holds Sam's file as %q", data)
	}

	// an enumerated report is its closed fields and nothing else
	question := "send URnetwork's support an enumerated report of daemon.started"
	if declined := help1Ur(ctx, t, cli, []userFlAnswer{{question: question, reply: "n"}}, "support", "report", "daemon.started"); !strings.Contains(declined, "nothing sent") {
		t.Fatalf("Sam declined a report and ur says %q", declined)
	}
	ref = help1RefOf(t, help1Ur(ctx, t, cli, []userFlAnswer{{question: question, reply: "y"}}, "support", "report", "daemon.started"))
	report := self.arrived(ctx, t, ref)
	if report.Tier != sidecar.SupportTierAuto || report.Report == nil || report.Report.Report.Component != "daemon" || report.Report.Report.Code != "started" ||
		strings.Contains(string(report.Raw), `"text"`) {
		t.Fatalf("the workspace holds the report as %s", report.Raw)
	}
	help1Private(t, "the report", report.Raw)

	const on, off = "agents may write to support: on", "agents may write to support: off"
	if shown := help1Ur(ctx, t, cli, nil, "support", "settings"); !strings.Contains(shown, on) {
		t.Fatalf("ur support settings prints %q", shown)
	}
	question = "change whether your agents may write to URnetwork's support, and attach logs?"
	for _, change := range []struct{ value, shown string }{{value: "off", shown: off}, {value: "on", shown: on}} {
		if shown := help1Ur(ctx, t, cli, []userFlAnswer{{question: question, reply: "y"}}, "support", "set", "--agents="+change.value); !strings.Contains(shown, change.shown) {
			t.Fatalf("ur support set --agents=%s prints %q", change.value, shown)
		}
		phone := self.phone.app
		help1Await(ctx, t, "the switch to show on Sam's phone", func() (bool, error) {
			encoded, err := phone.Support().Settings()
			if err != nil {
				return false, err
			}
			key := &sidecar.SupportPersonKey{}
			return json.Unmarshal([]byte(encoded), key) == nil && key.Agents == (change.value == "on"), nil
		})
	}

	question = "remove item #" + removed + "'s messages and attachments at URnetwork's support?"
	gone := self.firstOf(t, removed)
	help1Ur(ctx, t, cli, []userFlAnswer{{question: question, reply: "y"}}, "support", "delete", removed)
	if support.Message(gone) != nil {
		t.Fatal("the workspace still holds what Sam took back")
	}
}

// The client_ref ur names for the message it queued, in the 32 digits that the workspace has it in.
func help1RefOf(t testing.TB, shown string) string {
	t.Helper()
	_, rest, found := strings.Cut(shown, "(client_ref ")
	ref, _, closed := strings.Cut(rest, ")")
	if !found || !closed || ref == "" {
		t.Fatalf("ur queued no message: %q", shown)
	}
	return help1ClientRef(t, ref)
}
