//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-7: Claude Code works for Dana on a cloud VM, and its run stands in her record. Her laptop runs the stock `ur`
// (user_inst_laptop_test.go), and there she commits what `ur install claude --project --cloud-key-file` wrote. Each cloud
// session is a VM of its own: a fresh home, a fresh clone, the same `ur` with no daemon, state or account, and every call
// through a proxy that tunnels to the hosts Sidecar publishes and refuses any other. Dana's phone makes a one-use,
// pre-approved auth key for each, which its vendor leaves in the file the commit names; the committed SessionStart hook
// enrolls the VM with it, and the key's Delegation admits the VM with nobody to ask (DESIGN 5.6, 7.8, 7.9). A VM ends with
// its vendor: the stock daemon says no goodbye, and the service reaps its client.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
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
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What bounds the case, its keys and its ports.
type rec7Settings struct {
	CaseTimeout time.Duration
	// How long a VM's auth key lasts, and so the admission it signs.
	KeyLife time.Duration
	// How long Dana lets a session reach a port, and how much longer than the clocks' skew the one lasts whose end the
	// case waits for.
	PortLife      time.Duration
	ShortPortLife time.Duration
	// How often a session asks again for a port, and how long one exchange with it takes at most.
	AskInterval time.Duration
	DialTimeout time.Duration
}

// Long enough for a loaded machine, with one port that ends soon enough to be waited for.
func defaultRec7Settings() *rec7Settings {
	return &rec7Settings{CaseTimeout: 8 * time.Minute, KeyLife: 2 * time.Hour, PortLife: time.Hour, ShortPortLife: 75 * time.Second,
		AskInterval: time.Second, DialTimeout: 15 * time.Second}
}

const (
	// The tag of Dana's cloud sessions.
	rec7Tag = "cloud-coding"
	// What every auth key begins with.
	rec7KeyPrefix = "ur-authkey-"
	// A host nobody publishes.
	rec7Unlisted = "unlisted-cloud.example"
)

// The parser's one constant, as Dana left it and as the cloud session does.
const (
	rec7Before = "package parser\n\nconst Depth = 10\n"
	rec7After  = "package parser\n\nconst Depth = 100\n"
)

// Dana's laptop and phone, her repository, and the VMs her cloud sessions ran on.
type rec7World struct {
	*rec6World
	limits *rec7Settings
	tagId  sidecar.Id
	// Where the vendor leaves a VM's auth key, as the committed hook names it.
	keyFile string
	// A file of Dana's vault that no session has to do with.
	privatePath string
	privateText string
}

// Runs a case from where Dana has all she needs: Claude Code on the laptop, her phone signed in, a file of her vault,
// the tag of the VMs, her address and the committed project. Ends it with the shared close.
func runRec7(t *testing.T, run func(ctx context.Context, t testing.TB, world *rec7World)) {
	t.Helper()
	binary := nativeInst1Ur(t)
	qualification := newUserVariantRun(t, "REC-7", "hosted")
	closing := newCaseClose(t, "REC-7", nil)
	e2eTestEnv().Run(t, func(outer testing.TB) {
		t := &inst1Scope{TB: outer}
		defer t.close()
		home := &computetest.FakeHomeArgs{Path: []string{"/usr/bin", "/bin"}, Harnesses: []*computetest.FakeHomeHarness{
			{Name: "claude", Form: computetest.FakeHomeNative, Version: "2.1.40", Configured: true},
		}}
		world := &rec7World{rec6World: &rec6World{inst1World: newInst1World(t.Context(), t, qualification, closing, home, binary, rec6Phone),
			settings: defaultRec6Settings(), harness: rec6Harnesses(), dana: newCasePerson(closing, "dana", nil)}, limits: defaultRec7Settings()}
		world.devices, world.writers = map[sidecar.Id]string{}, map[sidecar.Id]bool{}
		ctx, cancel := world.World.StepContext(t.Context(), world.limits.CaseTimeout)
		defer cancel()
		world.keepPrivateFile(ctx, t)
		world.tagId = world.declareTag(ctx, t, rec7Tag)
		world.signInPhone(t)
		world.claimAddress(ctx, t)
		world.commitProject(ctx, t)
		run(ctx, t, world)
		world.Finish(ctx, t)
	})
	qualification.Complete()
}

// Dana keeps a file in her vault from her phone, and reads it there.
func (self *rec7World) keepPrivateFile(ctx context.Context, t testing.TB) {
	t.Helper()
	unshown := func(kind string) string {
		self.Closing.settings.Privacy.UnshownKindReasons["inst "+kind] = "the case reads it through the phone's own evs client, not on a view"
		return self.Canary(kind)
	}
	self.privatePath, self.privateText = "plans "+unshown("private name")+".txt", "Dana's own plans "+unshown("private text")+"\n"
	core := self.Phone.app.Core()
	if err := s5Wait(ctx, func() error {
		if !core.GkmRepoKeyHeld(self.VaultId) {
			return errors.New("the phone holds no key of Dana's vault")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	vaultId := userTeam6SdkId(t, self.VaultId)
	s12SdkResult(ctx, t, "write a file of Dana's vault", func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetEvs().Write(vaultId, self.privatePath, []byte(self.privateText), "", callback)
	})
	if read := userFindRead(ctx, t, self.Phone.app.GetEvs(), vaultId, self.privatePath, 0); string(read.Data) != self.privateText {
		t.Fatalf("the phone reads %d bytes of Dana's file, not hers", len(read.Data))
	}
}

// Dana is signed in to the app on her phone, whose Team screen makes a key with her own session.
func (self *userVariantWorld) signInPhone(t testing.TB) {
	t.Helper()
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), self.Ingress.client.ApiUrl, self.Ingress.client.PlatformUrl, strategy)
	if space == nil {
		t.Fatal("Dana's app has no network space")
	}
	userVariantCleanup(t, space.Close)
	space.GetApi().SetByJwt(self.Credential)
	self.Phone.app.Team().SetApi(space.GetApi())
}

// Dana gives her laptop an address of her network, which a forward to one of its ports needs.
func (self *rec7World) claimAddress(ctx context.Context, t testing.TB) {
	t.Helper()
	block := awaitNet1Address(ctx, t, self.Laptop.userVariantNative, "the network's block", func(shown *net1Address) bool { return shown.Block.IsValid() }).Block
	address := net1AddressAt(block, 0x032a).String()
	if words, err := self.Laptop.run(ctx, "tun", "ip", address); err != nil || !strings.Contains(words, "claimed    "+address) {
		t.Fatalf("the laptop claims %s: %v %q", address, err, words)
	}
	self.statements = append(self.statements, [2]string{"bridge_address", "by laptop"})
}

// Dana has `ur` write the project's files for cloud sessions, reads what they will do, and commits them.
func (self *rec7World) commitProject(ctx context.Context, t testing.TB) {
	t.Helper()
	folder, err := os.MkdirTemp("", "ur-rec7-key-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	self.keyFile = filepath.Join(folder, "auth-key")
	project := self.Laptop.Project
	for name, content := range map[string]string{"README.md": "# Parser\n", "parser.go": rec7Before} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inst12Git(ctx, t, project, "init", "--quiet")
	inst12Git(ctx, t, project, "add", "--all")
	inst12Git(ctx, t, project, "commit", "--quiet", "--message", "Start the parser")

	terminal := self.Laptop.Terminal(ctx, t, "install", "claude", "--project", "--cloud-key-file="+self.keyFile)
	shown := terminal.Shown("[y/N] ")
	for _, said := range []string{".claude/settings.json", ".mcp.json", "--token-file", self.keyFile, "--ephemeral"} {
		if !strings.Contains(shown, said) {
			t.Errorf("the install does not show Dana %q before her yes: %q", said, shown)
		}
	}
	terminal.Answer("y")
	terminal.Exit(0)
	inst12Git(ctx, t, project, "add", "--all")
	inst12Git(ctx, t, project, "commit", "--quiet", "--message", "Record the cloud sessions of the parser")
	committed := inst12Git(ctx, t, project, "show", "--format=", "HEAD")
	if !strings.Contains(committed, "+++ b/.claude/settings.json") || !strings.Contains(committed, "+++ b/.mcp.json") || !strings.Contains(committed, "connect --token-file") {
		t.Fatalf("the commit holds no hook that enrolls a cloud session: %q", committed)
	}
	if strings.Contains(committed, rec7KeyPrefix) {
		t.Fatalf("the commit holds an auth key: %q", committed)
	}
}

// One VM of the vendor's, and Claude Code's session on it.
type rec7Vm struct {
	*inst1Laptop
	proxy string
	// The client-only half of the VM's auth key, which goes to no server.
	bundle string
	window *rec6Window
	// What the daemon that startDaemon started says to its stderr, nil for one that the VM's hook started.
	words *os.File
	// Closed once that daemon has ended, with daemonEnd saying how.
	daemonEnded chan struct{}
	daemonEnd   string
}

// A VM as its vendor starts it for a session: Claude Code, git, `ur` and a fresh clone of Dana's repository, the auth key
// in its file, and no way out but the proxy.
func (self *rec7World) openVm(ctx context.Context, t testing.TB, name string) *rec7Vm {
	t.Helper()
	home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeLinux, Root: t.TempDir(), Path: []string{"/usr/bin", "/bin"},
		Harnesses: []*computetest.FakeHomeHarness{{Name: "claude", Form: computetest.FakeHomeNative, Version: "2.1.40"}}})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "ur-rec7-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	proxy := self.Ingress.proxyFor(t, name)
	profile := &s5NativeUr{binary: self.Laptop.profile.binary, version: self.Laptop.profile.version, dir: dir, env: append(home.Environ(), "TMPDIR="+dir, "UR_INSTANCE=s5",
		"XDG_RUNTIME_DIR="+dir, "XDG_STATE_HOME="+dir, "XDG_CONFIG_HOME="+dir, "XDG_CACHE_HOME="+dir, "HTTPS_PROXY="+proxy,
		connect.ExtraRootCAFileEnv+"="+self.Ingress.RootPath, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "no-session-bus"))}
	vm := &rec7Vm{proxy: proxy, inst1Laptop: &inst1Laptop{
		userVariantNative: &userVariantNative{s5NativeUr: profile, Name: name, world: self.userVariantWorld, profile: profile},
		Home:              home, State: filepath.Join(dir, "ur", "s5"), Project: filepath.Join(home.Home, "work", "parser"),
		programs: filepath.Join(home.Root, "recorded"), settings: self.Settings, screens: self.Closing.Screens(),
	}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the last calls of %s:\n%s", name, self.recentCalls(name))
			// nobody reads the stderr of a daemon that a hook started, so its own log says how it ended: one that names no
			// end crashed or was killed (cli/daemon_log_file.go)
			t.Logf("the last lines of its daemon's log:\n%s", vm.recentDaemonLog())
			t.Logf("what its daemon said to nobody:\n%s", vm.recentDaemonWords())
		}
		vm.kill(t)
		if vm.words != nil {
			vm.words.Close()
		}
	})
	for _, folder := range []string{filepath.Dir(vm.Project), vm.programs} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(vm.programs, "claude")); err != nil {
		t.Fatal(err)
	}
	inst12Git(ctx, t, filepath.Dir(vm.Project), "clone", "--quiet", "--no-hardlinks", "--", self.Laptop.Project, vm.Project)
	vm.Write(t, ".gitconfig", "[user]\n\tname = Dana's cloud session\n\temail = cloud@mail.example\n")

	vm.bundle = self.leaveKey(ctx, t, name)
	return vm
}

// The last lines that the daemon of the VM's sessions kept in its state, for a failure's message.
func (self *rec7Vm) recentDaemonLog() string {
	kept, err := os.ReadFile(filepath.Join(self.State, "log", "ur.log"))
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimSpace(string(kept)), "\n")
	return strings.Join(lines[max(0, len(lines)-60):], "\n")
}

// Starts the daemon that the VM's first ur would start (cli.spawnDetachedDaemon), to keep what it says and how it ends. One
// that a hook's ur starts has /dev/null for its stderr, and an ephemeral one keeps no log either, so a crash leaves no word
// of why. The first VM's is its hook's own.
func (self *rec7Vm) startDaemon(ctx context.Context, t testing.TB) {
	t.Helper()
	words, err := os.Create(filepath.Join(t.TempDir(), "daemon-words"))
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(self.profile.binary, "daemon", "--instance", "s5", "--auto-spawned", "--ephemeral")
	daemon.Dir, daemon.Env, daemon.Stderr = self.Project, sidecar.EnvironmentWithoutAgentMarks(self.profile.env), words
	daemon.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := daemon.Start(); err != nil {
		words.Close()
		t.Fatal(err)
	}
	self.words, self.daemonEnded = words, make(chan struct{})
	go func() {
		defer close(self.daemonEnded)
		err := daemon.Wait()
		self.daemonEnd = fmt.Sprintf("it ended at %s: %v", time.Now().UTC().Format(time.StampMilli), err)
	}()
	readyCtx, cancel := context.WithTimeout(ctx, self.settings.CommandTimeout)
	defer cancel()
	if err := s5Wait(readyCtx, func() error {
		client, err := sidecar.DialDaemon(readyCtx, filepath.Join(self.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
			UrLocal: 1, Version: cmp.Or(self.profile.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: self.Project,
		})
		if err != nil {
			return err
		}
		return client.Close()
	}); err != nil {
		t.Fatalf("the daemon of %s does not answer: %v\n%s", self.Name, err, self.recentDaemonWords())
	}
}

// How the daemon that startDaemon started ended, and its words from its crash on, or its last ones where it names none.
func (self *rec7Vm) recentDaemonWords() string {
	if self.words == nil {
		return "nothing was kept"
	}
	end := "it still runs"
	select {
	case <-self.daemonEnded:
		end = self.daemonEnd
	default:
	}
	info, err := self.words.Stat()
	if err != nil {
		return err.Error()
	}
	said, err := io.ReadAll(io.NewSectionReader(self.words, 0, info.Size()))
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimSpace(string(said)), "\n")
	crash := slices.IndexFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") || strings.HasPrefix(line, "SIG")
	})
	if crash < 0 {
		return end + "\n" + strings.Join(lines[max(0, len(lines)-60):], "\n")
	}
	return end + "\n" + strings.Join(lines[max(0, crash-20):min(len(lines), crash+120)], "\n")
}

// Dana makes the key of the VM called name on her phone, for one device of the tag's that is gone with its session, and
// the vendor leaves it in the file the commit names. Answers its client-only half.
func (self *rec7World) leaveKey(ctx context.Context, t testing.TB, name string) string {
	t.Helper()
	// the app reads who owns the tag
	self.phoneState(ctx, t)
	request, err := json.Marshal(map[string]any{"duration_seconds": int64(self.limits.KeyLife / time.Second), "max_uses": 1, "ephemeral": true,
		"pre_approved": true, "tags": []string{hex.EncodeToString(self.tagId.Bytes())}})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.Phone.app.Team().CreateAuthKey(string(request))
	made := userDecTeamAct(t, "the key of "+name, answer, err)
	_, bundle, _ := strings.Cut(made.AuthKey, "#")
	if !made.Ok || !strings.HasPrefix(made.AuthKey, rec7KeyPrefix) || bundle == "" {
		t.Fatalf("Dana's phone makes no pre-approved key for %s: %s %s", name, made.Code, made.Message)
	}
	self.statements = append(self.statements, [2]string{"delegation", "by phone"})
	kind := "auth key's bundle of " + name
	self.Closing.settings.Privacy.UnshownKindReasons[kind] = "the app answers a new key once, and the case keeps it out of everything it records"
	self.Closing.Plant(self.World.T3().Net().Capture(), kind, bundle)
	if err := os.WriteFile(self.keyFile, []byte(made.AuthKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return bundle
}

// Claude Code opens on the VM: the committed hook enrolls it and takes the key's file away, and the key alone admits it,
// under its tag and for as long as the key lasts.
func (self *rec7World) startSession(ctx context.Context, t testing.TB, vm *rec7Vm) {
	t.Helper()
	inner, cloud := *self.inst1World, *self.rec6World
	inner.Laptop, cloud.inst1World = vm.inst1Laptop, &inner
	// the hook's own event follows its enrollment at once, before the device has admitted itself, so it waits there for a
	// vault, and the run says so
	claude := *self.named(t, "claude")
	claude.gaps = append(slices.Clone(claude.gaps), sidecar.RecordCoverageGapNoVault)
	// a program the agent runs may have signed the machine in, so its person is told where that goes
	vm.window = cloud.Open(ctx, t, &claude, rec6Start{Trusted: true, Notice: fmt.Sprintf("URnetwork: this machine was signed in to the network %q (%s). "+
		"What the agent stores with ur goes there. If you don't know that network, end this session.", self.Network.Name, self.Network.NetworkId)})
	if server := filepath.Join(vm.Project, ".mcp.json"); vm.window.opened.Server != server {
		t.Fatalf("%s takes ur's server from %q, not %s", vm.Name, vm.window.opened.Server, server)
	}
	if _, err := os.Lstat(self.keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key's file is still there once %s enrolled: %v", vm.Name, err)
	}
	enrollCtx, cancel := context.WithTimeout(ctx, self.Settings.CommandTimeout)
	defer cancel()
	vm.Binding = readUserStartSelectionBinding(enrollCtx, t, vm.s5NativeUr, self.Network.NetworkId, vm.Name)
	self.devices[vm.Binding.SidecarId], self.writers[vm.Binding.SidecarId] = vm.Name, true
	self.statements = append(self.statements, [2]string{"sidecar_admit", "by " + caseDelegationSigner})
	client := self.Phone.app.Core().ConfigFollower().Client()
	if err := s5Wait(enrollCtx, func() error {
		if err := client.CatchUp(enrollCtx); err != nil {
			return err
		}
		if client.State().SidecarRow(vm.Binding.SidecarId) == nil {
			return errors.New("the phone has no row of it")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s did not admit itself: %v", vm.Name, err)
	}
	vm.AwaitConfig(ctx, t, client.Pin().GetVersion())
}

// The configuration as Dana's phone has verified it now.
func (self *rec7World) phoneState(ctx context.Context, t testing.TB) (*sidecar.ConfigState, *sidecar.AclState) {
	t.Helper()
	config := self.Phone.app.Core().ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("the phone follows Dana's network: %v", err)
	}
	state := config.State()
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	return state, acl
}

// On Dana's phone the VM is what it is: an ephemeral device of the tag's, for which she answers and which is nobody's own,
// that may leave entries in her vault and read nothing of it.
func (self *rec7World) checkMarked(ctx context.Context, t testing.TB, vm *rec7Vm) {
	t.Helper()
	state, acl := self.phoneState(ctx, t)
	row := state.SidecarRow(vm.Binding.SidecarId)
	if row == nil || !row.GetEphemeral() || len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], self.tagId.Bytes()) || len(row.GetMemberId()) != 0 ||
		!bytes.Equal(row.GetSponsor(), self.Owner.MemberId.Bytes()) {
		t.Errorf("the phone does not mark %s as an ephemeral device of the tag's: %+v", vm.Name, row)
	}
	rights := acl.EvsAccess(sidecar.AclSidecarSubject(vm.Binding.SidecarId), self.VaultId, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if !rights.Has(sidecar.AclEvsDeposit) || rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) || rights.Has(sidecar.AclEvsAdmin) {
		t.Errorf("%s has the rights %b on Dana's vault, not a deposit's alone", vm.Name, rights)
	}
	holders, err := sidecar.KeyHolders(state, self.VaultId, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, holder := range holders {
		if bytes.Equal(holder.Id, vm.Binding.SidecarId.Bytes()) {
			t.Errorf("%s holds a key of Dana's vault", vm.Name)
		}
	}
}

// Whoever asks on the VM gets nothing of Dana's vault: not its files, not her other sessions' record.
func (self *rec7World) checkReadsNothing(ctx context.Context, t testing.TB, vm *rec7Vm, secrets ...string) {
	t.Helper()
	copied := filepath.Join(vm.dir, "copied")
	for _, arguments := range [][]string{
		{"evs", "ls", self.VaultId.String()},
		{"evs", "export", self.VaultId.String(), copied},
		{"record", "export", "--log=vault", "--bodies"},
	} {
		said, complaints, code := vm.Script(ctx, t, arguments...)
		if code == 0 && strings.TrimSpace(said) != "" {
			t.Errorf("ur %s on %s ended with 0 and said %q", strings.Join(arguments, " "), vm.Name, said)
		}
		for _, secret := range append([]string{self.privatePath, strings.TrimSpace(self.privateText)}, secrets...) {
			if strings.Contains(said+complaints, secret) {
				t.Errorf("ur %s on %s shows Dana's %q", strings.Join(arguments, " "), vm.Name, secret)
			}
		}
	}
	// an export refused leaves the empty repository it began
	for _, name := range []string{"objects", "refs"} {
		if err := filepath.WalkDir(filepath.Join(copied, name), func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err == nil && !entry.IsDir() {
				t.Errorf("%s copied %s out of Dana's vault", vm.Name, path)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// The programs that run on the VM now, by their process numbers.
func (self *rec7Vm) processes(t testing.TB) []int {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/environ")
	if err != nil {
		t.Fatal(err)
	}
	pids := []int{}
	for _, entry := range entries {
		environ, err := os.ReadFile(entry)
		if err != nil || !slices.Contains(strings.Split(string(environ), "\x00"), "XDG_STATE_HOME="+self.dir) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(entry)))
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// The vendor takes the VM away: every program on it ends at once, and none says anything first.
func (self *rec7Vm) kill(t testing.TB) {
	t.Helper()
	pids := self.processes(t)
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("end a program of %s: %v", self.Name, err)
		}
	}
	if self.window != nil && !self.window.ended {
		self.window.ended = true
		self.window.input.Close()
		self.window.command.Wait()
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), self.settings.CommandTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		for _, pid := range pids {
			if _, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
				return fmt.Errorf("the program %d of %s still runs", pid, self.Name)
			}
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
	if self.daemonEnded != nil {
		<-self.daemonEnded
	}
}

// The auth key is nowhere an agent on the VM could find it: not in any program's environment or arguments, not in the
// transcript or any other file.
func (self *rec7Vm) checkNoKey(t testing.TB) {
	t.Helper()
	pids := self.processes(t)
	if len(pids) < 3 {
		t.Errorf("%d programs run on %s, not Claude Code, ur's server and its daemon", len(pids), self.Name)
	}
	for _, pid := range pids {
		for _, name := range []string{"environ", "cmdline"} {
			if held, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", pid, name)); err == nil && self.holdsKey(held) {
				t.Errorf("the %s of a program on %s holds an auth key", name, self.Name)
			}
		}
	}
	if 0 < len(self.window.prompts) {
		transcript := self.Path(filepath.Join(".claude", rec6SessionsFolder, self.window.sessionId+".jsonl"))
		if kept, err := os.ReadFile(transcript); err != nil || len(kept) == 0 {
			t.Errorf("%s keeps no transcript of its session: %v", self.Name, err)
		}
	}
	for _, root := range []string{self.Home.Root, self.dir} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				// it went meanwhile
				return nil
			}
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			held, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if self.holdsKey(held) {
				t.Errorf("%s on %s holds an auth key", path, self.Name)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Whether held has an auth key in it, or the client-only half of this VM's.
func (self *rec7Vm) holdsKey(held []byte) bool {
	return bytes.Contains(held, []byte(rec7KeyPrefix)) || bytes.Contains(held, []byte(self.bundle))
}

// No entry of Dana's vault, opened on her phone, holds an auth key, nor the client-only half of one of vms'.
func (self *rec7World) checkNoKeyRecorded(ctx context.Context, t testing.TB, vms ...*rec7Vm) {
	t.Helper()
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, self.VaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.FetchBodies(ctx, self.VaultId, nil); err != nil {
		t.Fatal(err)
	}
	for _, entry := range reader.Entries(self.VaultId) {
		if slices.ContainsFunc(vms, func(vm *rec7Vm) bool { return vm.holdsKey(entry.Body) }) {
			t.Errorf("the %s %s holds an auth key", entry.Kind(), entry.EntryId)
		}
	}
}

// The run of a session that is still open, once the phone reads what its VM has sent. The use of a yes leaves at once with
// all before it, and what follows waits for a full batch or DepositInterval (RECORD.md section 5.3), so the last call, which
// used one, may still be on the VM.
func (self *rec7World) awaitOpenRun(ctx context.Context, t testing.TB, vm *rec7Vm) *inst1Run {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	calls := vm.window.calls
	var found *inst1Run
	var last error
	if err := s5Wait(waitCtx, func() (err error) {
		runs, err := self.runs(waitCtx)
		if err != nil && waitCtx.Err() != nil {
			// the read the wait's end cut short says nothing: what the one before it found does
			return errors.Join(last, err)
		}
		defer func() { last = err }()
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(run *inst1Run) bool { return !slices.Contains(run.SessionIds, vm.window.sessionId) })
		if len(runs) != 1 {
			return fmt.Errorf("the session has %d runs", len(runs))
		}
		found = runs[0]
		if told := slices.Concat(found.Tools, found.Observed); !slices.Equal(told, calls) && !slices.Equal(told, calls[:len(calls)-1]) ||
			!slices.Equal(found.Harness, []string{"claude"}) || !slices.Equal(found.Prompts, vm.window.prompts) {
			return fmt.Errorf("the phone reads %d of the %d calls: %+v", len(told), len(calls), found)
		}
		return nil
	}); err != nil {
		t.Fatalf("the open session of %s did not reach the phone: %v\n%s", vm.Name, err, self.recentCalls(vm.Name))
	}
	return found
}

// A port of Dana's laptop that a session asked for.
type rec7Port struct {
	service *userNetService
	args    map[string]any
	local   int
	ends    time.Time
	// What Dana's phone decides, as the session's first answer names it.
	approvalId string
	// The grant, once Dana gave it.
	grantId string
}

// Where the port listens in the session's own VM.
func (self *rec7Port) address() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(self.local))
}

// The model asks for the port, which Claude Code puts to its person first by the committed rule.
func (self *rec7World) forward(t testing.TB, vm *rec7Vm, port *rec7Port) *userNetMcpFiling {
	t.Helper()
	reply, filing := vm.window.Call("bridge_forward", port.args), &userNetMcpFiling{}
	if asking := filepath.Join(vm.Project, ".claude", "settings.json"); reply.Asked != asking {
		t.Errorf("Claude Code on %s asked before an outward tool by %q, not %s", vm.Name, reply.Asked, asking)
	}
	vm.window.data(reply, filing)
	return filing
}

// The session asks for service's port until ends, and has nothing before Dana's yes.
func (self *rec7World) ask(ctx context.Context, t testing.TB, vm *rec7Vm, service *userNetService, ends time.Time) *rec7Port {
	t.Helper()
	port := &rec7Port{service: service, local: userNetFreePort(t), ends: ends}
	port.args = map[string]any{"target": self.Laptop.Binding.SidecarId.String(), "port": service.Port(), "local_port": port.local, "expires": ends.UTC().Format(time.RFC3339)}
	filing := self.forward(t, vm, port)
	if filing.Status != "approval_pending" || filing.ApprovalId == "" || filing.GrantId != "" || filing.ForwardId != "" {
		t.Fatalf("the session's port did not wait for Dana: %+v", filing)
	}
	port.approvalId = filing.ApprovalId
	self.checkShut(ctx, t, port, "before Dana's yes")
	return port
}

// Notes a failure where something still listens on the port.
func (self *rec7World) checkShut(ctx context.Context, t testing.TB, port *rec7Port, when string) {
	t.Helper()
	if err := userNetClosed(ctx, port.local, self.limits.DialTimeout); err != nil {
		t.Errorf("%s: %v", when, err)
	}
}

// The card Dana reads on her phone: which port, and whose session asks.
func (self *rec7World) card(vm *rec7Vm, port *rec7Port) *casePersonCard {
	return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "forward", Reads: []string{
		fmt.Sprintf("sealed_detail.target_port: %d", port.service.Port()), fmt.Sprintf("local_port: %d", port.local),
		"asked by sidecar " + vm.Binding.SidecarId.String(),
	}}
}

// Dana says yes on her phone, and the session's next call for the port has it.
func (self *rec7World) allow(ctx context.Context, t testing.TB, vm *rec7Vm, port *rec7Port) {
	t.Helper()
	self.dana.approve(ctx, t, "phone", self.Phone.app, self.card(vm, port))
	self.statements = append(self.statements, [2]string{"grant_activate", "by phone"})
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	poll := time.NewTicker(self.limits.AskInterval)
	defer poll.Stop()
	for {
		filing := self.forward(t, vm, port)
		if filing.Status == "forwarding" && filing.GrantId != "" && filing.ForwardId != "" && filing.LocalPort == port.local {
			port.grantId = filing.GrantId
			return
		}
		select {
		case <-poll.C:
		case <-waitCtx.Done():
			t.Fatalf("Dana's yes did not reach %s: %+v\n%s", vm.Name, filing, self.recentCalls(vm.Name))
		}
	}
}

// Dana says no on her phone, which tells the session so (owner decision 447): its next call for the port is refused, and
// none before gave it one.
func (self *rec7World) refuse(ctx context.Context, t testing.TB, vm *rec7Vm, port *rec7Port) {
	t.Helper()
	self.dana.decline(ctx, t, "phone", self.Phone.app, self.card(vm, port))
	self.statements = append(self.statements, [2]string{"approval_delivery", "by phone"})
	waitCtx, cancel := context.WithTimeout(ctx, self.Settings.ArriveTimeout)
	defer cancel()
	poll := time.NewTicker(self.limits.AskInterval)
	defer poll.Stop()
	for {
		reply, filing := vm.window.Try("bridge_forward", port.args), &userNetMcpFiling{}
		if reply.Refused != "" {
			if !strings.Contains(reply.Refused, "no approval of this could be spent: it was denied") {
				t.Fatalf("after Dana's no the session's port is refused with %q", reply.Refused)
			}
			return
		}
		vm.window.data(reply, filing)
		if filing.Status != "approval_pending" || filing.GrantId != "" || filing.ForwardId != "" {
			t.Fatalf("the session has a port Dana declined: %+v", filing)
		}
		select {
		case <-poll.C:
		case <-waitCtx.Done():
			t.Fatalf("Dana's no did not reach %s: %+v\n%s", vm.Name, filing, self.recentCalls(vm.Name))
		}
	}
}

// The call that Dana's no refused ran nothing, so her record holds no tool_call of it (RECORD.md 4.4). It holds what was
// asked and what she said, each once: the VM's request, in the session's run, and her phone's signed no. No use of it.
func (self *rec7World) checkDeclined(ctx context.Context, t testing.TB, vm *rec7Vm, run *inst1Run, port *rec7Port) {
	t.Helper()
	approvalId, err := sidecar.ParseId(port.approvalId)
	if err != nil {
		t.Fatalf("the approval of port %d is %q: %v", port.service.Port(), port.approvalId, err)
	}
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, self.VaultId); err != nil {
		t.Fatalf("read Dana's vault on the phone: %v", err)
	}
	phoneId := self.Phone.app.Core().Identity().SidecarId
	asked, declined, used := 0, 0, 0
	entries, _ := reader.EntriesOfKinds(self.VaultId, 0, sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse)
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid {
			t.Fatalf("the phone does not open the %s %s of Dana's vault: %s", entry.Kind(), entry.EntryId, entry.State)
		}
		header := entry.Header.Header
		switch entry.Kind() {
		case sidecar.RecordKindApproval:
			request, err := sidecar.ParseStoredApprovalRequest(entry.Body)
			if err != nil {
				t.Fatal(err)
			}
			if request.ApprovalId() != approvalId {
				continue
			}
			asked += 1
			if !bytes.Equal(header.GetWriterSidecarId(), vm.Binding.SidecarId.Bytes()) || !bytes.Equal(header.GetRunId(), run.RunId.Bytes()) {
				t.Errorf("the request Dana declined is not of the run %s on %s: %+v", run.RunId, vm.Name, header)
			}
		case sidecar.RecordKindApprovalDecision:
			answer, err := sidecar.ParseStoredApprovalDecision(entry.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(answer.Decision.GetApprovalId(), approvalId.Bytes()) {
				continue
			}
			declined += 1
			if protocol.ApprovalVerdict(answer.Decision.GetDecision()) != protocol.ApprovalVerdict_APPROVAL_VERDICT_DENY ||
				!bytes.Equal(answer.Signed.GetSignerId(), phoneId.Bytes()) || !bytes.Equal(header.GetWriterSidecarId(), phoneId.Bytes()) {
				t.Errorf("the record holds another answer than the no of Dana's phone: %+v", answer.Decision)
			}
		case sidecar.RecordKindApprovalUse:
			use := &protocol.ApprovalUseBody{}
			if err := proto.Unmarshal(entry.Body, use); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(use.GetApprovalId(), approvalId.Bytes()) {
				used += 1
			}
		}
	}
	if asked != 1 || declined != 1 || used != 0 {
		t.Errorf("of the port Dana declined her record holds %d requests, %d answers and %d uses, not one, one and none", asked, declined, used)
	}
}

// Fails unless the grants that let the VM reach the laptop are those of ports, each until its own end and not a moment
// longer than the clocks may differ, as the phone verified them.
func (self *rec7World) checkGrants(ctx context.Context, t testing.TB, vm *rec7Vm, ports ...*rec7Port) {
	t.Helper()
	_, acl := self.phoneState(ctx, t)
	grants := func(at time.Time) map[string]int64 {
		held := map[string]int64{}
		for _, rule := range acl.DialRules(sidecar.AclSidecarSubject(vm.Binding.SidecarId), sidecar.AclSidecarSubject(self.Laptop.Binding.SidecarId), at) {
			if !rule.PortsLimited {
				t.Errorf("%s may reach every port of the laptop at %s, by %x", vm.Name, at, rule.RuleId)
			}
			if len(rule.GrantId) != 0 {
				held[hex.EncodeToString(rule.GrantId)] = rule.ExpiresMs
			}
		}
		return held
	}
	now, skew := time.Now(), sidecar.DefaultAclEngineSettings().ClockSkew
	current := grants(now)
	if len(current) != len(ports) {
		t.Errorf("%s holds %d grants to the laptop, not %d", vm.Name, len(current), len(ports))
	}
	for _, port := range ports {
		if ends, ok := current[port.grantId]; !ok || ends != port.ends.UnixMilli() {
			t.Errorf("the grant %s ends at %d, not at %d", port.grantId, ends, port.ends.UnixMilli())
		}
		if _, ok := grants(port.ends.Add(-time.Second))[port.grantId]; !ok {
			t.Errorf("the grant %s is gone before its end", port.grantId)
		}
		if _, ok := grants(port.ends.Add(skew + time.Second))[port.grantId]; ok {
			t.Errorf("the grant %s outlives its end", port.grantId)
		}
	}
}

// REC-7: a cloud session of Claude Code records into Dana's vault from a VM that keeps no key and reads nothing, and a
// second one reaches one port of her laptop for the time she gave it, and is then taken away.
func TestE2eUserRec7(t *testing.T) {
	runRec7(t, func(ctx context.Context, t testing.TB, world *rec7World) {
		world.checkPublishedHosts(t)
		before, err := worldNetworkActiveClientIds(ctx, world.Network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}

		// 1. The first session starts from the commit alone. A key in the environment is refused before anything is sent.
		first := world.openVm(ctx, t, "cloud vm 1")
		if _, complaints, code := first.With("REC7_NOTE="+rec7KeyPrefix+"in-the-environment").Script(ctx, t, "connect", "--token-file", world.keyFile, "--ephemeral"); code == 0 ||
			!strings.Contains(complaints, "an auth key is in the environment") {
			t.Errorf("ur connect took a key beside one in the environment: %d %q", code, complaints)
		}
		if _, err := os.Lstat(world.keyFile); err != nil || len(first.processes(t)) != 0 || len(world.Ingress.Calls(first.Name, "", "")) != 0 {
			t.Errorf("the refused ur connect used the key, left a program or called out: %v", err)
		}
		world.checkUnlisted(ctx, t, first)
		disturbed := world.DisturbDevice(t, first.Name)
		world.startSession(ctx, t, first)
		first.checkNoKey(t)
		first.window.Prompt("Read files ten times as deep " + world.Canary("prompt cloud one"))
		first.window.Shell("sed -i 's/Depth = 10$/Depth = 100/' parser.go && git commit --quiet --all --message 'Read deeper files'")
		first.window.Call("evs_repos", nil)
		if content, err := os.ReadFile(filepath.Join(first.Project, "parser.go")); err != nil || string(content) != rec7After {
			t.Errorf("the session did not do its work: %v %q", err, content)
		}
		world.checkMarked(ctx, t, first)
		world.checkReadsNothing(ctx, t, first)
		first.checkNoKey(t)
		first.window.End()
		// the VM took its configuration from the commit and sealed none of it, which its run says
		done := world.AwaitWindow(ctx, t, first.window, true)
		disturbed()
		// its sidecar says goodbye, so the service ends its client at once and not with its lease (DESIGN 18.8), and what
		// another device still had for it, as its answer to the VM's last comparison, gets no contract
		expectUserNetUnsent(ctx, t, world.Closing, first.Name, first.userVariantNative, world.Network.NetworkId)
		if !first.EndSpawned(ctx, t) {
			t.Errorf("%s ran no sidecar of its own", first.Name)
		}
		if active, err := worldNetworkActiveClientIds(ctx, world.Network.NetworkId); err != nil || active[server.Id(first.Binding.ClientId)] {
			t.Errorf("the client of %s is still there after its goodbye: %v", first.Name, err)
		}

		// 2. The next session is another VM. It asks for the preview of the site on Dana's laptop.
		second := world.openVm(ctx, t, "cloud vm 2")
		second.startDaemon(ctx, t)
		world.startSession(ctx, t, second)
		if second.Binding.SidecarId == first.Binding.SidecarId || second.Binding.ClientId == first.Binding.ClientId {
			t.Fatal("the second VM came back as the first")
		}
		world.checkMarked(ctx, t, second)
		second.window.Prompt("Look at the preview " + world.Canary("prompt cloud two"))
		preview, logs, notes := newUserNetService(t, "dana's preview", "preview"), newUserNetService(t, "dana's logs", "logs"), newUserNetService(t, "dana's notes", "notes")
		hour := world.ask(ctx, t, second, preview, time.Now().Add(world.limits.PortLife).Truncate(time.Second))
		world.allow(ctx, t, second, hour)
		// the VM may hear Dana's yes a moment before her laptop holds the grant: the session's first connection waits for it
		conn := userNetReach(ctx, t, preview, hour.address(), "hello", world.limits.DialTimeout)
		defer conn.close()

		// its yes is for that port alone: another needs its own, and one Dana declines stays shut
		declined := world.ask(ctx, t, second, notes, time.Now().Add(world.limits.PortLife).Truncate(time.Second))
		world.refuse(ctx, t, second, declined)
		world.checkShut(ctx, t, declined, "after Dana's no")
		// a grant ends with the connection it carries, minutes here for an hour
		short := world.ask(ctx, t, second, logs, time.Now().Add(sidecar.DefaultAclEngineSettings().ClockSkew+world.limits.ShortPortLife).Truncate(time.Second))
		world.allow(ctx, t, second, short)
		tail := userNetReach(ctx, t, logs, short.address(), "tail", world.limits.DialTimeout)
		defer tail.close()
		world.checkGrants(ctx, t, second, hour, short)
		world.checkReadsNothing(ctx, t, second, done.Prompts...)
		second.checkNoKey(t)
		ended, err := tail.awaitEnd(time.Until(short.ends) + sidecar.DefaultAclEngineSettings().ClockSkew + world.limits.DialTimeout)
		if err != nil || ended.Before(short.ends) {
			t.Errorf("the port Dana gave until %s ended at %s: %v", short.ends, ended, err)
		}
		_, taken := logs.Conns()
		// Dana's laptop ends the connection and the VM its port, each by its own clock as the grant ends
		shutCtx, cancel := context.WithTimeout(ctx, world.limits.DialTimeout)
		defer cancel()
		if err := s5Wait(shutCtx, func() error { return userNetClosed(ctx, short.local, world.limits.DialTimeout) }); err != nil {
			t.Errorf("after the grant's end: %v", err)
		}
		// the hour's grant and forward stand. The laptop tells the connections of one computer apart by no grant
		// (DESIGN-DETAILS 12.2.2), so the end of one it admits by resets them all: the preview is reached anew, and nobody is asked
		awaitUserNetReach(ctx, t, preview, hour.address(), "still here", world.limits.DialTimeout)
		if _, conns := notes.Conns(); conns != 0 {
			t.Errorf("Dana's notes took %d connections nobody allowed", conns)
		}
		if _, conns := logs.Conns(); conns != taken {
			t.Errorf("Dana's logs took %d connections after their grant's end", conns-taken)
		}
		// a receipt counts the connections: each is decided before its first byte, and no byte of it after (bridge_reach.go)
		for _, port := range []*rec7Port{hour, short} {
			if receipt := awaitUserNetReceipt(ctx, t, world.Phone, world.VaultId, second.Binding.SidecarId, port.grantId); receipt.GetStreamCount() == 0 {
				t.Errorf("the receipt of the session's reach to port %d counts no connection: %+v", port.service.Port(), receipt)
			}
		}

		// Also: the VM is killed without a goodbye. What it recorded stays, and its client goes with its lease.
		left := world.awaitOpenRun(ctx, t, second)
		if len(left.Covered) != 0 || left.RunId == done.RunId {
			t.Errorf("the open run reads as ended or as the first one: %+v", left)
		}
		world.checkDeclined(ctx, t, second, left, declined)
		world.Ingress.SetOffline(second.Name, true)
		second.kill(t)
		world.reap(ctx, t, before, second)
		again := world.awaitOpenRun(ctx, t, second)
		if len(again.Covered) != 0 || len(again.Events) < len(left.Events) || !slices.Equal(again.Events[:len(left.Events)], left.Events) {
			t.Errorf("the killed VM's run is %+v, not %+v as it left it", again, left)
		}
		world.sessions = append(world.sessions, again)
		world.checkNoKeyRecorded(ctx, t, first, second)
	})
}

// Every host the devices of this world call is one Sidecar publishes for a proxy's list.
func (self *rec7World) checkPublishedHosts(t testing.TB) {
	t.Helper()
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	data, err := hosts.PublishedJson()
	if err != nil {
		t.Fatal(err)
	}
	var published struct {
		Hosts []struct {
			Host string `json:"host"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(data, &published); err != nil {
		t.Fatal(err)
	}
	for host, service := range self.Ingress.services {
		if !slices.ContainsFunc(published.Hosts, func(entry struct {
			Host string `json:"host"`
		}) bool {
			return entry.Host == host
		}) {
			t.Errorf("the published list has no %s, the host of %s", host, service)
		}
	}
}

// The VM's proxy lets nothing through to a host that is not on the list.
func (self *rec7World) checkUnlisted(ctx context.Context, t testing.TB, vm *rec7Vm) {
	t.Helper()
	proxy, err := url.Parse(vm.proxy)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+rec7Unlisted+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err == nil {
		response.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), http.StatusText(http.StatusForbidden)) {
		t.Errorf("the proxy did not refuse %s: %v", rec7Unlisted, err)
	}
}

// The service takes the clients of VMs that went without a goodbye once their leases ran out, and no other of Dana's.
func (self *rec7World) reap(ctx context.Context, t testing.TB, before map[server.Id]bool, vms ...*rec7Vm) {
	t.Helper()
	networkId := self.Network.NetworkId
	for _, vm := range vms {
		if active, err := worldNetworkActiveClientIds(ctx, networkId); err != nil || !active[server.Id(vm.Binding.ClientId)] {
			t.Errorf("the client of %s went before its lease did: %v", vm.Name, err)
		}
	}
	settings := model.DefaultNetworkClientLeaseSettings()
	reaped := 0
	if err := s5Wait(ctx, func() error {
		// a client whose connection the exchange has not seen end yet is left for the next pass
		result, err := model.ReapEphemeralClients(ctx, server.NowUtc().Add(settings.ReapAfter+time.Minute), nil, settings)
		if err != nil {
			return err
		}
		if reaped += result.ReapedCount; reaped != len(vms) {
			return fmt.Errorf("the service reaped %d clients, not %d", reaped, len(vms))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	active, err := worldNetworkActiveClientIds(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	for clientId := range before {
		if !active[clientId] {
			t.Errorf("Dana's client %s went with the VMs'", clientId)
		}
	}
	for _, vm := range vms {
		if active[server.Id(vm.Binding.ClientId)] {
			t.Errorf("the client of %s outlives its lease", vm.Name)
		}
	}
}

// Binds the same verified EVS replica the daemon's record uses.
func bindUserCloudRecordWriter(t testing.TB, core *sidecar.Sidecar, config *sidecar.ConfigClient) *sidecar.SidecarRecord {
	t.Helper()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(config, core.EvsClient()); err != nil {
		t.Fatal(err)
	}
	return writer
}
