//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// uninstall.sh on Linux, on computers that people installed ur on, set up and signed in (INTEGRATION.md 10.10):
//
//	INST-14  every install method's own way back, the data kept
//	INST-16  --dry-run changes nothing

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The four Linux computers of INST-14 and INST-16: how ur came, how the plan names that, and what sudo removes it with.
var userOffLinux = []struct {
	name   string
	method computetest.FakeInstallMethod
	ur     string
	plan   string
	// the one step of a package manager's, or none for install.sh's files
	remove string
}{
	{"debian script", computetest.FakeInstallByScript, "/usr/local/bin/ur", "/usr/local/bin/ur (script install)", ""},
	{"debian deb", computetest.FakeInstallByApt, "/usr/bin/ur", "URnetwork's ur package (apt) at /usr/bin/ur", "apt-get remove -y ur"},
	{"fedora rpm", computetest.FakeInstallByDnf, "/usr/bin/ur", "URnetwork's ur package (dnf) at /usr/bin/ur", "dnf remove -y ur"},
	{"arch package", computetest.FakeInstallByPacman, "/usr/bin/ur", "URnetwork's ur package (pacman) at /usr/bin/ur", "pacman -R --noconfirm ur"},
}

// Claude Code's files ur writes into, below the home.
var userOffClaudeFiles = []string{".claude.json", ".claude/settings.json"}

// The world of a variant with Dana's phone, and no `ur` device yet; its computers get the promoted release.
func newUserOffWorld(outer *testing.T, t testing.TB, kit *releaseKit, release *computetest.FakeRelease, settings *userVariantSettings) *userOffWorld {
	t.Helper()
	settings.Laptop = false
	world := &userOffWorld{userVariantWorld: newUserVariantBase(t, settings), kit: kit, release: release, t: outer}
	t.Cleanup(installSite1DeviceGrant(t))
	return world
}

// A computer signed in to the hosted network and admitted by Dana, with ur in each of its harnesses.
func (self *userOffWorld) SetUp(ctx context.Context, t testing.TB, name string, method computetest.FakeInstallMethod, harnesses ...string) *userOffComputer {
	t.Helper()
	on := self.NewComputer(ctx, t, name, method, nil, harnesses...)
	self.Enroll(ctx, t, on, harnesses...)
	return on
}

// Signs a computer in to the hosted network, has Dana admit it, and puts ur in its harnesses.
func (self *userOffWorld) Enroll(ctx context.Context, t testing.TB, on *userOffComputer, harnesses ...string) {
	t.Helper()
	on.SignIn(ctx, t)
	approveUserStartSelectionDevice(ctx, t, self.Owner, on.Binding, self.Network.MemberId())
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	on.Do(ctx, t, 0, append([]string{"ur", "install", "--yes"}, harnesses...)...)
}

// The screen of a run of uninstall.sh up to its first question, or a dry run's to its last line.
func userOffPlan(t testing.TB, screen string) string {
	t.Helper()
	for _, end := range []string{userOffRemoveQuestion, "Dry run. Nothing changed."} {
		if plan, _, found := strings.Cut(screen, end); found {
			return plan
		}
	}
	t.Fatalf("no plan: %q", screen)
	return ""
}

var userOffSize = regexp.MustCompile(`\([0-9.]+[KMG]\)`)

// Holds what a plan names on a Linux computer with ur in Claude Code: the method, the binary, its links, the unit, the
// entries and the data with its size.
func requireUserOffPlan(t testing.TB, on *userOffComputer, plan string, method string) {
	t.Helper()
	names := []string{method, "git-remote-ur", "git-credential-ur", "ur@default.service"}
	for _, file := range userOffClaudeFiles {
		names = append(names, "ur's entries for claude in "+on.Home()+"/"+file)
	}
	for _, name := range names {
		if !strings.Contains(plan, name) {
			t.Errorf("%s: the plan does not name %q:\n%s", on.Name, name, plan)
		}
	}
	at := strings.Index(plan, "Data: "+on.State()+" (")
	if at < 0 || userOffSize.FindString(strings.SplitN(plan[at:], "\n", 2)[0]) == "" {
		t.Errorf("%s: the plan does not name the data with its size:\n%s", on.Name, plan)
	}
}

// Holds that a harness's files hold the person's own settings again and nothing of ur's.
func requireUserOffOwn(t testing.TB, on *userOffComputer, files ...string) {
	t.Helper()
	for _, file := range files {
		data, err := on.ReadFile(on.Home() + "/" + file)
		if own, had := on.Own[file]; !had {
			if err == nil && strings.Contains(string(data), "ur") {
				t.Errorf("%s: %s, which ur made, still holds its entries:\n%s", on.Name, file, data)
			}
		} else if err != nil {
			t.Errorf("%s: %v", on.Name, err)
		} else if path.Ext(file) != ".json" {
			if string(data) != own {
				t.Errorf("%s: %s is not the person's own again:\n%s", on.Name, file, data)
			}
		} else {
			var got, want any
			if json.Unmarshal(data, &got) != nil || json.Unmarshal([]byte(own), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s is not the person's own again:\n%s", on.Name, file, data)
			}
		}
	}
}

// Holds that nothing of ur's is left on a Linux computer outside its data: no program, link, unit or process.
func requireUserOffGone(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	for _, name := range []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur", "/usr/bin/ur",
		"/usr/bin/git-remote-ur", "/usr/bin/git-credential-ur", "/usr/lib/ur/" + on.World.release.Version, on.Home() + "/.config/systemd/user/ur@default.service",
		on.Home() + "/.config/systemd/user/ur@default.socket", on.Home() + "/.config/systemd/user/default.target.wants/ur@default.service",
		on.Home() + "/.local/state/ur/update.json", on.Home() + "/.cache/ur/update"} {
		if on.Exists(name) {
			t.Errorf("%s: %s is still there", on.Name, name)
		}
	}
	on.RequireNoDaemon(ctx, t)
}

// The files of a folder but those match names, for two looks at it.
func userOffFiles(t testing.TB, on *userOffComputer, folder string, but func(name string) bool) map[string]string {
	t.Helper()
	files, err := on.Files(folder)
	if err != nil {
		t.Fatal(err)
	}
	maps.DeleteFunc(files, func(name string, _ string) bool { return but != nil && but(name) })
	return files
}

// What differs between two looks at a folder.
func userOffChanges(before map[string]string, after map[string]string) []string {
	changes := []string{}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if now, there := after[name]; !there {
			changes = append(changes, "gone "+name)
		} else if now != before[name] {
			changes = append(changes, "changed "+name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, there := before[name]; !there {
			changes = append(changes, "new "+name)
		}
	}
	return changes
}

// What of <state> an uninstall that keeps the data still changes: ur uninstall retires its records of the harnesses it
// left, and the daemon writes its log, its push versions and its bridge's posture until it stops.
var userOffStateChange = regexp.MustCompile(`^gone harness/(edits/|skills/)?claude\.json$|^(gone|changed|new) support-log/[0-9-]+\.seg$|` +
	`^(changed|new) net/[0-9a-f-]+/subprotocol/push-versions$|^(gone|changed|new) bridge/[0-9a-f-]+/(posture|state-[0-9]+)$`)

// Holds that <state> is as it was: its identity, keys, configuration and content byte for byte.
func requireUserOffAsItWas(t testing.TB, on *userOffComputer, before map[string]string) {
	t.Helper()
	for _, change := range userOffChanges(before, userOffFiles(t, on, on.State(), nil)) {
		if change = strings.Replace(change, on.State()+"/", "", 1); !userOffStateChange.MatchString(change) {
			t.Errorf("%s: %s is not as it was: %s", on.Name, on.State(), change)
		}
	}
}

// Dana takes ur off four Linux computers by the one command on ur.io, each by the way it came. She keeps its data by the
// return key alone, and her phone still lists every one of them, offline.
func TestE2eUserInst14(t *testing.T) {
	run := newUserVariantRun(t, "INST-14", "default")
	kit := newReleaseKit(t, 114)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		for _, test := range userOffLinux {
			on := world.SetUp(ctx, tb, test.name, test.method, "claude")
			// a tool of another vendor's of the same name, first in this person's own folder
			const other = "#!/bin/sh\necho 'ur, a tool of another vendor'\n"
			vendor := on.Home() + "/bin/ur"
			if test.method == computetest.FakeInstallByScript {
				if err := on.WriteFile(vendor, []byte(other), 0o755); err != nil {
					tb.Fatal(err)
				}
				for i, pair := range on.Env {
					if value, found := strings.CutPrefix(pair, "PATH="); found {
						on.Env[i] = "PATH=" + value + ":" + path.Dir(vendor)
					}
				}
			}
			on.AwaitListed(ctx, tb, true)
			data := userOffFiles(tb, on, on.State(), nil)
			started, steps := len(on.Execs()), len(on.RootSteps())

			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{userOffRemoveQuestion, "y"}, userOffAnswer{userOffDataQuestion, ""})
			tb.Logf("%s:\n%s\nas root: %q", on.Name, screen, on.RootSteps()[steps:])
			plan, rest, _ := strings.Cut(screen, userOffRemoveQuestion)
			requireUserOffPlan(tb, on, plan, test.plan)
			if named := strings.Contains(plan, vendor+" is not URnetwork's: left alone."); named != on.Exists(vendor) {
				tb.Errorf("%s: the plan names another vendor's ur: %t", on.Name, named)
			}

			// ur's own steps ran first, as the person, and then sudo removed what root owns and nothing else
			if ran, want := on.UrRan(started), []string{"ur --version", "ur --instance=default uninstall --all --yes", "ur --instance=default uninstall-daemon"}; !slices.Equal(ran, want) {
				tb.Errorf("%s: ur ran as %q, want %q", on.Name, ran, want)
			}
			ordered := on.Ran(started, func(exec *computer.Exec) bool { return path.Base(exec.Path) == "ur" || path.Base(exec.Path) == "sudo" })
			if len(ordered) < 4 || !strings.HasPrefix(ordered[2], "ur ") || !strings.HasPrefix(ordered[3], "sudo ") {
				tb.Errorf("%s: the order was %q", on.Name, ordered)
			}
			removals := on.RootSteps()[steps:]
			if test.remove != "" && !slices.Equal(removals, []string{test.remove}) {
				tb.Errorf("%s: sudo ran %q, want %q", on.Name, removals, test.remove)
			}
			for _, step := range removals {
				if words := strings.Fields(step); test.remove == "" && (words[0] != "rm" && words[0] != "rmdir" || slices.ContainsFunc(words[1:], func(word string) bool {
					return word != "-f" && !strings.HasPrefix(word, "/usr/local/bin/") && !strings.HasPrefix(word, "/usr/local/lib/ur")
				})) {
					tb.Errorf("%s: sudo ran %q", on.Name, step)
				}
			}
			if err := on.CheckRoot(on.RootSteps()...); err != nil {
				tb.Errorf("%s: %v", on.Name, err)
			}

			// nothing of ur's is left but the data, which is as it was
			requireUserOffGone(ctx, tb, on)
			requireUserOffOwn(tb, on, userOffClaudeFiles...)
			requireUserOffAsItWas(tb, on, data)
			if data, err := on.ReadFile(vendor); on.Exists(vendor) && (err != nil || string(data) != other) {
				tb.Errorf("%s: another vendor's ur changed: %v", on.Name, err)
			}

			// the summary: what went, the data with its size, linger
			_, gone, _ := strings.Cut(rest, "\nRemoved:\n")
			gone, kept, found := strings.Cut(gone, "\nKept:\n")
			for _, name := range []string{test.ur, "ur@default.service", "ur's entries for claude in " + on.Home() + "/.claude.json", "ur's entries for claude in " + on.Home() + "/.claude/settings.json"} {
				if !found || !strings.Contains(gone, name) {
					tb.Errorf("%s: the summary does not say %q went:\n%s", on.Name, name, rest)
				}
			}
			if !regexp.MustCompile(regexp.QuoteMeta(on.State())+` \([0-9.]+[KMG]\)`).MatchString(kept) || !strings.Contains(kept, "Linger, left on") {
				tb.Errorf("%s: the summary does not name the data kept with its size, and linger:\n%s", on.Name, rest)
			}
			if words := on.Do(ctx, tb, 0, "loginctl", "show-user", "dana", "--property=Linger"); !strings.Contains(words, "yes") {
				tb.Errorf("%s: linger is off: %q", on.Name, words)
			}
			on.AwaitListed(ctx, tb, false)
			on.RequireLive(tb)
			if tb.Failed() {
				tb.FailNow()
			}
		}
		privacy.Check(ctx, tb)
		run.Complete()
	})
}

// Everything on the computer but what its daemons write while they run, for two looks with a command between them.
func userOffTree(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	return userOffFiles(t, on, "/", func(name string) bool {
		// inside an instance's state folder
		rest, state := strings.CutPrefix(name, path.Dir(on.State())+"/")
		return state && strings.Contains(rest, "/") || strings.HasPrefix(name, "/run/") || strings.HasPrefix(name, "/proc") || strings.HasPrefix(name, "/dev")
	})
}

// Runs a command that says it changes nothing, at a terminal where a question would wait for ever, and holds that it
// asked none and changed nothing. Answers its screen.
func requireUserOffDry(ctx context.Context, t testing.TB, on *userOffComputer, argv ...string) string {
	t.Helper()
	if !on.Exists("/run/user/1000/units/ur@default.service.pid") {
		t.Fatalf("%s: the daemon does not run", on.Name)
	}
	screen := ""
	requireUserOffIdle(t, on, fmt.Sprintf("%q", argv), func() { screen = on.At(ctx, t, 0, argv) })
	if strings.Contains(screen, "[y/N]") {
		t.Errorf("%s: %q asked a question:\n%s", on.Name, argv, screen)
	}
	return screen
}

// Has the person do what says, and holds that it started no sudo, asked the kernel for no change and left every file as
// it was, what the units' daemons write for themselves aside.
func requireUserOffIdle(t testing.TB, on *userOffComputer, what string, act func()) {
	t.Helper()
	tree, execs, writes := userOffTree(t, on), len(on.Execs()), len(on.Writes())
	daemons := on.daemons(t)
	act()
	if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
		t.Errorf("%s: %s ran %q", on.Name, what, ran)
	}
	for _, write := range on.Writes()[writes:] {
		// rpm asks whose a file is through SQLite, which tries for its two files in the package database and is refused
		rpm := write.Kind == "open" && write.Refused && (write.Path == "/var/lib/rpm/rpmdb.sqlite-wal" || write.Path == "/var/lib/rpm/rpmdb.sqlite-shm")
		if !daemons[write.Pid] && !rpm && !userOffUnitAsked(&write) {
			t.Errorf("%s: %s asked for %s %s", on.Name, what, write.Kind, write.Path)
		}
	}
	if changes := userOffChanges(tree, userOffTree(t, on)); len(changes) != 0 {
		t.Errorf("%s: %s changed the computer: %q", on.Name, what, changes)
	}
}

// Whether a write is systemctl's, asked whether a unit is active: it takes the unit's lock, as systemd's own asks
// systemd over its socket.
func userOffUnitAsked(write *computer.Write) bool {
	return write.Kind == "open" && strings.HasPrefix(write.Path, "/run/user/1000/units/") && strings.HasSuffix(write.Path, ".lock")
}

// The programs of the units that run, by process id.
func (self *userOffComputer) daemons(t testing.TB) map[int]bool {
	t.Helper()
	const folder = "/run/user/1000/units"
	units, err := os.ReadDir(self.Host(folder))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	pids := map[int]bool{}
	for _, unit := range units {
		if !strings.HasSuffix(unit.Name(), ".pid") {
			continue
		}
		data, err := self.ReadFile(folder + "/" + unit.Name())
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatalf("%s: %s names no process: %v", self.Name, unit.Name(), err)
		}
		pids[pid] = true
	}
	return pids
}

// The absolute paths a plan says go, one for each line that starts with Remove and names one, and the unit's file.
func userOffRemovals(on *userOffComputer, plan string) []string {
	paths := []string{on.Home() + "/.config/systemd/user/ur@default.service"}
	for _, line := range strings.Split(plan, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "Remove ") {
			continue
		}
		if _, skills, found := strings.Cut(line, "Remove ur's skills for "); found {
			_, skills, _ = strings.Cut(skills, " in ")
			folder, names, _ := strings.Cut(skills, ":")
			for _, name := range strings.Fields(names) {
				paths = append(paths, folder+"/"+name+"/SKILL.md")
			}
			continue
		}
		for _, name := range regexp.MustCompile(`/(?:usr|home)/[^ ]+`).FindAllString(line, -1) {
			paths = append(paths, strings.TrimRight(name, ".,"))
		}
	}
	return paths
}

// Dana looks before she removes: a dry run of uninstall.sh and of ur's own two commands prints what would happen on each
// of the four computers, asks nothing and changes nothing. The real run after it shows the same plan and does that.
func TestE2eUserInst16(t *testing.T) {
	run := newUserVariantRun(t, "INST-16", "default")
	kit := newReleaseKit(t, 116)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		for _, test := range userOffLinux {
			on := world.SetUp(ctx, tb, test.name, test.method, "claude")
			// a harness ur is not in yet, for ur install's preview
			for _, harness := range computetest.FakeHomeHarnesses() {
				if harness.Name == "codex" {
					if err := on.Harness.Install(harness); err != nil {
						tb.Fatal(err)
					}
				}
			}

			dry := requireUserOffDry(ctx, tb, on, "/bin/sh", "-c", userOffUninstall+" -s -- --dry-run")
			tb.Logf("%s:\n%s", on.Name, dry)
			plan := userOffPlan(tb, dry)
			requireUserOffPlan(tb, on, plan, test.plan)

			purge := requireUserOffDry(ctx, tb, on, "/bin/sh", "-c", userOffUninstall+" -s -- --dry-run --purge")
			if !regexp.MustCompile(`Data: `+regexp.QuoteMeta(on.State())+` \([0-9.]+[KMG]\), deleted`).MatchString(purge) || strings.Contains(plan, "deleted after") {
				tb.Errorf("%s: --dry-run --purge does not list the data it would delete:\n%s", on.Name, purge)
			}

			uninstall := requireUserOffDry(ctx, tb, on, "ur", "uninstall", "--all", "--dry-run")
			install := requireUserOffDry(ctx, tb, on, "ur", "install", "--all", "--dry-run")
			for _, preview := range []struct{ of, screen, name string }{
				{"ur uninstall", uninstall, ".claude.json"}, {"ur uninstall", uninstall, ".claude/settings.json"},
				{"ur install", install, ".codex/config.toml"}, {"ur install", install, ".codex/hooks.json"},
			} {
				if !strings.Contains(preview.screen, preview.name) {
					tb.Errorf("%s: %s --all --dry-run does not show %s:\n%s", on.Name, preview.of, preview.name, preview.screen)
				}
			}

			// the real run shows the same plan, and then removes what it named and nothing else
			before := userOffTree(tb, on)
			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{userOffRemoveQuestion, "y"}, userOffAnswer{userOffDataQuestion, ""})
			if real := userOffPlan(tb, screen); userOffSize.ReplaceAllString(real, "") != userOffSize.ReplaceAllString(plan, "") {
				tb.Errorf("%s: the dry run's plan was\n%s\nand the real run's\n%s", on.Name, plan, real)
			}
			named := userOffRemovals(on, plan)
			for _, name := range named {
				if !slices.Contains([]string{on.Home() + "/.claude.json", on.Home() + "/.claude/settings.json"}, name) && on.Exists(name) {
					tb.Errorf("%s: the plan says %s goes, and it is still there", on.Name, name)
				}
			}
			for _, change := range userOffChanges(before, userOffTree(tb, on)) {
				kind, name, _ := strings.Cut(change, " ")
				if kind != "gone" || strings.HasPrefix(name, "/tmp/") || test.remove != "" && !strings.HasPrefix(name, on.Home()) {
					continue // a package's own files are its manager's to name
				}
				if !slices.ContainsFunc(named, func(one string) bool { return name == one || strings.HasPrefix(name, one+"/") }) &&
					!strings.HasPrefix(name, "/usr/local/bin/git-") && !strings.HasSuffix(name, "/default.target.wants/ur@default.service") {
					tb.Errorf("%s: %s went, and the plan does not name it", on.Name, name)
				}
			}
			requireUserOffGone(ctx, tb, on)
			if tb.Failed() {
				tb.FailNow()
			}
		}
		privacy.Check(ctx, tb)
		run.Complete()
	})
}
