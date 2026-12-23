//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-26's fixture: Dana's laptop runs the agent under its daemon, her laptop
// app and her terminal both reach that daemon over its socket, and her phone is
// a separately admitted device which reads the laptop's signed status, its
// signed approvals and the run's own events over an attachment. The model is
// scripted on both strengths of Harness, so every question the run asks is
// exact and every answer it gets is the product's.
package sidecare2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due26Path   = "AGENTS.md"
	due26Before = "# Release\n"
	due26Ready  = "The release note is ready."
	due26GoOn   = "Go on: the plan is agreed, due 3:40 pm"
	due26Noted  = "Noted under later"
)

// Sets Dana's own zone so her afternoon is the same one on every run. The clock
// stays the real one, because the servers check the devices' signatures by it.
// The zone's file gives a terminal started outside this process the same time.
func setDue26Afternoon(t testing.TB) string {
	t.Helper()
	now := time.Now().UTC()
	begins := time.Date(now.Year(), now.Month(), now.Day(), 15, 12, now.Second(), 0, time.UTC)
	offset := int(begins.Sub(now.Truncate(time.Second)) / time.Second)
	zone := time.FixedZone("DANA", offset)
	previous := time.Local
	time.Local = zone
	t.Cleanup(func() { time.Local = previous })

	// One zone and no transitions, in the zone file's first version.
	data := append([]byte("TZif"), make([]byte, 16)...)
	for _, count := range []uint32{0, 0, 0, 0, 1, 5} {
		data = binary.BigEndian.AppendUint32(data, count)
	}
	data = binary.BigEndian.AppendUint32(data, uint32(int32(offset)))
	data = append(data, 0, 0)
	data = append(data, "DANA\x00"...)
	path := filepath.Join(t.TempDir(), "dana-zone")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, err := time.LoadLocationFromTZData("DANA", data); err != nil || now.In(loaded).Format("3:04 pm") != "3:12 pm" {
		t.Fatalf("Dana's zone file does not read back as her afternoon: %v", err)
	}
	return path
}

// The two manifest rows: one the bench measured weak, one it never had to. Both
// have room for a profile's whole tool set, since the small set a 32k window
// gets holds neither evs_write nor an enclave's shell.
func due26Models() []*sidecar.InferManifestModel {
	strong := computetest.ScriptedManifestModel("steady")
	weak := computetest.ScriptedManifestModel("small")
	strong.ContextWindow, weak.ContextWindow = 256*1024, 256*1024
	weak.Measured, weak.HarnessStrength = true, sidecar.HarnessStrengthWeak
	return []*sidecar.InferManifestModel{strong, weak}
}

// A desktop as a person uses it: its daemon runs the Harness, and her app and
// her terminal both reach that daemon over its socket.
type due26Desk struct {
	laptop   *sidecart3.T3Device
	harness  *sidecar.Harness
	socket   string
	app      *sdk.Sidecar
	view     *sdk.SidecarHarness
	terminal *userGatewayCli
}

// Dana's two devices, her terminal and the team repo an approval protects.
type due26Home struct {
	*due26Desk
	world       *World
	phone       *userSdkPhone
	phoneRecord *sidecar.SidecarRecord
	writer      *sidecar.SidecarRecord
	gate        *sidecar.ApprovalGate
	model       *computetest.ScriptedModel
	closing     *caseClose
	shared      *sidecar.EvsRepo
	seed        *sidecar.EvsWriteResult
	// the questions her laptop's app showed, by agent
	asked []string
}

// Opens the signed world, both devices and the laptop's daemon.
func openDue26Home(ctx context.Context, t testing.TB, closing *caseClose, world *World, space *sdk.NetworkSpace, model *computetest.ScriptedModel, zone string) *due26Home {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "dana-questions"
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) {
		skill := *settings.Skill
		skill.StatusMinInterval = 250 * time.Millisecond
		settings.Skill = &skill
	}
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	laptop := team.Owner.Devices()[0]
	if _, err := team.SaveAclPolicy(ctx, laptop, `{"evidenceDefault":["device"]}`); err != nil {
		t.Fatal(err)
	}
	home := &due26Home{world: world, model: model, closing: closing}
	home.phone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
	userVariantCleanup(t, func() { home.phone.close(t) })
	userFindAdmitPhone(ctx, t, laptop, home.phone.app)
	registration, err := userBotAgentsClient(t, laptop).RegisterMe(ctx, nil)
	if err != nil || registration == nil {
		t.Fatalf("prepare Dana's signed agents repo: %v", err)
	}
	vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, team.WorldNetwork, registration.AgentsRepoId, vaultId)
	core := laptop.Sidecar()
	userProgramWrite(ctx, t, core.EvsClient().Repo(vaultId), userBot5VaultPath, []byte(userBot5VaultNote))
	home.writer = userProgramWriter(ctx, t, laptop)
	home.gate, err = world.InstallApprovalGate(ctx, laptop)
	if err != nil {
		t.Fatal(err)
	}
	home.phoneRecord = userBot5ApprovalReplica(ctx, t, home.phone.app, laptop, vaultId)
	home.shared, err = team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.Grant(ctx, laptop, home.shared.RepoId(), team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	home.seed = userProgramWrite(ctx, t, home.shared, due26Path, []byte(due26Before))
	home.due26Desk = openDue26Desk(ctx, t, laptop, model, zone)
	return home
}

// Starts the device's daemon with the shipped Harness methods and its local
// engine, and with any methods more. The app and the terminal look for the same
// socket under their own names.
func openDue26Desk(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, engine sidecar.InferLocalEngine, zone string, more ...*sidecar.DaemonMethod) *due26Desk {
	t.Helper()
	core := laptop.Sidecar()
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	self := &due26Desk{laptop: laptop, harness: harness}
	const instance = "dana"
	directory, err := os.MkdirTemp("/tmp", "ur-due26-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(directory) })
	home := filepath.Join(directory, "home")
	for _, path := range []string{home, filepath.Join(directory, "ur")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self.socket = filepath.Join(directory, "ur", instance+".sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: directory, Version: sidecar.Version, SocketPath: self.socket,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The daemon's own methods, which know its networks and so who is the person.
	methods := append(daemon.HarnessMethods(), sidecar.DaemonGitMethods(&sidecar.DaemonGitBackends{
		Network: func(*sidecar.DaemonCall, string) (sidecar.DaemonGitNetwork, error) { return core, nil },
	})...)
	methods = append(methods, sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})...)
	methods = append(methods, more...)
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			daemon.Close()
			t.Fatal(err)
		}
	}
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		daemon.Close()
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- daemon.Run() }()
	userVariantCleanup(t, func() {
		daemon.Close()
		if err := <-finished; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	if err := os.Symlink(self.socket, filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, directory
	self.app, err = sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, self.app.Close)
	hearCaseApp(t, self.app)
	self.view, err = self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		t.Fatal("the terminal needs the real ur binary in UR_START3_CLI")
	}
	self.terminal = &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + directory, "UR_INSTANCE=" + instance,
		"PATH=" + filepath.Dir(executable), "TERM=dumb", "TZ=" + zone,
	}}
	return self
}

// One run under Dana's eye: her laptop's events, her phone's attachment and the
// signed status her phone reads.
type due26Run struct {
	home       *due26Home
	agent      sidecar.HarnessAgent
	id, run    string
	events     <-chan string
	link       *userBot5Attach
	phone      *userBot5Cursor
	seen       []*sidecar.HarnessEvent
	statusFrom uint64
}

// Opens the agent from the laptop's app and attaches the phone before any prompt.
func (self *due26Home) open(ctx context.Context, t testing.TB, name, model string) *due26Run {
	t.Helper()
	spec, err := json.Marshal(map[string]any{"name": name, "model": model})
	if err != nil {
		t.Fatal(err)
	}
	id, err := self.view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s from the laptop's app: %v", name, err)
	}
	agent := userBotFileAgent(t, self.laptop.Sidecar(), id)
	userVariantCleanup(t, func() { agent.Close() })
	logDue26Answers(t, self.harness, name)
	run := &due26Run{home: self, agent: agent, id: id, run: agent.Run().Id().String(), phone: &userBot5Cursor{}}
	events, stop := watchUserBotFileEvents(ctx, self.view)
	userVariantCleanup(t, stop)
	run.events = events
	readUserBot5OwnDesktop(ctx, t, self.phone.app, self.laptop, agent.Name())
	daemon := &userBot5Daemon{path: self.socket, desktop: self.laptop, agent: agent,
		network: self.laptop.Sidecar().Identity().NetworkId.String()}
	run.link = requireUserBot5Attach(ctx, t, daemon, self.phone.app.Core())
	userVariantCleanup(t, func() { run.link.close(t) })
	return run
}

// Reads the laptop's events up to the one wanted, keeping each for later checks.
func (self *due26Run) await(ctx context.Context, t testing.TB, what string, wanted func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	for {
		select {
		case line := <-self.events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			if event.Agent != self.id {
				continue
			}
			self.seen = append(self.seen, event)
			if wanted(event) {
				return event
			}
		case <-ctx.Done():
			var kinds []sidecar.HarnessEventType
			for _, event := range self.seen {
				kinds = append(kinds, event.Type)
			}
			t.Fatalf("the laptop never showed %s: %v (after %v)", what, ctx.Err(), kinds)
		}
	}
}

// Reads one tool's text as the laptop showed it.
func (self *due26Run) awaitTool(ctx context.Context, t testing.TB, callId string) string {
	t.Helper()
	text, failed := self.awaitResult(ctx, t, callId)
	if failed {
		t.Fatalf("%s failed: %s", callId, text)
	}
	return text
}

// Reads one tool's refusal as the laptop showed it.
func (self *due26Run) awaitRefusal(ctx context.Context, t testing.TB, callId string) string {
	t.Helper()
	text, failed := self.awaitResult(ctx, t, callId)
	if !failed {
		t.Fatalf("%s was not refused: %s", callId, text)
	}
	return text
}

// Reads one tool's text and whether it failed.
func (self *due26Run) awaitResult(ctx context.Context, t testing.TB, callId string) (string, bool) {
	t.Helper()
	event := self.await(ctx, t, "the result of "+callId, func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &id) && id == callId
	})
	var failed bool
	var result struct {
		Content []*sidecar.HarnessPiBlock `json:"content"`
	}
	if !event.Decode("isError", &failed) || !event.Decode("result", &result) || len(result.Content) == 0 {
		t.Fatalf("%s showed no result", callId)
	}
	return result.Content[0].Text(), failed
}

// Reads the questions waiting on the laptop, as its app shows them.
func (self *due26Run) pending(t testing.TB) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	text, err := self.home.view.PendingQuestions(self.id, self.run)
	if err != nil {
		t.Fatal(err)
	}
	var pending []*sidecar.HarnessQuestionRequest
	if err := json.Unmarshal([]byte(text), &pending); err != nil {
		t.Fatal(err)
	}
	return pending
}

// Reads the run's card on the laptop.
func (self *due26Run) card(t testing.TB) *sidecar.HarnessRunCard {
	t.Helper()
	text, err := self.home.view.RunCard(self.id)
	if err != nil {
		t.Fatal(err)
	}
	card := &sidecar.HarnessRunCard{}
	if err := json.Unmarshal([]byte(text), card); err != nil {
		t.Fatal(err)
	}
	return card
}

// Moves the phone's attachment to the laptop's newest event and returns the
// questions it has carried so far.
func (self *due26Run) phoneQuestions(t testing.TB) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	self.phone.take(t, self.link, self.agent)
	var questions []*sidecar.HarnessQuestionRequest
	for _, event := range self.phone.events {
		if event.Type == sidecar.HarnessEventQuestion {
			questions = append(questions, event.Question())
		}
	}
	return questions
}

// Waits for the phone to verify a status the laptop signed at or after from,
// with that many waits on her, the oldest of that kind. With none, the status is
// one of the agent at work, since the idle one from before the prompt has none either.
func (self *due26Run) awaitPhoneStatus(ctx context.Context, t testing.TB, from time.Time, count int, oldest sidecar.AgentWorkAttentionKind) {
	t.Helper()
	agents, err := self.home.phone.app.Core().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	// A status gives its time in whole seconds.
	from = from.Truncate(time.Second)
	awaitPassiveVaultT3(t, ctx, "the phone's signed status of "+self.agent.Name(), func(ctx context.Context) (bool, error) {
		read, err := agents.Status(ctx, sidecar.AgentName(self.agent.Name()))
		if err != nil || read == nil || read.Status == nil {
			return false, err
		}
		if read.Version <= self.statusFrom || read.Status.Updated.Before(from) {
			return false, nil
		}
		if read.Status.RunId != self.agent.Run().Id() || !read.Trusted ||
			read.WriterSidecarId != self.home.laptop.Sidecar().Identity().SidecarId {
			t.Fatal("the phone read another run's status")
		}
		waits, first := due26StatusWaits(read.Status)
		if waits != count || count == 0 && read.Status.State == sidecar.AgentStateIdle || count != 0 && (first == nil || first.Kind != oldest) {
			return false, nil
		}
		self.statusFrom = read.Version
		return true, nil
	})
}

// The waits a status carries, whether or not it has a plan beside them.
func due26StatusWaits(status *sidecar.AgentStatus) (int, *sidecar.AgentStatusWait) {
	switch {
	case status.Work != nil:
		return int(status.Work.NeedsYou), status.Work.Oldest
	case status.WorkWaits != nil:
		return int(status.WorkWaits.NeedsYou), status.WorkWaits.Oldest
	default:
		return 0, nil
	}
}

// A scripted tool call with its arguments encoded.
func due26Call(t testing.TB, id, name string, arguments any) []*computetest.ScriptedToolCall {
	t.Helper()
	data, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: string(data)}}
}

// One ask_person call with a single question.
func due26Ask(t testing.TB, id, header, question string, choices ...string) []*computetest.ScriptedToolCall {
	t.Helper()
	options := make([]map[string]any, 0, len(choices))
	for _, choice := range choices {
		options = append(options, map[string]any{"label": choice, "description": "Choose this for " + strings.ToLower(header) + "."})
	}
	return due26Call(t, id, sidecar.HarnessToolAskPerson, map[string]any{
		"questions": []map[string]any{{"question": question, "header": header, "options": options}},
	})
}

// One turn of a script and what the call that takes it must hold. The Harness
// puts its own notes between a tool's result and the next call, so a turn says
// what the model has been told rather than what the last message is.
type due26Turn struct {
	holds []string
	turn  *computetest.ScriptedTurn
}

// Scripts one agent's turns in the order it makes its calls.
func scriptDue26(t testing.TB, model *computetest.ScriptedModel, modelName string, turns ...due26Turn) {
	t.Helper()
	script := make([]*computetest.ScriptedTurn, 0, len(turns))
	for _, turn := range turns {
		if turn.turn.Match == nil {
			turn.turn.Match = &computetest.ScriptedMatch{Model: modelName}
		}
		script = append(script, turn.turn)
	}
	if err := model.Script(script...); err != nil {
		t.Fatal(err)
	}
}

// Everything a call told the model, each tool result after its call's id.
func due26Told(call *computetest.ScriptedCall) string {
	var text strings.Builder
	for _, message := range call.Request.Messages {
		if message != nil {
			text.WriteString(message.ToolCallId + ":" + message.Text() + "\n")
		}
	}
	return text.String()
}

// Has a failed test log what each model call was told last, and the turn it took.
func logDue26Calls(t testing.TB, model *computetest.ScriptedModel) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for index, call := range model.Calls() {
			told := due26Told(call)
			t.Logf("call %d to %s took turn %d, ended with %v and was told: %.700q", index, call.Name, call.Turn, call.Err, told[max(0, len(told)-700):])
		}
	})
}

// Requires exactly the scripted calls, each told what its turn answers. A mentor
// is asked beside its worker, so a call is held to the turn it took and not to
// its place among the others.
func checkDue26Calls(t testing.TB, calls []*computetest.ScriptedCall, turns []due26Turn) {
	t.Helper()
	if len(calls) != len(turns) {
		t.Fatalf("the run made %d model calls, wanted %d", len(calls), len(turns))
	}
	for index, call := range calls {
		if call.Err != nil {
			t.Fatalf("model call %d ended with %v", index, call.Err)
		}
		told := due26Told(call)
		for _, want := range turns[call.Turn-calls[0].Turn].holds {
			if !strings.Contains(told, want) {
				t.Fatalf("model call %d was not told %q: %.4000s", index, want, told)
			}
		}
	}
}
