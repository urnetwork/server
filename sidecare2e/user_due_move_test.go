//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-22, step 3, for work under way: what a person's device can't keep once
// its person is back moves to another of their devices.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An agent on Sam's desktop has a step at work there when Sam comes back and
// fills it with programs of his own. Once a call of the step has waited for the
// desktop past the hold, the step starts again on the idle laptop, its answer
// comes back once, and the desktop is asked nothing more for it. The agent is
// told that the desktop keeps the step waiting, never why or that Sam is there.
func TestE2eUserDue22Moves(t *testing.T) {
	const step = "under-way"
	qualification := readDueCapacityQualification(t, "DUE-22")
	closing := newDueCaseClose(t, "DUE-22")
	settings := defaultDueHostWorldSettings("sam-due22-moves")
	settings.Closing = closing
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1024 * 1024
	desktop := defaultDueHostSettings("desktop")
	desktop.Physical, desktop.Logical = 8, 16
	settings.Hosts = append(settings.Hosts, desktop)
	hold := sidecar.DefaultHarnessSettings().Hosts.MoveWait
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		laptop, desktop := world.hosts["laptop"], world.hosts["desktop"]
		closing.Plant(world.privacy, "DUE-22 plan goal", dueScoutGoal)
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
			host.host.set(func(sample *sidecar.HarnessHostSample) {
				sample.LastInput, sample.Load = world.started.Add(-time.Hour), .1
			})
		}
		desk := desktop.openDesk(ctx, t, "due22-moves")
		desk.skipReview(ctx, t)
		app := newDueHostView(t, "desktop", desk.app)
		app.registerKey(t)
		app.openSessions(ctx, t, desktop, laptop)
		both := []*dueHostDevice{laptop, desktop}
		read := func(change func(*sidecar.HarnessHostSample)) {
			t.Helper()
			desktop.host.set(change)
			world.sample(ctx, t, desktop)
		}

		// The desktop's model makes one search for the step. Whoever is asked for
		// the step after that answers it.
		search := &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{due22Rg("due22-under-way", ".")}}
		scriptDueCapacityTurns(t, desktop.model, "due22-under-way", dueScoutPrompt(step), []*dueCapacityTurn{search})
		scout := dueScoutStep(step, 30)
		scout.Agent.Tools = []string{sidecar.HarnessToolRg}
		scouts := app.openScouts(ctx, t, desktop, "sam-desk-search", both, scout)
		run := scouts.agent.Run().Id()
		qualification.refuseLink(ctx, t, world, laptop, func(refused time.Time) {
			app.awaitHosts(ctx, t, run, "the laptop again after a failed read", func(_ *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
				return sample.At.After(refused)
			}, both...)
		})
		scouts.plan.release()
		search.await(ctx, t, "the step's first words on the desktop")

		// Sam is back.
		waits := app.hostWaits(desktop, "CPU")
		read(func(sample *sidecar.HarnessHostSample) {
			sample.LastInput, sample.Screen, sample.Load = world.clock.Now(), true, 1
		})
		left := world.clock.Now()
		search.release()
		app.awaitHostWaits(ctx, t, desktop, "CPU", waits, 1)
		if got := scouts.host(ctx, t, step); got != laptop {
			t.Fatalf("the step under way was started again on the full %s", got.name)
		}
		if held := world.clock.Now().Sub(left); held < hold {
			t.Errorf("the step left the desktop after %s, before the hold of %s", held, hold)
		}

		read(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
		scouts.finish(ctx, t, app, desktop)
		asked := 0
		for _, call := range desktop.model.Calls() {
			messages, err := json.Marshal(call.Request.Messages)
			if err != nil {
				t.Fatal(err)
			}
			if *call.Request.RunId != run && strings.Contains(string(messages), dueScoutPrompt(step)) {
				asked++
			}
			for _, cause := range []string{"Sam is", "came back", "last input", "screen on"} {
				if *call.Request.RunId == run && strings.Contains(string(messages), cause) {
					t.Errorf("the agent was told %q of Sam", cause)
				}
			}
		}
		if asked != 1 {
			t.Errorf("the desktop's model was asked %d times for the step that left it, want once", asked)
		}
		world.checkRecord(ctx, t, laptop.record, desktop, scouts.agent, scouts.calls(desktop), scouts.end.text)
		app.says(t, closing, scouts.end.text, scouts.id)
		world.finish(ctx, t)
		qualification.completed = true
	})
}
