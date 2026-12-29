//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// Mail for a person who has one computer, a new network and only `ur` (DESIGN.md §15.4, §15.5, §15.8; owner decisions
// 1148 and 1151). The real `ur` founds the network itself: no app, no other device and no fixture bootstrap takes part, and
// the policy is the default one. Each approval is the computer's own unlock, polkit's prompt on the command's terminal,
// which the test answers with its own account's password.
//
// Mail to and from the internet is user_terminal_mail_internet_test.go's.
//
// Not covered here: the browser's part of `ur login` (the device enrolls with the one-use key that login asks for), a
// desktop's own unlock dialog, Windows Hello and Touch ID, and mail between two members of a Team.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/smtpedgehost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

const (
	// The password of the account the test runs as, for the computer's unlock. It is made for one run.
	userTerminalPasswordEnv = "UR_E2E_UNLOCK_PASSWORD"
	// sidecar/smtpproof/cmd/smtpproofcheck, built: what smtpedge checks a proof with.
	userTerminalProofCheckEnv = "UR_E2E_PROOF_CHECK"
	userTerminalConfirm       = " [y/N] "
	userTerminalUnlock        = "Password: "
)

type userTerminalSettings struct {
	pro bool
	// The account is as old as mail to the internet asks and has paid once, and ur is built with testdata/terminalmail
	// added.
	internet bool
	// the DNS root's key, for programs that hold its DS themselves
	rootKey *ecdsa.PrivateKey
	// Changes the world before it starts; nil changes nothing.
	world func(*WorldSettings)
	// Runs with the started world, before the account and the computer are there; nil does nothing.
	started func(*World)
	// more of the world's sidecar.yml, after its own lines (WorldSettings.SidecarYamlLines)
	sidecarYamlLines []string
}

// One person's computer with nothing but `ur`.
type userTerminal struct {
	world    *World
	network  *WorldNetwork
	ur       *s5NativeUr
	password string
}

// What a person types once prompt shows.
type userTerminalAnswer struct {
	prompt string
	answer string
	// the last ones alone: the command may end without this prompt
	optional bool
}

func TestE2eUserTerminalMailInsideTheNetworkOnCommunity(t *testing.T) {
	testE2eUserTerminalMailInsideTheNetwork(t, &userTerminalSettings{})
}

func TestE2eUserTerminalMailInsideTheNetworkOnPro(t *testing.T) {
	testE2eUserTerminalMailInsideTheNetwork(t, &userTerminalSettings{pro: true})
}

// Makes an address, sends a message to it and reads, searches, answers and deletes it, all inside the network.
func testE2eUserTerminalMailInsideTheNetwork(t *testing.T, settings *userTerminalSettings) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		terminal := newUserTerminal(t, ctx, binary, password, settings)

		address := terminal.addMailAddress(t, ctx, "dana")
		if listed := terminal.mail(t, ctx, "address", "ls"); !strings.Contains(listed, address) {
			t.Fatalf("ur mail address ls doesn't list %s: %q", address, listed)
		}

		const subject, body = "Ferry times", "The last ferry leaves at nine."
		letter := terminal.file(t, "letter.txt", body)
		confirm := []userTerminalAnswer{{prompt: userTerminalConfirm, answer: "y"}}
		sent, shown := terminal.enter(t, ctx, confirm, "mail", "send", "--to="+address, "--subject="+subject, "--file="+letter)
		if sent != address+": delivered\n" || !strings.Contains(shown, "send this to "+address+" from "+address+"?") {
			t.Fatalf("ur mail send to the person's own address: %q after %q", sent, shown)
		}
		message := terminal.awaitMessage(t, ctx, subject)
		read := terminal.mail(t, ctx, "read", message)
		for _, want := range []string{address, subject, body} {
			if !strings.Contains(read, want) {
				t.Fatalf("ur mail read lacks %q: %q", want, read)
			}
		}
		if found := terminal.mail(t, ctx, "search", "ferry"); !strings.Contains(found, message) {
			t.Fatalf("ur mail search doesn't find the message: %q", found)
		}

		const answer = "Then I'll take the one at eight."
		replied, _ := terminal.enter(t, ctx, confirm, "mail", "reply", message, "--file="+terminal.file(t, "answer.txt", answer))
		if replied != address+": delivered\n" {
			t.Fatalf("ur mail reply: %q", replied)
		}
		read = terminal.mail(t, ctx, "read", terminal.awaitMessage(t, ctx, "Re: "+subject))
		if !strings.Contains(read, answer) || !strings.Contains(read, "> "+body) {
			t.Fatalf("the answer lacks its text or the text it answers: %q", read)
		}

		terminal.enter(t, ctx, nil, "mail", "delete", message)
		if listed := terminal.mail(t, ctx, "ls"); strings.Contains(listed, message) {
			t.Fatalf("a deleted message is still listed: %q", listed)
		}

		// The computer can send to the internet itself, with nothing fetched first (owner decision 1214).
		status := &struct {
			Enabled bool `json:"enabled"`
			Sender  struct {
				Running bool `json:"running"`
			} `json:"sender"`
		}{}
		if err := json.Unmarshal([]byte(terminal.mail(t, ctx, "status", "--json")), status); err != nil || !status.Enabled || !status.Sender.Running {
			t.Fatalf("the network's mail should be on and its sender should run: %+v, %v", status, err)
		}
		// A new network can't mail the internet yet, and ur says from when it can.
		if shown := terminal.mail(t, ctx, "status"); !strings.Contains(shown, "internet:   mail to addresses outside the network can go out ") {
			t.Fatalf("ur mail status doesn't say when mail to the internet can go out: %q", shown)
		}
	})
}

func requireUserTerminal(t *testing.T) (binary string, password string) {
	t.Helper()
	binary, password = os.Getenv(nativePublicTlsBinaryEnv), os.Getenv(userTerminalPasswordEnv)
	if binary == "" || password == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to a ur built with this fixture's host table, and " + userTerminalPasswordEnv)
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "a real ur at its own addresses")
	return binary, password
}

// A server at the real ur's own addresses, with no network yet, and the listener of its one TLS ingress.
// With terminalSettings.internet its smtpedge checks mail proofs with the real check program.
func newUserTerminalWorld(t testing.TB, terminalSettings *userTerminalSettings) (*World, *sidecar.SidecarSettings, net.Listener) {
	t.Helper()
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	// ur takes the broker's address from the table by itself too
	client.Infer.ComputeServiceUrl = table.ComputeUrl()
	api, err := url.Parse(client.ApiUrl)
	if err != nil || !strings.HasPrefix(api.Host, "api.") || !strings.HasSuffix(api.Hostname(), ".example") {
		t.Fatalf("build the test and ur with the same .example host table, not %q", client.ApiUrl)
	}
	if port, err := strconv.Atoi(api.Port()); err != nil || port <= 1024 {
		t.Fatal("the private host table needs an unprivileged TLS port")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", api.Port()))
	if err != nil {
		t.Fatalf("bind the private TLS ingress: %v", err)
	}
	t.Cleanup(func() { listener.Close() })

	settings := DefaultWorldSettings()
	settings.NetworkCount = 0
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, terminalSettings.sidecarYamlLines...)
	settings.Hosts.DnsRoot = client.UserRoot + "."
	settings.Hosts.TlsEdgeRoot = client.UserRoot
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	if !terminalSettings.pro {
		// an account that signs up has no plan (the world gives each one a compute plan by itself)
		settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	}
	settings.T3.Domain = strings.TrimPrefix(api.Host, "api.")
	settings.T3.Sidecar.ApiOrigin = client.ApiUrl
	settings.T3.Sidecar.AuthOrigin = client.AuthUrl
	settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
	// the host table's user root stands right under example.
	settings.Dnssec.ParentZones = []string{".", "example."}
	settings.Dnssec.RootKey = terminalSettings.rootKey
	if terminalSettings.internet {
		check := os.Getenv(userTerminalProofCheckEnv)
		if !filepath.IsAbs(check) {
			t.Fatal(userTerminalProofCheckEnv + " must be the absolute path of a built smtpproofcheck")
		}
		settings.SmtpFixtureVerifier = func(ctx context.Context) sidecar.SmtpProofVerifier {
			config := &smtpedgeservice.SmtpEdgeConfig{Settings: smtpedgeservice.DefaultSmtpEdgeSettings()}
			verifier, err := smtpedgehost.NewProofVerifier(ctx, config, check)
			if err != nil {
				panic(err)
			}
			return verifier
		}
	}
	if terminalSettings.world != nil {
		terminalSettings.world(settings)
	}
	world := NewWorld(t, settings)
	t.Cleanup(world.Close)
	return world, client, listener
}

// A signed-up account with no device, and the one computer that joins it and so founds its network.
func newUserTerminal(t testing.TB, ctx context.Context, binary string, password string, terminalSettings *userTerminalSettings) *userTerminal {
	t.Helper()
	world, client, listener := newUserTerminalWorld(t, terminalSettings)
	if terminalSettings.started != nil {
		terminalSettings.started(world)
	}
	account, err := world.T3().AddNetwork(ctx, "dana")
	if err != nil {
		t.Fatal(err)
	}
	network := &WorldNetwork{T3Network: account}
	environment := []string{}
	if terminalSettings.internet {
		// before anything reads the account's standing, which is cached
		if err := worldAgeNetwork(ctx, network.NetworkId, 8*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		environment = userTerminalDns(t, world)
	}
	want := model.NetworkTierFree
	if terminalSettings.pro {
		want = model.NetworkTierPro
	}
	if terminalSettings.pro || terminalSettings.internet {
		if err := world.VerifyNetwork(ctx, network, terminalSettings.pro, nil); err != nil {
			t.Fatal(err)
		}
	}
	if tier := model.NetworkTierOf(ctx, network.NetworkId); tier != want {
		t.Fatalf("the account is on %s, not %s", tier, want)
	}
	session := signInUserTerminalAccount(t, ctx, world, network)

	ur := startS5NativeUrDaemon(t, ctx, binary, world, client, listener, nil, environment...)
	t.Cleanup(ur.close)
	if err := ur.waitReady(ctx); err != nil {
		t.Fatalf("ur daemon did not start: %v", err)
	}
	connectS5NativeUr(t, ctx, ur, world, network, "Bearer "+session)
	// base 1 is what the first device writes to found its network
	if err := s5Wait(ctx, func() error { return ur.status(ctx, 1) }); err != nil {
		t.Fatalf("ur did not found the network: %v", err)
	}
	return &userTerminal{world: world, network: network, ur: ur, password: password}
}

// The password of every account that a test signs up (T3.AddNetwork), which is not the computer's (userTerminalPasswordEnv).
const userTerminalPassword = "password"

// What the account's owner signs in with, beside the password.
func userTerminalLogin(t testing.TB, ctx context.Context, network *WorldNetwork) string {
	t.Helper()
	_, login, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
	if !ok {
		t.Fatal("the account has no owner")
	}
	return login
}

// The account's real password sign-in, as the person's browser makes it: its session.
func signInUserTerminalAccount(t testing.TB, ctx context.Context, world *World, network *WorldNetwork) string {
	t.Helper()
	var signedIn model.AuthLoginWithPasswordResult
	site1LoginCall(t, ctx, world.T3().Api(), http.MethodPost, "/auth/login-with-password", "",
		&model.AuthLoginWithPasswordArgs{UserAuth: userTerminalLogin(t, ctx, network), Password: userTerminalPassword}, &signedIn)
	if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
		t.Fatal("the account did not sign in")
	}
	return *signedIn.Network.ByJwt
}

// How long one step of a test may take. Its longest wait, a delivery's, ends within it.
const userTerminalStepTimeout = 150 * time.Second

// One step of a test: what fails in it is reported with its name and ends the step, not the test.
type userTerminalStep struct {
	testing.TB
	name   string
	failed atomic.Bool
}

func (self *userTerminalStep) Errorf(format string, args ...any) {
	self.TB.Helper()
	self.failed.Store(true)
	self.TB.Errorf("%s: %s", self.name, fmt.Sprintf(format, args...))
}

func (self *userTerminalStep) Error(args ...any) {
	self.TB.Helper()
	self.Errorf("%s", strings.TrimSuffix(fmt.Sprintln(args...), "\n"))
}

func (self *userTerminalStep) FailNow() {
	self.failed.Store(true)
	self.TB.Fail()
	runtime.Goexit()
}

func (self *userTerminalStep) Fatalf(format string, args ...any) {
	self.TB.Helper()
	self.Errorf(format, args...)
	runtime.Goexit()
}

func (self *userTerminalStep) Fatal(args ...any) {
	self.TB.Helper()
	self.Error(args...)
	runtime.Goexit()
}

// Runs one step within its own time and answers whether it passed. The test goes on after a step that failed, so that one
// run shows more than its first fault.
func (self *userTerminal) step(t testing.TB, ctx context.Context, name string, run func(t testing.TB, ctx context.Context)) bool {
	t.Helper()
	stepCtx, cancel := context.WithTimeout(ctx, userTerminalStepTimeout)
	defer cancel()
	step := &userTerminalStep{TB: t, name: name}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(step, stepCtx)
	}()
	<-done
	took := time.Since(start).Round(time.Millisecond)
	if !step.failed.Load() {
		t.Logf("step passed: %s (%s)", name, took)
		return true
	}
	statusCtx, cancelStatus := context.WithTimeout(ctx, 15*time.Second)
	defer cancelStatus()
	status, err := self.ur.run(statusCtx, "mail", "status")
	t.Logf("step FAILED: %s (%s); ur mail status: %v\n%s", name, took, err, status)
	return false
}

// ur mail address add on a network that has no mail yet, approved by this computer's unlock: once for the address, and
// once for this computer to receive the network's mail.
func (self *userTerminal) addMailAddress(t testing.TB, ctx context.Context, name string) string {
	t.Helper()
	unlock := userTerminalAnswer{prompt: userTerminalUnlock, answer: self.password}
	added, shown := self.enter(t, ctx, []userTerminalAnswer{unlock, unlock}, "mail", "address", "add", name)
	address := strings.TrimSuffix(added, "\n")
	if localPart, domain, found := strings.Cut(address, "@"); !found || localPart != name || domain == "" || strings.ContainsAny(address, "\n ") {
		t.Fatalf("ur mail address add printed %q after %q", added, shown)
	}
	return address
}

// Writes text to a file on the person's computer and returns its path.
func (self *userTerminal) file(t testing.TB, name string, text string) string {
	t.Helper()
	path := filepath.Join(self.ur.dir, name)
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// One ur mail command that asks nothing, and what it prints.
func (self *userTerminal) mail(t testing.TB, ctx context.Context, args ...string) string {
	t.Helper()
	return self.run(t, ctx, append([]string{"mail"}, args...)...)
}

// One ur command that asks nothing, and what it prints.
func (self *userTerminal) run(t testing.TB, ctx context.Context, args ...string) string {
	t.Helper()
	command := self.ur.command(ctx, args...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.Output()
	if err != nil {
		t.Fatalf("ur %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(stdout)
}

// The id of the message with subject, once ur mail ls lists it.
func (self *userTerminal) awaitMessage(t testing.TB, ctx context.Context, subject string) string {
	t.Helper()
	id := ""
	if err := s5Wait(ctx, func() error {
		list := &struct {
			Messages []*struct {
				Id      string `json:"id"`
				Subject string `json:"subject"`
			} `json:"messages"`
		}{}
		listed := self.mail(t, ctx, "ls", "--json")
		if err := json.Unmarshal([]byte(listed), list); err != nil {
			return err
		}
		for _, message := range list.Messages {
			if message.Subject == subject {
				id = message.Id
				return nil
			}
		}
		return fmt.Errorf("ur mail ls lists no %q: %s", subject, listed)
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// Runs one command on a terminal of its own and types each of answers once its prompt shows, in order. Returns stdout and
// what the terminal showed beside it. A command that fails, or ends before the last prompt, fails the test.
func (self *userTerminal) enter(t testing.TB, ctx context.Context, answers []userTerminalAnswer, args ...string) (stdout string, shown string) {
	t.Helper()
	command := self.ur.command(ctx, args...)
	var output bytes.Buffer
	command.Stdout = &output
	screen, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %s: %v", strings.Join(args, " "), err)
	}
	defer screen.Close()
	// a prompt's own program can keep the terminal open after ur was stopped
	defer context.AfterFunc(ctx, func() { screen.Close() })()
	var transcript bytes.Buffer
	var buffer [4096]byte
	answered, from := 0, 0
	for {
		n, readErr := screen.Read(buffer[:])
		transcript.Write(buffer[:n])
		for answered < len(answers) {
			index := bytes.Index(transcript.Bytes()[from:], []byte(answers[answered].prompt))
			if index < 0 {
				break
			}
			from += index + len(answers[answered].prompt)
			if _, err := io.WriteString(screen, answers[answered].answer+"\n"); err != nil {
				t.Fatalf("answer ur %s: %v", strings.Join(args, " "), err)
			}
			answered += 1
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) && ctx.Err() == nil {
				t.Errorf("read the terminal of ur %s: %v", strings.Join(args, " "), readErr)
			}
			break
		}
	}
	err = command.Wait()
	shown = strings.ReplaceAll(transcript.String(), "\r\n", "\n")
	if strings.Contains(shown, self.password) {
		t.Fatal("the terminal showed the password")
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run ur %s: %v", strings.Join(args, " "), err)
	}
	for answered < len(answers) && answers[answered].optional {
		answered += 1
	}
	if err != nil || answered != len(answers) {
		t.Fatalf("ur %s: %v, %d of %d prompts came: %q%q", strings.Join(args, " "), err, answered, len(answers), output.String(), shown)
	}
	return output.String(), shown
}
