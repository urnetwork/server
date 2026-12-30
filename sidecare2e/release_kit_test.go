//go:build sidecar_e2e && sidecar_pending && linux

// The real ur, install.sh and uninstall.sh on the release kit's computers: every way people install and update them,
// and the releases they have to refuse. What goes wrong with the downloads and at the terminal is in
// release_kit_faults_test.go.

package sidecare2e

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The test release, GitHub's and ur.io's stand-ins, and ur on computers of its own (INTEGRATION.md §10.8 item 16), for
// the tests of installing and updating ur: UPD-1 to UPD-13, INST-14 to INST-27, IMP-4. The real ur, install.sh and
// package managers run; the kit's computers keep them off the worker's own files.

// Three releases in order, by their file names' spelling.
const (
	releaseKitFirst  = "2026.12.1-100000001"
	releaseKitSecond = "2026.12.8-100000002"
	releaseKitThird  = "2026.12.15-100000003"
)

// The hosts ur update asks, as a proxy hears of them: GitHub, and the one it keeps a release's files on.
var releaseKitHosts = []string{"github.com:443", "release-assets.example:443"}

// The hosts a release is read from, and the real ur to put in one.
type releaseKit struct {
	Site *computetest.FakeReleaseSite
	// The loopback address the site answers on, its own for each kit.
	Address string
	Ur      *computetest.FakeReleaseUr
	Seed    string

	// The artifacts made so far, by name and pair: a release broken one way holds the ones the whole one does.
	artifacts map[string][]byte
}

// Starts the hosts at an address of the worker's, 127.0.0.<host>, with install.sh pinning the first test pair. A run that
// was not given the release's ur and scripts is not a pass.
func newReleaseKit(t *testing.T, host int) *releaseKit {
	t.Helper()
	ur, err := computetest.FindFakeReleaseUr()
	if errors.Is(err, computetest.ErrFakeReleaseUrAbsent) {
		t.Skipf("not run: %v (build the kit with sidecar's sidecartest/cmd/releaseur and give its folder to the run)", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	kit := &releaseKit{Address: fmt.Sprintf("127.0.0.%d", host), Ur: ur, Seed: t.Name(), artifacts: map[string][]byte{}}
	if kit.Site, err = computetest.NewFakeReleaseSite(&computetest.FakeFileSiteArgs{Seed: kit.Seed, Clock: sidecar.RealClock{}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := kit.Site.Err(); err != nil {
			t.Errorf("the release's hosts: %v", err)
		}
		kit.Site.Close()
	})
	if _, err := kit.Site.Listen(net.JoinHostPort(kit.Address, "443")); err != nil {
		t.Fatal(err)
	}
	script, err := ur.Script("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := computetest.FakeInstallScript(script, kit.pair(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := kit.Site.PutScript("install.sh", pinned); err != nil {
		t.Fatal(err)
	}
	return kit
}

// A pair of release keys, the same for a number on every run of a seed.
func (self *releaseKit) pair(t *testing.T, number int) *computetest.FakeReleasePair {
	t.Helper()
	pair, err := computetest.NewFakeReleasePair(self.Seed, number)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// A release of the real ur for this machine in every form Linux takes, signed by the first pair an hour ago. change may
// alter what it is made from.
func (self *releaseKit) release(t *testing.T, version string, change func(args *computetest.FakeReleaseArgs)) *computetest.FakeRelease {
	t.Helper()
	return self.releaseBy(t, self.pair(t, 1), nil, version, change)
}

// Runs the making of a release, which stands for what the release's own machine makes: a user case keeps it off its clock.
var releaseKitMake = func(work func()) { work() }

// The same, signed by pair and holding a ur built with it and with spare, nil for a build that pins no other.
func (self *releaseKit) releaseBy(t *testing.T, pair *computetest.FakeReleasePair, spare *computetest.FakeReleasePair, version string, change func(args *computetest.FakeReleaseArgs)) *computetest.FakeRelease {
	t.Helper()
	var release *computetest.FakeRelease
	releaseKitMake(func() { release = self.make(t, pair, spare, version, change) })
	return release
}

func (self *releaseKit) make(t *testing.T, pair *computetest.FakeReleasePair, spare *computetest.FakeReleasePair, version string, change func(args *computetest.FakeReleaseArgs)) *computetest.FakeRelease {
	t.Helper()
	args := &computetest.FakeReleaseArgs{Version: version, Pair: pair, Signed: time.Now().Add(-time.Hour).UTC().Truncate(time.Second), Files: map[string][]byte{}}
	// which a promotion publishes, as it does no install.sh
	script, err := self.Ur.Script("uninstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	args.Files["uninstall.sh"] = script
	var program *computetest.FakeReleaseProgram
	for _, artifact := range []struct {
		goos string
		form computetest.FakeReleaseForm
	}{
		{goos: "linux", form: computetest.FakeReleaseTarGz}, {goos: "linux", form: computetest.FakeReleaseDeb}, {goos: "linux", form: computetest.FakeReleaseRpm}, {goos: "linux", form: computetest.FakeReleasePacman},
		// the bundle install.sh puts on a Mac, with this machine's ur in it
		{goos: "darwin", form: computetest.FakeReleaseTarGz},
	} {
		goarch := runtime.GOARCH
		if artifact.goos == "darwin" {
			// what install.sh asks for there
			goarch = computer.MacosGoarch
		}
		name := computetest.FakeReleaseArtifactName(version, artifact.form, artifact.goos, goarch)
		key := fmt.Sprintf("%s %s", name, releaseKitPins(pair, spare))
		if self.artifacts[key] == nil {
			if program == nil {
				if program, err = self.Ur.Program(&computetest.FakeReleaseUrArgs{Version: version, Pair: pair, Spare: spare}); err != nil {
					t.Fatal(err)
				}
			}
			if self.artifacts[key], err = computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{Form: artifact.form, Version: version, Goos: artifact.goos, Goarch: goarch, Program: program}); err != nil {
				t.Fatal(err)
			}
		}
		args.Files[name] = self.artifacts[key]
	}
	if change != nil {
		change(args)
	}
	release, err := computetest.NewFakeRelease(args)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// The numbers of the pairs a ur is built with.
func releaseKitPins(pair *computetest.FakeReleasePair, spare *computetest.FakeReleasePair) string {
	if spare == nil {
		return strconv.Itoa(pair.Number)
	}
	return fmt.Sprintf("%d and %d", pair.Number, spare.Number)
}

// Makes release the one that GitHub's stand-in names as the latest.
func (self *releaseKit) promote(t *testing.T, release *computetest.FakeRelease) *computetest.FakeRelease {
	t.Helper()
	if err := self.Site.Promote(release); err != nil {
		t.Fatal(err)
	}
	return release
}

// A computer that reaches the kit's hosts, with no ur yet. A nil computer.Args takes the method's own.
func (self *releaseKit) computer(t *testing.T, method computetest.FakeInstallMethod, args *computer.Args) *computetest.FakeReleaseComputer {
	t.Helper()
	if args == nil {
		args = &computer.Args{}
	}
	args.Directory = t.TempDir()
	on, err := computetest.NewFakeReleaseComputer(&computetest.FakeReleaseComputerArgs{Site: self.Site, Address: self.Address, Method: method, Computer: args})
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	t.Cleanup(func() {
		if err := on.Close(); err != nil {
			t.Errorf("%s: %v", method, err)
		}
	})
	return on
}

// Under chaos, cuts the connection of a person's first install in the middle of one of the files the release's signature
// covers, the one the run's seed picks. The installer must say what it could not read and leave the computer as it was,
// so that the case's own install, the person's next try, finds nothing of this one.
func (self *releaseKit) cutInstall(t *testing.T, run *userVariantRun, on *computetest.FakeReleaseComputer, release *computetest.FakeRelease) {
	t.Helper()
	if !run.Chaos {
		return
	}
	name := []string{"ur-release.json", "SHA256SUMS", "SHA256SUMS.sshsig"}[run.Seed%3]
	cut, err := self.Site.AddFault(&computetest.FakeFileFault{Kind: computetest.FakeFileCut, Address: self.Site.Address(name), At: 9, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	before := releaseKitInstalled(t, on)
	result, err := on.Install(t.Context(), release)
	if !errors.Is(err, computetest.ErrFakeReleaseInstall) || result == nil || cut.Acted() != 1 ||
		!strings.Contains(result.Stderr, "cannot download") || !strings.Contains(result.Stderr, "nothing was installed") {
		t.Fatalf("an install whose %s was cut %d times answers %v\n%+v", name, cut.Acted(), err, result)
	}
	if after := releaseKitInstalled(t, on); !maps.Equal(before, after) {
		t.Fatalf("an install whose %s was cut changed the computer: %v, before it %v", name, after, before)
	}
	run.AddFaults(cut.Acted())
}

// Ends a computer before its test does and removes its files: each holds an ur or two of 138 MB, and the worker's disk
// has 3 GB.
func releaseKitDiscard(t *testing.T, on *computetest.FakeReleaseComputer) {
	t.Helper()
	if err := errors.Join(on.Close(), os.RemoveAll(on.Host("/"))); err != nil {
		t.Fatalf("%s: %v", on.Method, err)
	}
}

// Runs ur on a computer and holds how it ended.
func releaseKitUr(t *testing.T, on *computetest.FakeReleaseComputer, exit int, arguments ...string) string {
	t.Helper()
	result, err := on.Ur(t.Context(), arguments...)
	if err != nil {
		t.Fatalf("%s: ur %v: %v\n%s\n%s", on.Method, arguments, err, result.Stdout, result.Stderr)
	}
	if result.Exit != exit {
		t.Fatalf("%s: ur %v: exit %d, want %d\n%s\n%s", on.Method, arguments, result.Exit, exit, result.Stdout, result.Stderr)
	}
	return result.Stdout + result.Stderr
}

// The files of a release that the key origin serves, which mmm's promoted.py copies there: the page's frame with its Worker
// and programs, and the page that a sign-in to a person's own cloud comes back to.
var releaseKitPageFiles = []string{"index.html", "loader.js", "worker.js", "sidecar.wasm", "sidecar-store.wasm", "sidecar-proof.wasm",
	"sidecar-tuning.wasm", "sidecar-cloud.wasm", "cloud-return.html", "cloud-return.js"}

// What is installed on a computer, each path with what it holds.
func releaseKitInstalled(t *testing.T, on *computetest.FakeReleaseComputer) map[string]string {
	t.Helper()
	installed, err := on.Installed()
	if err != nil {
		t.Fatal(err)
	}
	return installed
}

// The ways ur update installs a release itself; the others it names and leaves alone.
var releaseKitUpdates = []computetest.FakeInstallMethod{
	computetest.FakeInstallByScript, computetest.FakeInstallByApt, computetest.FakeInstallByDpkg, computetest.FakeInstallByDnf, computetest.FakeInstallByRpm, computetest.FakeInstallByPacman,
}

// The real ur, installed by the real install.sh and package managers in every way people get it, says a newer release is
// out and takes it: by the link or the manager where it may, and not at all where another updater owns it.
func TestE2eReleaseKitInstallsAndUpdatesByEveryMethod(t *testing.T) {
	kit := newReleaseKit(t, 41)
	// a few computers at a time, each with its own ur: all of them and a second release do not fit the worker's disk
	for methods := range slices.Chunk(computetest.FakeInstallMethods(), 4) {
		releaseKitInstallsAndUpdates(t, kit, methods)
	}
}

// The computers of methods, from their first install to the newer release.
func releaseKitInstallsAndUpdates(t *testing.T, kit *releaseKit, methods []computetest.FakeInstallMethod) {
	t.Helper()
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	computers := map[computetest.FakeInstallMethod]*computetest.FakeReleaseComputer{}
	for _, method := range methods {
		on := kit.computer(t, method, nil)
		computers[method] = on
		if result, err := on.Install(t.Context(), first); err != nil {
			t.Fatalf("%s: %v\n%+v", method, err, result)
		}
		if words := releaseKitUr(t, on, 0, "--version"); strings.TrimSpace(words) != "ur "+computetest.FakeReleaseBinaryVersion(releaseKitFirst) {
			t.Fatalf("%s: got %q", method, words)
		}
		if words := releaseKitUr(t, on, 0, "update", "--check"); !strings.Contains(words, releaseKitFirst) {
			t.Fatalf("%s: got %q for the newest release", method, words)
		}
	}
	kit.promote(t, kit.release(t, releaseKitSecond, nil))
	for _, method := range slices.Sorted(maps.Keys(computers)) {
		on := computers[method]
		before := releaseKitInstalled(t, on)
		steps := len(on.RootSteps())
		if words := releaseKitUr(t, on, 2, "update", "--check"); !strings.Contains(words, releaseKitSecond) {
			t.Fatalf("%s: got %q with a newer release out", method, words)
		}
		if after := releaseKitInstalled(t, on); !maps.Equal(before, after) {
			t.Fatalf("%s: a check changed what is installed", method)
		}
		result, err := on.Ur(t.Context(), "update", "--yes")
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		t.Logf("%s: ur update --yes: exit %d\n%s%s\nas root: %q", method, result.Exit, result.Stdout, result.Stderr, on.RootSteps()[steps:])
		version := releaseKitFirst
		if slices.Contains(releaseKitUpdates, method) {
			version = releaseKitSecond
			if result.Exit != 0 || len(on.RootSteps()) == steps {
				t.Fatalf("%s: the update did not run", method)
			}
			for index, step := range on.RootSteps()[steps:] {
				// true asks whether sudo needs a password
				if !(index == 0 && step == "true") && !strings.Contains(result.Stdout, step) {
					t.Fatalf("%s: sudo ran %q, which the preview did not name", method, step)
				}
			}
		} else if after := releaseKitInstalled(t, on); !maps.Equal(before, after) || len(on.RootSteps()) != steps {
			t.Fatalf("%s: ur changed an install it does not own", method)
		}
		if words := releaseKitUr(t, on, 0, "--version"); strings.TrimSpace(words) != "ur "+computetest.FakeReleaseBinaryVersion(version) {
			t.Fatalf("%s: got %q after the update, want %s", method, words, version)
		}
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		releaseKitDiscard(t, on)
	}
	// curl fetched the first releases, with its own name; ur names itself and nothing else
	index := 0
	for i, request := range kit.Site.Requests() {
		if strings.HasPrefix(request.Header.Get("User-Agent"), "curl/") {
			index = i + 1
		}
	}
	if err := kit.Site.CheckAnonymous(index, "dana"); err != nil {
		t.Fatal(err)
	}
}

// What ur says of sums that both of a pair it pins have not signed, with what became of each signature.
func releaseKitUnsigned(ed25519 string, mldsa string) string {
	return "refused: SHA256SUMS is not signed by both release keys: both signatures are demanded: ed25519 " + ed25519 + ", ml-dsa-87 " + mldsa
}

// The words the real ur names each broken release's failed check with. The break of install.sh's own signature is not one:
// ur never reads it.
var releaseKitRefusals = map[computetest.FakeReleaseBreak]string{
	computetest.FakeReleaseNoSig:                 "refused: the release has no SHA256SUMS.sig; its sums and both signature files are required",
	computetest.FakeReleaseNoSigs:                "refused: the release has no SHA256SUMS.sigs; its sums and both signature files are required",
	computetest.FakeReleaseNoMldsaSignature:      releaseKitUnsigned("good", "missing"),
	computetest.FakeReleaseOtherEd25519Key:       releaseKitUnsigned("bad", "good"),
	computetest.FakeReleaseOtherMldsaKey:         releaseKitUnsigned("good", "missing"),
	computetest.FakeReleaseOtherMldsaContext:     releaseKitUnsigned("good", "bad"),
	computetest.FakeReleaseEd25519OverOtherBytes: releaseKitUnsigned("bad", "good"),
	computetest.FakeReleaseMldsaOverOtherBytes:   releaseKitUnsigned("good", "bad"),
	computetest.FakeReleaseOtherStatement:        "refused: ur-release.json is not the one the release's signed SHA256SUMS lists",
	computetest.FakeReleaseUnlistedStatement:     "refused: ur-release.json is not the one the release's signed SHA256SUMS lists",
	computetest.FakeReleaseOtherArtifacts:        "refused: ur-" + releaseKitSecond + "-linux-" + runtime.GOARCH + ".tar.gz does not match its signed sum",
}

// A release broken in any one way is refused by the real ur before anything runs as root, naming the check that failed,
// and nothing changes. An attacker's key on ur.io's page beside their own release changes nothing: ur never reads it.
// install.sh, whose signature ur leaves alone, refuses the release that breaks that one.
func TestE2eReleaseKitRefusesABrokenRelease(t *testing.T) {
	kit := newReleaseKit(t, 42)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	before := releaseKitInstalled(t, on)
	steps := on.RootSteps()
	refused := func(what string, words string) {
		t.Helper()
		result, err := on.Ur(t.Context(), "update", "--yes")
		if err != nil || result.Exit != 1 || words == "" || !strings.Contains(result.Stderr, words) {
			t.Fatalf("%s: got %+v and %v, want a refusal with %q", what, result, err, words)
		}
		t.Logf("%s: %s", what, strings.TrimSpace(result.Stderr))
		if !maps.Equal(before, releaseKitInstalled(t, on)) || !slices.Equal(steps, on.RootSteps()) {
			t.Fatalf("%s: a refused release changed the computer", what)
		}
	}
	for _, fault := range computetest.FakeReleaseBreaks() {
		broken := kit.promote(t, kit.release(t, releaseKitSecond, func(args *computetest.FakeReleaseArgs) { args.Break = fault }))
		if fault != computetest.FakeReleaseOtherInstallNamespace {
			refused(string(fault), releaseKitRefusals[fault])
			continue
		}
		releaseKitUr(t, on, 2, "update", "--check")
		fresh := kit.computer(t, computetest.FakeInstallByScript, nil)
		result, err := fresh.Install(t.Context(), broken)
		if !errors.Is(err, computetest.ErrFakeReleaseInstall) || !strings.Contains(result.Stderr, "SHA256SUMS.sshsig does not verify against the pinned release key") ||
			!strings.Contains(result.Stderr, "install.sh: nothing was installed") || fresh.Exists("/usr/local/bin/ur") || len(fresh.RootSteps()) != 0 {
			t.Fatalf("%s: install.sh: got %+v and %v", fault, result, err)
		}
		releaseKitDiscard(t, fresh)
	}
	attacker := kit.pair(t, 3)
	if err := kit.Site.PublishKey(attacker); err != nil {
		t.Fatal(err)
	}
	kit.promote(t, kit.release(t, releaseKitSecond, func(args *computetest.FakeReleaseArgs) { args.Pair = attacker }))
	refused("an attacker's release and published key", releaseKitUnsigned("bad", "missing"))
	// the same release, whole, is taken: only the break was refused
	kit.promote(t, kit.release(t, releaseKitSecond, nil))
	releaseKitUr(t, on, 0, "update", "--yes")
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
		t.Fatalf("got %q", words)
	}
	for _, request := range kit.Site.Requests() {
		if strings.Contains(request.Path, "release-key.") {
			t.Fatalf("ur read the published key: %s", request.Address())
		}
	}
}

// An update killed just before any one of its root steps leaves a ur that runs, and the next update names what the cut one
// left, removes it and finishes.
func TestE2eReleaseKitSurvivesACutUpdate(t *testing.T) {
	kit := newReleaseKit(t, 43)
	first, second := kit.release(t, releaseKitFirst, nil), kit.release(t, releaseKitSecond, nil)
	installed := func() *computetest.FakeReleaseComputer {
		kit.promote(t, first)
		on := kit.computer(t, computetest.FakeInstallByScript, nil)
		if _, err := on.Install(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		kit.promote(t, second)
		return on
	}
	// the whole update, for its count of steps
	on := installed()
	before := len(on.RootSteps())
	releaseKitUr(t, on, 0, "update", "--yes")
	total := len(on.RootSteps()) - before
	releaseKitDiscard(t, on)
	if total == 0 {
		t.Fatal("the update ran no step as root")
	}
	most := 0
	for cut := 1; cut <= total; cut += 1 {
		on := installed()
		most = max(most, releaseKitCut(t, on, cut, total))
		releaseKitDiscard(t, on)
	}
	// the copy, the unpacked folder and the link's twin
	if most != 3 {
		t.Fatalf("the cuts left at most %d things to clean, want 3", most)
	}
}

// Kills an update just before its cut-th step as root, then finishes it with the next one, and says how many things the
// cut one left.
func releaseKitCut(t *testing.T, on *computetest.FakeReleaseComputer, cut int, total int) int {
	t.Helper()
	seen := 0
	on.OnExec(0, func(exec *computer.Exec) bool { return exec.Path == "/usr/bin/sudo" }, func(*computer.Exec) computer.Action {
		seen += 1
		return computer.Action{Kill: seen == cut}
	})
	if result, err := on.Ur(t.Context(), "update", "--yes"); !errors.Is(err, computer.ErrStopped) {
		t.Fatalf("cut %d of %d: got %+v and %v, want the update killed", cut, total, result, err)
	}
	on.ClearFaults()
	words := releaseKitUr(t, on, 0, "--version")
	t.Logf("cut before step %d of %d: %s", cut, total, strings.TrimSpace(words))
	// a cut after the switch leaves the new ur, whose archive stays until there is another update to make
	switched := strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond))
	left := []string{}
	if !switched {
		for _, name := range []string{"/usr/local/lib/ur/.incoming/ur-" + releaseKitSecond + "-linux-" + runtime.GOARCH + ".tar.gz", "/usr/local/lib/ur/" + releaseKitSecond, "/usr/local/bin/.ur.new"} {
			if on.Exists(name) {
				left = append(left, name)
			}
		}
	}
	next := releaseKitUr(t, on, 0, "update", "--yes")
	for _, name := range left {
		if !strings.Contains(next, "first, "+name+", left by an update that did not finish") {
			t.Fatalf("cut %d of %d: the next update did not name %s:\n%s", cut, total, name, next)
		}
	}
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
		t.Fatalf("cut %d of %d: got %q after the next update", cut, total, words)
	}
	if switched {
		return 0
	}
	for name := range releaseKitInstalled(t, on) {
		if strings.HasPrefix(name, "/usr/local/lib/ur/.incoming/") {
			t.Fatalf("cut %d of %d: the next update left %s of the cut one", cut, total, name)
		}
	}
	return len(left)
}

// The real ur takes a release of either pair it pins, today's or the spare, by both of that pair's signatures, and of no
// other pair; and the next ur, which pins the spare as its own beside a new one, has left the first pair behind.
func TestE2eReleaseKitChangesItsKeys(t *testing.T) {
	kit := newReleaseKit(t, 47)
	today, spare, later := kit.pair(t, 1), kit.pair(t, 2), kit.pair(t, 3)
	first := kit.promote(t, kit.releaseBy(t, today, spare, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, words string) {
		t.Helper()
		before, steps := releaseKitInstalled(t, on), len(on.RootSteps())
		result, err := on.Ur(t.Context(), "update", "--yes")
		if err != nil || result.Exit != 1 || !strings.Contains(result.Stderr, words) {
			t.Fatalf("%s: got %+v and %v, want a refusal with %q", what, result, err, words)
		}
		t.Logf("%s: %s", what, strings.TrimSpace(result.Stderr))
		if !maps.Equal(before, releaseKitInstalled(t, on)) || len(on.RootSteps()) != steps {
			t.Fatalf("%s: a refused release changed the computer", what)
		}
	}
	// a pair this ur doesn't pin, whatever the next one's would be
	kit.promote(t, kit.releaseBy(t, later, nil, releaseKitSecond, nil))
	refused("a pair no ur pins yet", releaseKitUnsigned("bad", "missing"))
	// the spare's signatures count each by itself too
	for _, broken := range computetest.FakeReleaseBreaks() {
		if broken == computetest.FakeReleaseOtherInstallNamespace {
			continue
		}
		kit.promote(t, kit.releaseBy(t, spare, later, releaseKitSecond, func(args *computetest.FakeReleaseArgs) { args.Break = broken }))
		refused("the spare's release: "+string(broken), releaseKitRefusals[broken])
	}
	kit.promote(t, kit.releaseBy(t, spare, later, releaseKitSecond, nil))
	releaseKitUr(t, on, 0, "update", "--yes")
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitSecond)) {
		t.Fatalf("got %q", words)
	}
	// the new ur was built with pairs 2 and 3, and pair 1 signs nothing for it any more
	kit.promote(t, kit.releaseBy(t, today, spare, releaseKitThird, nil))
	refused("the first pair again", releaseKitUnsigned("bad", "missing"))
	kit.promote(t, kit.releaseBy(t, later, nil, releaseKitThird, nil))
	releaseKitUr(t, on, 0, "update", "--yes")
	if words := releaseKitUr(t, on, 0, "--version"); !strings.Contains(words, computetest.FakeReleaseBinaryVersion(releaseKitThird)) {
		t.Fatalf("got %q", words)
	}
}

// What GitHub's stand-in can do to an honest release: send an old one again, let one run out, or send without end. The
// real ur names each and changes nothing, for each person of a computer by themselves.
func TestE2eReleaseKitReplaysExpiresAndSendsWithoutEnd(t *testing.T) {
	kit := newReleaseKit(t, 48)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, &computer.Args{Others: []string{"sam"}})
	late := kit.computer(t, computetest.FakeInstallByScript, &computer.Args{ClockOffset: 90 * 24 * time.Hour})
	for _, each := range []*computetest.FakeReleaseComputer{on, late} {
		if _, err := each.Install(t.Context(), first); err != nil {
			t.Fatal(err)
		}
	}
	says := func(each *computetest.FakeReleaseComputer, person string, exit int, words string) {
		t.Helper()
		result, err := each.UrAs(t.Context(), person, "update", "--check")
		if err != nil || result.Exit != exit || !strings.Contains(result.Stdout+result.Stderr, words) {
			t.Fatalf("%s: got %+v and %v, want exit %d and %q", person, result, err, exit, words)
		}
	}
	says(late, "", 0, "so ur can't confirm that it's up to date. ur keeps working.")
	kit.promote(t, kit.release(t, releaseKitSecond, nil))
	says(on, "", 2, releaseKitSecond)
	if err := kit.Site.Replay(releaseKitFirst); err != nil {
		t.Fatal(err)
	}
	says(on, "", 1, "GitHub sent an older release statement than one already seen")
	// sam never saw the newer one
	says(on, "sam", 0, releaseKitFirst)
	kit.promote(t, kit.release(t, releaseKitThird, nil))
	fault, err := kit.Site.Fault("ur-release.json", computetest.FakeFileEndless)
	if err != nil {
		t.Fatal(err)
	}
	says(on, "sam", 1, "ur-release.json passed its limit")
	if fault.Acted() != 1 {
		t.Fatalf("ur-release.json was sent without end %d times", fault.Acted())
	}
	kit.Site.ClearFaults()
	// sam updates the ur both run, and dana's next check knows it
	result, err := on.UrAs(t.Context(), "sam", "update", "--yes")
	if err != nil || result.Exit != 0 {
		t.Fatalf("sam: got %+v and %v", result, err)
	}
	says(on, "", 0, releaseKitThird)
	if err := on.CheckRoot(on.RootSteps()...); err != nil {
		t.Fatal(err)
	}
}

// npm installs a pinned lockfile from the fixture registry with its scripts off, as IMP-4's image build does, and
// refuses a package whose bytes changed behind the index.
func TestE2eReleaseKitServesARegistryToNpm(t *testing.T) {
	kit := newReleaseKit(t, 44)
	registry, err := computetest.NewFakeRegistry(kit.Site.FakeFileSite)
	if err != nil {
		t.Fatal(err)
	}
	const markers = "/tmp/ran"
	for _, published := range append(computetest.FakeFeaturedPackages(markers), &computetest.FakeRegistryPackage{
		Channel: computetest.FakeRegistryNpm, Name: "review-tools", Version: "3.0.1", Dependencies: map[string]string{"@fixture/diff-reader": "1.2.0"}, InstallMarkers: markers,
	}) {
		if _, err := registry.Publish(published); err != nil {
			t.Fatal(err)
		}
	}
	manifest, lock, err := registry.PackageLock("tools", "review-tools@3.0.1")
	if err != nil {
		t.Fatal(err)
	}
	npm := &computer.Args{Lends: []string{"/usr/local/bin/node", "/usr/local/bin/npm", "/usr/local/lib/node_modules"}}
	for _, tampered := range []bool{false, true} {
		on := kit.computer(t, computetest.FakeInstallByCopy, npm)
		for name, data := range map[string][]byte{"package.json": manifest, "package-lock.json": lock} {
			if err := on.WriteFile(on.Home()+"/tools/"+name, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if tampered {
			fault, err := registry.Tamper(computetest.FakeRegistryNpm, "@fixture/diff-reader", "1.2.0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if fault.Acted() == 0 {
					t.Error("npm never fetched the changed package")
				}
			})
		}
		result, err := on.Run(t.Context(), &computer.Command{Argv: []string{"npm", "ci", "--ignore-scripts", "--no-audit", "--no-fund", "--fetch-retries=0", "--loglevel=error"}, Dir: on.Home() + "/tools"})
		if err != nil {
			t.Fatal(err)
		}
		if tampered {
			if result.Exit == 0 || !strings.Contains(result.Stderr, "EINTEGRITY") {
				t.Fatalf("got %+v for a changed package, want npm's refusal", result)
			}
			continue
		}
		if result.Exit != 0 {
			t.Fatalf("npm ci: %+v", result)
		}
		tool, err := on.Run(t.Context(), &computer.Command{Argv: []string{"tools/node_modules/.bin/diff-reader"}})
		if err != nil || tool.Stdout != "diff-reader 1.2.0\n" {
			t.Fatalf("got %+v and %v from the installed tool", tool, err)
		}
		if on.Exists(markers) {
			t.Fatal("an install script ran")
		}
	}
}

// The real ur looks for harnesses in a fixture home and finds each where its installer put it, running none of them and
// changing nothing.
func TestE2eReleaseKitFindsAHomesHarnesses(t *testing.T) {
	kit := newReleaseKit(t, 45)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{
		Layout: computetest.FakeHomeLinux, Root: on.Host("/"), Inside: true, Harnesses: computetest.FakeHomeHarnesses(), Path: []string{"/usr/local/bin", "/usr/bin", "/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := home.Files()
	if err != nil {
		t.Fatal(err)
	}
	result, err := on.Run(t.Context(), &computer.Command{Argv: []string{"ur", "install", "--all", "--dry-run"}, Env: on.Environ(home.Environ()...)})
	if err != nil || result.Exit != 0 {
		t.Fatalf("ur install: %+v and %v", result, err)
	}
	t.Logf("ur install --all --dry-run:\n%s%s", result.Stdout, result.Stderr)
	for _, harness := range []string{"claude", "codex", "grok"} {
		if len(home.Programs[harness]) != 1 || !strings.Contains(result.Stdout, "("+harness+") ") {
			t.Fatalf("ur did not find %s at %v", harness, home.Programs[harness])
		}
	}
	if !strings.Contains(result.Stdout, "Also found: opencode.") || strings.Contains(result.Stdout, "later") {
		t.Fatal("want opencode named, and a program ur does not know left out")
	}
	after, err := home.Files()
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before, after) {
		t.Fatal("a dry run changed the home")
	}
	if ran, err := home.Ran(); err != nil || len(ran) != 0 {
		t.Fatalf("ur ran %+v, %v", ran, err)
	}
	// a stand-in that does run says so
	if _, err := on.Run(t.Context(), &computer.Command{Argv: []string{home.Programs["claude"][0], "--version"}, Env: on.Environ(home.Environ()...)}); err != nil {
		t.Fatal(err)
	}
	if ran, err := home.Ran(); err != nil || len(ran) != 1 || ran[0].Pack != "claude" && ran[0].Script != "claude" {
		t.Fatalf("got %+v and %v after claude ran", ran, err)
	}
}

// The real uninstall.sh takes away what each real way of installing put there, a Mac's bundle included, with sudo for
// its removals alone.
func TestE2eReleaseKitUninstallsWhatItInstalled(t *testing.T) {
	kit := newReleaseKit(t, 46)
	first := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	packaged := []string{"/usr/bin/ur", "/usr/bin/git-remote-ur", "/usr/bin/git-credential-ur", "/usr/lib/ur", "/usr/share/doc/ur"}
	for _, test := range []struct {
		method computetest.FakeInstallMethod
		family computer.Family
		left   []string
		step   string
	}{
		{method: computetest.FakeInstallByScript, family: "", left: []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur"}, step: "rm "},
		{method: computetest.FakeInstallByApt, family: "", left: packaged, step: "apt-get remove"},
		{method: computetest.FakeInstallByDpkg, family: "", left: packaged, step: "dpkg -r"},
		{method: computetest.FakeInstallByDnf, family: "", left: packaged, step: "dnf remove"},
		{method: computetest.FakeInstallByRpm, family: "", left: packaged, step: "rpm -e"},
		{method: computetest.FakeInstallByPacman, family: "", left: packaged, step: "pacman -R"},
		{method: computetest.FakeInstallByScript, family: computer.Macos, left: []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur"}, step: "rm "},
	} {
		label := string(test.method) + " " + string(test.family)
		on := kit.computer(t, test.method, &computer.Args{Family: test.family, Units: test.family != computer.Macos, Programs: map[string][]byte{
			// a Mac's: the bundle's signature holds, no .pkg left a receipt, and launchd has nothing of ur's
			"/usr/bin/codesign": []byte("#!/bin/sh\nexit 0\n"), "/usr/bin/pkgutil": []byte("#!/bin/sh\nexit 1\n"), "/usr/bin/launchctl": []byte("#!/bin/sh\nexit 0\n"),
		}})
		if result, err := on.Install(t.Context(), first); err != nil {
			t.Fatalf("%s: %v\n%+v", label, err, result)
		}
		if !on.Exists(on.UrPath()) {
			t.Fatalf("%s: the install left no %s", label, on.UrPath())
		}
		steps := len(on.RootSteps())
		result, err := on.Run(t.Context(), &computer.Command{Argv: []string{"/bin/sh", "-c", "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/uninstall.sh | sh -s -- --yes"}, Env: on.UrEnviron()})
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		t.Logf("%s: uninstall.sh: exit %d\n%s%s\nas root: %q", label, result.Exit, result.Stdout, result.Stderr, on.RootSteps()[steps:])
		if result.Exit != 0 || strings.Contains(result.Stdout, "left alone") {
			t.Fatalf("%s: uninstall.sh failed, or did not know its own", label)
		}
		for _, name := range test.left {
			if on.Exists(name) {
				t.Fatalf("%s: %s is still there", label, name)
			}
		}
		if !slices.ContainsFunc(on.RootSteps()[steps:], func(step string) bool { return strings.HasPrefix(step, test.step) }) {
			t.Fatalf("%s: no step of sudo's is %q", label, test.step)
		}
		if err := on.CheckRoot(on.RootSteps()...); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
	}
}
