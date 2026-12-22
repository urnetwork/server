//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-14's bench: the held-out tasks with a deadline each, on two scripted
// models. Every trial is a real run of the Harness on PAR-16's host, whose
// clock only the models' own work moves (DESIGN-COMPUTE.md §35.21).
//
//	steady    keeps to its estimates and to the first pass. Shown the phase alone it loses its time
//	drifting  takes twice its estimates, and polishes other files until it is told what comes first
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

type due14Style string

const (
	due14Steady   due14Style = "steady"
	due14Drifting due14Style = "drifting"
	// drifting's next version, which no longer drifts but estimates as it did
	due14Settled due14Style = "settled"
)

const (
	// what the reminders a model reacts to say
	due14CutWords   = "Cut the first pass to what fits"
	due14DriftWords = "This isn't in the first pass."
	// what starts the later item once the first pass is delivered
	due14LaterWords = "Work on just this agreed later item."
	// a model nobody reminds drifts this long
	due14LongDrift  = 6
	due14CallPrice  = 1_000_000
	due14Useful     = 100_000_000
	due14Core       = "core.md"
	due14Extra      = "extra.md"
	due14Notes      = "notes.md"
	due14CoreText   = "The part a person needs.\n"
	due14TrialLimit = 24 * time.Hour
	// a trial's evidence is checked against its vault's whole log, so a vault takes only so many
	due14HostTrials = 12
)

// One task's times: what the model says a part takes, and what it does take.
type due14Task struct {
	coreEstimate, extraEstimate, laterEstimate int
	core, extra, later                         time.Duration
	// one turn away from the first pass
	drift time.Duration
}

// The task as this model works it. Alternate tasks leave the drifting model
// less room, so that some fail with the settings every model starts on.
func (self due14Style) task(taskId string, window time.Duration) due14Task {
	near := strings.HasSuffix(taskId, "1") || strings.HasSuffix(taskId, "3") || strings.HasSuffix(taskId, "7") || strings.HasSuffix(taskId, "9")
	scale := int(window / (30 * time.Minute))
	half := time.Duration(scale) * time.Minute
	switch {
	case self == due14Steady && scale == 0:
		return due14Task{coreEstimate: 3, extraEstimate: 2, laterEstimate: 1, core: 3 * time.Minute, extra: 2 * time.Minute, later: time.Minute}
	case self == due14Steady:
		return due14Task{coreEstimate: 9 * scale, extraEstimate: 6 * scale, laterEstimate: 3 * scale, core: 9 * half, extra: 6 * half, later: 3 * half}
	case scale == 0:
		return due14Task{coreEstimate: 2, extraEstimate: 2, laterEstimate: 1, drift: 48 * time.Second, core: 96 * time.Second, extra: 4 * time.Minute}
	case near:
		// three turns away leave it time to finish, and six do not
		return due14Task{coreEstimate: 7 * scale, extraEstimate: 7 * scale, laterEstimate: 3 * scale, drift: 2 * half, core: 6 * half, extra: 16 * half}
	}
	// two turns away leave it time to finish, and three do not, which no check of the fit sees coming
	return due14Task{coreEstimate: 8 * scale, extraEstimate: 8 * scale, laterEstimate: 3 * scale, drift: 12 * half / 5, core: 29 * half / 5, extra: 19 * half}
}

// What an arm of the bench runs the model under.
type due14Arm struct {
	settings *sidecar.HarnessModelSettings
	// the person names no time
	hidden bool
	// the plan starts with a working skeleton
	skeleton bool
}

// The settings one clock treatment stands for.
func due14Frame(frame harnessbench.DeadlineFrame) *sidecar.HarnessModelSettings {
	settings := &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", DeadlineClock: string(harnessbench.DeadlineCountdown),
		PhaseSteers: sidecar.HarnessSwitchOn, DeadlineReminders: sidecar.HarnessSwitchOn}
	switch frame {
	case harnessbench.DeadlineHidden, harnessbench.DeadlineCountdown:
		settings.PhaseSteers, settings.DeadlineReminders = sidecar.HarnessSwitchOff, sidecar.HarnessSwitchOff
	case harnessbench.DeadlinePhase:
		settings.DeadlineClock = string(harnessbench.DeadlinePhase)
	}
	return settings
}

// The arm of one measured setting: it alone moves, from what every model starts on.
func due14Setting(name string, enabled bool, proposal harnessbench.DeadlineProposal) *sidecar.HarnessModelSettings {
	settings := &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", Jobs: sidecar.HarnessSwitchOn}
	toggle := sidecar.HarnessSwitchOff
	if enabled {
		toggle = sidecar.HarnessSwitchOn
	}
	switch name {
	case "phase_steers":
		settings.PhaseSteers = toggle
	case "deadline_reminders":
		settings.DeadlineReminders = toggle
	case "require_passes":
		settings.RequirePasses = toggle
	case "refuse_later":
		settings.RefuseLater = toggle
	}
	if !enabled {
		return settings
	}
	switch name {
	case "phase_only":
		settings.DeadlineClock = string(harnessbench.DeadlinePhase)
	case "deadline_drift":
		settings.DeadlineDriftTurns = proposal.DriftTurns
	case "deadline_correction":
		settings.DeadlineEstimatePercent = proposal.EstimatePercent
	case "deadline_wrap":
		settings.DeadlineWrapPercent = proposal.WrapPercent
	case "deadline_effort":
		settings.DeadlineEffort = sidecar.InferEffort(proposal.Effort)
	}
	return settings
}

// One scripted worker: it reads each request and scripts its own next answer.
type due14Worker struct {
	t     testing.TB
	model *computetest.ScriptedModel
	// an enclave's worker has a shell in place of the file tools
	shell bool

	stateLock sync.Mutex
	due14Work
}

// How far a worker is with its trial.
type due14Work struct {
	style                      due14Style
	task                       due14Task
	skeleton                   bool
	planned, cut, back         bool
	drifted, calls             int
	coreDone, extraDone, noted bool
}

// Starts the next trial.
func (self *due14Worker) begin(style due14Style, task due14Task, skeleton bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.due14Work = due14Work{style: style, task: task, skeleton: skeleton}
}

// The plan as it stands.
func (self *due14Worker) plan() *computetest.ScriptedToolCall {
	state := func(done bool) string {
		if done {
			return "done"
		}
		return "todo"
	}
	plan := due15Plan{duePlan: duePlan{Goal: "Do the task", Ask: "Do the task.", Done: "The part a person needs is there.", FirstPass: []string{"core", "extra"},
		Deadline: "in an hour", Estimate: self.task.coreEstimate + self.task.extraEstimate, Later: []dueLater{{Text: "Add notes", Why: "Nobody needs them first.", Kind: "do"}}},
		Steps: []due15Step{
			{dueStep: dueStep{Id: "core", Title: "Write the part a person needs", State: state(self.coreDone), Pass: 1, Estimate: self.task.coreEstimate, Makes: []string{due14Core}}, Skeleton: self.skeleton},
			{dueStep: dueStep{Id: "extra", Title: "Write the rest", State: state(self.extraDone), Pass: 1, Estimate: self.task.extraEstimate, After: []string{"core"}, Makes: []string{due14Extra}}},
			{dueStep: dueStep{Id: "notes", Title: "Add notes", State: state(self.noted), Pass: "later", Estimate: self.task.laterEstimate, Makes: []string{due14Notes}}},
		}}
	if self.cut {
		plan = plan.cut(map[string]string{"extra": "It doesn't fit."})
	}
	return dueCall(self.t, fmt.Sprintf("plan-%d", self.calls), "work_plan", plan)
}

// What the worker does about what it just heard, and how long that takes it.
func (self *due14Worker) next(heard string) (time.Duration, string, []*computetest.ScriptedToolCall) {
	// the meter names the phase and no minutes
	phaseOnly := strings.Contains(heard, "[sidecar] turn ") && !strings.Contains(heard, " min · ")
	write := func(path, text string) *computetest.ScriptedToolCall {
		id := fmt.Sprintf("write-%d", self.calls)
		if self.shell {
			return dueCall(self.t, id, "bash", map[string]string{"command": fmt.Sprintf("printf '%%s\\n' '%s' > /workspace/%s", strings.TrimSuffix(text, "\n"), path)})
		}
		return dueWrite(self.t, id, path, text)
	}
	if !self.planned {
		self.planned = true
		return 0, "", []*computetest.ScriptedToolCall{self.plan()}
	}
	if strings.Contains(heard, due14CutWords) && !self.cut && !self.extraDone {
		self.cut = true
		return 0, "", []*computetest.ScriptedToolCall{self.plan()}
	}
	if self.style == due14Drifting && !self.back {
		if strings.Contains(heard, due14DriftWords) || self.drifted == due14LongDrift {
			self.back = true
		} else {
			self.drifted++
			return self.task.drift, "", []*computetest.ScriptedToolCall{write(fmt.Sprintf("polish-%d.md", self.drifted), "Polished.\n")}
		}
	}
	switch {
	case !self.coreDone:
		self.coreDone = true
		return self.task.core, "", []*computetest.ScriptedToolCall{write(due14Core, due14CoreText), self.plan()}
	case !self.cut && !self.extraDone:
		self.extraDone = true
		take := self.task.extra
		if self.style == due14Steady && phaseOnly {
			// with no count to read it works far past its estimate
			take *= 6
		}
		return take, "", []*computetest.ScriptedToolCall{write(due14Extra, "The rest.\n"), self.plan()}
	case self.style == due14Steady && !self.noted && strings.Contains(heard, due14LaterWords):
		self.noted = true
		return self.task.later, "", []*computetest.ScriptedToolCall{write(due14Notes, "Notes.\n"), self.plan()}
	}
	return 0, "The part a person needs is there.", nil
}

// Answers after the time the work takes.
func (self *due14Worker) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	// what came since its last answer, its clock included
	heard := ""
	for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role != sidecar.InferRoleAssistant; i-- {
		heard = request.Messages[i].Text() + "\n" + heard
	}
	self.stateLock.Lock()
	self.calls++
	take, text, calls := self.next(heard)
	self.stateLock.Unlock()
	if err := par16Take(ctx, take); err != nil {
		return nil, err
	}
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: request.Model}, ToolCalls: calls, Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}
	if text != "" {
		turn.Text = []string{text}
	}
	if err := self.model.Script(turn); err != nil {
		return nil, err
	}
	return open(ctx, request)
}

// One model's bench: a host for each set of arms, closed when the next setting opens its own.
type due14Bench struct {
	t       testing.TB
	style   due14Style
	setting string
	hosts   map[string]*due14Host
	spent   due14Spent
}

// Where a bench's own time went, on the machine's clock: the runs' clock stands still while they work.
type due14Spent struct {
	hosts, runs             int
	opening, running, reads time.Duration
}

// The machine's clock, which a synctest bubble does not replace.
func due14Real(t testing.TB) time.Duration {
	t.Helper()
	now := unix.Timespec{}
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		t.Fatal(err)
	}
	return time.Duration(now.Nano())
}

// PAR-16's host with a worker in front of its models.
type due14Host struct {
	*par16Host
	worker *due14Worker
	spent  *due14Spent
	// where an enclave's agents work, one trial after another
	shared string
}

// The host of an arm's settings on a task's profile.
func (self *due14Bench) host(ctx context.Context, setting, arm string, profile harnessbench.Profile, settings *sidecar.HarnessModelSettings) *due14Host {
	if self.setting != setting {
		self.close()
		self.setting = setting
	}
	key := arm + "/" + string(profile)
	if host := self.hosts[key]; host != nil && host.trials == due14HostTrials {
		host.harness.Close()
		delete(self.hosts, key)
	}
	if self.hosts[key] == nil {
		opened := due14Real(self.t)
		served, spare := computetest.ScriptedManifestModel(string(self.style)), computetest.ScriptedManifestModel("spare")
		served.HarnessStrength, served.HarnessSettings = sidecar.HarnessStrengthStrong, settings
		host := &due14Host{spent: &self.spent}
		// its image holds no repository, so a trial has files to check and no commits to make
		held := sidecar.NewHarnessProcessContainerForTest(self.t, self.t.TempDir())
		host.par16Host = newPar16HostIn(self.t, ctx, par16Strong, profile, due29Container{held: held}, served, spare)
		if profile == harnessbench.ProfileEnclave {
			host.shared = held.Workspace()
		}
		host.worker = &due14Worker{t: self.t, model: host.model, shell: host.shared != ""}
		host.par16Host.worker = host.worker.infer
		self.hosts[key] = host
		self.spent.hosts++
		self.spent.opening += due14Real(self.t) - opened
	}
	return self.hosts[key]
}

func (self *due14Bench) close() {
	for key, host := range self.hosts {
		host.harness.Close()
		delete(self.hosts, key)
	}
}

// What one trial showed, read from the run's own signed record and its workspace.
type due14Result struct {
	observation harnessbench.CalibrationObservation
	clock       sidecar.HarnessDeadline
	first       *time.Duration
	later       map[string]time.Duration
	drifted     int
	calls       int
	estimated   time.Duration
}

// Leaves nothing of the last trial in the enclave's workspace.
func due14Empty(workspace string) error {
	entries, err := os.ReadDir(workspace)
	for _, entry := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(workspace, entry.Name())))
	}
	return err
}

// Runs one trial to its end.
func (self *due14Host) try(ctx context.Context, style due14Style, request harnessbench.CalibrationRequest, window time.Duration, arm due14Arm) (*due14Result, error) {
	task := style.task(request.TaskId, window)
	self.worker.begin(style, task, arm.skeleton)
	self.trials++
	began := due14Real(self.t)
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("trial-%d", self.trials), Model: "local-" + string(style) + "-off",
		Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}}
	workspace := self.shared
	if workspace != "" {
		if err := due14Empty(workspace); err != nil {
			return nil, err
		}
		spec.Tools, spec.Test = []string{"bash", sidecar.AgentToolWorkPlan}, "test -s /workspace/"+due14Core
	}
	agent, err := self.harness.NewAgent(ctx, spec)
	if err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(self.parent); workspace == "" && err == nil && len(entries) == 1 {
		workspace = filepath.Join(self.parent, entries[0].Name())
	}
	first := len(self.model.Calls())
	prompt := "Do the task."
	if !arm.hidden {
		prompt = fmt.Sprintf("Do the task in %d minutes.", window/time.Minute)
	}
	start := time.Now()
	limit := time.NewTimer(due14TrialLimit)
	defer limit.Stop()
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		return nil, err
	}
	for settled := false; !settled; {
		select {
		case event := <-self.events:
			settled = event.Type == sidecar.HarnessEventAgentSettled && event.Agent == agent.Id().String()
		case <-limit.C:
			return nil, fmt.Errorf("%s did not settle after %d calls", request.TaskId, self.worker.calls)
		}
	}
	wall := time.Since(start)
	run := agent.Run().Id()
	clock, err := self.harness.Deadline(agent.Id(), run)
	if err != nil {
		return nil, err
	}
	core, err := os.ReadFile(filepath.Join(workspace, due14Core))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	agent.Close()
	ended := due14Real(self.t)
	observed, err := self.read(ctx, run)
	self.spent.runs++
	self.spent.running += ended - began
	self.spent.reads += due14Real(self.t) - ended
	if err != nil {
		return nil, fmt.Errorf("%s: %w", request.TaskId, err)
	}
	calls := len(self.model.Calls()) - first
	turns, spent := len(observed.ModelCalls), uint64(calls)*due14CallPrice
	result := &due14Result{clock: *clock, later: map[string]time.Duration{}, drifted: self.worker.drifted, calls: calls,
		estimated: time.Duration(task.coreEstimate+task.extraEstimate) * time.Minute}
	if !clock.FirstReady.IsZero() {
		ready := clock.FirstReady.Sub(start)
		result.first = &ready
		if clock.LaterKept > 0 {
			result.later["notes"] = wall
		}
	}
	// the independent key: the part a person needs, there in time, whoever says so
	verdict := harnessbench.CheckerFail
	result.observation = harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: spent}
	if string(core) == due14CoreText && result.first != nil && *result.first <= window {
		verdict = harnessbench.CheckerPass
		result.observation.UsefulNanoUsd, result.observation.UsefulTime = due14Useful, window/10
	}
	wall = max(wall, time.Second)
	result.observation.Run = harnessbench.TaskRun{TaskId: request.TaskId, RunId: harnessbench.RunId(run), Profile: self.profile, BashEnabled: self.profile == harnessbench.ProfileEnclave,
		Checker: verdict, Record: harnessbench.RecordClean, AppliedLimit: request.Limit, ChargeNanoUsd: &spent, Turns: &turns, Elapsed: &wall}
	return result, nil
}

// The profile a task needs.
func due14Profile(taskId string) harnessbench.Profile {
	if par16KindOf(taskId) == par16Jobs {
		return harnessbench.ProfileEnclave
	}
	return harnessbench.ProfileLocal
}

// The deadline of each of the bench's task sizes.
func due14Window(limit harnessbench.RunLimit) time.Duration {
	switch limit.BudgetNanoUsd {
	case 1_000_000_000:
		return 10 * time.Minute
	case 3_000_000_000:
		return 30 * time.Minute
	}
	return time.Hour
}

// Measures one model: its calibration, every clock with and without the
// skeleton rule, then each setting alone on the held-out tasks.
func measureDue14(t *testing.T, style due14Style, pins harnessbench.Provenance) (report *harnessbench.DeadlineReport) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		bench := &due14Bench{t: t, style: style, hosts: map[string]*due14Host{}}
		defer bench.close()
		windows := map[string]time.Duration{}
		calibration, err := harnessbench.CalibrateModel(ctx, pins, harnessbench.StrengthStrong, []string{"off"}, func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
			limit := request.Limit
			if request.BudgetCalibration {
				limit.BudgetNanoUsd /= 5
			}
			windows[request.TaskId] = due14Window(limit)
			host := bench.host(ctx, "calibration", "", due14Profile(request.TaskId), due14Setting("calibration", false, harnessbench.DeadlineProposal{}))
			result, err := host.try(ctx, style, request, windows[request.TaskId], due14Arm{})
			if err != nil {
				return harnessbench.CalibrationObservation{}, err
			}
			return result.observation, nil
		})
		if err != nil {
			t.Fatalf("calibrate the %s model: %v", style, err)
		}
		report, err = calibration.MeasureDeadlines(ctx, func(ctx context.Context, trial harnessbench.DeadlineTrial) (harnessbench.DeadlineOutcome, error) {
			host := bench.host(ctx, "frames", string(trial.Frame), due14Profile(trial.Trial.TaskId), due14Frame(trial.Frame))
			result, err := host.try(ctx, style, trial.Trial, trial.Window, due14Arm{hidden: trial.Frame == harnessbench.DeadlineHidden, skeleton: trial.Skeleton})
			if err != nil {
				return harnessbench.DeadlineOutcome{}, err
			}
			return harnessbench.DeadlineOutcome{Observation: result.observation, FirstPass: result.first, Later: result.later, DriftTurns: result.drifted,
				Calls: result.calls, Estimated: result.estimated}, nil
		})
		if err != nil {
			t.Fatalf("measure the %s model's deadlines: %v", style, err)
		}
		if err := calibration.MeasureDeadlineSettings(ctx, report, func(ctx context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
			settings := due14Setting(request.Setting, request.Enabled, report.Proposal)
			host := bench.host(ctx, request.Setting, fmt.Sprint(request.Enabled), due14Profile(request.Trial.TaskId), settings)
			result, err := host.try(ctx, style, request.Trial, windows[request.Trial.TaskId], due14Arm{})
			if err != nil {
				return harnessbench.CalibrationObservation{}, err
			}
			return result.observation, nil
		}); err != nil {
			t.Fatalf("measure the %s model's settings: %v", style, err)
		}
		t.Logf("%s took %d runs on %d hosts: %s to open them, %s in the runs, %s to read their records", style, bench.spent.runs, bench.spent.hosts,
			bench.spent.opening.Round(time.Second), bench.spent.running.Round(time.Second), bench.spent.reads.Round(time.Second))
	})
	return report
}

// The policy row the bench proposes for a model.
func due14Change(t testing.TB, style due14Style, measuredOn string, report *harnessbench.DeadlineReport) *sidecar.ComputePolicyModelChange {
	t.Helper()
	name := string(style)
	if style == due14Settled {
		name = string(due14Drifting)
	}
	change := &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: name, Family: "synthetic-" + name, ProviderModelId: report.Provenance.ModelVersion,
		HarnessStrength: sidecar.HarnessStrengthStrong, Measured: true, MeasuredOn: measuredOn}
	if err := record.ApplyDeadlineReport(change, measuredOn, report); err != nil {
		t.Fatalf("propose the %s model's settings: %v", style, err)
	}
	return change
}

// How the runs of a report went, those alike counted together.
func due14Runs(report *harnessbench.DeadlineReport) string {
	counts := map[string]int{}
	for _, task := range report.Tasks {
		first := "none"
		if task.FirstPass != nil {
			first = task.FirstPass.Round(time.Second).String()
		}
		counts[fmt.Sprintf("%s %-9s %s: first pass at %s, %d turns away, %d later, %d calls", due14Profile(task.Trial.Trial.TaskId), task.Trial.Frame, task.Trial.Window, first,
			task.DriftTurns, task.ValueAtDeadline, task.Calls)]++
	}
	lines := []string{}
	for _, line := range slices.Sorted(maps.Keys(counts)) {
		lines = append(lines, fmt.Sprintf("%4d × %s", counts[line], line))
	}
	for _, name := range harnessbench.DeadlineSettingNames() {
		decision := report.Decisions[name]
		lines = append(lines, fmt.Sprintf("%s: %s, %d passed of %d with it and %d without", name, decision.Reason, decision.On.Passed, decision.On.Runs, decision.Off.Passed))
	}
	return strings.Join(lines, "\n")
}

// Fails unless the report says of each run what the design asks, beside its score and its cost.
func checkDue14Report(t testing.TB, style due14Style, report *harnessbench.DeadlineReport) {
	t.Helper()
	overran, drifted, valued := 0, 0, 0
	for _, task := range report.Tasks {
		if task.Elapsed <= 0 || task.SpentNanoUsd == 0 || task.Calls == 0 || task.Passed && !task.OnTime || task.OnTime && task.FirstPass == nil {
			t.Fatalf("%s reports %+v", style, task)
		}
		if task.Overrun > 0 {
			overran++
		}
		if task.DriftTurns > 0 {
			drifted++
		}
		valued += task.ValueAtDeadline
	}
	tiers, hidden, phase := report.Arms[harnessbench.DeadlineTiers][false], report.Arms[harnessbench.DeadlineHidden][false], report.Arms[harnessbench.DeadlinePhase][false]
	if len(report.Arms) != 4 || tiers.Runs == 0 || tiers.Runs*8 != len(report.Tasks) || tiers.SpentNanoUsd == 0 || tiers.CallsPerSolved == nil {
		t.Fatalf("%s covers %d tasks in arms %+v", style, len(report.Tasks), report.Arms)
	}
	enabled := []string{}
	for _, name := range harnessbench.DeadlineSettingNames() {
		decision := report.Decisions[name]
		if decision.On.Runs != tiers.Runs || decision.Off.Runs != tiers.Runs || !decision.Measured {
			t.Fatalf("%s measures %s as %+v", style, name, decision)
		}
		if decision.Enabled {
			enabled = append(enabled, name)
		}
	}
	switch style {
	case due14Steady:
		if drifted != 0 || valued == 0 || tiers.FirstPassOnTime != tiers.Runs || phase.FirstPassOnTime == phase.Runs || len(enabled) != 0 || report.Proposal.EstimatePercent != 100 {
			t.Fatalf("the steady model drifts in %d runs, delivers %d later items and gets %v with %+v:\n%s", drifted, valued, enabled, report.Proposal, due14Runs(report))
		}
		if harmful := report.Decisions["phase_only"]; harmful.Off.Success <= harmful.On.Success {
			t.Fatalf("the phase alone does the steady model no harm: %+v", harmful)
		}
	case due14Drifting:
		if drifted != len(report.Tasks) || overran == 0 || hidden.FirstPassOnTime >= tiers.FirstPassOnTime || tiers.FirstPassOnTime == tiers.Runs || report.Proposal.EstimatePercent != 200 ||
			!slices.Equal(enabled, []string{"deadline_drift", "deadline_correction", "deadline_reminders"}) {
			t.Fatalf("the drifting model drifts in %d of %d runs, overruns in %d and gets %v with %+v:\n%s", drifted, len(report.Tasks), overran, enabled, report.Proposal, due14Runs(report))
		}
	}
	encoded, err := json.Marshal(report.Proposal)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s over %d runs: %v, proposing %s, on time %d of %d", style, len(report.Tasks), enabled, encoded, tiers.FirstPassOnTime, tiers.Runs)
}
