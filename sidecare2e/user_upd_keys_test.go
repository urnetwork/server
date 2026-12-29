//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-7: ur is built with today's two release keys and a spare of each kind, and takes a release that one of each kind
// signed, and no other (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// UPD-7. Dana's 0.4.2 takes 0.4.3, which the spare Ed25519 key and today's ML-DSA-87 key signed, and then 0.4.4, which
// both spares signed. 0.4.5 is signed by one of today's keys and a new key of the other kind, once each way: ur names the
// signature that is missing or bad and changes nothing. install.sh pins today's Ed25519 key alone, and refuses 0.4.3.
func TestE2eUserUpd7(t *testing.T) {
	run := newUserVariantRun(t, "UPD-7", "default")
	closing := newCaseClose(t, "UPD-7", nil)
	kit := newReleaseKit(t, 127)
	today, spare, other := kit.pair(t, 1), kit.pair(t, 2), kit.pair(t, 3)
	old := kit.promote(t, updMake(t, kit, today, updRelease2, nil, nil))
	taken := []*computetest.FakeRelease{updMake(t, kit, spare.Mixed(today), updRelease3, nil, nil), updMake(t, kit, spare, updRelease4, nil, nil)}
	stub := computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease5})
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		updJoinAhead(ctx, tb, world, on)
		// her daemon's own check would read the releases between the case's, at a minute of its choosing
		on.Do(ctx, tb, 0, "ur", "update", "--daily=off")
		fresh := world.LayOut(tb, "fresh debian", computetest.FakeInstallByScript, &computer.Args{})
		asked := len(kit.Site.Requests())

		// 1 and 2. each spare in the place of today's key of its kind
		from := updRelease2
		for i, release := range taken {
			daemon := updService(on, "", "pid")
			kit.promote(t, release)
			if i == 0 {
				updLosesFile(ctx, tb, world, on, 0, 1, updReads(release.Version)...)
			}
			steps := len(on.RootSteps())
			screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(from, release.Version), Typed: "y"})
			tb.Logf("ur update to %s:\n%s", release.Version, screen)
			preview := updPreviewOf(tb, screen, from, release.Version)
			updSays(tb, "the preview", preview.Text, "signed by both release keys")
			updSays(tb, "the end", screen, "ur is "+release.Version+" now.")
			userDocShowed(on, updScreen+" to "+release.Version, screen, "ur is "+release.Version+" now.")
			if ran := on.RootSteps()[steps:]; !slices.Equal(ran, preview.Steps) {
				tb.Errorf("sudo ran %q, and the preview named %q", ran, preview.Steps)
			}
			updRuns(ctx, tb, on, release.Version)
			updKeeps(tb, on, from, release.Version)
			// her daemon takes the new ur, and her computer is still hers
			updPass(ctx, tb, on, 2*time.Minute, func() error {
				if now := updService(on, "", "pid"); now == "" || now == daemon {
					return fmt.Errorf("the daemon is process %q", now)
				}
				return nil
			})
			world.release = release
			updUnlock(ctx, tb, on)
			from = release.Version
		}

		// 3. a key that ur was not built with, beside a good signature by one of today's: refused by both of ur update's
		// forms, before anything of the release is fetched, run or kept
		daemon, installed := updService(on, "", "pid"), userOffFiles(tb, on, "/usr/local", nil)
		for _, refused := range []struct {
			what  string
			by    *computetest.FakeReleasePair
			words string
		}{
			{what: "a new ML-DSA-87 key", by: today.Mixed(other), words: releaseKitUnsigned + "ed25519 good, ml-dsa-87 missing"},
			{what: "a new Ed25519 key", by: other.Mixed(today), words: releaseKitUnsigned + "ed25519 bad, ml-dsa-87 good"},
		} {
			kit.promote(t, updMake(t, kit, refused.by, updRelease5, stub, nil))
			requests, execs, floor := len(kit.Site.Requests()), len(on.Execs()), updStateOf(tb, on, "").Floor
			screen := on.At(ctx, tb, 1, []string{"ur", "update"})
			tb.Logf("%s:\n%s", refused.what, screen)
			userDocShowed(on, refused.what, screen, refused.words)
			updSays(tb, refused.what, screen, refused.words)
			updSaysNot(tb, refused.what, screen, userOffNoQuestion, "sudo ", " is out")
			updSays(tb, "the check: "+refused.what, on.Do(ctx, tb, 1, "ur", "update", "--check"), refused.words)
			updSays(tb, "ur status after "+refused.what, on.Do(ctx, tb, 0, "ur", "status"), refused.words)
			for _, name := range kit.Site.FilesRead(requests) {
				if !slices.Contains(updReads(updRelease5)[:4], name) {
					tb.Errorf("%s: ur fetched %s", refused.what, name)
				}
			}
			if state := updStateOf(tb, on, ""); state.Floor != floor || floor != updRelease4 {
				tb.Errorf("%s: the floor moved from %q to %q", refused.what, floor, state.Floor)
			}
			if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
				tb.Errorf("%s: it ran %q", refused.what, ran)
			}
			if changes := userOffChanges(installed, userOffFiles(tb, on, "/usr/local", nil)); len(changes) != 0 {
				tb.Errorf("%s: it changed %q", refused.what, changes)
			}
			for name := range releaseKitCached(t, on.FakeReleaseComputer) {
				tb.Errorf("%s: it kept %s", refused.what, name)
			}
		}
		if now := updService(on, "", "pid"); now != daemon {
			tb.Errorf("the daemon restarted: %s, then %s", daemon, now)
		}
		updRuns(ctx, tb, on, updRelease4)
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		// what ur read, before curl's requests, whose name is its own
		if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
			tb.Error(err)
		}

		// also: install.sh, whose one pinned key is not the spare
		kit.promote(t, taken[0])
		before := releaseKitInstalled(t, fresh.FakeReleaseComputer)
		words := fresh.Do(ctx, tb, 1, "/bin/sh", "-c", "curl -fsSL "+computetest.FakeReleaseScriptUrl+"/install.sh | sh")
		updSays(tb, "install.sh with the spare's release", words, "install.sh: refused: ur "+updRelease3+"'s SHA256SUMS.sshsig does not verify against the pinned release key\n", "install.sh: nothing was installed\n")
		userDocShowed(fresh, "install.sh with the spare's release", words, "does not verify against the pinned release key")
		if changes := userOffChanges(before, releaseKitInstalled(t, fresh.FakeReleaseComputer)); len(changes) != 0 || len(fresh.RootSteps()) != 0 {
			tb.Errorf("install.sh changed %q, and sudo ran %q", changes, fresh.RootSteps())
		}
		for _, request := range kit.Site.RequestsSince(asked) {
			if strings.Contains(request.Path, "/release-key.") {
				tb.Errorf("somebody read a published key: %s", request.Address())
			}
		}
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
	})
}
