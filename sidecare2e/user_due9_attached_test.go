//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-9's later work in a session another harness has open on Dana's laptop. The
// session is a recording of Claude's hooks, which takes, works on and stops a run
// as the harness does. Its agent, record, queue and signed runs are the product's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Opens Dana's laptop with a Claude session at rest on it, and sidecar's own
// Harness, whose runs alone go by the case's clock. The desk ends the case with closing.
func withDue9AttachedDesk(t *testing.T, closing *caseClose, run func(testing.TB, context.Context, *due6Desk, *userPar12Runs, *userPar12Session)) {
	t.Helper()
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: settings.Models})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	clock := newDue6Clock()
	extension := &directComputeExtension{device: func(core *sidecar.SidecarSettings) {
		if core.Harness == nil {
			core.Harness = sidecar.DefaultHarnessSettings()
		}
		core.Harness.SetClockForTest(clock)
		core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = settings.Calendar, settings.Calendar
	}}
	withExtendedUserPar12Desk(t, "dana-deadline-session", extension, func(ctx context.Context, t testing.TB, par *userPar12Desk) {
		desk := &due6Desk{settings: settings, world: par.world, owner: par.device, core: par.laptop, vaultId: par.vaultId, clock: clock, start: clock.Now(),
			model: model, folder: t.TempDir()}
		if desk.gate, err = par.world.InstallApprovalGate(ctx, par.device); err != nil {
			t.Fatal(err)
		}
		if err := desk.core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		if desk.harness, err = desk.core.Harness(); err != nil {
			t.Fatal(err)
		}
		desk.record = prepareUserBotFileRecord(ctx, t, desk.core)
		desk.harness.SetHost(userBotFileWorkspace(desk.folder))
		desk.folder = desk.harness.WorkspaceParentForTest()
		desk.startDaemon(ctx, t, par.cli.executable)
		claude, closeClaude := par.open(ctx, t, 73, &userPar12Harness{binary: "claude", client: "claude-code", version: "2.1.334", project: "notes"})
		closeClaude = sync.OnceFunc(closeClaude)
		defer closeClaude()
		// the turn she had it do is over
		claude.show(ctx, t, true)
		run(t, ctx, desk, par.phone, claude)
		if left := model.Remaining(); left != 0 {
			t.Errorf("the case left %d of its scripted answers unused", left)
		}
		closeClaude()
		// the phone's list holds both tasks as the person last sees them
		userAttach8Shows(t, par, closing, "the session's tasks", "withdrawn", "The soup has its price.")
		closing.Screens().Says(thrCloseLaptop, dueCardView, "first pass and 0 of 2 later items · 2 left for later")
		closing.Plant(closing.currentCapture(), "a task's answer", "The soup has its price.")
		closing.finish(ctx, t)
	})
}

// Sends one task to the session's model, behind whatever it works on.
func due9Send(t testing.TB, id, model, task string) *computetest.ScriptedToolCall {
	t.Helper()
	arguments, err := json.Marshal(map[string]any{"model": model, "task": task, "when_busy": string(sidecar.HarnessWhenBusyQueue)})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: "harness_run", Arguments: string(arguments)}
}

// The run a harness_run call of the agent's started. The call's own words reach the model before the app shows that the
// call ended, so this waits for the app.
func (self *due6Run) sent(ctx context.Context, t testing.TB, callId string) string {
	t.Helper()
	for looked := 0; ; {
		ended := self.await(ctx, t, sidecar.HarnessEventToolExecutionEnd, looked+1)
		for _, event := range ended[looked:] {
			var call string
			var result struct {
				Details struct {
					Run string `json:"run"`
				} `json:"details"`
			}
			if !event.Decode("toolCallId", &call) || call != callId {
				continue
			}
			if !event.Decode("result", &result) || result.Details.Run == "" {
				t.Fatalf("%s's call %s started no run\n%s", self.name, callId, self.trace())
			}
			return harnessRunDigits(t, result.Details.Run)
		}
		looked = len(ended)
	}
}

// Two tasks for the attached session as the plan's deadline comes: the one it works on is told to stop and keeps what
// it has, and the one behind it is withdrawn before it starts.
func due9StopsAttached(ctx context.Context, t testing.TB, desk *due6Desk, dana *userPar12Runs, claude *userPar12Session) {
	t.Helper()
	const (
		price = "Price the menu."
		place = "Place the signs."
		half  = "The soup has its price."
	)
	plan := &due6Plan{Goal: "Plan the market day", Done: "Every part of the market plan parses", Deadline: "60 minutes"}
	plan.first("stalls", "Place the stalls", 8)
	plan.first("menu", "Write the menu", 8)
	plan.later("prices", "Price the menu", 10)
	plan.later("signs", "Place the signs", 10)
	run := desk.agentOf(t, map[string]any{"name": "market", "model": due6ModelName("due-strong"), "tools": []string{"read", "write", sidecar.AgentToolWorkPlan, "harness_run"}})

	var working, queued string
	var taken *sidecar.AttachedDelivery
	control := func(ctx context.Context) *sidecar.AttachedDelivery {
		t.Helper()
		delivery, err := claude.host.Control(ctx, claude.relay, claude.name, "hook", false)
		if err != nil {
			t.Fatalf("the working session's controls: %v", err)
		}
		return delivery
	}
	run.play(ctx, t, "Plan the market day in 60 minutes.", []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "stalls=doing"))},
		{at: 10 * time.Minute, calls: due6Calls(
			due6Write(t, "stalls", "stalls.json", `{"stalls":12}`),
			due6Write(t, "menu", "menu.json", `{"menu":["soup","bread"]}`))},
		{at: 20 * time.Minute, calls: due6Calls(plan.call(t, "both", "stalls=done", "menu=done"))},
		{at: 20*time.Minute + 30*time.Second, sees: []string{due6LaterSteer}, calls: due6Calls(plan.call(t, "send", "prices=doing"), due9Send(t, "price", claude.model, price))},
		{at: 21 * time.Minute, act: func() {
			working = run.sent(ctx, t, "price")
			awaitPassiveVaultT3(t, ctx, "the session to take the first task", func(ctx context.Context) (bool, error) {
				var err error
				taken, err = claude.host.Next(ctx, claude.relay, claude.name, "hook", true)
				return taken != nil, err
			})
			if taken.Thread.String() != working || !strings.Contains(taken.Text, price) {
				t.Fatalf("the session took %+v, not %s", taken, working)
			}
			claude.show(ctx, t, false)
		}, calls: due6Calls(due9Send(t, "place", claude.model, place))},
		{at: 22 * time.Minute, act: func() {
			queued = run.sent(ctx, t, "place")
			dana.await(ctx, t, claude, queued, "the second task's place in the queue", func(card *sidecar.DaemonRunCard) bool { return card.State == "queued" })
			if early := control(ctx); early != nil {
				t.Fatalf("the session was told %+v before the deadline", early)
			}
		}, calls: due6Calls(due6Read("look", "stalls.json"))},
		{at: 60*time.Minute + 5*time.Second, act: func() {
			awaitPassiveVaultT3(t, ctx, "the stop at the session", func(ctx context.Context) (bool, error) {
				told := control(ctx)
				if told != nil && (told.Op != "stop" || told.Thread.String() != working) {
					t.Fatalf("the session was told %+v, not to stop %s", told, working)
				}
				return told != nil, nil
			})
			if card := dana.await(ctx, t, claude, queued, "the queued task's end", userPar12Over); card.State != "stopped" || card.Stopped != "withdrawn" || card.Result != "" {
				t.Fatalf("the queued task's card reads %+v", card)
			}
			if err := claude.host.Complete(ctx, claude.relay, claude.name, "hook", taken.Thread, half, "stopped", ""); err != nil {
				t.Fatalf("end the stopped task: %v", err)
			}
			claude.rest(ctx, t)
		}, calls: due6Calls(due6Write(t, "too-late", "late.json", `{"late":true}`))},
	})
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	if card := dana.await(ctx, t, claude, working, "the working task's end", userPar12Over); card.State != "stopped" || card.Stopped != "stopped" || card.Result != half {
		t.Errorf("the stopped task's card reads %+v", card)
	}
	if started := claude.started(); !slices.Equal(started, []string{working}) {
		t.Errorf("the session's record names the runs %v, not %s alone", started, working)
	}
	card := run.card(t)
	text := strings.Join(card.Lines(), "\n")
	if !slices.Equal(card.Left, []string{"Price the menu", "Place the signs"}) || !strings.Contains(text, "first pass and 0 of 2 later items · 2 left for later") {
		t.Errorf("the run's card shows\n%s", text)
	}
	for path, content := range map[string]string{"stalls.json": `{"stalls":12}`, "menu.json": `{"menu":["soup","bread"]}`, "late.json": ""} {
		if held := run.file(t, path); held != content {
			t.Errorf("the delivery holds %s as %q, not %q", path, held, content)
		}
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "market", due6Bound{Due: 60 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 60 * time.Minute, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
	if stages := record.stages(); !slices.Equal(stages, []string{"delivered"}) {
		t.Errorf("the record holds the results %v", stages)
	}
	run.close(t)
}
