//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The DUE cases' laptop as its person uses it: ur's daemon, the desktop app in
// remote mode and the ur command in a terminal, all on one Harness.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The laptop's daemon with the two views its person has of it.
type dueDesktop struct {
	stack  *dueStack
	core   *sidecar.Sidecar
	daemon *sidecar.Daemon
	app    *sdk.Sidecar
	cli    *userGatewayCli
}

// The ur command the runner built, or one built from the paired source.
func dueTerminal(t *testing.T) string {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		return buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the supplied ur CLI path must be absolute")
	}
	return executable
}

// Runs the laptop's daemon with the methods the released one serves its person's app and terminal.
func (self *dueStack) desktop(ctx context.Context, t testing.TB, executable string) (*dueDesktop, func()) {
	t.Helper()
	return self.daemonOf(ctx, t, executable, self.laptop.Sidecar())
}

// The same on another machine of Dana's.
func (self *dueStack) daemonOf(ctx context.Context, t testing.TB, executable string, core *sidecar.Sidecar) (*dueDesktop, func()) {
	t.Helper()
	directory := t.TempDir()
	state := filepath.Join(directory, "state", "ur", self.settings.Instance)
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: self.settings.Instance, Home: directory, StateDirectory: state,
		Version: sidecar.Version, SocketPath: filepath.Join(directory, "ur", self.settings.Instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	settingsMethods := sidecar.HarnessInstructionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Sidecar == nil || call.Hello == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	})
	// ur threads counts what waits for the person's yes, and says so where it can't
	settingsMethods = append(settingsMethods, sidecar.DaemonApprovalsAppMethods()...)
	for _, method := range append(daemon.HarnessMethods(), settingsMethods...) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Setenv("XDG_RUNTIME_DIR", directory)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.settings.Instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		daemon.Close()
		<-done
		t.Fatal(err)
	}
	desktop := &dueDesktop{stack: self, core: core, daemon: daemon, app: app, cli: &userGatewayCli{executable: executable, home: directory,
		instance: self.settings.Instance, env: []string{
			"HOME=" + directory, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"),
			"XDG_CONFIG_HOME=" + directory, "UR_INSTANCE=" + self.settings.Instance, "TERM=dumb", "TZ=" + self.zonePath,
		}}}
	return desktop, func() {
		app.Close()
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("end the laptop's daemon: %v", err)
		}
	}
}

// Opens a named agent from the desktop app and gives its workspace the login code.
func (self *dueDesktop) openAgent(ctx context.Context, t testing.TB, name, model string, tools ...string) (*dueAgent, func()) {
	t.Helper()
	return self.openChoice(ctx, t, &dueChoice{Name: name, Model: model, Tools: tools})
}

// The same with everything Dana chooses for it.
func (self *dueDesktop) openChoice(ctx context.Context, t testing.TB, choice *dueChoice) (*dueAgent, func()) {
	t.Helper()
	parent := t.TempDir()
	harness, err := self.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(parent))
	parent = harness.WorkspaceParentForTest()
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	return self.stack.openAgent(ctx, t, view, self.core, parent, choice)
}

// What ur prints for args in Dana's terminal, her answer given at its prompt where it asks one.
func (self *dueDesktop) terminal(ctx context.Context, t testing.TB, prompt, answer string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.stack.settings.TerminalTimeout)
	defer cancel()
	command := self.cli.command(ctx, self.cli.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open Dana's terminal: %v", err)
	}
	defer terminal.Close()
	var output bytes.Buffer
	var buffer [4096]byte
	answered := prompt == ""
	for {
		n, readErr := terminal.Read(buffer[:])
		output.Write(buffer[:n])
		if !answered && strings.Contains(output.String(), prompt) {
			answered = true
			if _, err := io.WriteString(terminal, answer+"\n"); err != nil {
				t.Fatal(err)
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, syscall.EIO) && !errors.Is(readErr, io.EOF) {
				t.Fatal(readErr)
			}
			break
		}
	}
	text := strings.ReplaceAll(output.String(), "\r\n", "\n")
	if err := command.Wait(); err != nil || !answered {
		t.Fatalf("ur %s asked=%t and ended with %v:\n%s", strings.Join(args, " "), answered, err, text)
	}
	self.stack.keepsText(self.stack.deviceName(self.core), due26TerminalView, text)
	return text
}

// A laptop with cores and memory to spare all through a case, whatever the machine under the test does meanwhile.
type dueIdleHost struct{}

func (dueIdleHost) WatchPressure(func()) func() { return func() {} }

// A machine at rest with eight cores and room to spare.
func (dueIdleHost) Measure(_ context.Context, sample *sidecar.HarnessHostSample) error {
	sample.Physical, sample.Logical, sample.Load = 8, 8, 0.1
	sample.Battery, sample.Thermal = 1, "nominal"
	sample.Total, sample.Available = 64*1024*1024*1024, 48*1024*1024*1024
	sample.Volumes = []sidecar.HarnessHostVolume{{Name: "workspace", Total: 1024 * 1024 * 1024 * 1024, Free: 512 * 1024 * 1024 * 1024}}
	return nil
}

// Has the laptop answer once on each of these models, as it has on any other day. It runs a model it never measured
// alone, and only then knows what fits beside it (§35.13).
func (self *dueDesktop) usedBefore(ctx context.Context, t testing.TB, models ...string) {
	t.Helper()
	for i, model := range models {
		agent, closeAgent := self.openAgent(ctx, t, fmt.Sprintf("dana-earlier-%d", i+1), model, "read")
		script := self.stack.script(model)
		hello := script.turn(t, "Hello, Dana.")
		if err := agent.view.Prompt(agent.id, "Say hello."); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, hello)
		hello.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		closeAgent()
	}
}
