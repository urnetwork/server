//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Human-only input at Dana's terminal: ur secrets add keeps a value she types with no echo, and a harness's shell gets
// no such prompt.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How many commands' refusals shown holds that say they are the person's alone: the daemon's, whose rules look at who
// calls (owner decision 1171), or the one of a command that a harness's process runs.
func userPersonOnlyRefusals(shown string) int {
	return strings.Count(shown, sidecar.ErrDaemonMethodPersonOnly.Error()) + strings.Count(shown, "no harness process among its ancestors")
}

// One question a command asks on its terminal, and what the person types.
type userHumanPrompt struct {
	prompt string
	answer string
}

// Runs cmd on a terminal of its own, answers its prompts in order as they appear, and returns all the terminal showed.
func userHumanTerminal(t testing.TB, cmd *exec.Cmd, prompts ...userHumanPrompt) (string, error) {
	t.Helper()
	return userHumanTerminalWith(t, cmd, func() {}, prompts...)
}

// userHumanTerminal, with started called once the process runs and before any prompt is answered.
func userHumanTerminalWith(t testing.TB, cmd *exec.Cmd, started func(), prompts ...userHumanPrompt) (string, error) {
	t.Helper()
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open Dana's terminal: %v", err)
	}
	defer terminal.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	started()
	shown, seen := &bytes.Buffer{}, 0
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		shown.Write(buffer[:n])
		if 0 < len(prompts) {
			if at := bytes.Index(shown.Bytes()[seen:], []byte(prompts[0].prompt)); 0 <= at {
				if _, err := io.WriteString(terminal, prompts[0].answer+"\n"); err != nil {
					t.Fatalf("type at Dana's terminal: %v", err)
				}
				seen += at + len(prompts[0].prompt)
				prompts = prompts[1:]
			}
		}
		if readErr != nil {
			// the command closed the terminal
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatalf("read Dana's terminal: %v", readErr)
			}
			break
		}
	}
	err = cmd.Wait()
	casePrinted(cmd, shown.String())
	if err == nil && len(prompts) != 0 {
		err = fmt.Errorf("the command never asked %q", prompts[0].prompt)
	}
	return shown.String(), err
}

// Serves the saved-secret methods from a real daemon on Dana's laptop to the stock ur. The case's last scan reads the
// daemon's log and all that it and ur left in their folders.
func newUserHumanCli(ctx context.Context, t testing.TB, executable string, dana *userHumanWorld) *userGatewayCli {
	t.Helper()
	// a Unix socket's path is short, which the test's own temporary directory is not
	directory, err := os.MkdirTemp("", "ur-human-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	dana.privacy.AddDirectory(sidecartest.PrivacyClassStore, directory)
	const instance = "human-case"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: dana.owner.Settings.LocalSettings,
		Log: &userPlanAppLog{printed: connect.DefaultLogger(), kept: dana.privacy.Logger("laptop daemon log")},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	running := dana.owner.Sidecar()
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range sidecar.HumanSecretsDaemonMethods(userHumanUnderHarness(running)) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "UR_INSTANCE=" + instance,
		"PATH=" + filepath.Dir(executable) + ":" + os.Getenv("PATH"), "TERM=dumb",
	}}
}

// Whether a harness of running's is above a call's process, as cli's urSupportUnderHarness decides it on a daemon of one
// network.
func userHumanUnderHarness(running *sidecar.Sidecar) func(context.Context, *sidecar.DaemonCall) bool {
	return func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Hello == nil || call.Hello.PeerPid <= 0 || running.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}
}

// Dana saves a registry password at her laptop's terminal. Nothing echoes it, a harness's shell is refused before it
// is asked anything, and the saved value fills a call on her phone after one confirmation.
func TestE2eUserHuman4SecretsAdd(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-4")
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "HUMAN-4", nil)
	executable := buildUserGatewayUr(t)
	runUserHuman(t, closing, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		const name = "deploy registry"
		password := dana.typed("typed registry password")
		cli := newUserHumanCli(ctx, t, executable, dana)

		// A harness on the laptop is a run bound to its process, and this shell is that process.
		laptop := dana.owner.Sidecar()
		runs, err := laptop.Runs()
		if err != nil {
			t.Fatal(err)
		}
		harnessRunId := newUserSafeRun(ctx, t, runs)
		shell := cli.command(ctx, "/bin/sh", "-c", `echo ready; read go; ur secrets add "`+name+`"; echo "ur ended $?"`)
		var identity sidecar.ProcessIdentity
		shown, err := userHumanTerminalWith(t, shell, func() {
			process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			identity = process.Identity
			if err := runs.SetProcess(ctx, harnessRunId, identity); err != nil {
				t.Fatal(err)
			}
		}, userHumanPrompt{prompt: "ready", answer: "go"})
		if err != nil || !identity.Known() {
			t.Fatalf("the harness's shell: %v\n%s", err, shown)
		}
		if userPersonOnlyRefusals(shown) == 0 || strings.Contains(shown, "ur ended 0") ||
			strings.Contains(shown, "Choose a destination") || strings.Contains(shown, "Value (hidden") {
			t.Fatalf("ur secrets add under a harness: %s", shown)
		}

		shown, err = userHumanTerminal(t, cli.command(ctx, executable, "secrets", "add", name),
			userHumanPrompt{prompt: "Choose a destination number: ", answer: "1"},
			userHumanPrompt{prompt: "[y/N] ", answer: "y"},
			userHumanPrompt{prompt: "Value (hidden, no one-time codes): ", answer: password})
		if err != nil {
			t.Fatalf("ur secrets add: %v\n%s", err, strings.ReplaceAll(shown, password, "[typed value]"))
		}
		dana.showsTerminal("ur secrets add", shown, userHumanConnection, "https://"+userHumanRegistryHost+":443")
		// the secret she saved, whose value the network's devices share sealed
		dana.statements = append(dana.statements, "repo_create(secret) by laptop")
		origin := "https://" + userHumanRegistryHost + ":443"
		if strings.Contains(shown, password) || !strings.Contains(shown, "1. \""+userHumanConnection+"\"") || !strings.Contains(shown, origin) {
			t.Fatalf("ur secrets add showed the value, or not where it goes:\n%s", strings.ReplaceAll(shown, password, "[typed value]"))
		}
		listed, err := cli.command(ctx, executable, "secrets", "ls").CombinedOutput()
		if err != nil || !strings.Contains(string(listed), `"`+name+`"`) || !strings.Contains(string(listed), "last used never") {
			t.Fatalf("ur secrets ls: %v\n%s", err, listed)
		}
		userRecoveryWait(ctx, t, "the laptop's saved secret on the phone", func() (bool, error) {
			saved := dana.savedSecrets(t)
			return len(saved) == 1 && saved[0].Name == name && saved[0].Destination.Origin == origin, nil
		})
		// the registry's connection, and the secret she saved
		dana.shareSealed(ctx, t, 2)

		dialog := dana.openDialog(t)
		agent := dana.newAgent(ctx, t, "build-helper", []string{"service_call"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Push my image"}, "push", "service_call",
				userHumanCall(t, "POST", "/v1/push", map[string]string{"password": "⟦secret:" + name + "⟧"})),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "push"}, "I wait for Dana."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call push"}, "The push is done."),
		})
		if err := agent.view.Prompt(agent.agentId, "Push my image."); err != nil {
			t.Fatal(err)
		}
		asked := dialog.await(ctx, t)
		agent.awaitCalls(ctx, t, 2)
		if field := asked.Fields.Get(0); asked.Fields.Len() != 1 || *field != (sdk.SidecarHumanInputField{Label: name, Saved: true}) {
			t.Fatalf("the saved secret's confirmation: %+v", field)
		}
		stock.outage(ctx, t, dana, func() {
			if still := dialog.await(ctx, t); still.Version != asked.Version {
				t.Fatalf("the waiting confirmation moved without Dana: %+v", still)
			}
			dana.registry.requireTaken(t)
		})
		dialog.submit(t, asked, userHumanUse{}, "")
		if outcome := agent.awaitResumed(ctx, t, "push"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the confirmed push ended %q", outcome)
		}
		agent.awaitCalls(ctx, t, 3)
		dana.registry.requireTaken(t, userHumanTaken{host: userHumanRegistryHost, value: password})
		dana.captureAgent(t, agent)
		dana.sent("/v1/push", 1)
		// the key of her redactions, which the saved secret is the first of: her phone makes it
		dana.statements = append(dana.statements, "repo_create(secret) by phone")
		stock.pass()
	})
}
