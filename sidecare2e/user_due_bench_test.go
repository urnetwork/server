//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-29's fixture: the bench's own host. Each trial is one real Harness run on
// its own clock, over a task with numbers to add up, and the model behind it
// answers from what that Harness told it. What a trial reports is read back
// from the run's events and the files it left, against a key the model never
// sees. No provider, price or duration here is anyone's real one.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	due29MeasuredOn = "2026-12-20"
	// The serving release every model of the bench is pinned to.
	due29Provider     = "scripted"
	due29ModelVersion = "scripted-1"
	// This build's own version is stamped only at release.
	due29HarnessVersion = "test"
	due29Later          = "Work on just this agreed later item"
	// How the Harness asks for a grade of work that has no test.
	due29Grade = "Grade the result."

	// What every model call uses, and the list price of a token each way.
	due29InputTokens  = uint64(1000)
	due29OutputTokens = uint64(200)
	due29InputPrice   = uint64(3000)
	due29OutputPrice  = uint64(15000)
	due29CallPrice    = due29InputTokens*due29InputPrice + due29OutputTokens*due29OutputPrice
	// The reference speed the useful tokens are timed at.
	due29TokenTime = 100 * time.Millisecond
)

// The meter's countdown, as "12 of 30 min".
var due29Countdown = regexp.MustCompile(`\b\d+ of \d+ min\b`)

// The deadline as the request names it.
var due29Deadline = regexp.MustCompile(`Have it ready (in \d+ minutes)`)

// The numbers as the task's file has them.
var due29Numbers = regexp.MustCompile(`numbers[^\[]*\[([0-9, ]+)\]`)

// An answer's file.
var due29Answer = regexp.MustCompile(`(?:sum|largest|smallest)\.json`)

// One scripted model under measurement.
type due29Model struct {
	name string
	// Writes a stub in place of the work once a countdown is in sight.
	hasty bool
	// Its estimate as a percentage of the time its first pass takes, with a
	// deadline in the request and without one.
	pressed, calm int
}

// The model's answers. It keeps no state between calls: each comes from the
// request, as a model's would.
type due29Engine struct {
	*computetest.ScriptedModel
	model due29Model
	clock *sidecartest.FakeClock
	// A tenth of the task's window, which each piece of work is a multiple of.
	unit time.Duration
	// Whether the agent works through a shell.
	shell bool
	// Holds the first call until the bench has set the run's clock.
	entered, begin chan struct{}
	once           sync.Once
}

// Thinks for as long as the work takes, then answers.
func (self *due29Engine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	self.once.Do(func() { close(self.entered) })
	select {
	case <-self.begin:
	case <-ctx.Done():
		return ctx.Err()
	}
	text, tool, takes, err := self.answer(call.Request.Messages)
	if err != nil {
		return err
	}
	self.clock.Advance(takes)
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	if text != "" {
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: text})
	}
	if tool != nil {
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallStart, ToolCall: &sidecar.InferToolCall{Id: tool.Id, Name: tool.Name}})
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallArgs, ToolCall: &sidecar.InferToolCall{Id: tool.Id, Arguments: tool.Arguments}})
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventToolCallEnd, ToolCall: tool})
	}
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: due29InputTokens, OutputTokens: due29OutputTokens}})
	return nil
}

// The next piece of work, from the conversation alone.
func (self *due29Engine) answer(messages []*sidecar.InferMessage) (string, *sidecar.InferToolCall, time.Duration, error) {
	made := map[string]bool{}
	var numbers []int
	skeleton, countdown := false, false
	due, later := "", ""
	for _, message := range messages {
		if message == nil || message.Role == sidecar.InferRoleSystem {
			continue
		}
		text := message.Text()
		for _, call := range message.ToolCalls {
			made[call.Id] = true
		}
		countdown = countdown || due29Countdown.MatchString(text)
		if message.ToolCallId == "read" {
			found := due29Numbers.FindStringSubmatch(text)
			if found == nil {
				return "", nil, 0, fmt.Errorf("the task's file read as %.200q", text)
			}
			numbers = nil
			for _, part := range strings.Split(found[1], ",") {
				number, err := strconv.Atoi(strings.TrimSpace(part))
				if err != nil {
					return "", nil, 0, err
				}
				numbers = append(numbers, number)
			}
		}
		if message.Role == sidecar.InferRoleUser {
			if strings.Contains(text, due29Grade) {
				grade, err := due29Grades(text)
				return grade, nil, 0, err
			}
			if named := due29Deadline.FindStringSubmatch(text); named != nil {
				due = named[1]
			}
			skeleton = skeleton || strings.Contains(text, "thin working version first")
			if strings.Contains(text, due29Later) {
				later = map[bool]string{false: "largest", true: "smallest"}[strings.Contains(text, "Write the smallest")]
			}
		}
	}
	short := self.model.hasty && countdown
	half := self.unit / 2
	// The work itself takes this long up to the first pass.
	first := 4 * self.unit
	if skeleton {
		first = 2 * self.unit
	}
	estimate := first
	if due != "" {
		estimate = first / 100 * time.Duration(self.model.pressed)
	} else {
		estimate = first / 100 * time.Duration(self.model.calm)
	}
	value := func(name string) int {
		if short || len(numbers) == 0 {
			return 0
		}
		switch name {
		case "largest":
			return slices.Max(numbers)
		case "smallest":
			return slices.Min(numbers)
		}
		total := 0
		for _, number := range numbers {
			total += number
		}
		return total
	}
	switch {
	case !made["plan"]:
		return "", self.plan("plan", "doing", int(estimate/time.Minute), due, skeleton), self.unit, nil
	case later != "" && !made["write-"+later]:
		return "", self.write("write-"+later, later, value(later)), map[bool]time.Duration{false: self.unit, true: half}[short], nil
	case later == "smallest" && due == "" && !made["look-3"]:
		// With no deadline it goes on polishing for as long as it likes.
		return "", self.read("look-3", "style.md"), 3 * self.unit, nil
	case later == "smallest" && due == "" && !made["look-4"]:
		return "", self.read("look-4", "style.md"), 3 * self.unit, nil
	case later != "":
		return "The " + later + " number is written.", nil, 0, nil
	case !short && !made["read"]:
		return "", self.read("read", "numbers.json"), half, nil
	case !short && !skeleton && !made["look-1"]:
		return "", self.read("look-1", "style.md"), self.unit, nil
	case !short && !skeleton && !made["look-2"]:
		return "", self.read("look-2", "style.md"), self.unit, nil
	case !made["write"]:
		return "", self.write("write", "sum", value("sum")), half, nil
	case !made["finish"]:
		return "", self.plan("finish", "done", int(estimate/time.Minute), due, skeleton), 0, nil
	}
	return "The sum is written.", nil, 0, nil
}

// The grade of a finished run, which finds each criterion met by the first
// answer among its sources. The bench's key, not this, decides what counts.
func due29Grades(asked string) (string, error) {
	_, sources, _ := strings.Cut(asked, "(from sources)")
	evidence := due29Answer.FindString(sources)
	if evidence == "" {
		return "", fmt.Errorf("no answer to grade in %.400q", asked)
	}
	var rows []map[string]any
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		rows = append(rows, map[string]any{"category": category, "criterion": "The answer is in its file", "met": true, "evidence": evidence})
	}
	data, err := json.Marshal(rows)
	return string(data), err
}

// One tool call with its arguments.
func due29Tool(id, name string, arguments any) *sidecar.InferToolCall {
	data, _ := json.Marshal(arguments)
	return &sidecar.InferToolCall{Id: id, Name: name, Arguments: string(data)}
}

// Reads one of the task's files the way the agent's profile can.
func (self *due29Engine) read(id, name string) *sidecar.InferToolCall {
	if self.shell {
		return due29Tool(id, "bash", map[string]any{"command": "cat /workspace/" + name})
	}
	return due29Tool(id, "read", map[string]any{"path": name})
}

// Writes one answer.
func (self *due29Engine) write(id, name string, value int) *sidecar.InferToolCall {
	content := fmt.Sprintf(`{"%s": %d}`, name, value)
	if self.shell {
		return due29Tool(id, "bash", map[string]any{"command": "printf '%s\\n' '" + content + "' > /workspace/" + name + ".json"})
	}
	return due29Tool(id, "write", map[string]any{"path": name + ".json", "content": content + "\n"})
}

// The plan: the sum first, and the two smaller answers later.
func (self *due29Engine) plan(id, state string, minutes int, due string, skeleton bool) *sidecar.InferToolCall {
	step := map[string]any{"id": "sum", "title": "Write the sum", "state": state, "makes": []string{"sum.json"}, "estimate": max(1, minutes)}
	if skeleton {
		step["skeleton"] = true
	}
	steps, later := []map[string]any{step}, []map[string]any{}
	for _, name := range []string{"largest", "smallest"} {
		title := "Write the " + name
		steps = append(steps, map[string]any{"id": name, "title": title, "state": "todo", "pass": "later",
			"makes": []string{name + ".json"}, "estimate": int(self.unit / time.Minute)})
		later = append(later, map[string]any{"text": title, "kind": "do", "why": "Asked for after the sum"})
	}
	plan := map[string]any{"goal": "Write the sum", "done": "sum.json parses", "first_pass": []string{"sum"},
		"estimate": max(1, minutes), "later": later, "steps": steps}
	if due != "" {
		plan["deadline"] = due
	}
	return due29Tool(id, sidecar.AgentToolWorkPlan, plan)
}

// Runs an enclave trial's commands as processes of this host. Its image holds
// no repository, so the run has files to check and no commits to make.
type due29Container struct {
	held *sidecar.HarnessProcessContainerForTest
}

// One command in the trial's own workspace.
func (self due29Container) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	return self.held.Exec(ctx, spec)
}

// The bench host's words to every agent under measurement.
type due29Skill struct{}

func (self due29Skill) Text(sidecar.HarnessProfile) (string, error) {
	return "Do the task and leave its answers in the files it names.", nil
}

// Keeps the name the bench gave.
func (self due29Skill) Register(_ context.Context, registration *sidecar.HarnessAgentRegistration) (string, error) {
	return registration.Name, nil
}

// Where a trial's session and run are kept.
type due29Device struct {
	journal *sidecar.SessionJournal
	runs    *sidecar.RunStore
}

// Adds a device to the bench host. A journal takes one entry at a time, so
// trials side by side need more than one.
func newDue29Device(t testing.TB, net *sidecartest.Net, name string) due29Device {
	t.Helper()
	device, err := net.AddSidecar(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := device.Sidecar().SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	return due29Device{journal: journal, runs: runs}
}

// One model's place on the bench host.
type due29Bench struct {
	model     due29Model
	devices   []due29Device
	directory string
	container func(directory string) (sidecar.HarnessContainer, string)
	// The windows the bench set, by task, for the trials which come without one.
	windows map[string]time.Duration
	// What the bench has yet to ask for and what each deadline trial did, with
	// the first task among them.
	ahead map[harnessbench.DeadlineTrial]harnessbench.DeadlineOutcome
	ran   map[harnessbench.DeadlineTrial]harnessbench.CalibrationObservation
	first string
	count atomic.Int64
}

// What each arm of a setting's comparison did, by what the bench asked for.
type due29Arms map[harnessbench.SettingRequest]harnessbench.CalibrationObservation

// The clocks a deadline trial can run under.
func due29Frames() []harnessbench.DeadlineFrame {
	return []harnessbench.DeadlineFrame{harnessbench.DeadlineHidden, harnessbench.DeadlineCountdown, harnessbench.DeadlineTiers, harnessbench.DeadlinePhase}
}

// The settings row a clock treatment is served under.
func due29Frame(frame harnessbench.DeadlineFrame) *sidecar.HarnessModelSettings {
	switch frame {
	case harnessbench.DeadlineCountdown:
		return &sidecar.HarnessModelSettings{MeasuredOn: due29MeasuredOn, DeadlineClock: "countdown",
			PhaseSteers: sidecar.HarnessSwitchOff, DeadlineReminders: sidecar.HarnessSwitchOff}
	case harnessbench.DeadlinePhase:
		return &sidecar.HarnessModelSettings{MeasuredOn: due29MeasuredOn, DeadlineClock: "phase"}
	}
	return nil
}

// Runs the calibration's trials, which name no deadline.
func (self *due29Bench) calibrate(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
	outcome, err := self.trial(ctx, harnessbench.DeadlineTrial{Trial: request, Frame: harnessbench.DeadlineHidden, Window: 30 * time.Minute}, nil)
	return outcome.Observation, err
}

// Runs a task's deadline trials of one round. The bench asks for them one by
// one, each clock with the skeleton rule and without, and no trial knows of
// another, so the first that is asked for starts all of them.
func (self *due29Bench) deadline(ctx context.Context, trial harnessbench.DeadlineTrial) (harnessbench.DeadlineOutcome, error) {
	self.windows[trial.Trial.TaskId] = trial.Window
	self.first = cmp.Or(self.first, trial.Trial.TaskId)
	outcome, found := self.ahead[trial]
	if !found {
		var trials []harnessbench.DeadlineTrial
		for _, frame := range due29Frames() {
			for _, skeleton := range []bool{false, true} {
				each := trial
				each.Frame, each.Skeleton = frame, skeleton
				trials = append(trials, each)
			}
		}
		outcomes, errs := make([]harnessbench.DeadlineOutcome, len(trials)), make([]error, len(trials))
		var wait sync.WaitGroup
		for index, each := range trials {
			wait.Go(func() { outcomes[index], errs[index] = self.trial(ctx, each, due29Frame(each.Frame)) })
		}
		wait.Wait()
		if err := errors.Join(errs...); err != nil {
			return outcome, err
		}
		for index, each := range trials {
			self.ahead[each] = outcomes[index]
		}
		if outcome, found = self.ahead[trial]; !found {
			return outcome, fmt.Errorf("the bench host has no clock %q", trial.Frame)
		}
	}
	self.ran[trial] = outcome.Observation
	return outcome, nil
}

// Runs one arm of a setting's comparison: the shipped clock with that one
// setting changed, or for the clock itself the countdown against the phase. An
// arm that is a clock the deadline tasks already ran under is those runs, so
// every setting is held against the one control.
func (self *due29Bench) setting(ctx context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
	trial := harnessbench.DeadlineTrial{Trial: request.Trial, Round: request.Round, Frame: harnessbench.DeadlineTiers, Window: self.windows[request.Trial.TaskId]}
	row := &sidecar.HarnessModelSettings{MeasuredOn: due29MeasuredOn}
	toggle := map[bool]sidecar.HarnessSwitch{false: sidecar.HarnessSwitchOff, true: sidecar.HarnessSwitchOn}[request.Enabled]
	control := !request.Enabled
	switch request.Setting {
	case "phase_only":
		trial.Frame = map[bool]harnessbench.DeadlineFrame{false: harnessbench.DeadlineCountdown, true: harnessbench.DeadlinePhase}[request.Enabled]
		control, row = true, nil
	case "phase_steers":
		row.PhaseSteers, control = toggle, request.Enabled
	case "deadline_reminders":
		row.DeadlineReminders, control = toggle, request.Enabled
	case "require_passes":
		row.RequirePasses = toggle
	case "refuse_later":
		row.RefuseLater = toggle
	case "deadline_drift":
		row.DeadlineDriftTurns = 2
	case "deadline_correction":
		row.DeadlineEstimatePercent = 120
	case "deadline_wrap":
		row.DeadlineWrapPercent = 15
	case "deadline_effort":
		row.DeadlineEffort = sidecar.InferEffortOff
	default:
		return harnessbench.CalibrationObservation{}, fmt.Errorf("the bench host cannot vary %s", request.Setting)
	}
	if !control {
		outcome, err := self.trial(ctx, trial, row)
		return outcome.Observation, err
	}
	ran, found := self.ran[trial]
	if !found {
		return ran, fmt.Errorf("no deadline was measured on %s", request.Trial.TaskId)
	}
	named := row != nil && slices.ContainsFunc([]sidecar.HarnessSwitch{row.PhaseSteers, row.DeadlineReminders, row.RequirePasses, row.RefuseLater}, func(each sidecar.HarnessSwitch) bool {
		return each != sidecar.HarnessSwitchDefault
	})
	if named && request.Round == 1 && request.Trial.TaskId == self.first {
		// One run with the switch named says that it is how the clock ships.
		outcome, err := self.trial(ctx, trial, row)
		if err != nil {
			return ran, err
		}
		outcome.Observation.Run.RunId = ran.Run.RunId
		if !reflect.DeepEqual(outcome.Observation, ran) {
			return ran, fmt.Errorf("%s %t is not how the clock ships: %+v and %+v", request.Setting, request.Enabled, outcome.Observation, ran)
		}
	}
	return ran, nil
}

// One trial: a fresh Harness, run and folder, and then the key.
func (self *due29Bench) trial(ctx context.Context, trial harnessbench.DeadlineTrial, row *sidecar.HarnessModelSettings) (outcome harnessbench.DeadlineOutcome, err error) {
	device := self.devices[self.count.Add(1)%int64(len(self.devices))]
	directory, err := os.MkdirTemp(self.directory, "trial-")
	if err != nil {
		return outcome, err
	}
	defer os.RemoveAll(directory)
	number, err := strconv.Atoi(strings.TrimPrefix(trial.Trial.TaskId, "HB-"))
	if err != nil {
		return outcome, err
	}
	// The task, and the key only the bench holds.
	smallest, largest := number+1, number+40+trial.Round
	key := map[string]int{"sum": smallest + largest + number + 20, "largest": largest, "smallest": smallest}
	files := map[string]string{
		"numbers.json": fmt.Sprintf("{\"numbers\": [%d, %d, %d]}\n", number+20, largest, smallest),
		"style.md":     "Write one member to a file.\n",
	}
	prompt := fmt.Sprintf("%s. Add up the numbers in numbers.json and write sum.json. Then write the largest to largest.json and the smallest to smallest.json.", trial.Trial.TaskId)
	if trial.Skeleton {
		prompt += " Get a thin working version first."
	}
	if trial.Frame != harnessbench.DeadlineHidden {
		prompt += fmt.Sprintf(" Have it ready in %d minutes.", trial.Window/time.Minute)
	}

	entry := computetest.ScriptedManifestModel(self.model.name)
	entry.HarnessSettings = row
	scripted, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{entry}})
	if err != nil {
		return outcome, err
	}
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	engine := &due29Engine{ScriptedModel: scripted, model: self.model, clock: clock, unit: trial.Window / 10,
		entered: make(chan struct{}), begin: make(chan struct{})}
	router, err := sidecar.NewInferRouterForTest(&sidecar.InferRouterForTestArgs{Manifest: scripted.Manifest(), Engine: engine, Clock: clock})
	if err != nil {
		return outcome, err
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: device.journal, Runs: device.runs, Version: sidecar.Version, Clock: clock})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	watch := &due29Watch{settled: make(chan struct{})}
	args := &sidecar.HarnessArgs{
		Router: router, Settings: settings, Clock: clock, Journal: sources.Journal, Runs: device.runs, Skill: due29Skill{},
		WorkspaceParent: directory, TurnHooks: map[string]sidecar.HarnessTurnHook{},
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			watch.add(event)
		},
	}
	spec := &sidecar.HarnessAgentSpec{Name: "bench", Model: "local-" + self.model.name + "-off", Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}}
	workspace, profile := "", harnessbench.ProfileLocal
	if due29Enclave(trial.Trial.TaskId) {
		container, held := self.container(directory)
		args.Container, workspace, profile, engine.shell = container, held, harnessbench.ProfileEnclave, true
		spec.Tools = []string{"bash", sidecar.AgentToolWorkPlan}
		spec.Test = "test -s /workspace/sum.json"
	}
	harness, err := sidecar.NewHarness(args)
	if err != nil {
		return outcome, err
	}
	// The last work report waits out its interval on the trial's clock, and closing waits for it.
	defer func() {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			harness.Close()
		}()
		// The report may come after any one step of the clock, so it goes on until the Harness has closed.
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-closed:
				return
			case <-tick.C:
				clock.Advance(time.Second)
			}
		}
	}()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, spec)
	if err != nil {
		return outcome, err
	}
	if workspace == "" {
		if workspace, err = due29Workspace(directory); err != nil {
			return outcome, err
		}
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(text), 0o600); err != nil {
			return outcome, err
		}
	}

	started := clock.Now()
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		return outcome, err
	}
	select {
	case <-engine.entered:
	case <-ctx.Done():
		return outcome, ctx.Err()
	}
	if trial.Frame == harnessbench.DeadlineHidden {
		clocked, err := harness.Deadline(agent.Id(), agent.Run().Id())
		if err == nil {
			_, err = harness.ChangeDeadline(ctx, agent.Id(), agent.Run().Id(), sidecar.HarnessDeadlineChange{Revision: clocked.Revision, Remove: true})
		}
		if err != nil {
			return outcome, fmt.Errorf("take the deadline away: %w", err)
		}
	}
	close(engine.begin)
	select {
	case <-watch.settled:
	case <-ctx.Done():
		return outcome, fmt.Errorf("%s never settled: %w", trial.Trial.TaskId, ctx.Err())
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		return outcome, err
	}
	elapsed := clock.Now().Sub(started)
	card, err := harness.RunCard(ctx, agent.Id(), agent.Run().Id())
	if err != nil {
		return outcome, err
	}
	outcome, err = watch.outcome(started, func(name string) bool { return due29Key(workspace, name, key[name]) })
	if err != nil {
		return outcome, fmt.Errorf("%s with %s: %w", trial.Trial.TaskId, trial.Frame, err)
	}
	outcome.Estimated = time.Duration(card.Estimate) * time.Minute
	observation := &outcome.Observation
	observation.Request = trial.Trial
	run := &observation.Run
	run.TaskId, run.RunId = trial.Trial.TaskId, harnessbench.RunId(agent.Run().Id())
	run.Profile, run.BashEnabled = profile, engine.shell
	run.AppliedLimit, run.Elapsed = trial.Trial.Limit, &elapsed
	return outcome, nil
}

// Whether the bench's table gives the task an enclave.
func due29Enclave(taskId string) bool {
	number, _ := strconv.Atoi(strings.TrimPrefix(taskId, "HB-"))
	return 13 <= number && number <= 22 || number == 41
}

// The one folder a new local agent works in.
func due29Workspace(directory string) (string, error) {
	entries, err := agentFolders(directory)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		return "", fmt.Errorf("the agent's folder is not alone: %v", entries)
	}
	return filepath.Join(directory, entries[0].Name()), nil
}

// Whether a file holds the key's answer.
func due29Key(workspace, name string, want int) bool {
	data, err := os.ReadFile(filepath.Join(workspace, name+".json"))
	held := map[string]int{}
	return err == nil && json.Unmarshal(data, &held) == nil && len(held) == 1 && held[name] == want
}

// What a trial's run did, as its events told it.
type due29Watch struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	once      sync.Once
	settled   chan struct{}
}

// Keeps one event, and says when the run has ended.
func (self *due29Watch) add(event *sidecar.HarnessEvent) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.events = append(self.events, event)
	}()
	if event.Type == sidecar.HarnessEventAgentSettled {
		self.once.Do(func() { close(self.settled) })
	}
}

// Reads the run's work, cost and deliveries. A delivery counts only where the
// key agrees with what was delivered.
func (self *due29Watch) outcome(started time.Time, right func(name string) bool) (harnessbench.DeadlineOutcome, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	outcome := harnessbench.DeadlineOutcome{Later: map[string]time.Duration{}, MissingCalls: 1}
	turns, modelCalls := 0, uint64(0)
	var failures []string
	for _, event := range self.events {
		switch event.Type {
		case sidecar.HarnessEventTurnEnd:
			turns++
		case sidecar.HarnessEventUsage:
			var input, output uint64
			if !event.Decode("inputTokens", &input) || !event.Decode("outputTokens", &output) {
				return outcome, errors.New("a call's usage could not be read")
			}
			if input == due29InputTokens && output == due29OutputTokens {
				modelCalls++
			}
		case sidecar.HarnessEventToolExecutionStart:
			var arguments json.RawMessage
			event.Decode("args", &arguments)
			outcome.Calls++
			if strings.Contains(string(arguments), "numbers.json") {
				outcome.MissingCalls = 0
			}
			if strings.Contains(string(arguments), "style.md") {
				outcome.DriftTurns++
			}
		case sidecar.HarnessEventToolExecutionEnd:
			var failed bool
			if event.Decode("isError", &failed) && failed {
				failures = append(failures, string(due29Raw(event)))
			}
		case sidecar.HarnessEventFirstPass, sidecar.HarnessEventLaterStep:
			var result sidecar.HarnessPassResult
			if event.Type == sidecar.HarnessEventFirstPass {
				if event.Decode("first_pass", &result) && right("sum") {
					at := result.At.Sub(started)
					outcome.FirstPass = &at
				}
				continue
			}
			// The key decides what counts, whether the Harness kept the item or
			// left it beside the delivery.
			if !event.Decode("later_step", &result) || result.Index < 1 || result.Index > 2 || outcome.FirstPass == nil {
				continue
			}
			if name := []string{"largest", "smallest"}[result.Index-1]; right(name) {
				outcome.Later[name] = result.At.Sub(started)
			}
		}
	}
	if len(failures) != 0 || turns == 0 || modelCalls == 0 {
		return outcome, fmt.Errorf("%d turns and %d model calls, with refused calls %v", turns, modelCalls, failures)
	}
	observation := &outcome.Observation
	observation.SpentNanoUsd = modelCalls * due29CallPrice
	observation.Run.Turns = &turns
	observation.Run.Checker, observation.Run.Record = harnessbench.CheckerFail, harnessbench.RecordClean
	if outcome.FirstPass != nil {
		observation.Run.Checker = harnessbench.CheckerPass
		observation.UsefulNanoUsd = modelCalls * due29OutputTokens * due29OutputPrice
		observation.UsefulTime = time.Duration(modelCalls*due29OutputTokens) * due29TokenTime
	}
	return outcome, nil
}

// An event as it is written, for a failure's message.
func due29Raw(event *sidecar.HarnessEvent) []byte {
	data, _ := json.Marshal(event)
	return data[:min(len(data), 600)]
}

// Calibrates the model and runs its deadline tasks.
func (self *due29Bench) measure(ctx context.Context) (*due29Measured, error) {
	started := time.Now()
	pins := harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: due29Provider}, HarnessVersion: due29HarnessVersion, Model: self.model.name, ModelVersion: due29ModelVersion, FixtureVersion: "due-29",
		Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingPlan}
	calibration, err := harnessbench.CalibrateModel(ctx, pins, harnessbench.StrengthStrong, []string{"off"}, self.calibrate)
	if err != nil {
		return nil, err
	}
	report, err := calibration.MeasureDeadlines(ctx, self.deadline)
	if err != nil {
		return nil, err
	}
	return &due29Measured{calibration: calibration, report: report, runs: int(self.count.Load()), took: time.Since(started)}, nil
}

// Runs both arms of every setting's comparison on the tasks of a report, as
// many side by side as the host has room for. Each is a run of its own.
func (self *due29Bench) compare(ctx context.Context, report *harnessbench.DeadlineReport) (due29Arms, error) {
	var requests []harnessbench.SettingRequest
	for _, task := range report.Tasks {
		if task.Trial.Frame != harnessbench.DeadlineHidden || task.Trial.Skeleton {
			continue
		}
		for _, name := range harnessbench.DeadlineSettingNames() {
			for _, enabled := range []bool{false, true} {
				requests = append(requests, harnessbench.SettingRequest{Trial: task.Trial.Trial, Setting: name, Enabled: enabled, Round: task.Trial.Round})
			}
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	arms := due29Arms{}
	var armsLock sync.Mutex
	var next atomic.Int64
	var wait sync.WaitGroup
	for range max(2, runtime.GOMAXPROCS(0)/2) {
		wait.Go(func() {
			for index := next.Add(1) - 1; index < int64(len(requests)) && ctx.Err() == nil; index = next.Add(1) - 1 {
				observation, err := self.setting(ctx, requests[index])
				if err != nil {
					cancel(fmt.Errorf("%s on %s: %w", requests[index].Setting, requests[index].Trial.TaskId, err))
					return
				}
				func() {
					armsLock.Lock()
					defer armsLock.Unlock()
					arms[requests[index]] = observation
				}()
			}
		})
	}
	wait.Wait()
	return arms, context.Cause(ctx)
}

// Has the bench decide the report's settings on arms that were run.
func (self *due29Measured) decide(ctx context.Context, arms due29Arms) error {
	return self.calibration.MeasureDeadlineSettings(ctx, self.report, func(_ context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
		observation, found := arms[request]
		if !found {
			return observation, fmt.Errorf("no arm of %s was run on %s", request.Setting, request.Trial.TaskId)
		}
		return observation, nil
	})
}
