//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// A person's own computers for INST-14 to INST-18 (INTEGRATION.md 10.10): the real `ur` of a test release, installed the
// way people get it on a computer that has its own package manager, sudo, units and home, its daemon running from its
// unit, and signed in to a variant's world through the browser as a headless computer is. Every command is the installed
// ur's or the real uninstall.sh's from ur.io's stand-in, and every answer is typed at a terminal.
//
// The kit's ur is built with the variant worlds' host table (testdata/store5), as the world's own binaries are.

package sidecare2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the person runs, as ur.io's page shows it.
const userOffUninstall = "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/uninstall.sh | sh"

const userOffNoQuestion = " [y/N] "

// What ur login asks a person who has no recovery code, on a device that is in: whether they get their 12 words now.
const userOffWordsOffer = "get your 12 words now?"

// What ur login may offer once the device is in: a recovery code's binding on an island's first device, the 12 words, and a
// presence key where the computer has an authenticator.
var userOffLoginOffers = []string{"bind your existing recovery code?", userOffWordsOffer, "Register a presence key on this host, so approvals here need biometry, a passcode or a touch?"}

// What ur opens a page in the person's browser with. Where a case brings none of its own, it opens and shows nothing.
const userOffBrowser = "/usr/bin/xdg-open"

// uninstall.sh's two questions.
const (
	userOffRemoveQuestion = "Remove ur from this computer? [y/N] "
	userOffDataQuestion   = "Also delete ur's data on this computer? [y/N] "
)

// A variant's world with a release of ur beside it, from which the person's computers install and remove it.
type userOffWorld struct {
	*userVariantWorld
	kit     *releaseKit
	release *computetest.FakeRelease
	// The scheduled run, which counts the fault a chaos run adds.
	run *userVariantRun
	// The test's own, which the kit and its computers close with.
	t *testing.T
	// The case's close, nil where the case makes none, and Dana as that hears her.
	closing *caseClose
	dana    *casePerson
	// What a close looks for and no view shows: a token of another service's in her own harness settings. Empty without one.
	token string
	// Each computer the network admitted, and what the network's log holds, oldest first.
	names      map[sidecar.Id]string
	statements []string
	note       *userOffNote
}

// One of the person's computers, with ur installed, signed in, and Claude Code set up.
type userOffComputer struct {
	*computetest.FakeReleaseComputer
	Name    string
	World   *userOffWorld
	Harness *computetest.FakeHome
	Env     []string
	Binding *sidecar.SidecarIdentityBinding
	// The instance of ur its commands and its socket are, or empty for the default one.
	Instance string
	// The desktop's key store, of a computer that has one (StandKeyStore).
	Keys *computer.KeyStore
	// The person's own files of their harnesses before ur was in them, by path.
	Own map[string]string
	// What the last sign-in said at its terminal, with the safety number of a device that waits.
	SignedIn string
}

// The instance's name.
func (self *userOffComputer) instance() string {
	return cmp.Or(self.Instance, "default")
}

// A command of ur's for the instance.
func (self *userOffComputer) urCommand(args ...string) []string {
	name := "ur"
	if self.windows() {
		// which a Windows shell finds by ur alone
		name = "ur.exe"
	}
	if self.Instance == "" {
		return append([]string{name}, args...)
	}
	return append([]string{name, "--instance=" + self.Instance}, args...)
}

// Whether the computer is laid out as a Windows account (INST-19).
func (self *userOffComputer) windows() bool {
	return self.Exists("/Windows")
}

// The instance's state folder, on a Linux computer or one laid out as a Mac or a Windows account.
func (self *userOffComputer) State() string {
	if self.windows() {
		return self.Home() + "/AppData/Local/URnetwork/ur/" + self.instance()
	}
	if self.Exists("/Users") {
		return self.Home() + "/Library/Application Support/ur/" + self.instance()
	}
	return self.Home() + "/.local/state/ur/" + self.instance()
}

// A computer with the harnesses' own files in the home and ur installed from the promoted release.
func (self *userOffWorld) NewComputer(ctx context.Context, t testing.TB, name string, method computetest.FakeInstallMethod, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	on := self.LayOut(t, name, method, args, harnesses...)
	if result, err := on.Install(ctx, self.release); err != nil {
		t.Fatalf("install ur on the %s: %v\n%+v", name, err, result)
	}
	return on
}

// The computer before ur is on it.
func (self *userOffWorld) LayOut(t testing.TB, name string, method computetest.FakeInstallMethod, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	if args == nil {
		args = &computer.Args{}
	}
	rootPem, err := os.ReadFile(self.Ingress.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	args.RootPem, args.Units = append(args.RootPem, rootPem...), args.Family != computer.Macos && args.Family != computer.Windows
	if args.Family != computer.Windows {
		if args.Programs == nil {
			args.Programs = map[string][]byte{}
		}
		if args.Programs[userOffBrowser] == nil {
			args.Programs[userOffBrowser] = []byte("#!/bin/sh\nexit 0\n")
		}
	}
	on := &userOffComputer{Name: name, World: self, FakeReleaseComputer: self.kit.computer(self.t, method, args), Own: map[string]string{}}
	layout, folders := computetest.FakeHomeLinux, []string{"/usr/local/bin", "/usr/bin", "/bin"}
	switch args.Family {
	case computer.Macos:
		layout = computetest.FakeHomeMacos
	case computer.Windows:
		layout, folders = computetest.FakeHomeWindows, inst19Folders(on, args)
	}
	homes := &computetest.FakeHomeArgs{Layout: layout, Root: on.Host("/"), Inside: true, Path: folders}
	for _, harness := range computetest.FakeHomeHarnesses() {
		if slices.Contains(harnesses, harness.Name) {
			homes.Harnesses = append(homes.Harnesses, harness)
		}
	}
	if on.Harness, err = computetest.NewFakeHome(homes); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".claude.json", ".claude/settings.json", ".codex/config.toml", ".codex/hooks.json"} {
		if data, err := on.ReadFile(on.Home() + "/" + file); err == nil {
			on.Own[file] = string(data)
		}
	}
	self.keepToken(t, on)
	t.Cleanup(func() {
		if t.Failed() {
			on.TellDaemons(t)
		}
	})
	// the services through the computer's own proxy, and ur.io and GitHub as the kit has them
	services := []string{"HTTPS_PROXY=" + self.Ingress.proxyFor(t, name), "NO_PROXY=" + strings.Join(self.kit.Site.Hosts(), ","),
		connect.ExtraRootCAFileEnv + "=/etc/ssl/certs/ca-certificates.crt"}
	on.Env = on.Environ(append(on.Harness.Environ(), services...)...)
	// what the system starts for the person has the computer's variables, and none of the terminal's that asked for it
	switch args.Family {
	case computer.Macos:
		// where launchd has each of a person's agents keep its socket, as their terminal has it
		services = append(services, "TMPDIR=/tmp")
	case computer.Windows:
		// a task has the account's own variables too, USERPROFILE and LOCALAPPDATA among them
		services = append(services, on.Harness.Environ()...)
	default:
		services = append(services, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if err := on.WriteFile("/etc/environment", []byte(strings.Join(services, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return on
}

// Prints the end of what each daemon said that a unit of the computer's runs, whoever's it is: a command that waited for
// its daemon says only that it waited.
func (self *userOffComputer) TellDaemons(t testing.TB) {
	t.Helper()
	const tailByteCount = 6000
	files := []string{}
	// systemd's units, launchd's agents and the Task Scheduler's tasks
	for _, logs := range []string{"units/*.log", "launchd/*.log", "tasks.log"} {
		found, err := filepath.Glob(self.Host("/run/user/*/" + logs))
		if err != nil {
			t.Errorf("%s: %v", self.Name, err)
		}
		files = append(files, found...)
	}
	for _, file := range files {
		log, err := os.ReadFile(file)
		if err != nil || len(log) == 0 {
			continue
		}
		person, _, _ := strings.Cut(strings.TrimPrefix(file, self.Host("/run/user")+"/"), "/")
		t.Logf("the %s: the end of the log of person %s's %s:\n%s", self.Name, person, filepath.Base(file), log[max(0, len(log)-tailByteCount):])
	}
}

// What ur's items in a desktop's key store are found by (cli/keychain_linux.go), and another program's.
var (
	userOffKeys      = map[string]string{"application": "network.ur.cli"}
	userOffOtherKeys = map[string]string{"application": "mail.example", "account": "sam"}
)

// Gives the computer a desktop's session bus with a key store on it, which holds a secret of another program's. A
// daemon started afterwards keeps its unlock key there.
func (self *userOffComputer) StandKeyStore(t testing.TB) {
	t.Helper()
	const session = "XDG_RUNTIME_DIR="
	at := slices.IndexFunc(self.Env, func(pair string) bool { return strings.HasPrefix(pair, session) })
	if at < 0 {
		t.Fatalf("%s: no session folder in %q", self.Name, self.Env)
	}
	folder := strings.TrimPrefix(self.Env[at], session)
	// through a link, since a socket's address is short and the computer's folder on this machine is not
	links, err := os.MkdirTemp("/tmp", "bus-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(links) })
	if err := os.Symlink(self.Host(folder), links+"/session"); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", links+"/session/bus")
	if err != nil {
		t.Fatal(err)
	}
	self.Keys = computer.ServeKeyStore(listener)
	t.Cleanup(func() {
		self.Keys.Close()
		if err := self.Keys.Err(); err != nil {
			t.Errorf("%s's key store: %v", self.Name, err)
		}
	})
	self.Keys.Put(&computer.KeyStoreItem{Label: "mail", Attributes: userOffOtherKeys, Secret: []byte("synthetic secret of another program's")})
	self.Env = append(self.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+folder+"/bus")
}

// Holds how many items of ur's the key store has, and that the other program's is still there.
func (self *userOffComputer) RequireKeys(t testing.TB, count int) {
	t.Helper()
	if held := self.Keys.Items(userOffKeys); len(held) != count {
		t.Errorf("%s: the key store holds %d items of ur's, want %d", self.Name, len(held), count)
	}
	if held := self.Keys.Items(userOffOtherKeys); len(held) != 1 {
		t.Errorf("%s: the key store holds %d items of another program's, want its 1", self.Name, len(held))
	}
}

// Runs a command of the person's that needs no answer, and holds how it ended.
func (self *userOffComputer) Do(ctx context.Context, t testing.TB, exit int, argv ...string) string {
	t.Helper()
	result, err := self.Run(ctx, &computer.Command{Argv: argv, Env: self.Env})
	if err != nil {
		t.Fatalf("%s: %v: %v\n%+v", self.Name, argv, err, result)
	}
	if result.Exit != exit {
		t.Fatalf("%s: %v: exit %d, want %d\n%s\n%s", self.Name, argv, result.Exit, exit, result.Stdout, result.Stderr)
	}
	return result.Stdout + result.Stderr
}

// One question of a command at a terminal, and the person's answer, typed with the return key.
type userOffAnswer struct {
	Asked string
	Typed string
}

// Runs a command at a terminal, answers its questions in order, and answers the whole screen. A question that never
// comes fails.
func (self *userOffComputer) At(ctx context.Context, t testing.TB, exit int, argv []string, answers ...userOffAnswer) string {
	t.Helper()
	terminal := self.Open(ctx, t, argv...)
	for _, answer := range answers {
		self.Expect(ctx, t, terminal, answer.Asked)
		self.Type(t, terminal, answer.Typed)
	}
	return self.Finish(ctx, t, terminal, exit)
}

// Opens a terminal that runs argv. The test's end closes it.
func (self *userOffComputer) Open(ctx context.Context, t testing.TB, argv ...string) *computer.Terminal {
	t.Helper()
	terminal, err := self.OpenTerminal(&computer.Command{Argv: argv, Env: self.Env})
	if err != nil {
		t.Fatalf("%s: %v: %v", self.Name, argv, err)
	}
	t.Cleanup(func() { terminal.Close() })
	return terminal
}

// Open in a terminal on the computer's own screen, where ur signs the person in through a browser. In any other, as over
// ssh, it shows a code for another device.
func (self *userOffComputer) OpenAtScreen(ctx context.Context, t testing.TB, argv ...string) *computer.Terminal {
	t.Helper()
	at := *self
	at.Env = append(slices.Clone(self.Env), "DISPLAY=:0")
	return at.Open(ctx, t, argv...)
}

// Waits until the terminal shows words.
func (self *userOffComputer) Expect(ctx context.Context, t testing.TB, terminal *computer.Terminal, words string) {
	t.Helper()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	if err := terminal.Expect(ctx, words); err != nil {
		t.Fatalf("%s: %v", self.Name, err)
	}
}

// Types a line.
func (self *userOffComputer) Type(t testing.TB, terminal *computer.Terminal, text string) {
	t.Helper()
	if err := terminal.Type(text + "\n"); err != nil {
		t.Fatalf("%s: %v", self.Name, err)
	}
}

// How long a person waits at a terminal for the next thing a command says, or for its end: a question the test does not
// answer fails here, with the screen, and not at the case's own limit.
func userOffStep(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, 2*time.Minute, errors.New("nothing more came in two minutes"))
}

// The codes a program moves a terminal's cursor and sets its colours and title with, pacman, dnf and PowerShell among them.
var userOffTerminalCode = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[A-Za-z]|\\(B|\\][^\x07]*\x07|[=>])")

// Waits for the terminal's command to end and answers its screen as the person reads it.
func (self *userOffComputer) Finish(ctx context.Context, t testing.TB, terminal *computer.Terminal, exit int) string {
	t.Helper()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	result, err := terminal.Wait(ctx)
	if err != nil || result.Exit != exit {
		t.Fatalf("%s: %v and exit %d, want %d\n%s", self.Name, err, result.Exit, exit, result.Stdout)
	}
	return userOffTerminalCode.ReplaceAllString(result.Stdout, "")
}

// A session with the computer's daemon, as its own ur has one.
func (self *userOffComputer) dial(ctx context.Context) (*sidecar.DaemonClient, error) {
	folder := "/run/user/1000/ur"
	if self.Exists("/Users") && !self.windows() {
		folder = "/tmp/ur"
	}
	return sidecar.DialDaemon(ctx, self.Host(folder+"/"+self.instance()+".sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: computetest.FakeReleaseBinaryVersion(self.World.release.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: self.Home(),
	})
}

// Calls the computer's daemon once.
func (self *userOffComputer) call(ctx context.Context, method string, params any, result any) error {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := self.dial(callCtx)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Call(callCtx, method, params, false, result)
}

// The networks `ur status` shows on the computer.
func (self *userOffComputer) networks(ctx context.Context) ([]userStartSelectionStatus, error) {
	var status struct {
		Networks []userStartSelectionStatus
	}
	err := self.call(ctx, "status", struct{}{}, &status)
	return status.Networks, err
}

// The storage of the computer's one network, as `ur storage status` shows it, once its configuration stands in mode.
func (self *userOffComputer) AwaitStorage(ctx context.Context, t testing.TB, mode sidecar.StorageMode) *sidecar.DaemonStorageReply {
	t.Helper()
	reply := &sidecar.DaemonStorageReply{}
	if err := s5Wait(ctx, func() error {
		networks, err := self.networks(ctx)
		if err != nil {
			return err
		}
		if len(networks) != 1 || networks[0].Config != string(sidecar.SidecarConfigFollowerStanding) {
			return fmt.Errorf("the configuration does not stand: %+v", networks)
		}
		*reply = sidecar.DaemonStorageReply{}
		if err := self.call(ctx, sidecar.DaemonMethodStorageStatus, &sidecar.DaemonStorageStatusParams{}, reply); err != nil {
			return err
		}
		if reply.Refusal != nil || reply.Storage == nil || reply.Storage.Mode != string(mode) {
			return fmt.Errorf("the storage is not %s: %+v %+v", mode, reply.Refusal, reply.Storage)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s: %v\n%s", self.Name, err, self.World.recentCalls(self.Name))
	}
	return reply
}

// Waits until the computer reads each repo the network lets it read, as `ur evs ls` shows one, and lists its own ports in
// the network's listeners repo, which has no such view and is read and written by its slots. The devices that hold a
// repo's key give it to a new one after its admission, and the daemon keeps each in its keychain as it comes.
func (self *userOffComputer) AwaitKeys(ctx context.Context, t testing.TB) {
	t.Helper()
	state := self.World.Phone.app.Core().ConfigFollower().VerifiedState()
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, repoId := range acl.RepoIds() {
		// the configuration's own key the daemon has, since that stands (AwaitStorage)
		if acl.Repo(repoId).GetKind() == protocol.RepoKind_REPO_KIND_CONFIG || !slices.Contains(state.RepoReaders(repoId), self.Binding.SidecarId) {
			continue
		}
		var listing struct {
			Lines []string `json:"lines"`
		}
		opens := func() error {
			return self.call(ctx, "evs.ls", map[string]string{"repo_id": repoId.String()}, &listing)
		}
		if acl.Repo(repoId).GetKind() == protocol.RepoKind_REPO_KIND_LISTENERS {
			opens = func() error {
				status := &sidecar.DaemonListenersStatusReply{}
				if err := self.call(ctx, sidecar.DaemonMethodListenersStatus, &sidecar.DaemonListenersStatusParams{}, status); err != nil {
					return err
				}
				if status.LandedMs == 0 {
					return fmt.Errorf("its list has not landed: %+v", status)
				}
				return nil
			}
		}
		step, cancel := userOffStep(ctx)
		err := s5Wait(step, opens)
		cancel()
		if err != nil {
			t.Fatalf("%s: it does not read the repo %s: %v\n%s", self.Name, repoId, err, self.World.recentCalls(self.Name))
		}
		read += 1
	}
	if read == 0 {
		t.Fatalf("%s: the phone's state lets it read no repo", self.Name)
	}
}

var userOffLoginPrompt = regexp.MustCompile(`open:\n\n  (\S+)\n\nand enter the code:\n\n  ([A-Z]{4}-[A-Z]{4})\n\n` +
	`Or on another terminal of yours, where ur runs: ur approve login [A-Z]{4}-[A-Z]{4}\n\nApprove only if it shows this code:\n\n  (\S+)\n`)

// Installs the daemon's unit, opens the keychain, gives it a pass and signs in: `ur install-daemon`, `ur unlock`,
// `ur keychain pass` and `ur login --device` with options, with the person's yes in their browser.
func (self *userOffComputer) SignIn(ctx context.Context, t testing.TB, options ...string) {
	t.Helper()
	self.Do(ctx, t, 0, self.urCommand("install-daemon")...)
	if err := s5Wait(ctx, func() error {
		client, err := self.dial(ctx)
		if err == nil {
			client.Close()
		}
		return err
	}); err != nil {
		t.Fatalf("the %s's daemon did not start from its unit: %v", self.Name, err)
	}
	self.Unlock(ctx, t)
	self.changePass(ctx, t, 0, "", self.World.Settings.Pass)
	terminal := self.Open(ctx, t, self.urCommand(append([]string{"login", "--device"}, options...)...)...)
	if index := slices.IndexFunc(options, func(option string) bool { return strings.HasPrefix(option, "--invite=") }); index < 0 {
		self.SignedIn = self.login(ctx, t, terminal)
	} else {
		// ur says which team it is for, and signs in to it on the person's yes alone
		self.Expect(ctx, t, terminal, userInviteQuestion)
		self.Type(t, terminal, "y")
		link := strings.TrimPrefix(options[index], "--invite=")
		userCode, shown := self.loginCodes(ctx, t, terminal)
		self.World.answerDevice(ctx, t, self.Name, userCode, shown, true, func(command *oauth.UrcliConsent) bool { return acceptsUserInvitation(command, link) })
		self.SignedIn = self.finishLogin(ctx, t, terminal)
	}
	self.Binding = awaitUserStartSelectionBinding(ctx, t, self.networks, self.World.Network.NetworkId, self.Name)
}

// Opens the instance's keychain with `ur unlock`. The computer's key store holds the key, a key file where it has no
// desktop's, so there is nothing to ask, whether a pass is set or not (DESIGN.md 5.9): a question here fails the case.
func (self *userOffComputer) Unlock(ctx context.Context, t testing.TB) {
	t.Helper()
	if screen := self.At(ctx, t, 0, self.urCommand("unlock")); !strings.Contains(screen, userOffUnlocked) {
		t.Fatalf("the %s's ur unlock says %q", self.Name, screen)
	}
	var status struct {
		KeyStore string `json:"key_store"`
	}
	want := "key_file"
	if self.Keys != nil {
		want = "secret_service"
	}
	if err := self.call(ctx, "status", struct{}{}, &status); err != nil || status.KeyStore != want {
		t.Fatalf("%s: ur's key is in %q, want its %s: %v", self.Name, status.KeyStore, want, err)
	}
}

// Changes the pass of the instance's keychain with `ur keychain pass`, which ends with exit. current is the one it has,
// empty for none. Answers the screen.
func (self *userOffComputer) changePass(ctx context.Context, t testing.TB, exit int, current string, next string) string {
	t.Helper()
	return self.At(ctx, t, exit, self.urCommand("keychain", "pass"), userOffAnswer{Asked: "current pass: ", Typed: current},
		userOffAnswer{Asked: "new pass: ", Typed: next}, userOffAnswer{Asked: "new pass again: ", Typed: next})
}

// Holds that the sign-in that showed screen offered the person their 12 words, once, and said after their no how they get
// them later.
func (self *userOffComputer) RequireWordsOffered(t testing.TB, screen string) {
	t.Helper()
	asked := strings.Split(screen, userOffWordsOffer+userOffNoQuestion)
	if len(asked) != 2 || !strings.Contains(asked[1], "you have no 12 words yet: ur keychain recovery-rotate makes them") {
		t.Errorf("the %s's ur login offers the 12 words %d times, want once and how to get them later:\n%s", self.Name, len(asked)-1, screen)
	}
}

// Finishes a sign-in that shows its page and codes at terminal, with the person's yes in their browser. Answers the screen.
func (self *userOffComputer) login(ctx context.Context, t testing.TB, terminal *computer.Terminal) string {
	t.Helper()
	self.answerLogin(ctx, t, terminal, true)
	return self.finishLogin(ctx, t, terminal)
}

// The person's yes or no in their browser to the sign-in that shows its page and codes at terminal. ur shows them for
// --device, and by itself on a computer with no browser (cli/urcli_where.go).
func (self *userOffComputer) answerLogin(ctx context.Context, t testing.TB, terminal *computer.Terminal, approve bool) {
	t.Helper()
	userCode, shown := self.loginCodes(ctx, t, terminal)
	self.World.answerLogin(ctx, t, self.Name, userCode, shown, approve)
}

// The code that the person types at the page of the sign-in at terminal, and the one that they match there.
func (self *userOffComputer) loginCodes(ctx context.Context, t testing.TB, terminal *computer.Terminal) (string, string) {
	t.Helper()
	self.Expect(ctx, t, terminal, userVariantLoginShows)
	self.Expect(ctx, t, terminal, "\r\n")
	prompt := userOffLoginPrompt.FindStringSubmatch(terminal.Screen())
	if prompt == nil || prompt[1] != oauth.DeviceVerificationUri() {
		t.Fatalf("the %s's login shows no page and codes: %q", self.Name, terminal.Screen())
	}
	return prompt[2], prompt[3]
}

// What a sign-in that has its consent still asks, up to its end. Answers the screen.
func (self *userOffComputer) finishLogin(ctx context.Context, t testing.TB, terminal *computer.Terminal) string {
	t.Helper()
	// Where they apply ur ends with an offer or two, and the person presses the return key at each. Any other question
	// hangs up, and the login fails with its screen.
	go func() {
		for terminal.Expect(ctx, userOffNoQuestion) == nil {
			screen := terminal.Screen()
			known := slices.ContainsFunc(userOffLoginOffers, func(offer string) bool { return strings.HasSuffix(screen, offer+userOffNoQuestion) })
			if !known || terminal.Type("\n") != nil {
				terminal.Close()
				return
			}
		}
	}()
	return self.Finish(ctx, t, terminal, 0)
}

// Every program the computer started since from, as the commands a person would type.
func (self *userOffComputer) Ran(from int, match func(exec *computer.Exec) bool) []string {
	commands := []string{}
	for _, exec := range self.Execs()[from:] {
		if match(&exec) {
			commands = append(commands, exec.String())
		}
	}
	return commands
}

// ur's own commands since from. The supervisor names a program by where it is, so every ur of a release is one.
func (self *userOffComputer) UrRan(from int) []string {
	return self.Ran(from, func(exec *computer.Exec) bool { return path.Base(exec.Path) == "ur" })
}

// Holds that a program of ur's is running nowhere on the computer: its unit's daemon is gone.
func (self *userOffComputer) RequireNoDaemon(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		client, err := self.dial(ctx)
		if err != nil {
			return nil
		}
		client.Close()
		return fmt.Errorf("a daemon answers")
	}); err != nil {
		t.Fatalf("%s: %v after the uninstall", self.Name, err)
	}
	for _, unit := range []string{"/run/user/1000/units/ur@default.service.pid", inst19TaskProcess} {
		if _, err := os.Stat(self.Host(unit)); err == nil {
			t.Fatalf("%s: the unit's service still runs", self.Name)
		}
	}
}

// Dana's device list, as her app shows it: every device of the network and whether it is connected now.
func (self *userOffWorld) Devices(ctx context.Context, t testing.TB) []*sdk.ManagedDevice {
	t.Helper()
	list := sdk.NewSignInManageDevicesViewController(self.Space.GetApi(), self.Credential, nil)
	defer list.Close()
	list.Start()
	var snapshot *sdk.ManageDevicesSnapshot
	if err := s5Wait(ctx, func() error {
		if snapshot = list.GetSnapshot(); snapshot.Loading || !snapshot.Loaded || snapshot.ErrorId != sdk.ManageDevicesErrorNone {
			return fmt.Errorf("the device list is not there: %+v", snapshot)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	devices := []*sdk.ManagedDevice{}
	for i := range snapshot.Devices.Len() {
		devices = append(devices, snapshot.Devices.Get(i))
	}
	return devices
}

// Waits until Dana's list shows the computer connected or not, as online says; it stays listed either way.
func (self *userOffComputer) AwaitListed(ctx context.Context, t testing.TB, online bool) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		for _, device := range self.World.Devices(ctx, t) {
			if device.ClientId != nil && device.ClientId.String() == self.Binding.ClientId.String() {
				if device.Connected != online {
					return fmt.Errorf("its connected is %t", device.Connected)
				}
				return nil
			}
		}
		return fmt.Errorf("it is not in the list")
	}); err != nil {
		t.Fatalf("the %s in Dana's device list: %v", self.Name, err)
	}
}

// Holds that the phone shows the computer as a live device of the network's.
func (self *userOffComputer) RequireLive(t testing.TB) {
	t.Helper()
	if userStart2Device(self.World.Phone.app, self.Binding.SidecarId) == nil {
		t.Fatalf("the phone does not list the %s as a live device", self.Name)
	}
}

// Dana looks at the devices her phone lists until it has the computer as state says, one of sdk.SidecarDevice….
func (self *userOffComputer) AwaitShown(ctx context.Context, t testing.TB, state string) {
	t.Helper()
	self.World.dana.sees(ctx, t, userOffPhone, "devices", casePersonDevices(self.World.Phone.app), casePersonDeviceLine(self.Binding.SidecarId.String(), state, false))
}

// Keeps a screen of the computer's for the case's close, which looks there for what no server may hold and holds it to
// say each of words.
func (self *userOffComputer) Showed(what string, screen string, words ...string) {
	if closing := self.World.closing; closing != nil {
		closing.Screens().Showed(self.Name, what, screen)
		closing.Screens().Says(self.Name, what, words...)
	}
}
