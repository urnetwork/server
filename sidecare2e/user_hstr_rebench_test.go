//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-19: the bench measures a model again when its provider or the Harness changes, retires what no longer pays, turns
// back on what pays again, and each result reaches Dana's laptop in the next signed policy (DESIGN-COMPUTE §42.10, §42.19).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// The days the measurements were made.
const (
	hstr19Before  = "2026-11-20"
	hstr19First   = "2026-12-17"
	hstr19Second  = "2026-12-18"
	hstr19Third   = "2026-12-19"
	hstr19Fourth  = "2026-12-20"
	hstr19Checked = "Check failed. Repair the result before delivering it."
)

// The model that is measured again, its successor, and one no comparison settles.
const (
	hstr19Maple     = "maple"
	hstr19Successor = "maple-2"
	hstr19Birch     = "birch"
)

// What the release may take away for one model or for all, and what it may not.
var hstr19Boundaries = []string{"approvals", "taint", "redactor", "budget", "record", "end_check"}

// The pins of one measurement.
func hstr19Pins(model, version, release, quantization string) harnessbench.Provenance {
	return harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: userTeeProvider, Quantization: quantization, Parser: "tools-r1"}, HarnessVersion: "synthetic-" + release,
		Model: model, ModelVersion: version, FixtureVersion: hstr19Fixtures, Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}
}

// One model's result at one release.
type hstr19Result struct {
	pins harnessbench.Provenance
	arm  hstr19Arm
	// the comparison of the strengths, where the release made one
	compared  *harnessbench.PairedComparison
	decisions map[string]*harnessbench.SettingDecision
	// what the release's notes say of the pieces it questioned
	audit *harnessbench.ReleaseAudit
}

// The policy row the bench proposes, or none where nothing was settled.
func (self *hstr19Result) change(measuredOn string) *sidecar.ComputePolicyModelChange {
	settled := false
	for _, decision := range self.decisions {
		settled = settled || decision.Measured
	}
	if !settled {
		return nil
	}
	return &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: self.pins.Model, Family: hstr19Family(self.pins.Model), ProviderModelId: self.pins.ModelVersion,
		GpuCount: userTeeModelGpuCount, HarnessStrength: sidecar.HarnessStrength(self.arm.strength), Measured: true, MeasuredOn: measuredOn, HarnessSettings: self.arm.settings(measuredOn)}
}

// The maker's line a model belongs to: a successor shares its predecessor's.
func hstr19Family(model string) string {
	return "synthetic-" + strings.TrimSuffix(model, "-2")
}

// Everything the bench measured before the releases went out.
type hstr19Releases struct {
	served, prompted, successor, paying, undecided *hstr19Result
}

// Runs one measurement. A release that questions a piece keeps the finding with what the bench decided about it.
func measureHstr19(t *testing.T, pins harnessbench.Provenance, habits hstr19Habits, current hstr19Arm, compares bool, settings ...string) *hstr19Result {
	t.Helper()
	result := &hstr19Result{pins: pins, arm: current, decisions: map[string]*harnessbench.SettingDecision{}, audit: &harnessbench.ReleaseAudit{}}
	benchHstr19(t, pins, habits, func(ctx context.Context, bench *hstr19Bench) {
		if compares {
			compared := bench.compare(ctx)
			result.compared = &compared
			strength, settled := compared.Selection(false)
			if !settled {
				bench.t.Fatalf("the bench settles no strength for %s", pins.Model)
			}
			if strength != current.strength {
				// what was measured in the other harness says nothing of this one
				result.arm = hstr19Default(strength)
			}
		}
		calibrated := bench.calibrate(ctx, result.arm)
		// nothing the bench measures can name a boundary, and it runs no trial to find out
		before := bench.runs
		for _, boundary := range hstr19Boundaries {
			finding := harnessbench.AuditFinding{Source: "the release's audit", Note: "costs a turn", Setting: boundary}
			if err := result.audit.CompareFinding(ctx, calibrated, finding, true, bench.trials(result.arm)); err == nil {
				bench.t.Fatalf("the bench offers to retire %s", boundary)
			}
		}
		if bench.runs != before || len(result.audit.Findings) != 0 {
			bench.t.Fatalf("a question about a boundary made %d runs", bench.runs-before)
		}
		measured := result.arm
		for _, setting := range settings {
			finding := harnessbench.AuditFinding{Source: pins.HarnessVersion, Note: "does " + setting + " still raise " + pins.Model + "'s goodput", Setting: setting}
			if err := result.audit.CompareFinding(ctx, calibrated, finding, measured.has(setting), bench.trials(measured)); err != nil {
				bench.t.Fatalf("measure %s of %s: %v", setting, pins.Model, err)
			}
			decision := result.audit.Findings[len(result.audit.Findings)-1].Decision
			result.decisions[setting] = decision
			result.arm = result.arm.with(setting, decision.Enabled)
			bench.t.Logf("%s of %s under %s: %t, was %t: %s (goodput %+.4f to %+.4f)", setting, pins.Model, pins.HarnessVersion,
				decision.Enabled, measured.has(setting), decision.Reason, decision.GoodputLower, decision.GoodputUpper)
		}
	})
	return result
}

// Holds a measurement to its strength and to what became of each switch.
func (self *hstr19Result) check(t testing.TB, strength harnessbench.Strength, want map[string]string) {
	t.Helper()
	if self.arm.strength != strength || len(self.decisions) != len(want) {
		t.Fatalf("%s under %s is measured %s with %d decisions", self.pins.Model, self.pins.HarnessVersion, self.arm.strength, len(self.decisions))
	}
	for setting, became := range want {
		decision := self.decisions[setting]
		got := "kept"
		switch {
		case decision.Retired:
			got = "retired"
		case !decision.Measured:
			got = "undecided"
		case decision.Enabled:
			got = "on"
		case !decision.Enabled:
			got = "off"
		}
		reason := map[string]string{"retired": "no goodput gain", "off": "no goodput gain", "on": "higher goodput within the success margin",
			"undecided": "interval inconclusive, kept current setting"}[became]
		if got != became || decision.Reason != reason || decision.Off.Runs == 0 || decision.Off.Runs != decision.On.Runs {
			t.Fatalf("%s of %s under %s is %s, want %s because %q: %+v", setting, self.pins.Model, self.pins.HarnessVersion, got, became, reason, decision)
		}
	}
	// the release's notes name each piece, the model and the reason
	for _, finding := range self.audit.Findings {
		if finding.Decision == nil || finding.Decision != self.decisions[finding.Setting] || finding.Source != self.pins.HarnessVersion || !strings.Contains(finding.Note, self.pins.Model) {
			t.Fatalf("the release reports %+v", finding)
		}
	}
}

// Dana's laptop on the signed policy.
type hstr19Dana struct {
	*parDesk
	world  *directComputeWorld
	caller *directComputeCaller
	served *hstr19Served
	// what the stores hold of her runs, and the words of her notes they may not
	privacy *sidecartest.PrivacyCapture
	canary  string
	closing *caseClose
	runs    int
}

// The provider behind Dana's laptop: the bench's own worker answers each of her calls.
type hstr19Served struct {
	*computetest.ScriptedModel
	worker *hstr19Worker
}

// See sidecar.InferLocalEngine: the worker reads the request before the model answers it.
func (self *hstr19Served) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if err := self.worker.answer(call.Request); err != nil {
		return err
	}
	return self.ScriptedModel.Generate(ctx, call, emit)
}

// Signs the first policy, in which a release before these ones measured every model it lists.
func (self *hstr19Dana) begin(t testing.TB, rows ...*sidecar.ComputePolicyModelChange) *computetest.FakeSignedPolicy {
	t.Helper()
	none := hstr19Arm{strength: harnessbench.StrengthStrong}.settings(hstr19Before)
	policy := self.world.fakePolicy.NewPolicy(1)
	direct := self.world.provider.PolicyDirect()
	for _, model := range direct.Models {
		model.HarnessStrength, model.Measured, model.MeasuredOn, model.HarnessSettings = sidecar.HarnessStrengthStrong, true, hstr19Before, none
	}
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{direct}
	provider := policy.Provider(userTeeProvider)
	if provider == nil || len(provider.Models) != 1 {
		t.Fatal("the fixture policy lost its TEE model")
	}
	first := provider.Models[0]
	first.HarnessStrength, first.Measured, first.MeasuredOn, first.HarnessSettings = sidecar.HarnessStrengthStrong, true, hstr19Before, none
	for _, row := range rows {
		provider.Models = append(provider.Models, &sidecar.ComputePolicyModel{Model: row.Model, Family: row.Family, ProviderModelId: row.ProviderModelId,
			HarnessStrength: row.HarnessStrength, Measured: row.Measured, MeasuredOn: row.MeasuredOn, HarnessSettings: row.HarnessSettings})
	}
	signed, err := self.world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.world.policy = signed
	self.world.tickets.Publish(signed)
	parFollowPolicy(self.world)
	return signed
}

// Signs previous with a release's rows, has the laptop fetch it, and answers with it and the publisher's notes.
func (self *hstr19Dana) release(ctx context.Context, t testing.TB, previous *computetest.FakeSignedPolicy, changes ...*sidecar.ComputePolicyModelChange) (*computetest.FakeSignedPolicy, []string) {
	t.Helper()
	built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: self.world.clock}).Build(&sidecar.ComputePolicyBuildArgs{Previous: previous.Policy,
		Changes: &sidecar.ComputePolicyChangeSet{Models: slices.DeleteFunc(changes, func(change *sidecar.ComputePolicyModelChange) bool { return change == nil })}})
	if err != nil {
		t.Fatalf("build the release's policy: %v", err)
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
	return signed, built.Changes
}

// The catalog as the app lists it now, by model.
func (self *hstr19Dana) listed(t testing.TB) map[string]*sidecar.InferModelsEntry {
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
		entries[strings.TrimPrefix(entry.Alias, "chutes-")] = entry
	}
	return entries
}

// The catalog as a release leaves it: each model's switches, where a measurement set them.
func (self *hstr19Dana) snapshot(t testing.TB) []map[string]bool {
	t.Helper()
	models := []map[string]bool{}
	for _, entry := range self.listed(t) {
		switches := map[string]bool{}
		if held := entry.HarnessSettings; held != nil {
			for setting, value := range map[string]sidecar.HarnessSwitch{hstr19Gates: held.ParseGates, hstr19Reminders: held.BatchReminders} {
				if value != sidecar.HarnessSwitchDefault {
					switches[setting] = value == sidecar.HarnessSwitchOn
				}
			}
		}
		models = append(models, switches)
	}
	return models
}

// Holds the app's catalog and the terminal to a model's strength, its day and its switches. A model with no day has not
// been measured, and shows its class's default.
func (self *hstr19Dana) shows(ctx context.Context, t testing.TB, model string, arm hstr19Arm, measuredOn string) {
	t.Helper()
	entry := self.listed(t)[model]
	if entry == nil || !entry.Signed || entry.HarnessStrength != sidecar.HarnessStrength(arm.strength) || entry.Measured != (measuredOn != "") || entry.MeasuredOn != measuredOn ||
		(entry.HarnessSettings == nil) != (measuredOn == "") || measuredOn != "" && *entry.HarnessSettings != *arm.settings(measuredOn) {
		t.Fatalf("the app's catalog shows %s as %+v, want %+v of %q", model, entry, arm, measuredOn)
	}
	output, err := self.cli.command(ctx, self.cli.executable, "models", "show", "chutes-"+model).CombinedOutput()
	if err != nil {
		t.Fatalf("ur models show %s: %v: %s", model, err, output)
	}
	self.closing.Screens().Showed("laptop", "ur models show", string(output))
	lines, day := []string{}, "not yet measured"
	if measuredOn != "" {
		day = "measured " + measuredOn
		of := map[bool]string{true: "on", false: "off"}
		lines = append(lines, "settings measured "+measuredOn+":", "refuse edits that break a file: "+of[arm.gates], "remind it to do steps together: "+of[arm.reminders])
	} else if strings.Contains(string(output), "settings measured") {
		t.Errorf("ur models show gives %s, never measured, settings:\n%s", model, output)
	}
	for _, line := range append(lines, fmt.Sprintf("harness: %s (%s)", arm.strength, day)) {
		if !strings.Contains(string(output), line) {
			t.Errorf("ur models show lacks %q for %s:\n%s", line, model, output)
		}
	}
}

// One run of Dana's on a model that reads a note a turn and leaves its total half written, so each piece the harness has
// for it shows: the reminder after the third read, the refusal of the broken total, and, whatever the bench retired, the
// check of finished work that sends it back.
func (self *hstr19Dana) counts(ctx context.Context, t testing.TB, name string, arm hstr19Arm) {
	t.Helper()
	self.runs++
	model := "chutes-" + name + "-off"
	agent, workspace := self.agent(t, map[string]any{"name": fmt.Sprintf("dana-counts-%d", self.runs), "model": model, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan}})
	if err := hstr19Notes(workspace, self.canary); err != nil {
		t.Fatal(err)
	}
	// the second task of the bench's list, at which no habit but these shows
	self.served.worker.begin(1, false, hstr19Habits{})
	before := len(self.served.Calls())
	events, closeEvents := self.watch(t, ctx, agent)
	defer closeEvents()
	if err := self.view.Prompt(agent.Id().String(), hstr19Prompt); err != nil {
		t.Fatal(err)
	}
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("Dana's run on %s ended as %q: %s", name, reason, message)
	}
	self.closing.parRunShown(t, "laptop", fmt.Sprintf("run %d, on %s", self.runs, name), events.seen, self.canary, hstr19Answer)
	calls := self.served.Calls()[before:]
	if len(calls) == 0 {
		t.Fatalf("Dana's run on %s asked its model nothing", name)
	}
	strong := arm.strength == harnessbench.StrengthStrong
	first := calls[0].Request
	weak := slices.ContainsFunc(first.Messages, func(message *sidecar.InferMessage) bool {
		return message.Role == sidecar.InferRoleSystem && strings.Contains(message.Text(), userBot7WeakLead)
	})
	if weak == strong || hstr19Strong(first) != strong {
		t.Fatalf("%s runs in the other harness: the weak prompt %t, the strong prompt %t", name, weak, hstr19Strong(first))
	}
	told := ""
	for _, message := range calls[len(calls)-1].Request.Messages {
		if message.Role != sidecar.InferRoleSystem {
			told += message.Text() + "\n"
		}
	}
	reminded, landed, checked := strings.Contains(told, par16Reminder), strings.Count(told, hstr19Written), strings.Contains(told, hstr19Checked)
	// a gate refuses the broken total, so one write lands and the check has nothing to find
	wantLanded := 2
	if arm.gates {
		wantLanded = 1
	}
	if reminded != arm.reminders || landed != wantLanded || checked == arm.gates {
		t.Fatalf("on %s, with %+v, the run was reminded: %t, %d writes landed, and the check sent it back: %t:\n%s", name, arm, reminded, landed, checked, told)
	}
	held, err := os.ReadFile(filepath.Join(workspace, hstr19Total))
	if err != nil || string(held) != fmt.Sprintf("{\"notes\":%d}\n", len(par16Notes)) {
		t.Fatalf("Dana's total on %s is %q: %v", name, held, err)
	}
	self.close(t, agent, workspace)
}

// The paid world whose laptop asks for a fresh catalog whenever it lists one.
func runHstr19Laptop(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{device: func(settings *sidecar.SidecarSettings) {
			infer := *settings.Infer
			infer.RemoteCatalogMaxAge = 100 * time.Millisecond
			settings.Infer = &infer
		}}))
	})
}

// The policies of four releases reach Dana's laptop. Answers with the catalogs the last two left there.
func runHstr19Releases(t *testing.T, stock *parDeskStock, closing *caseClose, version, successorVersion, birchVersion string, measured *hstr19Releases) (previous, current []map[string]bool) {
	t.Helper()
	executable := parDeskExecutable(t)
	weak := hstr19Arm{strength: harnessbench.StrengthWeak}
	birch := hstr19Arm{strength: harnessbench.StrengthStrong, reminders: true}
	row := func(model, version string, arm hstr19Arm) *sidecar.ComputePolicyModelChange {
		return &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: model, Family: hstr19Family(model), ProviderModelId: version,
			GpuCount: userTeeModelGpuCount, HarnessStrength: sidecar.HarnessStrength(arm.strength), Measured: true, MeasuredOn: hstr19Before, HarnessSettings: arm.settings(hstr19Before)}
	}
	runHstr19Laptop(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		installBotHiringTee(t, ctx, world)
		dana := &hstr19Dana{world: world, closing: closing}
		signed := dana.begin(t, row(hstr19Maple, version, weak), row(hstr19Birch, birchVersion, birch))
		parPublishTeeModels(t, ctx, world, map[string]int64{hstr19Maple: 1_000_000_000, hstr19Birch: 1_000_000_000})
		model, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		dana.served = &hstr19Served{ScriptedModel: model, worker: &hstr19Worker{t: t, model: model}}
		dana.caller = parPaidLaptop(t, ctx, world, "dana-models", &parTeeModels{clock: world.clock, model: dana.served})
		prepareUserBotFileRecord(ctx, t, dana.caller.device.Sidecar())
		dana.privacy = world.T3().Net().Capture()
		dana.canary = dana.privacy.CanaryText("HSTR-19 private note")
		dana.parDesk = newParDesk(t, ctx, executable, dana.caller.device.Sidecar())
		checkpoint := func(index uint64) {
			if stock.cutsAt(index, 3) {
				// the broker restarts between two runs: the switches are the policy's, which the laptop holds
				if err := world.Restart(worldBlockComputeLedger); err != nil {
					t.Fatal(err)
				}
				world.awaitBroker(ctx)
				world.awaitCaller(ctx, dana.caller.device)
				stock.faults++
			}
		}

		// the provider has changed its quantization, and until the next policy the last measurement stands
		dana.shows(ctx, t, hstr19Maple, weak, hstr19Before)
		dana.counts(ctx, t, hstr19Maple, weak)
		checkpoint(0)
		signed, notes := dana.release(ctx, t, signed, measured.served.change(hstr19First))
		dana.shows(ctx, t, hstr19Maple, measured.served.arm, hstr19First)
		dana.counts(ctx, t, hstr19Maple, measured.served.arm)
		if want := fmt.Sprintf("model %s of %s: harness settings measured %s", hstr19Maple, userTeeProvider, hstr19First); !slices.Contains(notes, want) {
			t.Fatalf("the policy's notes lack %q: %q", want, notes)
		}
		gated := dana.snapshot(t)

		// the next release retires both pieces for maple alone. Its successor joins as a model nobody measured, and the
		// one the bench could not settle proposes nothing
		if change := measured.undecided.change(hstr19Second); change != nil {
			t.Fatalf("an undecided measurement proposes %+v", change)
		}
		signed, _ = dana.release(ctx, t, signed, measured.prompted.change(hstr19Second), measured.undecided.change(hstr19Second),
			&sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: hstr19Successor, Family: hstr19Family(hstr19Successor), ProviderModelId: successorVersion,
				GpuCount: userTeeModelGpuCount})
		parPublishTeeModels(t, ctx, world, map[string]int64{hstr19Successor: 1_000_000_000})
		world.awaitCaller(ctx, dana.caller.device)
		userRecoveryWait(ctx, t, "the successor in Dana's catalog", func() (bool, error) { return dana.listed(t)[hstr19Successor] != nil, nil })
		dana.shows(ctx, t, hstr19Maple, measured.prompted.arm, hstr19Second)
		dana.shows(ctx, t, hstr19Birch, birch, hstr19Before)
		dana.shows(ctx, t, hstr19Successor, hstr19Default(harnessbench.StrengthStrong), "")
		dana.counts(ctx, t, hstr19Maple, measured.prompted.arm)
		dana.counts(ctx, t, hstr19Successor, hstr19Default(harnessbench.StrengthStrong))
		dana.counts(ctx, t, hstr19Birch, birch)
		checkpoint(1)
		joined := dana.snapshot(t)

		// the successor's own measurement, and then a later one that finds a retired piece paying again
		signed, _ = dana.release(ctx, t, signed, measured.successor.change(hstr19Third))
		dana.shows(ctx, t, hstr19Successor, measured.successor.arm, hstr19Third)
		dana.shows(ctx, t, hstr19Maple, measured.prompted.arm, hstr19Second)
		dana.counts(ctx, t, hstr19Successor, measured.successor.arm)
		previous = dana.snapshot(t)
		dana.release(ctx, t, signed, measured.paying.change(hstr19Fourth))
		checkpoint(2)
		dana.shows(ctx, t, hstr19Maple, measured.paying.arm, hstr19Fourth)
		dana.counts(ctx, t, hstr19Maple, measured.paying.arm)
		current = dana.snapshot(t)

		// a catalog that still has the piece on, or a model nobody measured, holds the list back
		for _, held := range [][2][]map[string]bool{{gated, joined}, {joined, previous}} {
			if listed := harnessbench.RemovalCandidates(held[0], held[1]); len(listed) != 0 {
				t.Fatalf("the audits list %v for removal from %v and %v", listed, held[0], held[1])
			}
		}
		// no policy can carry a boundary's switch
		for _, boundary := range hstr19Boundaries {
			if err := json.Unmarshal(fmt.Appendf(nil, `{"measured_on":%q,%q:false}`, hstr19Fourth, boundary), &sidecar.HarnessModelSettings{}); err == nil {
				t.Fatalf("a policy row can turn off %s", boundary)
			}
		}

		// nothing of Dana's runs is in what the bench read or wrote, nor at any service
		encoded, err := json.Marshal(world.policy.Policy)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), dana.canary) {
			t.Error("Dana's note reached the policy")
		}
		for _, finding := range append(dana.privacy.Scan(), world.serviceLog.Scan()...) {
			t.Errorf("Dana's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
		if left := dana.folders(t); len(left) != 0 {
			t.Errorf("Dana's closed agents left %v", left)
		}
		if left := model.Remaining(); left != 0 {
			t.Errorf("%d scripted answers were never asked for", left)
		}
		closing.finish(ctx, t)
	})
	return previous, current
}

// The release's audits list the piece for removal, and the bench confirms it on every model it serves before it may leave
// the code.
func confirmHstr19Removal(t *testing.T, previous, current []map[string]bool, models map[*hstr19Result]hstr19Habits) {
	t.Helper()
	listed := harnessbench.RemovalCandidates(previous, current)
	if !slices.Equal(listed, []string{hstr19Gates}) {
		t.Fatalf("the audits list %v for removal from %v and %v", listed, previous, current)
	}
	audit, err := harnessbench.AuditRelease(os.DirFS(filepath.Join("..", "..", "sidecar")))
	if err != nil {
		t.Fatalf("audit the release's own files: %v", err)
	}
	if audit.WeakPromptWords == 0 || audit.CommandWords == 0 || len(audit.Files) == 0 {
		t.Fatalf("the audit read %d files, %d words of the weak prompt and %d of ur's", len(audit.Files), audit.WeakPromptWords, audit.CommandWords)
	}
	var stateLock sync.Mutex
	confirmed := map[string]bool{}
	var benches sync.WaitGroup
	for result, habits := range models {
		benches.Go(func() {
			benchHstr19(t, result.pins, habits, func(ctx context.Context, bench *hstr19Bench) {
				calibrated := bench.calibrate(ctx, result.arm)
				notes := &harnessbench.ReleaseAudit{}
				finding := harnessbench.AuditFinding{Source: "harness_file_syntax.go", Note: "no catalog model had it on for two releases", Setting: listed[0]}
				if err := notes.CompareFinding(ctx, calibrated, finding, false, bench.trials(result.arm)); err != nil {
					bench.t.Fatalf("confirm the removal on %s: %v", result.pins.Model, err)
				}
				stateLock.Lock()
				defer stateLock.Unlock()
				audit.Findings = append(audit.Findings, notes.Findings...)
				decision := notes.Findings[0].Decision
				confirmed[result.pins.Model] = decision.Measured && !decision.Enabled && decision.Reason == "no goodput gain"
			})
		})
	}
	benches.Wait()
	for result := range models {
		if !confirmed[result.pins.Model] {
			t.Errorf("the bench does not confirm the removal on %s", result.pins.Model)
		}
	}
}

// HSTR-19. A changed serving and a changed prompt are each measured again; what stopped paying is turned off for that
// model alone, what pays again comes back, a successor starts from its class's default, and a piece no model has had on
// for two releases is listed and confirmed before it leaves the code.
func TestE2eUserHstr19(t *testing.T) {
	stock := readParDeskStock(t, "HSTR-19")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := openParClose(t, "HSTR-19", "the case is about which switches a policy sets, and the close holds the compute accounts to their own lots and charges",
		"its runs are the Harness's ordinary ones, whose signed record HSTR-16 reads back")
	version, successorVersion, birchVersion := sidecar.NewId().String(), sidecar.NewId().String(), sidecar.NewId().String()
	published, served := hstr19Pins(hstr19Maple, version, "r1", "fp8"), hstr19Pins(hstr19Maple, version, "r1", "int4")
	prompted, paying := hstr19Pins(hstr19Maple, version, "r2", "int4"), hstr19Pins(hstr19Maple, version, "r4", "int4")
	// what asks for each new measurement, and that a successor is another model, whose rows stand for nothing here
	for _, changed := range []struct {
		before, after harnessbench.Provenance
		reasons       []harnessbench.RerunReason
	}{
		{before: published, after: published, reasons: nil},
		{before: published, after: served, reasons: []harnessbench.RerunReason{harnessbench.RerunServingChanged}},
		{before: served, after: prompted, reasons: []harnessbench.RerunReason{harnessbench.RerunHarnessRelease}},
		{before: prompted, after: paying, reasons: []harnessbench.RerunReason{harnessbench.RerunHarnessRelease}},
	} {
		if reasons, err := harnessbench.RerunReasons(changed.before, changed.after); err != nil || !slices.Equal(reasons, changed.reasons) {
			t.Fatalf("from %+v to %+v the bench measures again for %v: %v", changed.before, changed.after, reasons, err)
		}
	}
	if reasons, err := harnessbench.RerunReasons(prompted, hstr19Pins(hstr19Successor, successorVersion, "r3", "int4")); err == nil {
		t.Fatalf("a successor takes over its predecessor's measurement: %v", reasons)
	}

	// each measurement has a clock of its own, so they run side by side
	weak, strong := hstr19Default(harnessbench.StrengthWeak), hstr19Default(harnessbench.StrengthStrong)
	retired := hstr19Arm{strength: harnessbench.StrengthStrong}
	reminding := hstr19Arm{strength: harnessbench.StrengthStrong, reminders: true}
	// under the new quantization maple loses notes in a weak harness, leaves files half written and reads one note a turn
	needy := hstr19Habits{forgets: true}
	// the second release's prompt has it write whole files and read together by itself
	taught := hstr19Habits{careful: true, batches: true, forgets: true}
	able := hstr19Habits{careful: true, batches: true}
	slower := hstr19Habits{careful: true}
	torn := hstr19Habits{careful: true, rereads: true}
	measured := &hstr19Releases{}
	var benches sync.WaitGroup
	benches.Go(func() {
		measured.served = measureHstr19(t, served, needy, weak, true, hstr19Gates, hstr19Reminders)
		measured.served.check(t, harnessbench.StrengthStrong, map[string]string{hstr19Gates: "on", hstr19Reminders: "on"})
	})
	benches.Go(func() {
		measured.prompted = measureHstr19(t, prompted, taught, strong, true, hstr19Gates, hstr19Reminders)
		measured.prompted.check(t, harnessbench.StrengthStrong, map[string]string{hstr19Gates: "retired", hstr19Reminders: "retired"})
	})
	benches.Go(func() {
		measured.successor = measureHstr19(t, hstr19Pins(hstr19Successor, successorVersion, "r3", "int4"), able, strong, true, hstr19Gates, hstr19Reminders)
		measured.successor.check(t, harnessbench.StrengthWeak, map[string]string{hstr19Gates: "off", hstr19Reminders: "off"})
	})
	benches.Go(func() {
		measured.paying = measureHstr19(t, paying, slower, retired, false, hstr19Reminders)
		measured.paying.check(t, harnessbench.StrengthStrong, map[string]string{hstr19Reminders: "on"})
	})
	benches.Go(func() {
		measured.undecided = measureHstr19(t, hstr19Pins(hstr19Birch, birchVersion, "r2", "int4"), torn, reminding, false, hstr19Reminders)
		measured.undecided.check(t, harnessbench.StrengthStrong, map[string]string{hstr19Reminders: "undecided"})
	})
	benches.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if measured.served.arm != strong || measured.prompted.arm != retired || measured.successor.arm != weak || measured.paying.arm != reminding || measured.undecided.arm != reminding {
		t.Fatalf("the bench proposes %+v, %+v, %+v, %+v and %+v", measured.served.arm, measured.prompted.arm, measured.successor.arm, measured.paying.arm, measured.undecided.arm)
	}

	previous, current := runHstr19Releases(t, stock, closing, version, successorVersion, birchVersion, measured)
	if t.Failed() {
		t.FailNow()
	}
	confirmHstr19Removal(t, previous, current, map[*hstr19Result]hstr19Habits{measured.paying: slower, measured.successor: able, measured.undecided: torn})
	if stock != nil {
		stock.completed = !t.Failed()
	}
}
