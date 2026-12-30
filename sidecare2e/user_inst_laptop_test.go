//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Dana's laptop as INST-1 to INST-6 find it: a computetest.FakeHome with her harnesses and her own settings, and on it a
// stock `ur` whose daemon is one of her network's devices. Her phone reads what the laptop records. A test types at
// `ur`'s terminal through inst1Terminal, runs a recorded harness with Session and reads its run with AwaitRun.
//
//	runInst1(t, "INST-2", &computetest.FakeHomeArgs{Harnesses: ...}, nativeInst1Ur(t), func(ctx, t, world) { ... })
//	terminal := world.Laptop.Terminal(ctx, t, "install")
//	terminal.AwaitRows("every row", func(rows []inst1Row) bool { ... })
//	terminal.Press(inst1KeyDown)
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The bounds of a case and the size of Dana's terminal.
type inst1Settings struct {
	// The whole case, and opening its world.
	CaseTimeout time.Duration
	OpenTimeout time.Duration
	// One command of `ur`'s, one recorded session, and a session's way to the phone.
	CommandTimeout time.Duration
	SessionTimeout time.Duration
	ArriveTimeout  time.Duration
	// The terminal's size.
	Rows    uint16
	Columns uint16
}

// Bounds that a loaded worker meets, and a terminal wide enough for a row of the checklist.
func DefaultInst1Settings() *inst1Settings {
	return &inst1Settings{CaseTimeout: 5 * time.Minute, OpenTimeout: 3 * time.Minute, CommandTimeout: 60 * time.Second, SessionTimeout: 60 * time.Second,
		ArriveTimeout: 90 * time.Second, Rows: 48, Columns: 160}
}

// Dana's network with her phone and the laptop under test, and the sessions the case held to its record.
type inst1World struct {
	*userVariantWorld
	Laptop   *inst1Laptop
	Run      *userVariantRun
	Closing  *caseClose
	VaultId  sidecar.Id
	Settings *inst1Settings

	sessions []*inst1Run
	// What the laptop's sessions had signed beside its admission, in the log's order: each statement's kind and its signer. The
	// admission of a device that joined among them is one; any other joined right after the laptop.
	statements [][2]string
	// The devices the case admitted beside the first, the phone and the laptop, by what the case calls each.
	devices map[sidecar.Id]string
	// Those of them whose runs in the vault the case reads beside the laptop's.
	writers map[sidecar.Id]bool
	// The entries Dana erased, which no longer say anything of their run.
	erased map[sidecar.Id]bool
}

// Runs one case on Dana's network, whose laptop is laid out as home says and runs binary as its `ur`.
func runInst1(t *testing.T, name string, home *computetest.FakeHomeArgs, binary string, run func(ctx context.Context, t testing.TB, world *inst1World)) {
	t.Helper()
	// the close's findings withhold the qualification
	qualification := newUserVariantRun(t, name, "default")
	closing := newCaseClose(t, name, nil)
	e2eTestEnv().Run(t, func(outer testing.TB) {
		t := &inst1Scope{TB: outer}
		defer t.close()
		world := newInst1World(t.Context(), t, qualification, closing, home, binary)
		ctx, cancel := world.World.StepContext(t.Context(), world.Settings.CaseTimeout)
		defer cancel()
		run(ctx, t, world)
		world.Finish(ctx, t)
	})
	qualification.Complete()
}

// A case's test whose cleanups run before the environment takes its stores away, newest first: the world closes in one,
// and the shared close reads the ledger and the leases then. The test's own cleanups run after the stores are gone.
type inst1Scope struct {
	testing.TB

	stateLock sync.Mutex
	cleanups  []func()
}

// Adds a cleanup to those that run before the stores go.
func (self *inst1Scope) Cleanup(cleanup func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cleanups = append(self.cleanups, cleanup)
}

// Runs every cleanup, those after one that ends the test too.
func (self *inst1Scope) close() {
	cleanup := func() func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		last := len(self.cleanups) - 1
		if last < 0 {
			return nil
		}
		cleanup := self.cleanups[last]
		self.cleanups = self.cleanups[:last]
		return cleanup
	}()
	if cleanup == nil {
		return
	}
	defer self.close()
	cleanup()
}

// The stock `ur` of this tree.
func nativeInst1Ur(t testing.TB) string {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("requires the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	return binary
}

// The `ur` of a release that turned on what this tree's keeps off, built from the tree. The test is not run without
// the build it is stamped from.
func inst1ReleaseUr(t testing.TB, what string, args *computetest.FakeReleaseUrArgs) string {
	t.Helper()
	built, err := computetest.FindFakeReleaseUr()
	if err != nil {
		t.Skipf("%s: %v", what, err)
	}
	program, err := built.Program(args)
	if err != nil {
		t.Fatal(err)
	}
	// not in t.TempDir, whose one cleanup would then run after the shared close looked for what is left
	dir, err := os.MkdirTemp("", "ur-inst-release-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	binary := filepath.Join(dir, "ur")
	if err := os.WriteFile(binary, program.Ur, 0o755); err != nil {
		t.Fatal(err)
	}
	return binary
}

// The release a `ur` is, as it says itself: "" for a build from source.
func inst1Version(ctx context.Context, t testing.TB, binary string) string {
	t.Helper()
	output, err := exec.CommandContext(ctx, binary, "--version").Output()
	version, ok := strings.CutPrefix(string(output), "ur ")
	if err != nil || !ok {
		t.Fatalf("%s names no version: %v %q", binary, err, output)
	}
	return strings.TrimSpace(version)
}

// Dana's network with her phone, her laptop and her vault, opened as configure says too.
func newInst1World(ctx context.Context, t testing.TB, run *userVariantRun, closing *caseClose, home *computetest.FakeHomeArgs, binary string,
	configure ...func(settings *userVariantSettings)) *inst1World {
	t.Helper()
	settings := DefaultInst1Settings()
	variant := DefaultUserVariantSettings(userVariantHosted)
	variant.Laptop = false
	variant.TerminalTimeout = settings.CommandTimeout
	variant.Configure = append(variant.Configure, closing.join)
	for _, each := range configure {
		each(variant)
	}
	self := &inst1World{userVariantWorld: newUserVariantBase(t, variant), Run: run, Closing: closing, Settings: settings}
	openCtx, cancel := self.World.StepContext(ctx, settings.OpenTimeout)
	defer cancel()
	self.SignUp(openCtx, t)
	self.OpenDevices(openCtx, t)
	// ur install files the member's vault where the laptop knows of none, so the phone's stands before the laptop joins
	var version uint64
	self.VaultId, version = awaitMemberVault(openCtx, t, self.Owner)
	self.openLaptop(ctx, t, home, binary)
	self.Laptop.AwaitConfig(openCtx, t, version)
	return self
}

// The vault of device's member once the network's log holds one, and where the log is then. An app that decides its person's
// requests makes the vault when it opens, and a second one would take nothing: a member's vault is the earliest.
func awaitMemberVault(ctx context.Context, t testing.TB, device *sidecart3.T3Device) (sidecar.Id, uint64) {
	t.Helper()
	config := device.Follower().Client()
	var vaultId sidecar.Id
	if err := s5Wait(ctx, func() error {
		if err := config.CatchUp(ctx); err != nil {
			return err
		}
		acl, err := config.State().Acl()
		if err != nil {
			return err
		}
		for _, repoId := range acl.RepoIds() {
			if repo := acl.Repo(repoId); repo.GetKind() == protocol.RepoKind_REPO_KIND_VAULT && bytes.Equal(repo.GetOwnerMemberId(), device.MemberId.Bytes()) {
				vaultId = repoId
				return nil
			}
		}
		return errors.New("no device has made the member's vault")
	}); err != nil {
		t.Fatal(err)
	}
	return vaultId, config.Pin().GetVersion()
}

// A text of Dana's no server may hold, which her phone shows.
func (self *inst1World) Canary(kind string) string {
	return self.World.T3().Net().Capture().CanaryText("inst " + kind)
}

// A text of Dana's that stays in her own files, where neither `ur` nor her phone shows it.
func (self *inst1World) Secret(kind string) string {
	self.Closing.settings.Privacy.UnshownKindReasons["inst "+kind] = "it stays in Dana's own file on her laptop, which no view shows"
	return self.Canary(kind)
}

// Loses the answer of one of the laptop's pushes to evs while it records, or refuses it, on a run with chaos. The function
// it answers counts the fault once the runs arrived.
func (self *inst1World) Disturb(t testing.TB) func() {
	t.Helper()
	return self.DisturbDevice(t, userVariantLaptop)
}

// Disturb for the pushes of the device the front's log names so.
func (self *inst1World) DisturbDevice(t testing.TB, device string) func() {
	t.Helper()
	return self.Run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantPushOf(device))
}

// The case's end: no stand-in ran, the vault holds the sessions the test ran as they arrived and no other run, and the
// checks of the shared close.
func (self *inst1World) Finish(ctx context.Context, t testing.TB) {
	t.Helper()
	if ran, err := self.Laptop.Home.Ran(); err != nil || len(ran) != 0 {
		t.Fatalf("ur ran %d of the harnesses it looked at: %v", len(ran), err)
	}
	runs, err := self.runs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range self.sessions {
		if at := slices.IndexFunc(runs, func(run *inst1Run) bool { return run.RunId == session.RunId }); at < 0 ||
			!slices.Equal(runs[at].Prompts, session.Prompts) || !slices.Equal(runs[at].Notes, session.Notes) || !slices.Equal(runs[at].Tools, session.Tools) ||
			!slices.Equal(runs[at].Observed, session.Observed) || !slices.Equal(runs[at].Harness, session.Harness) {
			t.Errorf("the run %+v did not stay as it arrived", session)
		}
	}

	config := self.Owner.Follower().Client()
	names := map[sidecar.Id]string{self.Owner.Sidecar().Identity().SidecarId: "first device", self.Phone.app.Core().Identity().SidecarId: "phone",
		self.Laptop.Binding.SidecarId: "laptop"}
	maps.Copy(names, self.devices)
	effects, screens := self.Closing.Effects(), self.Closing.Screens()
	for _, name := range names {
		effects.Did("admission", name)
	}
	effects.Read("admission", func(ctx context.Context) ([]string, error) {
		if err := config.CatchUp(ctx); err != nil {
			return nil, err
		}
		keys := []string{}
		for _, id := range config.State().SidecarIds() {
			keys = append(keys, cmp.Or(names[id], id.String()))
		}
		return keys, nil
	})
	byteCount := 0
	for _, session := range self.sessions {
		effects.Did("recorded run", session.key())
		screens.Says("phone", "recorded runs", append(slices.Concat(session.Prompts, session.Notes), session.key()+" "+strings.Join(session.Harness, ","))...)
		for _, prompt := range session.Prompts {
			byteCount += len(prompt)
		}
	}
	effects.Read("recorded run", func(ctx context.Context) ([]string, error) {
		runs, err := self.runs(ctx)
		keys := []string{}
		for _, run := range runs {
			keys = append(keys, run.key())
		}
		return keys, err
	})
	screens.Reads("phone", "recorded runs", func(ctx context.Context) (string, error) {
		runs, err := self.runs(ctx)
		var shown strings.Builder
		for _, run := range runs {
			fmt.Fprintf(&shown, "%s %s\n%s\n", run.key(), strings.Join(run.Harness, ","), strings.Join(slices.Concat(run.Prompts, run.Notes), "\n"))
		}
		return shown.String(), err
	})
	screens.Says("laptop", "ur install", "sealed")
	self.Closing.transferLedger(self.Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.Network.Name, self.Network.Name, int64(byteCount))
	record := self.Closing.authorityRecord("Dana's network", config, names)
	// the phone joins and makes the vault, and then the laptop and what follows it join
	record.Holds("sidecar_admit", "by first device")
	record.Holds("repo_create(vault)", "by phone")
	joined := len(names) - 2
	for _, statement := range self.statements {
		if statement[0] == "sidecar_admit" {
			joined--
		}
	}
	for range joined {
		record.Holds("sidecar_admit", "by first device")
	}
	for _, statement := range self.statements {
		record.Holds(statement[0], statement[1])
	}
	self.Closing.finish(ctx, t)
}

// The laptop: its home, its `ur` and the recorded harnesses.
type inst1Laptop struct {
	*userVariantNative
	Home *computetest.FakeHome
	// <state> of the laptop's instance.
	State string
	// Where Dana works.
	Project string

	programs string
	settings *inst1Settings
	// What Dana saw of each command there.
	screens *sidecartest.CaseScreens
}

// The laptop, a device of Dana's from its first command on. Its home stands before `ur` does.
func (self *inst1World) openLaptop(ctx context.Context, t testing.TB, args *computetest.FakeHomeArgs, binary string) {
	t.Helper()
	args.Root = t.TempDir()
	if args.Layout == "" {
		args.Layout = computetest.FakeHomeLinux
	}
	home, err := computetest.NewFakeHome(args)
	if err != nil {
		t.Fatal(err)
	}
	// a socket's path is short, so the daemon's folder is not below the test's
	dir, err := os.MkdirTemp("", "ur-inst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	environment := append(home.Environ(), "TMPDIR="+dir, "UR_INSTANCE=s5", "XDG_RUNTIME_DIR="+dir, "XDG_STATE_HOME="+dir, "XDG_CONFIG_HOME="+dir, "XDG_CACHE_HOME="+dir,
		"HTTPS_PROXY="+self.Ingress.proxyFor(t, userVariantLaptop), connect.ExtraRootCAFileEnv+"="+self.Ingress.RootPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "no-session-bus"))
	native := &userVariantNative{Name: userVariantLaptop, world: self.userVariantWorld, profile: &s5NativeUr{binary: binary, dir: dir, env: environment, version: inst1Version(ctx, t, binary)}}
	native.Start(ctx, t)
	t.Cleanup(func() { native.close() })
	openCtx, cancel := self.World.StepContext(ctx, self.Settings.OpenTimeout)
	defer cancel()
	native.Binding = enrollUserStartSelectionNetwork(openCtx, t, native.s5NativeUr, self.World, &WorldNetwork{T3Network: self.Network}, "Bearer "+self.Credential)
	approveUserStartSelectionDevice(openCtx, t, self.Owner, native.Binding, self.Network.MemberId())
	native.AwaitStorage(openCtx, t, sidecar.StorageModeHosted)

	self.Laptop = &inst1Laptop{userVariantNative: native, Home: home, State: filepath.Join(dir, "ur", "s5"), Project: filepath.Join(home.Home, "work", "parser"),
		programs: filepath.Join(home.Root, "recorded"), settings: self.Settings, screens: self.Closing.Screens()}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{self.Laptop.Project, self.Laptop.programs} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name := range inst1Programs {
		if err := os.Symlink(executable, filepath.Join(self.Laptop.programs, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// The same laptop in a shell that sets env too.
func (self *inst1Laptop) With(env ...string) *inst1Laptop {
	profile := *self.s5NativeUr
	profile.env = append(slices.Clone(profile.env), env...)
	native := *self.userVariantNative
	native.s5NativeUr = &profile
	laptop := *self
	laptop.userVariantNative = &native
	return &laptop
}

// The same laptop with another release's `ur`.
func (self *inst1Laptop) Running(binary string) *inst1Laptop {
	laptop := self.With()
	laptop.s5NativeUr.binary = binary
	return laptop
}

// A path below the home.
func (self *inst1Laptop) Path(name string) string {
	return filepath.Join(self.Home.Home, filepath.FromSlash(name))
}

// The text of one of the laptop's files, which has to be there.
func (self *inst1Laptop) Read(t testing.TB, name string) string {
	t.Helper()
	body, err := os.ReadFile(self.Path(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// Writes one of the laptop's files, and makes the folders above it.
func (self *inst1Laptop) Write(t testing.TB, name string, body string) {
	t.Helper()
	path := self.Path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every file of the computer by its path below the home, a link's target or its content's hash.
func (self *inst1Laptop) Files(t testing.TB) map[string]string {
	t.Helper()
	found, err := self.Home.Files()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for name, content := range found {
		if relative, err := filepath.Rel(self.Home.Home, filepath.Join(self.Home.Root, name)); err == nil {
			files[filepath.ToSlash(relative)] = content
		}
	}
	return files
}

// The files that differ from before: new, changed or gone.
func (self *inst1Laptop) Changed(t testing.TB, before map[string]string) []string {
	t.Helper()
	after := self.Files(t)
	changed := []string{}
	for name, content := range after {
		if held, ok := before[name]; !ok || held != content {
			changed = append(changed, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}

// The seals of the laptop's harnesses, by name.
func (self *inst1Laptop) Seals(t testing.TB) map[string]*mcp.HarnessSeal {
	t.Helper()
	found, skipped, err := mcp.ReadHarnessSeals(self.State, sidecar.DefaultSidecarSettings().Ingest.HarnessConfigByteCount)
	if err != nil || skipped != 0 {
		t.Fatalf("read the seals: %d skipped, %v", skipped, err)
	}
	seals := map[string]*mcp.HarnessSeal{}
	for _, seal := range found {
		seals[seal.Harness] = seal
	}
	return seals
}

// Fails unless exactly these harnesses are sealed.
func (self *inst1Laptop) CheckSealed(t testing.TB, names ...string) map[string]*mcp.HarnessSeal {
	t.Helper()
	seals := self.Seals(t)
	slices.Sort(names)
	if sealed := slices.Sorted(maps.Keys(seals)); !slices.Equal(sealed, names) {
		t.Fatalf("the sealed harnesses are %v, not %v", sealed, names)
	}
	return seals
}

// Fails unless nothing changed since before and nothing is sealed.
func (self *inst1Laptop) CheckNothingWritten(t testing.TB, before map[string]string) {
	t.Helper()
	if changed := self.Changed(t, before); len(changed) != 0 {
		t.Fatalf("ur wrote before the approval: %v", changed)
	}
	self.CheckSealed(t)
}

// The files a seal names, by their paths below the home.
func (self *inst1Laptop) SealedFiles(t testing.TB, seal *mcp.HarnessSeal) []string {
	t.Helper()
	names := []string{}
	for _, file := range seal.Files {
		name, err := filepath.Rel(self.Home.Home, file.Path)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, filepath.ToSlash(name))
	}
	slices.Sort(names)
	return names
}

// Whether the installed entries are the sealed ones, by the check the daemon taints a run by.
func (self *inst1Laptop) CheckConfig(ctx context.Context, t testing.TB, harness string, changed bool) {
	t.Helper()
	hashes := mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{StateDirectory: self.State, Ingest: sidecar.DefaultSidecarSettings().Ingest})
	if read, err := hashes.Check(ctx, harness, ""); err != nil || read != changed {
		t.Fatalf("%s's configuration reads as changed %t, not %t: %v", harness, read, changed, err)
	}
}

// Runs `ur arguments...` with no terminal, as a script or a job does, and answers its output, its complaints and its
// exit status. Its standard input stays open and silent, so a command that waited for an answer would run out of time.
func (self *inst1Laptop) Script(ctx context.Context, t testing.TB, arguments ...string) (string, string, int) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, self.settings.CommandTimeout)
	defer cancel()
	silent, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	defer hold.Close()
	command := self.command(callCtx, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var output, complaints strings.Builder
	command.Stdin, command.Stdout, command.Stderr = silent, &output, &complaints
	err = command.Run()
	var exit *exec.ExitError
	if callCtx.Err() != nil || err != nil && !errors.As(err, &exit) {
		t.Fatalf("ur %s: %v %v\n%s\n%s", strings.Join(arguments, " "), err, callCtx.Err(), output.String(), complaints.String())
	}
	self.screens.Showed("laptop", "ur "+arguments[0], output.String()+complaints.String())
	return output.String(), complaints.String(), command.ProcessState.ExitCode()
}

// Runs one session of a recorded harness in Dana's project. It fails the case where the harness could not run.
func (self *inst1Laptop) Session(ctx context.Context, t testing.TB, name string, script *inst1Script) *inst1Report {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, self.settings.SessionTimeout)
	defer cancel()
	text, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(callCtx, filepath.Join(self.programs, name))
	command.Env, command.Dir = append(slices.Clone(self.env), inst1SessionEnv+"="+string(text)), self.Project
	var complaints strings.Builder
	command.Stderr = &complaints
	output, err := command.Output()
	report := &inst1Report{}
	if err == nil {
		err = json.Unmarshal(output, report)
	}
	if err != nil || report.Error != "" {
		t.Fatalf("the recorded %s session: %v %s\n%s", name, err, report.Error, complaints.String())
	}
	return report
}

// A new session of name's with one prompt and one call of ur's.
func (self *inst1World) NewScript(name string) *inst1Script {
	return &inst1Script{SessionId: server.NewId().String(), Prompt: "Split the parser " + self.Canary("prompt "+name), Tool: "evs_repos"}
}

// NewScript with a call that writes: a note on the session's own run, which ur's server records itself, in the run its
// MCP session is bound to.
func (self *inst1World) NewNoteScript(name string) *inst1Script {
	script := self.NewScript(name)
	script.Tool, script.note = "record_append", "The parser splits at a token's end "+self.Canary("note "+name)
	script.Args = map[string]any{"kind": "note", "text": script.note}
	return script
}

// NewScript for a session whose hooks do not run, so nobody tells ur its prompt.
func (self *inst1World) NewSilentScript(name string) *inst1Script {
	script := self.NewScript("silent " + name)
	self.Closing.settings.Privacy.UnshownKindReasons["inst prompt silent "+name] = "no hook ran in its session, so ur never had it"
	return script
}

// The gap of a run whose harness no longer holds what `ur` sealed.
const inst1GapConfigChanged = string(sidecar.RecordCoverageGapConfigChanged)

// One run as the phone's verified record holds it.
type inst1Run struct {
	RunId      sidecar.Id
	Harness    []string
	SessionIds []string
	Prompts    []string
	Notes      []string
	// The hook events but those that end a call, the calls the hooks told, and the calls ur's server saw.
	Events   []string
	Tools    []string
	Observed []string
	// When the first of its hook events was written, by the clock of the device that took it.
	FirstEventMillis int64
	// The harnesses, sources and gaps of its coverage entries.
	Covered []string
	Sources []string
	Gaps    []string
	// The hashes of the installed entries its context entries name, in hex.
	Configs []string
}

// What names a run: its session where a hook told it, or the run itself.
func (self *inst1Run) key() string {
	if 0 < len(self.SessionIds) {
		return strings.Join(self.SessionIds, ",")
	}
	return self.RunId.String()
}

// Every run of the vault, each entry verified on the phone and signed by the laptop or by one of the case's writers.
func (self *inst1World) runs(ctx context.Context) ([]*inst1Run, error) {
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		return nil, err
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, self.VaultId); err != nil {
		return nil, fmt.Errorf("read Dana's vault on the phone: %w", err)
	}
	runs := []*inst1Run{}
	for _, entry := range reader.Entries(self.VaultId) {
		header := entry.Header.Header
		if len(header.GetRunId()) == 0 {
			continue
		}
		runId, err := sidecar.IdFromBytes(header.GetRunId())
		if err != nil {
			return nil, err
		}
		writerId, err := sidecar.IdFromBytes(header.GetWriterSidecarId())
		if err == nil && self.devices[writerId] != "" && !self.writers[writerId] || self.erased[entry.EntryId] && entry.State == sidecar.RecordEntryErased {
			// another device's run, or one of the laptop's entries as Dana left it
			continue
		}
		// a phone fetches the text of a session of ur's own once it opens the session, and has verified its header here: a
		// message's, and that of a part too large to ride in the message's own entry (DESIGN-COMPUTE 24.4, 24.5)
		ofSession := entry.Kind() == sidecar.RecordKindSessionEntry || entry.Kind() == sidecar.RecordKindSessionBlob
		stands := entry.State == sidecar.RecordEntryLive || entry.State == sidecar.RecordEntryDeferred && ofSession
		if err != nil || writerId != self.Laptop.Binding.SidecarId && !self.writers[writerId] || !stands || entry.BodyInvalid || len(entry.SignedBytes) == 0 {
			return nil, fmt.Errorf("a %s of run %s is not a live entry of the laptop's: writer %s, state %s, invalid %t, %v", entry.Kind(), runId, writerId, entry.State, entry.BodyInvalid, err)
		}
		at := slices.IndexFunc(runs, func(run *inst1Run) bool { return run.RunId == runId })
		if at < 0 {
			at, runs = len(runs), append(runs, &inst1Run{RunId: runId})
		}
		run := runs[at]
		add := func(values *[]string, more ...string) {
			for _, value := range more {
				if value != "" && !slices.Contains(*values, value) {
					*values = append(*values, value)
				}
			}
		}
		switch entry.Kind() {
		case sidecar.RecordKindSessionEntry, sidecar.RecordKindSessionBlob:
			// ur keeps its own sessions this way, and one that nobody asked anything has no other entry
			add(&run.Harness, sidecar.HarnessRunHarnessName)
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			add(&run.Harness, body.GetHarness())
			add(&run.SessionIds, body.GetSessionIds()...)
			run.Prompts = append(run.Prompts, body.GetPrompts()...)
			add(&run.Configs, hex.EncodeToString(body.GetConfigSha256()))
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			if sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				run.Observed = append(run.Observed, body.GetToolName())
			} else {
				run.Tools = append(run.Tools, body.GetToolName())
			}
		case sidecar.RecordKindHookEvent:
			body := &protocol.HookEventBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			run.Events = append(run.Events, body.GetEvent())
			if millis := header.GetTimeMillis(); run.FirstEventMillis == 0 || millis < run.FirstEventMillis {
				run.FirstEventMillis = millis
			}
		case sidecar.RecordKindNote:
			body := &protocol.CoordinationBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			run.Notes = append(run.Notes, body.GetText())
		case sidecar.RecordKindCoverage:
			body := &protocol.Coverage{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			add(&run.Covered, body.GetHarness())
			add(&run.Sources, body.GetSources()...)
			for _, gap := range body.GetGaps() {
				code, _, valid := sidecar.RecordCoverageGapParse(gap)
				if !valid {
					return nil, fmt.Errorf("a coverage gap has no code: %q", gap)
				}
				add(&run.Gaps, string(code))
			}
		}
	}
	return runs, nil
}

// The one run of a session once the phone reads it whole: its harness, its prompt, its call and its hook events, each
// once. A call has one entry, the hook's, or ur's server's where the call writes (RECORD.md section 6.3), so that one's
// run shows which run the MCP session is bound to.
func (self *inst1World) AwaitRun(ctx context.Context, t testing.TB, harness string, script *inst1Script) *inst1Run {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	notes, told, observed := []string{}, []string{"ur/" + script.Tool}, []string{}
	if script.note != "" {
		notes, told, observed = []string{script.note}, observed, told
	}
	var found *inst1Run
	var last error
	if err := s5Wait(waitCtx, func() (err error) {
		runs, err := self.runs(waitCtx)
		if waitCtx.Err() != nil {
			// the read the deadline cut short says less than the one before it
			return last
		}
		defer func() { last = err }()
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(run *inst1Run) bool {
			return !slices.Contains(run.SessionIds, script.SessionId) && !slices.Contains(run.Prompts, script.Prompt)
		})
		if len(runs) != 1 {
			return fmt.Errorf("the session has %d runs", len(runs))
		}
		found = runs[0]
		if !slices.Equal(found.Tools, told) || !slices.Equal(found.Harness, []string{harness}) || !slices.Equal(found.Prompts, []string{script.Prompt}) ||
			!slices.Equal(found.Notes, notes) || !slices.Equal(found.Observed, observed) || script.events != nil && !slices.Equal(found.Events, script.events) {
			return fmt.Errorf("the phone reads %+v", found)
		}
		// Grok Build tells no hook its session ended, so its coverage waits for the run to fall idle
		covered := slices.Equal(found.Covered, []string{harness}) && slices.Contains(found.Sources, sidecar.RecordCoverageSourceHooks)
		if !covered && (harness != inst1Grok || len(found.Covered) != 0) {
			return fmt.Errorf("the phone reads the coverage of %+v", found)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s session %s did not reach the phone whole: %v\n%s", harness, script.SessionId, err, self.recentCalls(userVariantLaptop))
	}
	self.sessions = append(self.sessions, found)
	return found
}

// The keys of the checklist, as a terminal sends them.
const (
	inst1KeyUp     = "\x1b[A"
	inst1KeyDown   = "\x1b[B"
	inst1KeySpace  = " "
	inst1KeyEnter  = "\r"
	inst1KeyEscape = "\x1b"
	inst1KeyCtrlC  = "\x03"
)

// One row of a checklist as it is drawn.
type inst1Row struct {
	Name    string
	Label   string
	Current bool
	Checked bool
}

// A row of a checklist, as either of its forms draws it.
var inst1RowLine = regexp.MustCompile(`(?m)^(> |  |\d+ )\[(x| )\] (\S+) +(.*)$`)

// A preview's line for a skill file: its path, its size and what the install does to it.
var inst1SkillLine = regexp.MustCompile(`(?m)^(/\S+) · (\d+) bytes · (\w+)$`)

// The rows a checklist's frame draws.
func inst1Rows(screen string) []inst1Row {
	rows := []inst1Row{}
	for _, line := range inst1RowLine.FindAllStringSubmatch(screen, -1) {
		rows = append(rows, inst1Row{Name: line[3], Label: line[4], Current: line[1] == "> ", Checked: line[2] == "x"})
	}
	return rows
}

// The names of the rows that are checked.
func inst1CheckedRows(rows []inst1Row) []string {
	names := []string{}
	for _, row := range rows {
		if row.Checked {
			names = append(names, row.Name)
		}
	}
	return names
}

// A command of the laptop's `ur` at a terminal Dana types at, key by key where it reads keys.
type inst1Terminal struct {
	*userVariantTerminal
	// Dana saw everything it showed by its end.
	ended func(shown string)
}

// Starts `ur` in the project on a terminal of its own, which ends with the test at the latest. The close reads what it
// showed once the command has finished.
func (self *inst1Laptop) Terminal(ctx context.Context, t testing.TB, arguments ...string) *inst1Terminal {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, self.settings.CommandTimeout)
	command := self.command(callCtx, arguments...)
	command.Dir = self.Project
	name := fmt.Sprintf("ur %s on the %s", strings.Join(arguments, " "), self.Name)
	file, err := pty.StartWithSize(command, &pty.Winsize{Rows: self.settings.Rows, Cols: self.settings.Columns})
	if err != nil {
		cancel()
		t.Fatalf("run %s: %v", name, err)
	}
	terminal := &userVariantTerminal{t: t, name: name, ctx: callCtx, command: command, file: file, done: make(chan struct{}), changed: make(chan struct{}, 1)}
	go terminal.read()
	t.Cleanup(func() {
		cancel()
		<-terminal.done
	})
	return &inst1Terminal{userVariantTerminal: terminal, ended: func(shown string) { self.screens.Showed("laptop", "ur "+arguments[0], shown) }}
}

// Sends keys as they are.
func (self *inst1Terminal) Press(keys string) {
	self.t.Helper()
	if _, err := self.file.WriteString(keys); err != nil {
		self.t.Fatalf("%s: press a key: %v\n%s", self.name, err, self.screen())
	}
}

// What the terminal shows since it was last cleared, and how often it was.
func (self *inst1Terminal) frame() (string, int) {
	frames := strings.Split(strings.ReplaceAll(self.screen(), "\r\n", "\n"), "\x1b[H\x1b[2J")
	return frames[len(frames)-1], len(frames) - 1
}

// The rows of a whole frame of the checklist, once they are as check says.
func (self *inst1Terminal) AwaitRows(what string, check func(rows []inst1Row, frames int) bool) []inst1Row {
	self.t.Helper()
	for {
		frame, frames := self.frame()
		if rows := inst1Rows(frame); strings.HasSuffix(frame, "Esc cancel") && check(rows, frames) {
			return rows
		}
		select {
		case <-self.changed:
		case <-self.done:
			self.t.Fatalf("%s ended before the checklist showed %s: %v\n%s", self.name, what, self.waitErr, self.screen())
		case <-self.ctx.Done():
			self.t.Fatalf("%s: the checklist did not show %s: %v\n%s", self.name, what, self.ctx.Err(), self.screen())
		}
	}
}

// Presses one key and waits for the checklist it leaves: the row it stands on and the rows checked.
func (self *inst1Terminal) PressTo(key string, current string, checked ...string) {
	self.t.Helper()
	_, before := self.frame()
	self.Press(key)
	self.AwaitRows(fmt.Sprintf("%s with %v checked", current, checked), func(rows []inst1Row, frames int) bool {
		at := slices.IndexFunc(rows, func(row inst1Row) bool { return row.Current })
		return before < frames && 0 <= at && rows[at].Name == current && slices.Equal(inst1CheckedRows(rows), checked)
	})
}

// Changes the terminal's size, as dragging its window does.
func (self *inst1Terminal) Resize(rows uint16, columns uint16) {
	self.t.Helper()
	if err := pty.Setsize(self.file, &pty.Winsize{Rows: rows, Cols: columns}); err != nil {
		self.t.Fatal(err)
	}
}

// What each thread of the command waits in and how often it ran, "" while one runs or a signal waits for it.
func (self *inst1Terminal) resting() string {
	threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/status", self.command.Process.Pid))
	if err != nil || len(threads) == 0 {
		self.t.Fatalf("%s has no threads: %v\n%s", self.name, err, self.screen())
	}
	var rest strings.Builder
	for _, thread := range threads {
		body, err := os.ReadFile(thread)
		if err != nil {
			// it ended meanwhile
			return ""
		}
		for line := range strings.Lines(string(body)) {
			name, value, _ := strings.Cut(line, ":")
			value = strings.TrimSpace(value)
			switch name {
			case "State":
				if !strings.HasPrefix(value, "S") {
					return ""
				}
			case "SigPnd", "ShdPnd":
				if strings.Trim(value, "0") != "" {
					return ""
				}
			case "voluntary_ctxt_switches", "nonvoluntary_ctxt_switches":
				fmt.Fprintf(&rest, "%s %s\n", filepath.Base(filepath.Dir(thread)), value)
			}
		}
	}
	return rest.String()
}

// Waits until no thread of the command ran between two looks, having run at all since before.
func (self *inst1Terminal) awaitRest(before string) string {
	self.t.Helper()
	last := ""
	if err := s5Wait(self.ctx, func() error {
		rest := self.resting()
		still := rest != "" && rest == last && rest != before
		last = rest
		if !still {
			return errors.New("it still runs")
		}
		return nil
	}); err != nil {
		self.t.Fatalf("%s did not come to rest: %v\n%s", self.name, err, self.screen())
	}
	return last
}

// Types Ctrl-C at a command that waits, and answers once the command has taken the interrupt and waits again.
func (self *inst1Terminal) Interrupt() {
	self.t.Helper()
	before := self.awaitRest("")
	self.Press(inst1KeyCtrlC)
	self.awaitRest(before)
}

// Holds the terminal's output, or lets it go on. While it is held a command that prints waits, as at a terminal that
// is scrolled back; what is typed still arrives.
func (self *inst1Terminal) Hold(held bool) {
	self.t.Helper()
	// Fd would take the file off the poller its reader waits on
	raw, err := self.file.SyscallConn()
	if err != nil {
		self.t.Fatal(err)
	}
	number, numberErr := 0, error(nil)
	if err := raw.Control(func(fd uintptr) { number, numberErr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN) }); err != nil || numberErr != nil {
		self.t.Fatalf("%s: the terminal has no number: %v %v", self.name, err, numberErr)
	}
	screen, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		self.t.Fatal(err)
	}
	defer screen.Close()
	action := unix.TCOON
	if held {
		action = unix.TCOOFF
	}
	if err := unix.IoctlSetInt(int(screen.Fd()), unix.TCXONC, action); err != nil {
		self.t.Fatal(err)
	}
}

// Waits for the command to end with status, and answers what it showed after the last Await.
func (self *inst1Terminal) Exit(status int) string {
	self.t.Helper()
	words, _ := self.End()
	self.ended(self.screen())
	if code := self.command.ProcessState.ExitCode(); code != status {
		self.t.Fatalf("%s ended with %d, not %d: %v\n%s", self.name, code, status, self.waitErr, self.screen())
	}
	return strings.ReplaceAll(words, "\r\n", "\n")
}

// Await's text as Dana reads it: a line's end is plain, and leaving the checklist's screen puts her back at the start
// of a line.
func (self *inst1Terminal) Shown(text string) string {
	self.t.Helper()
	return strings.NewReplacer("\r\n", "\n", "\x1b[?1049l", "\n").Replace(self.Await(text))
}

// Runs `ur install names...` with Dana's yes, and answers all it showed.
func (self *inst1Laptop) Install(ctx context.Context, t testing.TB, names ...string) string {
	t.Helper()
	terminal := self.Terminal(ctx, t, append([]string{"install"}, names...)...)
	shown := terminal.Shown("[y/N] ")
	terminal.Answer("y")
	return shown + terminal.Exit(0)
}

// Takes ur out of the harnesses again, and leaves none of its entries.
func (self *inst1Laptop) Uninstall(ctx context.Context, t testing.TB, names ...string) {
	t.Helper()
	terminal := self.Terminal(ctx, t, append([]string{"uninstall"}, names...)...)
	terminal.Await("[y/N] ")
	terminal.Answer("y")
	terminal.Exit(0)
	for name := range self.Seals(t) {
		if slices.Contains(names, name) {
			t.Fatalf("%s is still sealed after ur uninstall", name)
		}
	}
}

// The checklist's rows once it is open with every named harness checked, Dana standing on the first row.
func (self *inst1Terminal) AwaitChecklist(checked ...string) []inst1Row {
	self.t.Helper()
	return self.AwaitRows(fmt.Sprintf("%v checked", checked), func(rows []inst1Row, frames int) bool {
		return 0 < len(rows) && rows[0].Current && slices.Equal(inst1CheckedRows(rows), checked)
	})
}
