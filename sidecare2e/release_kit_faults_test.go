//go:build sidecar_e2e && sidecar_pending && linux

package sidecare2e

import (
	"errors"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What goes wrong with an update of the real ur on the kit's computers (release_kit_test.go), and what a person answers
// it: the parts of UPD-1, UPD-2, UPD-4 to UPD-6, UPD-8 and UPD-13 that the faults of the kit's pieces are for.

// Runs ur update on a computer and holds that it refused with words and left what is installed as it was.
func releaseKitRefused(t *testing.T, on *computetest.FakeReleaseComputer, what string, words string) string {
	t.Helper()
	before := releaseKitInstalled(t, on)
	result, err := on.Ur(t.Context(), "update", "--yes")
	if err != nil || result.Exit != 1 || !strings.Contains(result.Stderr, words) {
		t.Fatalf("%s: got %+v and %v, want a refusal with %q", what, result, err, words)
	}
	t.Logf("%s: %s", what, strings.TrimSpace(result.Stderr))
	after := releaseKitInstalled(t, on)
	// the folder root's copies go through stays, empty
	delete(after, "/usr/local/lib/ur/.incoming")
	delete(before, "/usr/local/lib/ur/.incoming")
	if !maps.Equal(before, after) {
		t.Fatalf("%s: a refused update changed what is installed", what)
	}
	for name := range releaseKitCached(t, on) {
		t.Fatalf("%s: the refused update kept %s", what, name)
	}
	return result.Stdout + result.Stderr
}

// What ur update fetched and still keeps, the person's and root's copies.
func releaseKitCached(t *testing.T, on *computetest.FakeReleaseComputer) map[string]string {
	t.Helper()
	cached := map[string]string{}
	for _, folder := range []string{on.Home() + "/.cache", "/var/cache/ur", "/usr/local/lib/ur/.incoming"} {
		files, err := on.Files(folder)
		if err != nil {
			t.Fatal(err)
		}
		for name, file := range files {
			if strings.HasPrefix(path.Base(name), "ur-") || strings.HasPrefix(path.Base(name), "ur_") {
				cached[name] = file
			}
		}
	}
	return cached
}

// Types answers at a terminal where ur or install.sh runs, each after the words that ask for it, and holds how it ended.
func releaseKitAtTerminal(t *testing.T, on *computetest.FakeReleaseComputer, exit int, argv []string, answers ...[2]string) string {
	t.Helper()
	terminal, err := on.OpenTerminal(&computer.Command{Argv: argv, Env: on.UrEnviron()})
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	for _, answer := range answers {
		if err := terminal.Expect(t.Context(), answer[0]); err != nil {
			t.Fatalf("%q: %v", argv, err)
		}
		if err := terminal.Type(answer[1] + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	result, err := terminal.Wait(t.Context())
	if err != nil || result.Exit != exit {
		t.Fatalf("%q: got %+v and %v, want exit %d", argv, result, err, exit)
	}
	return result.Stdout
}

// The archive a script install of version fetches.
func releaseKitArchive(version string) string {
	return computetest.FakeReleaseArtifactName(version, computetest.FakeReleaseTarGz, "linux", runtime.GOARCH)
}

// An archive or a package changed between ur's first check and root's copy fails the second check, and nothing is
// unpacked or installed.
func TestE2eReleaseKitChecksRootsCopyAgain(t *testing.T) {
	kit := newReleaseKit(t, 49)
	first := kit.release(t, releaseKitFirst, nil)
	second := kit.release(t, releaseKitSecond, nil)
	for _, test := range []struct {
		method computetest.FakeInstallMethod
		words  string
	}{
		{method: computetest.FakeInstallByScript, words: "in root's folder does not match its signed sum, so something changed it after the first check"},
		{method: computetest.FakeInstallByApt, words: "does not match its signed sum (the copy in root's folder, so something changed it after the first check)"},
	} {
		method := test.method
		kit.promote(t, first)
		on := kit.computer(t, method, nil)
		if _, err := on.Install(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		kit.promote(t, second)
		steps := len(on.RootSteps())
		changed := []string{}
		var failed error
		on.OnExec(1, func(exec *computer.Exec) bool {
			return exec.Path == "/usr/bin/sudo" && slices.Contains(exec.Argv, "-P")
		}, func(exec *computer.Exec) computer.Action {
			cached := exec.Argv[len(exec.Argv)-2]
			data, err := on.ReadFile(cached)
			if err == nil {
				data[len(data)/2] ^= 1
				err = on.WriteFile(cached, data, 0o600)
			}
			changed, failed = append(changed, cached), err
			return computer.Action{}
		})
		releaseKitRefused(t, on, string(method), test.words)
		if len(changed) != 1 || failed != nil {
			t.Fatalf("%s: the archive was changed at %q: %v", method, changed, failed)
		}
		for _, step := range on.RootSteps()[steps:] {
			if strings.HasPrefix(step, "tar") || strings.HasPrefix(step, "apt-get") {
				t.Fatalf("%s: root ran %q on an archive that failed its check", method, step)
			}
		}
		// what refused it is that change alone
		releaseKitUr(t, on, 0, "update", "--yes")
		if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
			t.Fatalf("%s: got %q", method, words)
		}
	}
}

// A download that something of the person's puts a link in the place of, just before root copies it, shows nobody what
// the link names: root copies the link, sees that it is no plain file and stops, for ur update of a script install and of
// a package and for install.sh. The file keeps its mode and its words stay out of every folder a person can read.
func TestE2eReleaseKitCopiesNoFileALinkNames(t *testing.T) {
	kit := newReleaseKit(t, 156)
	first := kit.release(t, releaseKitFirst, nil)
	second := kit.release(t, releaseKitSecond, nil)
	const private = "/root/private.txt"
	const words = "only root reads this line\n"
	for _, test := range []struct {
		what   string
		method computetest.FakeInstallMethod
		// whether ur is there already and updates itself
		updates bool
		refusal string
	}{
		{"a script install's update", computetest.FakeInstallByScript, true, "in root's folder is not a plain file, so something changed it after the first check"},
		{"a package's update", computetest.FakeInstallByApt, true, "in root's folder is not a plain file, so something changed it after the first check"},
		{"install.sh", computetest.FakeInstallByScript, false, "install.sh: failed: " + releaseKitArchive(releaseKitSecond) + " changed during copy"},
	} {
		on := kit.computer(t, test.method, nil)
		if err := on.WriteFile(private, []byte(words), 0o600); err != nil {
			t.Fatal(err)
		}
		if test.updates {
			kit.promote(t, first)
			if _, err := on.Install(t.Context(), first); err != nil {
				t.Fatal(err)
			}
		}
		kit.promote(t, second)
		steps := len(on.RootSteps())
		// the copy's two paths, once the first is a link
		from, to, shown := "", "", 0
		var failed error
		on.OnExec(1, func(exec *computer.Exec) bool {
			if exec.Path != "/usr/bin/sudo" || len(exec.Argv) < 3 {
				return false
			}
			target := exec.Argv[len(exec.Argv)-1]
			return strings.HasPrefix(target, "/usr/local/lib/ur/.incoming/") && strings.HasPrefix(path.Base(exec.Argv[len(exec.Argv)-2]), "ur-") ||
				strings.HasPrefix(target, "/var/cache/ur/") && strings.HasPrefix(path.Base(exec.Argv[len(exec.Argv)-2]), "ur_")
		}, func(exec *computer.Exec) computer.Action {
			from, to = exec.Argv[len(exec.Argv)-2], exec.Argv[len(exec.Argv)-1]
			failed = errors.Join(os.Remove(on.Host(from)), on.Symlink(private, from))
			return computer.Action{}
		})
		// what is in root's copy whenever a program starts after it, before anything takes it away
		on.OnExec(0, func(*computer.Exec) bool { return true }, func(*computer.Exec) computer.Action {
			if to == "" {
				return computer.Action{}
			}
			if info, err := os.Lstat(on.Host(to)); err == nil && info.Mode().IsRegular() {
				if data, err := os.ReadFile(on.Host(to)); err != nil || string(data) == words {
					shown += 1
				}
			}
			return computer.Action{}
		})
		said := ""
		if test.updates {
			said = releaseKitRefused(t, on, test.what, test.refusal)
		} else {
			result, err := on.Install(t.Context(), second)
			if !errors.Is(err, computetest.ErrFakeReleaseInstall) || !strings.Contains(result.Stderr, test.refusal) {
				t.Fatalf("%s: got %+v and %v, want %q", test.what, result, err, test.refusal)
			}
			if said = result.Stdout + result.Stderr; on.Exists("/usr/local/bin/ur") || len(releaseKitCached(t, on)) != 0 {
				t.Fatalf("%s: a failed install left something: %q", test.what, releaseKitCached(t, on))
			}
		}
		if from == "" || failed != nil {
			t.Fatalf("%s: the download was linked at %q: %v", test.what, from, failed)
		}
		if shown != 0 || strings.Contains(said, strings.TrimSpace(words)) {
			t.Fatalf("%s: root's copy held the linked file's words at %d programs' starts, and it said:\n%s", test.what, shown, said)
		}
		data, err := on.ReadFile(private)
		info, statErr := os.Lstat(on.Host(private))
		if err := errors.Join(err, statErr); err != nil || string(data) != words || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: the linked file is %q, %v: %v", test.what, data, info, err)
		}
		for _, step := range on.RootSteps()[steps:] {
			if strings.HasPrefix(step, "tar") || strings.HasPrefix(step, "apt-get") || strings.HasPrefix(step, "chmod 0644") {
				t.Fatalf("%s: root ran %q on a link", test.what, step)
			}
		}
		on.ClearFaults()
		// what stopped it is that link alone
		if test.updates {
			releaseKitUr(t, on, 0, "update", "--yes")
		} else if _, err := on.Install(t.Context(), second); err != nil {
			t.Fatal(err)
		}
		if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
			t.Fatalf("%s: got %q", test.what, words)
		}
		releaseKitDiscard(t, on)
	}
}

// A release whose ur cannot start, or fails its self-test, goes back at once with its folder removed; a disk that fills
// during the unpack changes nothing in use; and a good one is taken, rolled back and offered again.
func TestE2eReleaseKitGoesBack(t *testing.T) {
	kit := newReleaseKit(t, 50)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	runs := func(version string) {
		t.Helper()
		if words := releaseKitUr(t, on, 0, "--version"); strings.TrimSpace(words) != "ur "+computetest.FakeReleaseBinaryVersion(version) {
			t.Fatalf("got %q, want ur %s", words, version)
		}
		if target, err := on.Readlink("/usr/local/bin/ur"); err != nil || target != "/usr/local/lib/ur/"+version+"/ur" {
			t.Fatalf("the link names %q: %v", target, err)
		}
	}
	for _, stub := range []*computetest.FakeReleaseStubArgs{{Version: releaseKitSecond, ExitsAtStart: true}, {Version: releaseKitSecond, FailsSelfTest: true}} {
		archive, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseTarGz, Version: releaseKitSecond, Goarch: runtime.GOARCH, Program: computetest.FakeReleaseStub(stub),
		})
		if err != nil {
			t.Fatal(err)
		}
		kit.promote(t, kit.release(t, releaseKitSecond, func(args *computetest.FakeReleaseArgs) { args.Files[releaseKitArchive(releaseKitSecond)] = archive }))
		steps := len(on.RootSteps())
		said := releaseKitRefused(t, on, "a bad release", "so ur went back to "+releaseKitFirst+" at once")
		if asked := map[bool]string{true: "/usr/local/bin/ur --version failed", false: "/usr/local/bin/ur update --self-test failed"}[stub.ExitsAtStart]; !strings.Contains(said, asked) {
			t.Fatalf("%+v: want %q", stub, asked)
		}
		// it was the one in use for a moment: the link moved there and back
		moves := 0
		for _, step := range on.RootSteps()[steps:] {
			if strings.HasPrefix(step, "mv") {
				moves += 1
			}
		}
		if moves != 2 {
			t.Fatalf("the link moved %d times, want there and back: %q", moves, on.RootSteps()[steps:])
		}
		runs(releaseKitFirst)
	}
	kit.promote(t, kit.release(t, releaseKitThird, nil))
	full, err := on.Refuse(&computer.Refusal{Path: "/usr/local/lib/ur/" + releaseKitThird + "/", Error: "ENOSPC"})
	if err != nil {
		t.Fatal(err)
	}
	if said := releaseKitRefused(t, on, "a full disk", "nothing in use changed"); full.Acted() == 0 || !strings.Contains(said, "No space left on device") {
		t.Fatalf("the disk filled %d times", full.Acted())
	}
	on.ClearFaults()
	runs(releaseKitFirst)
	releaseKitUr(t, on, 0, "update", "--yes")
	runs(releaseKitThird)
	if words := releaseKitUr(t, on, 0, "update", "--rollback", "--yes"); !strings.Contains(words, "ur is "+releaseKitFirst+" again.") {
		t.Fatalf("got %q for a rollback", words)
	}
	runs(releaseKitFirst)
	if !on.Exists("/usr/local/lib/ur/" + releaseKitThird + "/ur") {
		t.Fatal("a rollback removed the release it left")
	}
	releaseKitUr(t, on, 2, "update", "--check")
	if words := releaseKitUr(t, on, 0, "update", "--yes"); !strings.Contains(words, "/usr/local/lib/ur/"+releaseKitThird+", left by an update that did not finish or was rolled back, is removed") {
		t.Fatalf("got %q for the update after a rollback", words)
	}
	runs(releaseKitThird)
	if err := on.CheckRoot(on.RootSteps()...); err != nil {
		t.Fatal(err)
	}
}

// Every download of ur update and install.sh stops at its cap or its listed size, keeps nothing and says which file it
// was; a short or a cut one is refused too; and an honest site is read as before.
func TestE2eReleaseKitBoundsEveryDownload(t *testing.T) {
	kit := newReleaseKit(t, 51)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	second := kit.promote(t, kit.release(t, releaseKitSecond, nil))
	fresh := kit.computer(t, computetest.FakeInstallByScript, nil)
	archive := releaseKitArchive(releaseKitSecond)
	byteCount := int64(len(second.Files[archive]))
	const kept = "before it was verified, and ur stopped reading there"
	for _, test := range []struct {
		fault *computetest.FakeFileFault
		name  string
		// what ur update and install.sh say of it, empty for a file one does not read: install.sh reads the sums' SSH
		// signature alone, and ur the other two
		update  string
		install string
	}{
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: "ur-release.json", update: "ur-release.json passed its limit of 64 KiB " + kept, install: "ur-release.json exceeds its limit of 65536 bytes"},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: "SHA256SUMS", update: "SHA256SUMS passed its limit of 1 MiB " + kept, install: "SHA256SUMS exceeds its limit of 1048576 bytes"},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: "SHA256SUMS.sig", update: "SHA256SUMS.sig passed its limit of 16 KiB " + kept, install: ""},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: "SHA256SUMS.sigs", update: "SHA256SUMS.sigs passed its limit of 16 KiB " + kept, install: ""},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: "SHA256SUMS.sshsig", update: "", install: "SHA256SUMS.sshsig exceeds its limit of 16384 bytes"},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFilePadded, ByteCount: 4096}, name: archive, update: archive + " passed its listed size, ", install: archive + " exceeds its limit of "},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileEndless}, name: archive, update: archive + " passed its listed size, ", install: archive + " exceeds its limit of "},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileShort, At: byteCount - 1}, name: archive, update: archive + " does not match its signed sum", install: archive + " does not match ur " + releaseKitSecond + "'s signed SHA256SUMS"},
		{fault: &computetest.FakeFileFault{Kind: computetest.FakeFileCut, At: byteCount / 2}, name: archive, update: "cannot download " + archive, install: "cannot download " + archive},
	} {
		test.fault.Address = kit.Site.Address(test.name)
		fault, err := kit.Site.AddFault(test.fault)
		if err != nil {
			t.Fatal(err)
		}
		what := string(fault.Kind) + " " + test.name
		acted := 0
		if test.update != "" {
			steps := on.RootSteps()
			releaseKitRefused(t, on, what, test.update)
			acted += 1
			if fault.Acted() != acted || !slices.Equal(steps, on.RootSteps()) {
				t.Fatalf("%s: acted %d times, and sudo ran %q", what, fault.Acted(), on.RootSteps()[len(steps):])
			}
		}
		if test.install != "" {
			result, err := fresh.Install(t.Context(), second)
			if !errors.Is(err, computetest.ErrFakeReleaseInstall) || !strings.Contains(result.Stderr, "install.sh: refused: "+test.install) || !strings.Contains(result.Stderr, "install.sh: nothing was installed") {
				t.Fatalf("%s: install.sh: got %+v and %v, want %q", what, result, err, test.install)
			}
			t.Logf("%s: %s", what, strings.TrimSpace(result.Stderr))
			acted += 1
			if fault.Acted() != acted || fresh.Exists("/usr/local/lib/ur") || fresh.Exists("/usr/local/bin/ur") || len(fresh.RootSteps()) != 0 {
				t.Fatalf("%s: acted %d times, and install.sh changed the computer", what, fault.Acted())
			}
		}
		kit.Site.ClearFaults()
	}
	releaseKitUr(t, on, 0, "update", "--yes")
	if _, err := fresh.Install(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	for _, each := range []*computetest.FakeReleaseComputer{on, fresh} {
		if words := releaseKitUr(t, each, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
			t.Fatalf("got %q from an honest site", words)
		}
	}
}

// Where sudo asks a password, ur update asks the person at their terminal, once: No changes nothing, y and the password
// update; and with no terminal nothing goes on, --yes or not.
func TestE2eReleaseKitAsksAtATerminal(t *testing.T) {
	kit := newReleaseKit(t, 52)
	kit.promote(t, kit.release(t, releaseKitFirst, nil))
	const password = "correct horse"
	on := kit.computer(t, computetest.FakeInstallByScript, &computer.Args{Sudo: computer.SudoPassword, Password: password})
	asks := [2]string{"[sudo] password for dana: ", password}
	releaseKitAtTerminal(t, on, 0, []string{"/bin/sh", "-c", "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/install.sh | sh"}, asks)
	kit.promote(t, kit.release(t, releaseKitSecond, nil))
	forget := func() {
		t.Helper()
		if result, err := on.Run(t.Context(), &computer.Command{Argv: []string{"sudo", "-k"}}); err != nil || result.Exit != 0 {
			t.Fatalf("got %+v and %v", result, err)
		}
	}
	forget()
	before, steps := releaseKitInstalled(t, on), on.RootSteps()
	unchanged := func(what string) {
		t.Helper()
		if !maps.Equal(before, releaseKitInstalled(t, on)) || !slices.Equal(steps, on.RootSteps()) {
			t.Fatalf("%s: the computer changed: sudo ran %q", what, on.RootSteps()[len(steps):])
		}
	}
	releaseKitRefused(t, on, "--yes with no terminal", "ur update --yes goes on only where sudo -n needs no password, and here sudo asks for one")
	unchanged("--yes with no terminal")
	if words := releaseKitUr(t, on, 0, "update"); !strings.Contains(words, "No terminal to ask on, so nothing changed") {
		t.Fatalf("got %q with no terminal", words)
	}
	unchanged("no terminal")
	question := "Update ur " + releaseKitFirst + " to " + releaseKitSecond + "?"
	update := []string{on.UrPath(), "update"}
	if screen := releaseKitAtTerminal(t, on, 0, update, [2]string{question, "n"}); !strings.Contains(screen, "Nothing changed.") || strings.Contains(screen, asks[0]) {
		t.Fatalf("got this after No:\n%s", screen)
	}
	unchanged("No")
	screen := releaseKitAtTerminal(t, on, 0, update, [2]string{question, "y"}, asks)
	if strings.Count(screen, question) != 1 || strings.Count(screen, asks[0]) != 1 || strings.Contains(screen, password) {
		t.Fatalf("want one question, one password and neither shown again:\n%s", screen)
	}
	for _, words := range []string{"a script install", "signed by both release keys", "ur is " + releaseKitSecond + " now."} {
		if !strings.Contains(screen, words) {
			t.Fatalf("the preview or the end lacks %q:\n%s", words, screen)
		}
	}
	for _, step := range on.RootSteps()[len(steps):] {
		if !strings.Contains(screen, step) {
			t.Fatalf("sudo ran %q, which the preview did not name:\n%s", step, screen)
		}
	}
	if err := on.CheckRoot(on.RootSteps()...); err != nil {
		t.Fatal(err)
	}
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
		t.Fatalf("got %q", words)
	}
}

// A ur package of another vendor's owns /usr/bin/ur: ur update names it and leaves it alone. A build from source updates
// nothing.
func TestE2eReleaseKitLeavesOthersAlone(t *testing.T) {
	kit := newReleaseKit(t, 53)
	program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: releaseKitFirst, Pair: kit.pair(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	built, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{})
	if err != nil {
		t.Fatal(err)
	}
	forms := map[computetest.FakeInstallMethod]*computetest.FakeReleasePackageArgs{
		computetest.FakeInstallByApt:    {Form: computetest.FakeReleaseDeb, Vendor: "Example Packages", Program: program},
		computetest.FakeInstallByRpm:    {Form: computetest.FakeReleaseRpm, Vendor: "Example Packages", Program: program},
		computetest.FakeInstallByPacman: {Form: computetest.FakeReleasePacman, Vendor: "Example Packages", Program: program},
		computetest.FakeInstallByCopy:   {Form: computetest.FakeReleaseTarGz, Program: built},
	}
	first := kit.release(t, releaseKitFirst, func(args *computetest.FakeReleaseArgs) {
		for _, made := range forms {
			made.Version, made.Goarch = releaseKitFirst, runtime.GOARCH
			data, err := computetest.NewFakeReleasePackage(t.Context(), made)
			if err != nil {
				t.Fatal(err)
			}
			args.Files[computetest.FakeReleaseArtifactName(releaseKitFirst, made.Form, "linux", runtime.GOARCH)] = data
		}
	})
	second := kit.release(t, releaseKitSecond, nil)
	for _, method := range slices.Sorted(maps.Keys(forms)) {
		made := forms[method]
		kit.promote(t, first)
		on := kit.computer(t, method, nil)
		if _, err := on.Install(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		kit.promote(t, second)
		before, steps := releaseKitInstalled(t, on), on.RootSteps()
		requests := len(kit.Site.Requests())
		words := releaseKitUr(t, on, 0, "update", "--yes")
		if made.Vendor == "" {
			if words != "A development build doesn't update itself.\n" || len(kit.Site.RequestsSince(requests)) != 0 {
				t.Fatalf("a build from source: got %q and %d requests", words, len(kit.Site.RequestsSince(requests)))
			}
		} else if !strings.Contains(words, "A package of another vendor, ur (Example Packages") || !strings.Contains(words, "owns /usr/bin/ur: it is not URnetwork's, so ur update leaves it alone.") {
			t.Fatalf("%s: got %q", method, words)
		}
		if !maps.Equal(before, releaseKitInstalled(t, on)) || !slices.Equal(steps, on.RootSteps()) {
			t.Fatalf("%s: ur changed an install that is not its own", method)
		}
	}
}

// With HTTPS_PROXY set, a check and an update go through the proxy, whole, and still name no one.
func TestE2eReleaseKitGoesThroughAProxy(t *testing.T) {
	kit := newReleaseKit(t, 54)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	kit.promote(t, kit.release(t, releaseKitSecond, nil))
	proxy, err := kit.Site.Proxy("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	through := func(exit int, arguments ...string) []string {
		t.Helper()
		requests, connects := len(kit.Site.Requests()), len(kit.Site.Connects())
		result, err := on.Run(t.Context(), &computer.Command{Argv: append([]string{on.UrPath()}, arguments...), Env: on.UrEnviron("HTTPS_PROXY=" + proxy)})
		if err != nil || result.Exit != exit {
			t.Fatalf("ur %v: got %+v and %v, want exit %d", arguments, result, err, exit)
		}
		if err := kit.Site.CheckAnonymous(requests, "dana"); err != nil {
			t.Fatal(err)
		}
		asked := kit.Site.Connects()[connects:]
		for _, request := range kit.Site.RequestsSince(requests) {
			if !slices.Contains(asked, request.Host+":443") {
				t.Fatalf("ur %v read %s past the proxy, which was asked for %q", arguments, request.Address(), asked)
			}
		}
		return slices.Compact(slices.Sorted(slices.Values(asked)))
	}
	for exit, arguments := range map[int][]string{2: {"update", "--check"}, 0: {"update", "--dry-run"}} {
		if asked := through(exit, arguments...); !slices.Equal(asked, releaseKitHosts) {
			t.Fatalf("ur %v asked the proxy for %q, want %q", arguments, asked, releaseKitHosts)
		}
	}
	if asked := through(0, "update", "--yes"); !slices.Equal(asked, releaseKitHosts) {
		t.Fatalf("an update asked the proxy for %q, want %q", asked, releaseKitHosts)
	}
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
		t.Fatalf("got %q", words)
	}
}
