//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-5 and UPD-6: a ur that came another way than by install.sh. ur update takes a package's next release through the
// package's own manager, and names who updates every other one, changing nothing (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Where ur update puts root's copy of a package for its manager.
const upd5Cache = "/var/cache/ur"

// One of the four computers whose package manager installed ur.
type upd5Computer struct {
	name   string
	method computetest.FakeInstallMethod
	form   computetest.FakeReleaseForm
	// What ur calls the package, and the manager's command, the package's path after it.
	kind    string
	command string
	// Asks the package database for ur's version, and what it says before the version.
	version []string
	says    string
	// Lists what the package owns.
	owns []string
}

// UPD-5's computers, one for each manager that installs ur.
var upd5Computers = []*upd5Computer{
	{name: "debian", method: computetest.FakeInstallByApt, form: computetest.FakeReleaseDeb, kind: "deb", command: "apt-get install ",
		version: []string{"dpkg-query", "-W", "-f=${Status} ${Version}", "ur"}, says: "install ok installed ", owns: []string{"dpkg", "-L", "ur"}},
	{name: "fedora", method: computetest.FakeInstallByDnf, form: computetest.FakeReleaseRpm, kind: "rpm", command: "dnf install -y ",
		version: []string{"rpm", "-q", "--queryformat", "%{NAME} %{VERSION}-%{RELEASE}\\n", "ur"}, says: "ur ", owns: []string{"rpm", "-ql", "ur"}},
	{name: "fedora without dnf", method: computetest.FakeInstallByRpm, form: computetest.FakeReleaseRpm, kind: "rpm", command: "rpm -U ",
		version: []string{"rpm", "-q", "--queryformat", "%{NAME} %{VERSION}-%{RELEASE}\\n", "ur"}, says: "ur ", owns: []string{"rpm", "-ql", "ur"}},
	{name: "arch", method: computetest.FakeInstallByPacman, form: computetest.FakeReleasePacman, kind: "pacman", command: "pacman -U --noconfirm ",
		version: []string{"pacman", "-Q", "ur"}, says: "ur ", owns: []string{"pacman", "-Qlq", "ur"}},
}

// Holds that the package database names one ur, of version.
func (self *upd5Computer) Installed(ctx context.Context, t testing.TB, on *userOffComputer, version string) {
	t.Helper()
	if words := strings.TrimSpace(on.Do(ctx, t, 0, self.version...)); words != self.says+version {
		t.Errorf("%s: the package database says %q, want ur %s", on.Name, words, version)
	}
	if words := on.Do(ctx, t, 0, "ur", "--version"); strings.TrimSpace(words) != "ur "+computetest.FakeReleaseBinaryVersion(version) {
		t.Errorf("%s: ur --version says %q, want %s", on.Name, words, version)
	}
}

// What the package owns by its manager's list.
func (self *upd5Computer) Owned(ctx context.Context, t testing.TB, on *userOffComputer) map[string]bool {
	t.Helper()
	owned := map[string]bool{}
	for _, name := range strings.Split(on.Do(ctx, t, 0, self.owns...), "\n") {
		// pacman ends a folder's name with a slash
		owned[strings.TrimSuffix(name, "/")] = true
	}
	for _, name := range []string{"/usr/bin/ur", "/usr/bin/git-remote-ur"} {
		if !owned[name] {
			t.Errorf("%s: the package does not own %s: %v", on.Name, name, owned)
		}
	}
	return owned
}

// The watch on what the package owns. Since the writes at from, nothing in /usr was asked to change but by root's package
// manager, or a program it started, and nothing changed since before that no package of ur's owned, owned the first's.
func (self *upd5Computer) requireOwnWrites(ctx context.Context, t testing.TB, on *userOffComputer, from int, before map[string]string, owned map[string]bool) {
	t.Helper()
	manager, _, _ := strings.Cut(self.command, " ")
	execs := map[int][]computer.Exec{}
	for _, exec := range on.Execs() {
		execs[exec.Pid] = append(execs[exec.Pid], exec)
	}
	managed := func(pid int) bool {
		for range len(execs) {
			ran := execs[pid]
			if len(ran) == 0 {
				return false
			}
			if slices.ContainsFunc(ran, func(exec computer.Exec) bool { return exec.Root && strings.HasPrefix(exec.String(), self.command) }) {
				return true
			}
			pid = ran[0].Parent
		}
		return false
	}
	seen := map[string]bool{}
	for _, write := range on.Writes()[from:] {
		if !strings.HasPrefix(write.Path, "/usr/") {
			continue
		}
		if write.Root && managed(write.Pid) {
			seen[write.Path] = true
			continue
		}
		ran := []string{}
		for _, exec := range execs[write.Pid] {
			ran = append(ran, exec.String())
		}
		t.Errorf("%s: %s %s was asked by process %d, %q, and not by %s", on.Name, write.Kind, write.Path, write.Pid, ran, manager)
	}
	if !seen["/usr/bin/ur"] {
		t.Errorf("%s: the watch saw nobody write /usr/bin/ur: %v", on.Name, seen)
	}
	changes, now := userOffChanges(before, userOffFiles(t, on, "/usr", nil)), self.Owned(ctx, t, on)
	if !slices.Contains(changes, "changed /usr/bin/ur") {
		t.Errorf("%s: /usr/bin/ur did not change: %q", on.Name, changes)
	}
	for _, change := range changes {
		if _, name, _ := strings.Cut(change, " "); !owned[name] && !now[name] {
			t.Errorf("%s: the update left %s, which the package does not own", on.Name, change)
		}
	}
}

// Changes one byte of the package ur checked as the person, as root is about to copy it, and says so on the channel.
func upd5ChangeBeforeCopy(on *userOffComputer) <-chan error {
	changed := make(chan error, 1)
	on.OnExec(1, func(exec *computer.Exec) bool {
		return exec.Path == "/usr/bin/sudo" && slices.Contains(exec.Argv, "-P")
	}, func(exec *computer.Exec) computer.Action {
		cached := exec.Argv[len(exec.Argv)-2]
		data, err := on.ReadFile(cached)
		if err == nil {
			data[len(data)/2] ^= 1
			err = on.WriteFile(cached, data, 0o600)
		}
		changed <- err
		return computer.Action{}
	})
	return changed
}

// Holds that a package changed after its first check never reaches the manager: root's copy of it is checked again, and
// goes, with nothing of the package changed.
func (self *upd5Computer) refuseChanged(ctx context.Context, t testing.TB, on *userOffComputer, installed map[string]string, want []string) {
	t.Helper()
	steps, changed := len(on.RootSteps()), upd5ChangeBeforeCopy(on)
	screen := on.At(ctx, t, 1, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"})
	select {
	case err := <-changed:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("%s: root copied no package:\n%s", on.Name, screen)
	}
	const words = "(the copy in root's folder, so something changed it after the first check)"
	updSays(t, on.Name+"'s changed package", screen, words)
	updSaysNot(t, on.Name+"'s changed package", screen, "ur is "+updRelease3+" now")
	userDocShowed(on, updScreen+", a changed package", screen, words)
	// every step the preview named but the manager's
	if ran := on.RootSteps()[steps:]; !slices.Equal(ran, slices.Delete(slices.Clone(want), 4, 5)) {
		t.Errorf("%s: sudo ran %q on a package that failed its second check", on.Name, ran)
	}
	if left, err := os.ReadDir(on.Host(upd5Cache)); err != nil || len(left) != 0 {
		t.Errorf("%s: %s holds %v after a refused package: %v", on.Name, upd5Cache, left, err)
	}
	if changes := userOffChanges(installed, userOffFiles(t, on, "/usr", nil)); len(changes) != 0 {
		t.Errorf("%s: a refused package changed %q", on.Name, changes)
	}
	self.Installed(ctx, t, on, updRelease2)
}

// kind with its article, as ur names a package.
func updPackageKind(kind string) string {
	if kind == "rpm" {
		return "an rpm"
	}
	return "a " + kind
}

// Lets time pass on a computer until check has its answer, waking what waits there at each look.
func updPass(ctx context.Context, t testing.TB, on *userOffComputer, passes time.Duration, check func() error) {
	t.Helper()
	if err := on.Elapse(passes); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		err := check()
		if err != nil {
			err = errors.Join(err, on.Elapse(0))
		}
		return err
	}); err != nil {
		t.Fatalf("%s, %s later: %v", on.Name, passes, err)
	}
}

// UPD-5. On a computer whose package manager installed ur, ur update shows the manager's command, runs it after one yes,
// and writes nothing the package owns itself. A package changed since its first check never reaches the manager, the way
// back is the manager's too, and another vendor's ur is left alone.
func TestE2eUserUpd5(t *testing.T) {
	run := newUserVariantRun(t, "UPD-5", "default")
	closing := newCaseClose(t, "UPD-5", nil)
	kit := newReleaseKit(t, 125)
	old, next := kit.release(t, updRelease2, nil), kit.release(t, updRelease3, nil)
	const vendor = "Example Packages"
	others := kit.release(t, updRelease2, func(args *computetest.FakeReleaseArgs) {
		program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: updRelease2, Pair: args.Pair})
		if err != nil {
			t.Fatal(err)
		}
		data, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseDeb, Version: updRelease2, Goarch: runtime.GOARCH, Vendor: vendor, Program: program})
		if err != nil {
			t.Fatal(err)
		}
		args.Files[computetest.FakeReleaseArtifactName(updRelease2, computetest.FakeReleaseDeb, "linux", runtime.GOARCH)] = data
	})
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {

		for i, test := range upd5Computers {
			world.release = kit.promote(t, old)
			on := world.NewComputer(ctx, tb, test.name, test.method, &computer.Args{ClockMoves: true})
			updJoinAhead(ctx, tb, world, on)
			test.Installed(ctx, tb, on, updRelease2)
			kit.promote(t, next)
			name := computetest.FakeReleaseArtifactName(updRelease3, test.form, "linux", runtime.GOARCH)
			updLosesFile(ctx, tb, world, on, uint64(i), uint64(len(upd5Computers)), append(updReads(updRelease3)[:4], name)...)
			asked, installed, owned, daemon := len(kit.Site.Requests()), userOffFiles(tb, on, "/usr", nil), test.Owned(ctx, tb, on), updService(on, "", "pid")
			copied := upd5Cache + "/" + name
			want := []string{"install -d -m 0755 " + upd5Cache, "rm -f " + copied, "cp -P " + on.Home() + "/.cache/ur/update/" + name + " " + copied, "chmod 0644 " + copied, test.command + copied, "rm -f " + copied}

			// a package changed between its first check and root's copy
			test.refuseChanged(ctx, tb, on, installed, want)

			// 1. the preview, with the command as it will run
			steps, writes := len(on.RootSteps()), len(on.Writes())
			screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"})
			tb.Logf("%s: ur update:\n%s", on.Name, screen)
			preview := updPreviewOf(tb, screen, updRelease2, updRelease3)
			updSays(tb, on.Name+"'s preview", preview.Text, updPackageKind(test.kind)+" package (ur)", "signed by both release keys", name, updShownStep+test.command+copied+"\n")
			updSays(tb, on.Name+"'s end", screen, "ur is "+updRelease3+" now, through "+test.kind+".")
			userDocShowed(on, updScreen, screen, "ur is "+updRelease3+" now, through "+test.kind+".")
			if ran := on.RootSteps()[steps:]; !slices.Equal(ran, want) || !slices.Equal(preview.Steps, want) {
				tb.Errorf("%s: sudo ran %q, and the preview named %q, want %q", on.Name, ran, preview.Steps, want)
			}

			// 2. the manager's own database, its files by itself alone, and no package kept
			test.Installed(ctx, tb, on, updRelease3)
			test.requireOwnWrites(ctx, tb, on, writes, installed, owned)
			if left, err := os.ReadDir(on.Host(upd5Cache)); err != nil || len(left) != 0 {
				tb.Errorf("%s: %s holds %v: %v", on.Name, upd5Cache, left, err)
			}
			for left := range releaseKitCached(t, on.FakeReleaseComputer) {
				tb.Errorf("%s: %s is kept", on.Name, left)
			}
			updSays(tb, on.Name+"'s next check", on.Do(ctx, tb, 0, "ur", "update", "--check"), "ur "+updRelease3+" is the newest")

			// the way back is named, and nothing changes
			before, steps := releaseKitInstalled(t, on.FakeReleaseComputer), len(on.RootSteps())
			back := on.At(ctx, tb, 0, []string{"ur", "update", "--rollback"})
			updSays(tb, on.Name+"'s rollback", back, "ur update --rollback is for script installs. This ur came as "+updPackageKind(test.kind)+" package: install the previous release's package",
				"through its manager: sudo "+strings.TrimSpace(test.command)+" ", "<previous>")
			updSaysNot(tb, on.Name+"'s rollback", back, userOffNoQuestion)
			if changes, ran := userOffChanges(before, releaseKitInstalled(t, on.FakeReleaseComputer)), on.RootSteps()[steps:]; len(changes) != 0 || len(ran) != 0 {
				tb.Errorf("%s: the rollback changed %q, and sudo ran %q", on.Name, changes, ran)
			}

			// her daemon takes it at its idle minute, and the computer is still hers
			updPass(ctx, tb, on, 2*time.Minute, func() error {
				if now := updService(on, "", "pid"); now == "" || now == daemon {
					return fmt.Errorf("the daemon is process %q", now)
				}
				return nil
			})
			world.release = next
			updUnlock(ctx, tb, on)
			updSays(tb, on.Name+"'s ur status", on.Do(ctx, tb, 0, "ur", "status"), "version:    "+updRelease3+"\n")
			on.AwaitListed(ctx, tb, true)
			on.RequireLive(tb)
			if err := on.CheckRoot(on.RootSteps()...); err != nil {
				tb.Error(err)
			}
			if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
				tb.Error(err)
			}
			// each holds two releases, and the worker's disk is small
			updDiscard(tb, world, on)
		}

		// also: another vendor's package owns /usr/bin/ur
		world.release = kit.promote(t, others)
		on := world.NewComputer(ctx, tb, "debian with another vendor's ur", computetest.FakeInstallByApt, nil)
		kit.promote(t, next)
		before, steps := releaseKitInstalled(t, on.FakeReleaseComputer), len(on.RootSteps())
		screen := on.At(ctx, tb, 0, []string{"ur", "update"})
		tb.Logf("%s: ur update:\n%s", on.Name, screen)
		updSays(tb, on.Name+"'s ur update", screen, "A package of another vendor, ur ("+vendor, "owns /usr/bin/ur: it is not URnetwork's, so ur update leaves it alone.")
		userDocShowed(on, updScreen, screen, "A package of another vendor, ur ("+vendor, "owns /usr/bin/ur: it is not URnetwork's, so ur update leaves it alone.")
		updSaysNot(tb, on.Name+"'s ur update", screen, userOffNoQuestion, "sudo ")
		if changes, ran := userOffChanges(before, releaseKitInstalled(t, on.FakeReleaseComputer)), on.RootSteps()[steps:]; len(changes) != 0 || len(ran) != 0 {
			tb.Errorf("%s: ur changed %q, and sudo ran %q", on.Name, changes, ran)
		}
	})
}

// One computer whose ur another updater keeps.
type upd6Way struct {
	name string
	// What ur update says of itself, on one line.
	line string
	// The exit of ur update --check while a newer release is out.
	check int
	on    *userOffComputer
}

// Holds that ur update, and its check alone, name the computer's own way and leave everything as it is: the person's own
// update state aside, no file was asked for, and nothing ran as root or came from the release.
func (self *upd6Way) require(ctx context.Context, t testing.TB, kit *releaseKit) {
	t.Helper()
	on := self.on
	built := self.check == 1
	// the person's own update state, its lock and the folders it is in
	kept := func(name string) bool {
		state := path.Dir(on.State())
		return strings.HasPrefix(name, state+"/update.") || strings.HasPrefix(name, state+"/.update.json.") || strings.HasPrefix(on.State(), name+"/")
	}
	before := releaseKitInstalled(on.World.t, on.FakeReleaseComputer)
	asked, steps, execs, writes := len(kit.Site.Requests()), len(on.RootSteps()), len(on.Execs()), len(on.Writes())
	out := "ur " + updRelease3 + " is out (this is " + updRelease2 + ")\n"
	if built {
		out = ""
	}
	screen := on.At(ctx, t, 0, []string{"ur", "update"})
	if screen != out+self.line+"\n" {
		t.Errorf("%s: ur update says\n%s\nwant\n%s%s", on.Name, screen, out, self.line)
	}
	userDocShowed(on, updScreen, screen, self.line)
	words := strings.TrimSuffix(out, "\n")
	if built {
		words = self.line
	}
	check := on.Do(ctx, t, self.check, "ur", "update", "--check")
	updSays(t, on.Name+"'s check", check, words)
	updSaysNot(t, on.Name+"'s check", check, "sudo ")

	if changes, ran := userOffChanges(before, releaseKitInstalled(on.World.t, on.FakeReleaseComputer)), on.RootSteps()[steps:]; len(changes) != 0 || len(ran) != 0 {
		t.Errorf("%s: ur changed %q, and sudo ran %q", on.Name, changes, ran)
	}
	// ur's own two processes and what they started: the daemon of a signed-in computer goes on with its work
	own := map[int]bool{}
	for _, exec := range on.Execs()[execs:] {
		if path.Base(exec.Path) == "ur" && slices.Contains(exec.Argv, "update") || own[exec.Parent] {
			own[exec.Pid] = true
		}
		if path.Base(exec.Path) == "sudo" {
			t.Errorf("%s: %s started", on.Name, exec.String())
		}
	}
	if len(own) < 2 {
		t.Errorf("%s: only %d processes of ur update were seen", on.Name, len(own))
	}
	for _, write := range on.Writes()[writes:] {
		if own[write.Pid] && (built || !kept(write.Path)) {
			t.Errorf("%s: ur update asked for %s %s", on.Name, write.Kind, write.Path)
		}
	}
	requests := kit.Site.RequestsSince(asked)
	if (len(requests) == 0) != built {
		t.Errorf("%s: ur update sent %d requests", on.Name, len(requests))
	}
	for _, request := range requests {
		if !slices.Contains(updCheckAddresses(kit.Site.Latest()), request.Address()) {
			t.Errorf("%s: ur update fetched %s", on.Name, request.Address())
		}
	}
	if err := kit.Site.CheckAnonymous(asked, "dana"); err != nil {
		t.Error(err)
	}
}

// UPD-6. A ur that a snap, Homebrew, a cloud image, a Mac's installer or a person's own build put there says that 2026.4.3 is
// out and who updates it, and changes nothing. The Mac is a computer laid out as one, whose ur takes itself to be on
// macOS; the Mac and the Windows computer themselves are TestE2eUserUpd6Devices.
func TestE2eUserUpd6(t *testing.T) {
	run := newUserVariantRun(t, "UPD-6", "default")
	closing := newCaseClose(t, "UPD-6", nil)
	kit := newReleaseKit(t, 126)
	pair := kit.pair(t, 1)
	old := updMake(t, kit, pair, updRelease2, nil, func(args *computetest.FakeReleaseArgs) {
		program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: args.Version, Pair: args.Pair, Goos: "darwin"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseTarGz, Version: args.Version, Goos: "darwin", Goarch: computer.MacosGoarch, Program: program})
		if err != nil {
			t.Fatal(err)
		}
		args.Files[computetest.FakeReleaseArtifactName(args.Version, computetest.FakeReleaseTarGz, "darwin", computer.MacosGoarch)] = data
	})
	source, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{})
	if err != nil {
		t.Fatal(err)
	}
	built := updMake(t, kit, pair, updRelease2, source, nil)
	// only its statement and sums are read
	next := updMake(t, kit, pair, updRelease3, computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease3}), nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		// a shell of a computer whose ur is where its installer keeps it, SNAP set as snapd sets it
		shell := func(on *userOffComputer) *userOffComputer {
			for _, pair := range on.UrEnviron() {
				name, _, _ := strings.Cut(pair, "=")
				if name != "PATH" && name != "SNAP" {
					continue
				}
				on.Env = append(slices.DeleteFunc(on.Env, func(held string) bool { return strings.HasPrefix(held, name+"=") }), pair)
			}
			return on
		}

		kit.promote(t, old)
		ways := []*upd6Way{
			{name: "snap", check: 2, line: "This ur came as a snap. snapd updates it: snap refresh",
				on: shell(world.NewComputer(ctx, tb, "snap", computetest.FakeInstallBySnap, nil))},
			{name: "homebrew", check: 2, line: "This ur came by Homebrew. brew updates it: brew upgrade ur",
				on: shell(world.NewComputer(ctx, tb, "homebrew", computetest.FakeInstallByHomebrew, nil))},
			{name: "indexer", check: 2, line: "This ur came with a cloud image (/etc/ur/image). The apps' cloud wizard updates it by making a new one: make an indexer there, which gets the newest release's image, and delete this one once the new one serves the network.",
				on: shell(world.NewComputer(ctx, tb, "indexer", computetest.FakeInstallByImage, nil))},
		}
		mac, _ := world.NewMac(ctx, tb, "mac", "")
		ways = append(ways, &upd6Way{name: "mac", check: 2, line: "This ur is macOS's: install.sh again, or the next .pkg, updates it.", on: mac})
		world.release = built
		// a build from source has no release to compare, so its check fails instead of naming a newer one
		ways = append(ways, &upd6Way{name: "source", check: 1, line: "A development build doesn't update itself.",
			on: shell(world.NewComputer(ctx, tb, "source", computetest.FakeInstallByCopy, nil))})
		world.release = old
		// the indexer is a machine of her network's, which goes on through it all
		indexer := ways[2].on
		updJoin(ctx, tb, world, indexer)
		daemon := updService(indexer, "", "pid")

		kit.promote(t, next)
		// the statement and its sums are all that ur reads for a ur it doesn't update
		updLosesFile(ctx, tb, world, indexer, 0, 1, updReads(updRelease3)[:4]...)
		for _, way := range ways {
			way.require(ctx, tb, kit)
		}
		if now := updService(indexer, "", "pid"); now != daemon {
			tb.Errorf("the indexer's daemon restarted: %s, then %s", daemon, now)
		}
		indexer.AwaitListed(ctx, tb, true)
		indexer.RequireLive(tb)
	})
}

// UPD-6's device leg: a Mac with install.sh's ur.app and a Windows computer with the zip's folder. The Linux worker has
// neither; TestE2eUserUpd6 runs what ur does on a computer laid out as a Mac.
func TestE2eUserUpd6Devices(t *testing.T) {
	t.Skip("not run: UPD-6's device leg needs a Mac with install.sh's signed ur.app and a Windows computer with the release's zip, each reaching the stand-in for GitHub, and a signed test release of both systems")
}
