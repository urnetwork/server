//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-22's targets by kind of host: the bench measures one, the release's
// settings carry it, and Sam's devices hold their work to it.
package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// The target the bench finds here, under the default that no kind of host was
// measured for.
const due22Measured = .8

// The bench's runs of its deadline tasks on a desktop, whose scheduler was held
// to each target in turn. The bench host itself needs its own tasks and models,
// so what it saw is written out: at 60% the first passes come late, and at 95%
// they come no sooner than at 80%.
func due22BenchRuns() []harnessbench.HostTargetRun {
	const tasks = 10
	runs := []harnessbench.HostTargetRun{}
	for _, at := range []struct {
		target    float64
		firstPass time.Duration
		busy      int
	}{{.6, 58 * time.Minute, 60}, {due22Measured, 41 * time.Minute, 80}, {.95, 40 * time.Minute, 94}} {
		for round := range tasks {
			first := at.firstPass + time.Duration(round)*time.Second
			run := harnessbench.HostTargetRun{Target: at.target, Task: harnessbench.DeadlineTask{FirstPass: &first, OnTime: first <= 50*time.Minute, HostBusyPercent: at.busy}}
			run.Task.Trial.Trial.TaskId, run.Task.Trial.Round = "build the notes app", round+1
			runs = append(runs, run)
		}
	}
	return runs
}

// DUE-22, also. The bench takes the lowest target that is as fast as the
// fastest for a person's computer, and the release's settings carry it. Sam's
// laptop takes a step below that target, and at a load the default would still
// allow, the next one waits for the laptop and then goes to the desktop.
func TestE2eUserDue22Target(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-22")
	closing := newDueCaseClose(t, "DUE-22")
	report, err := harnessbench.MeasureHostTarget(nil, sidecar.HarnessHostDesktop, due22BenchRuns())
	if err != nil {
		t.Fatal(err)
	}
	if report.Target != due22Measured {
		t.Fatalf("the bench took a target of %v, want %v", report.Target, due22Measured)
	}
	settings := defaultDueHostWorldSettings("sam-due22-target")
	settings.Closing = closing
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1 << 20
	settings.Hosts = append(settings.Hosts, defaultDueHostSettings("desktop"))
	settings.Configure = func(_ string, settings *sidecar.SidecarSettings) {
		if err := report.Apply(&settings.Harness.Hosts); err != nil {
			t.Error(err)
		}
	}
	hosts := sidecar.DefaultHarnessSettings().Hosts
	const under, over = due22Measured - .1, due22Measured + .05
	if hosts.CpuTarget <= over {
		t.Fatalf("the default target of %v is no higher than the load of %v this case tells the two apart by", hosts.CpuTarget, over)
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		laptop, desktop := world.hosts["laptop"], world.hosts["desktop"]
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
			host.host.set(func(sample *sidecar.HarnessHostSample) {
				sample.LastInput, sample.Load = world.started.Add(-time.Hour), .1
			})
		}
		closing.Plant(world.privacy, "DUE-22 plan goal", dueScoutGoal)
		desk := laptop.openDesk(ctx, t, "due22-target")
		desk.skipReview(ctx, t)
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)
		app.openSessions(ctx, t, desktop)
		app.forgetTasks(t)
		both := []*dueHostDevice{laptop, desktop}

		ran := []*dueScouts{}
		for _, check := range []struct {
			name string
			load float64
			want *dueHostDevice
			// Its waits for the laptop, which holds its data.
			waits int
		}{{"under", under, laptop, 0}, {"over", over, desktop, 1}} {
			scouts := app.openScouts(ctx, t, laptop, "sam-"+check.name, both, dueScoutStep(check.name, 30))
			run := scouts.agent.Run().Id()
			if check.want == desktop {
				qualification.refuseLink(ctx, t, world, desktop, func(refused time.Time) {
					app.awaitHosts(ctx, t, run, "the desktop again after a failed read", func(_ *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
						return sample.At.After(refused)
					}, both...)
				})
			}
			// What an agent's own call takes is measured on a quiet laptop first.
			world.sample(ctx, t, laptop)
			laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = check.load })
			world.sample(ctx, t, laptop)
			scouts.plan.release()
			if got := scouts.host(ctx, t, check.name); got != check.want {
				t.Fatalf("with the laptop %v busy the step went to the %s, want the %s", check.load, got.name, check.want.name)
			}
			if waits := due24Waits(app, run, sidecar.HarnessWaitPhaseStart); len(waits) != check.waits {
				t.Fatalf("with the laptop %v busy the step waited for it %d times, want %d", check.load, len(waits), check.waits)
			}
			laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
			world.sample(ctx, t, laptop)
			scouts.finish(ctx, t, app, laptop)
			world.checkRecord(ctx, t, laptop.record, laptop, scouts.agent, scouts.calls(laptop), scouts.end.text)
			ran = append(ran, scouts)
		}
		app.says(t, closing, ran[0].end.text, ran[0].id, ran[1].id)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// DUE-22, what of it needs another machine. The lowered threads, the echo, the
// targets and the moves are in the case's other tests.
func TestE2eUserDue22Engine(t *testing.T) {
	t.Skip("not run: ur-engine, the program that runs a local model, gets a cgroup of its own with a low cpu.weight and memory.high (harness_cgroup_linux.go) " +
		"where the daemon's service has a delegated cgroup v2 subtree. This container mounts /sys/fs/cgroup read-only and holds no ur-engine; TestHarnessHostsEngineHigh holds the figures. " +
		"The classes on macOS are held by TestHarnessPriorityDarwinQos on a Mac, and those on Windows need Windows")
}
