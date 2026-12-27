//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-8 (INTEGRATION.md): permissions answered from the phone, sends that only their person approves, and how an
// idle session hears of its next task.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana sends a task from her phone and answers its first permission there. The
// same command asked again, and a send another agent asked for, both still wait
// for her own word: a relayed answer is no approval. Past the relay's time the
// prompt is left to the session. The laptop's waiters then tell the idle
// session of its next tasks and end with it.
func TestE2eUserAttach8(t *testing.T) {
	withUserAttachDesk(t, &userAttachDeskSettings{CaseId: "ATTACH-8", Installed: []string{userFlClaude, userFlCodex}, Paths: []string{"mod"}},
		func(ctx context.Context, t testing.TB, desk *userAttachDesk) {
			gate := desk.installGate(ctx, t)
			claude := desk.openClaude(ctx, t)
			outward := askUserAttach8(ctx, t, desk, gate)
			userAttach8Prompts(ctx, t, desk, claude, outward)
			outward.decline(ctx, t, claude)
			userAttach8Told(ctx, t, desk, claude)
			desk.phone.awaitOffers(t, ctx)
		})
}

// One send an agent on the laptop asked for, which waits for Dana's approval.
type userAttach8Outward struct {
	desk  *userAttachDesk
	gate  *sidecar.ApprovalGate
	codex *userFlSession
	args  map[string]any
	task  string
	id    sidecar.Id
}

// Codex reads the open sessions, whose names other writers chose, and asks for
// a task in Claude Code, which such a run may send only as Dana approves it.
func askUserAttach8(ctx context.Context, t testing.TB, desk *userAttachDesk, gate *sidecar.ApprovalGate) *userAttach8Outward {
	t.Helper()
	outward := &userAttach8Outward{desk: desk, gate: gate, task: "Say whether answered.txt is there.",
		codex: desk.laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")}
	desk.phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
	outward.codex.prompt(t, "Have Claude Code look at the answers.")
	if listed := userBot6Tool(t, outward.codex, "harness_models", map[string]any{}); listed.Trust != mcp.McpTrustUntrusted {
		t.Errorf("harness_models answers as %s", listed.Trust)
	}
	outward.args = map[string]any{"harness": userFlClaude, "model": "harness/" + userFlClaude + "/" + userFlOwnModels[userFlClaude],
		"task": outward.task, "when_busy": "queue"}
	asked := userBot6Tool(t, outward.codex, "harness_run", outward.args)
	var err error
	if outward.id, err = sidecar.ParseId(asked.Data.ApprovalId); err != nil || asked.Data.Outcome != "approval_pending" || asked.Data.Run != "" {
		t.Fatalf("the agent's task did not wait for Dana: %+v, %v", asked.Data, err)
	}
	outward.requireWaiting(ctx, t, "before any prompt was answered")
	return outward
}

// The send still waits, asked again too, and nothing anybody did elsewhere
// counts as evidence for it.
func (self *userAttach8Outward) requireWaiting(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	if again := userBot6Tool(t, self.codex, "harness_run", self.args); again.Data.Outcome != "approval_pending" || again.Data.ApprovalId != self.id.String() || again.Data.Run != "" {
		t.Errorf("%s the agent's task answers %+v, want approval %s still pending", when, again.Data, self.id)
	}
	status, err := self.gate.Inbox().Status(self.id)
	if err != nil {
		t.Fatalf("read the approval %s: %v", when, err)
	}
	if status.State != sidecar.ApprovalStatusPending || status.Uses != 0 || status.UsedCount != 0 || len(status.Channels) != 0 {
		t.Errorf("%s the approval stands as %+v, want no evidence and no use", when, status)
	}
	record := self.desk.dana.records[1]
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	if err := record.Reader().Sync(ctx, self.desk.dana.vaultId); err != nil {
		t.Fatalf("read the laptop's record: %v", err)
	}
	if credited, _ := record.Reader().EntriesOfKinds(self.desk.dana.vaultId, 0, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse); len(credited) != 0 {
		t.Errorf("%s the record holds %d approvals or uses", when, len(credited))
	}
}

// Dana declines the send on her phone, by its own approval, and it never
// reaches the session.
func (self *userAttach8Outward) decline(ctx context.Context, t testing.TB, claude *userFlSession) {
	t.Helper()
	dana, phone := self.desk.dana, self.desk.phone
	if err := flushCaseRecord(ctx, dana.records[1]); err != nil {
		t.Fatal(err)
	}
	item := awaitUserRecordApprovalItem(ctx, t, phone.app.GetApprovals(), self.id)
	if !strings.Contains(item.Text, self.task) {
		t.Errorf("the phone's approval does not show the task:\n%s", item.Text)
	}
	pending, err := dana.records[0].Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(pending, func(row *sidecar.RecordPendingApproval) bool {
		return row.Request != nil && row.Request.ApprovalId() == self.id
	})
	if index < 0 || pending[index].Refused != nil {
		t.Fatal("the phone holds no signed request of the approval it shows")
	}
	approveUserRecordAction(ctx, t, phone.app.GetApprovals(), dana.records[0], dana.records[1], self.gate, self.id, sdk.SidecarDecisionDeny,
		phone.device.Sidecar().Identity().SidecarId, pending[index].Request)
	if handed := self.codex.finish(t); handed != "" {
		t.Errorf("Codex was handed %q", handed)
	}
	self.codex.close(t)
	phone.awaitOffers(t, ctx, userFlClaudeSession)
	if strings.Contains(claude.transcript(t), self.task) {
		t.Error("the session received a task Dana declined")
	}
}

// 1 and 2. Two prompts of one task for the same command. The phone answers the
// first and lets the second pass the relay's time.
func userAttach8Prompts(ctx context.Context, t testing.TB, desk *userAttachDesk, claude *userFlSession, outward *userAttach8Outward) {
	t.Helper()
	task := "Write down each answer. " + desk.world.T3().Net().Capture().CanaryText("a started task")
	const write = "printf yes >> answered.txt"
	file := filepath.Join(desk.laptop.project, "answered.txt")
	written := func(when, want string) {
		t.Helper()
		data, err := os.ReadFile(file)
		if string(data) != want || err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s the command had written %q, want %q: %v", when, data, want, err)
		}
	}
	claude.prompt(t, userBot6Text)
	desk.phone.awaitBusy(t, ctx, userFlClaudeSession)
	run := desk.choose(t, userFlClaudeSession, task, sidecar.HarnessWhenBusyQueue)
	desk.hand(t, ctx, claude, run, task)

	first := desk.ask(ctx, t, claude, run, write, "")
	written("before an answer", "")
	if err := desk.answer(t, run, first.Prompt.Id, true); err != nil {
		t.Fatalf("allow the first prompt: %v", err)
	}
	if allowed := claude.call(t, &userFlHarnessCall{Op: "guarded"}); allowed.Decision != "allow" || allowed.ExitCode != 0 {
		t.Errorf("the allowed command ended %+v", allowed)
	}
	claude.asks++
	written("once allowed", "yes")
	outward.requireWaiting(ctx, t, "after the first prompt was allowed")

	second := desk.ask(ctx, t, claude, run, write, first.Prompt.Id)
	if second.Prompt.Text != first.Prompt.Text {
		t.Errorf("the same command asks %q and then %q", first.Prompt.Text, second.Prompt.Text)
	}
	if err := desk.answer(t, run, first.Prompt.Id, true); err == nil {
		t.Error("the first prompt's answer was taken a second time")
	}
	if card := desk.awaitState(t, ctx, run, "waiting"); card.Prompt == nil || card.Prompt.Id != second.Prompt.Id || !card.Prompt.Relayed {
		t.Errorf("the second prompt no longer waits: %+v", card)
	}
	written("while the second prompt waits", "yes")
	outward.requireWaiting(ctx, t, "while the second prompt waits")

	// the relay's time passes, and the prompt is left to whoever sits at the laptop
	desk.clock.advance(desk.laptop.device.settings.Skill.Attached.PromptRelayTimeout + time.Second)
	if held := claude.call(t, &userFlHarnessCall{Op: "guarded"}); !held.Waiting || held.Decision != "" {
		t.Errorf("past the relay's time the prompt was answered: %+v", held)
	}
	card := desk.await(t, ctx, run, "leaves the prompt to the laptop", func(card *userBot6Card) bool { return card.Prompt != nil && !card.Prompt.Relayed })
	if card.State != "waiting" || card.Prompt.Id != second.Prompt.Id {
		t.Errorf("the prompt past the relay's time reads %+v", card)
	}
	if err := desk.answer(t, run, second.Prompt.Id, true); err == nil {
		t.Error("the phone answered past the relay's time")
	}
	desk.show(ctx, t, "a prompt left to the laptop", run, "It waits for your answer at "+desk.laptop.device.Name)
	written("past the relay's time", "yes")
	if denied := claude.call(t, &userFlHarnessCall{Op: "guarded", Text: "deny"}); denied.Decision != "deny" {
		t.Errorf("the prompt Dana declined at the laptop ended %+v", denied)
	}
	claude.asks++
	written("once declined at the laptop", "yes")
	outward.requireWaiting(ctx, t, "after the prompt was declined at the laptop")
	desk.result(t, ctx, claude, run)
	claude.show(t, desk.closing, task)
}

// `ur hook --wait` in both its forms, run by the harness itself. A shell command
// ends with one task's text, and a monitor stays for a line a task. It ends
// with its session, which a task was still running in.
func userAttach8Told(ctx context.Context, t testing.TB, desk *userAttachDesk, claude *userFlSession) {
	t.Helper()
	// a task is sent to the offer the phone shows, so the phone has to know of the waiter first
	awaitPath := func(path string) {
		t.Helper()
		awaitUserHelp(t, ctx, "the phone's offer of the session by "+path, func() bool {
			raw, err := desk.phone.app.HarnessRuns().Offers()
			if err != nil {
				t.Fatal(err)
			}
			var offers []struct {
				Session string `json:"session"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal([]byte(raw), &offers); err != nil {
				t.Fatal(err)
			}
			return len(offers) == 1 && offers[0].Session == userFlClaudeSession && offers[0].Path == path
		})
	}
	tell := func(form, task string) string {
		t.Helper()
		claude.call(t, &userFlHarnessCall{Op: "watch", Text: form})
		awaitPath("mod")
		run := desk.choose(t, userFlClaudeSession, task, sidecar.HarnessWhenBusyQueue)
		claude.asks++
		if told := claude.call(t, &userFlHarnessCall{Op: "watched"}); !strings.HasSuffix(told.Task, task) {
			t.Errorf("the waiter %q told of %q, want %q", form, told.Task, task)
		}
		desk.took(run)
		if card := desk.card(ctx, t, run, "starts", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" }); card.Reason != "mod" {
			t.Errorf("the task a waiter told of went by %q", card.Reason)
		}
		return run
	}
	counted := tell("", "Count the answers.")
	desk.result(t, ctx, claude, counted)
	awaitPath("hook")
	cut := tell(userAttachFollow, "List the answers.")
	// leaving the harness fails where its waiter stays behind (endWatch)
	claude.close(t)
	if card := desk.awaitState(t, ctx, cut, "stopped"); card.Stopped != "session_closed" || card.Result != "" {
		t.Errorf("the task its session closed under reads %+v", card)
	}
	if transcript := claude.transcript(t); strings.Count(transcript, "Count the answers.") != 1 || strings.Count(transcript, "List the answers.") != 1 {
		t.Error("the session did not take each task once")
	}
}

// The attached App of the case: the conversation Dana has open in Antigravity,
// and every command ur gave its agentapi.
type userAttach8App struct {
	process   sidecar.ProcessIdentity
	session   string
	directory string

	stateLock sync.Mutex
	sent      [][]string
}

const userAttach8Agentapi = "/opt/recorded-antigravity/agentapi"

var _ sidecar.AttachedAppCommand = (*userAttach8App)(nil)

// See sidecar.AttachedSessionCommand.
func (self *userAttach8App) VerifiedPath(_ context.Context, process sidecar.ProcessIdentity, name string) (string, error) {
	if process != self.process || name != "agentapi" {
		return "", errors.New("the App has no such program")
	}
	return userAttach8Agentapi, nil
}

// See sidecar.AttachedSessionCommand.
func (self *userAttach8App) Submit(_ context.Context, process sidecar.ProcessIdentity, program string, args []string) error {
	if process != self.process {
		return errors.New("another process than the App's")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sent = append(self.sent, append([]string{program}, args...))
	return nil
}

// See sidecar.AttachedAppCommand.
func (self *userAttach8App) Session() string {
	return self.session
}

// See sidecar.AttachedAppCommand.
func (self *userAttach8App) Directory() string {
	return self.directory
}

// Every command the App was given, its program first.
func (self *userAttach8App) commands() [][]string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.sent)
}

// The managed Google plan's machine, which only notes what it is asked to do. An
// open App session is the person's own and has nothing to do with it (section
// 46). The picker may ask which machines there are, and hears of none.
type userAttach8Plan struct {
	stateLock sync.Mutex
	calls     []string
}

var _ sidecar.GooglePlanLink = (*userAttach8Plan)(nil)

// Notes a call to the managed plan, which the case makes no use of.
func (self *userAttach8Plan) called(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls = append(self.calls, name)
	return errors.New("the managed plan takes nothing here")
}

// Everything the plan's machine was asked to do.
func (self *userAttach8Plan) asked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.calls)
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Offers(context.Context) ([]*sidecar.GooglePlanOffer, error) {
	return nil, nil
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Begin(context.Context, string) (*sidecar.GooglePlanChallenge, error) {
	return nil, self.called("begin")
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) SendCode(context.Context, string, string) error {
	return self.called("send code")
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Disconnect(context.Context, string) error {
	return self.called("disconnect")
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Run(context.Context, *sidecar.GooglePlanTask) (*sidecar.GooglePlanEvent, error) {
	return nil, self.called("run")
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Steer(context.Context, sidecar.Id, sidecar.Id, string) error {
	return self.called("steer")
}

// See sidecar.GooglePlanLink.
func (self *userAttach8Plan) Stop(context.Context, sidecar.Id, sidecar.Id) error {
	return self.called("stop")
}

// Puts programs of these names first on PATH, each of which notes that it ran.
// Answers what did.
func trapUserAttach8Programs(t testing.TB, names ...string) func() []string {
	t.Helper()
	directory := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("#!/bin/sh\n: > \""+directory+"/ran-"+name+"\"\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return func() []string {
		ran, err := filepath.Glob(filepath.Join(directory, "ran-*"))
		if err != nil {
			t.Fatal(err)
		}
		return ran
	}
}

// The sessions of the harnesses that hear of a task in a form of their own.
var userAttach8Harnesses = []*userPar12Harness{
	userPar12Claude,
	{binary: "copilot", client: "copilot-cli", version: "1.0.118", project: "atlas"},
	{binary: "grok", client: "grok-shell-recorded", version: "1.0.97", project: "tools"},
	{binary: "agy", client: "antigravity-client", version: "1.5.24", project: "app"},
}

// A permission's wait at the session, as its hook sees it.
type userAttach8Wait struct {
	answer string
	err    error
}

// The harnesses `ur install` sets up in no release yet, recorded at the hook
// and the relay: a monitor's line, a shell command's exit, a pull's text and
// the App's one command each bring the idle session its task once. Two sessions
// then ask Dana at the same time. She answers one. The other passes the relay's
// time, and every wait still open ends with its session.
func TestE2eUserAttach8Waits(t *testing.T) {
	qualification := newUserVariantRun(t, "ATTACH-8", "default")
	closing := newCaseClose(t, "ATTACH-8", nil)
	closing.leaveOut("the case gives each session its task once, asks every waiter for it again, and counts the App's commands", sidecartest.CaseCheckOnce)
	closing.leaveOut("each session's own plan pays for its tasks, and the case reads that the managed plan was asked for nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case follows each task on the asking phone to its end; ATTACH-9 reads such a task's signed entries", sidecartest.CaseCheckRecord)
	ran := trapUserAttach8Programs(t, "agy", "agentapi")
	clock := newParClock()
	commit := strings.Repeat("a8", 20)
	for _, path := range []sidecar.AttachedReleasePathForTest{{Binary: "copilot", Path: "notification"}, {Binary: "grok", Path: "monitor"},
		{Binary: "agy", Path: "pull"}, {Binary: "agy", Path: "sidecar"}} {
		index := slices.IndexFunc(userAttach8Harnesses, func(harness *userPar12Harness) bool { return harness.binary == path.Binary })
		path.Version = userAttach8Harnesses[index].version
		sidecar.OpenAttachedReleaseForTest(t, commit, path)
	}
	extension := &directComputeExtension{world: userAttachAnswers, device: func(core *sidecar.SidecarSettings) { userAttachClock(core, clock) }}
	withUserPar12Harnesses(t, "dana-attach-8", extension, userAttach8Harnesses, func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		plan := &userAttach8Plan{}
		for _, running := range []*sidecar.Sidecar{desk.laptop, desk.sender.Sidecar()} {
			// a release that keeps the managed plan closed has no way to call it at all
			if remove, err := running.InstallGooglePlanLink(plan); err == nil {
				defer remove()
			} else if !errors.Is(err, sidecar.ErrPlanSigninDark) {
				t.Fatal(err)
			}
		}
		sessions, closers := map[string]*userPar12Session{}, map[string]func(){}
		for index, harness := range userAttach8Harnesses {
			sessions[harness.binary], closers[harness.binary] = desk.open(ctx, t, 73+index, harness)
			defer closers[harness.binary]()
			sessions[harness.binary].show(ctx, t, true)
		}
		// The phone hears no answer to the first task it sends one of the sessions, and sends it again. A lost store would
		// withdraw every session instead (QD-2166).
		tasked := userAttach8Harnesses[qualification.Seed%uint64(len(userAttach8Harnesses))].binary
		disturbed := qualification.Disturb(t, desk.world, 0, 1, userLostPush(1, desk.inboxIds[tasked]))
		userAttach8Forms(ctx, t, desk, sessions)
		userAttach8Shows(t, desk, closing, "the finished tasks", "Done by grok.", "Done by agy.", "Done by copilot.")
		userAttach8AppSends(ctx, t, desk, sessions["agy"])
		userAttach8Shows(t, desk, closing, "the App's finished task", "The screen is open.")
		userAttach8Ends(ctx, t, desk, closing, clock, sessions, closers)
		disturbed()
		if asked := plan.asked(); len(asked) != 0 {
			t.Errorf("the managed plan was asked to %v", asked)
		}
		if programs := ran(); len(programs) != 0 {
			t.Errorf("ur ran %v from PATH", programs)
		}
		for what, text := range map[string]string{"a task's answer": "The screen is open.", "a command that asks": "lpr atlas.md"} {
			closing.Plant(closing.currentCapture(), what, text)
		}
		closing.finish(ctx, t)
		qualification.Complete()
	})
}

// Gives the close the phone's list of tasks as it stands, which must say each of
// says.
func userAttach8Shows(t testing.TB, desk *userPar12Desk, closing *caseClose, what string, says ...string) {
	t.Helper()
	raw, err := desk.phone.runs.List()
	if err != nil {
		t.Fatalf("list the phone's tasks: %v", err)
	}
	closing.Screens().Showed("phone", what, raw)
	closing.Screens().Says("phone", what, says...)
}

// Sends a task from the phone to one session.
func userAttach8Send(ctx context.Context, t testing.TB, desk *userPar12Desk, session *userPar12Session, task string) string {
	t.Helper()
	return desk.phone.start(ctx, t, map[string]any{"model": session.model, "task": task, "when_busy": string(sidecar.HarnessWhenBusyQueue)})
}

// Checks one delivery, answers it at the session's next turn end, and waits for
// the answer on the phone.
func userAttach8Answer(ctx context.Context, t testing.TB, desk *userPar12Desk, session *userPar12Session, delivery *sidecar.AttachedDelivery, run, task string) {
	t.Helper()
	if delivery == nil || delivery.Thread.String() != run || !strings.HasSuffix(delivery.Text, task) {
		t.Fatalf("the %s session was handed %+v, want %s %q", session.relay.Binary, delivery, run, task)
	}
	answer := "Done by " + session.relay.Binary + "."
	if err := session.host.Complete(ctx, session.relay, session.name, "hook", delivery.Thread, answer, "completed", ""); err != nil {
		t.Fatalf("answer %q: %v", task, err)
	}
	if card := awaitUserAttachCard(ctx, t, desk.phone, run, "ends", userPar12Over); card.State != "finished" || card.Result != answer {
		t.Errorf("the task the %s session took reads %+v", session.relay.Binary, card)
	}
}

// Binds a waiter to the session, as `ur hook --wait` does in the daemon.
func userAttach8Watch(ctx context.Context, t testing.TB, session *userPar12Session, path string) *sidecar.AttachedHarnessWatch {
	t.Helper()
	watch, err := session.host.BeginWatch(ctx, session.relay, session.name)
	if err != nil {
		t.Fatalf("wait for the %s session's next task: %v", session.relay.Binary, err)
	}
	route, err := session.host.Route(ctx, session.relay, session.name)
	if err != nil || route.Path != path || !watch.Current(route) {
		t.Fatalf("the %s session's waiter goes by %+v, want %s: %v", session.relay.Binary, route, path, err)
	}
	return watch
}

// 2. A monitor gets a line, a shell command gets an exit and the hook after it
// the text, and a pull gets the text.
func userAttach8Forms(ctx context.Context, t testing.TB, desk *userPar12Desk, sessions map[string]*userPar12Session) {
	t.Helper()
	for _, form := range []struct{ binary, path, task string }{
		{binary: "grok", path: "monitor", task: "List the tools."},
		{binary: "agy", path: "pull", task: "List the screens."},
	} {
		session := sessions[form.binary]
		watch := userAttach8Watch(ctx, t, session, form.path)
		if early, err := watch.Next(ctx); err != nil || early != nil {
			t.Fatalf("the %s waiter took %+v before any task: %v", form.binary, early, err)
		}
		run := userAttach8Send(ctx, t, desk, session, form.task)
		var delivery *sidecar.AttachedDelivery
		awaitPassiveVaultT3(t, ctx, "the "+form.path+"'s task", func(ctx context.Context) (bool, error) {
			var err error
			delivery, err = watch.Next(ctx)
			return delivery != nil, err
		})
		if again, err := watch.Next(ctx); err != nil || again != nil {
			t.Errorf("the %s waiter was given its task again: %+v, %v", form.binary, again, err)
		}
		if err := watch.Close(ctx); err != nil {
			t.Fatal(err)
		}
		userAttach8Answer(ctx, t, desk, session, delivery, run, form.task)
	}

	copilot := sessions["copilot"]
	watch := userAttach8Watch(ctx, t, copilot, "notification")
	if watch.Wake() {
		t.Error("the shell command ended with no task to tell of")
	}
	const draw = "Draw the atlas."
	run := userAttach8Send(ctx, t, desk, copilot, draw)
	awaitPassiveVaultT3(t, ctx, "the shell command's exit", func(context.Context) (bool, error) { return watch.Wake(), nil })
	if card := awaitUserAttachCard(ctx, t, desk.phone, run, "is read", func(card *sidecar.DaemonRunCard) bool { return card.Acknowledged }); card.State != "queued" {
		t.Errorf("an exit alone started the task: %+v", card)
	}
	if err := watch.Close(ctx); err != nil {
		t.Fatal(err)
	}
	told, err := copilot.host.Notification(ctx, copilot.relay, copilot.name)
	if err != nil {
		t.Fatalf("the notification after the exit: %v", err)
	}
	if again, err := copilot.host.Notification(ctx, copilot.relay, copilot.name); err == nil {
		t.Errorf("one exit brought a second notification: %+v", again)
	}
	userAttach8Answer(ctx, t, desk, copilot, told, run, draw)
}

// 3. The App's companion gives its own agentapi one documented command for the
// conversation Dana chose.
func userAttach8AppSends(ctx context.Context, t testing.TB, desk *userPar12Desk, agy *userPar12Session) {
	t.Helper()
	app := &userAttach8App{process: agy.relay.Process, session: agy.name, directory: agy.hook.Directory}
	for what, other := range map[string]*userAttach8App{
		"conversation": {process: app.process, session: "recorded-other", directory: app.directory},
		"project":      {process: app.process, session: app.session, directory: t.TempDir()},
	} {
		if _, err := agy.host.BeginAppWatch(ctx, agy.relay, "", other); err == nil || len(other.commands()) != 0 {
			t.Errorf("the App's companion took another %s and ran %v", what, other.commands())
		}
	}
	if _, err := agy.host.BeginAppWatch(ctx, agy.relay, agy.name, app); err == nil {
		t.Error("the companion's caller chose the conversation")
	}
	watch, err := agy.host.BeginAppWatch(ctx, agy.relay, "", app)
	if err != nil {
		t.Fatalf("wait for the App's next task: %v", err)
	}
	const open = "Open the settings screen; say --force and $(id)."
	run := userAttach8Send(ctx, t, desk, agy, open)
	awaitPassiveVaultT3(t, ctx, "the App's command", func(ctx context.Context) (bool, error) { return watch.Submit(ctx) })
	if again, err := watch.Submit(ctx); err != nil || again {
		t.Errorf("the App was given its task again: %t, %v", again, err)
	}
	if err := watch.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{userAttach8Agentapi, "send-message", agy.name, "--", open}; len(app.commands()) != 1 || !slices.Equal(app.commands()[0], want) {
		t.Errorf("the App was given %q, want one %q", app.commands(), want)
	}
	card := awaitUserAttachCard(ctx, t, desk.phone, run, "starts", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" })
	if card.Reason != "sidecar" {
		t.Errorf("the App's task went by %q", card.Reason)
	}
	thread, err := sidecar.ParseAgentThreadId(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := agy.host.Complete(ctx, agy.relay, agy.name, "hook", thread, "The screen is open.", "completed", ""); err != nil {
		t.Fatalf("answer the App's task: %v", err)
	}
	if card := awaitUserAttachCard(ctx, t, desk.phone, run, "ends", userPar12Over); card.Result != "The screen is open." {
		t.Errorf("the App's finished task reads %+v", card)
	}
}

// 1 and 2. Claude Code's and Copilot's tasks ask at the same time. The answer to
// one is good for it alone, and the other's wait ends at the relay's time. A
// prompt and three waiters that nobody answers end with their sessions.
func userAttach8Ends(ctx context.Context, t testing.TB, desk *userPar12Desk, closing *caseClose, clock *parClock, sessions map[string]*userPar12Session, closers map[string]func()) {
	t.Helper()
	claude, copilot := sessions["claude"], sessions["copilot"]
	begin := func(session *userPar12Session, task string) string {
		t.Helper()
		run := userAttach8Send(ctx, t, desk, session, task)
		var delivery *sidecar.AttachedDelivery
		awaitPassiveVaultT3(t, ctx, "the "+session.relay.Binary+" session's task", func(ctx context.Context) (bool, error) {
			var err error
			delivery, err = session.host.Next(ctx, session.relay, session.name, "hook", true)
			return delivery != nil, err
		})
		if delivery.Thread.String() != run {
			t.Fatalf("the %s session took %+v, want %s", session.relay.Binary, delivery, run)
		}
		session.show(ctx, t, false)
		return run
	}
	permission := func(session *userPar12Session, run, command, before string) (string, <-chan *userAttach8Wait) {
		t.Helper()
		thread, err := sidecar.ParseAgentThreadId(run)
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan *userAttach8Wait, 1)
		go func() {
			answer, err := session.host.PermissionFor(ctx, session.relay, session.name, "hook", thread, "Bash", command, true)
			ended <- &userAttach8Wait{answer: answer, err: err}
		}()
		card := awaitUserAttachCard(ctx, t, desk.phone, run, "shows its prompt", func(card *sidecar.DaemonRunCard) bool {
			return card.Prompt != nil && card.Prompt.Id != before
		})
		if card.State != "waiting" || !card.Prompt.Relayed || card.Prompt.Text != command {
			t.Errorf("the phone shows %+v for %q", card.Prompt, command)
		}
		return card.Prompt.Id, ended
	}
	wait := func(what string, ended <-chan *userAttach8Wait) *userAttach8Wait {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, userAttach8Bound)
		defer cancel()
		select {
		case one := <-ended:
			return one
		case <-bounded.Done():
			t.Fatalf("%s never ended", what)
			return nil
		}
	}
	answer := func(run, prompt string) error {
		return desk.phone.runs.Answer(string(userProgramJson(t, map[string]any{"run": run, "prompt": prompt, "allow": true})))
	}

	notes, atlas := begin(claude, "Print the notes."), begin(copilot, "Print the atlas.")
	notesPrompt, notesWait := permission(claude, notes, "lpr notes.md", "")
	atlasPrompt, atlasWait := permission(copilot, atlas, "lpr atlas.md", "")
	userAttach8Shows(t, desk, closing, "the two prompts", "lpr notes.md", "lpr atlas.md")
	if err := answer(notes, atlasPrompt); err == nil {
		t.Error("one task took the answer to another's prompt")
	}
	if err := answer(notes, notesPrompt); err != nil {
		t.Fatalf("allow the first task's command: %v", err)
	}
	if allowed := wait("the answered prompt", notesWait); allowed.answer != "allow" || allowed.err != nil {
		t.Errorf("the answered prompt ended %+v", allowed)
	}
	if card := awaitUserAttachCard(ctx, t, desk.phone, atlas, "still asks", func(card *sidecar.DaemonRunCard) bool { return card.State != "" }); card.State != "waiting" ||
		card.Prompt == nil || card.Prompt.Id != atlasPrompt || !card.Prompt.Relayed || len(atlasWait) != 0 {
		t.Errorf("the other task's prompt no longer waits: %+v", card)
	}
	clock.advance(sidecar.DefaultAttachedHarnessSettings().PromptRelayTimeout + time.Second)
	if late := wait("the prompt past the relay's time", atlasWait); late.answer != "" || late.err == nil {
		t.Errorf("the unanswered prompt ended %+v", late)
	}
	if card := awaitUserAttachCard(ctx, t, desk.phone, atlas, "leaves the prompt to the laptop", func(card *sidecar.DaemonRunCard) bool {
		return card.Prompt != nil && !card.Prompt.Relayed
	}); card.State != "waiting" || card.Prompt.Id != atlasPrompt {
		t.Errorf("the prompt past the relay's time reads %+v", card)
	}
	if err := answer(atlas, atlasPrompt); err == nil {
		t.Error("the phone answered past the relay's time")
	}

	// the same command asks again, and its session closes on it
	_, again := permission(claude, notes, "lpr notes.md", notesPrompt)
	watches := map[string]*sidecar.AttachedHarnessWatch{}
	for binary, path := range map[string]string{"grok": "monitor", "agy": "pull"} {
		watches[binary] = userAttach8Watch(ctx, t, sessions[binary], path)
	}
	for _, closeSession := range closers {
		closeSession()
	}
	if cut := wait("the closed session's prompt", again); cut.answer != "" || cut.err == nil {
		t.Errorf("the closed session's prompt ended %+v", cut)
	}
	for binary, watch := range watches {
		if left, err := watch.Next(ctx); err == nil || left != nil {
			t.Errorf("the closed %s session's waiter goes on with %+v", binary, left)
		}
		if _, err := watch.Renew(ctx); err == nil {
			t.Errorf("the closed %s session's waiter was renewed", binary)
		}
	}
	for _, run := range []string{notes, atlas} {
		if card := awaitUserAttachCard(ctx, t, desk.phone, run, "ends with its session", userPar12Over); card.Stopped != "session_closed" || card.Result != "" || card.Prompt != nil {
			t.Errorf("the task its session closed under reads %+v", card)
		}
	}
}

// Longer than any wait here takes to notice its end.
const userAttach8Bound = 20 * time.Second
