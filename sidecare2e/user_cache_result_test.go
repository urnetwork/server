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
	// The most of a result a turn holds: an eighth of the model's working budget, itself within its window, at four
	// bytes a token (DESIGN-COMPUTE §31.5).
	userCache23Cap = cache21DeskSellerWindow / 8 * 4
)

// The notice a cut result ends with, as the model reads it.
var userCache23Notice = regexp.MustCompile(`This result has (\d+) lines, and lines (\d+) to (\d+) were left out\. result_read with id "([^"]+)" and from (\d+) reads them`)

// The line that stands where the view leaves the middle out.
var userCache23Marker = regexp.MustCompile(`\n\[\.\.\. lines (\d+) to (\d+), (\d+) bytes, left out \.\.\.\]\n`)

// Dana's agent runs the tests, whose log is far past what a turn should carry. The turn holds the log's two ends and
// how to read the rest, the agent reads the lines that failed, and her other device reads the whole log in the record.
func TestE2eUserCache23(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-23")
	closing := newCache21DeskClose(t, "CACHE-23", cache21DeskSellerMoney)
	requireUserSdkFixture(t)
	executable := cache21DeskUr(t)
	model := &cache21DeskModel{part: "cache-log", api: sidecar.InferApiChatCompletions, efforts: []string{"off"},
		inputPrice: 1_000_000, readPrice: 100_000, outputPrice: 5_000_000}
	commands := &userCache23Container{directory: t.TempDir()}
	container := func(settings *sidecar.SidecarSettings) {
		if err := settings.Harness.SetContainerForTest(commands); err != nil {
			t.Error(err)
		}
	}
	runCache21DeskSellerCase(t, []*cache21DeskModel{model}, container, func(ctx context.Context, world *cache21DeskSeller) {
		t := world.t
		canary := world.T3().Net().Capture().CanaryText("CACHE-23 test log")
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
		whole := userCache23Result(t, log)

		// The model reads the pointer and the summary the view shows it, then asks for the lines that failed.
		read := userCache23Pointer{}
		world.script.add(
			&cache21DeskAnswer{part: model.part, last: userCache23Prompt, calls: cache21DeskPlanned(t, "tests", "Run the tests",
				cache21DeskCall(t, "tests", "bash", map[string]string{"command": "bash run-tests"}))},
			&cache21DeskAnswer{part: model.part, last: `"tests"`, read: func(body []byte) ([]*computetest.ScriptedToolCall, error) {
				result, err := cache21DeskToolResult(body, "tests")
				if err != nil {
					return nil, err
				}
				if err := read.parse(result); err != nil {
					return nil, err
				}
				arguments, err := json.Marshal(map[string]any{"id": read.id, "from": userCache23From, "lines": userCache23Lines})
				return []*computetest.ScriptedToolCall{{Id: "part", Name: sidecar.HarnessToolResultRead, Arguments: string(arguments)}}, err
			}},
			&cache21DeskAnswer{part: model.part, last: `"part"`, text: userCache23Answer},
		)
		desk, caller := world.desk(ctx, executable, "dana-long-log")
		agent := desk.enclaveAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-tests", Model: model.name("off"),
			Tools: []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolResultRead}})
		turn := desk.prompt(ctx, agent, userCache23Prompt)
		if answer := turn.answer(agent); answer != userCache23Answer {
			t.Fatalf("the app showed the answer %q after\n%s", answer, turn.results())
		}
		if tools := turn.of(agent, sidecar.HarnessEventToolExecutionEnd); len(tools) != 3 || commands.runs != 1 {
			t.Fatalf("the app showed %d tool results over %d commands:\n%s", len(tools), commands.runs, turn.results())
		}
		if labels := turn.misses(agent); len(labels) != 0 {
			t.Fatalf("the run's calls read as %v", labels)
		}
		stock.at(ctx, desk, agent.Run().Id(), 0, 2)

		cache := world.provider.CacheOf(model.api)
		requests := cache21DeskRequests(t, cache.Records())
		if len(requests) != 3 || world.script.remaining() != 0 {
			t.Fatalf("the run made %d calls, wanted three", len(requests))
		}
		// the plan, the tests and their two results, then the reading and its own
		grew := checkCache21DeskAppended(t, cache, requests[0], requests[1], 3)
		grewAgain := checkCache21DeskAppended(t, cache, requests[1], requests[2], 2)
		// The turn after the tests grew by the log's two ends and the pointer.
		result, err := cache21DeskToolResult(requests[1].record.Body, "tests")
		if err != nil {
			t.Fatal(err)
		}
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
		ends := len(head) + len(tail)
		if strings.Contains(result, canary) || len(whole) < 4*60_000 || userCache23Cap < ends || ends < len(result)*9/10 {
			t.Fatalf("the turn holds %d bytes, %d of them of a result of %d", len(result), ends, len(whole))
		}
		tokenBytes := int64(cache.Settings().TokenByteCount)
		if grown := grew * tokenBytes; grown < int64(ends) || int64(ends)*11/10 < grown {
			t.Fatalf("the request after the tests grew by %d bytes over the %d of the log's ends", grown, ends)
		}
		// What result_read returned follows it, the lines asked for and no others.
		part, err := cache21DeskToolResult(requests[2].record.Body, "part")
		if err != nil {
			t.Fatal(err)
		}
		logLines := strings.SplitAfter(log, "\n")
		wanted := userCache23Escaped(t, strings.Join(logLines[userCache23From-1:userCache23From-1+userCache23Lines], ""))
		if !strings.Contains(part, wanted) || !strings.Contains(part, canary) ||
			strings.Contains(part, strings.TrimSpace(logLines[userCache23From-2])) || strings.Contains(part, strings.TrimSpace(logLines[userCache23From-1+userCache23Lines])) {
			t.Fatalf("result_read returned %d bytes, not the %d lines asked for", len(part), userCache23Lines)
		}
		if grown := grewAgain * tokenBytes; int64(ends)/10 < grown {
			t.Fatalf("the request after the reading grew by %d bytes for %d lines", grown, userCache23Lines)
		}

		// Her other device verifies the calls as they were made and holds the whole log.
		run := desk.recordedRun(ctx, agent.Run().Id(), sidecar.RecordModelCallRouteDirect, 3)
		if recorded := desk.recordedResult(run, "tests"); recorded != whole {
			t.Fatalf("the record holds %d bytes of the command's result, wanted %d", len(recorded), len(whole))
		}
		world.checkCharges(ctx, caller, turn.charge(t))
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
