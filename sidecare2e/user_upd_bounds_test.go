//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-13: hosts that send without end. Every file ur update and install.sh read stops at its cap or its signed size
// (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A file that goes on past its end, and what ur and install.sh say of it.
type upd13Fault struct {
	kind computetest.FakeFileFaultKind
	// The file's name.
	name string
	// The most that may be written of it: its cap, or an archive's listed size.
	most int64
	// How many bytes a padded file has past its end, and whether its answer names no length.
	padding int64
	unnamed bool
	// What each says, empty for a file it does not read: install.sh reads the sums' SSH signature alone, and ur the other
	// two.
	update  string
	install string
}

// The file and what is wrong with it.
func (self *upd13Fault) String() string {
	if self.kind != computetest.FakeFilePadded {
		return self.name + " " + string(self.kind)
	}
	return fmt.Sprintf("%s with %d bytes more, its length named %t", self.name, self.padding, !self.unnamed)
}

// Whether ur opens a file for it: an answer that names a length past the listed size is refused before the first byte.
func (self *upd13Fault) begins(archive string) bool {
	return self.name == archive && (self.kind != computetest.FakeFilePadded || self.unnamed)
}

// A command that may write no file past most bytes: the kernel refuses the byte after them, and the command fails otherwise
// than the case wants.
func upd13Bounded(most int64, argv ...string) []string {
	return append([]string{"prlimit", "--fsize=" + strconv.FormatInt(most, 10)}, argv...)
}

// What ran of a download that was refused: anything as root, anything that unpacks, and any program of the release's.
func upd13Unpacked(on *userOffComputer, from int, version string) []string {
	return on.Ran(from, func(exec *computer.Exec) bool {
		return exec.Root || slices.Contains([]string{"sudo", "tar", "gzip", "install", "cp", "mv", "ln"}, path.Base(exec.Path)) ||
			strings.HasPrefix(exec.Path, updFolder+version+"/") || strings.HasPrefix(exec.Path, on.Home()+"/.cache/") || strings.HasPrefix(exec.Path, "/tmp/")
	})
}

// UPD-13. The hosts Dana's ur update and install.sh read from send files that go on past their size or never end. Each
// download stops at its cap or its signed size, names the file, and leaves nothing; from honest hosts both then go on.
func TestE2eUserUpd13(t *testing.T) {
	run := newUserVariantRun(t, "UPD-13", "default")
	closing := newCaseClose(t, "UPD-13", nil)
	kit := newReleaseKit(t, 133)
	pair := kit.pair(t, 1)
	old := kit.promote(t, updMake(t, kit, pair, updRelease2, nil, nil))
	next := updMake(t, kit, pair, updRelease3, nil, nil)
	archive := releaseKitArchive(updRelease3)
	listed := int64(len(next.Files[archive]))
	const kept = "before it was verified, and ur stopped reading there"
	documents := []*upd13Fault{
		{kind: computetest.FakeFileEndless, name: "ur-release.json", most: 64 * 1024, update: "ur-release.json passed its limit of 64 KiB " + kept, install: "ur-release.json exceeds its limit of 65536 bytes"},
		{kind: computetest.FakeFileEndless, name: "SHA256SUMS", most: 1024 * 1024, update: "SHA256SUMS passed its limit of 1 MiB " + kept, install: "SHA256SUMS exceeds its limit of 1048576 bytes"},
		{kind: computetest.FakeFileEndless, name: "SHA256SUMS.sig", most: 16 * 1024, update: "SHA256SUMS.sig passed its limit of 16 KiB " + kept, install: ""},
		{kind: computetest.FakeFileEndless, name: "SHA256SUMS.sigs", most: 16 * 1024, update: "SHA256SUMS.sigs passed its limit of 16 KiB " + kept, install: ""},
		{kind: computetest.FakeFileEndless, name: "SHA256SUMS.sshsig", most: 16 * 1024, update: "", install: "SHA256SUMS.sshsig exceeds its limit of 16384 bytes"},
	}
	exceeds := fmt.Sprintf("%s exceeds its limit of %d bytes", archive, listed)
	archives := []*upd13Fault{
		{kind: computetest.FakeFilePadded, name: archive, most: listed, padding: 4096, update: archive + " passed its listed size, ", install: exceeds},
		{kind: computetest.FakeFilePadded, name: archive, most: listed, padding: 1, unnamed: true, update: archive + " passed its listed size, ", install: exceeds},
		{kind: computetest.FakeFileEndless, name: archive, most: listed, update: archive + " passed its listed size, ", install: exceeds},
		{kind: computetest.FakeFileShort, name: archive, most: listed, update: archive + " does not match its signed sum", install: archive + " does not match ur " + updRelease3 + "'s signed SHA256SUMS"},
	}
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Ingress.CertificateLifetime = 2 * upd8DayCount * upd8Day
	runUpd(t, run, closing, kit, old, settings, func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		updJoinAhead(ctx, tb, world, on)
		// so that no check of her daemon's meets a fault meant for hers
		on.Do(ctx, tb, 0, "ur", "update", "--daily", "off")
		fresh := world.LayOut(tb, "fresh debian", computetest.FakeInstallByScript, &computer.Args{})
		kit.promote(t, next)
		fault := func(test *upd13Fault) *computetest.FakeFileFault {
			tb.Helper()
			made := &computetest.FakeFileFault{Kind: test.kind, Address: kit.Site.Address(test.name)}
			switch test.kind {
			case computetest.FakeFilePadded:
				made.ByteCount, made.Unnamed = test.padding, test.unnamed
			case computetest.FakeFileShort:
				made.At = listed - 1
			}
			made, err := kit.Site.AddFault(made)
			if err != nil {
				tb.Fatal(err)
			}
			return made
		}
		asked := len(kit.Site.Requests())

		// one command of hers, which must fail with words and leave the computer as it was
		installed := releaseKitInstalled(t, on.FakeReleaseComputer)
		refused := func(test *upd13Fault, argv ...string) {
			tb.Helper()
			what := fmt.Sprintf("ur %s with %s", strings.Join(argv[1:], " "), test)
			made := fault(test)
			execs, writes := len(on.Execs()), len(on.Writes())
			screen := on.At(ctx, tb, 1, upd13Bounded(test.most, argv...))
			tb.Logf("%s:\n%s", what, screen)
			updSays(tb, what, screen, test.update)
			updSaysNot(tb, what, screen, userOffNoQuestion)
			userDocShowed(on, what, screen, test.update)
			if acted := made.Acted(); acted != 1 {
				tb.Errorf("%s: it was sent %d times, want once", what, acted)
			}
			if ran := upd13Unpacked(on, execs, updRelease3); len(ran) != 0 {
				tb.Errorf("%s: %q ran", what, ran)
			}
			if changes := userOffChanges(installed, releaseKitInstalled(t, on.FakeReleaseComputer)); len(changes) != 0 {
				tb.Errorf("%s changed what is installed: %q", what, changes)
			}
			for name := range releaseKitCached(t, on.FakeReleaseComputer) {
				tb.Errorf("%s: %s is kept", what, name)
			}
			// an archive that was begun was there to remove
			opened, removed := false, false
			for _, write := range on.Writes()[writes:] {
				if path.Base(write.Path) == archive {
					opened = opened || write.Kind == "open"
					removed = opened && write.Kind == "unlink"
				}
			}
			if begins := test.begins(archive); opened != begins || removed != begins {
				tb.Errorf("%s: the archive was begun %t and removed %t, want %t", what, opened, removed, begins)
			}
			kit.Site.ClearFaults()
		}
		// 1. what is read before anything is verified
		for _, test := range documents {
			if test.update == "" {
				continue
			}
			refused(test, "ur", "update", "--check")
			refused(test, "ur", "update")
		}
		// 2. the archive, whose size the signed statement lists; also: one byte short, it fails its sum
		for _, test := range archives {
			refused(test, "ur", "update")
		}

		// her daemon's own check stops the same way, and the one after it, from an honest host, goes on
		made, since := fault(documents[0]), on.Now()
		on.Do(ctx, tb, 0, "ur", "update", "--daily", "on")
		// lets time pass until her daemon has checked again since a moment
		checked := func(since time.Time) *updState {
			tb.Helper()
			var state *updState
			ran := func() bool {
				state = updStateOf(tb, on, "")
				return state.CheckedAt.After(since)
			}
			updPass(ctx, tb, on, 2*time.Minute, func() error {
				if !ran() && state.NextCheckAt.IsZero() {
					return errors.New("no minute is drawn")
				}
				return nil
			})
			if !state.CheckedAt.After(since) {
				updPass(ctx, tb, on, max(0, state.NextCheckAt.Sub(on.Now())), func() error {
					if !ran() {
						return fmt.Errorf("the check drawn for %s has not run", state.NextCheckAt)
					}
					return nil
				})
			}
			return state
		}
		state := checked(since)
		if state.Result != "refused: "+documents[0].update || made.Acted() != 1 {
			tb.Errorf("the daemon's check of a ur-release.json without end says %q, sent %d times", state.Result, made.Acted())
		}
		kit.Site.ClearFaults()
		if state = checked(state.CheckedAt); state.Result != "newer "+updRelease3 {
			tb.Errorf("the daemon's next check says %q", state.Result)
		}
		if err := on.SetClockOffset(0); err != nil {
			tb.Fatal(err)
		}
		// what ur read so far, before curl's requests, whose name is its own
		if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
			tb.Error(err)
		}

		// 3. install.sh on a computer without ur, from the same hosts
		before := releaseKitInstalled(t, fresh.FakeReleaseComputer)
		temporary := userOffFiles(tb, fresh, "/tmp", nil)
		script := []string{"/bin/sh", "-c", "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/install.sh | sh"}
		for _, test := range slices.Concat(documents, archives) {
			if test.install == "" {
				continue
			}
			what := fmt.Sprintf("install.sh with %s", test)
			made, execs := fault(test), len(fresh.Execs())
			words := fresh.Do(ctx, tb, 1, upd13Bounded(test.most, script...)...)
			tb.Logf("%s:\n%s", what, words)
			updSays(tb, what, words, "install.sh: refused: "+test.install+"\n", "install.sh: nothing was installed\n")
			userDocShowed(fresh, what, words, "install.sh: refused: "+test.install, "install.sh: nothing was installed")
			if acted := made.Acted(); acted != 1 {
				tb.Errorf("%s: it was sent %d times, want once", what, acted)
			}
			if ran := upd13Unpacked(fresh, execs, updRelease3); len(ran) != 0 {
				tb.Errorf("%s: %q ran", what, ran)
			}
			if changes := userOffChanges(before, releaseKitInstalled(t, fresh.FakeReleaseComputer)); len(changes) != 0 {
				tb.Errorf("%s changed the computer: %q", what, changes)
			}
			if left := userOffChanges(temporary, userOffFiles(tb, fresh, "/tmp", nil)); len(left) != 0 {
				tb.Errorf("%s left %q", what, left)
			}
			kit.Site.ClearFaults()
		}

		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease3)...)
		// honest hosts again: her check and update go on, and so does the fresh computer's install
		updSays(tb, "ur update --check", on.Do(ctx, tb, 2, "ur", "update", "--check"), "ur "+updRelease3+" is out (this is "+updRelease2+")")
		screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"})
		updSays(tb, "ur update", screen, "ur is "+updRelease3+" now.")
		userDocShowed(on, updScreen, screen, "ur is "+updRelease3+" now.")
		updRuns(ctx, tb, on, updRelease3)
		updKeeps(tb, on, updRelease2, updRelease3)
		fresh.Do(ctx, tb, 0, script...)
		updRuns(ctx, tb, fresh, updRelease3)
		updKeeps(tb, fresh, updRelease3)
		releaseKitDiscard(t, fresh.FakeReleaseComputer)

		// and the computer is still hers
		world.release = next
		updRestart(ctx, tb, on)
		updUnlock(ctx, tb, on)
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
	})
}
