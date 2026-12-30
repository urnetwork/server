//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// UPD-7: ur takes a release that one key of each kind signed, today's or the spare that it was built with beside it, and
// none that another key signed (user_upd_computer_test.go).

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

// UPD-7. Dana's 2026.4.2 was built with pair 1, today's keys, and pair 2, their spares. Of a 2026.4.5 with a signature
// missing or broken, or by a key it was not built with, ur names the signature and changes nothing. It takes 2026.4.3,
// by the spare Ed25519 key and today's ML-DSA-87 key, which install.sh refuses, for it pins today's alone; and 2026.4.4, by
// both spares, which was built with pairs 2 and 3 and has left pair 1 behind.
func TestE2eUserUpd7(t *testing.T) {
	run := newUserVariantRun(t, "UPD-7", "default")
	closing := newCaseClose(t, "UPD-7", nil)
	kit := newReleaseKit(t, 127)
	first, second, third := kit.pair(t, 1), kit.pair(t, 2), kit.pair(t, 3)
	stub := func(version string) *computetest.FakeReleaseProgram {
		return computetest.FakeReleaseStub(&computetest.FakeReleaseStubArgs{Version: version})
	}
	// signs with one pair's Ed25519 key and another's ML-DSA-87 key
	signed := func(ed25519 *computetest.FakeReleasePair, mldsa *computetest.FakeReleasePair, broken computetest.FakeReleaseBreak) func(args *computetest.FakeReleaseArgs) {
		return func(args *computetest.FakeReleaseArgs) {
			// a copy keeps the signer that the pair's Ed25519 key has for SSH
			mixed := *ed25519
			mixed.MldsaKey = mldsa.MldsaKey
			args.Pair = &mixed
			args.Break = broken
		}
	}
	old := kit.promote(t, updMakeSpare(t, kit, first, second, updRelease2, nil, nil))
	type refusal struct {
		what    string
		release *computetest.FakeRelease
		words   string
	}
	refusals := []*refusal{}
	for _, each := range []struct {
		what           string
		ed25519, mldsa *computetest.FakeReleasePair
		broken         computetest.FakeReleaseBreak
		words          string
	}{
		{what: "today's Ed25519 key and a new ML-DSA-87 key", ed25519: first, mldsa: third, words: releaseKitUnsigned("good", "missing")},
		{what: "a new Ed25519 key and today's ML-DSA-87 key", ed25519: third, mldsa: first, words: releaseKitUnsigned("bad", "good")},
		{what: "a new Ed25519 key and the spare ML-DSA-87 key", ed25519: third, mldsa: second, words: releaseKitUnsigned("bad", "good")},
		{what: "two new keys", ed25519: third, mldsa: third, words: releaseKitUnsigned("bad", "missing")},
		{what: "the spare Ed25519 key alone", ed25519: second, mldsa: second, broken: computetest.FakeReleaseNoMldsaSignature, words: releaseKitUnsigned("good", "missing")},
		{what: "the spares, the Ed25519 signature over other sums", ed25519: second, mldsa: second, broken: computetest.FakeReleaseEd25519OverOtherBytes, words: releaseKitUnsigned("bad", "good")},
		{what: "the spares, the ML-DSA-87 signature over other sums", ed25519: second, mldsa: second, broken: computetest.FakeReleaseMldsaOverOtherBytes, words: releaseKitUnsigned("good", "bad")},
	} {
		refusals = append(refusals, &refusal{what: "a release by " + each.what, words: each.words,
			release: updMake(t, kit, third, updRelease5, stub(updRelease5), signed(each.ed25519, each.mldsa, each.broken))})
	}
	mixed := updMakeSpare(t, kit, first, second, updRelease3, nil, signed(second, first, ""))
	spares := updMakeSpare(t, kit, second, third, updRelease4, nil, nil)
	behind := updMake(t, kit, first, updRelease6, stub(updRelease6), nil)
	runUpd(t, run, closing, kit, old, DefaultUserVariantSettings(userVariantHosted), func(ctx context.Context, tb testing.TB, world *userDocWorld) {
		on := world.LayOut(tb, "debian", computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})
		updInstall(ctx, tb, on, computer.SudoFree)
		updJoinAhead(ctx, tb, world, on)
		// her daemon's own check would read the release between the case's, at a minute of its choosing
		on.Do(ctx, tb, 0, "ur", "update", "--daily=off")
		daemon, installed := updService(on, "", "pid"), userOffFiles(tb, on, "/usr/local", nil)
		asked := len(kit.Site.Requests())

		// no request since index names her or her computer
		anonymous := func(index int) {
			tb.Helper()
			if err := kit.Site.CheckAnonymous(index, "dana", on.Binding.SidecarId.String()); err != nil {
				tb.Error(err)
			}
		}

		// refused, by both of ur update's forms, before anything the release holds is fetched, run or kept
		refused := func(what string, release *computetest.FakeRelease, words string) {
			tb.Helper()
			kit.promote(t, release)
			requests, execs, floor := len(kit.Site.Requests()), len(on.Execs()), updStateOf(tb, on, "").Floor
			screen := on.At(ctx, tb, 1, []string{"ur", "update"})
			tb.Logf("%s:\n%s", what, screen)
			userDocShowed(on, what, screen, words)
			updSays(tb, what, screen, words)
			updSaysNot(tb, what, screen, userOffNoQuestion, "sudo ", " is out")
			updSays(tb, "the check: "+what, on.Do(ctx, tb, 1, "ur", "update", "--check"), words)
			read := kit.Site.RequestsSince(requests)
			if names, want := updAnswered(read), slices.Concat(updChecked, updChecked); !slices.Equal(names, want) {
				tb.Errorf("%s: ur update and its check read %q, want %q", what, names, want)
			}
			for _, request := range read {
				if !slices.Contains(updCheckAddresses(release), request.Address()) {
					tb.Errorf("%s: ur fetched %s", what, request.Address())
				}
			}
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

		// 3. every release that one key of each kind it was built with did not sign
		for i, test := range refusals {
			refused(test.what, test.release, test.words)
			if i == 0 {
				updSays(tb, "ur status with "+test.what, on.Do(ctx, tb, 0, "ur", "status"), test.words)
			}
		}
		if now := updService(on, "", "pid"); now != daemon {
			tb.Errorf("the daemon restarted: %s, then %s", daemon, now)
		}
		on.AwaitListed(ctx, tb, true)

		// taken, after one yes, and what the release holds is fetched once its sums are found signed
		taken := func(what string, release *computetest.FakeRelease, from string) {
			tb.Helper()
			kit.promote(t, release)
			if from == updRelease2 {
				updLosesFile(ctx, tb, world, on, 0, 1, updReads(release.Version)...)
			}
			requests, steps := len(kit.Site.Requests()), len(on.RootSteps())
			screen := on.At(ctx, tb, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(from, release.Version), Typed: "y"})
			tb.Logf("ur update to a release by %s:\n%s", what, screen)
			preview := updPreviewOf(tb, screen, from, release.Version)
			updSays(tb, "the preview", preview.Text, "signed by both release keys")
			updSays(tb, "the end", screen, "ur is "+release.Version+" now.")
			userDocShowed(on, updScreen+", by "+what, screen, "ur is "+release.Version+" now.")
			if ran := on.RootSteps()[steps:]; !slices.Equal(ran, preview.Steps) {
				tb.Errorf("sudo ran %q, and the preview named %q", ran, preview.Steps)
			}
			if read, want := updAnswered(kit.Site.RequestsSince(requests)), updReads(release.Version); !slices.Equal(read, want) {
				tb.Errorf("ur update read %q, want %q", read, want)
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
			world.release, daemon = release, updService(on, "", "pid")
			updUnlock(ctx, tb, on)
			installed = userOffFiles(tb, on, "/usr/local", nil)
		}

		// 1. the spare Ed25519 key and today's ML-DSA-87 key
		taken("the spare Ed25519 key and today's ML-DSA-87 key", mixed, updRelease2)

		// also: install.sh pins today's Ed25519 key alone
		fresh := world.LayOut(tb, "fresh debian", computetest.FakeInstallByScript, &computer.Args{})
		before, curled := releaseKitInstalled(t, fresh.FakeReleaseComputer), len(kit.Site.Requests())
		anonymous(asked)
		words := fresh.Do(ctx, tb, 1, "/bin/sh", "-c", "curl -fsSL "+computetest.FakeReleaseScriptUrl+"/install.sh | sh")
		updSays(tb, "install.sh", words, "install.sh: refused: ur "+updRelease3+"'s SHA256SUMS.sshsig does not verify against the pinned release key\n", "install.sh: nothing was installed\n")
		userDocShowed(fresh, "install.sh with the spare's release", words, "does not verify against the pinned release key")
		if changes := userOffChanges(before, releaseKitInstalled(t, fresh.FakeReleaseComputer)); len(changes) != 0 || len(fresh.RootSteps()) != 0 {
			tb.Errorf("install.sh changed %q, and sudo ran %q", changes, fresh.RootSteps())
		}
		// her own curl fetched the script, and in it the statement, the sums and the signature it refused, each by the way
		// GitHub sends it: it says its own name, and ur asked for nothing meanwhile
		read := kit.Site.RequestsSince(curled)
		addresses, want := []string{}, []string{computetest.FakeReleaseScriptUrl + "/install.sh", computetest.FakeReleaseLatestUrl}
		for _, name := range []string{"ur-release.json", "SHA256SUMS", "SHA256SUMS.sshsig"} {
			want = append(want, computetest.FakeReleaseArtifactUrl+"/v"+mixed.Version+"/"+name, computetest.FakeReleaseObjectUrl+"/v"+mixed.Version+"/"+name)
		}
		for _, request := range read {
			addresses = append(addresses, request.Address())
		}
		if !slices.Equal(addresses, want) {
			tb.Errorf("install.sh read %q, want %q", addresses, want)
		}
		if err := computetest.CheckFakeReleaseCurl(read, "dana"); err != nil {
			tb.Error(err)
		}
		releaseKitDiscard(t, fresh.FakeReleaseComputer)

		// 2. both spares
		taken("both spares", spares, updRelease3)

		// the new ur was built with pairs 2 and 3, and pair 1 signs nothing for it any more
		refused("a release of the pair left behind", behind, releaseKitUnsigned("bad", "missing"))
		updRuns(ctx, tb, on, updRelease4)

		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			tb.Error(err)
		}
		for _, request := range kit.Site.RequestsSince(asked) {
			if strings.Contains(request.Path, "/release-key.") {
				tb.Errorf("somebody read a published key: %s", request.Address())
			}
		}
		anonymous(curled + len(read))
		on.AwaitListed(ctx, tb, true)
		on.RequireLive(tb)
	})
}
