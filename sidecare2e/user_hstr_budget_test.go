//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-14: the bench sizes each model's budgets from real runs of the Harness on PAR-16's host. A metered model answers
// through a router whose catalog prices it, and the device's own ledger holds each call's worst case against the run's
// budget, so a run that needs more is stopped by the Harness and not by the test.
//
//	price     $4 and $20 a million tokens, in a window that makes one call's worst case exactly a dollar
//	a run     calls of a dollar each, after a first that takes what the whole dollars leave
//	local     the same runs on a model that charges nothing, which the bench stops at their size's time
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"google.golang.org/protobuf/proto"
)

const (
	hstr14Dollar   = uint64(1_000_000_000)
	hstr14StepTool = "bench_step"
	hstr14Done     = "The task is done."
	hstr14Wrong    = "I am not sure it is done."
	hstr14Provider = "fixture"
	hstr14Day      = "2026-12-21"
	// what a call takes
	hstr14CallTime = 20 * time.Second
	// the most one takes on the device's own engine
	hstr14LocalCall = 2 * time.Minute
	// what a run asks for that goes on until something stops it
	hstr14Endless = 40 * hstr14Dollar
	// how a run that reached its budget reads in the Harness's words
	hstr14Refusal = "the run's budget has"
)

// How one run goes: what its calls are charged together, how long they take together and what its model says at last.
type hstr14Plan struct {
	spend  uint64
	takes  time.Duration
	answer string
}

// One model call of a run: a step of the work, or the last words.
type hstr14Turn struct {
	step   int
	text   string
	charge uint64
	take   time.Duration
}

// What the bench holds of one finished run.
type hstr14Run struct {
	id      sidecar.Id
	spent   uint64
	calls   int
	elapsed time.Duration
	passed  bool
	capped  bool
	record  *harnessbench.RecordedRun
}

// One model's bench: a host for each profile its tasks need, and the device's ledger of run budgets.
type hstr14Bench struct {
	t      testing.TB
	name   string
	local  bool
	ledger *sidecar.BudgetLedger
	hosts  map[harnessbench.Profile]*par16Host
	// the calls the run under way still makes, and what those it made were charged
	turns   []*hstr14Turn
	charged uint64
	made    int
}

// A step of the scripted work. Each has a result of its own, so every turn is progress.
type hstr14Step struct{}

// The name the scripts call it by.
func (hstr14Step) Name() string { return hstr14StepTool }

// What the model reads of it.
func (hstr14Step) Description() string { return "Does one step of the task." }

// It takes the step's number.
func (hstr14Step) Schema() []byte {
	return []byte(`{"type":"object","properties":{"step":{"type":"integer"}},"required":["step"],"additionalProperties":false}`)
}

// Steps follow each other.
func (hstr14Step) Mode() string { return sidecar.HarnessToolSequential }

// It changes nothing.
func (hstr14Step) Tier() string { return sidecar.HarnessToolTierRead }

// Says which step it did.
func (hstr14Step) Execute(_ context.Context, _ string, arguments []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	asked := struct {
		Step int `json:"step"`
	}{}
	if err := json.Unmarshal(arguments, &asked); err != nil {
		return nil, err
	}
	return &sidecar.HarnessToolResult{Text: fmt.Sprintf("Step %d is done.", asked.Step), Trust: sidecar.HarnessToolTrusted}, nil
}

// The run budgets of the bench's device: its ledger, and a call's worst case as the catalog prices it (§9.7).
type hstr14Budgets struct{ ledger *sidecar.BudgetLedger }

// The device's ledger.
func (self *hstr14Budgets) Ledger() (sidecar.HarnessRunBudgetLedger, error) { return self.ledger, nil }

// The whole window in and the longest answer out.
func (self *hstr14Budgets) WorstCase(entry *sidecar.InferCatalogEntry) (uint64, bool) {
	if entry.Remote == nil {
		return 0, false
	}
	return uint64(entry.ContextWindow*entry.Remote.InputNanoUsdPerMillion+entry.MaxOutput*entry.Remote.OutputNanoUsdPerMillion) / 1_000_000, true
}

// The metered model's route: a catalog of the one model, whose calls the bench answers.
type hstr14Router struct {
	bench   *hstr14Bench
	catalog *sidecar.InferCatalog
}

// The one model.
func (self *hstr14Router) Catalog(ctx context.Context) (*sidecar.InferCatalog, error) {
	return self.catalog, ctx.Err()
}

// Whether the call names it.
func (self *hstr14Router) Check(ctx context.Context, request *sidecar.InferRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := self.catalog.Resolve(request.Model, request.Reasoning)
	return err
}

// Answers a call with the run's next turn and what it is charged.
func (self *hstr14Router) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if err := self.Check(ctx, request); err != nil {
		return nil, err
	}
	turn, err := self.bench.next()
	if err != nil {
		return nil, err
	}
	answer := []*sidecar.InferEvent{{Kind: sidecar.InferEventStart}}
	if turn.text != "" {
		answer = append(answer, &sidecar.InferEvent{Kind: sidecar.InferEventText, Text: turn.text})
	} else {
		call := &sidecar.InferToolCall{Id: fmt.Sprintf("step-%d", turn.step), Name: hstr14StepTool, Arguments: fmt.Sprintf(`{"step":%d}`, turn.step)}
		answer = append(answer, &sidecar.InferEvent{Kind: sidecar.InferEventToolCallStart, ToolCall: &sidecar.InferToolCall{Id: call.Id, Name: call.Name}},
			&sidecar.InferEvent{Kind: sidecar.InferEventToolCallArgs, ToolCall: &sidecar.InferToolCall{Id: call.Id, Arguments: call.Arguments}},
			&sidecar.InferEvent{Kind: sidecar.InferEventToolCallEnd, ToolCall: call})
	}
	answer = append(answer, &sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 900, OutputTokens: 60, ChargeNanoUsd: turn.charge}},
		&sidecar.InferEvent{Kind: sidecar.InferEventEnd})
	events := make(chan *sidecar.InferEvent, len(answer))
	for _, event := range answer {
		events <- event
	}
	close(events)
	return par16Timed(ctx, events, turn.take, func() {}), nil
}

// The run's next call.
func (self *hstr14Bench) next() (*hstr14Turn, error) {
	if len(self.turns) == 0 {
		return nil, errors.New("the bench's run made a call past its last")
	}
	turn := self.turns[0]
	self.turns = self.turns[1:]
	self.charged += turn.charge
	self.made++
	return turn, nil
}

// Opens the bench of one model, which a local one runs on the scripted engine without a price.
func newHstr14Bench(t testing.TB, name string, local bool) *hstr14Bench {
	t.Helper()
	store, err := sidecartest.NewFakeStore().Root().Directory("budget", "budget")
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := sidecar.NewBudgetLedger(&sidecar.BudgetLedgerArgs{Store: store, Settings: sidecar.DefaultBudgetSettings(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	return &hstr14Bench{t: t, name: name, local: local, ledger: ledger, hosts: map[harnessbench.Profile]*par16Host{}}
}

// The name the bench's agents call the model by.
func (self *hstr14Bench) model() string {
	if self.local {
		return "local-" + self.name + "-off"
	}
	return hstr14Provider + "-" + self.name + "-off"
}

// The profile's host, a new one once its vault has taken as many runs as one reads quickly.
func (self *hstr14Bench) open(ctx context.Context, profile harnessbench.Profile) *par16Host {
	t := self.t
	if host := self.hosts[profile]; host != nil && host.trials < due14HostTrials {
		return host
	}
	self.close(profile)
	worker, spare := computetest.ScriptedManifestModel(self.name), computetest.ScriptedManifestModel("spare")
	worker.HarnessStrength = sidecar.HarnessStrengthStrong
	host := newPar16HostWith(t, ctx, par16Strong, profile, &par16Container{}, func(_ *par16Host, args *sidecar.HarnessArgs) {
		args.Tools[hstr14StepTool] = &sidecar.HarnessToolSpec{Name: hstr14StepTool, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal, sidecar.HarnessProfileEnclave},
			New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return hstr14Step{}, nil }}
		if self.local {
			return
		}
		catalog, err := sidecar.NewInferCatalog([]*sidecar.InferCatalogEntry{{Provider: hstr14Provider, Model: self.name, Kind: sidecar.InferCatalogKindDirect,
			Label: sidecar.ComputeLabelNone, Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, DefaultEffort: sidecar.InferEffortOff,
			ContextWindow: 125_000, MaxOutput: 25_000, Tools: true, Modalities: []sidecar.InferModality{sidecar.InferModalityText},
			Remote: &sidecar.InferRemoteModel{ProviderModelId: self.name, InputNanoUsdPerMillion: 4_000_000_000, OutputNanoUsdPerMillion: 20_000_000_000},
		}}, sidecar.DefaultInferSettings())
		if err != nil {
			t.Fatal(err)
		}
		args.Router, args.RunBudgets = &hstr14Router{bench: self, catalog: catalog}, &hstr14Budgets{ledger: self.ledger}
	}, worker, spare)
	host.worker = func(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
		turn, err := self.next()
		if err != nil {
			return nil, err
		}
		scripted := parSays(turn.text)
		if turn.text == "" {
			scripted = parCalls(dueCall(t, fmt.Sprintf("step-%d", turn.step), hstr14StepTool, map[string]int{"step": turn.step}))
		}
		if err := host.model.Script(scripted); err != nil {
			return nil, err
		}
		events, err := open(ctx, request)
		if err != nil {
			return nil, err
		}
		return par16Timed(ctx, events, turn.take, func() {}), nil
	}
	self.hosts[profile] = host
	return host
}

// Ends the profile's host, if it has one.
func (self *hstr14Bench) close(profile harnessbench.Profile) {
	if host := self.hosts[profile]; host != nil {
		host.harness.Close()
		delete(self.hosts, profile)
	}
}

// Ends every host.
func (self *hstr14Bench) end() {
	for _, profile := range []harnessbench.Profile{harnessbench.ProfileLocal, harnessbench.ProfileEnclave} {
		self.close(profile)
	}
}

// The calls of one run.
func (self *hstr14Bench) script(plan hstr14Plan) []*hstr14Turn {
	calls := int((plan.spend + hstr14Dollar - 1) / hstr14Dollar)
	if self.local {
		calls = int((plan.takes + hstr14LocalCall - 1) / hstr14LocalCall)
	}
	turns := []*hstr14Turn{}
	for index := range calls {
		turn := &hstr14Turn{step: index + 1, take: plan.takes / time.Duration(calls)}
		if !self.local {
			turn.charge = hstr14Dollar
			if index == 0 {
				turn.charge = plan.spend - uint64(calls-1)*hstr14Dollar
			}
		}
		if index == calls-1 {
			turn.text = plan.answer
		}
		turns = append(turns, turn)
	}
	return turns
}

// Runs one task to its end, or to the limit it is given: the Harness enforces a budget, the bench a time.
func (self *hstr14Bench) run(ctx context.Context, profile harnessbench.Profile, limit harnessbench.RunLimit, plan hstr14Plan) (*hstr14Run, error) {
	host := self.open(ctx, profile)
	host.trials++
	self.turns, self.charged, self.made = self.script(plan), 0, 0
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("budget-%d", host.trials), Model: self.model(), Tools: []string{hstr14StepTool}, Hedge: sidecar.HarnessHedgeOff}
	if limit.BudgetNanoUsd != 0 {
		// the bench names the run's budget alone: a day's and a month's are for a person's agents
		spec.Budget = &sidecar.HarnessBudget{RunNanoUsd: limit.BudgetNanoUsd}
	}
	agent, err := host.harness.NewAgent(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer agent.Close()
	stop, stuck := make(<-chan time.Time), time.NewTimer(par16TrialLimit)
	defer stuck.Stop()
	if limit.Duration != 0 {
		timer := time.NewTimer(limit.Duration)
		defer timer.Stop()
		stop = timer.C
	}
	start := time.Now()
	if err := agent.Prompt(ctx, "Do the task, step by step.", nil); err != nil {
		return nil, err
	}
	run, said := &hstr14Run{id: agent.Run().Id()}, ""
	for settled := false; !settled; {
		select {
		case event := <-host.events:
			if event.Agent != agent.Id().String() {
				continue
			}
			switch event.Type {
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
					said = message.Text()
				}
			case sidecar.HarnessEventAgentSettled:
				settled = true
				reason, message := "", ""
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				switch {
				case reason == sidecar.HarnessStopEnded && len(self.turns) == 0:
				case limit.BudgetNanoUsd != 0 && reason == sidecar.HarnessStopError && strings.Contains(message, hstr14Refusal):
					run.capped = true
				case limit.Duration != 0 && reason == sidecar.HarnessStopAborted && run.capped:
				default:
					return nil, fmt.Errorf("the run ended %q with %d calls to make: %s", reason, len(self.turns), message)
				}
			}
		case <-stop:
			run.capped, run.elapsed, stop = true, time.Since(start), nil
			agent.Abort()
		case <-stuck.C:
			return nil, fmt.Errorf("the run did not settle, %d calls left", len(self.turns))
		}
	}
	if run.elapsed == 0 {
		run.elapsed = time.Since(start)
	}
	run.calls, run.spent, run.passed = self.made, self.charged, said == hstr14Done && !run.capped
	if limit.BudgetNanoUsd != 0 {
		// the ledger's own count, which a restart of the device keeps
		room := self.ledger.Room(&sidecar.ComputeBudget{Name: sidecar.ComputeBudgetNameRun, SubjectId: run.id, Period: sidecar.ComputeBudgetPeriodRun,
			CapNanoUsd: limit.BudgetNanoUsd, DeviceCounts: true})
		if run.spent != limit.BudgetNanoUsd-room {
			return nil, fmt.Errorf("the device counts %d of the %d nano-USD the run was charged", limit.BudgetNanoUsd-room, run.spent)
		}
	}
	if run.record, err = self.recorded(ctx, host, run); err != nil {
		return nil, err
	}
	return run, nil
}

// The run's calls as its own signed record has them. Each follows from the one before it, and the last is what is kept.
func (self *hstr14Bench) recorded(ctx context.Context, host *par16Host, run *hstr14Run) (*harnessbench.RecordedRun, error) {
	observed, err := host.read(ctx, run.id)
	if err != nil {
		return nil, err
	}
	if observed.Incomplete || len(observed.Gaps) != 0 {
		return nil, fmt.Errorf("the run's record is incomplete: %v", observed.Gaps)
	}
	recorded := &harnessbench.RecordedRun{ElapsedMs: run.elapsed.Milliseconds(), Passed: run.passed}
	entries, _ := host.reader.Reader().EntriesOfKinds(host.vaultId, 0, sidecar.RecordKindModelCall)
	for _, entry := range entries {
		if !slices.Equal(entry.Header.Header.GetRunId(), run.id.Bytes()) {
			continue
		}
		body := &protocol.ModelCallBody{}
		if err := proto.Unmarshal(entry.BodyBytes(), body); err != nil {
			return nil, err
		}
		call := harnessbench.RecordedCall{Id: entry.EntryId.String(), Usage: sidecar.PickerUsage{ActiveMs: int64(body.GetDurationMillis()),
			Tokens: sidecar.PickerClasses{Fresh: int64(body.GetInputTokens()), Output: int64(body.GetOutputTokens())}}}
		if previous := len(recorded.Calls) - 1; previous >= 0 {
			call.Depends = []string{recorded.Calls[previous].Id}
		}
		recorded.Calls = append(recorded.Calls, call)
	}
	if !run.capped && len(recorded.Calls) != run.calls {
		return nil, fmt.Errorf("the record has %d of the run's %d calls", len(recorded.Calls), run.calls)
	}
	if run.passed {
		recorded.Kept = []string{recorded.Calls[len(recorded.Calls)-1].Id}
	}
	return recorded, nil
}

// One size of the bench's tasks: the budget of a metered model's runs and the time of a local one's.
type hstr14Size struct {
	name  string
	tier  uint64
	limit time.Duration
}

// The sizes as the design gives them, small first.
var hstr14Sizes = []hstr14Size{{name: "S", tier: hstr14Dollar, limit: 10 * time.Minute}, {name: "M", tier: 3 * hstr14Dollar, limit: 30 * time.Minute},
	{name: "L", tier: 6 * hstr14Dollar, limit: time.Hour}}

// How many runs of one size a bench made, how many passed, and the limits they were given.
type hstr14Counts struct {
	runs, passed, capped int
	limit                harnessbench.RunLimit
}

// Calibrates one model over the milestone's tasks, each a run of the Harness. plan says how the index-th run of a size goes.
func (self *hstr14Bench) calibrate(ctx context.Context, plan func(size string, index int) hstr14Plan) (*harnessbench.ModelCalibration, map[string]*hstr14Counts) {
	t := self.t
	t.Helper()
	pins := userModel10Pins(self.name, "fp8")
	pins.Model = self.model()
	if self.local {
		pins.Billing = harnessbench.BillingLocal
	}
	stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: pins.Milestone, Billing: pins.Billing, EnclaveProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]*hstr14Counts{}
	calibrated, err := harnessbench.CalibrateModel(ctx, pins, harnessbench.StrengthStrong, []string{"off"},
		func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
			none := harnessbench.CalibrationObservation{}
			at := slices.IndexFunc(stage.Tasks, func(task harnessbench.StagedTask) bool { return task.TaskId == request.TaskId })
			if at < 0 || !request.BudgetCalibration {
				return none, fmt.Errorf("the calibration round asks for %s, calibrating %t", request.TaskId, request.BudgetCalibration)
			}
			task := stage.Tasks[at]
			size := slices.IndexFunc(hstr14Sizes, func(size hstr14Size) bool {
				return task.Limit == harnessbench.RunLimit{BudgetNanoUsd: size.tier} || task.Limit == harnessbench.RunLimit{Duration: size.limit}
			})
			if size < 0 {
				return none, fmt.Errorf("%s is staged with the limit %+v", task.TaskId, task.Limit)
			}
			name := hstr14Sizes[size].name
			count := counts[name]
			if count == nil {
				count = &hstr14Counts{limit: request.Limit}
				counts[name] = count
			}
			if request.Limit != count.limit {
				t.Errorf("%s of size %s is given %+v, others %+v", task.TaskId, name, request.Limit, count.limit)
			}
			run, err := self.run(ctx, task.Profile, request.Limit, plan(name, count.runs))
			if err != nil {
				return none, fmt.Errorf("%s: %w", task.TaskId, err)
			}
			count.runs++
			observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: run.spent, Capped: run.capped}
			verdict := harnessbench.CheckerFail
			if run.passed {
				verdict = harnessbench.CheckerPass
				observation.UsefulNanoUsd, observation.UsefulTime = run.spent, run.elapsed
				count.passed++
			}
			if run.capped {
				count.capped++
			}
			if self.local {
				// a run that charges nothing is compared by its tokens at one price, here the same for each call
				observation.SpentNanoUsd = uint64(run.calls)
				if run.passed {
					observation.UsefulNanoUsd = observation.SpentNanoUsd
				}
			}
			observation.Run = harnessbench.TaskRun{TaskId: task.TaskId, RunId: harnessbench.RunId(run.id), Profile: task.Profile, BashEnabled: task.BashEnabled, Checker: verdict,
				Record: harnessbench.RecordClean, AppliedLimit: request.Limit, ChargeNanoUsd: &run.spent, Turns: &run.calls, Elapsed: &run.elapsed}
			return observation, nil
		})
	if err != nil {
		t.Fatalf("calibrate %s: %v", self.name, err)
	}
	total := 0
	for _, count := range counts {
		total += count.runs
	}
	if len(counts) != len(hstr14Sizes) || total != len(stage.Tasks) {
		t.Errorf("the calibration of %s ran %d of %d tasks in %d sizes", self.name, total, len(stage.Tasks), len(counts))
	}
	return calibrated, counts
}

// HSTR-14. A model's first measurement sizes its budgets, no budget falls below its size's tier, and a run that reaches
// its budget is counted apart from one that is merely wrong.
func TestE2eUserHstr14(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "HSTR-14", 1, "default")
	closing := openParClose(t, "HSTR-14", "the case reads what each of Sam's budgets has left, and the close holds the compute accounts to their own lots and charges",
		"its one run is the Harness's ordinary one, whose signed record HSTR-16 reads back")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runHstr14Metered(t, ctx)
		runHstr14Local(t, ctx)
	})
	if !t.Failed() {
		runHstr14Person(t, qualification, closing)
	}
}

// 1 to 3 and the first hold. The frontier model's large tasks need more than their tier, the open model's don't.
func runHstr14Metered(t *testing.T, ctx context.Context) {
	small := map[string]uint64{"S": 6 * hstr14Dollar / 10, "M": 5 * hstr14Dollar / 2}
	frontier := newHstr14Bench(t, "frontier", false)
	defer frontier.end()
	// nine dollars to fourteen where a large task passes; one large run is wrong, and one never stops by itself
	large := func(index int) hstr14Plan {
		plan := hstr14Plan{spend: uint64(9+index%6) * hstr14Dollar, answer: hstr14Done}
		switch index {
		case 7:
			plan.answer = hstr14Wrong
		case 8:
			plan.spend = hstr14Endless
		}
		plan.takes = time.Duration(plan.spend/hstr14Dollar) * hstr14CallTime
		return plan
	}
	sized, counts := frontier.calibrate(ctx, func(size string, index int) hstr14Plan {
		if size == "L" {
			return large(index)
		}
		return hstr14Plan{spend: small[size], takes: hstr14CallTime, answer: hstr14Done}
	})
	open := newHstr14Bench(t, "open", false)
	defer open.end()
	cheap := map[string]uint64{"S": 2 * hstr14Dollar / 10, "M": 8 * hstr14Dollar / 10, "L": 19 * hstr14Dollar / 10}
	opened, openCounts := open.calibrate(ctx, func(size string, _ int) hstr14Plan {
		return hstr14Plan{spend: cheap[size], takes: hstr14CallTime, answer: hstr14Done}
	})

	// 1. Every task ran at five times its tier; the large budget of the one model that needs it became $14.
	for index, size := range hstr14Sizes {
		if limit := (harnessbench.RunLimit{BudgetNanoUsd: 5 * size.tier}); counts[size.name].limit != limit || openCounts[size.name].limit != limit {
			t.Errorf("the calibration round runs size %s at %+v and %+v, want %+v", size.name, counts[size.name].limit, openCounts[size.name].limit, limit)
		}
		for name, row := range map[string]struct {
			calibrated *harnessbench.ModelCalibration
			passed     int
			spent      uint64
			budget     uint64
		}{
			"frontier": {calibrated: sized, passed: counts[size.name].passed,
				spent:  map[string]uint64{"S": small["S"], "M": small["M"], "L": 14 * hstr14Dollar}[size.name],
				budget: map[string]uint64{"S": hstr14Dollar, "M": 3 * hstr14Dollar, "L": 14 * hstr14Dollar}[size.name]},
			"open": {calibrated: opened, passed: openCounts[size.name].passed, spent: cheap[size.name], budget: size.tier},
		} {
			want := harnessbench.SizeBudget{Size: size.name, SetBy: harnessbench.BudgetSourceTier, BudgetNanoUsd: row.budget, TierNanoUsd: size.tier,
				PassingRuns: row.passed, PassingSpendNanoUsd: row.spent, PassingSpendPercent: 99}
			if size.tier < row.budget {
				want.SetBy = harnessbench.BudgetSourceCalibrated
			}
			if len(row.calibrated.Sizes) != len(hstr14Sizes) || row.calibrated.Sizes[index] != want || row.passed == 0 {
				t.Errorf("the %s model's report has the budgets %+v, want %+v", name, row.calibrated.Sizes, want)
			}
			if row.budget < size.tier {
				t.Errorf("the %s model's size %s runs on less than its tier", name, size.name)
			}
			if budget := row.calibrated.TagBudgets()[size.name]; budget != int64(row.budget) {
				t.Errorf("the %s model's tag cells take %d for size %s, want %d", name, budget, size.name, row.budget)
			}
		}
	}
	// the calibration round's own capped run is apart from the one that was wrong
	if round := sized.Budgets; round.Capped != 1 || round.Runs-round.Passed != 2 || counts["L"].capped != 1 {
		t.Errorf("the frontier model's round lists %d runs, %d passed and %d capped", round.Runs, round.Passed, round.Capped)
	}
	if round := opened.Budgets; round.Capped != 0 || round.Passed != round.Runs {
		t.Errorf("the open model's round lists %d runs, %d passed and %d capped", round.Runs, round.Passed, round.Capped)
	}
	if t.Failed() {
		return
	}

	// 2 and 3. The frontier model's tag cells run within its budgets: large tasks to $14, small ones at their tier.
	bench := newHstr14Tags(t, "hstr-14")
	bench.measure(ctx, frontier, sized, sidecar.PickerHardBug, func(index int) hstr14Plan {
		plan := hstr14Plan{spend: uint64(9+index%6) * hstr14Dollar, answer: hstr14Done}
		switch index {
		case 7:
			plan.answer = hstr14Wrong
		case 8:
			plan.spend = hstr14Endless
		}
		plan.takes = time.Duration(plan.spend/hstr14Dollar) * hstr14CallTime
		return plan
	}, 14*hstr14Dollar, 2, 1)
	bench.measure(ctx, frontier, sized, sidecar.PickerQuickFix, func(int) hstr14Plan {
		return hstr14Plan{spend: small["S"], takes: hstr14CallTime, answer: hstr14Done}
	}, hstr14Dollar, 0, 0)
	bench.measure(ctx, open, opened, sidecar.PickerHardBug, func(index int) hstr14Plan {
		plan := hstr14Plan{spend: cheap["L"], takes: hstr14CallTime, answer: hstr14Done}
		if index == 3 {
			// at the tier the same endless run is stopped much earlier
			plan.spend, plan.takes = hstr14Endless, 40*hstr14CallTime
		}
		return plan
	}, 6*hstr14Dollar, 1, 1)
}

// The tag bench's held-out tasks and its results.
type hstr14Tags struct {
	t        testing.TB
	fixtures []harnessbench.TagFixture
	tags     *harnessbench.TagBench
}

// Publishes the tasks' digests as the bench release name, before a run.
func newHstr14Tags(t testing.TB, name string) *hstr14Tags {
	t.Helper()
	fixtures, held := userPickTagFixtures(t), sidecar.DefaultPickerSettings().HoldoutCount
	published, err := harnessbench.TagCommitments(fixtures[:held], fixtures[held:])
	if err != nil {
		t.Fatal(err)
	}
	tags, err := harnessbench.NewTagBench(name, published)
	if err != nil {
		t.Fatal(err)
	}
	return &hstr14Tags{t: t, fixtures: fixtures, tags: tags}
}

// Measures one type on a model at its calibrated budgets, and holds each run in the results to budget: failed of them
// did not pass, of which capped reached it.
func (self *hstr14Tags) measure(ctx context.Context, model *hstr14Bench, calibrated *harnessbench.ModelCalibration, task sidecar.PickerTask,
	plan func(index int) hstr14Plan, budget uint64, failed, capped int) {
	t := self.t
	t.Helper()
	runs, spent := []*hstr14Run{}, self.tags.SpentNanoUsd
	cell := sidecar.PickerMeasurement{Task: task, Combination: model.name, Bench: self.tags.Results.Bench, Date: hstr14Day,
		Worker: sidecar.PickerSetup{Provider: hstr14Provider, Serving: "fixture", Quantization: "fp8", Effort: calibrated.Effort, Strength: string(calibrated.Strength)}}
	err := self.tags.Measure(ctx, cell, self.fixtures, calibrated.TagBudgets(),
		func(ctx context.Context, _ harnessbench.TagFixture, _ sidecar.PickerMeasurement, _ int64, limit int64) (harnessbench.TagTrial, error) {
			run, err := model.run(ctx, harnessbench.ProfileLocal, harnessbench.RunLimit{BudgetNanoUsd: uint64(limit)}, plan(len(runs)))
			if err != nil {
				return harnessbench.TagTrial{}, err
			}
			runs = append(runs, run)
			verdict := harnessbench.CheckerFail
			if run.passed {
				verdict = harnessbench.CheckerPass
			}
			return harnessbench.TagTrial{Id: harnessbench.RunId(run.id), CallRecord: *run.record, Checker: verdict, Record: harnessbench.RecordClean,
				Capped: run.capped, ChargeNanoUsd: int64(run.spent)}, nil
		})
	if err != nil {
		t.Fatalf("measure %s on %s: %v", model.name, task, err)
	}
	index := slices.IndexFunc(self.tags.Results.Cells, func(cell sidecar.PickerMeasurement) bool { return cell.Task == task && cell.Combination == model.name })
	if index < 0 {
		t.Fatalf("the results have no %s on %s", model.name, task)
	}
	trials, wrong, stopped := self.tags.Results.Cells[index].Trials, 0, 0
	for number, trial := range trials {
		run := runs[number]
		spent += int64(run.spent)
		if trial.BudgetNanoUsd != int64(budget) || budget < run.spent {
			t.Errorf("run %d of %s on %s spent %d of the budget %d, want %d", number+1, model.name, task, run.spent, trial.BudgetNanoUsd, budget)
		}
		if !trial.Counts.Passed {
			wrong++
		}
		if trial.Capped {
			stopped++
			// it was stopped where it had spent the budget whole, and earns nothing
			if run.spent != budget || trial.Counts.Passed || trial.Counts.Useful != (sidecar.PickerUseful{}) {
				t.Errorf("the capped run of %s on %s spent %d of %d and counts %+v", model.name, task, run.spent, budget, trial.Counts)
			}
		}
	}
	if len(trials) != userPickBenchRuns || wrong != failed || stopped != capped {
		t.Errorf("the results list %d runs of %s on %s, %d failed and %d of them capped, want %d and %d", len(trials), model.name, task, wrong, stopped, failed, capped)
	}
	if self.tags.SpentNanoUsd != spent {
		t.Errorf("the bench counts %d nano-USD spent of %d", self.tags.SpentNanoUsd, spent)
	}
}

// Also: a local model's runs are stopped by their size's time, in the calibration round and after it.
func runHstr14Local(t *testing.T, ctx context.Context) {
	bench := newHstr14Bench(t, "device", true)
	defer bench.end()
	times := map[string]time.Duration{}
	for _, size := range hstr14Sizes {
		times[size.name] = size.limit
	}
	calibrated, counts := bench.calibrate(ctx, func(size string, index int) hstr14Plan {
		plan := hstr14Plan{takes: times[size] / 2, answer: hstr14Done}
		if index == 1 {
			// one run of each size is still at work when its time is up
			plan.takes = 2 * times[size]
		}
		return plan
	})
	for index, size := range hstr14Sizes {
		count := counts[size.name]
		if count.limit != (harnessbench.RunLimit{Duration: size.limit}) || count.capped != 1 || count.passed != count.runs-1 {
			t.Errorf("the local model's size %s ran at %+v: %d runs, %d passed, %d stopped", size.name, count.limit, count.runs, count.passed, count.capped)
		}
		want := harnessbench.SizeBudget{Size: size.name, SetBy: harnessbench.BudgetSourceTime, PassingRuns: count.passed, Duration: size.limit}
		if len(calibrated.Sizes) != len(hstr14Sizes) || calibrated.Sizes[index] != want {
			t.Errorf("the local model's report has the limits %+v, want %+v", calibrated.Sizes, want)
		}
	}
	if calibrated.Budgets.Capped != len(hstr14Sizes) || len(calibrated.TagBudgets()) != 0 {
		t.Errorf("the local model's round lists %d capped runs, and its tag cells take %v", calibrated.Budgets.Capped, calibrated.TagBudgets())
	}
}

// Holds: what the bench allows a run says nothing of what a person's agent may spend. Sam's agent on the measured model
// keeps the broker's $5 a day and $50 a month.
func runHstr14Person(t *testing.T, qualification *userPlanQualification, closing *caseClose) {
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		changes := map[string]func(model *sidecar.ComputePolicyDirectModel){}
		for _, name := range []string{userModel10Strong, userModel10Near, userModel10Weak} {
			changes[name] = func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthStrong, true, hstr14Day
			}
		}
		world.publishUserModel10(t, ctx, changes)
		if broker := world.computeLedgerWorld.settings; broker.DefaultAgentDayNanoUsd != int64(5*hstr14Dollar) || broker.DefaultAgentMonthNanoUsd != int64(50*hstr14Dollar) {
			t.Errorf("the broker allows an agent %d a day and %d a month", broker.DefaultAgentDayNanoUsd, broker.DefaultAgentMonthNanoUsd)
		}
		plans := newUserPlanWorld(t, ctx, world)
		laptop := plans.enrollAlone(t, ctx, "sam-budgets", 1, nil).devices[0]
		world.paidLot(ctx, laptop.Sidecar().Identity().NetworkId, directFixtureFunding)
		terminal, app := laptop.terminal(t, ctx, executable), laptop.app(t, ctx)
		canonical := "engy-" + userModel10Weak + "-off"
		if shown := terminal.planRun(t, ctx, "models", "show", canonical); !strings.Contains(shown, "harness: strong (measured "+hstr14Day+")") {
			t.Errorf("ur models show %s:\n%s", canonical, shown)
		}
		acknowledgeUserModel9(t, ctx, terminal)
		world.provider.Script(directFixtureTurn())
		const name = "budget-chat"
		hearCaseApp(t, app)
		prompt := "Count the jars. " + closing.currentCapture().CanaryText("HSTR-14 private prompt")
		chat := newUserPlanChat(t, ctx, app, laptop, name, canonical)
		lines, stop := watchUserBotFileEvents(ctx, chat.view)
		defer stop()
		if err := chat.exchange(ctx, prompt, directFixtureAnswer); err != nil {
			t.Fatal(err)
		}
		// the same events again, for what the laptop's app showed of the run
		watched, seen := &userPlanChat{name: name, id: chat.id, events: lines}, []*sidecar.HarnessEvent{}
		for settled := false; !settled; {
			event, err := watched.next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			seen, settled = append(seen, event), event.Type == sidecar.HarnessEventAgentSettled
		}
		closing.parRunShown(t, "laptop", "the agent's run", seen, prompt, directFixtureAnswer)
		qualification.at(t, ctx, plans, 0, laptop)

		raw, rows := terminal.planRun(t, ctx, "compute", "budget", "--json"), []*sidecar.ComputeBudgetRow{}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			t.Fatalf("ur compute budget --json: %v\n%s", err, raw)
		}
		caps, agentId := map[string]int64{}, sidecar.Id{}
		for _, row := range rows {
			if row.Subject == sidecar.ComputeBudgetNameAgent && row.Name == name {
				caps[row.Period], agentId = row.CapNanoUsd, row.SubjectId
				if row.LeftNanoUsd == nil {
					t.Errorf("Sam's agent's budget for a %s does not say what is left", row.Period)
				} else if *row.LeftNanoUsd >= row.CapNanoUsd || *row.LeftNanoUsd < row.CapNanoUsd-int64(hstr14Dollar) {
					t.Errorf("Sam's agent has %d of its %s's %d left", *row.LeftNanoUsd, row.Period, row.CapNanoUsd)
				}
			}
		}
		if len(caps) != 2 || caps["day"] != int64(5*hstr14Dollar) || caps["month"] != int64(50*hstr14Dollar) {
			t.Fatalf("Sam's agent has the budgets %v:\n%s", caps, raw)
		}
		shown := terminal.planRun(t, ctx, "compute", "budget")
		for _, line := range []string{"$5.00 a day", "$50.00 a month"} {
			if !slices.ContainsFunc(strings.Split(shown, "\n"), func(row string) bool {
				return strings.HasPrefix(row, fmt.Sprintf("agent %s", agentId)) && strings.Contains(row, ": "+line+", ")
			}) {
				t.Errorf("ur compute budget does not show Sam's agent at %s:\n%s", line, shown)
			}
		}
		closing.Screens().Showed("laptop", "ur compute budget", shown)
		closing.Screens().Says("laptop", "ur compute budget", "$5.00 a day", "$50.00 a month")
		closing.finish(ctx, t)
		if !t.Failed() {
			qualification.complete()
		}
	})
}
