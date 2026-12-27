//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-5 from the command line: stock ur on Dana's laptop lists her harnesses and carries the management link's lines.
package sidecare2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
)

// The lines a management session opens with: this build's handshake, then the agents' list.
func userBot5CliLines(t testing.TB) []string {
	t.Helper()
	hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, sidecar.HarnessRpcHarnessUr)
	lines := []string{}
	for _, command := range []map[string]any{
		{"id": "hello", "type": sidecar.HarnessRpcHello, "version": hello.Version, "pi": hello.Pi, "mode": hello.Mode, "harness": hello.Harness},
		{"id": "agents", "type": sidecar.HarnessRpcListAgents},
	} {
		line, err := json.Marshal(command)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	return lines
}

// Types lines at ur's terminal, each once the one before it is answered, then ends the input. Its answers come back.
func typeUserBot5Cli(ctx context.Context, t testing.TB, laptop *s5NativeUr, lines []string, args ...string) []*sidecar.HarnessRpcResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := laptop.command(ctx, args...)
	stdout, output := io.Pipe()
	command.Stdout = output
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	ended := make(chan error, 1)
	go func() {
		err := command.Wait()
		output.Close()
		ended <- err
	}()
	answers := bufio.NewScanner(stdout)
	responses := []*sidecar.HarnessRpcResponse{}
	for _, line := range lines {
		if _, err := io.WriteString(terminal, line+"\n"); err != nil {
			t.Fatalf("type to ur %v: %v", args, err)
		}
		if !answers.Scan() {
			t.Fatalf("ur %v ended after %d answers: %v", args, len(responses), errors.Join(answers.Err(), <-ended))
		}
		response, err := sidecar.ParseHarnessRpcResponse(answers.Bytes())
		if err != nil {
			t.Fatalf("read ur's answer: %v", err)
		}
		responses = append(responses, response)
	}
	// the terminal's end of input
	if _, err := io.WriteString(terminal, "\x04"); err != nil {
		t.Fatal(err)
	}
	if answers.Scan() {
		t.Fatalf("ur answered a line nobody typed: %s", answers.Text())
	}
	if err := <-ended; err != nil {
		t.Fatalf("ur %v: %v", args, err)
	}
	return responses
}

// The laptop's Harness answers its person at her terminal, and nobody else: the same lines from a script are refused.
// Its list names her desk.
func TestE2eUserBot5Terminal(t *testing.T) {
	run := newUserVariantRun(t, "BOT-5", "node")
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "BOT-5's terminal")
	closing := newCaseClose(t, "BOT-5", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana reads which harnesses her laptop may reach"
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, client := newUserBot4CliWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-remote-terminal", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's desk", err, nil)
		}
		desk := network.Owner().Sidecar()
		// A chaos run loses api's answer to the desk's statement of its key. Dana is told that it is signed and goes again,
		// and her next review finds the key standing.
		control, closeControl := userBot5DaemonControl(ctx, desk)
		defer closeControl()
		disturbed := run.Disturb(t, world, 0, 1, userLostConfigDelta())
		if told := confirmUserBot5Key(ctx, t, desk, control); run.Chaos && errors.Is(told, sidecar.ErrSidecarActPending) {
			registerUserBot5Key(ctx, t, desk, control)
		} else if told != nil {
			t.Fatalf("confirm the review of the desk's SSH key: %v", told)
		}
		disturbed()
		deskId := desk.Identity().SidecarId
		laptop, binding := bindUserBot4Laptop(ctx, t, world, client, network, binary)
		// before the world, whose api its daemon would go on asking
		defer laptop.close()

		lines := userBot5CliLines(t)
		piped, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		script := laptop.command(piped, "harness", "rpc", "--manage")
		script.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
		if output, err := script.CombinedOutput(); err == nil || !strings.Contains(string(output), "may not manage this Harness") {
			t.Fatalf("a script managed Dana's Harness: %v\n%s", err, output)
		}
		responses := typeUserBot5Cli(ctx, t, laptop, lines, "harness", "rpc", "--manage")
		for index, name := range []string{sidecar.HarnessRpcHello, sidecar.HarnessRpcListAgents} {
			if response := responses[index]; !response.Success || response.Command != name {
				t.Fatalf("the laptop answered %s with %+v", name, response)
			}
		}

		// the laptop reads the desk's key from the signed config as its daemon follows it
		listing, stopListing := context.WithTimeout(ctx, 30*time.Second)
		defer stopListing()
		if err := s5Wait(listing, func() error {
			output, err := laptop.run(listing, "harness", "ls", "--json")
			if err != nil {
				return fmt.Errorf("ur harness ls: %w", err)
			}
			list := &sidecar.RemoteHarnessList{}
			if err := json.Unmarshal([]byte(output), list); err != nil {
				return fmt.Errorf("read ur harness ls: %w\n%s", err, output)
			}
			if !slices.ContainsFunc(list.Harnesses, func(row *sidecar.RemoteHarnessListEntry) bool { return row.Id == "device:"+deskId.String() }) {
				return fmt.Errorf("the laptop's list does not name Dana's desk:\n%s", output)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		const listed = "harness in the laptop's list"
		list := func(ctx context.Context) (string, error) { return laptop.run(ctx, "harness", "ls", "--json") }
		closing.Effects().Did(listed, "device:"+deskId.String())
		closing.Effects().Read(listed, func(ctx context.Context) ([]string, error) {
			output, err := list(ctx)
			if err != nil {
				return nil, err
			}
			found := &sidecar.RemoteHarnessList{}
			if err := json.Unmarshal([]byte(output), found); err != nil {
				return nil, err
			}
			ids := []string{}
			for _, row := range found.Harnesses {
				ids = append(ids, row.Id)
			}
			return ids, nil
		})
		closing.Screens().Reads("laptop", "ur harness ls", list)
		closing.Screens().Says("laptop", "ur harness ls", "device:"+deskId.String())
		expectUserBotNetwork(closing, network, nil, map[sidecar.Id]string{deskId: "desk", binding.SidecarId: "laptop"},
			"key_register by desk", "sidecar_admit by desk")
		closing.finish(ctx, t)
		run.Complete()
	})
}
