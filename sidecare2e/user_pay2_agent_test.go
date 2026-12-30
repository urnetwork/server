//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-2: an agent that types a person's code and yes, in a process of its own under ur's hook.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

const userPay2AgentEnv = "SIDECAR_E2E_PAY2_AGENT"

// What PAY-2's agent process does: open its session through ur's hook, then run one ur command.
type userPay2AgentArgs struct {
	ParentPid int
	Binary    string
	Event     json.RawMessage
	Args      []string
}

// An agent on Dana's laptop, with a terminal of its own, types the code and the yes a person would. The daemon refuses
// both by name, since the agent's process is among the caller's ancestors.
type userPay2Agent struct {
	native *s5NativeUr
	calls  int
}

// Runs `ur compute args` under the agent, answering its prompt with yes, and requires the daemon's refusal on stderr:
// each of these asks for the person's yes, which no agent gives (sidecar's daemon_method_rules.go).
func (self *userPay2Agent) refused(ctx context.Context, t testing.TB, displayed, prompt string, args ...string) {
	t.Helper()
	reason := sidecar.ErrDaemonMethodPersonOnly.Error()
	call, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	self.calls++
	event, err := json.Marshal(map[string]any{
		"hook_event_name": "SessionStart", "source": "startup", "model": "recorded-model",
		"session_id": fmt.Sprintf("pay2-agent-%d", self.calls), "cwd": self.native.dir,
		"transcript_path": filepath.Join(self.native.dir, "pay2-agent.jsonl"), "permission_mode": "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := self.native.command(call, append([]string{"compute"}, args...)...)
	data, err := json.Marshal(&userPay2AgentArgs{ParentPid: os.Getpid(), Binary: self.native.binary, Event: event, Args: cmd.Args[1:]})
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Path, cmd.Args = fixture, []string{fixture, "-test.run=^TestUserPay2AgentProcess$"}
	cmd.Env = append(slices.Clone(cmd.Env), userPay2AgentEnv+"="+string(data))
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	output, err := answerUserCliPrompt(t, cmd, displayed, prompt, "yes", nil)
	if err == nil || !strings.Contains(diagnostic.String(), reason) {
		t.Fatalf("ur compute %s under an agent: %v, want %q: %s%s", args[0], err, reason, output, diagnostic.String())
	}
}

// An agent may neither redeem the code, accept the clause nor refund the pack, and each reads as before. The daemon's
// dispatch refuses each of the three as the person's alone, before the act is asked for (DESIGN 5.8, 16.6; owner
// decision 47).
func checkUserPay2AgentRedeem(ctx context.Context, t testing.TB, native *s5NativeUr, code string) {
	t.Helper()
	agent := &userPay2Agent{native: native}
	agent.refused(ctx, t, "Redeem the promotion code …"+code[len(code)-4:], "for this network? [y/N] ",
		"redeem", code)
}

// Holds that an agent cannot accept the web search terms in its person's place.
func checkUserPay2AgentTerms(ctx context.Context, t testing.TB, native *s5NativeUr, text, prompt string) {
	t.Helper()
	agent := &userPay2Agent{native: native, calls: 1}
	agent.refused(ctx, t, text, prompt, "terms", "accept")
}

// Holds that an agent cannot refund a lot.
func checkUserPay2AgentRefund(ctx context.Context, t testing.TB, native *s5NativeUr, lotId sidecar.Id) {
	t.Helper()
	agent := &userPay2Agent{native: native, calls: 2}
	agent.refused(ctx, t, fmt.Sprintf("Refund what is unspent of lot %s to its card? What it paid for stays charged.", lotId), "[y/N] ",
		"refund", lotId.String())
}

// The agent process itself.
func TestUserPay2AgentProcess(t *testing.T) {
	data := os.Getenv(userPay2AgentEnv)
	if data == "" {
		t.Skip("subprocess of PAY-2's agent")
	}
	fail := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "PAY-2's agent: %s: %v\n", what, err)
		os.Exit(3)
	}
	args := &userPay2AgentArgs{}
	if err := json.Unmarshal([]byte(data), args); err != nil || args.ParentPid != os.Getppid() || !filepath.IsAbs(args.Binary) || len(args.Args) < 2 {
		fail("invalid arguments", err)
	}
	hook := exec.CommandContext(t.Context(), args.Binary, "hook", userRecordHarnessName, "--required")
	hook.Stdin = bytes.NewReader(args.Event)
	if output, err := hook.CombinedOutput(); err != nil {
		fail("open the session: "+string(output), err)
	}
	command := exec.CommandContext(t.Context(), args.Binary, args.Args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := command.Run()
	if command.ProcessState == nil {
		fail("run ur", err)
	}
	os.Exit(command.ProcessState.ExitCode())
}
