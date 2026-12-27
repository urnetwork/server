//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-7: ur reaches a newer pair of release keys by the key statements alone, each signed by both keys of the pair before
// it and by both of its own, and by nothing else (user_upd_computer_test.go).

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What ur says of sums whose keys no statement leads to.
const upd7Unreached = "signed by release keys this ur can't reach from its own"

// How ur names the one signature of key statement 3 that is broken.
var upd7Broken = map[computetest.FakeKeyStatementSignature]string{
	computetest.FakeKeyStatementPreviousRsa:   "pair 2's signatures over it: RSA-4096: release signature refused: the signature does not verify; ML-DSA-87: good",
	computetest.FakeKeyStatementPreviousMldsa: "pair 2's signatures over it: RSA-4096: good; ML-DSA-87: the ML-DSA-87 signature does not verify",
	computetest.FakeKeyStatementRsa:           "its own pair's signatures over it: RSA-4096: release signature refused: the signature does not verify; ML-DSA-87: good",
	computetest.FakeKeyStatementMldsa:         "its own pair's signatures over it: RSA-4096: good; ML-DSA-87: the ML-DSA-87 signature does not verify",
}

// UPD-7. 0.4.5 is signed by pair 3, and Dana's 0.4.2 was built with pair 1. Without statement 2, or with any signature of
// statement 3 broken, ur names what fails and changes nothing; with both statements whole it reads them in order and
// updates, and the new ur has left pair 1 behind.
func TestE2eUserUpd7(t *testing.T) {
	run := newUserVariantRun(t, "UPD-7", "default")
	closing := newCaseClose(t, "UPD-7", nil)
	kit := newReleaseKit(t, 127)
	first, second, third := kit.pair(t, 1), kit.pair(t, 2), kit.pair(t, 3)
	const updRelease6 = "0.4.6-1"
	old := kit.promote(t, updMake(t, kit, first, updRelease2, nil, nil))
	next := updMake(t, kit, third, updRelease5, nil, nil)
	behind := updMake(t, kit, first, updRelease6, computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: updRelease6}), nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		updJoin(ctx, tb, world, on)
		// her daemon's own check would read the statements between the case's, at a minute of its choosing
		on.Do(ctx, tb, 0, "ur", "update", "--daily=off")
		daemon, installed := updService(on, "", "pid"), userOffFiles(tb, on, "/usr/local", nil)
		asked := len(kit.Site.Requests())
		kit.promote(t, next)

		// refused, by both of ur update's forms, before anything of the release is fetched, run or kept, and with no
		// statement past the broken or missing one read
		refused := func(what string, words []string, statements ...string) {
			tb.Helper()
			requests, execs, floor := len(kit.Site.Requests()), len(on.Execs()), updStateOf(tb, on, "").Floor
			screen := on.At(ctx, tb, 1, []string{"ur", "update"})
			tb.Logf("%s:\n%s", what, screen)
			userDocShowed(on, what, screen, words...)
			updSays(tb, what, screen, words...)
			updSaysNot(tb, what, screen, userOffNoQuestion, "sudo ", " is out")
			read := []string{}
			for _, request := range kit.Site.RequestsSince(requests) {
				if strings.HasPrefix(request.Address(), computetest.FakeReleaseStatementUrl+"/keys/") {
					read = append(read, fmt.Sprintf("%s %d", path.Base(request.Path), request.Status))
				} else if !strings.HasPrefix(request.Address(), computetest.FakeReleaseStatementUrl+"/") {
					tb.Errorf("%s: ur fetched %s", what, request.Address())
				}
			}
			if !slices.Equal(read, statements) {
				tb.Errorf("%s: ur read the key statements %q, want %q", what, read, statements)
			}
			updSays(tb, "the check: "+what, on.Do(ctx, tb, 1, "ur", "update", "--check"), words...)
			if state := updStateOf(tb, on, ""); state.Floor != floor {
				tb.Errorf("%s: the floor moved from %q to %q", what, floor, state.Floor)
			}
			if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
				tb.Errorf("%s: it ran %q", what, ran)
			}
			if changes := userOffChanges(installed, userOffFiles(tb, on, "/usr/local", nil)); len(changes) != 0 {
				tb.Errorf("%s: it changed %q", what, changes)
			}
			for name := range releaseKitCached(t, on.FakeReleaseComputer) {
				tb.Errorf("%s: it kept %s", what, name)
			}
		}
		announce := func(number int) {
			tb.Helper()
			if err := kit.Site.Announce(kit.Seed, number); err != nil {
				tb.Fatal(err)
			}
		}
		one, two := fmt.Sprintf("release-keys-2.json %d", http.StatusOK), fmt.Sprintf("release-keys-3.json %d", http.StatusOK)

		// 3. statement 2 is withheld, and 3 alone carries nothing
		announce(3)
		refused("statement 2 withheld", []string{"refused: ur " + updRelease5 + "'s SHA256SUMS is not signed by both release keys of pair 1", upd7Unreached},
			fmt.Sprintf("release-keys-2.json %d", http.StatusNotFound))
		updSays(tb, "ur status without statement 2", on.Do(ctx, tb, 0, "ur", "status"), upd7Unreached)

		// 2. one signature of statement 3 is broken, each in turn
		announce(2)
		for _, broken := range computetest.FakeKeyStatementSignatures() {
			statement, err := computetest.NewFakeKeyStatement(&computetest.FakeKeyStatementArgs{Pair: third, Previous: second, Broken: broken})
			if err != nil {
				tb.Fatal(err)
			}
			if err := kit.Site.PutKeyStatement(3, statement); err != nil {
				tb.Fatal(err)
			}
			refused("statement 3 with its "+string(broken)+" signature broken", []string{"refused: the key statement release-keys-3.json: " + upd7Broken[broken]}, one, two)
		}
		if now := updService(on, "", "pid"); now != daemon {
			tb.Errorf("the daemon restarted: %s, then %s", daemon, now)
		}
		on.AwaitListed(ctx, tb, true)

		// 1. both statements whole: 2, then 3, then the sums under pair 3
		announce(3)
		updLosesFile(ctx, tb, world, on, 0, 1, updReads(updRelease5)...)
		requests, steps := len(kit.Site.Requests()), len(on.RootSteps())
		screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease5), Typed: "y"})
		tb.Logf("ur update with both statements:\n%s", screen)
		preview := updPreviewOf(tb, screen, updRelease2, updRelease5)
		updSays(tb, "the preview", preview.Text, "signed by both release keys")
		updSays(tb, "the end", screen, "ur is "+updRelease5+" now.")
		userDocShowed(on, updScreen, screen, "ur is "+updRelease5+" now.")
		if ran := on.RootSteps()[steps:]; !slices.Equal(ran, preview.Steps) {
			tb.Errorf("sudo ran %q, and the preview named %q", ran, preview.Steps)
		}
		read := []string{}
		for _, request := range kit.Site.RequestsSince(requests) {
			name := path.Base(request.Path)
			if strings.HasPrefix(name, "release-keys-") {
				read = append(read, fmt.Sprintf("%s %d", name, request.Status))
			}
			// what the release holds is fetched once its keys are reached
			if name == releaseKitArchive(updRelease5) && len(read) != 3 {
				tb.Errorf("ur fetched %s after the key statements %q alone", name, read)
			}
		}
		if want := []string{one, two, fmt.Sprintf("release-keys-4.json %d", http.StatusNotFound)}; !slices.Equal(read, want) {
			tb.Errorf("ur read the key statements %q, want %q", read, want)
		}
		updRuns(ctx, tb, on, updRelease5)
		updKeeps(tb, on, updRelease2, updRelease5)

		// her daemon takes the new ur, and her computer is still hers
		updPass(ctx, tb, on, 2*time.Minute, func() error {
			if now := updService(on, "", "pid"); now == "" || now == daemon {
				return fmt.Errorf("the daemon is process %q", now)
			}
			return nil
		})
		world.release = next
		updUnlock(ctx, tb, on)

		// also: 0.4.5 was built with pair 3, and pair 1 signs nothing for it any more, its statements still there
		installed = userOffFiles(tb, on, "/usr/local", nil)
		kit.promote(t, behind)
		refused("the first pair's sums", []string{"refused: ur " + updRelease6 + "'s SHA256SUMS is not signed by both release keys of pair 3", upd7Unreached},
			fmt.Sprintf("release-keys-4.json %d", http.StatusNotFound))
		updRuns(ctx, tb, on, updRelease5)

		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		for _, request := range kit.Site.RequestsSince(asked) {
			if strings.Contains(request.Path, "/release-key.") {
				tb.Errorf("ur read a published key: %s", request.Address())
			}
		}
		if err := kit.Site.CheckAnonymous(asked, "dana", on.Binding.SidecarId.String()); err != nil {
			tb.Error(err)
		}
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
	})
}
