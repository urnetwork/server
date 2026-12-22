//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-11 and UPD-12: the folders and links install.sh lays a release out in, everything that starts ur by the stable
// path among them, and ur doctor and uninstall.sh, which know both (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Holds that install.sh's layout is there for a release: its folder with every file of the archive's, and three links.
func upd11LaidOut(t testing.TB, on *userOffComputer, version string) {
	t.Helper()
	for _, name := range []string{"ur", "ur-engine", "LICENSE", "NOTICE"} {
		if info, err := os.Lstat(on.Host(updFolder + version + "/" + name)); err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s: %s holds no file %s: %v", on.Name, updFolder+version, name, err)
		}
	}
	for name, want := range map[string]string{updLink: updFolder + version + "/ur", "/usr/local/bin/git-remote-ur": "ur", "/usr/local/bin/git-credential-ur": "ur"} {
		if target, err := on.Readlink(name); err != nil || target != want {
			t.Errorf("%s: %s names %q, want %q: %v", on.Name, name, target, want, err)
		}
	}
}

// A checked row of the checklist, by its harness.
var upd11Checked = regexp.MustCompile(`\[x\] (\w+)`)

// Dana's ur setup at her terminal: she signs in through her browser, leaves the checklist as it is with the return key
// and says yes to the one preview. Answers all that ur setup says.
func upd11SetUp(ctx context.Context, t testing.TB, on *userOffComputer) string {
	t.Helper()
	terminal := on.Open(ctx, t, "ur", "setup")
	on.Expect(ctx, t, terminal, "Approve only if the page shows this code:\r\n\r\n")
	on.Expect(ctx, t, terminal, "\r\n")
	prompt := userDocLoginPrompt.FindStringSubmatch(terminal.Screen())
	if prompt == nil {
		t.Fatalf("%s: ur setup shows no page and code: %q", on.Name, terminal.Screen())
	}
	if page := answerInst7Consent(ctx, t, on.World.userVariantWorld, on.Name, prompt[1], on.World.Credential, true); page != prompt[2] {
		t.Fatalf("%s: the page shows the code %q and the terminal %q", on.Name, page, prompt[2])
	}
	const title = "ur install found 2 harnesses on this computer. Pick the ones to set up:"
	on.Expect(ctx, t, terminal, title)
	on.Expect(ctx, t, terminal, "Enter go on")
	_, checklist, _ := strings.Cut(terminal.Screen(), title)
	checked := []string{}
	for _, row := range upd11Checked.FindAllStringSubmatch(checklist, -1) {
		checked = append(checked, row[1])
	}
	slices.Sort(checked)
	if !slices.Equal(slices.Compact(checked), []string{"claude", "codex"}) {
		t.Errorf("%s: the checklist has %q checked:\n%s", on.Name, checked, checklist)
	}
	// the return key as a terminal in raw mode sends it
	if err := terminal.Type(inst1KeyEnter); err != nil {
		t.Fatal(err)
	}
	on.Expect(ctx, t, terminal, userOffNoQuestion)
	on.Type(t, terminal, "y")
	screen := on.Finish(ctx, t, terminal, 0)
	updSays(t, "ur setup", screen, "Step 1 of 2: ur login\n", "Step 2 of 2: ur install\n", "claude set up, sealed ", "codex set up, sealed ")
	return screen
}

// Every file that starts ur on a computer with Claude Code and Codex set up and the daemon installed: the harnesses',
// the unit, the extension's launcher and the browsers' manifests, by path.
func upd11Entries(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	launcher := on.State() + "/native-host/ur-native-host"
	entries := map[string]string{}
	for _, name := range []string{on.Home() + "/.claude.json", on.Home() + "/.claude/settings.json", on.Home() + "/.codex/config.toml", on.Home() + "/.codex/hooks.json",
		on.Home() + "/" + userDocUnit, launcher} {
		data, err := on.ReadFile(name)
		if err != nil {
			t.Errorf("%s: %v", on.Name, err)
			continue
		}
		if !strings.Contains(string(data), updLink) {
			t.Errorf("%s: %s does not name %s:\n%s", on.Name, name, updLink, data)
		}
		entries[name] = string(data)
	}
	manifests := 0
	for name := range userOffFiles(t, on, on.Home()+"/.config", func(name string) bool { return path.Base(name) != "network.ur.ur.json" }) {
		data, err := on.ReadFile(name)
		var manifest struct {
			Path string `json:"path"`
		}
		if err == nil {
			err = json.Unmarshal(data, &manifest)
		}
		if err != nil || manifest.Path != launcher {
			t.Errorf("%s: %s names %q, want %s: %v", on.Name, name, manifest.Path, launcher, err)
		}
		entries[name] = string(data)
		manifests += 1
	}
	if manifests == 0 {
		t.Errorf("%s: no browser has a manifest of the extension's host", on.Name)
	}
	for harness, seal := range userDocSeals(t, on) {
		if !strings.Contains(seal, updLink) {
			t.Errorf("%s: %s's seal does not name %s:\n%s", on.Name, harness, updLink, seal)
		}
		entries[harness+"'s seal"] = seal
	}
	for name, text := range entries {
		if strings.Contains(text, strings.TrimSuffix(updFolder, "/")) {
			t.Errorf("%s: %s names a release's own folder:\n%s", on.Name, name, text)
		}
	}
	return entries
}

// UPD-11. On a fresh computer Dana installs ur by install.sh and sets Claude Code and Codex up. Two updates later the
// first release's folder is gone, and nothing that starts ur has changed or names a release: both harnesses call ur's
// tools and the browser's extension reaches it. install.sh run again puts back the two links she had lost.
func TestE2eUserUpd11(t *testing.T) {
	run := newUserVariantRun(t, "UPD-11", "default")
	kit := newReleaseKit(t, 131)
	pair := kit.pair(t, 1)
	releases := []*computetest.FakeRelease{}
	for _, version := range []string{updRelease2, updRelease3, updRelease4} {
		program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: version, Pair: pair, ChromeIds: []string{userDocExtension}})
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, updMake(t, kit, pair, version, program, nil))
	}
	kit.promote(t, releases[0])
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, releases[0], DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		executable, err := os.Executable()
		if err != nil {
			tb.Fatal(err)
		}
		// the recorded harnesses are this test binary under their names, beside what their installers left
		on := world.LayOut(tb, "fresh debian", computetest.FakeInstallByScript, &computer.Args{Lends: []string{executable}}, "claude", "codex")
		for _, harness := range []string{"claude", "codex"} {
			if err := on.Symlink(executable, on.Home()+userDocRecorded+"/"+harness); err != nil {
				tb.Fatal(err)
			}
		}

		// 1. the command ur.io shows
		screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userDocInstall})
		if !strings.HasSuffix(screen, "\ninstall.sh: Next: ur setup\n"+userDocInstallDays) {
			tb.Errorf("install.sh ends with other lines:\n%s", screen)
		}
		upd11LaidOut(tb, on, updRelease2)
		updKeeps(tb, on, updRelease2)

		// 2. both harnesses, while ur knows that a newer release is out, of which ur setup says nothing
		on.Do(ctx, tb, 0, "ur", "install-daemon")
		kit.promote(t, releases[1])
		on.Do(ctx, tb, 2, "ur", "update", "--check")
		updSaysNot(tb, "ur setup", upd11SetUp(ctx, tb, on), updRelease3, "ur update", "is out", "checks for updates")
		on.Binding = awaitUserStartSelectionBinding(ctx, tb, on.networks, world.Network.NetworkId, on.Name)
		approveUserStartSelectionDevice(ctx, tb, world.Owner, on.Binding, world.Network.MemberId())
		on.AwaitStorage(ctx, tb, sidecar.StorageModeHosted)
		record := world.Record(ctx, tb, on)
		// Codex runs no hook before she trusts it, once
		on.Session(ctx, tb, "codex", &inst1Script{Trust: true})
		entries, files := upd11Entries(tb, on), userDocHarnessFiles(tb, on)

		for i, release := range releases[1:] {
			kit.promote(t, release)
			screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(releases[i].Version, release.Version), Typed: "y"})
			updSays(tb, "ur update", screen, "ur is "+release.Version+" now. "+releases[i].Version+" is kept")
			updRuns(ctx, tb, on, release.Version)
			updKeeps(tb, on, releases[i].Version, release.Version)
			world.release = release
			updRestart(ctx, tb, on)
			on.AwaitStorage(ctx, tb, sidecar.StorageModeHosted)
		}
		upd11LaidOut(tb, on, updRelease4)

		// what starts ur is as ur setup and ur install-daemon left it, and works
		if changes := userOffChanges(entries, upd11Entries(tb, on)); len(changes) != 0 {
			tb.Errorf("the updates changed what starts ur: %q", changes)
		}
		if changes := userOffChanges(files, userDocHarnessFiles(tb, on)); len(changes) != 0 {
			tb.Errorf("the updates changed the harnesses' files: %q", changes)
		}
		for harness, kind := range map[string]string{"claude": "a prompt to Claude Code", "codex": "a prompt to Codex"} {
			script := userDocScript(privacy, kind)
			if report := on.Session(ctx, tb, harness, script); len(report.Hooks) == 0 || len(report.Skipped) != 0 || len(report.Result) == 0 {
				tb.Errorf("%s's next session: %+v", harness, report)
			}
			if run := record.AwaitRun(ctx, tb, harness, script); slices.Contains(run.Gaps, inst1GapConfigChanged) {
				tb.Errorf("%s's run is recorded as one of changed settings: %+v", harness, run)
			}
		}
		on.RequireExtension(ctx, tb)

		// also: two links lost, and install.sh again
		for _, name := range []string{"/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur"} {
			on.Do(ctx, tb, 0, "sudo", "rm", name)
		}
		kept := userOffFiles(tb, on, "/usr/local/lib/ur", nil)
		screen = on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userDocInstall})
		updSays(tb, "install.sh again", screen, "install.sh: installed ur "+updRelease4+"\n")
		upd11LaidOut(tb, on, updRelease4)
		updKeeps(tb, on, updRelease3, updRelease4)
		if changes := userOffChanges(kept, userOffFiles(tb, on, "/usr/local/lib/ur", nil)); len(changes) != 0 {
			tb.Errorf("install.sh again changed the releases kept: %q", changes)
		}
		updRuns(ctx, tb, on, updRelease4)
		updSays(tb, "ur update --check", on.Do(ctx, tb, 0, "ur", "update", "--check"), "ur "+updRelease4+" is the newest")

		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		privacy.Check(ctx, tb)
		run.Complete()
	})
}

// When the last check that passed was, as ur keeps it.
func upd12GoodAt(t testing.TB, on *userOffComputer) time.Time {
	t.Helper()
	data, err := on.ReadFile(on.Home() + "/.local/state/ur/update.json")
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		GoodAt time.Time `json:"good_at"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state.GoodAt
}

// UPD-12. ur.io is out of Dana's reach for eight days, with an update cut off, its statement expired since, and Codex's
// entry on a release's own folder. ur doctor names each, mends the entry on her yes and prints the sudo command for the
// rest. uninstall.sh then takes both kept releases away with her update state, and leaves the administrator's file.
func TestE2eUserUpd12(t *testing.T) {
	run := newUserVariantRun(t, "UPD-12", "default")
	kit := newReleaseKit(t, 132)
	pair := kit.pair(t, 1)
	script, err := kit.Ur.Script("uninstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	// the computer starts out a little more than eight days ago, so that its clock is right once they have passed
	const days = 8
	ago := days*upd8Day + upd8Room
	made := func(version string, program *computetest.FakeReleaseProgram) *computetest.FakeRelease {
		return updMake(t, kit, pair, version, program, func(args *computetest.FakeReleaseArgs) {
			args.Signed = time.Now().Add(-ago - upd8Day).UTC().Truncate(time.Second)
			if version == updRelease4 {
				args.Expires = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
			}
			args.Files["uninstall.sh"] = script
		})
	}
	old, next := kit.promote(t, made(updRelease2, nil)), made(updRelease3, nil)
	// never unpacked, since the update to it is cut off
	last := made(updRelease4, computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease4}))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, old, DefaultUserVariantSettings(userVariantHosted))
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
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{ClockOffset: -ago, ClockMoves: true}, "codex")
		const administrators = "{\"daily\": \"on\"}\n"
		if err := on.WriteFile(upd9Administrators, []byte(administrators), 0o644); err != nil {
			tb.Fatal(err)
		}
		updInstall(ctx, tb, on, computer.SudoFree)
		on.Do(ctx, tb, 0, "ur", "install-daemon")
		kit.promote(t, next)
		updSays(tb, "ur update", on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"}), "ur is "+updRelease3+" now.")
		// a ur started by its folder, after the link has moved on, knows no other path of its own
		former := updFolder + updRelease2 + "/ur"
		on.Do(ctx, tb, 0, former, "install", "--yes", "codex")
		if hooks, err := on.ReadFile(on.Home() + "/.codex/hooks.json"); err != nil || !strings.Contains(string(hooks), former) {
			tb.Fatalf("Codex's hooks do not name %s: %v\n%s", former, err, hooks)
		}
		kit.promote(t, last)
		updCut(ctx, tb, on, updRelease3, updRelease4, func(argv []string) bool {
			return slices.Equal(argv, []string{"install", "-d", "-m", "0755", updFolder + updRelease4})
		})
		if !on.Exists(updIncoming(updRelease4)) || on.Exists(updFolder+updRelease4) {
			tb.Fatalf("the cut-off update left other than its copy: %q", slices.Sorted(maps.Keys(userOffFiles(tb, on, "/usr/local/lib/ur", nil))))
		}

		// 1. eight days with ur.io out of reach: its name leads to an address where nothing listens
		reached, err := on.ReadFile("/etc/hosts")
		if err != nil {
			tb.Fatal(err)
		}
		if strings.Count(string(reached), kit.Address+"\t") == 0 {
			tb.Fatalf("the computer finds ur.io another way:\n%s", reached)
		}
		if err := on.WriteFile("/etc/hosts", []byte(strings.ReplaceAll(string(reached), kit.Address+"\t", "127.0.0.254\t")), 0o644); err != nil {
			tb.Fatal(err)
		}
		// her daemon takes 0.4.3 at its idle minute
		daemon := updService(on, "", "pid")
		updPass(ctx, tb, on, 2*time.Minute, func() error {
			if now := updService(on, "", "pid"); now == "" || now == daemon {
				return fmt.Errorf("the daemon is process %q", now)
			}
			if updStateOf(tb, on, "").NextCheckAt.IsZero() {
				return errors.New("no check is drawn")
			}
			return nil
		})
		world.release = next
		good, asked, failed := upd12GoodAt(tb, on), len(kit.Site.Requests()), 0
		// each check due before now, which a failed one draws again
		for state := updStateOf(tb, on, ""); state.NextCheckAt.Before(time.Now()); failed += 1 {
			before := state.CheckedAt
			updPass(ctx, tb, on, max(0, state.NextCheckAt.Add(time.Second).Sub(on.Now())), func() error {
				if state = updStateOf(tb, on, ""); !state.CheckedAt.After(before) {
					return errors.New("no check ran")
				}
				return nil
			})
			if !strings.HasPrefix(state.Result, "cannot download latest.json: ") {
				tb.Errorf("the check at %s says %q", state.CheckedAt, state.Result)
			}
		}
		tb.Logf("%d checks failed in %d days", failed, days)
		if failed < days {
			tb.Errorf("%d checks ran in %d days, want one a day at least", failed, days)
		}
		if now := upd12GoodAt(tb, on); !now.Equal(good) || len(kit.Site.RequestsSince(asked)) != 0 {
			tb.Errorf("with ur.io out of reach the last good check moved from %s to %s, and %d requests came", good, now, len(kit.Site.RequestsSince(asked)))
		}
		if err := on.SetClockOffset(0); err != nil {
			tb.Fatal(err)
		}
		// she signs in only now, when her clock is right: no service takes a sign-in of eight days ago
		updSignIn(ctx, tb, on)

		// 2. the report, one yes for Codex's entry, and the command she runs herself
		left := "sudo rm -rf '" + updIncoming(updRelease4) + "'"
		moved := "codex: ur's hooks name " + former + ", not " + updLink
		execs, before := len(on.Execs()), userOffFiles(tb, on, "/usr/local", nil)
		screen := on.Doctor(ctx, tb, 1, userOffAnswer{Asked: "Apply this fix? [y/N] ", Typed: "y"})
		requireUserDocFails(tb, on, screen,
			fmt.Sprintf("Updates: the last good check was %d days ago. Run ur update --check.", days),
			"The release statement expired. Run ur update --check.",
			"An update was cut off. Verify no updater is running, then run "+left+" and ur update --check.",
			moved)
		requireUserDocSays(tb, on, screen, "✓ Fixed "+moved)
		if commands := userDocSection(screen, userDocForYou); !slices.Equal(commands, []string{"  " + left}) || !strings.Contains(screen, "\n1 fix, and 1 command for you to run with sudo.\n") {
			tb.Errorf("ur doctor lists %q for her to run, want %q", commands, left)
		}
		if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
			tb.Errorf("ur doctor ran %q", ran)
		}
		if changes := userOffChanges(before, userOffFiles(tb, on, "/usr/local", nil)); len(changes) != 0 {
			tb.Errorf("ur doctor changed %q", changes)
		}
		hooks, err := on.ReadFile(on.Home() + "/.codex/hooks.json")
		if err != nil || !strings.Contains(string(hooks), updLink) || strings.Contains(string(hooks), updFolder) {
			tb.Errorf("Codex's hooks do not name %s alone: %v\n%s", updLink, err, hooks)
		}
		if seal := userDocSeals(tb, on)["codex"]; !strings.Contains(seal, updLink) || strings.Contains(seal, updFolder) {
			tb.Errorf("Codex's seal does not name %s alone:\n%s", updLink, seal)
		}

		// also: uninstall.sh, which is ur.io's, says what it would do and does nothing
		if err := on.WriteFile("/etc/hosts", reached, 0o644); err != nil {
			tb.Fatal(err)
		}
		dry := requireUserOffDry(ctx, tb, on, "/bin/sh", "-c", userOffUninstall+" -s -- --dry-run")
		tb.Logf("uninstall.sh --dry-run:\n%s", dry)
		plan := userOffPlan(tb, dry)
		for _, version := range []string{updRelease2, updRelease3} {
			updSays(tb, "uninstall.sh --dry-run", plan, "Remove the verified release in "+updFolder+version+".\n")
		}
		updSays(tb, "uninstall.sh --dry-run", plan, "Remove "+updLink+" (script install) under /usr/local/lib/ur.\n", "Remove staged release downloads in "+updFolder+".incoming.\n",
			"Remove your update state "+on.Home()+"/.local/state/ur/update.json.\n", "Remove the download cache "+on.Home()+"/.cache/ur/update.\n",
			"Keep administrator settings at "+upd9Administrators+".")

		// 3. and with her y does it, and nothing it did not say. Her update state and the cut-off update's download are there
		for _, name := range []string{"/.local/state/ur/update.json", "/.local/state/ur/update.lock", "/.cache/ur/update/" + releaseKitArchive(updRelease4)} {
			if !on.Exists(on.Home() + name) {
				tb.Errorf("%s is not there to remove", on.Home()+name)
			}
		}
		steps := len(on.RootSteps())
		screen = on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"}, userOffAnswer{Asked: userOffDataQuestion, Typed: ""})
		tb.Logf("uninstall.sh:\n%s\nas root: %q", screen, on.RootSteps()[steps:])
		if said := userOffPlan(tb, screen); userOffSize.ReplaceAllString(said, "") != userOffSize.ReplaceAllString(plan, "") {
			tb.Errorf("the dry run's plan was\n%s\nand the real run's\n%s", plan, said)
		}
		named, removals := userOffRemovals(on, plan), on.RootSteps()[steps:]
		if len(removals) == 0 {
			tb.Error("uninstall.sh removed nothing as root")
		}
		for _, step := range removals {
			words := strings.Fields(step)
			if words[0] != "rm" && words[0] != "rmdir" {
				tb.Errorf("sudo ran %q", step)
			}
			for _, word := range words[1:] {
				if !strings.HasPrefix(word, "-") && !slices.ContainsFunc(named, func(name string) bool { return word == name || strings.HasPrefix(word, name+"/") }) {
					tb.Errorf("sudo ran %q, and the plan does not name %s", step, word)
				}
			}
		}
		requireUserOffGone(ctx, tb, on)
		requireUserOffOwn(tb, on, ".codex/config.toml", ".codex/hooks.json")
		if lock := on.Home() + "/.local/state/ur/update.lock"; on.Exists(lock) {
			tb.Errorf("%s is still there", lock)
		}
		if data, err := on.ReadFile(upd9Administrators); err != nil || string(data) != administrators {
			tb.Errorf("the administrator's %s holds %q: %v", upd9Administrators, data, err)
		}
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		on.AwaitListed(ctx, tb, false)
		on.RequireLive(tb)
		privacy.Check(ctx, tb)
		run.Complete()
	})
}
