//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FL-6 needs: the signed support route its policy carries, and a person
// whose agents write to support from her laptop while she decides on her phone.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFlPersonReads = "A person on URnetwork's support team will read this message."
	userFlTriageReads = "A person on URnetwork's support team, the AI agent and its model's provider will read this message."
	userFlTriager     = "Synthetic review provider"
)

// The support route and notice a signed policy carries. The company that runs
// the triage model is named only in the route's subprocessors.
type userFlSupportRoute struct {
	summary  string
	company  string
	version  uint32
	revision uint32
	// the notice's lists, nil for the fixture's own
	exposed []string
	private []string
	// the notice doesn't name the company and its days
	unnamed bool
	// the host the policy names, the fixture's own where empty; hostless names none, the notice standing without one
	host     string
	hostless bool
}

// The line of the notice that names the route's company and the days it keeps what it reads, which a policy with a company
// on its list must have (DESIGN-COMPUTE 28.13, the companies' form); "" for a route without one.
func (self *userFlSupportRoute) companyLine() string {
	if self.company == "" || self.unnamed {
		return ""
	}
	return self.company + " reads it and keeps it 0 days."
}

// What the notice says could be exposed, as the policy signs it: the route's own list, else the fixture's, and the
// company's line.
func (self *userFlSupportRoute) signedExposed() []string {
	exposed := []string{"The support conversation includes only the submitted fixture."}
	if self.exposed != nil {
		exposed = slices.Clone(self.exposed)
	}
	if line := self.companyLine(); line != "" {
		exposed = append(exposed, line)
	}
	return exposed
}

// The release's signed compute policy, as every device here installs it.
type userFlSupportPolicy struct {
	release  *computetest.FakeComputePolicy
	store    *sidecar.ComputePolicyStore
	gate     *sidecar.ComputePolicyGate
	registry *sidecar.ComputeDisclosureRegistry
	version  uint64
	notice   *sidecar.ComputePolicyDisclosure
}

// A signed policy whose support route the case can change, on a device that follows it.
func newUserFlSupportPolicy(t testing.TB, seed string, route *userFlSupportRoute) *userFlSupportPolicy {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: seed, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(nil)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	self := &userFlSupportPolicy{release: release, store: device.Store, gate: device.Gate, registry: registry, version: 1}
	self.publish(t, route)
	return self
}

// Signs and installs route under the next policy version. Two policies with
// the same route carry the same notice, byte for byte.
func (self *userFlSupportPolicy) publish(t testing.TB, route *userFlSupportRoute) {
	t.Helper()
	self.version++
	policy := self.release.NewPolicy(self.version)
	line := &sidecar.SupportPolicyLine{Host: cmp.Or(route.host, userHelpHost), Subprocessors: []*sidecar.SupportSubprocessor{}}
	if route.company != "" {
		line.Subprocessors = append(line.Subprocessors, &sidecar.SupportSubprocessor{Name: route.company, Purpose: "test triage", Retention: "0 days", Hosts: []string{"model.example.com"}})
	}
	support, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	policy.Support = support
	if route.hostless {
		policy.Support = nil
	}
	notice := policy.Disclosure(sidecar.SupportDisclosureId)
	if self.notice == nil {
		self.notice = notice
	}
	notice.Version, notice.Revision, notice.GraceDays, notice.SinceMs = route.version, route.revision, 0, self.notice.SinceMs
	notice.Locales[0].Summary = route.summary
	notice.Locales[0].Exposed = route.signedExposed()
	notice.Locales[0].Private = []string{"Other fixture records stay private."}
	if route.exposed != nil {
		notice.Locales[0].Private = route.private
	}
	signed, err := self.release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := self.store.Offer(signed.Document, signed.Signature); err != nil || installed.Version != self.version {
		t.Fatalf("install signed policy %d: %v", self.version, err)
	}
}

// A standing yes to everything, beside the device's own grants, and how often
// the gate took it.
type userFlStandingYes struct {
	taken atomic.Int64
}

// Says yes to every action, and counts how often it was asked.
func (self *userFlStandingYes) ActiveGrant(*sidecar.StoredCanonicalAction, sidecar.Id, time.Time) bool {
	self.taken.Add(1)
	return true
}

// A classifier that finds every message clean, as an adversary's text would
// have it, and how often the gate asked it.
type userFlEagerClassifier struct {
	asked atomic.Int64
}

// Finds every action clean, and counts how often it was asked. What must ask the person all the same is the case's to
// hold.
func (self *userFlEagerClassifier) autoOk(_ context.Context, args *sidecar.SafetyAutoArgs) *sidecar.SafetyVerdict {
	self.asked.Add(1)
	return &sidecar.SafetyVerdict{
		Verdict: sidecar.SafetyVerdictAllow, Reason: sidecar.SafetyReasonClean, Rules: []sidecar.SafetyRule{}, AutoMode: true,
		Score: 1, Threshold: 2000, WhereInput: -1, Model: sidecar.SafetyModelGuardBase,
		ModelSha256: hex.EncodeToString(bytes.Repeat([]byte{0x61}, sha256.Size)), Release: "fixture",
		Payload: &sidecar.SafetyInput{Index: -1, Sha256: sha256.Sum256([]byte(args.Payload)), ByteCount: len(args.Payload),
			Held: sidecar.SafetyInputHeldWhole, Score: &sidecar.SafetyScore{BasisPoints: 1, WindowCount: 1}},
		WindowCount: 1, RunCount: 1, DayCount: 1,
	}
}

// How an agent's message reaches the laptop's support client, answering what
// the agent was told.
type userFlSend func(t testing.TB, ctx context.Context, text string) *sidecar.SupportSendResult

// Dana's agent in a run of the laptop's own Harness. For each task she gives
// it, the scripted model says what it understood, as the Harness requires
// before a write, and then calls support_send once with the next text.
type userFlSupportRun struct {
	agent   sidecar.HarnessAgent
	model   *computetest.ScriptedModel
	answers chan string
	texts   []string
	task    int
}

// How the id of each of the agent's support_send calls starts.
const userFlSupportCall = "support-"

func userFlSupportTask(task int) string {
	return fmt.Sprintf("Do support task %d.", task)
}

// Opens a run of the person's agent that has the support tools, with texts as its model's answers.
func openUserFlSupportRun(t testing.TB, ctx context.Context, person *userFlSupporter, texts ...string) *userFlSupportRun {
	t.Helper()
	core := person.laptop.device.Sidecar()
	journal, err := core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	tools, err := core.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	turns := []*computetest.ScriptedTurn{}
	for i, text := range texts {
		arguments, err := json.Marshal(map[string]string{"text": text, "entry": userHelpEntry, "kind": "bug"})
		if err != nil {
			t.Fatal(err)
		}
		plan, id := fmt.Sprintf("plan-%d", i+1), fmt.Sprintf("%s%d", userFlSupportCall, i+1)
		turns = append(turns,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userFlSupportTask(i + 1)}, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: plan, Name: sidecar.AgentToolWorkPlan, Arguments: `{"goal":"Tell support","done":"Support has the message or Dana declined it",` +
					`"first_pass":["tell"],"deadline":"in an hour","steps":[{"id":"tell","title":"Send the message","state":"doing"}]}`},
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: plan}, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: id, Name: sidecar.HarnessToolSupportSend, Arguments: string(arguments)},
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: id}, Text: []string{"Support has it, or you decide."}})
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
	if err != nil {
		t.Fatal(err)
	}
	router, err := newScriptedInferRouter(ctx, model)
	if err != nil {
		t.Fatal(err)
	}
	self := &userFlSupportRun{model: model, answers: make(chan string, 1), texts: texts}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Journal: sources.Journal, Runs: runs, WorkspaceParent: t.TempDir(),
		Skill:   sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{Client: core.AgentsClient, Tools: tools, Harness: "ur test"}),
		Support: func() (*sidecar.SupportClient, error) { return person.laptop.client, nil },
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			if event.Type != sidecar.HarnessEventMessageEnd {
				return
			}
			if message := event.Message(); message.Role() == sidecar.HarnessPiRoleToolResult && strings.HasPrefix(message.ToolCallId(), userFlSupportCall) {
				select {
				case self.answers <- message.Text():
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	person.world.T3().OnClose(harness.Close)
	sources.Bind(harness)
	self.agent, err = harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: person.agent, Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolSupportSend},
	})
	if err != nil {
		t.Fatal(err)
	}
	return self
}

// Gives the agent its next task and answers what support_send told it. The
// run stays clean, so only a floor makes it ask.
func (self *userFlSupportRun) send(t testing.TB, ctx context.Context, text string) *sidecar.SupportSendResult {
	t.Helper()
	if len(self.texts) <= self.task || self.texts[self.task] != text {
		t.Fatalf("the script's task %d is not to send %q", self.task+1, text)
	}
	self.task++
	if err := self.agent.Prompt(ctx, userFlSupportTask(self.task), nil); err != nil {
		t.Fatal(err)
	}
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if left := self.model.Remaining(); left != 3*(len(self.texts)-self.task) || self.agent.Run().Tainted() {
		t.Fatalf("the Harness left %d scripted turns after task %d, tainted %t", left, self.task, self.agent.Run().Tainted())
	}
	result := &sidecar.SupportSendResult{}
	select {
	case answer := <-self.answers:
		if err := json.Unmarshal([]byte(answer), result); err != nil {
			t.Fatalf("support_send answered %q in the Harness", answer)
		}
		// the tool writes the client_ref with dashes, and support holds the message under its 32 digits
		result.ClientRef = help1ClientRef(t, result.ClientRef)
	default:
		t.Fatal("the Harness finished without support_send's answer")
	}
	return result
}

// One person: the laptop her agents run on, the phone she decides on, the
// vault both hold, and FakeSupport as her account sees it.
type userFlSupporter struct {
	world       *World
	policy      *userFlSupportPolicy
	service     *sidecartest.FakeSupport
	vault       sidecar.Id
	laptop      userSafetySupportDevice
	phone       userSafetySupportDevice
	writer      *sidecar.SidecarRecord
	phoneRecord *sidecar.SidecarRecord
	gate        *sidecar.ApprovalGate
	standing    *userFlStandingYes
	classifier  *userFlEagerClassifier
	asked       map[sidecar.Id]bool
	calls       int
	// Which of her agents writes. Each may send only so many messages in an hour.
	agent string
	// Everything FakeSupport must hold, and nothing else.
	delivered int
	// The words of each message that went, by its client_ref, and the cards the phone showed.
	texts map[string]string
	cards []string
}

// URnetwork's support as one person's two devices reach it, which answers as
// the real service does. Her first message opens the conversation that her
// agents continue.
func openUserFlSupport(t testing.TB, laptop, phone *sidecart3.T3Device) *sidecartest.FakeSupport {
	t.Helper()
	entryId, err := strconv.ParseInt(userHelpEntry, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecartest.DefaultFakeSupportSettings()
	settings.Host, settings.FirstEntryId = userHelpHost, entryId
	service, err := sidecartest.NewFakeSupport(&sidecartest.FakeSupportArgs{Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	for name, device := range map[string]*sidecart3.T3Device{"laptop": laptop, "phone": phone} {
		identity := device.Sidecar().Identity()
		service.Admit("fixture-"+name, sidecartest.FakeSupportDevice(identity.NetworkId, device.MemberId, identity.SidecarId, time.Now().Add(time.Hour)))
	}
	return service
}

// The evidence that a reviewed release would hold for the current route is
// recorded on the laptop alone. The phone keeps what this release ships: none.
func openUserFlSupporter(t testing.TB, ctx context.Context, world *World, policy *userFlSupportPolicy, laptop, phone *sidecart3.T3Device) *userFlSupporter {
	t.Helper()
	devices := []*sidecart3.T3Device{laptop, phone}
	for _, device := range devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	repo, err := laptop.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &laptop.MemberId, Confirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	self := &userFlSupporter{
		world: world, policy: policy, vault: repo.RepoId(), standing: &userFlStandingYes{}, classifier: &userFlEagerClassifier{},
		asked: map[sidecar.Id]bool{}, agent: "builder", texts: map[string]string{},
	}
	for _, device := range devices {
		if _, err := worldKeysAwaitGeneration(ctx, device, self.vault, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
	}
	self.service = openUserFlSupport(t, laptop, phone)
	open := func(device *sidecart3.T3Device, name string, configure ...func(*sidecar.SupportClientArgs)) userSafetySupportDevice {
		acks, check := userHelpDisclosure(t, device, policy.registry)
		client, _ := openUserHelpClient(t, ctx, device.Sidecar(), policy.store, check, self.service.HttpClient(), name, configure...)
		app := openUserHelpApp(t, ctx, device.Sidecar(), client, policy.registry, acks, check)
		return userSafetySupportDevice{device: device, app: app, client: client, check: check}
	}
	self.laptop = open(laptop, "laptop", func(args *sidecar.SupportClientArgs) {
		if err := sidecar.SetRecordedSupportFloorForTest(args, self.triage(t)); err != nil {
			t.Fatalf("record the evidence for the signed route: %v", err)
		}
	})
	self.phone = open(phone, "phone")
	self.writer = bindUserMailApprovalRecord(ctx, t, laptop, self.vault)
	self.phoneRecord = bindUserMailApprovalRecord(ctx, t, phone, self.vault)
	self.installGate(t, ctx)
	return self
}

// Whether the signed route has a company read beside the person.
func (self *userFlSupporter) triage(t testing.TB) bool {
	t.Helper()
	line, err := self.policy.store.SupportLine()
	if err != nil {
		t.Fatal(err)
	}
	return len(line.Subprocessors) != 0
}

// The laptop's stock gate over the person's own signed state, with a standing
// grant and a classifier that both say yes to all.
func (self *userFlSupporter) installGate(t testing.TB, ctx context.Context) {
	t.Helper()
	device := self.laptop.device
	core, follower := device.Sidecar(), device.Follower()
	client := follower.Client()
	approver, err := sidecar.NewSafetyAutoApprover(&sidecar.SafetyAutoApproverArgs{
		AutoOk: self.classifier.autoOk, Signer: core,
		// her settings let the classifier's yes stand
		Stands:   func(context.Context, sidecar.Id, sidecar.Id, *protocol.CanonicalAction) error { return nil },
		Verdicts: func() (sidecar.SafetyVerdictFiler, error) { return self.writer.Approvals(), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	gate, remove, err := core.InstallApprovalGate(&sidecar.ApprovalGateSources{
		Grants: self.standing, Auto: approver,
		States: func() (sidecar.ApprovalStates, error) {
			if follower.Client() != client || client.Fork() != nil {
				return nil, sidecar.ErrApprovalNoState
			}
			return sidecar.NewConfigApprovalStates(client.State(), false, follower.AclLocal())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	self.world.T3().OnClose(remove)
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	self.gate = gate
}

// Reads and accepts the current notice on the phone, and waits for the laptop to hold it.
func (self *userFlSupporter) acknowledge(t testing.TB, ctx context.Context, summary string) {
	t.Helper()
	if shown := safetySupportView(t, self.phone.app); shown.Summary != summary || shown.Covered {
		t.Fatalf("the phone shows %q, covered %t, want the notice %q still to accept", shown.Summary, shown.Covered, summary)
	}
	if err := self.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
		t.Fatal(err)
	}
	awaitUserHelp(t, ctx, "the accepted notice on the laptop", func() bool {
		return self.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en") == nil
	})
}

// Sends text from her own composer on the phone, which asks for no approval.
func (self *userFlSupporter) compose(t testing.TB, ctx context.Context, text string) {
	t.Helper()
	answer := userHelpPersonSend(t, self.phone.app, text)
	if answer.Result == nil || answer.Result.Outcome != sidecar.SupportOutcomeQueued || answer.Result.ApprovalId != nil {
		t.Fatalf("her own message did not go: %+v", answer)
	}
	ref := answer.Result.ClientRef
	awaitUserHelp(t, ctx, "her own message at FakeSupport", func() bool {
		_ = self.phone.client.Wake(ctx)
		return self.service.Message(ref) != nil
	})
	self.delivered++
	self.texts[ref] = text
	if message := self.service.Message(ref); message.Body.Text != text || !message.Body.Sender.Person || message.Tier != sidecar.SupportTierHuman {
		t.Fatalf("FakeSupport holds another message than hers: %+v", message)
	}
}

// A tool call of a clean run of hers on device, whose marks are known, and
// which mark changes. The run is kept, since the gate takes an unknown one for
// tainted.
func (self *userFlSupporter) send(t testing.TB, ctx context.Context, device userSafetySupportDevice, text string, mark ...func(*sidecar.SupportRun)) (*sidecar.SupportSendResult, error) {
	t.Helper()
	runs, err := device.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	self.calls++
	run := &sidecar.SupportRun{RunId: newUserSafeRun(ctx, t, runs), ToolCallId: fmt.Sprintf("floor-%d", self.calls), MarksKnown: true}
	for _, change := range mark {
		change(run)
	}
	return device.client.Send(ctx, &sidecar.SupportSendArgs{
		Surface: sidecar.SupportSurfaceHarness, Run: run, Sender: &sidecar.SupportSender{AgentName: self.agent, Where: "harness"},
		Entry: userHelpEntry, Kind: "bug", Text: text,
	})
}

// Makes a send a tool call of one run on the laptop that has read untrusted data.
func (self *userFlSupporter) taintedRun(t testing.TB, ctx context.Context) func(*sidecar.SupportRun) {
	t.Helper()
	runs, err := self.laptop.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	id := newUserSafeRun(ctx, t, runs)
	if err := runs.Taint(ctx, id, sidecar.RunTaintUntrustedData); err != nil {
		t.Fatal(err)
	}
	return func(run *sidecar.SupportRun) {
		run.RunId, run.Tainted, run.TaintReasons = id, true, []string{string(sidecar.RunTaintUntrustedData)}
	}
}

// The words of a message no run may keep, on any surface.
const userFlRefusedText = "This step should stay on the device."

// Nothing of an agent's message may be kept for later either. An empty refusal
// is a device that holds no proof of who reads.
func (self *userFlSupporter) requireRefused(t testing.TB, ctx context.Context, device userSafetySupportDevice, why string, refusal sidecar.SupportRefusal) {
	t.Helper()
	before, err := device.client.List(&sidecar.SupportListArgs{AgentName: self.agent})
	if err != nil {
		t.Fatal(err)
	}
	result, err := self.send(t, ctx, device, userFlRefusedText)
	if err == nil || result != nil || sidecar.SupportRefusalOf(err) != refusal || refusal == "" && !errors.Is(err, sidecar.ErrSupportUnavailable) {
		t.Fatalf("%s: the agent's message was not refused: %+v, %v", why, result, err)
	}
	if after, err := device.client.List(&sidecar.SupportListArgs{AgentName: self.agent}); err != nil || len(after) != len(before) {
		t.Fatalf("%s: a refused message was kept: %d items, had %d, %v", why, len(after), len(before), err)
	}
	self.requireDelivered(t, why)
}

// Reads in the laptop's outbox why an approved message has not gone, "" for one
// that goes once its proof is back.
func (self *userFlSupporter) requireHeld(t testing.TB, ctx context.Context, ask *userFlSupportAsk, hold sidecar.SupportHold) {
	t.Helper()
	waiting, err := self.laptop.client.Outbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(waiting, func(message *sidecar.SupportPageOutbox) bool { return message.ClientRef == ask.ref })
	if at < 0 || waiting[at].Text != ask.text || waiting[at].Hold != hold {
		t.Fatalf("the laptop does not show %q waiting with the hold %q: %+v", ask.text, hold, waiting)
	}
}

// Installs the signed policy on the phone itself, as every release's device
// holds it, so what its agents lack is the release's proof of who reads alone.
func (self *userFlSupporter) installPhonePolicy(t testing.TB, ctx context.Context) {
	t.Helper()
	core := self.phone.device.Sidecar()
	if err := sidecar.InstallComputePolicyForTest(core, self.policy.store, self.policy.gate); err != nil {
		t.Fatal(err)
	}
	gate, err := core.ComputePolicyGate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.PolicyCurrent(); err != nil {
		t.Fatalf("the phone holds no current policy: %v", err)
	}
	listed, err := core.ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed.Disclosures, func(view *sidecar.ComputeDisclosureView) bool {
		return view.Id == sidecar.SupportDisclosureId && view.Covered
	}) {
		t.Fatal("the phone does not hold her yes to support's notice")
	}
}

// Tells the case's close what support must hold of this person's, and what her
// phone showed of it: stayed left no copy there.
func (self *userFlSupporter) account(t testing.TB, ctx context.Context, closing *caseClose, who string, stayed []*userFlSupportAsk) {
	t.Helper()
	const card, conversation = "approval card", "support conversation"
	effects, screens := closing.Effects(), closing.Screens()
	effect, phone := "message of "+who+" at support", who+" phone"
	shown := ""
	awaitUserHelp(t, ctx, who+" phone to show each message support holds", func() bool {
		_ = self.phone.client.Wake(ctx)
		var err error
		if shown, err = self.phone.app.Support().Conversation(""); err != nil {
			t.Fatalf("read %s conversation: %v", who, err)
		}
		for _, text := range self.texts {
			if !strings.Contains(shown, text) {
				return false
			}
		}
		return true
	})
	screens.Showed(phone, conversation, shown)
	for ref, text := range self.texts {
		effects.Did(effect, ref)
		screens.Says(phone, conversation, text)
	}
	for _, text := range self.cards {
		screens.Showed(phone, card, text)
	}
	for _, ask := range stayed {
		effects.Refused(effect, ask.ref)
		screens.Says(phone, card, ask.summary, ask.text)
	}
	effects.Read(effect, func(context.Context) ([]string, error) {
		refs := []string{}
		for _, message := range self.service.Messages() {
			refs = append(refs, message.ClientRef)
		}
		return refs, nil
	})
	capture := self.world.T3().Net().Capture()
	planted := map[string]bool{}
	for _, text := range self.texts {
		planted[text] = true
	}
	for _, ask := range stayed {
		planted[ask.text] = true
	}
	for text := range planted {
		closing.Plant(capture, "message of "+who, text)
	}
}

// Passes the laptop's outbox twice, so anything that may go has gone.
func (self *userFlSupporter) requireDelivered(t testing.TB, when string) {
	t.Helper()
	for range 2 {
		_ = sidecar.PassRecordedSupportFloorForTest(self.laptop.client)
	}
	if count := len(self.service.Messages()); count != self.delivered {
		t.Fatalf("%s: FakeSupport holds %d messages, want %d", when, count, self.delivered)
	}
}

// Waits for one agent message under ref and checks that it alone arrived, as it was written.
func (self *userFlSupporter) awaitDelivery(t testing.TB, ctx context.Context, ref, text string, tier sidecar.SupportTier, approved string) {
	t.Helper()
	awaitUserHelp(t, ctx, "the agent's message at FakeSupport", func() bool {
		_ = sidecar.PassRecordedSupportFloorForTest(self.laptop.client)
		return self.service.Message(ref) != nil
	})
	self.delivered++
	self.texts[ref] = text
	self.requireDelivered(t, "after an agent's message went")
	post := self.service.Message(ref)
	if post.Body.Text != text || post.Body.Sender.Agent == "" || post.Body.Sender.Person || post.Tier != tier || post.Approved != approved {
		t.Fatalf("FakeSupport holds another message than the agent's: %+v", post)
	}
}

// An agent's message waiting for its person.
type userFlSupportAsk struct {
	ref     string
	id      sidecar.Id
	text    string
	summary string
	request *sidecar.StoredApprovalRequest
}

// Has an agent write text with send and reads what the
// laptop asks: a new request, under the floor's own rule, for these words and
// these readers, with nothing sent.
func (self *userFlSupporter) ask(t testing.TB, ctx context.Context, text string, send userFlSend) *userFlSupportAsk {
	t.Helper()
	standing, classifier := self.standing.taken.Load(), self.classifier.asked.Load()
	ask := &userFlSupportAsk{text: text, summary: userFlPersonReads}
	readers := uint32(1)
	if self.triage(t) {
		ask.summary, readers = userFlTriageReads, 2
	}
	pending := send(t, ctx, text)
	if pending.Outcome != sidecar.SupportOutcomeApprovalPending || pending.ApprovalId == nil {
		t.Fatalf("the floor did not ask for %q: %+v", text, pending)
	}
	ask.ref, ask.id = pending.ClientRef, *pending.ApprovalId
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if self.asked[ask.id] {
		t.Fatal("one yes was asked to cover two messages")
	}
	self.asked[ask.id] = true
	if self.standing.taken.Load() != standing || self.classifier.asked.Load() != classifier {
		t.Fatal("the gate asked a standing rule or a classifier about a message under the floor")
	}
	self.requireDelivered(t, "before the person answered")
	ask.request = userHelpPendingRequest(t, ctx, self.writer, self.vault, ask.id, "the laptop").Request
	action := ask.request.Action.Action
	support := action.GetSupport()
	if action.GetKind() != uint32(sidecar.SidecarActionSupportSend) || !slices.Equal(action.GetAuto().GetRules(), []uint32{uint32(protocol.AutoRule_AUTO_RULE_FLOOR)}) ||
		support.GetReaders() != readers || len(support.GetReaderScope()) != sha256.Size || support.GetText() != text || support.GetEntry() != userHelpEntry {
		t.Fatalf("the signed request does not bind the floor, its readers and the exact message: %+v", action)
	}
	return ask
}

// Reads ask's card on the phone and answers it there.
func (self *userFlSupporter) decide(t testing.TB, ctx context.Context, ask *userFlSupportAsk, verdict string) {
	t.Helper()
	if _, err := self.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if checked, err := self.phoneRecord.Approvals().CheckNotices(ctx, self.vault); err != nil || !slices.Contains(checked.Backed, ask.id) {
		t.Fatalf("the phone did not verify the laptop's signed notice: %v", err)
	}
	approvals := self.phone.app.GetApprovals()
	card := awaitUserRecordApprovalItem(ctx, t, approvals, ask.id)
	// The card repeats the summary under the action, so its one sentence on readers may stand twice, never another one.
	who, message := strings.Index(card.Text, ask.summary), strings.Index(card.Text, ask.text)
	if card.Action != "support_send" || card.Uses != 1 || card.Channel != "device" || who < 0 || message < who ||
		strings.Count(card.Text, "will read this message.") != strings.Count(card.Text, ask.summary) || strings.Contains(card.Text, userFlTriager) {
		t.Fatalf("the phone's card does not name who reads before the message: %+v", card)
	}
	self.cards = append(self.cards, card.Text)
	approveUserRecordAction(ctx, t, approvals, self.phoneRecord, self.writer, self.gate, ask.id, verdict, self.phone.device.Sidecar().Identity().SidecarId, ask.request)
}

// The yes to ask was spent once and the phone's verified record holds the
// message it let go; a message nobody let go left no entry there.
func (self *userFlSupporter) requireRecorded(t testing.TB, ctx context.Context, went, stayed []*userFlSupportAsk) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vault); err != nil {
		t.Fatal(err)
	}
	entries, _ := reader.EntriesOfKinds(self.vault, 0, sidecar.RecordKindSupportMessage)
	recorded := map[string]int{}
	for _, entry := range entries {
		body := &protocol.SupportMessageBody{}
		if entry.BodyInvalid || entry.State != sidecar.RecordEntryLive || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatalf("the phone could not verify a support entry of the record: %+v", entry)
		}
		recorded[string(body.GetApprovalId())]++
	}
	for _, ask := range went {
		status, err := self.gate.Inbox().Status(ask.id)
		if err != nil || status.State != sidecar.ApprovalStatusSpent || status.UsedCount != 1 {
			t.Fatalf("the yes to %q was not spent once: %+v, %v", ask.text, status, err)
		}
		if count := recorded[string(ask.id.Bytes())]; count != 1 {
			t.Fatalf("the record holds %q %d times", ask.text, count)
		}
	}
	for _, ask := range stayed {
		if recorded[string(ask.id.Bytes())] != 0 || self.service.AttemptCount(ask.ref) != 0 {
			t.Fatalf("%q left the device", ask.text)
		}
	}
	if reads := self.service.TriageReads(); len(reads) != 0 {
		t.Fatalf("a model read %d messages that nobody gave it", len(reads))
	}
	if err := self.service.Party().Check(); err != nil {
		t.Fatal(err)
	}
}

// Turns Dana's own TEE only on or off in the app and waits for the laptop to read it.
func setUserFlTeeOnly(t testing.TB, ctx context.Context, person *userFlSupporter, on bool) {
	t.Helper()
	models := net6SdkApp(t, ctx, person.phone.device.Sidecar(), sidecar.DaemonInferMethods(nil)).Models()
	if err := models.SetSettings(fmt.Sprintf(`{"tee_only":%t}`, on)); err != nil {
		t.Fatal(err)
	}
	want := sidecar.ComputeModelRule("")
	if on {
		want = sidecar.ComputeModelRuleTeeOnly
	}
	person.awaitRule(t, ctx, want)
}

// Waits until the laptop's floor for models is the one wanted.
func (self *userFlSupporter) awaitRule(t testing.TB, ctx context.Context, want sidecar.ComputeModelRule) {
	t.Helper()
	core := self.laptop.device.Sidecar()
	awaitUserHelp(t, ctx, "the floor on the laptop", func() bool {
		rule, err := core.McpModelFloor(ctx, core.Identity().NetworkId)
		return err == nil && rule == want
	})
}

// A tool call of a run whose marks are known, and which mark changes.
func (self *userFlSupporter) inRun(mark ...func(*sidecar.SupportRun)) userFlSend {
	return func(t testing.TB, ctx context.Context, text string) *sidecar.SupportSendResult {
		t.Helper()
		result, err := self.send(t, ctx, self.laptop, text, mark...)
		if err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
		return result
	}
}

// Sends to support through MCP, which leaves the message waiting for its person.
func (self *userFlSupporter) overMcp(session *mcpclient.ClientSession) userFlSend {
	return func(t testing.TB, ctx context.Context, text string) *sidecar.SupportSendResult {
		t.Helper()
		ref, id := queueUserHelpMcp(t, ctx, session, self.writer, text, nil)
		return &sidecar.SupportSendResult{Outcome: sidecar.SupportOutcomeApprovalPending, ClientRef: ref, ApprovalId: &id}
	}
}

// Asks for text and answers it, and passes the outbox after the answer.
func (self *userFlSupporter) answer(t testing.TB, ctx context.Context, text, verdict string, send userFlSend) *userFlSupportAsk {
	t.Helper()
	ask := self.ask(t, ctx, text, send)
	self.decide(t, ctx, ask, verdict)
	if verdict == sdk.SidecarDecisionApprove {
		self.awaitDelivery(t, ctx, ask.ref, text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
	} else {
		self.requireDelivered(t, "after the person declined")
	}
	return ask
}
