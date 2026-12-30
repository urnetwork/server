//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-22's targets by kind of host: the bench measures one, the release's
// settings carry it, and Sam's devices hold their work to it.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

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
	}{{target: .6, firstPass: 58 * time.Minute, busy: 60}, {target: due22Measured, firstPass: 41 * time.Minute, busy: 80}, {target: .95, firstPass: 40 * time.Minute, busy: 94}} {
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
	settings.ContextWindow = 1024 * 1024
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
		app := newDueDeskView(t, "laptop", desk)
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
		}{{name: "under", load: under, want: laptop, waits: 0}, {name: "over", load: over, want: desktop, waits: 1}} {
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

// Where the kernel's cgroups are.
const due22Cgroups = "/sys/fs/cgroup"

// The cgroup that holds the process pid.
func due22Cgroup(t testing.TB, pid int) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	name, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::")
	if err != nil || !ok {
		t.Fatalf("the cgroup of process %d is %q: %v", pid, data, err)
	}
	return name
}

// The cgroup delegated to this process's service, or "". The system's service
// manager marks one with user.delegate. A person's own leaves theirs without a
// mark, so there it is a unit that runs this process in the subgroup of a
// daemon's. A unit is above the group that the process runs in and below the
// root that the process sees. A container's process runs in that root, which
// Docker's systemd marks as delegated too: that is the container's own group,
// with no place in it beside the process for an engine's.
func due22Unit(t testing.TB) string {
	t.Helper()
	group := due22Cgroup(t, os.Getpid())
	unit, mark := path.Dir(group), make([]byte, 2)
	if unit == "/" {
		return ""
	}
	if path.Base(group) == sidecar.DaemonCgroup && (strings.HasSuffix(unit, ".service") || strings.HasSuffix(unit, ".scope")) {
		return unit
	}
	if n, err := unix.Getxattr(filepath.Join(due22Cgroups, unit), "user.delegate", mark); err != nil || string(mark[:n]) != "1" {
		return ""
	}
	return unit
}

// DUE-22, step 1, for a model whose engine is a program of its own: it has a
// cgroup to itself beside the daemon's, with the least CPU weight and a bound on
// its memory that keeps the headroom. MODEL-2 runs such an engine and calls
// this while it answers. The answer checks that the group went with the engine.
func checkDue22Engine(t testing.TB, engine int) (gone func()) {
	t.Helper()
	unit := due22Unit(t)
	if unit == "" {
		t.Log("DUE-22 not run: the engine's cgroup. These tests run in no subgroup of a delegated cgroup v2 unit, as a daemon does")
		return func() {}
	}
	group := due22Cgroup(t, engine)
	if path.Dir(group) != unit || !strings.HasPrefix(path.Base(group), "ur-engine-") {
		t.Fatalf("the engine runs in %s, want a group of its own in %s", group, unit)
	}
	read := func(control string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(due22Cgroups, group, control))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		t.Fatal(err)
	}
	total := float64(info.Totalram) * float64(info.Unit)
	high, err := strconv.ParseInt(read("memory.high"), 10, 64)
	if err != nil || high <= 0 || float64(high) > total*(1-sidecar.DefaultHarnessSettings().Hosts.MemoryMargin) {
		t.Fatalf("the engine's memory.high is %q of %.0f bytes: %v", read("memory.high"), total, err)
	}
	if weight, held := read("cpu.weight"), read("cgroup.procs"); weight != "1" || held != strconv.Itoa(engine) {
		t.Fatalf("the engine's group has cpu.weight %s and holds %q, want 1 and the engine %d alone", weight, held, engine)
	}
	return func() {
		t.Helper()
		if _, err := os.Stat(filepath.Join(due22Cgroups, group)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the engine's cgroup is left behind it: %v", err)
		}
	}
}
