//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The surfaces a person meets the delivery review on: the desktop app, on
// the sdk it binds, and the native `ur`, both on one daemon that hosts the
// person's enrolled device. The daemon holds the real method tables, so a
// confirmation, a refusal and a card read here as they do on a desktop.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// One device's app and terminal.
type userReviewTerminal struct {
	core     *sidecar.Sidecar
	daemon   *sidecar.Daemon
	app      *sdk.Sidecar
	view     *sdk.SidecarHarness
	terminal *userGatewayCli
	events   chan *sidecar.HarnessEvent
	// hears what each command that run and confirm type left on the terminal; nil hears nothing
	printed func(typed, output string)

	stateLock sync.Mutex
	lines     []string
}

// Every event the app has shown.
func (self *userReviewTerminal) shown() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// Keeps one event the app showed.
func (self *userReviewTerminal) show(line string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, line)
}

// The one private runtime directory the case's daemons keep their sockets
// in, short enough for a socket's name.
func userReviewRuntimeDirectory(t testing.TB) string {
	t.Helper()
	if os.Getenv("UR_START3_CLI") == "" {
		t.Skip("requires the native ur CLI in UR_START3_CLI")
	}
	directory, err := os.MkdirTemp("", "irev-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	t.Setenv("XDG_RUNTIME_DIR", directory)
	return directory
}

// Serves core on an instance of its own, and opens the app and the terminal
// on it. A person's own call has no recorded harness above it.
func newUserReviewTerminal(t testing.TB, ctx context.Context, directory, instance string, core *sidecar.Sidecar) *userReviewTerminal {
	t.Helper()
	home := filepath.Join(directory, "home-"+instance)
	stateDirectory := filepath.Join(home, "state", "ur", instance)
	if err := os.MkdirAll(stateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: instance, Home: home, StateDirectory: stateDirectory,
		Version: sidecar.Version, SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	identity := core.Identity()
	if err := daemon.AddSidecar(identity.NetworkId, core); err != nil {
		t.Fatal(err)
	}
	// what the native daemon's status names of a network, which the app binds
	// its calls to
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status := core.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	for _, methods := range [][]*sidecar.DaemonMethod{
		{status, sidecar.DaemonEventsMethod(daemon.Events()), sidecar.DaemonApprovalListMethod(userPendingApprovals(core))},
		userReviewApprovalMethods(core),
		// the hosted devices tell a person's call from one a harness made;
		// without them every caller counts as a harness
		sidecar.HarnessDaemonMethods(daemon.Sidecars),
		sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}),
		sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{Personal: func(context.Context, *sidecar.DaemonCall) bool { return true }}),
		sidecar.DaemonComputeDisclosureMethods(nil),
		sidecar.ProgramDaemonMethods(daemon),
		sidecar.ProgramScheduleDaemonMethods(daemon),
		sidecar.ProgramTemplateDaemonMethods(daemon),
	} {
		for _, method := range methods {
			if err := daemon.RegisterMethod(method); err != nil {
				t.Fatalf("serve %s: %v", method.Name, err)
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the %s daemon: %v", instance, err)
		}
	})
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	// The app names its network in every call, once it has read the daemon's device.
	if err := s5Wait(ctx, func() error {
		if app.GetSidecarId() == nil {
			return errors.New("the app has not read the daemon's device")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	self := &userReviewTerminal{core: core, daemon: daemon, app: app, view: view, events: make(chan *sidecar.HarnessEvent, 1024),
		terminal: &userGatewayCli{executable: os.Getenv("UR_START3_CLI"), home: home, instance: instance, env: []string{
			"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(home, "state"),
			"XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "UR_INSTANCE=" + instance, "TERM=dumb",
		}}}
	listener := view.AddListener(userModelHarnessListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal([]byte(line), event); err != nil {
			t.Errorf("the app's Harness event: %v", err)
			return
		}
		self.show(line)
		select {
		case self.events <- event:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(listener.Close)
	return self
}

// The requests `ur approve` lists and answers for core. The fixture has no
// presence key, so a device's own request is refused here.
func userReviewApprovalMethods(core *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return userPresenceApprovalMethods(core, func() sidecar.SidecarPresenceCheck { return nil })
}

// The approvals that wait at core, as a daemon that hosts its network alone lists them: for a call that names that network
// or none. One that names another by its id is refused, so an app that names the wrong network shows. With them, what the
// devices that wait say of themselves: both are sidecar.DaemonApprovalListMethod's arguments.
func userPendingApprovals(core *sidecar.Sidecar) (pending func(ctx context.Context, network string) ([]*sidecar.SidecarApprovalItem, error),
	claims func(ctx context.Context, network string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]sidecar.SidecarAdmissionClaims,
	signsOut func(ctx context.Context, network string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]*sidecar.SidecarSignsOut,
	signOuts func(ctx context.Context, network string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]string,
) {
	pending = func(_ context.Context, network string) ([]*sidecar.SidecarApprovalItem, error) {
		if id, err := sidecar.ParseId(network); err == nil && core.NetworkId() != nil && id != *core.NetworkId() {
			return nil, fmt.Errorf("network %s is not hosted here", id)
		}
		return core.PendingApprovals()
	}
	claims = func(ctx context.Context, _ string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]sidecar.SidecarAdmissionClaims {
		return core.AdmissionClaims(ctx, items)
	}
	signsOut = func(ctx context.Context, _ string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]*sidecar.SidecarSignsOut {
		return core.AdmissionSignsOut(ctx, items)
	}
	signOuts = func(ctx context.Context, _ string, items []*sidecar.SidecarApprovalItem) map[sidecar.Id]string {
		return core.ApprovalSignOuts(ctx, items)
	}
	return pending, claims, signsOut, signOuts
}

// The same, with a device's own request asked of the presence check that stands when the person answers.
func userPresenceApprovalMethods(core *sidecar.Sidecar, presence func() sidecar.SidecarPresenceCheck) []*sidecar.DaemonMethod {
	return sidecar.DaemonApprovalRequestMethods(&sidecar.DaemonApprovalRequests{
		Pending: func(ctx context.Context, _ string) ([]*sidecar.SidecarRequestItem, error) {
			approver, err := core.ApprovalApprover()
			if err != nil {
				return nil, err
			}
			return approver.Pending(ctx)
		},
		Decide: func(ctx context.Context, _ string, approvalId sidecar.Id, decision *sidecar.SidecarRequestDecision) error {
			approver, err := core.ApprovalApprover()
			if err != nil {
				return err
			}
			return approver.Decide(ctx, approvalId, decision, sidecar.SidecarActConfirmed, presence())
		},
		Cancel: func(ctx context.Context, _ string, approvalId sidecar.Id) error {
			approver, err := core.ApprovalApprover()
			if err != nil {
				return err
			}
			return approver.Cancel(ctx, approvalId, sidecar.SidecarActConfirmed)
		},
		File: func(ctx context.Context, _ string, approvalId sidecar.Id, index int) (*sidecar.SupportFileShown, error) {
			approver, err := core.ApprovalApprover()
			if err != nil {
				return nil, err
			}
			return approver.File(ctx, approvalId, index)
		},
		UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || core.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		},
	})
}

// Opens the agent of this name in the app, or starts it on model. A chat begun while the vault that keeps it is still being
// made is refused, saying so: the person tries again once it is finished.
func (self *userReviewTerminal) open(t testing.TB, name, model string) sidecar.HarnessAgent {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"name": name, "model": model})
	if err != nil {
		t.Fatal(err)
	}
	id, err := self.view.NewAgent(string(raw))
	if err != nil && strings.Contains(err.Error(), sidecar.ErrSessionJournalSpooled.Error()) {
		awaitUserVaultReady(t.Context(), t, self.core)
		id, err = self.view.NewAgent(string(raw))
	}
	if err != nil {
		t.Fatalf("open %s in the app: %v", name, err)
	}
	agentId, err := sidecar.ParseId(id)
	if err != nil {
		t.Fatal(err)
	}
	harness, err := self.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := harness.Agent(agentId)
	if !ok || agent.Name() != name {
		t.Fatalf("the app opened another agent than %s", name)
	}
	return agent
}

// An agent the app opened and the folder it works in.
type userReviewFolder struct {
	agent sidecar.HarnessAgent
	path  string
}

// Opens the agent as open does, and finds the folder it was given in the
// person's workspace.
func (self *userReviewTerminal) openIn(t testing.TB, workspace, name, model string) *userReviewFolder {
	t.Helper()
	before, err := agentFolders(workspace)
	if err != nil {
		t.Fatal(err)
	}
	folder := &userReviewFolder{agent: self.open(t, name, model)}
	after, err := agentFolders(workspace)
	if err != nil {
		t.Fatal(err)
	}
	opened := slices.DeleteFunc(after, func(entry os.DirEntry) bool {
		return slices.ContainsFunc(before, func(known os.DirEntry) bool { return known.Name() == entry.Name() })
	})
	if len(opened) != 1 || !opened[0].IsDir() {
		t.Fatalf("%s opened %d folders", name, len(opened))
	}
	folder.path = filepath.Join(workspace, opened[0].Name())
	return folder
}

// Puts the person's files in the agent's folder.
func (self *userReviewFolder) write(t testing.TB, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(self.path, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// What the app showed of one turn, up to its end.
type userReviewTurn struct {
	starts, checks int
	// the run's charge after each call, as the app's meter counts it
	charges []uint64
	reviews []*sidecar.HarnessEvent
	settled *sidecar.HarnessEvent
	reason  string
	message string
}

// Follows agent's turn in the app to its end. Nothing a review does may
// open an approval or a question of its own.
func (self *userReviewTerminal) turn(t testing.TB, ctx context.Context, agent sidecar.HarnessAgent) *userReviewTurn {
	t.Helper()
	turn := &userReviewTurn{}
	for {
		select {
		case event := <-self.events:
			if event.Agent != agent.Id().String() {
				continue
			}
			switch event.Type {
			case sidecar.HarnessEventAgentStart:
				turn.starts++
			case sidecar.HarnessEventUsage:
				var charge uint64
				if event.Decode("runNanoUsd", &charge) {
					turn.charges = append(turn.charges, charge)
				}
			case sidecar.HarnessEventReview:
				turn.checks++
				turn.reviews = append(turn.reviews, event)
			case sidecar.HarnessEventApprovalPending, sidecar.HarnessEventUiRequest:
				asked := ""
				if request := event.UiRequest(); request != nil {
					asked = request.Title + "\n" + request.Message
				}
				t.Fatalf("%s's turn asked for more: %s %s", agent.Name(), event.Type, asked)
			case sidecar.HarnessEventAgentSettled:
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
				turn.settled = event
				event.Decode("stopReason", &turn.reason)
				event.Decode("errorMessage", &turn.message)
				return turn
			}
		case <-ctx.Done():
			t.Fatalf("follow %s in the app: %v", agent.Name(), ctx.Err())
		}
	}
}

// Runs one command that needs no confirmation and answers what it printed.
func (self *userReviewTerminal) run(t testing.TB, ctx context.Context, args ...string) string {
	t.Helper()
	output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, args...))
	if err != nil {
		t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	if self.printed != nil {
		self.printed(strings.Join(args, " "), string(output))
	}
	return string(output)
}

// Runs one command that asks on the terminal, once it showed text, and
// gives the person's answer.
func (self *userReviewTerminal) confirm(t testing.TB, ctx context.Context, text string, answer string, args ...string) string {
	t.Helper()
	_, output := self.asked(t, ctx, text, answer, args...)
	return output
}

// As confirm, with what stood on the terminal before the question took its answer.
func (self *userReviewTerminal) asked(t testing.TB, ctx context.Context, text string, answer string, args ...string) (string, string) {
	t.Helper()
	question, output, err := answerUserCliTerminal(t, self.terminal.command(ctx, self.terminal.executable, args...), text, "[y/N] ", answer, nil)
	if err != nil {
		t.Fatalf("ur %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	if self.printed != nil {
		self.printed(strings.Join(args, " "), question+"[y/N] "+answer+"\n"+string(output))
	}
	return question, string(output)
}

// Dana's yes to a switch of her reviewers, whose question her terminal must show.
func (self *userReviewTerminal) switches(t testing.TB, ctx context.Context, device, question string, args ...string) {
	t.Helper()
	shown, output := self.asked(t, ctx, question, "y", append([]string{"harness", "reviewer"}, args...)...)
	sayUserReview(device, irevSwitch, shown+output, question)
}

// Types text at name's agent in a terminal of its own, as its person, waits
// until every one of shown is on it, and leaves with the run still open. A
// pipe is no person's terminal, and is not shown a review.
func (self *userReviewTerminal) prompt(t testing.TB, ctx context.Context, name, text string, shown ...string) string {
	t.Helper()
	terminal := openDue26Terminal(ctx, t, self.terminal, name)
	terminal.enter(t, text)
	for _, line := range shown {
		terminal.awaitText(ctx, t, line)
	}
	terminal.quit(ctx, t)
	return terminal.text()
}

// Decodes one of the app's JSON answers.
func userReviewJson[T any](t testing.TB, raw string, err error) *T {
	t.Helper()
	value := new(T)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), value); err != nil {
		t.Fatalf("the app's answer does not read: %v", err)
	}
	return value
}

// Chooses agent's reviewer as the app does: the preview first, then the
// person's tap on what it showed. scope is an agent, a program or neither.
func (self *userReviewTerminal) choose(t testing.TB, agent, program, model string) *sidecar.HarnessReviewerPreview {
	t.Helper()
	raw, err := self.view.ReviewerPreview(agent, program, model)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if preview.Quote == "" || preview.Summary == "" {
		t.Fatalf("the reviewer sheet for %q showed nothing to agree to", fmt.Sprint(agent, program, model))
	}
	if err := self.view.SetReviewer(agent, program, model, preview.Quote, true); err != nil {
		t.Fatalf("save the reviewer the app showed: %v", err)
	}
	return preview
}
