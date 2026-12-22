//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-24: work waits up to five seconds for the host that holds its data, and
// then goes to the next one.
package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The K-98 waits of one run that a surface showed, starts or ends.
func due24Waits(view *dueHostView, run sidecar.Id, phase string) []*sidecar.HarnessWaitRecord {
	var records []*sidecar.HarnessWaitRecord
	for _, event := range view.eventsOf(sidecar.HarnessEventWait) {
		if record := event.Wait(); record != nil && record.RunId == run && record.Row == "K-98" && record.Phase == phase {
			records = append(records, record)
		}
	}
	return records
}

// Wait until a surface showed the run's one K-98 wait start or end.
func due24AwaitWait(ctx context.Context, t testing.TB, view *dueHostView, run sidecar.Id, phase string) *sidecar.HarnessWaitRecord {
	t.Helper()
	view.awaitWhere(ctx, t, "the "+phase+" of the wait for the data's host", func(event *sidecar.HarnessEvent) bool {
		record := event.Wait()
		return record != nil && record.RunId == run && record.Row == "K-98" && record.Phase == phase
	}, 1)
	records := due24Waits(view, run, phase)
	if len(records) != 1 {
		t.Fatalf("the run showed %d K-98 waits %s, want one", len(records), phase)
	}
	return records[0]
}

// DUE-24. Dana's agent on build1 has checks its Harness may start elsewhere,
// and their data is on build1. While build1 is full a long one waits for it,
// up to five seconds, then goes to build2. A short one goes at once to a host
// with room. Her laptop shows each wait.
//
// Commands are not placed on another enclave and nothing moves a workspace or
// a cache, so the case is not complete. See the skip at its end.
func TestE2eUserDue24(t *testing.T) {
	const long, short = 30, 1
	qualification := readDueCapacityQualification(t, "DUE-24")
	settings := defaultDueHostWorldSettings("dana-due24")
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1 << 20
	build1, build2 := defaultDueHostSettings("build1"), defaultDueHostSettings("build2")
	for _, host := range []*dueHostSettings{build1, build2} {
		host.Physical, host.Logical = 16, 16
	}
	settings.Hosts = []*dueHostSettings{build1, build2, defaultDueHostSettings("laptop")}
	hosts := sidecar.DefaultHarnessSettings().Hosts
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		build1, build2, laptop := world.hosts["build1"], world.hosts["build2"], world.hosts["laptop"]
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
		}
		desk := laptop.openDesk(ctx, t, "due24-laptop")
		desk.skipReview(ctx, t)
		dana := newDueHostView(t, "laptop", desk.app)
		dana.registerKey(t)
		dana.manage(t, build1)
		app := newDueHostView(t, "build1", build1.openDesk(ctx, t, "due24").app)
		app.registerKey(t)
		app.openSessions(ctx, t, build2)
		app.forgetTasks(t)
		both := []*dueHostDevice{build1, build2}
		load := func(host *dueHostDevice, load float64) {
			t.Helper()
			host.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, host)
		}
		at := func(scouts *dueScouts, step string, want *dueHostDevice) {
			t.Helper()
			if host := scouts.host(ctx, t, step); host != want {
				t.Errorf("step %s went to %s, want %s", step, host.name, want.name)
			}
		}
		full := func(record *sidecar.HarnessWaitRecord) {
			t.Helper()
			// The five seconds count from the step being ready, just before its
			// wait is shown.
			wait := record.Deadline.Sub(record.Started)
			if record.Cause != sidecar.HarnessWaitHost || record.On != "host "+build1.id().String()+": CPU" || wait > hosts.LocalityWait || wait < hosts.LocalityWait-time.Second {
				t.Errorf("the step waited for %+v", record)
			}
		}

		// Step 1, and the first Also: build1 is at its target when the step is
		// ready, and frees a place within three seconds. The step starts there.
		// Half an interval after a report, the next one falls inside the wait.
		first := app.openScouts(ctx, t, build1, "first-build", both, dueScoutStep("one", long))
		// What an agent's call takes is measured on a quiet build1 first. Else
		// all of the load that follows would count as the call's own.
		world.sample(ctx, t, build1)
		load(build1, hosts.CpuTarget)
		world.clock.Advance(hosts.SampleInterval / 2)
		first.plan.release()
		run := first.agent.Run().Id()
		started := due24AwaitWait(ctx, t, dana, run, sidecar.HarnessWaitPhaseStart)
		full(started)
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
		world.clock.AdvanceTo(started.Started.Add(3 * time.Second))
		at(first, "one", build1)
		if ended := due24AwaitWait(ctx, t, dana, run, sidecar.HarnessWaitPhaseEnd); ended.Ended != sidecar.HarnessWaitDone ||
			ended.DurationMs >= ended.Deadline.Sub(ended.Started).Milliseconds() {
			t.Errorf("the wait for build1 ended %+v", ended)
		}
		first.finish(ctx, t, app, build1)

		// The laptop loses its link to build1, whose agents work on regardless.
		qualification.dropLinks(t, world, build1, func() { dana.manage(t, build1) })

		// Step 2: build1 stays full. The wait ends at its five seconds and not
		// before, and only then does the step go to build2.
		second := app.openScouts(ctx, t, build1, "second-build", both, dueScoutStep("two", long))
		load(build1, hosts.CpuTarget)
		second.plan.release()
		run = second.agent.Run().Id()
		full(due24AwaitWait(ctx, t, dana, run, sidecar.HarnessWaitPhaseStart))
		at(second, "two", build2)
		if ended := due24AwaitWait(ctx, t, dana, run, sidecar.HarnessWaitPhaseEnd); ended.Ended != sidecar.HarnessWaitDeadline ||
			ended.DurationMs < ended.Deadline.Sub(ended.Started).Milliseconds() {
			t.Errorf("the wait for build1 ended %+v", ended)
		}
		load(build1, .1)
		second.finish(ctx, t, app, build1)

		// Step 3: a short check waits for nobody's data.
		third := app.openScoutsWithin(ctx, t, build1, "short-check", "2 hours", both, dueScoutStep("three", short))
		load(build1, hosts.CpuTarget)
		third.plan.release()
		at(third, "three", build2)
		load(build1, .1)
		third.finish(ctx, t, app, build1)

		// Also: with room on both, a short check goes to the emptier host and a
		// long one stays with its data.
		fourth := app.openScoutsWithin(ctx, t, build1, "short-and-long", "2 hours", both, dueScoutStep("four", short), dueScoutStep("five", long))
		load(build1, .5)
		load(build2, .1)
		fourth.plan.release()
		at(fourth, "four", build2)
		at(fourth, "five", build1)
		fourth.finish(ctx, t, app, build1)
		for _, scouts := range []*dueScouts{third, fourth} {
			if waits := due24Waits(app, scouts.agent.Run().Id(), sidecar.HarnessWaitPhaseStart); len(waits) != 0 {
				t.Fatalf("a step waited for its data's host with room elsewhere: %+v", waits[0])
			}
		}

		// Holds: build2 sleeps. The step waits for build1 alone, since there is
		// nowhere else to go, and nothing waits for build2 or reaches it.
		fifth := app.openScouts(ctx, t, build1, "fifth-build", both, dueScoutStep("six", long))
		before := len(build2.model.Calls())
		build2.host.sleep(true)
		world.links.sleep(build2.id(), true)
		load(build1, hosts.CpuTarget)
		waits := app.hostWaits(build1, "CPU")
		fifth.plan.release()
		app.awaitHostWaits(ctx, t, build1, "CPU", waits, 1)
		load(build1, .1)
		at(fifth, "six", build1)
		fifth.finish(ctx, t, app, build1)
		if calls := len(build2.model.Calls()); calls != before {
			t.Fatalf("the sleeping build2 was given %d calls", calls-before)
		}
		for _, event := range app.eventsOf(sidecar.HarnessEventWait) {
			record := event.Wait()
			if strings.Contains(record.On, build2.id().String()) {
				t.Fatalf("work waited for build2, which never had its data: %+v", record)
			}
			if record.Row == "K-98" && record.Phase == sidecar.HarnessWaitPhaseStart && record.Deadline.Sub(record.Started) > hosts.LocalityWait {
				t.Fatalf("a step could wait longer than five seconds: %+v", record)
			}
		}
		if calls := laptop.model.Calls(); len(calls) != 0 {
			t.Fatalf("the laptop was given %d calls", len(calls))
		}
		world.checkPrivacy(t, authorization)
	})
	if !t.Failed() && !t.Skipped() {
		t.Skip("DUE-24 is not complete: a bash call's one target is its own host (localLease in harness_host_execution.go), so a build job never goes to build2, " +
			"and a step with a workspace, an input or an output never leaves its host (portableStep in harness_host_step.go), so nothing moves a workspace or a build cache first. " +
			"The five-second wait, its early end, its deadline, the short check and the sleeping host passed above with the steps the Harness can place.")
	}
}
