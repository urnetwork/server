//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What the UPD cases share (INTEGRATION.md 10.10): releases of a script install, Dana's Linux computer that install.sh put
// ur on, its daemon and her update state, and what she reads of an update at her terminal. The computers are INST-14's
// (user_inst_computer_test.go), and the releases and ur.io's and GitHub's stand-ins the release kit's.

package sidecare2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The releases the cases name, as their files spell them: 2026.4.2 to 2026.4.5, each its first build.
const (
	updRelease2 = "2026.4.2-1"
	updRelease3 = "2026.4.3-1"
	updRelease4 = "2026.4.4-1"
	updRelease5 = "2026.4.5-1"
)

// Where install.sh puts ur, the unit of the daemon it starts, and Dana's password as sudo asks for it.
const (
	updLink   = "/usr/local/bin/ur"
	updFolder = "/usr/local/lib/ur/"
	updUnit   = "ur@default.service"

	updPassword       = "correct horse battery"
	updPasswordPrompt = "[sudo] password for dana: "
)

// The one question of ur update.
func updQuestion(from string, to string) string {
	return "Update ur " + from + " to " + to + "?"
}

// Where root's copy of a release's archive is checked again.
func updIncoming(version string) string {
	return updFolder + ".incoming/" + releaseKitArchive(version)
}

// The local models a release offers, all of them what the daemon may recommend to a computer of some size: with one, the
// console opens a session before the person has chosen a model. Nothing here downloads one.
func updModels(t *testing.T) []byte {
	t.Helper()
	file := func(name string) sidecar.InferManifestFile {
		digest := sha256.Sum256([]byte(name))
		return sidecar.InferManifestFile{Name: name, Url: "https://models.example/" + name, ByteCount: 4096, Sha256: hex.EncodeToString(digest[:])}
	}
	library := file("libengine.so")
	manifest := &sidecar.InferManifest{Version: 1, Engines: []*sidecar.InferManifestEngine{{
		Platform: runtime.GOOS + "/" + runtime.GOARCH, Version: "v0.19.1", Libraries: []*sidecar.InferManifestFile{&library}, GpuPlugins: []*sidecar.InferManifestFile{},
	}}}
	for _, name := range []string{"gemma-4-e2b", "gemma-4-e4b", "gemma-4-12b", "gemma-4-26b-a4b"} {
		weights := file(name + ".litertlm")
		manifest.Models = append(manifest.Models, &sidecar.InferManifestModel{
			Model: name, Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, DefaultEffort: sidecar.InferEffortOff, ContextWindow: 8192, MaxOutput: 1024, Tools: true,
			License: "Apache-2.0", Modalities: []sidecar.InferModality{sidecar.InferModalityText}, MinMemoryByteCount: 4 * 1024 * 1024 * 1024,
			Accelerators: []sidecar.InferAccelerator{sidecar.InferAcceleratorCpu}, DecodeRates: []*sidecar.InferDecodeRate{},
			Files: []*sidecar.InferManifestModelFile{{InferManifestFile: weights, IndexSha256: file(name + ".index").Sha256}},
		})
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A release whose one real artifact is the archive a script install on this machine takes, signed by pair an hour ago:
// program, or the real ur of the version where it is nil. change may alter what it is made from.
func updMake(t *testing.T, kit *releaseKit, pair *computetest.FakeReleasePair, version string, program *computetest.FakeReleaseProgram, change func(args *computetest.FakeReleaseArgs)) *computetest.FakeRelease {
	t.Helper()
	return updMakeSpare(t, kit, pair, nil, version, program, change)
}

// The same, whose real ur pins spare beside pair; nil pins no other.
func updMakeSpare(t *testing.T, kit *releaseKit, pair *computetest.FakeReleasePair, spare *computetest.FakeReleasePair, version string, program *computetest.FakeReleaseProgram, change func(args *computetest.FakeReleaseArgs)) *computetest.FakeRelease {
	t.Helper()
	name := releaseKitArchive(version)
	key := fmt.Sprintf("%s %s %t", name, releaseKitPins(pair, spare), program == nil)
	if kit.artifacts[key] == nil {
		var err error
		if program == nil {
			if program, err = kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: version, Pair: pair, Spare: spare, Models: updModels(t)}); err != nil {
				t.Fatal(err)
			}
		}
		if kit.artifacts[key], err = computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
			Form: computetest.FakeReleaseTarGz, Version: version, Goarch: runtime.GOARCH, Program: program,
		}); err != nil {
			t.Fatal(err)
		}
	}
	args := &computetest.FakeReleaseArgs{Version: version, Pair: pair, Signed: time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
		Files: map[string][]byte{name: kit.artifacts[key]}}
	if change != nil {
		change(args)
	}
	release, err := computetest.NewFakeRelease(args)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// The files of a release that a check of ur's reads, in its order: the statement, the sums and their two signature files.
var updChecked = []string{"ur-release.json", "SHA256SUMS", "SHA256SUMS.sig", "SHA256SUMS.sigs"}

// Whether a request is the first of a check: GitHub is asked for the newest release's statement, and sends ur on from
// there.
func updChecks(request *computetest.FakeFileRequest) bool {
	return request.Address() == computetest.FakeReleaseLatestUrl
}

// Every address a check may ask for while one of releases is the newest.
func updCheckAddresses(releases ...*computetest.FakeRelease) []string {
	addresses := []string{computetest.FakeReleaseLatestUrl}
	for _, release := range releases {
		for _, name := range updChecked {
			addresses = append(addresses, computetest.FakeReleaseArtifactUrl+"/v"+release.Version+"/"+name, computetest.FakeReleaseObjectUrl+"/v"+release.Version+"/"+name)
		}
	}
	return addresses
}

// The files that requests were answered with, by name and in order, and those that were missing, "<name> 404"; a redirect
// is a step on the way to one.
func updAnswered(requests []*computetest.FakeFileRequest) []string {
	answered := []string{}
	for _, request := range requests {
		switch name := path.Base(request.Path); {
		case request.Status/100 == 3:
		case request.Status == http.StatusOK:
			answered = append(answered, name)
		default:
			answered = append(answered, fmt.Sprintf("%s %d", name, request.Status))
		}
	}
	return answered
}

// Dana's computer with ur from install.sh, signed in to her network, and ur in each of its harnesses.
func updSetUp(ctx context.Context, t testing.TB, world *userOffWorld, name string, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	on := world.LayOut(t, name, computetest.FakeInstallByScript, args, harnesses...)
	updInstall(ctx, t, on, args.Sudo)
	updSignIn(ctx, t, on)
	if 0 < len(harnesses) {
		on.Do(ctx, t, 0, append([]string{"ur", "install", "--yes"}, harnesses...)...)
	}
	return on
}

// Dana's computer with ur from the command ur.io shows, signed in and admitted to a network whose close then knows it.
func updComputer(ctx context.Context, t testing.TB, world *userDocWorld, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	on := world.LayOut(t, "debian", computetest.FakeInstallByScript, args, harnesses...)
	updInstall(ctx, t, on, args.Sudo)
	updJoin(ctx, t, world, on)
	return on
}

// Keeps a screen of the computer's for the close, which holds it to say each of words.
func updShown(closing *caseClose, on *userOffComputer, what string, screen string, words ...string) {
	closing.Screens().Showed(on.Name, what, screen)
	closing.Screens().Says(on.Name, what, words...)
}

// The command ur.io shows, with the person's password where sudo asks for it.
func updInstall(ctx context.Context, t testing.TB, on *userOffComputer, sudo computer.SudoPolicy) {
	t.Helper()
	command := []string{"/bin/sh", "-c", "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/install.sh | sh"}
	if sudo == computer.SudoPassword {
		on.At(ctx, t, 0, command, userOffAnswer{Asked: updPasswordPrompt, Typed: updPassword})
	} else {
		on.Do(ctx, t, 0, command...)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, person := range []string{"", "sam"} {
			if log := updService(on, person, "log"); log != "" {
				t.Logf("the %s: the end of the daemon's log for %q:\n%s", on.Name, person, log[max(0, len(log)-6000):])
			}
		}
	})
}

// What the unit of a person's daemon keeps while it runs: its process id as pid, and all the daemon said as log. The
// computer is Dana's, and sam its second person. Empty where there is none.
func updService(on *userOffComputer, person string, kind string) string {
	id := 1000
	if person != "" {
		id = 1001
	}
	data, _ := os.ReadFile(on.Host(fmt.Sprintf("/run/user/%d/units/%s.%s", id, updUnit, kind)))
	return string(data)
}

// Signs Dana's ur in with a code, which her other device approves, and waits for the network's storage.
func updSignIn(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	on.SignIn(ctx, t)
	approveUserStartSelectionDevice(ctx, t, on.World.Owner, on.Binding, on.World.Network.MemberId())
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
}

// Another person's own shell, which reaches the network as Dana's does.
func updEnviron(on *userOffComputer, person string) []string {
	shared := []string{}
	for _, pair := range on.Env {
		if name, _, _ := strings.Cut(pair, "="); slices.Contains([]string{"HTTPS_PROXY", "NO_PROXY", connect.ExtraRootCAFileEnv}, name) {
			shared = append(shared, pair)
		}
	}
	return on.UrEnvironOf(person, shared...)
}

// Runs a command of another person's that needs no answer, and holds how it ended.
func updAs(ctx context.Context, t testing.TB, on *userOffComputer, person string, exit int, argv ...string) string {
	t.Helper()
	result, err := on.Run(ctx, &computer.Command{Argv: argv, Person: person, Env: updEnviron(on, person)})
	if err != nil || result.Exit != exit {
		t.Fatalf("%s: %s: %v: %v and exit %d, want %d\n%s\n%s", on.Name, person, argv, err, result.Exit, exit, result.Stdout, result.Stderr)
	}
	return result.Stdout + result.Stderr
}

// Holds that each of words is in what the person reads.
func updSays(t testing.TB, what string, screen string, words ...string) {
	t.Helper()
	for _, each := range words {
		if !strings.Contains(screen, each) {
			t.Errorf("%s does not say %q:\n%s", what, each, screen)
		}
	}
}

// Holds that none of words is in what the person reads.
func updSaysNot(t testing.TB, what string, screen string, words ...string) {
	t.Helper()
	for _, each := range words {
		if strings.Contains(screen, each) {
			t.Errorf("%s says %q:\n%s", what, each, screen)
		}
	}
}

// What ur keeps of a person's update checks; an empty name is Dana's.
type updState struct {
	Floor       string    `json:"floor"`
	Signed      time.Time `json:"signed"`
	Expires     time.Time `json:"expires"`
	CheckedAt   time.Time `json:"checked_at"`
	NextCheckAt time.Time `json:"next_check_at"`
	Result      string    `json:"result"`
}

// The state a person's daemon keeps, empty before its first.
func updStateOf(t testing.TB, on *userOffComputer, person string) *updState {
	t.Helper()
	state := &updState{}
	data, err := on.ReadFile(on.HomeOf(person) + "/.local/state/ur/update.json")
	if errors.Is(err, os.ErrNotExist) {
		return state
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, state); err != nil {
		t.Fatalf("%s: the update state: %v\n%s", on.Name, err, data)
	}
	return state
}

// Waits until a person's daemon is another process than before, asking the daemon nothing: each question is a session,
// after which its idle minute starts again.
func updAwaitRestart(ctx context.Context, t testing.TB, on *userOffComputer, person string, before string) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if now := updService(on, person, "pid"); now == "" || now == before {
			return fmt.Errorf("the daemon is process %q", now)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the daemon did not restart: %v", on.Name, err)
	}
}

// Lets time pass until a person's daemon has restarted by itself, and holds that it did so for the new release and not
// before its idle minute, counted from quiet, just before its last session ended. A stretch passes at once, and then the
// daemon has the time to act on it, so one that restarts too early is caught. Once it has asked its unit, no more time
// passes at once: its limit on that command would run out before the command ends.
func updIdleRestart(ctx context.Context, t testing.TB, on *userOffComputer, person string, before string, quiet time.Time) {
	t.Helper()
	const (
		// under the 30 s the daemon gives the command that restarts it, which a longer one would cut short
		stretch = 25 * time.Second
		look    = 8 * time.Second
		// the idle minute, the minute between two looks of the daemon's, and a stretch that passed them at once
		most = 3 * time.Minute
	)
	owner := person
	if owner == "" {
		owner = "dana"
	}
	started := len(on.Execs())
	asked := func() bool {
		return slices.ContainsFunc(on.Execs()[started:], func(exec computer.Exec) bool {
			return exec.Person == owner && exec.String() == "systemctl --user --no-block restart "+updUnit
		})
	}
	for !asked() {
		if most < on.Now().Sub(quiet) {
			t.Fatalf("the daemon of %q has not asked its unit to restart it %s after its last session", person, on.Now().Sub(quiet))
		}
		if err := on.Elapse(stretch); err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(look)
		if err := s5Wait(ctx, func() error {
			if asked() || until.Before(time.Now()) {
				return nil
			}
			return errors.Join(errors.New("the daemon has not asked its unit to restart it"), on.Elapse(0))
		}); err != nil {
			t.Fatalf("the daemon of %q: %v", person, err)
		}
	}
	if idle := on.Now().Sub(quiet); idle < time.Minute {
		t.Errorf("the daemon of %q restarted %s after its last session, before its idle minute was over", person, idle)
	}
	updAwaitRestart(ctx, t, on, person, before)
	if reason := "restarting through the unit: another release of ur is at " + updLink + ", and this daemon had its idle minute"; !strings.Contains(updService(on, person, "log"), reason) {
		t.Errorf("the daemon of %q gives another reason for its restart", person)
	}
}

// Restarts Dana's daemon through its unit.
func updRestart(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	before := updService(on, "", "pid")
	on.Do(ctx, t, 0, "systemctl", "--user", "restart", updUnit)
	updAwaitRestart(ctx, t, on, "", before)
}

// Waits for the daemon the unit started, opens its keychain, which a computer with no key store of its own needs the
// pass for after each start, and waits for the network.
func updUnlock(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		client, err := on.dial(ctx)
		if err == nil {
			client.Close()
		}
		return err
	}); err != nil {
		t.Fatalf("%s: the daemon does not answer ur %s: %v", on.Name, on.World.release.Version, err)
	}
	on.At(ctx, t, 0, []string{"ur", "unlock"}, userOffAnswer{Asked: "pass: ", Typed: on.World.Settings.Pass})
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
}

// Holds that the ur people start is version's, through the link.
func updRuns(ctx context.Context, t testing.TB, on *userOffComputer, version string) {
	t.Helper()
	if words := on.Do(ctx, t, 0, "ur", "--version"); strings.TrimSpace(words) != "ur "+computetest.FakeReleaseBinaryVersion(version) {
		t.Errorf("%s: ur --version says %q, want %s", on.Name, words, version)
	}
	if target, err := on.Readlink(updLink); err != nil || target != updFolder+version+"/ur" {
		t.Errorf("%s: %s names %q: %v, want %s's", on.Name, updLink, target, err, version)
	}
}

// Holds which releases' folders are there, and that nothing is left in the folder root's copies go through.
func updKeeps(t testing.TB, on *userOffComputer, versions ...string) {
	t.Helper()
	entries, err := os.ReadDir(on.Host(updFolder))
	if err != nil {
		t.Fatal(err)
	}
	kept := []string{}
	for _, entry := range entries {
		if entry.Name() != ".incoming" {
			kept = append(kept, entry.Name())
		}
	}
	if !slices.Equal(kept, versions) {
		t.Errorf("%s: the releases kept are %q, want %q", on.Name, kept, versions)
	}
	if left, err := os.ReadDir(on.Host(updFolder + ".incoming")); err == nil && 0 < len(left) {
		t.Errorf("%s: %s is left in .incoming", on.Name, left[0].Name())
	}
	if on.Exists("/usr/local/bin/.ur.new") {
		t.Errorf("%s: the link's twin is left", on.Name)
	}
}

// The preview of an update on a screen, from its first line to the release notes' link, and the steps it says sudo runs:
// those of the update, and those instead where one fails.
type updPreview struct {
	Text  string
	Steps []string
	Fails []string
	// What stands between it and the question.
	Notes string
}

// Reads the preview of an update out of what ur printed.
func updPreviewOf(t testing.TB, screen string, from string, to string) *updPreview {
	t.Helper()
	start := strings.Index(screen, "Update ur "+from+" to "+to+"\n")
	if start < 0 {
		t.Fatalf("no preview of an update from %s to %s:\n%s", from, to, screen)
	}
	preview, rest, found := strings.Cut(screen[start:], "\n  release notes  ")
	address, rest, ends := strings.Cut(rest, "\n")
	if !found || !ends {
		t.Fatalf("the preview has no end:\n%s", screen)
	}
	self := &updPreview{Text: preview + "\n  release notes  " + address + "\n", Notes: rest}
	if at := strings.Index(rest, "Update ur "); 0 <= at {
		self.Notes = rest[:at]
	}
	steps, fails, _ := strings.Cut(preview, "\n  if a step or the self-test fails, sudo runs instead:\n")
	for _, each := range []struct {
		text  string
		named *[]string
	}{{text: steps, named: &self.Steps}, {text: fails, named: &self.Fails}} {
		for _, line := range strings.Split(each.text, "\n") {
			if step, is := strings.CutPrefix(line, "    sudo "); is {
				*each.named = append(*each.named, step)
			}
		}
	}
	return self
}

// Watches the link people start ur by. Before each program of an update starts, the link names a release folder that
// holds every file of the release's archive, whole.
type updWatch struct {
	on *userOffComputer
	// Each release's files by name, with their SHA-256.
	releases map[string]map[string][sha256.Size]byte

	stateLock sync.Mutex
	// The files found whole, with their size and time.
	whole map[string]bool
	// The releases the link named, in order, each once in a row.
	named    []string
	problems []string
}

// A watch that knows the files of releases, not started.
func newUpdWatch(t testing.TB, on *userOffComputer, releases ...*computetest.FakeRelease) *updWatch {
	t.Helper()
	self := &updWatch{on: on, releases: map[string]map[string][sha256.Size]byte{}, whole: map[string]bool{}}
	for _, release := range releases {
		unzipped, err := gzip.NewReader(bytes.NewReader(release.Files[releaseKitArchive(release.Version)]))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][sha256.Size]byte{}
		reader := tar.NewReader(unzipped)
		for {
			header, err := reader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if header.Typeflag != tar.TypeReg {
				continue
			}
			digest := sha256.New()
			if _, err := io.Copy(digest, reader); err != nil {
				t.Fatal(err)
			}
			files[path.Clean(header.Name)] = [sha256.Size]byte(digest.Sum(nil))
		}
		if _, holds := files["ur"]; !holds {
			t.Fatalf("the archive of %s holds no ur", release.Version)
		}
		self.releases[release.Version] = files
	}
	self.Start()
	return self
}

// Watches until the computer's faults are cleared.
func (self *updWatch) Start() {
	self.on.OnExec(0, func(exec *computer.Exec) bool {
		return exec.Root || exec.Path == "/usr/bin/sudo" || path.Base(exec.Path) == "ur"
	}, func(exec *computer.Exec) computer.Action {
		self.look(exec.String())
		return computer.Action{}
	})
}

// Reads the link and the folder it names, before a program starts.
func (self *updWatch) look(before string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	problem := func(format string, args ...any) {
		self.problems = append(self.problems, fmt.Sprintf("before %q: ", before)+fmt.Sprintf(format, args...))
	}
	target, err := self.on.Readlink(updLink)
	version := path.Base(path.Dir(target))
	if files := self.releases[version]; err != nil || files == nil || target != updFolder+version+"/ur" {
		problem("%s names %q: %v", updLink, target, err)
	}
	for name, want := range self.releases[version] {
		host := self.on.Host(updFolder + version + "/" + name)
		info, err := os.Stat(host)
		if err != nil {
			problem("%s's %s: %v", version, name, err)
			continue
		}
		key := fmt.Sprintf("%s %d %d", host, info.Size(), info.ModTime().UnixNano())
		if self.whole[key] {
			continue
		}
		data, err := os.ReadFile(host)
		if err != nil || sha256.Sum256(data) != want {
			problem("%s's %s is not whole: %v", version, name, err)
			continue
		}
		self.whole[key] = true
	}
	if len(self.named) == 0 || self.named[len(self.named)-1] != version {
		self.named = append(self.named, version)
	}
}

// Holds that the link named these releases in this order since the last call, each whole each time.
func (self *updWatch) Named(t testing.TB, versions ...string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, problem := range self.problems {
		t.Errorf("%s: %s", self.on.Name, problem)
	}
	if !slices.Equal(self.named, versions) {
		t.Errorf("%s: the link named %q, want %q", self.on.Name, self.named, versions)
	}
	self.named, self.problems = nil, nil
}

// Dana's `ur update`, which she says yes to, killed with no chance to clean up just before the step of root's that match
// names. The rest of the computer, her daemon included, goes on. Answers the screen.
func updCut(ctx context.Context, t testing.TB, on *userOffComputer, from string, to string, match func(argv []string) bool) string {
	t.Helper()
	cuts := make(chan string, 1)
	on.OnExec(1, func(exec *computer.Exec) bool {
		return exec.Path == "/usr/bin/sudo" && match(exec.Argv[1:])
	}, func(exec *computer.Exec) computer.Action {
		cuts <- exec.String()
		// ur waits for its sudo, which is stopped at its start
		syscall.Kill(exec.Parent, syscall.SIGKILL)
		syscall.Kill(exec.Pid, syscall.SIGKILL)
		return computer.Action{}
	})
	terminal := on.Open(ctx, t, "ur", "update")
	on.Expect(ctx, t, terminal, updQuestion(from, to))
	on.Type(t, terminal, "y")
	stepCtx, cancel := userOffStep(ctx)
	defer cancel()
	result, err := terminal.Wait(stepCtx)
	if err != nil || result.Exit == 0 {
		t.Fatalf("%s: the update was not cut off: %v and exit %d\n%s", on.Name, err, result.Exit, result.Stdout)
	}
	select {
	case step := <-cuts:
		t.Logf("cut off before %q", step)
	default:
		t.Fatalf("%s: the update ended by itself:\n%s", on.Name, result.Stdout)
	}
	return userOffTerminalCode.ReplaceAllString(result.Stdout, "")
}

//go:embed testdata/upd/claude.py
var updClaude []byte

// A Claude Code session on the computer, open until Close, which calls ur's tools as its own files name ur.
type updSession struct {
	on      *userOffComputer
	process *computer.Process
	person  *io.PipeWriter
	calls   int
	// Its id, as Claude Code gives it to each hook, and what the person asked first.
	id     string
	prompt string
}

// One line of a session's: its id, a hook it ran, its server, or a tool's answer.
type updSessionLine struct {
	Session   string          `json:"session"`
	Hook      string          `json:"hook"`
	Command   string          `json:"command"`
	Exit      int             `json:"exit"`
	Complaint string          `json:"complaint"`
	Server    json.RawMessage `json:"server"`
	Relay     int             `json:"relay"`
	Tools     []string        `json:"tools"`
	Tool      string          `json:"tool"`
	Failed    bool            `json:"failed"`
	Text      string          `json:"text"`
}

// Puts the session's program where Claude Code's installer put its own.
func updPlaceClaude(t testing.TB, on *userOffComputer) string {
	t.Helper()
	program, err := on.Resolve(on.Home() + "/.local/bin/claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := on.WriteFile(program, updClaude, 0o755); err != nil {
		t.Fatal(err)
	}
	return on.Home() + "/.local/bin/claude"
}

// Starts Claude Code with the person's prompt, or one of its own where they give none. Its session has started ur's
// server and read its tools when this answers.
func openUpdSession(ctx context.Context, t testing.TB, on *userOffComputer, prompt ...string) *updSession {
	t.Helper()
	input, person := io.Pipe()
	process, err := on.Start(&computer.Command{Argv: append([]string{updPlaceClaude(t, on)}, prompt...), Env: on.Env, Stdin: input})
	if err != nil {
		t.Fatal(err)
	}
	self := &updSession{on: on, process: process, person: person, prompt: strings.Join(prompt, " ")}
	t.Cleanup(func() { person.Close() })
	self.id = self.await(ctx, t, "its id", func(lines []*updSessionLine) *updSessionLine {
		if len(lines) == 0 {
			return nil
		}
		return lines[0]
	}).Session
	opened := self.await(ctx, t, "its start", func(lines []*updSessionLine) *updSessionLine {
		if at := slices.IndexFunc(lines, func(line *updSessionLine) bool { return line.Server != nil }); 0 <= at {
			return lines[at]
		}
		return nil
	})
	if !slices.Contains(opened.Tools, "evs_repos") {
		t.Fatalf("%s: Claude Code finds %q of ur's tools from %s", on.Name, opened.Tools, opened.Server)
	}
	return self
}

// What the session said so far, a line each.
func (self *updSession) lines(t testing.TB) []*updSessionLine {
	t.Helper()
	output, _ := self.process.Output()
	lines := []*updSessionLine{}
	for _, text := range strings.SplitAfter(output, "\n") {
		if !strings.HasSuffix(text, "\n") {
			continue
		}
		line := &updSessionLine{}
		if err := json.Unmarshal([]byte(text), line); err != nil {
			t.Fatalf("%s: Claude Code says %q: %v", self.on.Name, text, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// Waits for the line find picks out, and fails when the session ends without it.
func (self *updSession) await(ctx context.Context, t testing.TB, what string, find func(lines []*updSessionLine) *updSessionLine) *updSessionLine {
	t.Helper()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	var found *updSessionLine
	if err := s5Wait(ctx, func() error {
		if found = find(self.lines(t)); found != nil {
			return nil
		}
		select {
		case <-self.process.Exited():
			if found = find(self.lines(t)); found == nil {
				t.Fatalf("%s: Claude Code ended before %s: %s", self.on.Name, what, self.said())
			}
			return nil
		default:
			return errors.New("nothing yet")
		}
	}); err != nil {
		t.Fatalf("%s: Claude Code waits for %s: %v\n%s", self.on.Name, what, err, self.said())
	}
	return found
}

// All the session printed, its errors after it.
func (self *updSession) said() string {
	stdout, stderr := self.process.Output()
	return stdout + stderr
}

// The model calls one of ur's tools, which must answer it. It ends with the hook that follows the call: one that is still
// under way as a case moves the computer's clock runs out of time.
func (self *updSession) Call(ctx context.Context, t testing.TB, tool string) string {
	t.Helper()
	self.calls += 1
	if _, err := io.WriteString(self.person, tool+"\n"); err != nil {
		t.Fatal(err)
	}
	answer := self.await(ctx, t, "an answer of "+tool, func(lines []*updSessionLine) *updSessionLine {
		answers := slices.DeleteFunc(lines, func(line *updSessionLine) bool { return line.Tool == "" })
		if len(answers) < self.calls {
			return nil
		}
		return answers[self.calls-1]
	})
	self.await(ctx, t, "the hook after "+tool, func(lines []*updSessionLine) *updSessionLine {
		hooks := slices.DeleteFunc(lines, func(line *updSessionLine) bool { return line.Hook != "PostToolUse" })
		if len(hooks) < self.calls {
			return nil
		}
		return hooks[self.calls-1]
	})
	if answer.Failed || answer.Text == "" {
		t.Errorf("%s: %s failed for Claude Code: %s", self.on.Name, tool, answer.Text)
	}
	return answer.Text
}

// The person ends the session.
func (self *updSession) Close(ctx context.Context, t testing.TB) {
	t.Helper()
	self.person.Close()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	if result, err := self.process.Wait(ctx); err != nil || result.Exit != 0 {
		t.Errorf("%s: Claude Code ended with %v and exit %d\n%s", self.on.Name, err, result.Exit, self.said())
	}
	for _, line := range self.lines(t) {
		if line.Hook != "" && line.Exit != 0 {
			t.Errorf("%s: the %s hook %s ended with exit %d: %s", self.on.Name, line.Hook, line.Command, line.Exit, line.Complaint)
		} else if line.Complaint != "" {
			t.Logf("%s: the %s hook says %s", self.on.Name, line.Hook, line.Complaint)
		}
	}
}

// The hooks of a session of one prompt, its calls of ur's tools and its end, in Claude Code's order.
func updHooks(calls int) []string {
	return slices.Concat([]string{"SessionStart", "UserPromptSubmit"}, slices.Repeat([]string{"PreToolUse", "PostToolUse"}, calls), []string{"Stop", "SessionEnd"})
}

// Holds that the ended session ran those hooks, each once and each in the form that stops Claude Code where the daemon
// does not take its event, and that the daemon took every one.
func (self *updSession) RequireTaken(t testing.TB, hooks []string) {
	t.Helper()
	ran := []string{}
	for _, line := range self.lines(t) {
		if line.Hook == "" {
			continue
		}
		ran = append(ran, line.Hook)
		if !strings.Contains(line.Command, " "+mcp.HarnessHookRequiredFlag) {
			t.Errorf("%s: the %s hook is not a required one: %s", self.on.Name, line.Hook, line.Command)
		}
		if line.Exit != 0 || line.Complaint != "" {
			t.Errorf("%s: the daemon did not take the %s event: exit %d, %s", self.on.Name, line.Hook, line.Exit, line.Complaint)
		}
	}
	if !slices.Equal(ran, hooks) {
		t.Errorf("%s: Claude Code ran the hooks %q, want %q", self.on.Name, ran, hooks)
	}
}

// Waits until Dana's phone reads the session's one run whole: its prompt, each event of hooks once, each call of a tool
// of ur's once, and the hooks among what covers it, with no gap.
func (self *updSession) AwaitRecorded(ctx context.Context, t testing.TB, record *inst1World, hooks []string, calls ...string) {
	t.Helper()
	// a call's end is recorded as the call, and every other event as itself
	events := slices.DeleteFunc(slices.Clone(hooks), func(hook string) bool { return hook == "PostToolUse" })
	ctx, cancel := context.WithTimeout(ctx, record.Settings.ArriveTimeout)
	defer cancel()
	var last error
	if err := s5Wait(ctx, func() (err error) {
		runs, err := record.runs(ctx)
		if ctx.Err() != nil {
			// the read the deadline cut short says less than the one before it
			return last
		}
		defer func() { last = err }()
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(run *inst1Run) bool { return !slices.Contains(run.SessionIds, self.id) })
		if len(runs) != 1 {
			return fmt.Errorf("the session has %d runs", len(runs))
		}
		run := runs[0]
		if !slices.Equal(run.Prompts, []string{self.prompt}) || !slices.Equal(run.Events, events) || !slices.Equal(run.Tools, calls) || len(run.Observed) != 0 ||
			!slices.Equal(run.Harness, []string{inst1Claude}) || !slices.Equal(run.Covered, []string{inst1Claude}) || !slices.Contains(run.Sources, sidecar.RecordCoverageSourceHooks) || len(run.Gaps) != 0 {
			return fmt.Errorf("the phone reads %+v", run)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the session's record did not reach the phone with the events %q and the calls %q: %v", self.on.Name, events, calls, err)
	}
}
