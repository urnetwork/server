//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-1 to UPD-4: Dana's Linux computer, where install.sh put ur, learns of a newer release, takes it after one yes, and
// refuses, notices or undoes every other one (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a statement older than one seen before is refused with.
const updOlderStatement = "refused: GitHub sent an older release statement than one already seen"

// UPD-1. The daemon finds 2026.4.3 at the minute it drew; Dana reads one preview, answers y and types her password; and
// everything that starts ur, a Claude Code session among them, carries on through the switch, with none of the session's
// events missing from her record. Sam's daemon on the same computer takes the release at its own idle minute.
func TestE2eUserUpd1(t *testing.T) {
	run := newUserVariantRun(t, "UPD-1", "default")
	closing := newCaseClose(t, "UPD-1", nil)
	kit := newReleaseKit(t, 124)
	old := kit.promote(t, updMake(t, kit, kit.pair(t, 1), updRelease2, nil, nil))
	next := updMake(t, kit, kit.pair(t, 1), updRelease3, nil, nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		world.privacy.Capture.AddSecret("dana's password", []byte(updPassword))
		on := updComputer(ctx, tb, world, &computer.Args{Others: []string{"sam"}, Sudo: computer.SudoPassword, Password: updPassword, ClockMoves: true}, "claude")
		// she has Claude Code stop where a hook of its session goes unrecorded, as a Team's record_required does, and her
		// yes makes the vault its sessions are recorded in
		installs := on.Do(ctx, tb, 0, "ur", "install", "--yes", "--record-required", "claude")
		updSays(tb, "ur install", installs, "recorded in your network's vault, which your yes makes if you have none")
		updSaysNot(tb, "ur install", installs, "your vault is not made yet")
		record := world.Record(ctx, tb, on)

		// 1. the daily check, at the minute the daemon drew: her clock moves to just before it
		kit.promote(t, next)
		asked := len(kit.Site.Requests())
		due := updStateOf(tb, on, "").NextCheckAt
		if due.IsZero() {
			tb.Fatalf("the daemon drew no minute for its check:\n%s", updService(on, "", "log"))
		}
		offset := max(0, time.Until(due)-15*time.Second)
		if err := on.SetClockOffset(offset); err != nil {
			tb.Fatal(err)
		}
		updRestart(ctx, tb, on)
		var checked *updState
		if err := s5Wait(ctx, func() error {
			// the count is read first, so a request of the minute itself never reads as early
			if early := len(kit.Site.RequestsSince(asked)); early != 0 && time.Now().Add(offset).Before(due) {
				tb.Fatalf("the daemon sent %d requests before its minute, %s", early, due)
			}
			if checked = updStateOf(tb, on, ""); checked.CheckedAt.Before(due) {
				return fmt.Errorf("the last check was at %s, and the next is due at %s", checked.CheckedAt, checked.NextCheckAt)
			}
			return nil
		}); err != nil {
			tb.Fatalf("the daily check did not run: %v", err)
		}
		if late := checked.CheckedAt.Sub(due); time.Minute < late || checked.Floor != updRelease3 || !checked.NextCheckAt.After(checked.CheckedAt) {
			tb.Errorf("the check ran %s after its minute, and left %+v", late, checked)
		}
		if read := updAnswered(kit.Site.RequestsSince(asked)); !slices.Equal(read, updChecked) {
			tb.Errorf("the daily check read %q, want %q", read, updChecked)
		}
		for _, request := range kit.Site.RequestsSince(asked) {
			if !slices.Contains(updCheckAddresses(next), request.Address()) {
				tb.Errorf("the daily check asked for %s", request.Address())
			}
		}
		if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
			tb.Error(err)
		}
		if err := on.SetClockOffset(0); err != nil {
			tb.Fatal(err)
		}
		updUnlock(ctx, tb, on)
		updSays(tb, "ur status", on.Do(ctx, tb, 0, "ur", "status"), "version:    "+updRelease2+"\n", "update:     ur "+updRelease3+" is out (this is "+updRelease2+"): ur update\n")
		hint := "ur " + updRelease3 + " is out · ur update"
		updConsole(ctx, tb, on, hint)
		updSaysNot(tb, "the console, opened again", updConsole(ctx, tb, on, "Ctrl-D leave"), hint)
		// the console's session stays open when its window closes, through a restart of the daemon too, so she closes it
		updCloseSession(ctx, tb, on)
		world.Opened()
		// its agent has a repo of its own, in a network where no agent worked before
		world.statements = append(world.statements, "repo_create(agents) by "+on.Name, "repo_create(agent) by "+on.Name)
		updAs(ctx, tb, on, "sam", 0, "ur", "install-daemon")

		// 4, first half. a Claude Code session calls ur's tools
		session := openUpdSession(ctx, tb, on, "List my repos "+world.privacy.Canary("what Dana asked Claude Code"))
		updSays(tb, "evs_repos before the switch", session.Call(ctx, tb, "evs_repos"), record.VaultId.String())
		own := updStable(tb, on)
		daemons := map[string]string{"": updService(on, "", "pid"), "sam": updService(on, "sam", "pid")}

		// also: she answers N first
		on.Do(ctx, tb, 0, "sudo", "-k")
		steps := len(on.RootSteps())
		installed := userOffFiles(tb, on, "/usr/local", nil)
		updSays(tb, "No", on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "n"}), "Nothing changed.")
		if changes, ran := userOffChanges(installed, userOffFiles(tb, on, "/usr/local", nil)), on.RootSteps()[steps:]; len(changes) != 0 || len(ran) != 0 {
			tb.Errorf("after No: %q, and sudo ran %q", changes, ran)
		}

		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease3)...)

		// 2 and 3. yes, while something starts ur all the time
		watch := newUpdWatch(tb, on, old, next)
		const stop = "/tmp/stop"
		starts, err := on.Start(&computer.Command{Env: on.Env, Argv: []string{"/bin/sh", "-c", "while [ ! -e " + stop + " ]; do " + updLink + " --version || echo \"it did not start: $?\"; done"}})
		if err != nil {
			tb.Fatal(err)
		}
		screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"}, userOffAnswer{Asked: updPasswordPrompt, Typed: updPassword})
		tb.Logf("ur update:\n%s", screen)
		preview := updPreviewOf(tb, screen, updRelease2, updRelease3)
		updSays(tb, "the preview", preview.Text, "a script install ("+updLink, "signed by both release keys", updRelease2+"'s folder is kept",
			"each of your daemons keeps "+updRelease2+" until its next idle minute, then restarts on "+updRelease3)
		updSays(tb, "the end", screen, "ur is "+updRelease3+" now.")
		if strings.Count(screen, updPasswordPrompt) != 1 || strings.Contains(screen, updPassword) {
			tb.Error("want one password asked, and never shown")
		}
		if ran := on.RootSteps()[steps:]; !slices.Equal(ran, preview.Steps) {
			tb.Errorf("sudo ran %q, and the preview named %q", ran, preview.Steps)
		}
		folder := updFolder + updRelease3
		for _, step := range []string{"cp -P " + on.Home() + "/.cache/ur/update/" + releaseKitArchive(updRelease3) + " " + updIncoming(updRelease3), "chmod 0644 " + updIncoming(updRelease3),
			"tar -xzf " + updIncoming(updRelease3) + " -C " + folder + " --no-same-owner", "mv -f /usr/local/bin/.ur.new " + updLink} {
			if !slices.Contains(preview.Steps, step) {
				tb.Errorf("no step is %q: %q", step, preview.Steps)
			}
		}
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		updRuns(ctx, tb, on, updRelease3)
		updKeeps(tb, on, updRelease2, updRelease3)
		updStarted(ctx, tb, on, starts, stop)
		watch.Named(tb, updRelease2, updRelease3)
		on.ClearFaults()
		if changes := userOffChanges(own, updStable(tb, on)); len(changes) != 0 {
			tb.Errorf("the update touched what names ur: %q", changes)
		}

		// 4, second half. the session goes on through the old daemon, whose hooks are the new release's from here on
		waits := "daemon:     the daemon runs " + updRelease2 + "; ur is " + updRelease3 + ": it restarts when idle\n"
		updSays(tb, "dana's ur status", on.Do(ctx, tb, 0, "ur", "status"), waits)
		updSays(tb, "evs_repos after the switch", session.Call(ctx, tb, "evs_repos"), record.VaultId.String())

		// also: sam's status says when his daemon takes it, and it does at its own idle minute, while Dana's sees the new
		// release too and waits for her session to end
		quiet := on.Now()
		updSays(tb, "sam's ur status", updAs(ctx, tb, on, "sam", 0, "ur", "status"), waits)
		updIdleRestart(ctx, tb, on, "sam", daemons["sam"], quiet)
		updPass(ctx, tb, on, 0, func() error {
			if !strings.Contains(updService(on, "", "log"), "another release of ur is at "+updLink+": this daemon restarts on it at its next idle minute") {
				return errors.New("Dana's daemon has not looked at the link")
			}
			return nil
		})
		if now := updService(on, "", "pid"); now != daemons[""] {
			tb.Errorf("the daemon restarted under an open session: %s, then %s", daemons[""], now)
		}
		quiet = on.Now()
		session.Close(ctx, tb)
		hooks := updHooks(2)
		session.RequireTaken(tb, hooks)
		updIdleRestart(ctx, tb, on, "", daemons[""], quiet)
		// her services judge a request by its date
		if err := on.SetClockOffset(0); err != nil {
			tb.Fatal(err)
		}
		world.release = next
		updUnlock(ctx, tb, on)
		status := on.Do(ctx, tb, 0, "ur", "status")
		updSays(tb, "ur status after the restart", status, "version:    "+updRelease3+"\n")
		updSaysNot(tb, "ur status after the restart", status, " is out", "it restarts when idle")
		updSays(tb, "sam's ur status after the restart", updAs(ctx, tb, on, "sam", 0, "ur", "status"), "version:    "+updRelease3+"\n")
		if changes := userOffChanges(own, updStable(tb, on)); len(changes) != 0 {
			tb.Errorf("the daemon's new release touched what names ur: %q", changes)
		}
		// her record has the session whole, though its first hooks were one release's and its last the other's
		session.AwaitRecorded(ctx, tb, record, hooks, "ur/evs_repos", "ur/evs_repos")
		world.Ran(&inst1Script{SessionId: session.id, Prompt: session.prompt})
		updShown(closing, on, updScreen, screen, "ur is "+updRelease3+" now.")
		updShown(closing, on, "ur status after the restart", status, "version:    "+updRelease3)
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
	})
}

// UPD-2. A release with any one check failing is refused by that check's name before anything is unpacked or run, and an
// archive changed after the first check fails the second. What ur.io publishes as its key is never read.
func TestE2eUserUpd2(t *testing.T) {
	run := newUserVariantRun(t, "UPD-2", "default")
	closing := newCaseClose(t, "UPD-2", nil)
	kit := newReleaseKit(t, 121)
	pair, attacker := kit.pair(t, 1), kit.pair(t, 3)
	old := kit.promote(t, updMake(t, kit, pair, updRelease2, nil, nil))
	type refusal struct {
		what    string
		release *computetest.FakeRelease
		words   string
	}
	refusals := []*refusal{}
	for _, broken := range []computetest.FakeReleaseBreak{
		computetest.FakeReleaseNoMldsaSignature, computetest.FakeReleaseOtherEd25519Key, computetest.FakeReleaseOtherMldsaContext, computetest.FakeReleaseOtherStatement, computetest.FakeReleaseOtherArtifacts,
	} {
		refusals = append(refusals, &refusal{what: string(broken),
			release: updMake(t, kit, pair, updRelease3, nil, func(args *computetest.FakeReleaseArgs) { args.Break = broken }),
			words:   strings.ReplaceAll(releaseKitRefusals[broken], releaseKitSecond, updRelease3)})
	}
	stub := computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease3})
	refusals = append(refusals, &refusal{what: "the published key replaced", release: updMake(t, kit, attacker, updRelease3, stub, nil), words: releaseKitUnsigned("bad", "missing")})
	good := updMake(t, kit, pair, updRelease3, nil, nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := updComputer(ctx, tb, world, &computer.Args{})
		asked := len(kit.Site.Requests())
		daemon := updService(on, "", "pid")
		installed := userOffFiles(tb, on, "/usr/local", nil)

		for _, test := range refusals {
			if test.release.Pair == attacker {
				if err := kit.Site.PublishKey(attacker); err != nil {
					tb.Fatal(err)
				}
			}
			kit.promote(t, test.release)
			execs, writes := len(on.Execs()), len(on.Writes())
			screen := on.At(ctx, tb, 1, []string{"ur", "update"})
			tb.Logf("%s:\n%s", test.what, screen)
			updSays(tb, test.what, screen, test.words)
			updShown(closing, on, updScreen+", "+test.what, screen, test.words)
			updSaysNot(tb, test.what, screen, userOffNoQuestion, "sudo")
			if ran := on.Ran(execs, func(exec *computer.Exec) bool {
				return exec.Root || slices.Contains([]string{"sudo", "tar"}, path.Base(exec.Path)) || strings.HasPrefix(exec.Path, updFolder+updRelease3) || strings.HasPrefix(exec.Path, on.Home()+"/.cache")
			}); len(ran) != 0 {
				tb.Errorf("%s: it ran %q", test.what, ran)
			}
			for _, write := range on.Writes()[writes:] {
				if strings.HasPrefix(write.Path, "/usr/local") {
					tb.Errorf("%s: it asked for %s %s", test.what, write.Kind, write.Path)
				}
			}
			if changes := userOffChanges(installed, userOffFiles(tb, on, "/usr/local", nil)); len(changes) != 0 {
				tb.Errorf("%s: it changed %q", test.what, changes)
			}
			for name := range releaseKitCached(t, on.FakeReleaseComputer) {
				tb.Errorf("%s: it kept %s", test.what, name)
			}
			if test == refusals[0] {
				updSays(tb, "ur status after "+test.what, on.Do(ctx, tb, 0, "ur", "status"), " failed: "+test.words)
			}
		}

		// also: a good release, its archive changed between the first check and root's copy
		kit.promote(t, good)
		updLosesFile(ctx, tb, world, on, 0, 1, updReads(good.Version)...)
		steps, changed := len(on.RootSteps()), make(chan error, 1)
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
		yes := userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"}
		screen := on.At(ctx, tb, 1, []string{"ur", "update"}, yes)
		select {
		case err := <-changed:
			if err != nil {
				tb.Fatal(err)
			}
		default:
			tb.Fatalf("root copied no archive:\n%s", screen)
		}
		updSays(tb, "a changed copy", screen, "in root's folder does not match its signed sum, so something changed it after the first check", "nothing in use changed")
		preview := updPreviewOf(tb, screen, updRelease2, updRelease3)
		for _, step := range on.RootSteps()[steps:] {
			if strings.HasPrefix(step, "tar") || !slices.Contains(append(slices.Clone(preview.Steps), preview.Fails...), step) {
				tb.Errorf("root ran %q on an archive that failed its check", step)
			}
		}
		if on.Exists(updFolder+updRelease3) || len(releaseKitCached(t, on.FakeReleaseComputer)) != 0 {
			tb.Error("the changed archive left something")
		}
		updKeeps(tb, on, updRelease2)
		updRuns(ctx, tb, on, updRelease2)
		if now := updService(on, "", "pid"); now != daemon {
			tb.Errorf("the daemon restarted: %s, then %s", daemon, now)
		}
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)

		// only the breaks were refused: the same release, whole, is taken, whatever ur.io publishes as its key
		updShown(closing, on, updScreen+", a changed copy", screen, "nothing in use changed")
		screen = on.At(ctx, tb, 0, []string{"ur", "update"}, yes)
		updSays(tb, "the whole release", screen, "ur is "+updRelease3+" now.")
		updShown(closing, on, updScreen+", the whole release", screen, "ur is "+updRelease3+" now.")
		updRuns(ctx, tb, on, updRelease3)
		updKeeps(tb, on, updRelease2, updRelease3)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		for _, request := range kit.Site.Requests() {
			if strings.Contains(request.Path, "/release-key.") {
				tb.Errorf("ur read a published key: %s", request.Address())
			}
		}
		if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
			tb.Error(err)
		}
	})
}

// UPD-3. A replayed statement is refused and an older release never offered, whatever the clock says; a statement past
// its expiry still moves ur forward and is named, until a newer release is out; a wrong clock is named by the api's time;
// and where GitHub has no release ur says so.
func TestE2eUserUpd3(t *testing.T) {
	run := newUserVariantRun(t, "UPD-3", "default")
	closing := newCaseClose(t, "UPD-3", nil)
	kit := newReleaseKit(t, 122)
	pair := kit.pair(t, 1)
	const day = 24 * time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	// the computer's clock starts a day before 2026.4.5's statement expires, which was signed more than 90 days ago, so a
	// clock 90 days back is behind and not yet before the signing; the statements the case only serves have no archive
	// of their own
	signed := func(at time.Duration, until time.Duration) func(args *computetest.FakeReleaseArgs) {
		return func(args *computetest.FakeReleaseArgs) { args.Signed, args.Expires = now.Add(at), now.Add(until) }
	}
	served := func(version string) *computetest.FakeReleaseProgram {
		return computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: version})
	}
	first := kit.promote(t, updMake(t, kit, pair, updRelease3, nil, signed(-103*day, -40*day-3*time.Hour)))
	oldest := updMake(t, kit, pair, updRelease2, served(updRelease2), signed(-104*day, -39*day))
	older := updMake(t, kit, pair, updRelease4, served(updRelease4), signed(-102*day, -41*day-time.Hour))
	newest := updMake(t, kit, pair, updRelease5, nil, signed(-101*day, -41*day))
	fresh := updMake(t, kit, pair, updRelease6, served(updRelease6), signed(-57*day, 3*day))
	runUpd(t, run, closing, kit, first, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{Others: []string{"sam"}, ClockOffset: -42 * day, ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		on.Do(ctx, tb, 0, "ur", "install-daemon")
		clock := func(offset time.Duration) {
			tb.Helper()
			if err := on.SetClockOffset(offset); err != nil {
				tb.Fatal(err)
			}
		}
		serve := func(version string) {
			tb.Helper()
			if err := kit.Site.Replay(version); err != nil {
				tb.Fatal(err)
			}
		}

		// 1. 2026.4.5's statement, and then 2026.4.4's again: refused, after a restart and a reboot too
		for _, release := range []*computetest.FakeRelease{oldest, older, newest} {
			kit.promote(t, release)
		}
		updSays(tb, "the check", on.Do(ctx, tb, 2, "ur", "update", "--check"), "ur "+updRelease5+" is out (this is "+updRelease3+")")
		planned := updPreviewOf(tb, on.Do(ctx, tb, 0, "ur", "update", "--dry-run"), updRelease3, updRelease5)
		serve(updRelease4)
		for _, before := range []struct {
			what string
			act  func()
		}{
			{what: "the replay", act: func() {}},
			{what: "a restart", act: func() { updRestart(ctx, tb, on) }},
			{what: "a reboot", act: func() { updReboot(ctx, tb, on) }},
		} {
			before.act()
			if state := updStateOf(tb, on, ""); state.Floor != updRelease5 {
				tb.Errorf("after %s the floor is %q, want %s", before.what, state.Floor, updRelease5)
			}
			updSays(tb, "a check after "+before.what, on.Do(ctx, tb, 1, "ur", "update", "--check"), updOlderStatement)
			screen := on.At(ctx, tb, 1, []string{"ur", "update"})
			updSays(tb, "ur update after "+before.what, screen, updOlderStatement)
			updSaysNot(tb, "ur update after "+before.what, screen, userOffNoQuestion)
		}

		// also: with no release there, sam, who has seen none, reads that none is published, and Dana that there was one
		gone, err := kit.Site.AddFault(&computetest.FakeFileFault{Kind: computetest.FakeFileWithheld, Address: computetest.FakeReleaseLatestUrl})
		if err != nil {
			tb.Fatal(err)
		}
		updSays(tb, "sam's check of no release", updAs(ctx, tb, on, "sam", 1, "ur", "update", "--check"),
			"no release of ur is published yet at github.com/urnetwork/sidecar/releases, so there is nothing to check this ur against")
		updSays(tb, "Dana's check of no release", on.Do(ctx, tb, 1, "ur", "update", "--check"),
			"cannot download ur-release.json: GitHub has no newest release of ur now, though ur has seen one before")
		if gone.Acted() != 2 {
			tb.Errorf("the statement was withheld %d times, want 2", gone.Acted())
		}
		kit.Site.ClearFaults()

		// 2. a release below the one sam runs is not offered
		serve(updRelease2)
		for _, command := range [][]string{{"ur", "update", "--check"}, {"ur", "update"}} {
			words := updAs(ctx, tb, on, "sam", 0, command...)
			updSays(tb, "sam's update", words, "ur "+updRelease3+" is the newest")
			updSaysNot(tb, "sam's update", words, " is out")
		}
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		updRuns(ctx, tb, on, updRelease3)

		// 3. the clock passes 2026.4.5's expiry, and nothing newer came: named, and still installed
		clock(0)
		serve(updRelease5)
		const old = "is too old to rely on"
		expired := "The newest signed release of ur " + old + " (it was good until " + newest.Expires.UTC().Format(time.DateOnly) + "), so ur can't confirm that it's up to date. ur keeps working."
		updSaysNot(tb, "the preview before the expiry", planned.Text+planned.Notes, old)
		updSays(tb, "ur status past the expiry", on.Do(ctx, tb, 0, "ur", "status"), "update:     "+expired+"\n", "update:     ur "+updRelease5+" is out (this is "+updRelease3+"): ur update\n")
		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease5)...)
		screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease3, updRelease5), Typed: "y"})
		tb.Logf("ur update past the expiry:\n%s", screen)
		preview := updPreviewOf(tb, screen, updRelease3, updRelease5)
		if preview.Text != planned.Text {
			tb.Errorf("the preview changed with the expiry, from\n%s\nto\n%s", planned.Text, preview.Text)
		}
		updSays(tb, "the preview past the expiry", preview.Notes, expired)
		updSays(tb, "the end", screen, "ur is "+updRelease5+" now.")
		updShown(closing, on, updScreen+" past the expiry", screen, expired, "ur is "+updRelease5+" now.")
		updRuns(ctx, tb, on, updRelease5)

		// 4. with a wrong clock ur judges by the api's time, which her daemon has once it is signed in
		updRestart(ctx, tb, on)
		world.release = newest
		updJoinAhead(ctx, tb, world, on)
		behind := func(count int) string { return fmt.Sprintf("This computer's clock is %d days behind", count) }
		const (
			ahead    = "This computer's clock is 5 days ahead of the api's time, so ur judges by the api's time."
			unsigned = ": it is earlier than the newest release statement's signing."
		)
		at := func(what string, offset time.Duration, words []string, not []string) {
			tb.Helper()
			clock(offset)
			status := on.Do(ctx, tb, 0, "ur", "status")
			updSays(tb, "ur status "+what, status, words...)
			updShown(closing, on, "ur status "+what, status, words...)
			updSaysNot(tb, "ur status "+what, status, not...)
			// no statement moves ur back, for dana, who has seen a newer one, or for sam, who has not
			latest := kit.Site.Latest()
			serve(updRelease4)
			updSays(tb, "a replay "+what, on.Do(ctx, tb, 1, "ur", "update", "--check"), updOlderStatement)
			serve(updRelease2)
			updSays(tb, "sam's update "+what, updAs(ctx, tb, on, "sam", 0, "ur", "update"), "ur "+updRelease5+" is the newest")
			kit.promote(t, latest)
			updRuns(ctx, tb, on, updRelease5)
		}
		// each distance is shown in whole days, and a few minutes pass between a move and the next look
		at("90 days back", -90*day-10*time.Minute, []string{expired, behind(90) + "."}, []string{" is out"})

		// also: 2026.4.6 is released, signed 57 days ago, and the warning clears
		clock(0)
		kit.promote(t, fresh)
		out := "ur " + updRelease6 + " is out (this is " + updRelease5 + ")"
		checked := on.Do(ctx, tb, 2, "ur", "update", "--check")
		updSays(tb, "the check of the newer release", checked, out)
		updSaysNot(tb, "the check of the newer release", checked, old)
		at("with the clock right", 0, []string{"version:    " + updRelease5 + "\n", out}, []string{old, "This computer's clock"})
		// the statement holds three days more, so by this clock alone it would be expired
		at("5 days ahead", 5*day+10*time.Minute, []string{out, ahead}, []string{old})
		at("before the signing", -58*day-10*time.Minute, []string{out, behind(58) + unsigned}, []string{old})
		clock(0)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
	})
}

// UPD-4. A release that does not start goes back at once, an update killed between two steps leaves the old ur running
// and the next one cleans up first, and a rollback is offered the newer release again. At every step the link names a
// release that is whole.
func TestE2eUserUpd4(t *testing.T) {
	run := newUserVariantRun(t, "UPD-4", "default")
	closing := newCaseClose(t, "UPD-4", nil)
	kit := newReleaseKit(t, 123)
	pair := kit.pair(t, 1)
	first := kit.promote(t, updMake(t, kit, pair, updRelease2, nil, nil))
	bad := updMake(t, kit, pair, updRelease3, computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease3, ExitsAtStart: true}), nil)
	good := updMake(t, kit, pair, updRelease4, nil, nil)
	later := updMake(t, kit, pair, updRelease5, nil, nil)
	runUpd(t, run, closing, kit, first, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := updComputer(ctx, tb, world, &computer.Args{})
		// a session of hers keeps the daemon on its release while the link moves there and back
		busy, err := on.dial(ctx)
		if err != nil {
			tb.Fatal(err)
		}
		defer busy.Close()
		watch := newUpdWatch(tb, on, first, bad, good, later)
		update := func(from string, to string, exit int) (string, *updPreview) {
			tb.Helper()
			steps := len(on.RootSteps())
			screen := on.At(ctx, tb, exit, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(from, to), Typed: "y"})
			tb.Logf("ur update from %s to %s:\n%s", from, to, screen)
			preview := updPreviewOf(tb, screen, from, to)
			ran := on.RootSteps()[steps:]
			if exit == 0 && !slices.Equal(ran, preview.Steps) || slices.ContainsFunc(ran, func(step string) bool {
				return !slices.Contains(preview.Steps, step) && !slices.Contains(preview.Fails, step)
			}) {
				tb.Errorf("sudo ran %q, and the preview named %q, or %q where a step fails", ran, preview.Steps, preview.Fails)
			}
			return screen, preview
		}
		left := func(name string) string {
			return "first, " + name + ", left by an update that did not finish or was rolled back, is removed"
		}
		// the next update after a cut names all it cleans, does that first, and finishes
		finish := func(what string, leftovers ...string) {
			tb.Helper()
			screen, preview := update(updRelease2, updRelease4, 0)
			for i, name := range leftovers {
				updSays(tb, "the preview after "+what, preview.Text, left(name))
				if preview.Steps[i] != "rm -rf "+name {
					tb.Errorf("the update after %s runs %q as step %d, want %s removed", what, preview.Steps[i], i+1, name)
				}
			}
			updSays(tb, "the end", screen, "ur is "+updRelease4+" now. "+updRelease2+" is kept: ur update --rollback goes back to it.")
			updShown(closing, on, updScreen+" after "+what, screen, "ur is "+updRelease4+" now.")
			updRuns(ctx, tb, on, updRelease4)
			updKeeps(tb, on, updRelease2, updRelease4)
		}
		rollback := func() {
			tb.Helper()
			steps := len(on.RootSteps())
			screen := on.At(ctx, tb, 0, []string{"ur", "update", "--rollback"}, userOffAnswer{Asked: "Roll ur " + updRelease4 + " back to " + updRelease2 + "?", Typed: "y"})
			updSays(tb, "the rollback", screen, "ur is "+updRelease2+" again.")
			ran := on.RootSteps()[steps:]
			if len(ran) == 0 {
				tb.Error("the rollback ran no step of root's")
			}
			for _, step := range ran {
				updSays(tb, "the rollback's preview", screen, updShownStep+step+"\n")
			}
			updRuns(ctx, tb, on, updRelease2)
			updKeeps(tb, on, updRelease2, updRelease4)
		}

		// 1. 2026.4.3 exits at its start
		kit.promote(t, bad)
		screen, _ := update(updRelease2, updRelease3, 1)
		updShown(closing, on, updScreen+" to a bad release", screen, "so ur went back to "+updRelease2+" at once")
		updSays(tb, "a bad release", screen, "ur "+updRelease3+" failed its self-test", updLink+" --version failed", "so ur went back to "+updRelease2+" at once")
		updRuns(ctx, tb, on, updRelease2)
		updKeeps(tb, on, updRelease2)
		watch.Named(tb, updRelease2, updRelease3, updRelease2)

		// 2. 2026.4.4, killed after the copy, and, from 2026.4.2 once more, after the unpack
		kit.promote(t, good)
		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease4)...)
		folder, incoming := updFolder+updRelease4, updIncoming(updRelease4)
		updCut(ctx, tb, on, updRelease2, updRelease4, func(argv []string) bool { return argv[0] == "install" && argv[len(argv)-1] == folder })
		updRuns(ctx, tb, on, updRelease2)
		if !on.Exists(incoming) || on.Exists(folder) {
			tb.Fatal("the first cut was not between the copy and the unpack")
		}
		finish("the first cut", incoming)
		watch.Named(tb, updRelease2, updRelease4)
		rollback()
		updCut(ctx, tb, on, updRelease2, updRelease4, func(argv []string) bool { return argv[0] == "ln" })
		updRuns(ctx, tb, on, updRelease2)
		if !on.Exists(incoming) || !on.Exists(folder+"/ur") {
			tb.Fatal("the second cut was not between the unpack and the link")
		}
		if now := updService(on, "", "pid"); strings.Contains(updService(on, "", "log"), "restarting through the unit") {
			tb.Errorf("the daemon restarted, and is process %s", now)
		}
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
		finish("the second cut", incoming, folder)
		watch.Named(tb, updRelease4, updRelease2, updRelease4)
		if err := busy.Close(); err != nil {
			tb.Error(err)
		}

		// 3. back to 2026.4.2, and 2026.4.4 again
		rollback()
		updSays(tb, "the check after the rollback", on.Do(ctx, tb, 2, "ur", "update", "--check"), "ur "+updRelease4+" is out (this is "+updRelease2+")")
		finish("the rollback", folder)
		watch.Named(tb, updRelease4, updRelease2, updRelease4)

		// also: the disk fills while 2026.4.5 unpacks, and then there is room
		kit.promote(t, later)
		installed := userOffFiles(tb, on, "/usr/local", nil)
		full, err := on.Refuse(&computer.Refusal{Path: updFolder + updRelease5 + "/", Error: "ENOSPC"})
		if err != nil {
			tb.Fatal(err)
		}
		screen, _ = update(updRelease4, updRelease5, 1)
		updSays(tb, "a full disk", screen, "No space left on device", "nothing in use changed")
		updShown(closing, on, updScreen+" on a full disk", screen, "No space left on device", "nothing in use changed")
		if changes := userOffChanges(installed, userOffFiles(tb, on, "/usr/local", nil)); full.Acted() == 0 || len(changes) != 0 {
			tb.Errorf("the disk was full %d times, and what is installed changed: %q", full.Acted(), changes)
		}
		watch.Named(tb, updRelease4)
		on.ClearFaults()
		watch.Start()
		update(updRelease4, updRelease5, 0)
		updRuns(ctx, tb, on, updRelease5)
		// the release before the one in use, and no older one
		updKeeps(tb, on, updRelease4, updRelease5)
		watch.Named(tb, updRelease4, updRelease5)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
	})
}

// Opens ur harness, the full-screen console, waits until its hint line shows words, and leaves. Answers what it showed.
func updConsole(ctx context.Context, t testing.TB, on *userOffComputer, words string) string {
	t.Helper()
	terminal := on.Open(ctx, t, "ur", "harness")
	shown := func() string { return userOffTerminalCode.ReplaceAllString(terminal.Screen(), "") }
	waitCtx, cancel := userOffStep(ctx)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		if !strings.Contains(shown(), words) {
			return errors.New("not yet")
		}
		return nil
	}); err != nil {
		t.Fatalf("the console does not show %q: %v\n%s", words, err, shown())
	}
	if err := terminal.Type("\x04"); err != nil {
		t.Fatal(err)
	}
	return on.Finish(ctx, t, terminal, 0)
}

// Closes the one session Dana's consoles opened and came back to: an open one keeps the daemon from its idle minute.
func updCloseSession(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	list := &sidecar.AgentList{}
	if words := on.Do(ctx, t, 0, "ur", "agents", "ls", "--json"); json.Unmarshal([]byte(words), list) != nil {
		t.Fatalf("ur agents ls says %s", words)
	}
	agents := slices.DeleteFunc(list.Agents, func(agent *sidecar.AgentListEntry) bool { return agent.Person })
	if len(agents) != 1 {
		t.Fatalf("the consoles opened %d sessions, want one", len(agents))
	}
	terminal := on.Open(ctx, t, "ur", "harness", "--plain", "--agent="+agents[0].Name)
	on.Expect(ctx, t, terminal, "Type to prompt")
	on.Type(t, terminal, "/close")
	on.Finish(ctx, t, terminal, 0)
}

// The files on Dana's computer that name ur for something else to start: Claude Code's and the daemon's unit. Each names
// the link, and none a release's folder.
func updStable(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, name := range append([]string{".config/systemd/user/" + updUnit}, userOffClaudeFiles...) {
		data, err := on.ReadFile(on.Home() + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if files[name] = string(data); !strings.Contains(files[name], updLink) || strings.Contains(files[name], updFolder) {
			t.Errorf("%s does not name %s, and that alone:\n%s", name, updLink, data)
		}
	}
	return files
}

// Ends the program that starts ur over and over, once it has had the new release, and holds that each start had the old
// one or, from then on, the new.
func updStarted(ctx context.Context, t testing.TB, on *userOffComputer, starts *computer.Process, stop string) {
	t.Helper()
	before, after := "ur "+computetest.FakeReleaseBinaryVersion(updRelease2), "ur "+computetest.FakeReleaseBinaryVersion(updRelease3)
	if err := s5Wait(ctx, func() error {
		if output, _ := starts.Output(); !strings.Contains(output, after) {
			return errors.New("ur has not started since the switch")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := on.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := starts.Wait(ctx)
	if err != nil || result.Exit != 0 || result.Stderr != "" {
		t.Fatalf("the program that starts ur: %v and exit %d\n%s", err, result.Exit, result.Stderr)
	}
	got := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	named := slices.Compact(slices.Clone(got))
	if !slices.Equal(named, []string{before, after}) {
		t.Errorf("ur started %d times through the update, as %q, want %s and then %s", len(got), named, before, after)
	}
	t.Logf("ur started %d times through the update", len(got))
}

// Cuts the computer's power and starts it again: what was running is gone, with the folders a start finds empty, and
// Dana's unit starts with it.
func updReboot(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	if err := on.Kill(); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"/tmp", "/run/user/1000", "/run/user/1001"} {
		entries, err := os.ReadDir(on.Host(folder))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if err := os.RemoveAll(on.Host(folder + "/" + entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	on.Do(ctx, t, 0, "systemctl", "--user", "is-enabled", updUnit)
	on.Do(ctx, t, 0, "systemctl", "--user", "start", updUnit)
	updAwaitRestart(ctx, t, on, "", "")
}
