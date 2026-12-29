//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Dana's computers as INST-9, INST-10, INST-12 and INST-13 find them: a fixture home (computetest.FakeHome) with the harnesses a case
// names, the stock `ur` on its PATH and no daemon, so the commands she types start their own, as on a computer fresh
// out of its box. Her browser is a stand-in for xdg-open that keeps the address `ur` gave it, and the case answers the
// consent page there as she would. claude and codex are recorded harnesses (user_fl_harness_process_test.go).

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst7ConsentPrompt = "Approve only if the page shows this code:\r\n\r\n"
	inst7YesOrNo       = "[y/N] "
	// What the shared close counts of the laptop's sessions, and what Dana reads of them on her phone.
	inst7RunEffect = "recorded run"
	inst7RunView   = "recorded runs"
	inst7NotesKind = "what Dana told her harnesses"
)

// Where a harness reads what a person tells it for every project, under her home.
var inst7Notes = map[string]string{userFlClaude: ".claude/CLAUDE.md", userFlCodex: ".codex/AGENTS.md"}

// Dana's world: her hosted network with her phone in it, and her vault, which every recorded run lands in.
type inst7World struct {
	*userVariantWorld
	privacy *userVariantPrivacy
	closing *caseClose
	vaultId sidecar.Id
	// her laptop, nil in a case without one
	laptop *inst7Laptop
	// the scheduled run, which counts the fault a chaos run adds
	run *userVariantRun
	// what she told her harnesses, in files of her own that no server may hold
	notes string
	// the bytes of the prompts her runs hold, the least evs drew for them
	recordedByteCount int64
	// the computers a person signed in with `ur`, each by an auth key of its own that api keeps in its answer. An
	// invitation's key is in the first answer to its acceptance and kept nowhere (DESIGN 7.5), so that sign-in isn't one.
	signInCount int
	// what the case did on another network than hers
	others []*caseNetwork
}

// Runs one case over Dana's phone, up to the shared close. The case adds the laptops.
func runInst7World(t *testing.T, name string, run func(ctx context.Context, t testing.TB, world *inst7World)) {
	t.Helper()
	// the close's findings withhold the qualification
	qualification := newUserVariantRun(t, name, "default")
	closing := newCaseClose(t, name, nil)
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the world closes before the stores go, since the close reads the ledger then
		t := &inst1Scope{TB: outer}
		defer t.close()
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Laptop = false
		world := &inst7World{userVariantWorld: newUserVariantBase(t, settings), run: qualification, privacy: privacy, closing: closing}
		closing.settings.Privacy.UnshownKindReasons[inst7NotesKind] = "it stays in Dana's own files on her laptop, which no view shows"
		world.notes = privacy.Canary(inst7NotesKind)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		world.vaultId = awaitWorldMemberVault(ctx, t, world.Owner.Follower(), world.Network.MemberId())
		run(ctx, t, world)
		privacy.Check(ctx, t)
		world.finish(ctx, t)
	})
	qualification.Complete()
}

// Disturbs the next call Dana's laptop makes to the vault host on a chaos run, while it joins her network, up to the call
// of the func it returns.
func (self *inst7World) disturb(t testing.TB) (over func()) {
	t.Helper()
	return self.run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: self.laptop.Name, Service: "evs"})
}

// disturb while the laptop records a session: the next push of what it recorded.
func (self *inst7World) disturbRecord(t testing.TB) (over func()) {
	t.Helper()
	return self.run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantPushOf(self.laptop.Name))
}

// Dana's own laptop, the one device of her network the case adds. Its harnesses hold what she told them.
func (self *inst7World) newLaptop(t testing.TB, harnesses ...*computetest.FakeHomeHarness) *inst7Laptop {
	t.Helper()
	laptop := newInst7Laptop(t, self.userVariantWorld, "laptop", harnesses...)
	for _, harness := range harnesses {
		path := filepath.Join(laptop.home.Home, inst7Notes[harness.Name])
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("Answer me in short sentences. "+self.notes+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	self.laptop = laptop
	self.signInCount += 1
	return laptop
}

// Holds api to one kept auth key for each of signInCount sign-ins and to no other. Every case's close holds each of them
// to one that admits nobody by now (case_close_auth_key_test.go).
func expectInst7KeptAuthKeys(ctx context.Context, t testing.TB, signInCount int) {
	t.Helper()
	if kept, err := caseKeptAuthKeyCount(ctx); err != nil || kept != signInCount {
		t.Fatalf("api keeps the answers of %d auth keys for %d sign-ins: %v", kept, signInCount, err)
	}
}

// Tells the shared close what the case did, and runs it: the devices admitted and by whom, each session once in Dana's
// vault as her phone reads it, and what evs drew for them.
func (self *inst7World) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	deviceNames := map[sidecar.Id]string{self.Owner.Sidecar().Identity().SidecarId: "first device", self.Phone.app.Core().Identity().SidecarId: "phone"}
	statements := []string{"sidecar_admit by first device", "repo_create(vault) by phone"}
	runs := map[string]*inst7Run{}
	if self.laptop != nil {
		deviceNames[self.laptop.Binding.SidecarId] = "laptop"
		statements = append(statements, "sidecar_admit by phone")
		var err error
		if runs, err = self.runs(ctx, t, self.laptop); err != nil {
			t.Fatalf("read Dana's vault on her phone: %v", err)
		}
	}
	var shown strings.Builder
	for _, sessionId := range slices.Sorted(maps.Keys(runs)) {
		fmt.Fprintf(&shown, "%s\n%s\n", sessionId, strings.Join(runs[sessionId].prompts, "\n"))
	}
	if 0 < len(runs) {
		self.closing.Effects().Read(inst7RunEffect, func(ctx context.Context) ([]string, error) { return slices.Collect(maps.Keys(runs)), nil })
		self.closing.Screens().Showed("phone", inst7RunView, shown.String())
	}
	dana := &caseNetwork{
		network: self.Network, client: self.Owner.Follower().Client(), deviceNames: deviceNames,
		statements: statements,
		// a network's own repos draw a little where the case records nothing
		draws: map[string]int64{sidecar.QuotaMeterEvs: max(1, self.recordedByteCount)},
	}
	self.closing.expect(append([]*caseNetwork{dana}, self.others...)...)
	expectInst7KeptAuthKeys(ctx, t, self.signInCount)
	self.closing.finish(ctx, t)
}

// One computer of Dana's.
type inst7Laptop struct {
	*userVariantNative
	home   *computetest.FakeHome
	vendor *userFlVendorApi
	// where the browser stand-in keeps the address it was given
	address string
	// the folder ur keeps its state under, dir but where the case gives the laptop a disk of its own
	state string
}

// A computer with harnesses on it and `ur` installed, nobody signed in and no daemon running.
func newInst7Laptop(t testing.TB, world *userVariantWorld, name string, harnesses ...*computetest.FakeHomeHarness) *inst7Laptop {
	t.Helper()
	// a control socket's path has to stay short
	dir, err := os.MkdirTemp("", "ur-inst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeLinux, Root: root,
		Path: []string{"/usr/bin", "/bin"}, Harnesses: harnesses})
	if err != nil {
		t.Fatal(err)
	}
	laptop := &inst7Laptop{home: home, vendor: newUserFlVendorApi(t), address: filepath.Join(dir, "browser")}
	recorded, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for harness := range userFlHarnessClients {
		for _, found := range home.Programs[harness] {
			program, err := filepath.EvalSymlinks(found)
			if err == nil {
				err = os.Remove(program)
			}
			if err == nil {
				err = os.Symlink(recorded, program)
			}
			if err != nil {
				t.Fatalf("put the recorded %s on the %s: %v", harness, name, err)
			}
		}
	}
	if err := os.Symlink(world.binary, filepath.Join(home.Bin, "ur")); err != nil {
		t.Fatal(err)
	}
	browser := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$1\" > '%s.part' && mv '%s.part' '%s'\n", laptop.address, laptop.address, laptop.address)
	if err := os.WriteFile(filepath.Join(home.Bin, "xdg-open"), []byte(browser), 0o755); err != nil {
		t.Fatal(err)
	}
	// what ur keeps, on a disk of its own where the case names one: programs run from the other folder alone
	state := dir
	if parent := world.Settings.NativeParents[name]; parent != "" {
		if state, err = os.MkdirTemp(parent, "ur-state-"); err != nil {
			t.Fatal(err)
		}
	}
	laptop.state = state
	profile := &s5NativeUr{binary: world.binary, dir: dir, done: make(chan struct{}), stop: func() {}, env: append(home.Environ(),
		"TERM=dumb", "TMPDIR="+dir, "UR_INSTANCE=s5",
		// she sits at a desktop, where ur opens her browser: with no display it would show a code to type elsewhere
		"DISPLAY=:0",
		"XDG_RUNTIME_DIR="+dir, "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "XDG_CACHE_HOME="+dir,
		"HTTPS_PROXY="+world.Ingress.proxyFor(t, name), connect.ExtraRootCAFileEnv+"="+world.Ingress.RootPath,
		// the login is an OAuth client of its own, which trusts Go's system roots alone
		"SSL_CERT_FILE="+world.Ingress.RootPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "no-session-bus"),
		"ANTHROPIC_BASE_URL="+laptop.vendor.server.URL+"/anthropic", "OPENAI_BASE_URL="+laptop.vendor.server.URL+"/openai/v1",
	)}
	close(profile.done)
	laptop.userVariantNative = &userVariantNative{s5NativeUr: profile, Name: name, world: world, profile: profile}
	t.Cleanup(func() { laptop.stopDaemons(t) })
	return laptop
}

// The daemons this computer's own commands started, by the runtime folder in their environment, which no other
// process has.
func (self *inst7Laptop) daemons() []int {
	pids := []int{}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		environ, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		command, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if slices.Contains(strings.Split(string(environ), "\x00"), "XDG_RUNTIME_DIR="+self.dir) &&
			slices.Contains(strings.Split(string(command), "\x00"), "daemon") {
			pids = append(pids, pid)
		}
	}
	return pids
}

// Ends them, as shutting the computer down or an idle exit does. Its disk stays.
func (self *inst7Laptop) stopDaemons(t testing.TB) {
	t.Helper()
	for _, pid := range self.daemons() {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		if left := self.daemons(); len(left) != 0 {
			return fmt.Errorf("daemons %v still run", left)
		}
		return nil
	}); err != nil {
		for _, pid := range self.daemons() {
			syscall.Kill(pid, syscall.SIGKILL)
		}
		t.Errorf("stop the %s's daemon: %v", self.Name, err)
	}
}

// Keeps what a command showed Dana for the shared close, which wants says in it.
func (self *inst7Laptop) showed(command, text string, says ...string) {
	screens := caseCloseRunning.Load().Screens()
	screens.Showed(self.Name, command, text)
	screens.Says(self.Name, command, says...)
}

// The same computer with a shell standing in folder.
func (self *inst7Laptop) in(folder string) *inst7Laptop {
	moved, native := *self, *self.s5NativeUr
	native.dir = folder
	moved.userVariantNative = &userVariantNative{s5NativeUr: &native, Name: self.Name, Binding: self.Binding, world: self.world, profile: self.profile}
	return &moved
}

// What a command with no terminal left: its two streams apart, and its exit status.
type inst7Ended struct {
	stdout string
	stderr string
	code   int
}

// Runs `ur arguments...` as a script or a CI job does, with no terminal at all.
func (self *inst7Laptop) script(ctx context.Context, t testing.TB, arguments ...string) *inst7Ended {
	t.Helper()
	wait := self.scriptAside(ctx, t, arguments...)
	return wait()
}

// Starts one while the case goes on, and answers what waits for its end.
func (self *inst7Laptop) scriptAside(ctx context.Context, t testing.TB, arguments ...string) func() *inst7Ended {
	t.Helper()
	command := self.command(ctx, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Start(); err != nil {
		t.Fatalf("run ur %v on the %s: %v", arguments, self.Name, err)
	}
	return func() *inst7Ended {
		t.Helper()
		err := command.Wait()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("ur %v on the %s: %v", arguments, self.Name, err)
		}
		return &inst7Ended{stdout: stdout.String(), stderr: stderr.String(), code: command.ProcessState.ExitCode()}
	}
}

// Dana's answer on the consent page the browser opened, and the browser following the page's redirect back to the
// computer. Answers the code the page shows, which has to be her terminal's.
func (self *inst7Laptop) answerConsent(ctx context.Context, t testing.TB, credential string, approve bool) string {
	t.Helper()
	return answerInst7Consent(ctx, t, self.world, self.Name, self.openedAddress(ctx, t), credential, approve)
}

// The address ur opened the browser on, once.
func (self *inst7Laptop) openedAddress(ctx context.Context, t testing.TB) string {
	t.Helper()
	address := ""
	if err := s5Wait(ctx, func() error {
		data, err := os.ReadFile(self.address)
		address = string(data)
		return err
	}); err != nil {
		t.Fatalf("the %s opened no browser: %v", self.Name, err)
	}
	if err := os.Remove(self.address); err != nil {
		t.Fatal(err)
	}
	return address
}

// Answers the consent page a sign-in opened at address on the computer called name, signed in there as credential's
// person, and follows its redirect back. Answers the code the page shows.
func answerInst7Consent(ctx context.Context, t testing.TB, world *userVariantWorld, name string, address string, credential string, approve bool) string {
	t.Helper()
	return answerUserCommandConsent(ctx, t, world, name, address, credential, "/network/auth-keys", approve)
}

// What the consent page opened at address asks api about.
func userCommandConsentRequest(t testing.TB, address string) *oauth.ConsentRequest {
	t.Helper()
	page, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := page.Query()
	return &oauth.ConsentRequest{
		ClientId: query.Get("client_id"), RedirectUri: query.Get("redirect_uri"), ResponseType: query.Get("response_type"),
		Scope: query.Get("scope"), State: query.Get("state"), Resource: query.Get("resource"),
		CodeChallenge: query.Get("code_challenge"), CodeChallengeMethod: query.Get("code_challenge_method"),
		DpopJkt: query.Get("dpop_jkt"), AuthorizationDetails: query.Get("authorization_details"),
	}
}

// Answers the consent page `ur` opened at address on the computer called name for its one command at path, signed in
// there as credential's person, and follows its redirect back. Answers the code the page shows.
func answerUserCommandConsent(ctx context.Context, t testing.TB, world *userVariantWorld, name string, address string, credential string, path string, approve bool) string {
	t.Helper()
	request := userCommandConsentRequest(t, address)
	api := world.World.T3().Api()
	var consent oauth.ConsentResult
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/consent", "Bearer "+credential, request, &consent)
	if consent.AdminCommand == nil || consent.AdminCommand.Path != path || consent.AdminCommand.ConsentCode == "" {
		t.Fatalf("the page shows another command than the %s's %s: %+v", name, path, consent.AdminCommand)
	}
	callback, err := url.Parse(request.RedirectUri)
	if err != nil {
		t.Fatal(err)
	}
	if approve {
		request.ConsentReceipt = consent.AdminCommand.Receipt
		var result oauth.AuthorizeResult
		site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/authorize", "Bearer "+credential, request, &result)
		if callback, err = url.Parse(result.RedirectUri); err != nil {
			t.Fatal(err)
		}
	} else {
		// a declined page sends the browser back itself, with RFC 9207's issuer
		callback.RawQuery = url.Values{"error": {"access_denied"}, "state": {request.State}, "iss": {consent.Issuer}}.Encode()
	}
	redirect, err := http.NewRequestWithContext(ctx, http.MethodGet, callback.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(redirect)
	if err != nil {
		t.Fatalf("follow the page's redirect to the %s: %v", name, err)
	}
	defer response.Body.Close()
	shown, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || strings.Contains(string(shown), "ur has what it needs") != approve {
		t.Fatalf("the browser's last page on the %s: %s, %s, %v", name, response.Status, shown, err)
	}
	return consent.AdminCommand.ConsentCode
}

// The label api gives the world's network, by which ur and a project's .ur name it.
func inst7Label(ctx context.Context, t testing.TB, world *userVariantWorld) string {
	t.Helper()
	label, err := model.EnsureNetworkLabel(ctx, world.Network.NetworkId, strings.TrimSuffix(world.World.HostsSettings().DnsRoot, "."))
	if err != nil || label == "" {
		t.Fatalf("the network has no label: %q, %v", label, err)
	}
	return label
}

// The person approves the sign-in their terminal shows. Answers what the login said once they were signed in, whose
// last words are that the computer waits and who lets it in, and the safety number between them.
func (self *inst7Laptop) signInWaiting(ctx context.Context, t testing.TB, terminal *userVariantTerminal) (string, string) {
	t.Helper()
	return self.signInWaitingWith(ctx, t, terminal, userTerminalWaitsWay, func() string { return self.answerConsent(ctx, t, self.world.Credential, true) })
}

// signInWaiting with the words that say who lets the computer in, and with what the person does in the browser, which answers
// the code the page shows.
func (self *inst7Laptop) signInWaitingWith(ctx context.Context, t testing.TB, terminal *userVariantTerminal, waitsWay string, approve func() string) (string, string) {
	t.Helper()
	terminal.Await(inst7ConsentPrompt)
	code := strings.TrimSpace(terminal.Await("\r\n\r\n"))
	if page := approve(); page != code {
		t.Fatalf("the page shows the code %q and the %s's terminal %q", page, self.Name, code)
	}
	said := terminal.Await("Signed in to network " + inst7Label(ctx, t, self.world) + " on ")
	said += terminal.Await(strings.ReplaceAll(waitsWay, "\n", "\r\n"))
	self.Binding = readUserStartSelectionBinding(ctx, t, self.s5NativeUr, self.world.Network.NetworkId, self.Name)
	return said, userTerminalSafetyNumber(t, strings.ReplaceAll(said, "\r", ""), userTerminalWaits)
}

// Dana signs in, then her phone admits the computer by the number both show.
func (self *inst7Laptop) signIn(ctx context.Context, t testing.TB, terminal *userVariantTerminal) string {
	t.Helper()
	said, number := self.signInWaiting(ctx, t, terminal)
	request := openUserStart2Request(t, self.world, self.Binding.SidecarId, self.Binding.IdentityPublicKey)
	if request.SafetyNumber != number {
		t.Fatalf("the phone shows %s and the %s %s", request.SafetyNumber, self.Name, number)
	}
	decideUserStart2(ctx, t, self.world, request, sdk.SidecarDecisionApprove)
	return said
}

// `ur login` from the first word to a computer that stands in Dana's network.
func (self *inst7Laptop) login(ctx context.Context, t testing.TB) string {
	t.Helper()
	terminal := self.Terminal(ctx, t, "login")
	said := self.signIn(ctx, t, terminal)
	said += terminal.Finish()
	self.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	return said
}

// Answers a checklist with the rows it checked, then its one preview with yes, before which nothing may be written.
// Answers the checklist and the preview.
func (self *inst7Laptop) approveChecklist(t testing.TB, terminal *userVariantTerminal) (string, string) {
	t.Helper()
	checklist := terminal.Await(inst7RowsEnd)
	files := self.harnessFiles(t)
	terminal.Answer("")
	preview := terminal.Await(inst7YesOrNo)
	if changed := inst7Changed(files, self.harnessFiles(t)); len(changed) != 0 {
		t.Fatalf("%s wrote %v before Dana's yes", terminal.name, changed)
	}
	terminal.Answer("y")
	return checklist, preview
}

// Every file of the home that a harness or `ur` keeps, the sessions a harness writes for itself aside, and every file
// under the instance's harness folder, by path.
func (self *inst7Laptop) harnessFiles(t testing.TB) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range []string{self.home.Home, filepath.Join(self.profile.dir, "ur", "s5", "harness")} {
		if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == filepath.Join(self.home.Home, ".claude", "projects") || path == filepath.Join(self.home.Home, ".codex", "sessions") {
				return filepath.SkipDir
			}
			if entry.IsDir() {
				return nil
			}
			relative, err := filepath.Rel(self.profile.dir, path)
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				files[relative] = "-> " + target
				return err
			}
			data, err := os.ReadFile(path)
			files[relative] = string(data)
			return err
		}); err != nil {
			t.Fatalf("read the %s's files: %v", self.Name, err)
		}
	}
	return files
}

// Opens a recorded harness in folder as Dana types its name, by the program its installer put on the computer.
func (self *inst7Laptop) open(ctx context.Context, t testing.TB, binary, sessionId, folder string, environment ...string) *userFlSession {
	t.Helper()
	if len(self.home.Programs[binary]) == 0 {
		t.Fatalf("the %s has no %s", self.Name, binary)
	}
	laptop := &userFlLaptop{project: folder, cli: &userGatewayCli{executable: self.binary, home: self.home.Home, instance: "s5",
		env: append(slices.Clone(self.env), environment...)}}
	return laptop.openAt(t, ctx, self.home.Programs[binary][0], binary, sessionId)
}

// Makes a project folder in Dana's home.
func (self *inst7Laptop) project(t testing.TB, name string) string {
	t.Helper()
	folder := filepath.Join(self.home.Home, "src", name)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	return folder
}

// What one session's run holds in Dana's record.
type inst7Run struct {
	runId sidecar.Id
	// each shell command the session's agent asked for, in order
	commands []string
	prompts  []string
	// the harness's own transcript lines
	transcript string
	// the run says the harness's configuration changed since ur set it up
	configChanged bool
}

// The runs of one computer in Dana's vault, by session, as her phone reads the signed record.
func (self *inst7World) runs(ctx context.Context, t testing.TB, laptop *inst7Laptop) (map[string]*inst7Run, error) {
	t.Helper()
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		return nil, err
	}
	if _, err := reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
		return nil, err
	}
	byId, sessions := map[string]*inst7Run{}, map[string]*inst7Run{}
	for _, entry := range reader.Entries(self.vaultId) {
		header := entry.Header.Header
		if entry.State != sidecar.RecordEntryLive || !bytes.Equal(header.GetWriterSidecarId(), laptop.Binding.SidecarId.Bytes()) || len(header.GetRunId()) == 0 {
			continue
		}
		if entry.BodyInvalid {
			t.Fatalf("a %s of the %s does not verify on the phone", entry.Kind(), laptop.Name)
		}
		runId, err := sidecar.IdFromBytes(header.GetRunId())
		if err != nil {
			t.Fatal(err)
		}
		run := byId[runId.String()]
		if run == nil {
			run = &inst7Run{runId: runId}
			byId[runId.String()] = run
		}
		read := func(body proto.Message) {
			t.Helper()
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read a %s on the phone: %v", entry.Kind(), err)
			}
		}
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			read(body)
			for _, sessionId := range body.GetSessionIds() {
				if known := sessions[sessionId]; known != nil && known != run {
					t.Fatalf("session %s is recorded as two runs", sessionId)
				}
				sessions[sessionId] = run
			}
			run.prompts = append(run.prompts, body.GetPrompts()...)
		case sidecar.RecordKindHookEvent:
			body := &protocol.HookEventBody{}
			read(body)
			var payload struct {
				ToolName  string `json:"tool_name"`
				ToolInput struct {
					Command string `json:"command"`
				} `json:"tool_input"`
			}
			if body.GetEvent() == "PreToolUse" && json.Unmarshal(body.GetPayload(), &payload) == nil && payload.ToolName == "Bash" {
				run.commands = append(run.commands, payload.ToolInput.Command)
			}
		case sidecar.RecordKindTranscript:
			body := &protocol.TranscriptBody{}
			read(body)
			run.transcript += string(body.GetLines())
		case sidecar.RecordKindCoverage:
			body := &protocol.Coverage{}
			read(body)
			run.configChanged = run.configChanged || slices.ContainsFunc(body.GetGaps(), func(gap string) bool {
				code, _, valid := sidecar.RecordCoverageGapParse(gap)
				return valid && code == sidecar.RecordCoverageGapConfigChanged
			})
		}
	}
	return sessions, nil
}

// Waits until Dana's phone reads the session's run, whole enough for holds, which names what is still missing.
func (self *inst7World) awaitRun(ctx context.Context, t testing.TB, laptop *inst7Laptop, sessionId string, holds func(run *inst7Run) error) *inst7Run {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var found *inst7Run
	if err := s5Wait(ctx, func() error {
		sessions, err := self.runs(ctx, t, laptop)
		if err != nil {
			return err
		}
		found = sessions[sessionId]
		if found == nil {
			return fmt.Errorf("the vault holds %d sessions of the %s, none of them %s", len(sessions), laptop.Name, sessionId)
		}
		return holds(found)
	}); err != nil {
		t.Fatalf("Dana's phone does not read the run of %s: %v\n%s", sessionId, err, self.recentCalls(laptop.Name))
	}
	self.closing.Effects().Did(inst7RunEffect, sessionId)
	self.closing.Screens().Says("phone", inst7RunView, append([]string{sessionId}, found.prompts...)...)
	for _, prompt := range found.prompts {
		self.recordedByteCount += int64(len(prompt))
	}
	return found
}
