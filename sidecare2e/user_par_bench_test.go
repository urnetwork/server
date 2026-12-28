//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-16's bench host: the private fixtures, checkers and scripted models the harness bench measures, each trial a real
// run of the native Harness in a closed vault of its own, on a simulated clock.
//
//	trial    one task under one arm of one setting, a new agent in a new workspace. Its files and its words are the
//	         checker's evidence, its signed record the bench's
//	time     a model's turn, a tool's run and a person's answer take the times the fixture gives them, and only they
//	         move the clock, so a trial's wall time and critical path are exact
//	models   strong makes its independent calls in one response, single makes one call a turn, and weak does worse when
//	         a result comes later: it guesses what it asked, and gives up on what it sent
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

// The fixtures' tools, and the time and money each part of a trial takes.
const (
	par16SendTool  = "fixture_send"
	par16BuildTool = "fixture_build"
	// it only reads, so the folder's listing needn't wait for it
	par16Check  = "grep -r TODO ."
	par16Checks = "The checks pass."
	par16Mentor = "local-mentor-off"
	// what a person takes to answer, and what the build and the checks take, longer than the 30 s a call holds its agent
	par16PersonTime = time.Minute
	par16BuildTime  = 75 * time.Second
	// a helper ends during a turn of strong and weak, which then hear of both at once
	par16ChildTime = 3 * time.Second
	// longer than any trial takes, so one that stalls says what it still waited for
	par16TrialLimit = 6 * time.Hour

	par16WorkerPrice = 3_000_000
	par16MentorPrice = 9_000_000
)

// How a scripted model works.
type par16Style string

// The four scripted models.
const (
	par16Strong par16Style = "strong"
	par16Single par16Style = "single"
	par16Weak   par16Style = "weak"
	// single's next version, which drops a note when it is reminded to batch
	par16Reminded par16Style = "reminded"
)

// The time a model takes over one turn.
func (self par16Style) turnTime() time.Duration {
	if self == par16Weak {
		return 25 * time.Second
	}
	return 2 * time.Second
}

// The switches of one arm.
type par16Arm struct {
	park, ask, jobs, push, remind, review bool
}

// The arm a request asks for: the measured switch alone moves, and the others stand where an unmeasured model has them.
func par16ArmOf(request harnessbench.ParallelRequest) par16Arm {
	arm := par16Arm{park: true, ask: true, jobs: true, push: true, remind: true}
	switch request.Setting {
	case "delayed_results":
		arm.park, arm.ask, arm.jobs, arm.push = request.Enabled, request.Enabled, request.Enabled, request.Enabled
	case "park_calls":
		arm.park = request.Enabled
	case "ask_and_continue":
		arm.ask = request.Enabled
	case "jobs":
		arm.jobs = request.Enabled
	case "push_child_answers":
		arm.push = request.Enabled
	case "batch_reminders":
		arm.remind = request.Enabled
	case "step_reviews":
		arm.review = request.Enabled
	}
	return arm
}

// The arm as the signed settings carry it.
func (self par16Arm) settings() *sidecar.HarnessModelSettings {
	of := func(on bool) sidecar.HarnessSwitch {
		if on {
			return sidecar.HarnessSwitchOn
		}
		return sidecar.HarnessSwitchOff
	}
	return &sidecar.HarnessModelSettings{MeasuredOn: "2026-11-20", ParkCalls: of(self.park), AskAndContinue: of(self.ask), Jobs: of(self.jobs),
		PushChildAnswers: of(self.push), BatchReminders: of(self.remind), StepReviews: of(self.review)}
}

// What a task exercises. The table names tasks alone, so its fixture is the test's to choose.
type par16Kind string

// The kinds of fixture.
const (
	par16Reads    par16Kind = "reads"
	par16Plan     par16Kind = "plan"
	par16Approval par16Kind = "approval"
	par16Question par16Kind = "question"
	par16Children par16Kind = "children"
	par16Jobs     par16Kind = "jobs"
)

// Each M11 task's fixture; the enclave profile's tasks are the ones with a build to wait for.
func par16KindOf(taskId string) par16Kind {
	switch taskId {
	case "HB-3", "HB-6", "HB-9", "HB-10", "HB-46":
		return par16Plan
	case "HB-7", "HB-47":
		return par16Approval
	case "HB-44", "HB-49":
		return par16Question
	case "HB-39", "HB-40", "HB-42", "HB-43":
		return par16Children
	}
	if slices.Contains([]string{"HB-13", "HB-14", "HB-15", "HB-16", "HB-17", "HB-18", "HB-19", "HB-20", "HB-21", "HB-22", "HB-41"}, taskId) {
		return par16Jobs
	}
	return par16Reads
}

// One task under one arm: what the person asks, what the model plays and what its checker reads.
type par16Trial struct {
	prompt string
	tools  []string
	mentor bool
	// a single-call test's one turn
	turns int
	files []string
	plays []*computetest.ScriptedTurn
	// the turns a job's start decides, since they name it
	onJob func(id string) []*computetest.ScriptedTurn
	// whether the workspace and the last words do the task
	passes func(workspace, answer string) bool
	// what the finished work is worth at the reference rate and speed
	useful    uint64
	reference time.Duration
}

// The bench's hosts for one setting of one model: one Harness for each profile, their vaults closed when the next
// setting opens its own.
type par16Bench struct {
	t       testing.TB
	style   par16Style
	setting string
	single  bool
	hosts   map[harnessbench.Profile]*par16Host
	// sets the trial in place of the task's own fixture where a bench brings another
	fixture func(profile harnessbench.Profile, model string) *par16Trial
}

// One Harness on the simulated clock with its vault, its scripted models and the bench's person.
type par16Host struct {
	t       testing.TB
	style   par16Style
	profile harnessbench.Profile
	model   *computetest.ScriptedModel
	harness *sidecar.Harness
	person  *par16Person
	parent  string
	events  chan *sidecar.HarnessEvent
	// answers each call in place of the timed models where a bench brings its own worker
	worker func(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error)
	// see par16Bench
	fixture func(profile harnessbench.Profile, model string) *par16Trial

	vaultId, writerId sidecar.Id
	writer, reader    *sidecar.SidecarRecord

	stateLock sync.Mutex
	trial     *par16Trial
	trials    int
	// the tool calls under way, by agent and call, and every finished step of the trial
	running map[string]time.Time
	steps   []*par16Step
	polls   int
	sent    []string
}

// One model turn, tool run or job of a trial.
type par16Step struct {
	agent      string
	start, end time.Time
}

// The person a trial's cards wait for, who takes a minute over each.
type par16Person struct {
	host *par16Host

	stateLock sync.Mutex
	callbacks map[int]sidecar.ApprovalUpdateFunction
	next      int
	statuses  map[sidecar.Id]*sidecar.ApprovalStatus
	runs      map[sidecar.Id]sidecar.Id
}

// See sidecar.HarnessApprovals: the callback hears of each card the person answers.
func (self *par16Person) AddUpdateCallback(callback sidecar.ApprovalUpdateFunction) func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	id := self.next
	self.next++
	self.callbacks[id] = callback
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.callbacks, id)
	}
}

// A copy of one card's state.
func (self *par16Person) Status(approvalId sidecar.Id) (*sidecar.ApprovalStatus, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	status := self.statuses[approvalId]
	if status == nil {
		return nil, sidecar.ErrApprovalUnknown
	}
	copied := *status
	copied.Channels = slices.Clone(status.Channels)
	return &copied, nil
}

// Every card asks for the same alias.
func (self *par16Person) Render(approvalId sidecar.Id) (*sidecar.ApprovalRender, error) {
	return &sidecar.ApprovalRender{ApprovalId: approvalId, Kind: sidecar.SidecarActionAliasCreate, KindName: "alias_create",
		Fields: []*sidecar.ApprovalRenderField{{Name: "alias", Value: "printer"}}}, nil
}

// The run's one card is taken back, and the person's yes to it no longer counts.
func (self *par16Person) WithdrawRun(runId sidecar.Id, _ sidecar.Id, _ bool) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if status := self.statuses[self.runs[runId]]; status != nil && status.State == sidecar.ApprovalStatusPending {
		status.State = sidecar.ApprovalStatusCancelled
	}
	return nil
}

// The same for one card, which the run asked for.
func (self *par16Person) Withdraw(runId sidecar.Id, agentId sidecar.Id, approvalId sidecar.Id, person bool) error {
	self.stateLock.Lock()
	asked, filed := self.runs[runId]
	self.stateLock.Unlock()
	if !filed || asked != approvalId {
		return sidecar.ErrApprovalUnknown
	}
	return self.WithdrawRun(runId, agentId, person)
}

// Nothing is asked of another device here, so there is nothing to take back.
func (self *par16Person) CancelAsked(context.Context, *sidecar.ApprovalAsked, sidecar.SidecarActOrigin) (func(ctx context.Context) error, error) {
	return nil, sidecar.ErrSidecarApprovalNotEligible
}

// Files the run's request at its first sight, and runs its effect once the person has said yes.
func (self *par16Person) Authorize(ctx context.Context, action *sidecar.SidecarAction, _ *bridge.Signed) error {
	approvalId, approved := self.file(*action.RunId)
	if !approved {
		return &sidecar.ApprovalPendingError{ApprovalId: approvalId}
	}
	effectRef, err := action.Effect.Run(ctx, []byte("fixture"))
	if err != nil {
		return err
	}
	action.Outcome = &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: effectRef}
	return nil
}

// The run's one request and whether it is approved.
func (self *par16Person) file(runId sidecar.Id) (sidecar.Id, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if id, filed := self.runs[runId]; filed {
		return id, self.statuses[id].State == sidecar.ApprovalStatusApproved
	}
	id := sidecar.NewId()
	self.runs[runId], self.statuses[id] = id, &sidecar.ApprovalStatus{ApprovalId: id, State: sidecar.ApprovalStatusPending}
	sidecar.RealClock{}.AfterFunc(par16PersonTime, func() { self.approve(id) })
	return id, false
}

// The person's yes to one card.
func (self *par16Person) approve(id sidecar.Id) {
	callbacks := func() []sidecar.ApprovalUpdateFunction {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		status := self.statuses[id]
		if status.State != sidecar.ApprovalStatusPending {
			return nil
		}
		status.State, status.Uses = sidecar.ApprovalStatusApproved, 1
		status.Channels = append(status.Channels, protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE)
		callbacks := []sidecar.ApprovalUpdateFunction{}
		for _, callback := range self.callbacks {
			callbacks = append(callbacks, callback)
		}
		return callbacks
	}()
	for _, callback := range callbacks {
		callback(id)
	}
}

// The outward tool, whose effect the person approves, and the build, which outlasts the foreground limit.
type par16Tool struct {
	name string
	host *par16Host
}

// The name the scripts call it by.
func (self *par16Tool) Name() string { return self.name }

// What the model reads of it.
func (self *par16Tool) Description() string { return "Runs the bench's " + self.name + "." }

// Both tools take the one argument.
func (self *par16Tool) Schema() []byte {
	return []byte(`{"type":"object","properties":{"to":{"type":"string"}},"required":["to"],"additionalProperties":false}`)
}

// It runs beside the other calls of its response.
func (self *par16Tool) Mode() string { return sidecar.HarnessToolParallel }

// It touches nothing another call of its response holds.
func (self *par16Tool) Keys([]byte) []sidecar.HarnessToolKey { return []sidecar.HarnessToolKey{} }

// Only the note leaves the device.
func (self *par16Tool) Tier() string {
	if self.name == par16SendTool {
		return sidecar.HarnessToolTierOutward
	}
	return sidecar.HarnessToolTierRead
}

// The build takes its time, and the note is sent at once.
func (self *par16Tool) Execute(ctx context.Context, _ string, _ []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	text := "The note is sent."
	if self.name == par16BuildTool {
		text = "The build passes."
		if err := par16Take(ctx, par16BuildTime); err != nil {
			return nil, err
		}
	}
	return &sidecar.HarnessToolResult{Text: text, Trust: sidecar.HarnessToolTrusted}, nil
}

// The outward tool alone reaches the person.
type par16Send struct{ par16Tool }

// The card the person reads before the note goes out.
func (self *par16Send) Outward(_ context.Context, _ *sidecar.HarnessCall, args []byte) (*sidecar.HarnessAuthorizeRequest, error) {
	var in struct {
		To string `json:"to"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionAliasCreate), Alias: in.To})
	if err != nil {
		return nil, err
	}
	return &sidecar.HarnessAuthorizeRequest{Kind: sidecar.SidecarActionAliasCreate, Action: action, PolicyRisk: sidecar.SidecarRiskNormal,
		AgentAskedRisk: sidecar.SidecarRiskNormal, Summary: "send the note", Effect: &par16Effect{host: self.host, to: in.To}}, nil
}

// Sending the note, which the trial's checker counts.
type par16Effect struct {
	host *par16Host
	to   string
}

// Sends it, once for each approval.
func (self *par16Effect) Run(context.Context, []byte) ([]byte, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.sent = append(self.host.sent, self.to)
	return []byte("sent"), nil
}

// The enclave profile's container: the checks take their time, and every other command ends at once.
type par16Container struct{}

// Starts a command, whose end the clock brings.
func (self *par16Container) Exec(_ context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	process := &par16Process{ended: make(chan struct{})}
	take := time.Duration(0)
	if spec.Argv[len(spec.Argv)-1] == par16Check && !slices.Contains(spec.Argv, "-n") {
		take = par16BuildTime
	}
	sidecar.RealClock{}.AfterFunc(take, func() {
		if spec.Stdout != nil && !slices.Contains(spec.Argv, "-n") {
			io.WriteString(spec.Stdout, par16Checks+"\n")
		}
		process.end(0)
	})
	return process, nil
}

// One command of the container.
type par16Process struct {
	ended chan struct{}
	once  sync.Once
	code  int
}

// Ends it with code, the first end alone counting.
func (self *par16Process) end(code int) {
	self.once.Do(func() {
		self.code = code
		close(self.ended)
	})
}

// No process of the machine stands behind it.
func (self *par16Process) Pid() int { return 20 }

// Waits for its end and answers its code.
func (self *par16Process) Wait() (int, error) {
	<-self.ended
	return self.code, nil
}

// A command here takes no signal but a kill.
func (self *par16Process) Signal(os.Signal) error { return nil }

// Ends it as a kill does.
func (self *par16Process) Terminate() error { return self.Kill() }

// Ends it now.
func (self *par16Process) Kill() error {
	self.end(-1)
	return nil
}

// Lets take pass on the clock, which a trial of the bench simulates.
func par16Take(ctx context.Context, take time.Duration) error {
	select {
	case <-sidecar.RealClock{}.After(take):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Gives a call to the scripted models, which take the turn's time after the stream starts: before that a call only waits
// for its provider, which the run's meter doesn't count as work.
func (self *par16Host) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	if self.worker != nil {
		return self.worker(ctx, request, open)
	}
	start := time.Now()
	take := self.style.turnTime()
	agent := ""
	if request.AgentId != nil {
		agent = request.AgentId.String()
	}
	if request.Model == par16Mentor {
		take, agent = 5*time.Second, "mentor"
	} else if last := request.Messages[len(request.Messages)-1].Text(); strings.HasPrefix(last, "Report ") || strings.HasPrefix(last, par16HelperSteer) {
		take = par16ChildTime
	}
	events, err := open(ctx, request)
	if err != nil {
		return nil, err
	}
	return par16Timed(ctx, events, take, func() { self.step(&par16Step{agent: agent, start: start, end: time.Now()}) }), nil
}

// The same events, with take gone by between the stream's start and its first word, and done called then.
func par16Timed(ctx context.Context, events <-chan *sidecar.InferEvent, take time.Duration, done func()) <-chan *sidecar.InferEvent {
	timed := make(chan *sidecar.InferEvent)
	go func() {
		defer close(timed)
		taken := false
		for event := range events {
			if !taken && event.Kind != sidecar.InferEventStart {
				taken = true
				if err := par16Take(ctx, take); err != nil {
					// a call cut meanwhile gives no answer
					event = &sidecar.InferEvent{Kind: sidecar.InferEventError, Error: &sidecar.InferError{Code: sidecar.InferErrorCanceled, Message: err.Error()}}
				} else {
					done()
				}
			}
			timed <- event
			if event.Kind == sidecar.InferEventError {
				break
			}
		}
		for range events {
		}
	}()
	return timed
}

// Notes one step the trial took.
func (self *par16Host) step(step *par16Step) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.steps = append(self.steps, step)
}

// The worker's instructions, the same in both profiles.
type par16Skill struct{}

// The whole of them.
func (par16Skill) Text(sidecar.HarnessProfile) (string, error) {
	return "You are the bench's worker.", nil
}

// Each agent keeps the name it was launched under.
func (par16Skill) Register(_ context.Context, registration *sidecar.HarnessAgentRegistration) (string, error) {
	return registration.Name, nil
}

// A signed in-memory record of one bench member, a writer or its independent reader.
type par16Member struct {
	id  sidecar.Id
	key ed25519.PrivateKey
}

// Opens a Harness for profile over a fresh vault. on and off are the two arms' models.
func newPar16Host(t testing.TB, ctx context.Context, style par16Style, profile harnessbench.Profile, on, off *sidecar.InferManifestModel) *par16Host {
	t.Helper()
	return newPar16HostIn(t, ctx, style, profile, &par16Container{}, on, off)
}

// The same with the container its enclave agents work in, and the tools a bench has of its own or in place of the
// release's.
func newPar16HostIn(t testing.TB, ctx context.Context, style par16Style, profile harnessbench.Profile, container sidecar.HarnessContainer, on, off *sidecar.InferManifestModel, tools ...*sidecar.HarnessToolSpec) *par16Host {
	t.Helper()
	return newPar16HostWith(t, ctx, style, profile, container, func(*par16Host, *sidecar.HarnessArgs) {}, on, off, tools...)
}

// The same, with what a bench of its own adds to its Harness before that opens.
func newPar16HostWith(t testing.TB, ctx context.Context, style par16Style, profile harnessbench.Profile, container sidecar.HarnessContainer,
	adjust func(*par16Host, *sidecar.HarnessArgs), on, off *sidecar.InferManifestModel, tools ...*sidecar.HarnessToolSpec) *par16Host {
	t.Helper()
	clock := sidecar.RealClock{}
	host := &par16Host{t: t, style: style, profile: profile, parent: t.TempDir(), events: make(chan *sidecar.HarnessEvent, 4096), running: map[string]time.Time{}}
	host.person = &par16Person{host: host, callbacks: map[int]sidecar.ApprovalUpdateFunction{}, statuses: map[sidecar.Id]*sidecar.ApprovalStatus{}, runs: map[sidecar.Id]sidecar.Id{}}
	settings := computetest.DefaultScriptedModelSettings()
	settings.CallMaxCount = 1 << 14
	var err error
	host.model, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Settings: settings, Clock: clock,
		Models: []*sidecar.InferManifestModel{on, off, computetest.ScriptedManifestModel("mentor")}})
	if err != nil {
		t.Fatal(err)
	}
	models, err := host.model.Router(nil)
	if err != nil {
		t.Fatal(err)
	}
	router, err := sidecar.NewInferRouterAroundForTest(models, host.infer)
	if err != nil {
		t.Fatal(err)
	}
	streams := sidecartest.NewFakeRecordStreams(clock, nil, nil)
	if host.vaultId, err = streams.NewRepo(ctx); err != nil {
		t.Fatal(err)
	}
	members := []*par16Member{}
	for range 2 {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, &par16Member{id: sidecar.NewId(), key: key})
	}
	writer, reader, memberId := members[0], members[1], sidecar.NewId()
	host.writerId = writer.id
	for id, scope := range map[sidecar.Id]sidecartest.RecordStreamsScope{
		writer.id: {Read: true, Write: true, Deposit: true}, reader.id: {Read: true, Deposit: true},
	} {
		if err := streams.Grant(host.vaultId, id, scope); err != nil {
			t.Fatal(err)
		}
	}
	auth := sidecartest.NewFakeRecordAuth()
	auth.Append(&sidecartest.FakeRecordAuthFixture{
		IdentityKeys: map[sidecar.Id][]byte{writer.id: sidecartest.IdentityPublicKeyOf(writer.key), reader.id: sidecartest.IdentityPublicKeyOf(reader.key)},
		Members:      map[sidecar.Id]sidecar.Id{writer.id: memberId, reader.id: memberId},
		Vaults:       map[sidecar.Id]sidecar.Id{memberId: host.vaultId},
		Repos: map[sidecar.Id]*sidecartest.FakeRecordRepoAuth{host.vaultId: {Readers: []sidecar.Id{writer.id, reader.id}, Writers: []sidecar.Id{writer.id},
			Consented: []sidecar.Id{writer.id}, Depositors: []sidecar.Id{reader.id}}},
		TimeMillis: clock.Now().UnixMilli(),
	})
	runs, err := sidecar.NewRunStore(sidecartest.NewFakeStore().Root(), sidecar.DefaultSidecarSettings().Mcp, clock)
	if err != nil {
		t.Fatal(err)
	}
	open := func(member *par16Member) *sidecar.SidecarRecord {
		store, err := sidecartest.NewFakeStore().Root().Directory("record", "record")
		if err != nil {
			t.Fatal(err)
		}
		opened, err := sidecar.NewSidecarRecord(&sidecar.SidecarRecordArgs{
			SidecarId: member.id, IdentityPublicKey: sidecartest.IdentityPublicKeyOf(member.key), Store: store, Runs: &par16Runs{runs: runs}, Streams: streams.For(member.id),
			Auth: auth.Tip, Clock: clock, Settings: sidecar.DefaultSidecarSettings().Record,
			Sign: func(purpose string, signedType bridge.SignedType, body []byte, _ *sidecar.Id) (*bridge.Signed, error) {
				return &bridge.Signed{Body: bytes.Clone(body), SignerId: member.id.Bytes(),
					Signature: sidecartest.SigningKeyOf(member.key).Sign(purpose, signedType, body), Type: uint32(signedType)}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return opened
	}
	host.writer, host.reader = open(writer), open(reader)
	if err := host.writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := sidecartest.NewFakeStore().Root().Directory("session", "session")
	if err != nil {
		t.Fatal(err)
	}
	redactor, err := sidecar.NewRedactor(bytes.NewReader(bytes.Repeat([]byte{0x52}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := sidecar.NewSessionJournal(&sidecar.SessionJournalArgs{Record: host.writer, Store: store, Redactor: redactor, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	var args *sidecar.HarnessArgs
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Writer: host.writer.Writer(), Redactor: redactor, Runs: runs,
		Version: "bench", Clock: clock, Catalog: func(ctx context.Context) (*sidecar.InferCatalog, error) { return args.Router.Catalog(ctx) }})
	// a weak agent starts with the small typed set, which holds what the bench's tasks ask for
	harnessSettings := sidecar.DefaultHarnessSettings()
	harnessSettings.SmallToolNames = append(harnessSettings.SmallToolNames, par16SendTool, par16BuildTool, sidecar.HarnessToolAgentWait)
	args = &sidecar.HarnessArgs{
		Settings: harnessSettings, Router: router, Journal: sources.Journal, Runs: runs, Skill: par16Skill{}, Clock: clock,
		Gate: host.person, Approvals: host.person, WorkspaceParent: host.parent,
		Tools: sidecar.HarnessToolSpecsForTest(append(tools,
			&sidecar.HarnessToolSpec{Name: par16SendTool, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal, sidecar.HarnessProfileEnclave},
				New: func(*sidecar.Harness) (sidecar.HarnessTool, error) {
					return &par16Send{par16Tool{name: par16SendTool, host: host}}, nil
				}},
			&sidecar.HarnessToolSpec{Name: par16BuildTool, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal, sidecar.HarnessProfileEnclave},
				New: func(*sidecar.Harness) (sidecar.HarnessTool, error) {
					return &par16Tool{name: par16BuildTool, host: host}, nil
				}})...),
		TurnHooks: map[string]sidecar.HarnessTurnHook{},
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			host.observe(agentId, event)
		},
	}
	if profile == harnessbench.ProfileEnclave {
		args.Container = container
	}
	adjust(host, args)
	if host.harness, err = sidecar.NewHarness(args); err != nil {
		t.Fatal(err)
	}
	// the trials measure each model alone
	host.harness.SetReviewsOffForTest()
	sources.Bind(host.harness)
	return host
}

// The runs a bench vault's writer reads the taint of.
type par16Runs struct{ runs *sidecar.RunStore }

// Whether the run read anything untrusted.
func (self *par16Runs) RunTainted(runId sidecar.Id) bool { return self.runs.Tainted(runId) }

// Times the trial's tools and jobs, and plays the person's part of what they wait for.
func (self *par16Host) observe(agentId sidecar.Id, event *sidecar.HarnessEvent) {
	var callId, tool string
	key := func() string {
		event.Decode("toolCallId", &callId)
		return agentId.String() + "/" + callId
	}
	switch event.Type {
	case sidecar.HarnessEventToolExecutionStart:
		call := key()
		self.stateLock.Lock()
		self.running[call] = time.Now()
		if event.Decode("toolName", &tool) && tool == sidecar.HarnessToolJobRead {
			self.polls++
		}
		self.stateLock.Unlock()
	case sidecar.HarnessEventToolExecutionEnd:
		call := key()
		self.stateLock.Lock()
		if start, ran := self.running[call]; ran {
			self.steps = append(self.steps, &par16Step{agent: agentId.String(), start: start, end: time.Now()})
		}
		self.stateLock.Unlock()
	case sidecar.HarnessEventJobStart:
		var id string
		event.Decode("job", &id)
		self.stateLock.Lock()
		trial := self.trial
		self.stateLock.Unlock()
		if trial != nil && trial.onJob != nil {
			if err := self.model.Script(trial.onJob(id)...); err != nil {
				self.t.Error(err)
			}
		}
	case sidecar.HarnessEventQuestion:
		if question := event.Question(); question != nil {
			sidecar.RealClock{}.AfterFunc(par16PersonTime, func() {
				err := self.harness.AnswerQuestion(question.AgentId, question.RunId, &sidecar.HarnessQuestionResponse{Id: question.Id,
					Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{1}}}})
				if err != nil && !errors.Is(err, sidecar.ErrHarnessQuestionNotPending) {
					self.t.Error(err)
				}
			})
		}
	}
	select {
	case self.events <- event:
	default:
		self.t.Error("the bench lost a run's events")
	}
}

// Runs one trial and reads its evidence: the checker's from the workspace, the bench's from the signed record.
func (self *par16Host) run(ctx context.Context, request harnessbench.ParallelRequest) (harnessbench.CalibrationObservation, harnessbench.ParallelTrace, error) {
	none := harnessbench.ParallelTrace{}
	arm := par16ArmOf(request)
	model := "local-" + string(self.style) + "-without-off"
	if request.Enabled {
		model = "local-" + string(self.style) + "-with-off"
	}
	trial := self.style.trial(self.t, par16KindOf(request.Trial.TaskId), arm, model)
	if request.SingleCall {
		trial = self.style.singleCall(self.t, self.profile, request.Setting, request.Enabled, model)
	}
	if self.fixture != nil {
		trial = self.fixture(self.profile, model)
	}
	self.stateLock.Lock()
	self.trial, self.steps, self.sent, self.polls, self.running = trial, nil, nil, 0, map[string]time.Time{}
	self.trials++
	number := self.trials
	self.stateLock.Unlock()
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("trial-%d", number), Model: model, Tools: trial.tools, MaxTurnCount: trial.turns}
	if trial.mentor {
		spec.Mentor = par16Mentor
	}
	agent, err := self.harness.NewAgent(ctx, spec)
	if err != nil {
		return harnessbench.CalibrationObservation{}, none, err
	}
	workspace := ""
	if self.profile == harnessbench.ProfileLocal {
		entries, err := agentFolders(self.parent)
		if err != nil || len(entries) != 1 {
			return harnessbench.CalibrationObservation{}, none, fmt.Errorf("the trial has %d workspaces: %v", len(entries), err)
		}
		workspace = filepath.Join(self.parent, entries[0].Name())
		for _, name := range trial.files {
			if err := os.WriteFile(filepath.Join(workspace, name+".md"), []byte("The "+name+" note.\n"), 0o600); err != nil {
				return harnessbench.CalibrationObservation{}, none, err
			}
		}
	}
	// the trial's person watches the run: a question nobody watches takes its own recommendation at once
	defer self.harness.UiBroker().AttachPerson(agent.Run().Id())()
	limit := time.NewTimer(par16TrialLimit)
	defer limit.Stop()
	seen := []string{}
	first := len(self.model.Calls())
	if err := self.model.Script(trial.plays...); err != nil {
		return harnessbench.CalibrationObservation{}, none, err
	}
	start := time.Now()
	if err := agent.Prompt(ctx, trial.prompt, nil); err != nil {
		return harnessbench.CalibrationObservation{}, none, err
	}
	answer, polled := "", time.Duration(0)
	var asked, jobbed time.Time
	guessed := false
	// the run's agents at work, and whether its entry agent has settled
	busy, idle := map[string]bool{}, false
	for settled := false; !settled; {
		select {
		case event := <-self.events:
			line := string(event.Type)
			if event.Type == sidecar.HarnessEventAgentSettled {
				var reason, message string
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				line = fmt.Sprintf("%s of %.8s as %s %q", line, event.Agent, reason, message)
			}
			seen = append(seen, line)
			switch event.Type {
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); event.Agent == agent.Id().String() && message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
					answer = message.Text()
				}
			case sidecar.HarnessEventQuestion:
				asked = time.Now()
			case sidecar.HarnessEventQuestionAnswered:
				// work done while the question waited that its answer now undoes
				held, _ := os.ReadFile(filepath.Join(workspace, "schedule.md"))
				guessed = guessed || !asked.IsZero() && len(held) != 0 && !strings.Contains(string(held), "Thursday")
			case sidecar.HarnessEventJobStart:
				jobbed = time.Now()
			case sidecar.HarnessEventJobEnd:
				if event.Agent != agent.Id().String() {
					// the last trial's, cut with its agent
					continue
				}
				self.stateLock.Lock()
				if self.polls > 0 {
					polled = time.Since(start)
				}
				self.steps = append(self.steps, &par16Step{agent: agent.Id().String(), start: jobbed, end: time.Now()})
				self.stateLock.Unlock()
			case sidecar.HarnessEventAgentStart:
				busy[event.Agent] = true
			case sidecar.HarnessEventAgentSettled:
				delete(busy, event.Agent)
				idle = idle || event.Agent == agent.Id().String()
				if request.SingleCall && idle {
					// the one call is made: its helper is at work by now, and its answer would only open the run again
					synctest.Wait()
					clear(busy)
				}
				settled = idle && len(busy) == 0 && self.model.Remaining() == 0
			}
		case <-limit.C:
			calls := []string{}
			for _, call := range self.model.Calls()[first:] {
				last := ""
				if call.Request != nil && len(call.Request.Messages) != 0 {
					last = call.Request.Messages[len(call.Request.Messages)-1].Text()
				}
				calls = append(calls, fmt.Sprintf("%s after %.200q: %v", call.Name, last, call.Err))
			}
			return harnessbench.CalibrationObservation{}, none, fmt.Errorf("%s on %s/%t did not settle, %d turns unplayed, after %v and %v",
				request.Trial.TaskId, request.Setting, request.Enabled, self.model.Remaining(), calls, seen[max(0, len(seen)-60):])
		}
	}
	wall := time.Since(start)
	passed := trial.passes(workspace, answer)
	observed, err := self.read(ctx, agent.Run().Id())
	// a helper stays open for its person after the run that launched it, as a job does, and a trial leaves nothing to the next
	for _, open := range self.harness.Agents() {
		open.Close()
	}
	if err != nil {
		return harnessbench.CalibrationObservation{}, none, fmt.Errorf("%s on %s/%t: %w", request.Trial.TaskId, request.Setting, request.Enabled, err)
	}
	trace, err := observed.ParallelTrace(self.timeline(start, agent.Id().String()))
	if err != nil {
		return harnessbench.CalibrationObservation{}, none, fmt.Errorf("%s on %s/%t: %w", request.Trial.TaskId, request.Setting, request.Enabled, err)
	}
	trace.PollCompletion, trace.AnswerChangedWork = polled, guessed
	spent := uint64(0)
	for _, call := range self.model.Calls()[first:] {
		if call.Name == par16Mentor {
			spent += par16MentorPrice
		} else {
			spent += par16WorkerPrice
		}
	}
	turns := len(observed.ModelCalls)
	if trial.mentor {
		turns = 0
		for _, call := range observed.ModelCalls {
			if call.Model == model {
				turns++
			}
		}
	}
	verdict := harnessbench.CheckerFail
	observation := harnessbench.CalibrationObservation{Request: request.Trial, SpentNanoUsd: spent}
	if passed {
		verdict = harnessbench.CheckerPass
		observation.UsefulNanoUsd, observation.UsefulTime = trial.useful, trial.reference
	}
	observation.Run = harnessbench.TaskRun{TaskId: request.Trial.TaskId, RunId: harnessbench.RunId(agent.Run().Id()), Profile: self.profile, BashEnabled: self.profile == harnessbench.ProfileEnclave,
		Checker: verdict, Record: harnessbench.RecordClean, AppliedLimit: request.Trial.Limit, ChargeNanoUsd: &spent, Turns: &turns, Elapsed: &wall}
	return observation, trace, nil
}

// The trial's steps in dependency order. A step needs every step that ended before it began, whose results it had.
func (self *par16Host) timeline(start time.Time, agent string) []harnessbench.ParallelStep {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	steps := slices.Clone(self.steps)
	slices.SortStableFunc(steps, func(a, b *par16Step) int {
		return 2*a.start.Compare(b.start) + a.end.Compare(b.end)
	})
	out := []harnessbench.ParallelStep{}
	for index, step := range steps {
		needs := []int{}
		for earlier, other := range steps[:index] {
			if !other.end.After(step.start) {
				needs = append(needs, earlier)
			}
		}
		out = append(out, harnessbench.ParallelStep{Duration: step.end.Sub(step.start), Needs: needs, Child: step.agent != agent && step.agent != "mentor"})
	}
	return out
}

// The run as its own signed record holds it, read by the vault's other member at the writer's last push.
func (self *par16Host) read(ctx context.Context, runId sidecar.Id) (*record.Observation, error) {
	if err := self.writer.Flush(ctx); err != nil {
		return nil, err
	}
	reader := self.reader.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		return nil, err
	}
	streams, complete := reader.Streams(self.vaultId)
	if !complete {
		return nil, errors.New("the bench vault did not sync")
	}
	for _, stream := range streams {
		if stream.StreamSidecarId != self.writerId || len(stream.Pushes) == 0 {
			continue
		}
		push := stream.Pushes[len(stream.Pushes)-1]
		last, found := reader.EntryOfLeaf(self.vaultId, push.Leaves[len(push.Leaves)-1].Leaf)
		if !found {
			return nil, errors.New("the bench vault's last push names an entry it does not hold")
		}
		return record.ReadAtCut(ctx, self.reader, record.WriterCut{LogId: self.vaultId, RunId: runId, WriterSidecarId: self.writerId, StreamRefId: stream.RefId,
			Last: record.EntryRef{EntryId: last.EntryId, Seq: last.Header.Header.GetSeq(), Version: push.Version, Leaf: last.Leaf}})
	}
	return nil, errors.New("the bench vault holds no pushes")
}

// Opens the setting's own hosts and runs the trial on its task's profile.
func (self *par16Bench) run(ctx context.Context, request harnessbench.ParallelRequest) (harnessbench.CalibrationObservation, harnessbench.ParallelTrace, error) {
	if self.setting != request.Setting || self.single != request.SingleCall {
		self.close()
		self.setting, self.single = request.Setting, request.SingleCall
	}
	profile := harnessbench.ProfileLocal
	if par16KindOf(request.Trial.TaskId) == par16Jobs {
		profile = harnessbench.ProfileEnclave
	}
	host := self.hosts[profile]
	if host == nil {
		arms := []*sidecar.InferManifestModel{}
		for name, enabled := range map[string]bool{"-with": true, "-without": false} {
			arm := request
			arm.Enabled = enabled
			model := computetest.ScriptedManifestModel(string(self.style) + name)
			model.HarnessStrength, model.HarnessSettings = sidecar.HarnessStrengthStrong, par16ArmOf(arm).settings()
			if self.style == par16Weak {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-11-20"
				model.HarnessSettings.TypedTools = sidecar.HarnessSwitchOn
			}
			arms = append(arms, model)
		}
		host = newPar16Host(self.t, ctx, self.style, profile, arms[0], arms[1])
		self.hosts[profile] = host
	}
	host.fixture = self.fixture
	return host.run(ctx, request)
}

// Closes the hosts the bench opened, one for each profile.
func (self *par16Bench) close() {
	for profile, host := range self.hosts {
		host.harness.Close()
		delete(self.hosts, profile)
	}
}

// Calibrates one scripted model and measures its delayed results, reminders and step reviews at the pins.
func measurePar16(t *testing.T, style par16Style, pins harnessbench.Provenance) (calibration *harnessbench.ModelCalibration, report *harnessbench.ParallelReport) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		bench := &par16Bench{t: t, style: style, hosts: map[harnessbench.Profile]*par16Host{}}
		defer bench.close()
		strength := harnessbench.StrengthStrong
		if style == par16Weak {
			strength = harnessbench.StrengthWeak
		}
		var err error
		calibration, err = harnessbench.CalibrateModel(ctx, pins, strength, []string{"off"}, func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
			observation, _, err := bench.run(ctx, harnessbench.ParallelRequest{SettingRequest: harnessbench.SettingRequest{Trial: request, Setting: "calibration", Enabled: true}})
			return observation, err
		})
		if err != nil {
			t.Fatalf("calibrate the %s model: %v", style, err)
		}
		if report, err = calibration.MeasureParallel(ctx, bench.run); err != nil {
			t.Fatalf("measure the %s model: %v", style, err)
		}
	})
	return calibration, report
}
