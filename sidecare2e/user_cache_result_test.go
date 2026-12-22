//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-23: a test command's long log, on the enrolled machine that runs an agent's commands. The commands run under
// the container's own bash as this test's user, in place of the agents' container an enclave boots.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache23Prompt = "Run the tests and tell me which check failed."
	userCache23Checks = 6000
	userCache23Failed = 3217
	userCache23From   = 3210
	userCache23Lines  = 15
	userCache23Answer = "Check 3217 failed: the rehearsal is on Monday, and the plan says Tuesday."
	userCache23Window = 200_000
	// The most of a result a turn holds: an eighth of the model's working budget, itself within its window, at four
	// bytes a token (DESIGN-COMPUTE §31.5).
	userCache23Cap = userCache23Window / 8 * 4
)

// The notice a cut result ends with, as the model reads it.
var userCache23Notice = regexp.MustCompile(`This result has (\d+) lines, and lines (\d+) to (\d+) were left out\. result_read with id "([^"]+)" and from (\d+) reads them`)

// The line that stands where the view leaves the middle out.
var userCache23Marker = regexp.MustCompile(`\n\[\.\.\. lines (\d+) to (\d+), (\d+) bytes, left out \.\.\.\]\n`)

// Dana's agent runs the tests, whose log is far past what a turn should carry. The turn holds the log's two ends and
// how to read the rest, the agent reads the lines that failed, and her other device reads the whole log in the record.
func TestE2eUserCache23(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-23")
	closing := newCache21DeskClose(t, "CACHE-23", cache21DeskNothingMoney)
	requireUserSdkFixture(t)
	executable := cache21DeskUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		listed := computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)
		listed.ContextWindow = userCache23Window
		scripted, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{listed}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, scripted.Manifest())
		worldSettings := DefaultWorldSettings()
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		canary := world.T3().Net().Capture().CanaryText("CACHE-23 test log")

		commands := &userCache23Container{directory: t.TempDir()}
		log := userCache23Log(canary)
		commands.write(t, "run-tests", fmt.Sprintf(`for ((i = 1; i <= %d; i++)); do
	if ((i == %d)); then
		echo "not ok %d - %s: want Monday, got Tuesday"
	else
		printf 'ok %%04d - the rehearsal plan check passed\n' "$i"
	fi
done
echo "1 of %d checks failed: %d"
exit 1
`, userCache23Checks, userCache23Failed, userCache23Failed, canary, userCache23Checks, userCache23Failed))
		network, err := world.AddNetwork(ctx, "dana-long-log", 2, func(name string, settings *sidecar.SidecarSettings) {
			if strings.HasSuffix(name, "-1") {
				if err := settings.Harness.SetContainerForTest(commands); err != nil {
					t.Error(err)
				}
			}
		})
		if err != nil {
			t.Fatalf("enroll Dana's laptop and her build machine: %v", err)
		}
		laptop, builder := network.Owner(), network.Clients[1]
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		whole := userCache23Result(t, log)
		// The model reads the pointer and the summary the view shows it, then asks for the lines that failed.
		read := userCache23Pointer{}
		model := &userCache23Model{ScriptedModel: scripted, before: func(request *sidecar.InferRequest) error {
			last := request.Messages[len(request.Messages)-1]
			if last.ToolCallId != "tests" {
				return nil
			}
			if err := read.parse(last.Text()); err != nil {
				return err
			}
			arguments, err := json.Marshal(map[string]any{"id": read.id, "from": userCache23From, "lines": userCache23Lines})
			if err != nil {
				return err
			}
			return scripted.Script(
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "tests"}, ToolCalls: []*computetest.ScriptedToolCall{
					{Id: "part", Name: sidecar.HarnessToolResultRead, Arguments: string(arguments)},
				}, Usage: &sidecar.InferUsage{InputTokens: 1, OutputTokens: 1}},
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "part"}, Text: []string{userCache23Answer},
					Usage: &sidecar.InferUsage{InputTokens: 1, OutputTokens: 1}},
			)
		}}
		if err := scripted.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userCache23Prompt},
			ToolCalls: cache21DeskPlanned(t, "tests", "Run the tests", cache21DeskCall(t, "tests", "bash", map[string]string{"command": "bash run-tests"})),
			Usage:     &sidecar.InferUsage{InputTokens: 1, OutputTokens: 1}}); err != nil {
			t.Fatal(err)
		}
		if err := builder.Sidecar().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		desk := newCache21Desk(ctx, t, world, executable, vaultId, builder, laptop)
		agent := desk.enclaveAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-tests", Model: computetest.ScriptedModelDefaultName,
			Tools: []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolResultRead}})
		turn := desk.prompt(ctx, agent, userCache23Prompt)
		if answer := turn.answer(agent); answer != userCache23Answer {
			t.Fatalf("the app showed the answer %q after\n%s", answer, turn.results())
		}
		if tools := turn.of(agent, sidecar.HarnessEventToolExecutionEnd); len(tools) != 3 || commands.runs != 1 {
			t.Fatalf("the app showed %d tool results over %d commands:\n%s", len(tools), commands.runs, turn.results())
		}
		stock.at(ctx, desk, agent.Run().Id(), 0, 2)

		calls := scripted.Calls()
		if len(calls) != 3 || scripted.Remaining() != 0 {
			t.Fatalf("the run made %d calls, wanted three", len(calls))
		}
		// the plan, the tests and their two results, then the reading and its own
		cache21DeskAppended(t, calls[0].Request, calls[1].Request, 3)
		cache21DeskAppended(t, calls[1].Request, calls[2].Request, 2)
		// The turn after the tests grew by the log's two ends and the pointer.
		result := calls[1].Request.Messages[len(calls[1].Request.Messages)-1].Text()
		shown, notice := userCache23Marker.FindStringSubmatchIndex(result), userCache23Notice.FindStringSubmatch(result)
		if shown == nil || notice == nil {
			t.Fatalf("the turn held %d bytes with no cut and pointer in them", len(result))
		}
		start := strings.Index(result, whole[:64])
		if start < 0 {
			t.Fatal("the turn does not hold the head of the command's result")
		}
		head := result[start:shown[0]]
		left, err := strconv.Atoi(result[shown[6]:shown[7]])
		if err != nil || !strings.HasPrefix(whole, head) {
			t.Fatal("the turn's head is not the command's own")
		}
		tail := whole[len(head)+left:]
		if tail == "" || !strings.HasPrefix(result[shown[1]:], tail) || !strings.Contains(tail, fmt.Sprintf("checks failed: %d", userCache23Failed)) {
			t.Fatal("the turn's tail is not the log's end with its summary")
		}
		if first := result[shown[2]:shown[3]]; first != notice[2] || result[shown[4]:shown[5]] != notice[3] || notice[5] != first {
			t.Fatalf("the cut and its pointer name different lines: %v", notice[1:])
		}
		if from, to := read.from, read.to; from <= 1 || userCache23From < from || to < userCache23From+userCache23Lines {
			t.Fatalf("the lines that failed are not among those left out, %d to %d", from, to)
		}
		if strings.Contains(result, canary) || len(whole) < 4*60_000 || userCache23Cap < len(head)+len(tail) || len(head)+len(tail) < len(result)*9/10 {
			t.Fatalf("the turn holds %d bytes, %d of them of a result of %d", len(result), len(head)+len(tail), len(whole))
		}
		// What result_read returned follows it, the lines asked for and no others.
		part := calls[2].Request.Messages[len(calls[2].Request.Messages)-1].Text()
		logLines := strings.SplitAfter(log, "\n")
		wanted := userCache23Escaped(t, strings.Join(logLines[userCache23From-1:userCache23From-1+userCache23Lines], ""))
		if !strings.Contains(part, wanted) || !strings.Contains(part, canary) ||
			strings.Contains(part, strings.TrimSpace(logLines[userCache23From-2])) || strings.Contains(part, strings.TrimSpace(logLines[userCache23From-1+userCache23Lines])) {
			t.Fatalf("result_read returned %d bytes, not the %d lines asked for", len(part), userCache23Lines)
		}

		// Her laptop verifies the calls as they were made and holds the whole log.
		userBot4Flush(ctx, t, desk.record)
		run, rebuilt := userBot4Rebuild(ctx, t, desk.witness, vaultId, agent.Run().Id(), builder.Sidecar().Identity().SidecarId,
			computetest.ScriptedModelDefaultName, 3)
		if len(rebuilt) != 3 {
			t.Fatalf("the laptop rebuilt %d calls, wanted three", len(rebuilt))
		}
		if recorded := desk.recordedResult(run, "tests"); recorded != whole {
			t.Fatalf("the record holds %d bytes of the command's result, wanted %d", len(recorded), len(whole))
		}
		stock.at(ctx, desk, agent.Run().Id(), 1, 2)
		desk.close(agent)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, userCache23Answer)
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// The log the command prints.
func userCache23Log(canary string) string {
	log := strings.Builder{}
	for i := 1; i <= userCache23Checks; i += 1 {
		if i == userCache23Failed {
			fmt.Fprintf(&log, "not ok %d - %s: want Monday, got Tuesday\n", i, canary)
		} else {
			fmt.Fprintf(&log, "ok %04d - the rehearsal plan check passed\n", i)
		}
	}
	fmt.Fprintf(&log, "1 of %d checks failed: %d\n", userCache23Checks, userCache23Failed)
	return log.String()
}

// The command's whole result as bash states it.
func userCache23Result(t testing.TB, log string) string {
	t.Helper()
	return `{"exit_code":1,"timed_out":false,"stdout":"` + userCache23Escaped(t, log) + `","stderr":""}`
}

// text as it stands inside a JSON string.
func userCache23Escaped(t testing.TB, text string) string {
	t.Helper()
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded[1 : len(encoded)-1])
}

// Each of before's messages leads after's unchanged, and after holds added more.
func cache21DeskAppended(t testing.TB, before, after *sidecar.InferRequest, added int) {
	t.Helper()
	if len(after.Messages) != len(before.Messages)+added {
		t.Fatalf("a request of %d messages followed one of %d", len(after.Messages), len(before.Messages))
	}
	for i, message := range before.Messages {
		if userBot4Json(t, message) != userBot4Json(t, after.Messages[i]) {
			t.Fatalf("message %d changed after it was sent", i+1)
		}
	}
	if userBot4Json(t, before.Tools) != userBot4Json(t, after.Tools) {
		t.Fatal("the tools changed after they were sent")
	}
}

// What a cut result's notice tells the model.
type userCache23Pointer struct {
	id       string
	from, to int
}

// Reads the notice in a tool result's text.
func (self *userCache23Pointer) parse(text string) error {
	fields := userCache23Notice.FindStringSubmatch(text)
	if fields == nil {
		return errors.New("the tests' result names nothing to read back")
	}
	self.id = fields[4]
	var err error
	if self.from, err = strconv.Atoi(fields[2]); err != nil {
		return err
	}
	self.to, err = strconv.Atoi(fields[3])
	return err
}

// The scripted model, its next turn written from the request it is about to answer.
type userCache23Model struct {
	*computetest.ScriptedModel
	before func(request *sidecar.InferRequest) error
}

// Writes the turn, then answers from the script.
func (self *userCache23Model) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if err := self.before(call.Request); err != nil {
		return err
	}
	return self.ScriptedModel.Generate(ctx, call, emit)
}

// The place the agent's commands run: one directory, as this test's user.
type userCache23Container struct {
	directory string
	// how often the tests ran, the Harness's own commands apart
	runs int
}

// Puts a script of the project's in the container.
func (self *userCache23Container) write(t testing.TB, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(self.directory, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Starts one command in its own process group.
func (self *userCache23Container) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	command.Dir, command.Stdin, command.Stdout, command.Stderr = self.directory, spec.Stdin, spec.Stdout, spec.Stderr
	command.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin"}, spec.Env...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, err
	}
	// bash reads each command with -n first and runs nothing of it
	if !slices.Contains(spec.Argv, "-n") && slices.ContainsFunc(spec.Argv, func(argument string) bool { return strings.Contains(argument, "run-tests") }) {
		self.runs += 1
	}
	return &userCache23Process{command: command}, nil
}

// One started command.
type userCache23Process struct{ command *exec.Cmd }

// Its pid here.
func (self *userCache23Process) Pid() int { return self.command.Process.Pid }

// Its exit code, once its output is written in full.
func (self *userCache23Process) Wait() (int, error) {
	err := self.command.Wait()
	exit := &exec.ExitError{}
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	return self.command.ProcessState.ExitCode(), nil
}

// Signals the command and what it started.
func (self *userCache23Process) Signal(signal os.Signal) error {
	number, ok := signal.(syscall.Signal)
	if !ok {
		return errors.New("the container takes only a kernel signal")
	}
	return syscall.Kill(-self.Pid(), number)
}

// Asks the command to end.
func (self *userCache23Process) Terminate() error { return self.Signal(syscall.SIGTERM) }

// Ends the command and what it started.
func (self *userCache23Process) Kill() error { return self.Signal(syscall.SIGKILL) }
