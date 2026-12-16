//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The enclave Bash hold and its private timing fixture from CO-57. The
// fixture drives a native Harness with scripted calls to two in-process jobs.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The original signed-report selector can run while the enclave profile and
// its Bash runner are still being built.
func TestE2eUserEnc2BashTimeoutHold(t *testing.T) {
	t.Skip("ENC-2 Bash timeout hold is pending the production enclave Harness profile and Bash tool")
}

const (
	userEnc2TimingToolName = "fixture_enc2_command"
	userEnc2SlowSuite      = "fixture-slow-suite"
	userEnc2HungCheck      = "fixture-hung-check"
	userEnc2HungOutput     = "The synthetic check started."
)

var errUserEnc2FixtureDeadline = errors.New("the fixture command reached its deadline")

// Exercises the fixture's clock, cancellation, and output through the native
// Harness's model and tool paths. The synthetic commands own no OS processes.
func TestE2eUserEnc2BashTimeoutFixture(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	net := sidecartest.NewNet(ctx, nil)
	defer net.Close()
	device, err := net.AddSidecar("enc2-timeout-fixture", nil)
	if err != nil {
		t.Fatalf("start the private synthetic device: %v", err)
	}
	journal, err := device.Sidecar().SessionJournal()
	if err != nil {
		t.Fatalf("open the private session journal: %v", err)
	}
	runs, err := device.Sidecar().Runs()
	if err != nil {
		t.Fatalf("open the private run store: %v", err)
	}

	const prompt = "Run the synthetic build suite and check its command deadlines."
	tests := []struct {
		callId       string
		arguments    string
		modelResult  string
		command      string
		limit        time.Duration
		elapsed      time.Duration
		wantDeadline bool
	}{
		{
			callId: "slow", arguments: `{"command":"fixture-slow-suite","timeout_s":1500}`,
			modelResult: `{"stdout":"Build checks passed: 2.","timed_out":false}`,
			command:     userEnc2SlowSuite, limit: 25 * time.Minute, elapsed: 20 * time.Minute,
		},
		{
			callId: "hung", arguments: `{"command":"fixture-hung-check","timeout_s":17}`,
			modelResult: `{"stdout":"The synthetic check started.","timed_out":true}`,
			command:     userEnc2HungCheck, limit: 17 * time.Second, elapsed: 17 * time.Second, wantDeadline: true,
		},
		{
			callId: "default", arguments: `{"command":"fixture-hung-check"}`,
			modelResult: `{"stdout":"The synthetic check started.","timed_out":true}`,
			command:     userEnc2HungCheck, limit: 120 * time.Second, elapsed: 120 * time.Second, wantDeadline: true,
		},
		{
			callId: "minimum", arguments: `{"command":"fixture-hung-check","timeout_s":1}`,
			modelResult: `{"stdout":"The synthetic check started.","timed_out":true}`,
			command:     userEnc2HungCheck, limit: time.Second, elapsed: time.Second, wantDeadline: true,
		},
		{
			callId: "maximum", arguments: `{"command":"fixture-hung-check","timeout_s":86400}`,
			modelResult: `{"stdout":"The synthetic check started.","timed_out":true}`,
			command:     userEnc2HungCheck, limit: 24 * time.Hour, elapsed: 24 * time.Hour, wantDeadline: true,
		},
		{
			callId: "too-short", arguments: `{"command":"fixture-hung-check","timeout_s":0}`,
			modelResult: "timeout_s must be an integer from 1 through 86400",
		},
		{
			callId: "too-long", arguments: `{"command":"fixture-hung-check","timeout_s":86401}`,
			modelResult: "timeout_s must be an integer from 1 through 86400",
		},
	}
	turns := make([]*computetest.ScriptedTurn, 0, len(tests)+1)
	match := &computetest.ScriptedMatch{UserText: prompt}
	for _, test := range tests {
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: test.callId, Name: userEnc2TimingToolName, Arguments: test.arguments,
		}}})
		match = &computetest.ScriptedMatch{ToolCallId: test.callId, ToolResultText: test.modelResult}
	}
	turns = append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{"The fixture deadline checks finished."}})
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
	if err != nil {
		t.Fatal(err)
	}
	router, err := model.Router(nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	runner := &userEnc2FixtureRunner{
		clock: clock, started: make(chan userEnc2FixtureStart, len(tests)), ended: make(chan userEnc2FixtureEnd, len(tests)),
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	events := make(chan *sidecar.HarnessEvent, 2*len(tests))
	var eventOverflow atomic.Bool
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Settings: settings, Journal: sources.Journal, Runs: runs, Skill: userEnc2FixtureSkill{}, WorkspaceParent: t.TempDir(),
		Tools: map[string]*sidecar.HarnessToolSpec{
			userEnc2TimingToolName: {
				Name: userEnc2TimingToolName, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
				New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return &userEnc2TimingTool{runner: runner}, nil },
			},
		},
		TurnHooks: map[string]sidecar.HarnessTurnHook{},
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			if event.Type != sidecar.HarnessEventToolExecutionEnd && event.Type != sidecar.HarnessEventToolExecutionUpdate {
				return
			}
			select {
			case events <- event:
			default:
				eventOverflow.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "enc2-timeout-checker", Model: computetest.ScriptedModelDefaultName, Tools: []string{userEnc2TimingToolName},
	})
	if err != nil {
		t.Fatalf("start the native Harness fixture agent: %v", err)
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatalf("start the timeout fixture prompt: %v", err)
	}
	var wantStarts int32
	for _, test := range tests {
		if test.command == "" {
			continue
		}
		wantStarts++
		start := awaitUserEnc2FixtureSignal(ctx, t, runner.started, test.callId+" start")
		if start.callId != test.callId || start.command != test.command || !start.at.Equal(clock.Now()) {
			t.Fatalf("the command did not start with the expected fixture identity: %+v", start)
		}
		wantTimers := []time.Time{start.at.Add(test.limit)}
		if test.command == userEnc2SlowSuite {
			wantTimers = []time.Time{start.at.Add(test.elapsed), start.at.Add(test.limit)}
		}
		if timers := clock.PendingTimers(); !slices.Equal(timers, wantTimers) {
			t.Fatalf("%s armed timers %v, want %v", test.callId, timers, wantTimers)
		}
		clock.Advance(test.elapsed - time.Nanosecond)
		if timers := clock.PendingTimers(); !slices.Equal(timers, wantTimers) {
			t.Fatalf("%s lost its completion or deadline early: %v", test.callId, timers)
		}
		clock.Advance(time.Nanosecond)
		end := awaitUserEnc2FixtureSignal(ctx, t, runner.ended, test.callId+" completion")
		if end.callId != test.callId || end.at.Sub(start.at) != test.elapsed ||
			(test.wantDeadline && !errors.Is(end.err, errUserEnc2FixtureDeadline)) || (!test.wantDeadline && end.err != nil) {
			t.Fatalf("%s stopped at %s with %v, want %s and deadline=%t", test.callId, end.at.Sub(start.at), end.err, test.elapsed, test.wantDeadline)
		}
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("finish the native Harness fixture: %v", err)
	}
	if model.Remaining() != 0 || len(model.Calls()) != len(tests)+1 || !agent.Run().Tainted() {
		t.Fatal("the scripted model did not read the fixture results in order with the run tainted by command output")
	}
	if runner.starts.Load() != wantStarts || len(clock.PendingTimers()) != 0 || runner.suite.calls.Load() != 1 {
		t.Fatal("a refused timeout started a job, the suite ran more than once, or a job left an active timer")
	}
	if eventOverflow.Load() {
		t.Fatal("the fixture produced unexpected tool events")
	}
	for _, test := range tests {
		if test.wantDeadline {
			update := awaitUserEnc2FixtureSignal(ctx, t, events, test.callId+" partial output")
			checkUserEnc2FixtureEvent(t, update, sidecar.HarnessEventToolExecutionUpdate, test.callId, false, userEnc2HungOutput)
		}
		result := awaitUserEnc2FixtureSignal(ctx, t, events, test.callId+" final result")
		checkUserEnc2FixtureEvent(t, result, sidecar.HarnessEventToolExecutionEnd, test.callId, test.command == "", test.modelResult)
	}
	if len(events) != 0 {
		t.Fatal("the fixture emitted extra tool results")
	}
	t.Log("The synthetic suite finished at 20 minutes. Hung jobs stopped at 1, 17, 120, and 86,400 fixture seconds. Limits of 0 and 86,401 seconds were refused before dispatch.")
}

// Reads a fixture signal, bounded by the enclosing test's real failure timeout.
func awaitUserEnc2FixtureSignal[T any](ctx context.Context, t testing.TB, signal <-chan T, description string) T {
	t.Helper()
	select {
	case value := <-signal:
		return value
	case <-ctx.Done():
		t.Fatalf("wait for %s: %v", description, ctx.Err())
		var zero T
		return zero
	}
}

// Verifies the UI event and the same text the scripted model reads.
func checkUserEnc2FixtureEvent(t testing.TB, event *sidecar.HarnessEvent, eventType sidecar.HarnessEventType, callId string, failed bool, expectedText string) {
	t.Helper()
	var actualCallId, toolName string
	if event.Type != eventType || !event.Decode("toolCallId", &actualCallId) || actualCallId != callId ||
		!event.Decode("toolName", &toolName) || toolName != userEnc2TimingToolName {
		t.Fatalf("the native Harness emitted %s for %s/%s, want %s for %s", event.Type, toolName, actualCallId, eventType, callId)
	}
	var result sidecar.HarnessToolResultPayload
	field := "partialResult"
	if eventType == sidecar.HarnessEventToolExecutionEnd {
		field = "result"
		var failedCall bool
		if !event.Decode("isError", &failedCall) || failedCall != failed {
			t.Fatalf("the Harness reported an incorrect error status for %s", callId)
		}
	}
	if !event.Decode(field, &result) || len(result.Content) != 1 || result.Content[0] == nil || result.Content[0].Text() != expectedText {
		t.Fatalf("the Harness did not emit the expected %s text for %s", event.Type, callId)
	}
	if eventType == sidecar.HarnessEventToolExecutionEnd && !failed && string(result.Details) != expectedText {
		t.Fatalf("the Harness did not retain the structured stdout and timeout marker for %s", callId)
	}
}

// The private Harness's registration and fixed skill text.
type userEnc2FixtureSkill struct{}

// Supplies the private test instructions.
func (self userEnc2FixtureSkill) Text(sidecar.HarnessProfile) (string, error) {
	return "Run the two named synthetic jobs and report their outcomes.", nil
}

// Retains the requested local fixture name for this single agent.
func (self userEnc2FixtureSkill) Register(_ context.Context, registration *sidecar.HarnessAgentRegistration) (string, error) {
	return registration.Name, nil
}

// Captures the start of one named in-process job after its timers are armed.
type userEnc2FixtureStart struct {
	callId, command string
	at              time.Time
}

// Captures a job's actual return after completion or context cancellation.
type userEnc2FixtureEnd struct {
	callId string
	at     time.Time
	err    error
}

// Owns two synthetic jobs on a dedicated virtual clock and no OS processes.
type userEnc2FixtureRunner struct {
	clock   *sidecartest.FakeClock
	starts  atomic.Int32
	started chan userEnc2FixtureStart
	ended   chan userEnc2FixtureEnd
	suite   userEnc2TestExecutor
}

// The slow suite becomes ready after 20 fixture minutes. The hung job emits
// one partial line and waits for the tool to cancel it.
func (self *userEnc2FixtureRunner) run(ctx context.Context, callId, command string, update func(*sidecar.HarnessToolUpdate)) (stdout string, err error) {
	self.starts.Add(1)
	start := self.clock.Now()
	var ready <-chan struct{}
	if command == userEnc2SlowSuite {
		suiteReady := make(chan struct{})
		stop := self.clock.AfterFunc(20*time.Minute, func() { close(suiteReady) })
		defer stop()
		ready = suiteReady
	} else {
		stdout = userEnc2HungOutput
		update(&sidecar.HarnessToolUpdate{Text: stdout})
	}
	self.started <- userEnc2FixtureStart{callId: callId, command: command, at: start}
	defer func() { self.ended <- userEnc2FixtureEnd{callId: callId, at: self.clock.Now(), err: err} }()
	select {
	case <-ctx.Done():
		return stdout, context.Cause(ctx)
	case <-ready:
		result, err := self.suite.Execute(ctx, callId, []byte(`{}`), update)
		if err != nil {
			return stdout, err
		}
		return result.Text, nil
	}
}

// The named fixture's adapter holds exactly the designed timeout contract.
type userEnc2TimingTool struct{ runner *userEnc2FixtureRunner }

// Fills the Harness's tool identity from the fixture registration.
func (self *userEnc2TimingTool) Name() string { return userEnc2TimingToolName }

// Describes only in-process fixture work.
func (self *userEnc2TimingTool) Description() string {
	return "Run a named synthetic build timeout check."
}

// Names the two fixture jobs and the numeric timeout argument.
func (self *userEnc2TimingTool) Schema() []byte {
	return []byte(`{"type":"object","properties":{"command":{"enum":["fixture-slow-suite","fixture-hung-check"]},"timeout_s":{"type":"integer","minimum":1,"maximum":86400,"default":120}},"required":["command"],"additionalProperties":false}`)
}

// The fixture runs every synthetic job in call order.
func (self *userEnc2TimingTool) Mode() string { return sidecar.HarnessToolSequential }

// Represents the production tool's write tier on the private fixture.
func (self *userEnc2TimingTool) Tier() string { return sidecar.HarnessToolTierWrite }

// Validates input before dispatch, cancels the active job on the fixture clock,
// and returns the stdout held when the job ended.
func (self *userEnc2TimingTool) Execute(ctx context.Context, callId string, args []byte, update func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	var input struct {
		Command string          `json:"command"`
		Timeout json.RawMessage `json:"timeout_s"`
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected one synthetic command object")
	}
	if input.Command != userEnc2SlowSuite && input.Command != userEnc2HungCheck {
		return nil, errors.New("the fixture only accepts its two named jobs")
	}
	seconds := int64(120)
	if input.Timeout != nil {
		var explicit int64
		if err := json.Unmarshal(input.Timeout, &explicit); err != nil || explicit < 1 || explicit > 86_400 {
			return nil, errors.New("timeout_s must be an integer from 1 through 86400")
		}
		seconds = explicit
	}
	command, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	stopDeadline := self.runner.clock.AfterFunc(time.Duration(seconds)*time.Second, func() { cancel(errUserEnc2FixtureDeadline) })
	defer stopDeadline()
	stdout, err := self.runner.run(command, callId, input.Command, update)
	timedOut := errors.Is(err, errUserEnc2FixtureDeadline)
	if err != nil && !timedOut {
		return nil, err
	}
	result, err := json.Marshal(struct {
		Stdout   string `json:"stdout"`
		TimedOut bool   `json:"timed_out"`
	}{Stdout: stdout, TimedOut: timedOut})
	if err != nil {
		return nil, err
	}
	return &sidecar.HarnessToolResult{Text: string(result), Details: result, Trust: sidecar.HarnessToolUntrusted}, nil
}
