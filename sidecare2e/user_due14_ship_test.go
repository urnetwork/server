//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-14's other end: the settings the held-out tasks admitted reach Dana's
// laptop in the signed policy, and her next run works by them (§35.10, §35.21).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	due14Before = "2026-11-20"
	due14First  = "2026-12-20"
	due14Fresh  = "fresh"
)

// The pins of one model under a release of the bench.
func due14Pins(name, version, release string) harnessbench.Provenance {
	return harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: userTeeProvider}, HarnessVersion: "synthetic-" + release, Model: name, ModelVersion: version,
		FixtureVersion: "due14-" + release, Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}
}

// Dana's laptop on the signed policy.
type due14Dana struct {
	*parDesk
	world  *directComputeWorld
	caller *directComputeCaller
	model  *computetest.ScriptedModel
	record *sidecar.SidecarRecord
	canary string
	runs   int
	// takes what her laptop showed (README.md)
	closing *caseClose
}

// Signs previous with the bench's rows and has the laptop fetch it.
func (self *due14Dana) release(ctx context.Context, t testing.TB, previous *computetest.FakeSignedPolicy, changes ...*sidecar.ComputePolicyModelChange) *computetest.FakeSignedPolicy {
	t.Helper()
	built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: self.world.clock}).Build(&sidecar.ComputePolicyBuildArgs{Previous: previous.Policy,
		Changes: &sidecar.ComputePolicyChangeSet{Models: changes}})
	if err != nil {
		t.Fatalf("build the bench's policy: %v", err)
	}
	signed, err := self.world.fakePolicy.Sign(built.Policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := self.world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.world.policy = signed
	self.world.tickets.Publish(signed)
	self.world.tickets.Sit(batch)
	if err := self.caller.policyDevice.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	return signed
}

// The catalog in the app and in the terminal shows a model's settings beside its strength.
func (self *due14Dana) catalog(ctx context.Context, t testing.TB, measuredOn string, changes ...*sidecar.ComputePolicyModelChange) {
	t.Helper()
	encoded, err := self.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(encoded), listing); err != nil {
		t.Fatal(err)
	}
	entries := map[string]*sidecar.InferModelsEntry{}
	for _, entry := range listing.Entries {
		entries[entry.Alias] = entry
	}
	for _, change := range changes {
		entry := entries["chutes-"+change.Model]
		if entry == nil || !entry.Signed || !entry.Measured || entry.HarnessStrength != sidecar.HarnessStrengthStrong || entry.HarnessSettings == nil || *entry.HarnessSettings != *change.HarnessSettings {
			t.Fatalf("the app's catalog shows %s as %+v", change.Model, entry)
		}
		output, err := self.cli.command(ctx, self.cli.executable, "models", "show", "chutes-"+change.Model).CombinedOutput()
		if err != nil {
			t.Fatalf("ur models show %s: %v: %s", change.Model, err, output)
		}
		lines := []string{"harness: strong (measured " + measuredOn + ")", "settings measured " + measuredOn + ":"}
		if turns := change.HarnessSettings.DeadlineDriftTurns; turns != 0 {
			lines = append(lines, fmt.Sprintf("turns before it hears that it is late: %d", turns))
		}
		if percent := change.HarnessSettings.DeadlineEstimatePercent; percent != 0 {
			lines = append(lines, fmt.Sprintf("correct its time estimates to: %d%%", percent))
		}
		due26Showed(self.closing, due26Laptop, "ur models show "+change.Model, string(output), lines...)
		for _, line := range lines {
			if !strings.Contains(string(output), line) {
				t.Errorf("ur models show lacks %q for %s:\n%s", line, change.Model, output)
			}
		}
	}
	if fresh := entries["chutes-"+due14Fresh]; fresh == nil || fresh.Measured || fresh.HarnessSettings != nil {
		t.Fatalf("the catalog shows measurements of a model the bench has not seen: %+v", fresh)
	}
}

// The paid world, with Dana's runs on the clock it steps. Everything else of her laptop keeps real time, as api does.
func runDue14Laptop(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		clock := &directFixtureClock{}
		run(ctx, newExtendedDirectComputeWorld(t, ctx, ledger, clock, &directComputeExtension{device: func(settings *sidecar.SidecarSettings) {
			if settings.Harness == nil {
				settings.Harness = sidecar.DefaultHarnessSettings()
			}
			settings.Harness.SetClockForTest(clock)
			// a laptop that is awake renews its claim on a run every half minute, which twenty steps of a quarter hour leave no time for
			settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.Harness.SessionClaimRenewAfter = 16 * time.Hour
		}}))
	})
}

// What a run is held to.
type due14Want struct {
	// the minutes shown for a step the model says takes 10
	minutes int
	// the turns away from the first pass that bring the reminder. Zero where none does
	drift int
}

// One run of Dana's, an hour long, in which the model polishes three other
// files before it writes the report.
func (self *due14Dana) works(ctx context.Context, t testing.TB, name string, want due14Want) {
	t.Helper()
	self.runs++
	model := "chutes-" + name + "-off"
	agent, workspace := self.agent(t, map[string]any{"name": fmt.Sprintf("dana-%s-%d", name, self.runs), "model": model, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan}})
	turns := []*dueTurn{}
	script := func(text string, calls ...*computetest.ScriptedToolCall) *dueTurn {
		turn := &dueTurn{stall: computetest.NewScriptedStall(0)}
		turn.scripted = &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, ToolCalls: calls, Stall: turn.stall, Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}
		if text != "" {
			turn.scripted.Text = []string{text}
		}
		if err := self.model.Script(turn.scripted); err != nil {
			t.Fatal(err)
		}
		turns = append(turns, turn)
		return turn
	}
	before := len(self.model.Calls())
	heard := func(index int) string {
		parDeskAwait(t, ctx, fmt.Sprintf("request %d of %s", index+1, agent.Name()), turns[index].stall.Reached())
		request := self.model.Calls()[before+index].Request
		text := ""
		for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role != sidecar.InferRoleAssistant; i-- {
			text = request.Messages[i].Text() + "\n" + text
		}
		return text
	}
	plan := duePlan{Goal: "Write the report", Ask: "Write the report.", Done: "The report is written.", FirstPass: []string{"report"}, Deadline: "in an hour", Estimate: 10,
		Steps: []dueStep{{Id: "report", Title: "Write the report", State: "todo", Pass: 1, Estimate: 10, Makes: []string{"report.md"}}}}
	script("", dueCall(t, "plan", sidecar.AgentToolWorkPlan, plan))
	const polished = 3
	for i := range polished {
		script("", dueWrite(t, fmt.Sprintf("polish-%d", i), fmt.Sprintf("polish-%d.md", i), "Polished.\n"))
	}
	script("", dueWrite(t, "report", "report.md", "# The report\n"+self.canary+"\n"), dueCall(t, "written", sidecar.AgentToolWorkPlan, plan.with(map[string]string{"report": "done"})))
	const delivered = "The report is written."
	dueGrade(t, self.model, model, delivered, self.canary)
	script(delivered)
	if err := self.view.Prompt(agent.Id().String(), "Write the report in 60 minutes. "+self.canary); err != nil {
		t.Fatal(err)
	}
	heard(0)
	turns[0].stall.Release()
	heard(1)
	clock, err := self.harness.Deadline(agent.Id(), agent.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	if clock.RemainingMinutes != want.minutes || clock.Due.Sub(clock.Requested) != time.Hour || clock.Due.Sub(clock.WrapAt) != 6*time.Minute {
		t.Fatalf("%s's run counts %d minutes for its 10, want %d, and wraps up at %s, due %s", name, clock.RemainingMinutes, want.minutes, clock.WrapAt, clock.Due)
	}
	shown := dueTyped(ctx, t, self.cli, "harness", "deadline", agent.Name())
	if !strings.Contains(shown, fmt.Sprintf("about %d min", want.minutes)) {
		t.Fatalf("the terminal doesn't show about %d min:\n%s", want.minutes, shown)
	}
	due26Showed(self.closing, due26Laptop, "ur harness deadline of "+agent.Name(), shown, fmt.Sprintf("about %d min", want.minutes))
	for i := range polished {
		turns[1+i].stall.Release()
		if reminded := strings.Contains(heard(2+i), due14DriftWords); reminded != (i+1 == want.drift) {
			t.Fatalf("after %d turns away %s is reminded: %t, want it after %d", i+1, name, reminded, want.drift)
		}
	}
	turns[4].stall.Release()
	heard(5)
	turns[5].stall.Release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	// the signed record keeps the deadline and the first pass's time, and so whether it ran over
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatal(err)
	}
	kept := dueRecordedDeadlines(ctx, t, self.record, agent.Run().Id())
	if len(kept) == 0 {
		t.Fatalf("the record keeps no deadline of %s's run", name)
	}
	if last := kept[len(kept)-1]; !last.Due.Equal(clock.Due) || last.FirstReady.IsZero() || !last.FirstReady.Before(last.Due) || !last.GraceEnd.IsZero() {
		t.Fatalf("the record keeps %+v", last)
	}
	self.close(t, agent, workspace)
}

// Twenty short steps of Dana's own, each nearly half again its estimate: a step also takes what it took to run.
func (self *due14Dana) measures(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	model := "chutes-" + name + "-off"
	agent, workspace := self.agent(t, map[string]any{"name": "dana-steps", "model": model, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan}})
	history := sidecar.DefaultHarnessSettings().Deadline.HistoryCount
	for i := range history {
		id := fmt.Sprintf("step-%d", i)
		plan := duePlan{Goal: "Write " + id, Ask: "Write " + id + ".", Done: id + " is written.", FirstPass: []string{id}, Deadline: "in an hour", Estimate: 10,
			Steps: []dueStep{{Id: id, Title: "Write " + id, State: "doing", Pass: 1, Estimate: 10, Makes: []string{id + ".md"}}}}
		stall := computetest.NewScriptedStall(0)
		for _, turn := range []*computetest.ScriptedTurn{
			{ToolCalls: []*computetest.ScriptedToolCall{dueCall(t, "plan-"+id, sidecar.AgentToolWorkPlan, plan)}},
			{Stall: stall, ToolCalls: []*computetest.ScriptedToolCall{dueWrite(t, "write-"+id, id+".md", "Written.\n"), dueCall(t, "done-"+id, sidecar.AgentToolWorkPlan, plan.with(map[string]string{id: "done"}))}},
			{Text: []string{"It is written."}},
		} {
			turn.Match = &computetest.ScriptedMatch{Model: model}
			if err := self.model.Script(turn); err != nil {
				t.Fatal(err)
			}
		}
		if err := self.view.Prompt(agent.Id().String(), "Write "+id+" in 60 minutes."); err != nil {
			t.Fatal(err)
		}
		parDeskAwait(t, ctx, "the start of "+id, stall.Reached())
		self.world.clock.Advance(14*time.Minute + 30*time.Second)
		stall.Release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	self.close(t, agent, workspace)
}

// DUE-14. The bench times two models against deadlines, gives the drifting one
// a closer watch and a correction, and Dana's next run takes both.
func TestE2eUserDue14(t *testing.T) {
	stock := readParDeskStock(t, "DUE-14")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := openParClose(t, "DUE-14", "the case is about which deadline settings a policy sets, and the close holds the compute accounts to their own lots and charges",
		"each run's signed record is read back as it ends (due14Dana.works)")
	executable := parDeskExecutable(t)
	// each model's bench has a clock of its own, so the two run side by side
	version := sidecar.NewId().String()
	var steady, drifting *harnessbench.DeadlineReport
	var benches sync.WaitGroup
	benches.Go(func() {
		steady = measureDue14(t, due14Steady, due14Pins(string(due14Steady), sidecar.NewId().String(), due14First))
		checkDue14Report(t, due14Steady, steady)
	})
	benches.Go(func() {
		drifting = measureDue14(t, due14Drifting, due14Pins(string(due14Drifting), version, due14First))
		checkDue14Report(t, due14Drifting, drifting)
	})
	benches.Wait()
	if t.Failed() {
		t.FailNow()
	}

	runDue14Laptop(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		installBotHiringTee(t, ctx, world)
		signed := parSignTeePolicy(t, world, 1, func(*sidecar.ComputePolicyModel) []*sidecar.ComputePolicyModel {
			return []*sidecar.ComputePolicyModel{
				{Model: due14Fresh, Family: "synthetic-fresh", ProviderModelId: sidecar.NewId().String()},
				{Model: string(due14Steady), Family: "synthetic-steady", ProviderModelId: steady.Provenance.ModelVersion},
				{Model: string(due14Drifting), Family: "synthetic-drifting", ProviderModelId: version},
			}
		})
		parPublishTeeModels(t, ctx, world, map[string]int64{due14Fresh: 1_000_000_000, string(due14Steady): 1_000_000_000, string(due14Drifting): 1_000_000_000})
		model, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		caller := parPaidLaptop(t, ctx, world, "dana-deadlines", &parTeeModels{clock: world.clock, model: model})
		privacy := world.T3().Net().Capture()
		dana := &due14Dana{parDesk: newParDesk(t, ctx, executable, caller.device.Sidecar()), world: world, caller: caller, model: model,
			record: userProgramWriter(ctx, t, caller.device), canary: privacy.CanaryText("DUE-14 private report"), closing: closing}
		heard := &dueEvents{changed: make(chan struct{})}
		subscription := dana.view.AddListener(heard)
		defer subscription.Close()
		checkpoint := func(index uint64) {
			if stock.cutsAt(index, 2) {
				// the broker restarts between two runs: the settings are the policy's, which the laptop holds
				if err := world.Restart(worldBlockComputeLedger); err != nil {
					t.Fatal(err)
				}
				world.awaitBroker(ctx)
				world.awaitCaller(ctx, caller.device)
				stock.faults++
			}
		}

		// the bench's last release found less wrong with the drifting model, and her runs went by that
		before := &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: string(due14Drifting), Family: "synthetic-drifting", ProviderModelId: version,
			GpuCount: userTeeModelGpuCount, HarnessStrength: sidecar.HarnessStrengthStrong, Measured: true, MeasuredOn: due14Before,
			HarnessSettings: &sidecar.HarnessModelSettings{MeasuredOn: due14Before, DeadlineDriftTurns: 4, DeadlineEstimatePercent: 130}}
		released := dana.release(ctx, t, signed, before)
		dana.catalog(ctx, t, due14Before, before)
		dana.works(ctx, t, string(due14Drifting), due14Want{minutes: 13})
		steadyRow, driftingRow := due14Change(t, due14Steady, due14First, steady), due14Change(t, due14Drifting, due14First, drifting)
		if row := driftingRow.HarnessSettings; row.DeadlineDriftTurns != 2 || row.DeadlineEstimatePercent != 200 || row.DeadlineClock != "" || row.DeadlineWrapPercent != 0 {
			t.Fatalf("the drifting model's row is %+v", row)
		}
		if row := steadyRow.HarnessSettings; row.DeadlineDriftTurns != 0 || row.DeadlineEstimatePercent != 0 || row.DeadlineClock != "" || row.DeadlineWrapPercent != 0 {
			t.Fatalf("the steady model's row is %+v", row)
		}
		// the new release: the next run uses it, and a model never measured keeps the device's own settings
		dana.release(ctx, t, released, steadyRow, driftingRow)
		dana.catalog(ctx, t, due14First, steadyRow, driftingRow)
		dana.works(ctx, t, due14Fresh, due14Want{minutes: 10, drift: 3})
		checkpoint(0)
		dana.works(ctx, t, string(due14Drifting), due14Want{minutes: 20, drift: 2})
		checkpoint(1)

		// twenty steps in the laptop's own log take the place of the bench's correction, and of nothing else
		dana.measures(ctx, t, string(due14Drifting))
		dana.works(ctx, t, string(due14Drifting), due14Want{minutes: 15, drift: 2})

		// nothing of Dana's runs is in the release the bench's results came in, nor at any service, which is the way there.
		// The benches ended before her first run, so their own reports could not tell
		encoded, err := json.Marshal(world.policy.Policy)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), dana.canary) {
			t.Error("Dana's report reached the bench's release")
		}
		for _, finding := range append(privacy.Scan(), world.serviceLog.Scan()...) {
			t.Errorf("Dana's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
		if left := dana.folders(t); len(left) != 0 {
			t.Errorf("Dana's closed agents left %v", left)
		}
		if left := model.Remaining(); left != 0 {
			t.Errorf("%d scripted answers were never asked for", left)
		}
		due26Showed(closing, due26Laptop, due26RunView, heard.shown(), dana.canary, "The report is written.")
		closing.finish(ctx, t)
	})
	if stock != nil {
		stock.completed = !t.Failed()
	}
}
