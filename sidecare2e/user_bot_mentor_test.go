//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-11: a stronger mentor advises Sam's cheap model. The desk of user_par_laptop_test.go runs beside the broker, whose
// catalog lists the models of a signed policy with the maker's bench in it. One scripted model behind the provider's
// verified evidence answers as the worker and as each mentor (parTeeModels), and the build's projections are the case's.
// The picker, the pairing, the consults and their charge are the product's.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot11Worker = userPolicyTee
	userBot11Mentor = "chutes-mentor-off"
	// a model that costs more than the mentor
	userBot11Strong = "chutes-strong-off"
	// a mentor under another privacy label
	userBot11Auditor     = "hippius-auditor-off"
	userBot11Pair        = userBot11Worker + "+mentor:" + userBot11Mentor
	userBot11AuditorPair = userBot11Worker + "+mentor:" + userBot11Auditor
	userBot11Baseline    = "frontier-baseline"
	userBot11Bench       = "bench-2026-12"

	// what one scripted call costs
	userBot11WorkerCharge = 3_000_000
	userBot11MentorCharge = 40_000_000

	userBot11Reason = "Pairing a more powerful model with a lesser one is a great way to get more from the lesser model at a small cost."
	userBot11Tests  = "In our tests: 75% of tasks done instead of 50%, for about 20% more cost."
)

// Each model's price each way, in nano-USD a million tokens.
var userBot11Prices = map[string]int64{
	userBot11Worker:  1_000_000_000,
	userBot11Mentor:  5_000_000_000,
	userBot11Strong:  8_000_000_000,
	userBot11Auditor: 6_000_000_000,
}

// Sam's laptop, enclave and phone on the paid models.
type userBot11Desk struct {
	desk      *userParDesk
	remote    *directComputeWorld
	model     *computetest.ScriptedModel
	container *userParContainer
	// the policy as each paying device holds it
	devices []*computetest.FakePolicyDevice
}

// What a run of the bench took: an eleventh of the worker's tokens are output, and a mentor read 16 for each 100.
func userBot11Counts(mentored, passed bool) sidecar.PickerCounts {
	counts := sidecar.PickerCounts{Passed: passed, ElapsedMs: 10_000,
		Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 1000, Output: 100}, ActiveMs: 5000}}
	if mentored {
		counts.Mentor = sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 160, Output: 16}, ActiveMs: 800}
	}
	if passed {
		counts.Useful = sidecar.PickerUseful{Tokens: sidecar.PickerClasses{Fresh: 500, Output: 50}, Calls: 2, ActiveMs: 2500}
	}
	return counts
}

func userBot11Setup(provider string) sidecar.PickerSetup {
	return sidecar.PickerSetup{Provider: provider, Serving: "fixture", Quantization: "fixture", Effort: "off", Strength: "strong"}
}

// The build's price table, and its estimates of quick fixes, for which the bench has no figures yet.
func userBot11Release() *sidecar.PickerRelease {
	release := &sidecar.PickerRelease{
		Version: "bot-11", Analysis: "bot-11", Baseline: userBot11Baseline, BaselineName: "Frontier", BaselineSetup: userBot11Setup("frontier"),
		PriceDate: "2026-12-14", PriceSource: "bot-11", Rates: sidecar.PickerReferenceRates(sidecar.PickerClasses{Fresh: 10_000, Output: 10_000}, 100_000_000),
	}
	price := func(id, route, provider string, nanoUsd int64) {
		release.Models = append(release.Models, sidecar.PickerModel{Id: id, Route: route, Provider: provider, Serving: "fixture",
			Price: sidecar.PickerPrice{NanoUsd: sidecar.PickerClasses{Fresh: nanoUsd, Output: nanoUsd}}})
	}
	price(userBot11Baseline, "direct", "frontier", 10_000)
	for _, id := range []string{userBot11Worker, userBot11Mentor, userBot11Auditor} {
		provider, _, _ := strings.Cut(id, "-")
		price(id, "tee", provider, userBot11Prices[id]/1_000_000)
	}
	for _, row := range []struct {
		combination string
		successPpm  int64
	}{{combination: userBot11Baseline, successPpm: 830_000}, {combination: userBot11Worker, successPpm: 500_000}, {combination: userBot11Auditor, successPpm: 850_000}, {combination: userBot11AuditorPair, successPpm: 750_000}} {
		estimate := sidecar.PickerEstimate{SuccessPpm: row.successPpm, Counts: userBot11Counts(row.combination == userBot11AuditorPair, true)}
		release.Projections = append(release.Projections, sidecar.PickerProjection{Task: sidecar.PickerQuickFix, Combination: row.combination, Source: "bot-11",
			Low: estimate, Central: estimate, High: estimate})
	}
	return release
}

// What the bench measured of hard bugs, 24 runs a setup: the cheap model did half of them alone and three quarters with
// the mentor.
func userBot11Results() *sidecar.PickerResults {
	results := &sidecar.PickerResults{Bench: userBot11Bench}
	const taskCount, roundCount = 8, 3
	for _, task := range sidecar.PickerTasks() {
		for index := range taskCount {
			id := fmt.Sprintf("%s-%d", task, index)
			digest := sha256.Sum256([]byte(id))
			results.Commitments = append(results.Commitments, sidecar.PickerCommitment{Id: id, Task: task, Digest: hex.EncodeToString(digest[:])})
		}
	}
	for _, row := range []struct {
		combination, provider string
		passCount             int
	}{{combination: userBot11Baseline, provider: "frontier", passCount: 20}, {combination: userBot11Worker, provider: userTeeProvider, passCount: 12}, {combination: userBot11Pair, provider: userTeeProvider, passCount: 18}} {
		cell := sidecar.PickerMeasurement{Task: sidecar.PickerHardBug, Combination: row.combination, Bench: userBot11Bench, Date: "2026-12-14", Worker: userBot11Setup(row.provider)}
		mentored := row.combination == userBot11Pair
		if mentored {
			setup := userBot11Setup(userTeeProvider)
			cell.Mentor = &setup
		}
		for index := range taskCount * roundCount {
			cell.Trials = append(cell.Trials, sidecar.PickerTrial{TaskId: fmt.Sprintf("%s-%d", sidecar.PickerHardBug, index%taskCount), Round: int64(index/taskCount + 1),
				BudgetNanoUsd: 1_000_000_000, Counts: userBot11Counts(mentored, index < row.passCount)})
		}
		results.Cells = append(results.Cells, cell)
	}
	return results
}

// The policy Sam's devices verify: the cheap model's provider lists the mentor and a stronger model, and another provider
// a mentor under its own label. The bench's figures travel with it.
func userBot11Policy(policy *sidecar.ComputePolicy) {
	model := func(name string) *sidecar.ComputePolicyModel {
		return &sidecar.ComputePolicyModel{Model: name, Family: "synthetic-" + name, ProviderModelId: sidecar.NewId().String()}
	}
	provider, other := policy.Provider(userTeeProvider), policy.Provider("hippius")
	provider.Models = append(provider.Models, model("mentor"), model("strong"))
	other.Label, other.Profiles, other.Models = sidecar.ComputeLabelA1, other.Profiles[:1], []*sidecar.ComputePolicyModel{model("auditor")}
	policy.Tags = userBot11Results()
}

// The broker's rows of the policy's models, with room for an agent's whole tool set.
func userBot11Rows(policy *sidecar.ComputePolicy) []*protocol.InferCatalogModel {
	rows := []*protocol.InferCatalogModel{}
	for _, provider := range policy.Providers {
		for _, model := range provider.Models {
			price := userBot11Prices[provider.Id+"-"+model.Model+"-off"]
			rows = append(rows, &protocol.InferCatalogModel{
				Provider: provider.Id, Model: model.Model, ProviderModelId: model.ProviderModelId,
				Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(provider.Label),
				ServingCodeUnmeasured: provider.Label == sidecar.ComputeLabelAp, Efforts: []string{"off"}, DefaultEffort: "off",
				ContextWindow: 200 * 1024, MaxOutput: 4096, Tools: true, Modalities: []string{"text"},
				InputNanoUsdPerMillion: price, OutputNanoUsdPerMillion: price,
			})
		}
	}
	return rows
}

// Runs one case at Sam's desk, with her enclave where build says so.
func withUserBot11Desk(t *testing.T, build bool, run func(ctx context.Context, t testing.TB, sam *userBot11Desk)) {
	t.Helper()
	closing := newUserParDeskClose(t, "BOT-11", userVariantHosted, &userParDeskReads{
		Once: "the paid models' script holds each turn to one request, and a turn left over fails the desk (withUserBot11Args)",
		Money: "the paid models answer behind parTeeModels at a scripted charge no ledger books; the case holds the app's meter and the signed " +
			"consults' costs to it (checkUserBot11Consults, checkSigned)",
		Record: "Sam's second device opens the signed runs and reads each consult's evidence and cost (checkSigned)",
		Screen: "each step compares the phone's picker, the app's cards and meter and the terminal's output with what was asked and answered",
	})
	withUserBot11Args(t, &userBot11Args{Case: "BOT-11", Who: "sam", Variant: userVariantHosted, Build: build, Policy: userBot11Policy, Close: closing}, run)
}

// A case on paid models, at a desk like BOT-11's.
type userBot11Args struct {
	Case    string
	Who     string
	Variant string
	// Whether the person has an enclave beside the laptop.
	Build bool
	// The policy's models.
	Policy func(policy *sidecar.ComputePolicy)
	// The case's shared close; nil for one without.
	Close *userParDeskClose
}

// Opens Sam's desk with the release's models and one scripted model behind all of them, runs the case, and closes it.
func withUserBot11Args(t *testing.T, which *userBot11Args, run func(ctx context.Context, t testing.TB, sam *userBot11Desk)) {
	t.Helper()
	args := &userParDeskArgs{Who: which.Who, Variant: which.Variant, Compute: true, Close: which.Close, Device: func(settings *sidecar.SidecarSettings) {
		settings.Infer.ComputeServiceRetryCount, settings.Infer.ComputeServiceRetryAfterMaxDuration = 1, time.Millisecond
		settings.Attest.FetchBaseUrls = nil
	}}
	if which.Build {
		args.Build = newUserParContainer(t)
	}
	withUserParDesk(t, which.Case, args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		sidecar.UseInferReleaseProjectionsForTest(t, userBot11Release())
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		sam := &userBot11Desk{desk: desk, model: model, container: args.Build}
		parDeskExplain(t, model)
		sam.remote = newExtendedDirectComputeWorld(t, ctx, desk.compute, &directFixtureClock{}, &directComputeExtension{
			policy: which.Policy,
			models: func(_ context.Context, world *directComputeWorld) []*protocol.InferCatalogModel {
				return userBot11Rows(world.policy.Policy)
			},
		})
		sam.remote.ledger.allowNetwork(desk.laptop.core.Identity().NetworkId)
		sam.pay(ctx, t, desk.laptop.core)
		if desk.build != nil {
			// it is Sam's enclave, so its agents run by Sam's settings
			sidecar.SponsorEnclaveContainerForTest(t, desk.build.core)
			sam.pay(ctx, t, desk.build.core)
		}
		run(ctx, t, sam)
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("%d of the paid models' turns were never asked for", remaining)
		}
		for _, finding := range sam.remote.serviceLog.Scan() {
			t.Errorf("the broker's log holds %s", finding.Needle)
		}
	})
}

// Gives one of Sam's devices the signed policy and the way to the paid models, once the broker knows the network as it
// stands.
func (self *userBot11Desk) pay(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	remote := self.remote
	self.desk.compute.awaitApiProjection(ctx, self.desk.laptop.device)
	remote.awaitCaller(ctx, self.desk.laptop.device)
	policy, err := remote.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: remote.policy, Sources: []sidecar.ComputePolicySource{remote.tickets}})
	if err != nil {
		t.Fatalf("give the device its policy: %v", err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatalf("fetch the device's policy: %v", err)
	}
	self.devices = append(self.devices, policy)
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: remote.apiClient(),
		Egress: &directFixtureEgress{provider: remote.provider, exitId: sidecar.NewId()}, ProviderRoots: remote.provider.RootCAs(),
		Marks: directFixtureMarks{device: core}, TeePath: &parTeeModels{clock: remote.clock, model: self.model},
	})
	if err != nil {
		t.Fatalf("route the device's paid models: %v", err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatalf("install the device's paid models: %v", err)
	}
}

// Signs the next version of the policy with change made to the row of the seller's model, and has each device that pays
// fetch it.
func (self *userBot11Desk) measure(ctx context.Context, t testing.TB, model string, change func(row *sidecar.ComputePolicyModel)) {
	t.Helper()
	remote := self.remote
	// the rows of the version before stay as they were signed
	policy := *remote.policy.Policy
	policy.Version++
	policy.Providers = slices.Clone(policy.Providers)
	at := slices.IndexFunc(policy.Providers, func(provider *sidecar.ComputePolicyProvider) bool { return provider.Id == userTeeProvider })
	provider := *policy.Providers[at]
	provider.Models = slices.Clone(provider.Models)
	policy.Providers[at] = &provider
	index := slices.IndexFunc(provider.Models, func(row *sidecar.ComputePolicyModel) bool { return provider.Id+"-"+row.Model+"-off" == model })
	if index < 0 {
		t.Fatalf("the policy names no %s", model)
	}
	row := *provider.Models[index]
	change(&row)
	provider.Models[index] = &row
	signed, err := remote.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatalf("sign version %d of the policy: %v", policy.Version, err)
	}
	remote.policy = signed
	remote.tickets.Publish(signed)
	for _, device := range self.devices {
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("fetch version %d of the policy: %v", policy.Version, err)
		}
	}
}

// Text the broker's log may not hold either.
func (self *userBot11Desk) canary(text string) string {
	marked := self.desk.canary(text)
	self.remote.serviceLog.Forbid(text, []byte(strings.TrimPrefix(marked, text+" ")))
	return marked
}

// Adds turns to the paid models' script, each at its model's charge.
func (self *userBot11Desk) script(t testing.TB, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 90, OutputTokens: 20, ChargeNanoUsd: userBot11MentorCharge}
		if turn.Match.Model == userBot11Worker {
			turn.Usage.ChargeNanoUsd = userBot11WorkerCharge
		}
	}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// A mentor's one answer. A stall holds it before its first word.
func userBot11Advice(mentor, advice string, stall *computetest.ScriptedStall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: mentor}, Text: []string{advice}, Stall: stall}
}

// turn as agent's answer to the person's prompt.
func userBot11Prompted(agent *userParAgent, prompt string, turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: agent.model, UserText: prompt}
	return turn
}

// turn as agent's answer to callId's result, whatever notes of the Harness's own follow it.
func userBot11After(agent *userParAgent, callId string, turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: agent.model, AfterToolCallId: callId}
	return turn
}

// turn answering in words.
func userBot11Said(turn *computetest.ScriptedTurn, answer string) *computetest.ScriptedTurn {
	turn.Text = []string{answer}
	return turn
}

// The requests model took for run, in the order they came.
func (self *userBot11Desk) calls(run sidecar.Id, model string) []*computetest.ScriptedCall {
	return slices.DeleteFunc(self.model.Calls(), func(call *computetest.ScriptedCall) bool {
		return call.Name != model || call.Request.RunId == nil || *call.Request.RunId != run
	})
}

// The consults of agent's run so far, each only a request for words: it offers no tool to act with.
func (self *userBot11Desk) consults(t testing.TB, agent *userParAgent, mentor string) []*computetest.ScriptedCall {
	t.Helper()
	calls := self.calls(agent.Run().Id(), mentor)
	for index, call := range calls {
		if len(call.Request.Tools) != 0 || call.Request.ToolChoice != "none" {
			t.Fatalf("consult %d offered the mentor %d tools with the choice %q", index+1, len(call.Request.Tools), call.Request.ToolChoice)
		}
	}
	return calls
}

// Whether the model behind agent is offered the tool that asks a mentor.
func (self *userBot11Desk) offersMentor(t testing.TB, agent *userParAgent) bool {
	t.Helper()
	calls := self.calls(agent.Run().Id(), agent.model)
	if len(calls) == 0 {
		t.Fatalf("%s's model was never asked", agent.Name())
	}
	return slices.ContainsFunc(calls[len(calls)-1].Request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == "mentor_ask" })
}

// How often the app showed advice between the markers that name mentor.
func userBot11Shown(events []*sidecar.HarnessEvent, mentor, advice string) int {
	count := 0
	for _, event := range events {
		message := event.Message()
		if event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() == "[Mentor "+mentor+"]\n"+advice+"\n[/Mentor]" {
			count++
		}
	}
	return count
}

// The turn shown by events was advised count times: a card for each consult, and the meter's mentor line with their cost.
func checkUserBot11Consults(t testing.TB, events []*sidecar.HarnessEvent, beside, delivery int) {
	t.Helper()
	shown := &parDeskEvents{seen: events}
	if cards, held := par17Waits(t, shown, "K-91", sidecar.HarnessWaitHoldsCall), par17Waits(t, shown, "K-92", sidecar.HarnessWaitHoldsAgent); cards != beside || held != delivery {
		t.Fatalf("the run shows %d consults beside it and %d at delivery, want %d and %d\n%s", cards, held, beside, delivery, userParShown(events))
	}
	if beside+delivery == 0 {
		// a turn of one answer shows no meter, and any shown carries no mentor line
		for _, event := range events {
			var meter sidecar.HarnessTurnMeter
			if event.Type == sidecar.HarnessEventUsage && event.Decode("turnMeter", &meter) && (meter.MentorConsults != 0 || meter.MentorNanoUsd != 0) {
				t.Fatalf("the meter's mentor line shows %d consults at %d nano-USD, want none", meter.MentorConsults, meter.MentorNanoUsd)
			}
		}
		return
	}
	if consults, charged := par17Meter(t, shown); consults != beside+delivery || charged != uint64(consults)*userBot11MentorCharge {
		t.Fatalf("the meter's mentor line shows %d consults at %d nano-USD, want %d", consults, charged, beside+delivery)
	}
}

// The picker Sam's phone shows for task.
func userBot11Picker(t testing.TB, phone *userParPhone, task sidecar.PickerTask) *sidecar.InferPicker {
	t.Helper()
	return readUserBotAgentsJson[sidecar.InferPicker](t, func() (string, error) { return phone.app.Models().Picker(string(task), false) })
}

// What the phone keeps as the person's pick for task.
func userBot11Pick(t testing.TB, phone *userParPhone, task sidecar.PickerTask) string {
	t.Helper()
	settings := readUserBotAgentsJson[sidecar.InferModelsSettings](t, func() (string, error) { return phone.app.Models().Settings() })
	return settings.Picks[string(task)]
}

// Step 1. On her phone Sam picks the cheap model, and under it is the mentor the bench found for it, with what the bench
// measured. A task it has no figures for says why and no more, and its mentor's other label is asked about once.
func (self *userBot11Desk) testPicks(ctx context.Context, t testing.TB, phone *userParPhone) {
	t.Helper()
	models := phone.app.Models()
	for _, row := range []struct {
		task  sidecar.PickerTask
		pair  string
		tests string
		label bool
	}{
		{task: sidecar.PickerHardBug, pair: userBot11Pair, tests: userBot11Tests},
		{task: sidecar.PickerQuickFix, pair: userBot11AuditorPair, label: true},
	} {
		picker := userBot11Picker(t, phone, row.task)
		cheap, paired := picker.Entry(userBot11Worker), picker.Entry(row.pair)
		if cheap == nil || paired == nil || cheap.SuggestedMentor == nil {
			t.Fatalf("the phone's picker for %s lists the cheap model as %+v and the pair as %+v", row.task, cheap, paired)
		}
		if offer := cheap.SuggestedMentor; offer.Combination != row.pair || offer.Reason != userBot11Reason || offer.Tests != row.tests {
			t.Fatalf("under the cheap model the phone offers %+v for %s", offer, row.task)
		}
		if paired.Tag.Projected != row.label || strings.HasSuffix(paired.Tag.Display, " · projected") != row.label || (paired.Tag.Measured == "") != row.label {
			t.Fatalf("the pair's tag for %s reads %+v", row.task, paired.Tag)
		}
		if paired.Acknowledge != row.label {
			t.Fatalf("the pair for %s asks about its label: %t", row.task, paired.Acknowledge)
		}
		if row.label {
			// what changes is named, and without Sam's yes nothing is kept
			for _, holder := range []string{"In a TEE at chutes · AP", "In a TEE at hippius · A1"} {
				if !strings.Contains(paired.Privacy, holder) {
					t.Fatalf("the pair's row says %q of who sees the work, without %q", paired.Privacy, holder)
				}
			}
			if err := models.SetPick(string(row.task), row.pair, false); err == nil || !strings.Contains(err.Error(), "review the mentor's disclosure") {
				t.Fatalf("the phone paired a mentor with another label unasked: %v", err)
			}
			if kept := userBot11Pick(t, phone, row.task); kept != "" {
				t.Fatalf("the refused pair is kept as %s", kept)
			}
		}
		if err := models.SetPick(string(row.task), row.pair, row.label); err != nil {
			t.Fatalf("pair the mentor for %s: %v", row.task, err)
		}
		if kept := userBot11Pick(t, phone, row.task); kept != row.pair {
			t.Fatalf("the phone keeps %q for %s", kept, row.task)
		}
	}

	view, err := phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, t.TempDir()))
	if err != nil {
		t.Fatalf("open the phone's own Harness: %v", err)
	}
	for _, row := range []struct {
		name, mentor string
		task         sidecar.PickerTask
	}{{name: "sam-why", mentor: userBot11Mentor, task: sidecar.PickerHardBug}, {name: "sam-quick", mentor: userBot11Auditor, task: sidecar.PickerQuickFix}} {
		id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":"","task":%q}`, row.name, row.task))
		if err != nil {
			t.Fatalf("open %s on the phone: %v", row.name, err)
		}
		agent := &userParAgent{HarnessAgent: userBotFileAgent(t, phone.app.Core(), id), id: id, model: userBot11Worker, feed: newUserParFeed(ctx, self.desk.settings, id)}
		listener := view.AddListener(agent.feed)
		prompt, answer := self.canary("Why would a sum of two crates come out too small?"), "One crate is subtracted."
		self.script(t, userBot11Said(agent.prompted(prompt), answer), userBot11Advice(row.mentor, "PASS", nil))
		if err := view.Prompt(id, prompt); err != nil {
			t.Fatalf("prompt %s on the phone: %v", row.name, err)
		}
		events := agent.settled(t, 0)
		consults := self.consults(t, agent, row.mentor)
		if len(consults) != 1 || !userBot9Holds(consults[0], prompt) || !userBot9Holds(consults[0], answer) {
			t.Fatalf("%s's mentor was asked %d times, or not about the answer", row.name, len(consults))
		}
		checkUserBot11Consults(t, events, 0, 1)
		if 0 <= userParIndex(events, 0, sidecar.HarnessEventUiRequest, "") {
			t.Fatalf("%s asked Sam again about a pair she already took\n%s", row.name, userParShown(events))
		}
		self.desk.showedRun(t, "phone", agent)
		listener.Close()
		if err := view.Close(id); err != nil {
			t.Fatalf("close %s on the phone: %v", row.name, err)
		}
	}
}

// Step 2. In Sam's enclave the agent takes the pair she picked on her phone. It runs a failing test again and again, and
// the mentor is asked while it goes on. The advice comes between markers, the fix passes, and before delivery the mentor
// reads the diff against the task.
func (self *userBot11Desk) testStuck(ctx context.Context, t testing.TB) {
	t.Helper()
	desk, container := self.desk, self.container
	pathTexts := map[string]string{
		"go.mod":      "module example.com/orchard\n\ngo 1.27\n",
		"sum.go":      "package orchard\n\n// " + desk.canary("Sum adds two crates") + "\nfunc Sum(a, b int) int {\n\treturn a - b\n}\n",
		"sum_test.go": "package orchard\n\n// " + desk.canary("TestSum wants 5 of 2 and 3") + "\n",
	}
	if err := os.WriteFile(filepath.Join(container.bin, "go"), []byte(userBot10Go), 0o755); err != nil {
		t.Fatal(err)
	}
	repoId := desk.laptop.source(ctx, t, pathTexts)
	desk.build.clone(ctx, t, repoId, container.root)
	awaitPassiveVaultT3(t, ctx, "Sam's pick on her enclave", func(ctx context.Context) (bool, error) {
		// the enclave takes the phone's writes once it knows the phone
		if err := desk.build.core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			return false, err
		}
		settings, err := desk.build.core.InferModelsSettings(ctx)
		return err == nil && settings.Picks[string(sidecar.PickerHardBug)] == userBot11Pair, err
	})
	agent := desk.build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-build", Task: string(sidecar.PickerHardBug)})
	agent.model = userBot11Worker
	found := make(chan string, 1)
	desk.build.harness.ObserveMentorFindingsForTest(func(_ sidecar.Id, advice string) { found <- advice })

	const stuck, answer = "Repeated calls to bash", "Sum adds. All tests pass."
	prompt, advice := self.canary("Make the tests pass."), self.canary("Sum subtracts its second crate. Return a + b.")
	consult, beside, delivery := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	calls := func(calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{ToolCalls: calls}
	}
	test := func(id string) *computetest.ScriptedTurn {
		return calls(userBot9Call(t, id, "bash", map[string]any{"command": userBot10Test}))
	}
	look := agent.told(stuck, calls(userBot9Call(t, "look", "bash", map[string]any{"command": "cat sum.go"})))
	look.Stall = beside
	self.script(t,
		agent.prompted(prompt, userBot9Call(t, "plan", sidecar.AgentToolWorkPlan, map[string]any{
			"goal": "The tests pass", "done": "go test passes", "first_pass": []string{"work"}, "deadline": "in an hour",
			"steps": []map[string]any{{"id": "work", "title": "Mend what the tests name", "makes": []string{"sum.go"}, "state": string(sidecar.AgentWorkDoing)}},
		})),
		userBot11After(agent, "plan", test("test-1")), userBot11After(agent, "test-1", test("test-2")), userBot11After(agent, "test-2", test("test-3")),
		look, userBot11Advice(userBot11Mentor, advice, consult),
		agent.told("[Mentor "+userBot11Mentor+"]", calls(userBot9Call(t, "mend", "edit", map[string]any{"path": "sum.go",
			"edits": []map[string]string{{"oldText": "return a - b", "newText": "return a + b"}}}))),
		userBot11After(agent, "mend", test("test-4")), userBot11After(agent, "test-4", &computetest.ScriptedTurn{Text: []string{answer}}),
		userBot11Advice(userBot11Mentor, "PASS", delivery))
	from := agent.prompt(t, prompt)

	// the stuck consult and the agent's next request are both out
	agent.awaitStall(ctx, t, consult)
	agent.awaitStall(ctx, t, beside)
	asked := self.consults(t, agent, userBot11Mentor)
	if len(asked) != 1 || !userBot9Holds(asked[0], prompt) || !userBot9Holds(asked[0], "Sum(2, 3) = -1, want 5") || !userBot9Holds(asked[0], stuck) {
		t.Fatalf("the mentor was asked %d times, or without the run it is to read", len(asked))
	}
	consult.Release()
	select {
	case text := <-found:
		if !strings.Contains(text, advice) {
			t.Fatalf("the mentor's advice came back as %q", text)
		}
	case <-ctx.Done():
		t.Fatalf("wait for the mentor's advice: %v", ctx.Err())
	}
	beside.Release()

	// the finished work waits for the mentor, who has the change, the check and the task before it
	agent.awaitStall(ctx, t, delivery)
	if asked = self.consults(t, agent, userBot11Mentor); len(asked) != 2 {
		t.Fatalf("the mentor was asked %d times by delivery", len(asked))
	}
	for _, text := range []string{prompt, answer, "tests pass", "-\treturn a - b", "+\treturn a + b"} {
		if !userBot9Holds(asked[1], text) {
			t.Fatalf("the delivery consult reads %q, without %q", par17Text(asked[1]), text)
		}
	}
	if events := agent.feed.shown(); 0 <= userParIndex(events, from, sidecar.HarnessEventAgentEnd, "") {
		t.Fatalf("the run ended before its delivery consult\n%s", userParShown(events[from:]))
	}
	delivery.Release()
	events := agent.settled(t, from)
	checkUserBot10End(t, events, from, userBot10Passed("tests pass, files parse (sum.go)"))
	if stages := userBot9Loops(t, events, from, "bash"); !slices.Equal(stages, []string{"note"}) {
		t.Fatalf("the run's loops went through %v", stages)
	}
	if once, passed := userBot11Shown(events[from:], userBot11Mentor, advice), userBot11Shown(events[from:], userBot11Mentor, "PASS"); once != 1 || passed != 1 {
		t.Fatalf("the app showed the advice %d times and the pass %d times\n%s", once, passed, userParShown(events[from:]))
	}
	checkUserBot11Consults(t, events[from:], 1, 1)
	worked := self.calls(agent.Run().Id(), userBot11Worker)
	if heard := userParHeard(worked[5], advice); len(heard) != 1 || heard[0] != "[Mentor "+userBot11Mentor+"]\n"+advice+"\n[/Mentor]" {
		t.Fatalf("the agent heard its mentor as %q", heard)
	}
	self.checkSigned(ctx, t, desk.build, agent, userBot11Mentor, 2, true)
	agent.finish(t)
	desk.outage(ctx, t, repoId, "sum.go")
}

// The signed run holds each consult as a call of its own over the same route as the agent's, with its evidence and its
// share of the run's cost. A consult is tainted as its run is, and the advice taints nothing.
func (self *userBot11Desk) checkSigned(ctx context.Context, t testing.TB, machine *userParMachine, agent *userParAgent, mentor string, consultCount int, tainted bool) {
	t.Helper()
	desk, runId := self.desk, agent.Run().Id()
	userBot4Flush(ctx, t, machine.writer)
	view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, runId)
	if err != nil {
		t.Fatalf("open the signed run: %v", err)
	}
	counts, taintedCounts := map[string]int{}, map[string]int{}
	for _, call := range view.Calls {
		body := call.Body
		if body == nil || body.GetRoute() != sidecar.RecordModelCallRouteTee || body.GetAttestation() == nil {
			t.Fatalf("a signed call of %s went out without its evidence: %+v", agent.Name(), body)
		}
		entry, found := desk.reader.Reader().Entry(view.LogId, call.EntryId)
		if !found || entry.State != sidecar.RecordEntryLive || call.WriterSidecarId != machine.core.Identity().SidecarId {
			t.Fatalf("a call of %s has no signed entry of its device", agent.Name())
		}
		counts[body.GetModel()]++
		if entry.Header.Header.GetTainted() {
			taintedCounts[body.GetModel()]++
		}
	}
	wantTainted := 0
	if tainted {
		wantTainted = consultCount
	}
	worked := len(self.calls(runId, agent.model))
	if counts[mentor] != consultCount || counts[agent.model] != worked || len(counts) != 2 || taintedCounts[mentor] != wantTainted {
		t.Fatalf("the record holds the calls %v, tainted %v, of %d by the agent and %d consults", counts, taintedCounts, worked, consultCount)
	}
	// an untainted run stays one whatever its mentor says
	if !tainted && taintedCounts[agent.model] != 0 {
		t.Fatalf("%d of the agent's %d calls are tainted", taintedCounts[agent.model], worked)
	}
}

// Step 3. In Settings Sam gives her cheaper models a mentor. A new agent on the cheap model has it, one on a stronger
// model doesn't, and she switches it off on one agent's card.
func (self *userBot11Desk) testDefault(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.desk.laptop
	serveUserBotShow(t, laptop)
	mentors := func() *sidecar.HarnessMentors {
		return readUserBotAgentsJson[sidecar.HarnessMentors](t, laptop.view.Mentors)
	}
	if err := laptop.view.SetMentor("", userBot11Mentor, false, true); err != nil {
		t.Fatalf("set the default mentor: %v", err)
	}
	if saved := mentors(); saved.Default != userBot11Mentor || len(saved.Agents) != 0 {
		t.Fatalf("Settings show the mentors %+v", saved)
	}

	const question, answer = "How many crates are three and four?", "Seven crates."
	ask := func(agent *userParAgent, again string, turns ...*computetest.ScriptedTurn) []*sidecar.HarnessEvent {
		prompt := question + again
		self.script(t, append([]*computetest.ScriptedTurn{userBot11Said(agent.prompted(prompt), answer)}, turns...)...)
		from := agent.prompt(t, prompt)
		return agent.settled(t, from)[from:]
	}
	cheap := laptop.open(ctx, t, "sam-cheap", userBot11Worker)
	checkUserBot11Consults(t, ask(cheap, "", userBot11Advice(userBot11Mentor, "PASS", nil)), 0, 1)
	strong := laptop.open(ctx, t, "sam-strong", userBot11Strong)
	checkUserBot11Consults(t, ask(strong, ""), 0, 0)
	if !self.offersMentor(t, cheap) || self.offersMentor(t, strong) {
		t.Fatal("the default mentor reached the stronger model, or not the cheap one")
	}

	if err := laptop.view.SetMentor("sam-cheap", "none", false, true); err != nil {
		t.Fatalf("switch the mentor off on the agent's card: %v", err)
	}
	if saved := mentors(); saved.Default != userBot11Mentor || saved.Agents["sam-cheap"] != "none" {
		t.Fatalf("after the switch Settings show the mentors %+v", saved)
	}
	ask(cheap, " Count again.")
	if asked := self.consults(t, cheap, userBot11Mentor); len(asked) != 1 {
		t.Fatalf("the switched-off mentor was asked %d times", len(asked))
	}

	runId := cheap.Run().Id()
	self.checkSigned(ctx, t, laptop, cheap, userBot11Mentor, 1, false)
	shown := laptop.cli.converse(ctx, nil, "harness", "show", runId.String())
	if shown.err != nil || !strings.Contains(shown.output, "[Mentor "+userBot11Mentor+"]") || !strings.Contains(shown.output, answer) {
		t.Fatalf("ur harness show doesn't show the consult: %v\n%.4000s", shown.err, shown.output)
	}
	cheap.finish(t)
	strong.finish(t)
}

// Sam pairs a mentor with her cheap model on her phone, her enclave's agent is helped by it, and she makes it the default.
func TestE2eUserBot11(t *testing.T) {
	withUserBot11Desk(t, true, func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
		phone := sam.desk.openPhone(ctx, t)
		defer phone.close(t)
		prepareUserBotFileRecord(ctx, t, phone.app.Core())
		sam.pay(ctx, t, phone.app.Core())
		sam.testPicks(ctx, t, phone)
		sam.testStuck(ctx, t)
		sam.testDefault(ctx, t)
	})
}

// Holds, and Also: Sam pairs an agent in her terminal, and the agent asks its mentor itself, up to the cap. A run that
// is short of budget keeps what is left for the delivery consult, and an agent nobody paired is never advised.
func TestE2eUserBot11Limits(t *testing.T) {
	withUserBot11Desk(t, false, func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
		laptop := sam.desk.laptop
		calls := func(calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
			return &computetest.ScriptedTurn{ToolCalls: calls}
		}
		ask := func(id, question string) *computetest.ScriptedTurn {
			return calls(userBot9Call(t, id, "mentor_ask", map[string]any{"question": question}))
		}
		pair := func(name string) {
			t.Helper()
			laptop.cli.confirm(t, ctx, "Send the run transcript to", "harness", "mentor", userBot11Mentor, "--agent="+name)
		}

		// nobody paired this one: it repeats itself, is told so, and that is all
		const missing, stuck = "crates.txt", "Repeated calls to read"
		alone := laptop.open(ctx, t, "sam-alone", userBot11Worker)
		read := func(id string) *computetest.ScriptedTurn {
			return calls(userBot9Call(t, id, "read", map[string]any{"path": missing}))
		}
		prompt := sam.canary("How many crates did we count?")
		sam.script(t, userBot11Prompted(alone, prompt, read("read-1")), userBot11After(alone, "read-1", read("read-2")), userBot11After(alone, "read-2", read("read-3")),
			userBot11Said(alone.told(stuck, &computetest.ScriptedTurn{}), "Nobody wrote the count down."))
		from := alone.prompt(t, prompt)
		events := alone.settled(t, from)
		if stages := userBot9Loops(t, events, from, "read"); !slices.Equal(stages, []string{"note"}) {
			t.Fatalf("the unpaired run's loops went through %v", stages)
		}
		checkUserBot11Consults(t, events[from:], 0, 0)
		if sam.offersMentor(t, alone) || len(sam.calls(alone.Run().Id(), userBot11Mentor)) != 0 {
			t.Fatal("an agent nobody paired could ask a mentor")
		}
		alone.finish(t)

		// four questions and the delivery consult are the five, so the fifth question is refused
		pair("sam-asks")
		asks := laptop.open(ctx, t, "sam-asks", userBot11Worker)
		const questions = 5
		prompt = sam.canary("How should we stack the crates?")
		turns := []*computetest.ScriptedTurn{userBot11Prompted(asks, prompt, ask("ask-1", "Is layer 1 stable?"))}
		advice := []string{}
		for index := 1; index <= questions; index++ {
			next := userBot11Said(&computetest.ScriptedTurn{}, "Stack them crosswise.")
			if index < questions {
				next = ask(fmt.Sprintf("ask-%d", index+1), fmt.Sprintf("Is layer %d stable?", index+1))
				advice = append(advice, sam.canary(fmt.Sprintf("Turn layer %d by a quarter.", index)))
				turns = append(turns, userBot11Advice(userBot11Mentor, advice[index-1], nil))
			}
			turns = append(turns, userBot11After(asks, fmt.Sprintf("ask-%d", index), next))
		}
		sam.script(t, append(turns, userBot11Advice(userBot11Mentor, "PASS", nil))...)
		from = asks.prompt(t, prompt)
		events = asks.settled(t, from)
		for index, text := range advice {
			if call := userParCallOf(t, events, from, fmt.Sprintf("ask-%d", index+1)); call.failed || call.text != "[Mentor "+userBot11Mentor+"]\n"+text+"\n[/Mentor]" {
				t.Fatalf("question %d was answered %q, failed %t", index+1, call.text, call.failed)
			}
		}
		if call := userParCallOf(t, events, from, fmt.Sprintf("ask-%d", questions)); !call.failed || !strings.Contains(call.text, "the mentor consult limit has been reached") {
			t.Fatalf("the question past the cap was answered %q", call.text)
		}
		if asked := sam.consults(t, asks, userBot11Mentor); len(asked) != questions || !userBot9Holds(asked[0], "Is layer 1 stable?") || !userBot9Holds(asked[questions-1], "Stack them crosswise.") {
			t.Fatalf("the mentor was asked %d times, want %d with the last at delivery", len(asked), questions)
		}
		if consults, charged := par17Meter(t, &parDeskEvents{seen: events[from:]}); consults != questions || charged != questions*userBot11MentorCharge {
			t.Fatalf("the meter's mentor line shows %d consults at %d nano-USD", consults, charged)
		}
		sam.checkSigned(ctx, t, laptop, asks, userBot11Mentor, questions, false)
		asks.finish(t)

		// one consult's worst case is over half of this budget, so only the one at delivery is made
		pair("sam-thrifty")
		worst := uint64(200*1024+4096) * uint64(userBot11Prices[userBot11Mentor]) / 1_000_000
		budget := &sidecar.HarnessBudget{RunNanoUsd: 1_500_000_000}
		if budget.RunNanoUsd < worst || 2*worst <= budget.RunNanoUsd {
			t.Fatalf("a budget of %d nano-USD holds no single consult of %d", budget.RunNanoUsd, worst)
		}
		thrifty := laptop.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-thrifty", Model: userBot11Worker, Budget: budget})
		prompt = sam.canary("How should we label the crates?")
		sam.script(t, userBot11Prompted(thrifty, prompt, ask("ask-thrifty", "Is one label enough?")),
			userBot11After(thrifty, "ask-thrifty", userBot11Said(&computetest.ScriptedTurn{}, "Label two sides.")), userBot11Advice(userBot11Mentor, "PASS", nil))
		from = thrifty.prompt(t, prompt)
		events = thrifty.settled(t, from)
		if call := userParCallOf(t, events, from, "ask-thrifty"); !call.failed || !strings.Contains(call.text, "the remaining budget is reserved for delivery") {
			t.Fatalf("a question past the budget was answered %q", call.text)
		}
		checkUserBot11Consults(t, events[from:], 0, 1)
		thrifty.finish(t)
		if sam.desk.stock.chaos {
			sam.desk.outage(ctx, t, laptop.source(ctx, t, map[string]string{"notes.md": sam.desk.canary("the crates we counted") + "\n"}), "notes.md")
		}
	})
}
