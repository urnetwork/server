//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The strong and weak harness cases (INTEGRATION.md, HSTR). Each case's runs are in a file of its own beside this one.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana has a weak and a strong model mend one repo in her enclave. Each switch starts from its model's strength, the one
// check of finished work holds for both, and the policy turns a gate on for the weak model alone.
func TestE2eUserHstr6(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-6", Who: "dana", Variant: "default", Build: true, Policy: userHstr6Policy},
		func(ctx context.Context, t testing.TB, dana *userBot11Desk) {
			desk := newUserHstr6Desk(ctx, t, dana)
			desk.testLean(ctx, t)
			desk.reset(t)
			dana.desk.outage(ctx, t, desk.repoId, "sum.go")
			desk.testGuided(ctx, t)
			desk.reset(t)
			desk.testGateOn(ctx, t)
		})
}

// Also: a long run of the weak model keeps one session, compacted when it fills, until the policy turns rotation on.
func TestE2eUserHstr6LongRun(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-6", Who: "dana", Variant: "default", Policy: userHstr6Policy},
		func(ctx context.Context, t testing.TB, dana *userBot11Desk) {
			repoId := dana.desk.laptop.source(ctx, t, map[string]string{"crates.md": dana.canary("Every crate is counted twice") + "\n"})
			testUserHstr6Long(ctx, t, dana)
			dana.desk.outage(ctx, t, repoId, "crates.md")
		})
}

// Sam's paired mentor checks her cheap model's finished work once, helps it when it is stuck, and reviews its steps only
// once the policy says so.
func TestE2eUserHstr7(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-7", Who: "sam", Variant: "default", Policy: userHstr7Policy},
		func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
			desk := newUserHstr7Desk(sam)
			repoId := sam.desk.laptop.source(ctx, t, map[string]string{"orchards.md": sam.canary("Three orchards were picked") + "\n"})
			desk.testAlone(ctx, t)
			desk.testOneCheck(ctx, t)
			sam.desk.outage(ctx, t, repoId, "orchards.md")
			desk.testStuck(ctx, t)
			desk.testStepReviews(ctx, t)
		})
}

// Also: a later item that changes the first pass's own work gets a second look where the cap has one left.
func TestE2eUserHstr7Later(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-7", Who: "sam", Variant: "default", Policy: userHstr7Policy},
		func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
			repoId := sam.desk.laptop.source(ctx, t, map[string]string{"orchards.md": sam.canary("Two orchards were picked") + "\n"})
			newUserHstr7Desk(sam).testLater(ctx, t)
			sam.desk.outage(ctx, t, repoId, "orchards.md")
		})
}

// Dana gives one plan of five steps to a weak and to a strong model on her enclave of four cores. The weak one orders and
// hands out its work itself and the host only holds it back, and the strong one's steps start slow ones first.
func TestE2eUserHstr8(t *testing.T) {
	const gib = int64(1) << 30
	qualification := readDueCapacityQualification(t, "HSTR-8")
	shell := userHstr8Shell(t)
	build := defaultDueHostSettings("build1")
	build.Physical, build.Logical = userHstr8Cores, userHstr8Cores
	settings := defaultDueHostWorldSettings("dana-hstr8")
	settings.Hosts = append(settings.Hosts, build)
	settings.ContextWindow, settings.Models = 1<<20, userHstr8Models()
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == build.Name {
			if err := settings.Harness.SetContainerForTest(shell); err != nil {
				t.Fatal(err)
			}
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		private := func(name string) string {
			text := world.privacy.CanaryText(name)
			authorization.Forbid(name, []byte(text))
			return text
		}
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		shell.measuredBy(build1.host, func(line string) dueShellUse {
			if strings.Contains(line, "cd config") {
				return dueShellUse{Memory: 2 * gib, Cores: 3}
			}
			return dueShellUse{Memory: gib, Cores: 1}
		})
		desk := laptop.openDesk(ctx, t, "hstr8")
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)
		desk.skipReview(ctx, t)
		world.links.join(t, laptop.device.Sidecar())
		world.links.join(t, build1.device.Sidecar())
		app.manage(t, build1)
		userHstr8Rows(t, desk, build1)
		// ur harness deadline knows the agents of its own daemon
		cores := &userHstr8Desk{world: world, build1: build1, app: app, terminal: build1.openDesk(ctx, t, "hstr8-build1"), shell: shell, private: private}

		testUserHstr8Weak(ctx, t, cores, qualification)
		if order := strings.Join(cores.order(ctx, t, userHstr8Strong, "hstr8-guided"), " "); order != "2 3 1" {
			t.Errorf("the strong run's steps started in the order %s, want the slow ones first", order)
		}
		if order := strings.Join(cores.order(ctx, t, userHstr8Weak, "hstr8-lean"), " "); order != "1 2 3" {
			t.Errorf("the weak run's steps started in the order %s, want its plan's", order)
		}
		checkUserHstr8Delegation(t, build1.model)
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		world.checkPrivacy(t, authorization)
	})
	report := measureUserHstr8Helpers(t)
	t.Logf("optional-helper tasks: with helpers %+v", report.Optional)
	t.Logf("optional-helper tasks: with one agent %+v", report.Alone)
	qualification.completed = true
}

// A weak model's later step starts beside the first pass until the pass is overdue, and then waits for its delivery.
func TestE2eUserHstr9(t *testing.T) {
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Models: userHstr9Models()}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		stack.clock.advanceTo(t, stack.start)
		testUserHstr9Default(ctx, t, stack, desktop)
		testUserHstr9Stern(ctx, t, stack, desktop)
		testUserHstr9NoDeadline(ctx, t, stack, desktop)
	})
}

// Dana's nightly program reports that its enclave has no go. She sees one problem over two nights, fixes the image and
// closes it.
func TestE2eUserHstr10(t *testing.T) {
	container, clock := newUserParContainer(t), newDueClock()
	if err := os.Remove(filepath.Join(container.bin, "go")); err != nil {
		t.Fatal(err)
	}
	withUserParDesk(t, "HSTR-10", &userParDeskArgs{Who: "dana", Build: container,
		Models: []*sidecar.InferManifestModel{userParDeskModel(userHstr10Model, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) {
			if settings.Program == nil {
				settings.Program = sidecar.DefaultProgramSettings()
			}
			// the schedule alone moves
			settings.Program.SetScheduleClockForTest(clock)
		}}, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserHstr10Nights(ctx, t, desk, container, clock)
	})
}

// Also: a run's sixth report is refused, and a report that names a token shows the redactor's marker in its place.
func TestE2eUserHstr10Limits(t *testing.T) {
	withUserParDesk(t, "HSTR-10", &userParDeskArgs{Who: "dana",
		Models: []*sidecar.InferManifestModel{userParDeskModel(userHstr10Model, sidecar.HarnessStrengthStrong)}},
		func(ctx context.Context, t testing.TB, desk *userParDesk) {
			repoId := desk.laptop.source(ctx, t, map[string]string{"services.md": desk.canary("Five services run in the workshop") + "\n"})
			testUserHstr10Limits(ctx, t, desk)
			desk.outage(ctx, t, repoId, "services.md")
		})
}
