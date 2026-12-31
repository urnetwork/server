//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What PICK-3 adds to the PICK world: the console at a person's desktop, with the type it remembers, and a program that
// runs there on its approved schedule. Nothing here chooses a type.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the program's one agent is told to do.
const userPickNightly = "Say which of last night's tests failed."

// The desktop's terminal, whose daemon also serves the person's programs.
func (self *userPickSeat) consoleTerminal(t testing.TB, ctx context.Context) *userGatewayCli {
	t.Helper()
	cli := self.terminal(t, ctx)
	for _, method := range append(sidecar.ProgramDaemonMethods(cli.daemon), sidecar.ProgramScheduleDaemonMethods(cli.daemon)...) {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return cli
}

// Opens a window at the terminal with a new session of ur harness in it.
func (self *userPickSeat) window(t testing.TB, ctx context.Context, cli *userGatewayCli, agent string) *userPar12Console {
	t.Helper()
	return openUserPar12Console(ctx, t, agent, cli.command(ctx, cli.executable, "harness", "--agent", agent))
}

// The person types text, with a canary in it, into the window, and the run answers and stops there.
func (self *userPickSeat) typed(t testing.TB, ctx context.Context, window *userPar12Console, text, answer string) {
	t.Helper()
	window.enter(ctx, t, text+" "+self.world.T3().Net().Capture().CanaryText("a prompt in the console"))
	screen := window.await(ctx, t, fmt.Sprintf("the answer %q", answer), func(screen *userPar12Screen) bool {
		return screen.holds(answer) && !screen.holds("[Stop]")
	})
	self.closing.Screens().Showed(self.name, window.agent, screen.String())
	self.closing.Screens().Says(self.name, window.agent, answer)
}

// Waits until the window's picker stands on task, with its first row chosen, and answers that row as the screen has it.
func (self *userPickSeat) awaitFor(t testing.TB, ctx context.Context, window *userPar12Console, task sidecar.PickerTask) string {
	t.Helper()
	chosen := ""
	screen := window.await(ctx, t, "For "+task.Label(), func(screen *userPar12Screen) bool {
		if !screen.holds("For  ‹ " + task.Label() + " ›") {
			return false
		}
		for _, row := range screen.rows {
			if line, ok := strings.CutPrefix(row, "› "); ok {
				chosen = line
				return true
			}
		}
		return false
	})
	self.closing.Screens().Showed(self.name, window.agent+"'s For row", screen.String())
	return chosen
}

// Goes down the window's open picker to its last row, and answers the screen with Show all chosen as on says it is.
func (self *userPickSeat) awaitShowAll(t testing.TB, ctx context.Context, window *userPar12Console, task sidecar.PickerTask, on bool) *userPar12Screen {
	t.Helper()
	const row = "› Show all · "
	self.awaitFor(t, ctx, window, task)
	screen := window.await(ctx, t, "a chosen row", func(screen *userPar12Screen) bool { return strings.HasPrefix(screen.prompt(), "› ") })
	for !strings.HasPrefix(screen.prompt(), row) {
		chosen := screen.prompt()
		window.press(t, userPar12Down)
		screen = window.await(ctx, t, "the row after "+chosen, func(screen *userPar12Screen) bool {
			return strings.HasPrefix(screen.prompt(), "› ") && screen.prompt() != chosen
		})
	}
	if screen.prompt() != row+strconv.FormatBool(on) {
		t.Errorf("%s's picker ends in %q, want Show all %t", window.agent, screen.prompt(), on)
	}
	self.closing.Screens().Showed(self.name, window.agent+"'s Show all", screen.String())
	return screen
}

// Takes the window's Show all row, and waits for the list it asks for.
func (self *userPickSeat) turnShowAll(t testing.TB, ctx context.Context, window *userPar12Console) {
	t.Helper()
	window.press(t, userPar12Enter)
	window.await(ctx, t, "the other list", func(screen *userPar12Screen) bool {
		return strings.HasPrefix(screen.prompt(), "› ") && !strings.HasPrefix(screen.prompt(), "› Show all")
	})
}

// The type and the model of the device's open agent of that name, as its Harness runs it.
func (self *userPickSeat) running(t testing.TB, name string) (sidecar.PickerTask, string) {
	t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range harness.Agents() {
		if agent.Name() == name {
			return sidecar.PickerTask(sidecar.HarnessAgentTask(agent)), sidecar.HarnessAgentModel(agent)
		}
	}
	t.Errorf("%s runs no %s", self.name, name)
	return "", ""
}

// Checks what the device's open agent of that name runs as.
func (self *userPickSeat) checkRunning(t testing.TB, name string, task sidecar.PickerTask, model string) {
	t.Helper()
	if gotTask, gotModel := self.running(t, name); gotTask != task || gotModel != model {
		t.Errorf("%s runs %s as %q on %q, want %q on %q", self.name, name, gotTask, gotModel, task, model)
	}
}

// Sends what the device has recorded so far, so that the vault holds it before what another device writes next.
func (self *userPickSeat) flush(t testing.TB, ctx context.Context) {
	t.Helper()
	record, err := self.device.Sidecar().Record()
	if err == nil {
		err = flushCaseRecord(ctx, record)
	}
	if err != nil {
		t.Fatalf("send %s's record: %v", self.name, err)
	}
}

// Waits until the vault, as this device reads it, holds a run of each of these names with its type and no other.
func (self *userPickSeat) awaitRecordedTypes(t testing.TB, ctx context.Context, want map[string]sidecar.PickerTask) {
	t.Helper()
	store, err := self.device.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the types of the person's runs in the vault", func() (bool, error) {
		versions, err := store.List(ctx)
		if err != nil {
			return false, err
		}
		got := map[string]sidecar.PickerTask{}
		for _, version := range versions {
			for _, agent := range version.Program.Agents {
				got[agent.Spec.Name] = sidecar.PickerTask(agent.Spec.Task)
			}
		}
		if !maps.Equal(got, want) {
			return false, fmt.Errorf("the vault holds %v, want %v", got, want)
		}
		return true, nil
	})
}

// A program of the person's that the desktop runs, and the desktop's app over the daemon that runs it.
type userPickProgram struct {
	id   sidecar.Id
	name string
	app  *sdk.Sidecar
}

// Keeps a program whose manifest declares task, and schedules it once on this desktop, a minute or two from now. The
// person reviews it in the desktop's app and approves it on phone.
func (self *userPickSeat) schedule(t testing.TB, ctx context.Context, cli *userGatewayCli, phone *userPickSeat, name string, task sidecar.PickerTask, model string) *userPickProgram {
	t.Helper()
	core := self.device.Sidecar()
	gate, err := self.world.InstallApprovalGate(ctx, self.device.T3Device)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := cli.daemon.HostLocalProgramSchedules(core.Identity().NetworkId)
	if err != nil {
		t.Fatalf("host the desktop's schedules: %v", err)
	}
	t.Cleanup(remove)
	tools := []string{"read"}
	program := &userPickProgram{id: sidecar.NewId(), name: name, app: openUserCache9App(t, cli)}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Source: sidecar.RecordSourceApprover, Confirmed: true, Program: &sidecar.Program{
		Id: program.id, Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Runs the night's tests", Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Tester", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Task: string(task), Instructions: userPickNightly,
			// turns off the independent review every program starts with (§49.10), which IREV's cases read
			Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"},
			// the case holds the run's one answer, which is no reason to ask for it twice
			Hedge: sidecar.HarnessHedgeOff,
		}}},
	}}); err != nil {
		t.Fatalf("keep %s: %v", name, err)
	}
	self.flush(t, ctx)

	due := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Minute)
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + due.Format("2006-01-02 15:04"), Zone: "UTC", Runner: core.Identity().SidecarId.String(), RunnerName: "Dana's desktop",
		Tools: tools, RunBudgetNanoUsd: 1_000_000_000, MonthBudgetNanoUsd: 10_000_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	review := readUserBotAgentsJson[sidecar.ProgramPageScheduleReview](t, func() (string, error) {
		return program.app.Programs().ReviewSchedule(program.id.String(), string(draft))
	})
	file := func(want string) *sidecar.ProgramPageScheduleFiled {
		t.Helper()
		filed := readUserBotAgentsJson[sidecar.ProgramPageScheduleFiled](t, func() (string, error) { return program.app.Programs().Schedule(review.ReviewId) })
		if filed.State != want {
			t.Fatalf("the schedule of %s is %s, want %s", name, filed.State, want)
		}
		return filed
	}
	pending := file(sidecar.ProgramPageStatePending)
	if pending.ApprovalId == nil {
		t.Fatalf("the schedule of %s waits on no approval", name)
	}
	self.flush(t, ctx)
	approver, err := phone.device.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
	requestSha256 := ""
	userRecoveryWait(ctx, t, "the schedule's approval on the phone", func() (bool, error) {
		items, err := approver.Pending(ctx)
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
			return item.ApprovalId == *pending.ApprovalId && item.Render != nil && item.Render.Whole()
		})
		if 0 <= index {
			requestSha256 = items[index].RequestSha256
		}
		return 0 <= index, err
	})
	if err := approver.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the schedule on the phone: %v", err)
	}
	phone.flush(t, ctx)
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	file(sidecar.ProgramPageStateFiled)
	if !time.Now().Before(due) {
		t.Fatalf("the schedule was filed after it was due at %s", due)
	}
	return program
}

// The program's page (T14) as the desktop's app opens it.
func (self *userPickProgram) page(t testing.TB) *sidecar.ProgramPage {
	t.Helper()
	return readUserBotAgentsJson[sidecar.ProgramPage](t, func() (string, error) { return self.app.Programs().Show(self.id.String()) })
}

// Has the device's own model answer its next call with text.
func (self *userPickSeat) answerLocal(t testing.TB, model, text string) {
	t.Helper()
	if err := self.world.engines[self.device].Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, Text: []string{text},
		Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
		t.Fatal(err)
	}
}

// Has Chutes' model answer its next call with text once the stall it answers is released.
func (self *userPickWorld) answerHeld(t testing.TB, model, text string) *computetest.ScriptedStall {
	t.Helper()
	stall := computetest.NewScriptedStall(0)
	if err := self.chutes.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, Text: []string{text}, Stall: stall,
		Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
		t.Fatal(err)
	}
	return stall
}
