//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// `ur doctor` on a person's own computers (INTEGRATION.md 10.10): the real ur of a test release, installed and signed in
// as INST-14's computers are, with one thing after another wrong on it as people find it.
//
//	INST-21  the binary, its links and several urs          this file
//	INST-22  each harness against its seal                  user_inst_doctor_harness_test.go
//	INST-23  the daemon, its unit, the gateway, the host    user_inst_doctor_daemon_test.go
//	INST-24  sign-in, <state>, the clock and the hosts      user_inst_doctor_signin_test.go
//	INST-25  --dry-run, no terminal and --yes               user_inst_doctor_harness_test.go
//	INST-26  data is left alone                             user_inst_doctor_data_test.go
//	INST-27  the commands that point at it                  user_inst_doctor_named_test.go

package sidecare2e

import (
	"context"
	"maps"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The path install.sh puts ur at, and the one an older install left behind.
const (
	userDocUr    = "/usr/local/bin/ur"
	userDocOldUr = "/opt/ur/bin/ur"
)

// One test of ur doctor's: the release's own ur where Stamp asks for one, and what Dana does with it.
type userDocCase struct {
	Name     string
	Host     int
	Variants []string
	Stamp    *computetest.FakeReleaseUrArgs
	// The canaries no device of the case shows, each with why.
	Unshown map[string]string
	Act     func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy)
}

// Stands the variant's world up with Dana signed up, a release on ur.io, and every host of the table in reach, so a
// report names only what the case put wrong. The case ends with the shared close.
func runUserDoc(t *testing.T, test *userDocCase) {
	t.Helper()
	// the close's findings withhold the qualification
	run := newUserVariantRun(t, test.Name, test.Variants...)
	closing := newCaseClose(t, test.Name, nil)
	maps.Copy(closing.settings.Privacy.UnshownKindReasons, test.Unshown)
	kit := newReleaseKit(t, test.Host)
	release := kit.promote(t, userDocRelease(t, kit, releaseKitFirst, test.Stamp))
	variant := run.Variant
	if variant == "default" {
		variant = userVariantHosted
	}
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the world closes before the stores go, since the close reads the ledger then
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		privacy := newUserVariantPrivacy(tb)
		world := &userDocWorld{userOffWorld: newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(variant)),
			closing: closing, privacy: privacy, names: map[sidecar.Id]string{}}
		world.run = run
		list, err := sidecar.SidecarHostListV1()
		if err != nil {
			tb.Fatal(err)
		}
		for _, entry := range list.Hosts {
			world.Ingress.Reach(true, entry.Host)
		}
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		if variant == userVariantHosted {
			world.OpenDevices(ctx, tb)
			world.KeepNote(ctx, tb)
		}
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))
		test.Act(ctx, tb, world, privacy)
		if tb.Failed() {
			tb.FailNow()
		}
		world.Finish(ctx, tb)
		run.Complete()
	})
}

// A release whose ur, for install.sh, has what stamp asks for.
func userDocRelease(t *testing.T, kit *releaseKit, version string, stamp *computetest.FakeReleaseUrArgs) *computetest.FakeRelease {
	t.Helper()
	return kit.release(t, version, func(args *computetest.FakeReleaseArgs) {
		if stamp == nil {
			return
		}
		with := *stamp
		with.Version, with.Pair = args.Version, args.Pair
		program, err := kit.Ur.Program(&with)
		if err != nil {
			t.Fatal(err)
		}
		data, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseTarGz, Version: args.Version, Goos: "linux", Goarch: runtime.GOARCH, Program: program})
		if err != nil {
			t.Fatal(err)
		}
		args.Files[computetest.FakeReleaseArtifactName(args.Version, computetest.FakeReleaseTarGz, "linux", runtime.GOARCH)] = data
	})
}

// `ur doctor` at the person's terminal. Answers its report as they read it.
func (self *userOffComputer) Doctor(ctx context.Context, t testing.TB, exit int, answers ...userOffAnswer) string {
	t.Helper()
	screen := strings.ReplaceAll(self.At(ctx, t, exit, []string{"ur", "doctor"}, answers...), "\r\n", "\n")
	t.Logf("%s: ur doctor\n%s", self.Name, screen)
	userDocShowed(self, userDocScreen, screen)
	return screen
}

// The same where nothing may change: no question, no sudo and no write.
func (self *userOffComputer) DoctorIdle(ctx context.Context, t testing.TB, exit int) string {
	t.Helper()
	screen := ""
	requireUserOffIdle(t, self, "ur doctor", func() { screen = self.Doctor(ctx, t, exit) })
	if strings.Contains(screen, "[y/N]") {
		t.Errorf("%s: ur doctor asked a question", self.Name)
	}
	return screen
}

// The checks of a report that begin with mark: ✗ failed, ✓ passed, · a note.
func userDocLines(screen string, mark string) []string {
	report, _, _ := strings.Cut(screen, "\n\n")
	lines := []string{}
	for _, line := range strings.Split(report, "\n") {
		if words, found := strings.CutPrefix(line, "  "+mark+" "); found {
			lines = append(lines, words)
		}
	}
	return lines
}

// What the close calls a report of ur doctor's.
const userDocScreen = "ur doctor"

// Keeps a screen of a computer's for the case's close, where it makes one, which looks there for what no server may hold
// and holds it to say each of words.
func userDocShowed(on *userOffComputer, what string, screen string, words ...string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(on.Name, what, screen)
	}
	userDocHeld(on, what, words...)
}

// Holds the case's close, where it makes one, to a computer that shows each of words.
func userDocHeld(on *userOffComputer, what string, words ...string) {
	if closing := caseCloseRunning.Load(); closing != nil && 0 < len(words) {
		closing.Screens().Says(on.Name, what, words...)
	}
}

// Holds that a report fails exactly what is wrong, in its order.
func requireUserDocFails(t testing.TB, on *userOffComputer, screen string, want ...string) {
	t.Helper()
	if failed := userDocLines(screen, "✗"); !slices.Equal(failed, want) {
		t.Errorf("%s: ur doctor fails\n%s\nwant\n%s", on.Name, strings.Join(failed, "\n"), strings.Join(want, "\n"))
	}
	userDocHeld(on, userDocScreen, want...)
}

// Holds that a report has each line, with its mark.
func requireUserDocSays(t testing.TB, on *userOffComputer, screen string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains("\n"+screen, "\n  "+line+"\n") {
			t.Errorf("%s: ur doctor does not say %q:\n%s", on.Name, line, screen)
		}
	}
	userDocHeld(on, userDocScreen, lines...)
}

// The part of a report from one heading to the next empty line, by line.
func userDocSection(screen string, heading string) []string {
	_, rest, found := strings.Cut(screen, "\n"+heading+"\n")
	if !found {
		return nil
	}
	section, _, _ := strings.Cut(rest, "\n\n")
	return strings.Split(section, "\n")
}

// The heading over the commands doctor leaves to the person, and the one over its own fixes.
const (
	userDocForYou   = "For you to run, since ur doctor never runs sudo"
	userDocProposed = "Proposed fixes"
)

// A folder of the person's under ur, whose repo is made by `ur mount add`, with a file of theirs pushed from a clone.
// Answers the repo's address.
func (self *userOffComputer) PushRepo(ctx context.Context, t testing.TB, name string, file string, text string) string {
	t.Helper()
	seed, folder := self.Home()+"/"+name+"-seed", self.Home()+"/"+name
	self.Do(ctx, t, 0, "git", "init", "--quiet", "--initial-branch=main", seed)
	screen := self.At(ctx, t, 0, []string{"ur", "mount", "add", seed}, userOffAnswer{"[y/N] ", "yes"})
	mounted := userStore1Mounted.FindStringSubmatch(screen)
	if mounted == nil {
		t.Fatalf("%s: ur mount add names no repo:\n%s", self.Name, screen)
	}
	address := "ur://" + self.World.NetworkId().String() + "/id:" + mounted[1]
	self.Do(ctx, t, 0, "git", "clone", "--quiet", address, folder)
	self.Do(ctx, t, 0, "ur", "mount", "add", folder, "--repo="+mounted[1])
	for _, pair := range [][2]string{{"user.name", "Dana"}, {"user.email", "dana@people.example"}} {
		self.Do(ctx, t, 0, "git", "-C", folder, "config", pair[0], pair[1])
	}
	self.Do(ctx, t, 0, "git", "-C", folder, "switch", "--quiet", "-C", "main")
	if err := self.WriteFile(folder+"/"+file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	self.Do(ctx, t, 0, "git", "-C", folder, "add", file)
	self.Do(ctx, t, 0, "git", "-C", folder, "commit", "--quiet", "-m", "Add "+file)
	self.Do(ctx, t, 0, "git", "-C", folder, "push", "--quiet", "origin", "main")
	return address
}

// Installs the promoted release's Debian package beside whatever is there, as its page says.
func (self *userOffComputer) InstallDeb(ctx context.Context, t testing.TB) {
	t.Helper()
	version := self.World.release.Version
	name := computetest.FakeReleaseArtifactName(version, computetest.FakeReleaseDeb, "linux", runtime.GOARCH)
	self.Do(ctx, t, 0, "curl", "-fsSLO", computetest.FakeReleaseArtifactUrl+"/v"+version+"/"+name)
	self.Do(ctx, t, 0, "sudo", "apt-get", "install", "-y", "./"+name)
	self.Do(ctx, t, 0, "rm", name)
}

var userDocCommand = regexp.MustCompile(`^  (sudo .+)$`)

// Dana's laptop has install.sh's ur with one link gone and one naming an older install's file, and the package's ur
// beside it. ur doctor names all three, hands her the two commands for sudo and runs neither; she types them, clones
// through the link that works again, and takes the package away as the report says.
func TestE2eUserInst21(t *testing.T) {
	runUserDoc(t, &userDocCase{Name: "INST-21", Host: 121, Variants: []string{"default"}, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		on := world.SetUp(ctx, t, "laptop", computetest.FakeInstallByScript, "claude", "codex")
		text := privacy.Canary("a file of the repo")
		address := world.Push(ctx, t, on, text+"\n")

		on.InstallDeb(ctx, t)
		if err := on.WriteFile("/opt/ur/bin/ur", []byte("#!/bin/sh\necho 'ur 2025.1.1'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		on.Do(ctx, t, 0, "sudo", "ln", "-sfn", userDocOldUr, "/usr/local/bin/git-remote-ur")
		on.Do(ctx, t, 0, "sudo", "rm", "/usr/local/bin/git-credential-ur")
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			t.Error(err)
		}

		const several = "2 ur on this computer: /usr/local/bin/ur (script), /usr/bin/ur (package). The unit and claude and codex name /usr/local/bin/ur. " +
			"To remove /usr/bin/ur, run sudo apt-get remove ur."
		links := []string{
			"sudo ln -sfn '/usr/local/bin/ur' '/usr/local/bin/git-remote-ur'",
			"sudo ln -sfn '/usr/local/bin/ur' '/usr/local/bin/git-credential-ur'",
		}
		screen := on.DoctorIdle(ctx, t, 1)
		requireUserDocFails(t, on, screen,
			"git-remote-ur names /opt/ur/bin/ur. Run "+links[0],
			"git-credential-ur is missing beside ur. Run "+links[1],
			several)
		commands := []string{}
		for _, line := range userDocSection(screen, userDocForYou) {
			if command := userDocCommand.FindStringSubmatch(line); command != nil {
				commands = append(commands, command[1])
			}
		}
		if !slices.Equal(commands, links) || !strings.Contains(screen, "\n2 commands for you to run with sudo.\n") || userDocSection(screen, userDocProposed) != nil {
			t.Errorf("the preview lists %q for Dana to run, want %q:\n%s", commands, links, screen)
		}
		// git finds no working helper until she has run them
		if result, err := on.Run(ctx, &computer.Command{Argv: []string{"git", "clone", "--quiet", address, on.Home() + "/early"}, Env: on.Env}); err != nil || result.Exit == 0 {
			t.Errorf("git clone worked through a link that names an old file: %+v, %v", result, err)
		}

		// as root it refuses, whoever asked sudo for it, and changes nothing
		tree := userOffTree(t, on)
		if screen := on.At(ctx, t, 1, []string{"sudo", "ur", "doctor"}); !strings.Contains(screen, "run ur doctor as yourself. It prints any sudo commands for you to review") {
			t.Errorf("ur doctor as root says %q", screen)
		}
		if changes := userOffChanges(tree, userOffTree(t, on)); len(changes) != 0 {
			t.Errorf("ur doctor as root changed %q", changes)
		}

		for _, command := range commands {
			on.At(ctx, t, 0, []string{"/bin/sh", "-c", command})
		}
		screen = on.DoctorIdle(ctx, t, 1)
		requireUserDocFails(t, on, screen, several)
		requireUserDocSays(t, on, screen, "✓ git-remote-ur names this ur", "✓ git-credential-ur names this ur")

		started := len(on.Execs())
		clone := on.Home() + "/clone"
		on.Do(ctx, t, 0, "git", "clone", "--quiet", address, clone)
		if data, err := on.ReadFile(clone + "/plan.txt"); err != nil || string(data) != text+"\n" {
			t.Errorf("the clone holds %q, %v", data, err)
		}
		if !slices.ContainsFunc(on.Execs()[started:], func(exec computer.Exec) bool {
			return len(exec.Argv) > 0 && path.Base(exec.Argv[0]) == "git-remote-ur" && strings.HasPrefix(exec.Path, "/usr/local/lib/ur/")
		}) {
			t.Errorf("git clone ran no git-remote-ur of install.sh's: %q", on.Ran(started, func(*computer.Exec) bool { return true }))
		}

		// doctor took neither ur away; she removes the package as it says
		for _, ur := range []string{userDocUr, "/usr/bin/ur"} {
			on.Do(ctx, t, 0, ur, "--version")
		}
		on.At(ctx, t, 0, []string{"sudo", "apt-get", "remove", "ur"}, userOffAnswer{"[Y/n] ", "y"})
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
		on.AwaitListed(ctx, t, true)
		on.RequireLive(t)
	}})
}
