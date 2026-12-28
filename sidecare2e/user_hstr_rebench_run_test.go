//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-19's bench: scripted models measured on PAR-16's host, every trial a real run of the Harness on a clock that only
// the model's own work moves. A trial counts six notes and keeps the total as JSON. What the Harness's structure is worth
// follows from what the model does of its own accord:
//
//	careful  writes the total whole. Another leaves it half written, which the parse gate says at once and the check of
//	         finished work only once the run wants to end
//	batches  reads the notes in one response. Another reads one a turn until the Harness reminds it
//	forgets  leaves a note out of some totals unless the strong prompt leads it
//	rereads  told to batch, reads some notes over again in every other task
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	hstr19Gates     = "parse_gates"
	hstr19Reminders = "batch_reminders"
	hstr19Prompt    = "Count the notes and keep the total."
	hstr19Answer    = "The notes are counted."
	hstr19Total     = "total.json"
	hstr19Written   = "Successfully wrote to " + hstr19Total
	hstr19CallPrice = 3_000_000
	hstr19CallTime  = 2 * time.Second
	hstr19Useful    = 10 * hstr19CallPrice
	hstr19Reference = 10 * time.Second
	// the fixtures MODEL-10's controls vouch for, which every pin here names
	hstr19Fixtures = "bench-fixtures-r1"
)

// What a scripted model does of its own accord. Its serving, its version and the release's prompt each change it.
type hstr19Habits struct {
	careful, batches, forgets, rereads bool
}

// A scripted model: it reads each request and scripts its own next answer, so what the Harness did decides what it does.
type hstr19Worker struct {
	t      testing.TB
	model  *computetest.ScriptedModel
	habits hstr19Habits

	stateLock sync.Mutex
	hstr19Work
}

// How far a worker is with its run.
type hstr19Work struct {
	// the task's place in the bench's list, which decides where the model goes wrong
	place int
	// an enclave's worker has a shell in place of the file tools
	shell                          bool
	planned, told, listed, written bool
	// whether the total it wrote last is half a file
	broken bool
	count  int
	left   []string
	again  []string
	calls  int
}

// Starts the next run.
func (self *hstr19Worker) begin(place int, shell bool, habits hstr19Habits) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.habits = habits
	self.hstr19Work = hstr19Work{place: place, shell: shell, left: slices.Clone(par16Notes), count: len(par16Notes)}
}

// What the worker does about what it heard since its last answer: words, or calls.
func (self *hstr19Worker) nextWithLock(strong bool, heard string) (string, []*computetest.ScriptedToolCall) {
	call := func(name string, args any) *computetest.ScriptedToolCall {
		self.calls++
		return parDeskCall(self.t, fmt.Sprintf("count-%d", self.calls), name, args)
	}
	read := func(names []string) []*computetest.ScriptedToolCall {
		reads := []*computetest.ScriptedToolCall{}
		for _, name := range names {
			reads = append(reads, call("read", map[string]string{"path": name + ".md"}))
		}
		return reads
	}
	write := func(broken bool) []*computetest.ScriptedToolCall {
		self.broken = broken
		content := fmt.Sprintf("{\"notes\":%d}\n", self.count)
		if broken {
			content = strings.TrimSuffix(content, "}\n")
		}
		return []*computetest.ScriptedToolCall{call("write", map[string]string{"path": hstr19Total, "content": content})}
	}
	if strong && !self.planned {
		// a strong harness has the model say what it understood before its first change
		self.planned = true
		makes := []string{hstr19Total}
		for _, name := range par16Notes {
			makes = append(makes, name+".md")
		}
		return "", []*computetest.ScriptedToolCall{call(sidecar.AgentToolWorkPlan, map[string]any{"goal": "Count the notes", "done": "The total is kept.",
			"first_pass": []string{"count"}, "deadline": "in an hour",
			"steps": []map[string]any{{"id": "count", "title": "Count the notes", "state": string(sidecar.AgentWorkDoing), "makes": makes}}})}
	}
	if self.shell {
		if self.listed {
			return hstr19Answer, nil
		}
		self.listed = true
		return "", []*computetest.ScriptedToolCall{call("bash", map[string]any{"command": "ls"})}
	}
	if !self.told && strings.Contains(heard, par16Reminder) {
		self.told = true
		if self.habits.rereads && self.place%2 == 1 {
			self.again = slices.Clone(par16Notes[:4])
		}
	}
	switch {
	case len(self.left) != 0:
		names := self.left[:1]
		if self.habits.batches || self.told {
			names = self.left
		}
		self.left = self.left[len(names):]
		return "", read(names)
	case len(self.again) != 0:
		names := self.again[:1]
		self.again = self.again[1:]
		return "", read(names)
	case !self.written:
		self.written = true
		if self.habits.forgets && !strong && self.place%3 == 0 {
			self.count--
		}
		return "", write(!self.habits.careful)
	case self.broken && !strings.Contains(heard, hstr19Written):
		// the gate refused it, or the check of finished work sent it back
		return "", write(false)
	}
	return hstr19Answer, nil
}

// Whether a request carries the strong harness's prompt.
func hstr19Strong(request *sidecar.InferRequest) bool {
	return slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool {
		return message.Role == sidecar.InferRoleSystem && strings.Contains(message.Text(), par16Taught)
	})
}

// Scripts the answer to request.
func (self *hstr19Worker) answer(request *sidecar.InferRequest) error {
	heard := ""
	for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role != sidecar.InferRoleAssistant; i-- {
		if request.Messages[i].Role != sidecar.InferRoleSystem {
			heard = request.Messages[i].Text() + "\n" + heard
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	text, calls := self.nextWithLock(hstr19Strong(request), heard)
	turn := &computetest.ScriptedTurn{ToolCalls: calls, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20, ChargeNanoUsd: hstr19CallPrice}}
	if text != "" {
		turn.Text = []string{text}
	}
	return self.model.Script(turn)
}

// Answers a bench call after the time a turn takes.
func (self *hstr19Worker) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	if err := par16Take(ctx, hstr19CallTime); err != nil {
		return nil, err
	}
	if err := self.answer(request); err != nil {
		return nil, err
	}
	return open(ctx, request)
}

// The harness one arm of a comparison runs in.
type hstr19Arm struct {
	strength         harnessbench.Strength
	gates, reminders bool
}

// The same harness with one switch set.
func (self hstr19Arm) with(setting string, enabled bool) hstr19Arm {
	switch setting {
	case hstr19Gates:
		self.gates = enabled
	case hstr19Reminders:
		self.reminders = enabled
	}
	return self
}

// Whether a switch is on.
func (self hstr19Arm) has(setting string) bool {
	return map[string]bool{hstr19Gates: self.gates, hstr19Reminders: self.reminders}[setting]
}

// The switches as the signed policy carries them.
func (self hstr19Arm) settings(measuredOn string) *sidecar.HarnessModelSettings {
	of := func(on bool) sidecar.HarnessSwitch {
		if on {
			return sidecar.HarnessSwitchOn
		}
		return sidecar.HarnessSwitchOff
	}
	return &sidecar.HarnessModelSettings{MeasuredOn: measuredOn, ParseGates: of(self.gates), BatchReminders: of(self.reminders)}
}

// The harness a model starts in when nothing was measured of it.
func hstr19Default(strength harnessbench.Strength) hstr19Arm {
	strong := strength == harnessbench.StrengthStrong
	return hstr19Arm{strength: strength, gates: strong, reminders: strong}
}

// One arm's Harness on one profile, with the scripted model in front of it.
type hstr19Host struct {
	*par16Host
	worker *hstr19Worker
}

// One model's bench at one set of pins.
type hstr19Bench struct {
	t      testing.TB
	pins   harnessbench.Provenance
	habits hstr19Habits
	stage  *harnessbench.Stage
	hosts  map[string]*hstr19Host
	runs   int
}

// Opens the bench of one model on a clock of its own, and closes its hosts once work is done.
func benchHstr19(t *testing.T, pins harnessbench.Provenance, habits hstr19Habits, work func(ctx context.Context, bench *hstr19Bench)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: pins.Milestone, Billing: pins.Billing, EnclaveProfile: true})
		if err != nil || stage.PartialPreflight() {
			t.Fatalf("stage the bench's tasks: %v", err)
		}
		bench := &hstr19Bench{t: t, pins: pins, habits: habits, stage: stage, hosts: map[string]*hstr19Host{}}
		defer func() {
			for _, host := range bench.hosts {
				host.harness.Close()
			}
		}()
		work(ctx, bench)
		t.Logf("%s on %s under %s took %d runs", pins.Model, pins.Serving.Quantization, pins.HarnessVersion, bench.runs)
	})
}

// The host of an arm on a profile. A run's evidence is read against its vault's whole log, so a host takes only so many.
func (self *hstr19Bench) host(ctx context.Context, arm hstr19Arm, profile harnessbench.Profile) *hstr19Host {
	key := fmt.Sprintf("%+v/%s", arm, profile)
	if host := self.hosts[key]; host != nil && host.trials == due14HostTrials {
		host.harness.Close()
		delete(self.hosts, key)
	}
	if self.hosts[key] == nil {
		served, spare := computetest.ScriptedManifestModel(self.pins.Model), computetest.ScriptedManifestModel("spare")
		served.HarnessStrength, served.HarnessSettings = sidecar.HarnessStrength(arm.strength), arm.settings("2026-11-20")
		if arm.strength == harnessbench.StrengthWeak {
			served.Measured, served.MeasuredOn = true, "2026-11-20"
		}
		host := &hstr19Host{par16Host: newPar16Host(self.t, ctx, par16Single, profile, served, spare)}
		host.worker = &hstr19Worker{t: self.t, model: host.model}
		host.par16Host.worker = host.worker.infer
		self.hosts[key] = host
	}
	return self.hosts[key]
}

// Runs one task in an arm's harness and reads its evidence: the total from the workspace, the calls from the signed record.
func (self *hstr19Bench) try(ctx context.Context, arm hstr19Arm, taskId string, limit harnessbench.RunLimit) (harnessbench.TaskRun, error) {
	none := harnessbench.TaskRun{}
	profile := due14Profile(taskId)
	enclave := profile == harnessbench.ProfileEnclave
	host := self.host(ctx, arm, profile)
	host.worker.begin(slices.Index(self.stage.TaskIds(), taskId), enclave, self.habits)
	host.trials++
	self.runs++
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("trial-%d", host.trials), Model: "local-" + self.pins.Model + "-off", Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}}
	if enclave {
		spec.Tools = []string{"bash", sidecar.AgentToolWorkPlan}
	}
	agent, err := host.harness.NewAgent(ctx, spec)
	if err != nil {
		return none, err
	}
	workspace := ""
	if !enclave {
		entries, err := agentFolders(host.parent)
		if err != nil || len(entries) != 1 {
			return none, fmt.Errorf("the trial has %d workspaces: %v", len(entries), err)
		}
		workspace = filepath.Join(host.parent, entries[0].Name())
		if err := hstr19Notes(workspace, ""); err != nil {
			return none, err
		}
	}
	start := time.Now()
	stalled := time.NewTimer(par16TrialLimit)
	defer stalled.Stop()
	if err := agent.Prompt(ctx, hstr19Prompt, nil); err != nil {
		return none, err
	}
	reason := ""
	for settled := false; !settled; {
		select {
		case event := <-host.events:
			if settled = event.Type == sidecar.HarnessEventAgentSettled && event.Agent == agent.Id().String(); settled {
				event.Decode("stopReason", &reason)
			}
		case <-stalled.C:
			return none, fmt.Errorf("%s in %+v did not settle", taskId, arm)
		}
	}
	wall, run := time.Since(start), agent.Run().Id()
	passed := enclave
	if !enclave {
		held, err := os.ReadFile(filepath.Join(workspace, hstr19Total))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return none, err
		}
		passed = string(held) == fmt.Sprintf("{\"notes\":%d}\n", len(par16Notes))
	}
	agent.Close()
	if reason != sidecar.HarnessStopEnded {
		return none, fmt.Errorf("%s in %+v ended as %q", taskId, arm, reason)
	}
	observed, err := host.read(ctx, run)
	if err != nil {
		return none, fmt.Errorf("%s in %+v: %w", taskId, arm, err)
	}
	turns := len(observed.ModelCalls)
	spent := uint64(turns) * hstr19CallPrice
	row := harnessbench.TaskRun{TaskId: taskId, RunId: harnessbench.RunId(run), Profile: profile, BashEnabled: enclave, Checker: harnessbench.CheckerFail,
		Record: harnessbench.RecordClean, AppliedLimit: limit, ChargeNanoUsd: &spent, Turns: &turns, Elapsed: &wall}
	if passed {
		row.Checker = harnessbench.CheckerPass
	}
	return row, nil
}

// Puts the notes in a workspace, each holding words.
func hstr19Notes(workspace, words string) error {
	for _, name := range par16Notes {
		if err := os.WriteFile(filepath.Join(workspace, name+".md"), []byte("The "+name+" note. "+words+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Compares the strengths, each in the harness an unmeasured model gets, on as many rounds as the bench asks.
func (self *hstr19Bench) compare(ctx context.Context) harnessbench.PairedComparison {
	self.t.Helper()
	controls := (&userModel10Bench{stage: self.stage}).controls()
	compared, err := harnessbench.RunPairs(ctx, self.pins, controls, func(ctx context.Context, request harnessbench.PairRequest) ([]harnessbench.Round, error) {
		rounds := []harnessbench.Round{}
		for number := request.FirstRound; number < request.FirstRound+request.RoundCount; number++ {
			for _, strength := range []harnessbench.Strength{harnessbench.StrengthStrong, harnessbench.StrengthWeak} {
				round := harnessbench.Round{Number: number, Strength: strength, Provenance: request.Provenance}
				for _, task := range self.stage.Tasks {
					row, err := self.try(ctx, hstr19Default(strength), task.TaskId, task.Limit)
					if err != nil {
						return nil, err
					}
					round.Tasks = append(round.Tasks, row)
				}
				rounds = append(rounds, round)
			}
		}
		return rounds, nil
	})
	if err != nil {
		self.t.Fatalf("compare the %s model's strengths: %v", self.pins.Model, err)
	}
	return compared
}

// Runs one trial in an arm's harness, at the limit the bench gives it.
func (self *hstr19Bench) observe(ctx context.Context, arm hstr19Arm, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
	row, err := self.try(ctx, arm, request.TaskId, request.Limit)
	if err != nil {
		return harnessbench.CalibrationObservation{}, err
	}
	observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: *row.ChargeNanoUsd, Run: row}
	if row.Checker == harnessbench.CheckerPass {
		observation.UsefulNanoUsd, observation.UsefulTime = hstr19Useful, hstr19Reference
	}
	return observation, nil
}

// Calibrates the model in the harness it has now.
func (self *hstr19Bench) calibrate(ctx context.Context, current hstr19Arm) *harnessbench.ModelCalibration {
	self.t.Helper()
	calibrated, err := harnessbench.CalibrateModel(ctx, self.pins, current.strength, []string{"off"}, func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
		return self.observe(ctx, current, request)
	})
	if err != nil {
		self.t.Fatalf("calibrate the %s model: %v", self.pins.Model, err)
	}
	return calibrated
}

// Runs a setting's trials in the harness the model has now, with that one switch as each trial asks.
func (self *hstr19Bench) trials(current hstr19Arm) harnessbench.SettingRunner {
	return func(ctx context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
		return self.observe(ctx, current.with(request.Setting, request.Enabled), request.Trial)
	}
}
