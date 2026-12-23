//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-6: what the bench's search spends. The bench has an ordinary network of its own, whose lot is the family's cap for
// a release. The family's pack has spent $300 of it. The search then takes its round, and each session and each run is a
// paid call of the bench's device through the broker, so the ledger's charges, not the test's script, are what its report
// is held to. The fake provider scripts each answer. The bench host and its probes' enclaves are HIMP-1's.
package sidecare2e

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/search"
)

// The case's money, its models and the bench's prompt before and after a session's edit.
const (
	himp6Dollar   = 1_000_000_000
	himp6Cap      = 1000 * himp6Dollar
	himp6PackCost = 300 * himp6Dollar
	himp6Session  = 12 * himp6Dollar
	himp6Run      = himp6Dollar / 2

	himp6Frontier = "fixture-frontier"
	himp6Window   = 128 * 1024
	himp6MaxOut   = 64 * 1024
	himp6Rounds   = 3
	himp6Prompt   = "prompt.txt"
	himp6Base     = "Read the task and change one file, then say that it is done."
	himp6Better   = "Read the task, change one file, run the check."
	// text of the bench's own that no server may show
	himp6Canary = "himp6-synthetic-trajectory-canary"
)

// A model's prices in nano-USD for a million tokens, and the usage that makes one call cost what the case names.
type himp6Price struct {
	input, output int64
	usage         computetest.FakeInferenceUsage
}

// The two prices, and the family the search is for.
var (
	// $3 of input and $9 of output make a session's $12
	himp6SessionPrice = himp6Price{input: 30 * himp6Dollar, output: 150 * himp6Dollar, usage: computetest.FakeInferenceUsage{InputTokens: 100_000, OutputTokens: 60_000}}
	// $0.20 of input and $0.30 of output make a run's $0.50
	himp6RunPrice = himp6Price{input: 2 * himp6Dollar, output: 10 * himp6Dollar, usage: computetest.FakeInferenceUsage{InputTokens: 100_000, OutputTokens: 30_000}}
	himp6Family   = []string{directFixtureModelPart, directFixtureOther}
	// of the 50 tasks: those both models fail every time, those they split on, and by them the order of the round
	himp6Failing = []int{3, 8, 17, 22, 31, 40}
	himp6Split   = []int{1, 5, 12, 19, 26, 33, 44, 49}
	himp6InTurn  = []int{0, 2}
)

// What one call of model costs.
func himp6PriceOf(model string) himp6Price {
	if model == himp6Frontier {
		return himp6SessionPrice
	}
	return himp6RunPrice
}

// The family's two models and the frontier model that proposes, at the case's prices.
func himp6Extension() *directComputeExtension {
	return &directComputeExtension{
		balanceMicroUsd: 2 * himp6Cap / 1000,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Models = append(args.Models, &computetest.FakeInferenceModel{ModelId: himp6Frontier, ZeroRetention: true})
			for _, model := range args.Models {
				price := himp6PriceOf(model.ModelId)
				model.ContextWindow, model.MaxOutput = himp6Window, himp6MaxOut
				model.InputMicroUsdPerMillion, model.OutputMicroUsdPerMillion = price.input/1000, price.output/1000
			}
		},
		catalog: func(model *protocol.InferCatalogModel) {
			price := himp6PriceOf(model.Model)
			model.ContextWindow, model.MaxOutput, model.Tools = himp6Window, himp6MaxOut, true
			model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion = price.input, price.output
		},
		// the bench's own machine may spend the family's cap in a day, past a person's default budgets
		device: func(settings *sidecar.SidecarSettings) {
			settings.Budget.DeviceDayNanoUsd, settings.Budget.DeviceMonthNanoUsd, settings.Budget.DeviceCeilingDayNanoUsd = himp6Cap, himp6Cap, himp6Cap
		},
	}
}

// The bench's signer of a candidate's manifest, which no released build trusts.
type himp6Authority struct{}

// See the search's Authority.
func (self himp6Authority) Sign(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
	mac := hmac.New(sha256.New, []byte("synthetic himp-6 bench authority"))
	mac.Write(digest[:])
	return mac.Sum(nil), ctx.Err()
}

// See the search's Authority.
func (self himp6Authority) Verify(ctx context.Context, digest [sha256.Size]byte, signature []byte) bool {
	expected, err := self.Sign(ctx, digest)
	return err == nil && hmac.Equal(signature, expected)
}

// The bench's runner on its own device. Its meter is the broker's charge for each call.
type himp6Bench struct {
	plans    *userPlanWorld
	device   *userPlanDevice
	app      *sdk.Sidecar
	stage    *harnessbench.Stage
	sessions []search.Session
	probes   []search.Probe
	runs     int
}

// One paid call of the bench: what the model answered, and what the broker charged for it.
func (self *himp6Bench) call(ctx context.Context, model string, messages []*sidecar.InferMessage, answer string) (string, uint64, error) {
	price := himp6PriceOf(model)
	usage := price.usage
	self.plans.provider.Script(&computetest.FakeInferenceTurn{Deltas: []string{answer}, Usage: &usage})
	events, err := self.device.infer.Router.Infer(ctx, &sidecar.InferRequest{Model: himp6Name(model), Messages: messages})
	result := readDirectAnswer(ctx, events, err)
	switch {
	case result.err != nil:
		return "", 0, fmt.Errorf("a call of %s: %w", model, result.err)
	case result.usage == nil || result.usage.ChargeUnknown():
		return "", 0, fmt.Errorf("the broker named no charge for a call of %s: %s", model, result)
	}
	return result.text, result.usage.ChargeNanoUsd, nil
}

// A model's name in the device's catalog.
func himp6Name(model string) string {
	return "engy-" + model + "-off"
}

// The text of one task's base run or probe.
func himp6Trajectory(taskId string, passed bool) string {
	if passed {
		return "The run of " + taskId + " finished with its check. " + himp6Canary
	}
	return "The run of " + taskId + " stopped before its check. " + himp6Canary
}

// One run of a task by a model of the family under the prompt it is given.
func (self *himp6Bench) run(ctx context.Context, taskId, prompt string, passed bool) (string, uint64, error) {
	model := himp6Family[self.runs%len(himp6Family)]
	self.runs++
	return self.call(ctx, model, []*sidecar.InferMessage{
		{Role: sidecar.InferRoleSystem, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: prompt}}},
		{Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: "Do the bench's task " + taskId + "."}}},
	}, himp6Trajectory(taskId, passed))
}

// A proposer's or the composer's session: a call of the frontier model, which cites the base run it read.
func (self *himp6Bench) Draft(ctx context.Context, session search.Session) (search.Proposal, error) {
	self.sessions = append(self.sessions, session)
	request, err := session.Request()
	if err != nil {
		return search.Proposal{}, err
	}
	if request.Model != himp6Name(himp6Frontier) || len(request.Tools) != 0 {
		return search.Proposal{}, fmt.Errorf("a session asks %s with %d tools", request.Model, len(request.Tools))
	}
	text := himp6Better
	if session.Scope == search.Domain {
		text = "Read the task, then change one file."
	}
	answer, err := json.Marshal(struct {
		Edits               []harnessbench.ImprovementEdit
		Source, Observation string
	}{
		Edits: []harnessbench.ImprovementEdit{{File: himp6Prompt, Text: text}}, Source: "base/trajectory", Observation: himp6Canary,
	})
	if err != nil {
		return search.Proposal{}, err
	}
	said, spent, err := self.call(ctx, himp6Frontier, request.Messages, string(answer))
	if err != nil {
		return search.Proposal{}, err
	}
	return session.Decode([]byte(said), spent)
}

// A candidate's probe: a run of its task under the signed manifest's prompt.
func (self *himp6Bench) Probe(ctx context.Context, probe search.Probe) (search.Observation, error) {
	self.probes = append(self.probes, probe)
	if !probe.Verify(ctx, himp6Authority{}) || probe.Mode != sidecar.EnclaveEgressNone {
		return search.Observation{}, errors.New("a probe the bench did not sign")
	}
	text, spent, err := self.run(ctx, probe.TaskId, probe.Manifest[himp6Prompt], true)
	return search.Observation{
		EnclaveId: sidecar.NewId().String(), Passed: true, SpentNanoUsd: spent,
		Evidence: []harnessbench.EvidenceFile{{Step: "probe", Path: probe.Id + "/trajectory", Text: text}},
	}, err
}

// What the family's two models made of each of the 50 tasks, three rounds each: 14 of them fail or split unless passed.
func (self *himp6Bench) record(passed bool) []harnessbench.ImprovementTask {
	tasks := []harnessbench.ImprovementTask{}
	for index, id := range self.stage.TaskIds() {
		task := harnessbench.ImprovementTask{TaskId: id, Rounds: himp6Rounds * len(himp6Family), Passed: himp6Rounds * len(himp6Family)}
		switch {
		case passed:
		case slices.Contains(himp6Failing, index):
			task.Passed = 0
		case slices.Contains(himp6Split, index):
			// one of the two models fails it each time
			task.Passed = himp6Rounds
		}
		tasks = append(tasks, task)
	}
	return tasks
}

// The bench's pass at a family with alreadySpent of its cap gone.
func (self *himp6Bench) pass(t testing.TB, id string, alreadySpent uint64) *search.Pass {
	t.Helper()
	reserve := []string{}
	for index := range 20 {
		reserve = append(reserve, fmt.Sprintf("reserve-%02d", index))
	}
	wire, err := harnessbench.NewEvidenceTripwire([]harnessbench.EvidenceChecker{{
		HiddenPaths: []string{"private/answer.go"}, Keys: []string{"synthetic himp-6 answer key"}, VerdictLines: []string{"synthetic himp-6 verdict"},
	}}, reserve)
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]string{"rules": "An approval waits for a person."}
	return &search.Pass{
		Id: id, Frontier: himp6Name(himp6Frontier), Authority: himp6Authority{}, Executor: self, Tripwire: wire,
		Surface: &harnessbench.ImprovementSurface{
			Pinned: pinned, ReleaseHash: harnessbench.PinnedSurfaceHash(pinned),
			Editable: map[string]harnessbench.ImprovementPart{himp6Prompt: {Role: harnessbench.ImprovementStrongPrompt}},
			Base:     map[string]string{himp6Prompt: himp6Base},
		},
		Prices: harnessbench.ImprovementPrices{CapNanoUsd: himp6Cap, AlreadySpentNanoUsd: alreadySpent, SessionNanoUsd: himp6Session, RunNanoUsd: himp6Run},
	}
}

// Runs the round's base for each task the cap has room for, then the round.
func (self *himp6Bench) search(ctx context.Context, t testing.TB, pass *search.Pass, tasks []harnessbench.ImprovementTask) *search.Report {
	t.Helper()
	plan, err := harnessbench.PlanImprovement(tasks, pass.Prices)
	if err != nil {
		t.Fatal(err)
	}
	fixtures := []search.Fixture{}
	for _, task := range tasks {
		fixture := search.Fixture{Task: task}
		if slices.Contains(plan.Tasks, task) {
			text, spent, err := self.run(ctx, task.TaskId, himp6Base, false)
			if err != nil {
				t.Fatalf("the base run of %s: %v", task.TaskId, err)
			}
			fixture.BaseNanoUsd, fixture.Base = spent, []harnessbench.EvidenceFile{{Step: "base", Path: "base/trajectory", Text: text}}
		}
		fixtures = append(fixtures, fixture)
	}
	report, err := pass.Run(ctx, fixtures)
	if err != nil {
		t.Fatalf("the search %s: %v", pass.Id, err)
	}
	return report
}

// What the ledger charged the bench for each model's calls, each call once.
func (self *himp6Bench) charged(ctx context.Context, t testing.TB) (counts map[string]int, spent map[string]uint64) {
	t.Helper()
	networkId := self.device.Sidecar().Identity().NetworkId
	userRecoveryWait(ctx, t, "the bench's holds to settle", func() (bool, error) {
		balance, err := self.plans.client(self.device.T3Device).Balance(ctx)
		return err == nil && balance.HeldNanoUsd == 0, err
	})
	for self.plans.bookNetworks(ctx, networkId) != 0 {
	}
	counts, spent = map[string]int{}, map[string]uint64{}
	for _, charge := range self.plans.chargesByOperation(ctx, self.device.T3Device) {
		model := strings.TrimPrefix(charge.CatalogId, "engy-")
		counts[model]++
		spent[model] += uint64(charge.AmountNanoUsd)
	}
	return counts, spent
}

// What is left of the bench's lot, which the family's cap filled.
func (self *himp6Bench) left(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	balance, err := self.plans.client(self.device.T3Device).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(balance.BalanceNanoUsd)
}

// The bench's catalog prices each model as the case does, and a search changes nothing in it.
func (self *himp6Bench) catalog(t testing.TB) string {
	t.Helper()
	raw, err := self.app.Models().Catalog()
	listing := userReviewJson[sidecar.InferModelsListing](t, raw, err)
	for _, model := range append([]string{himp6Frontier}, himp6Family...) {
		index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == himp6Name(model) })
		if index < 0 {
			t.Fatalf("the bench's app does not list %s: %s", model, raw)
		}
		remote, price := listing.Entries[index].Remote, himp6PriceOf(model)
		cost := (remote.InputNanoUsdPerMillion*int64(price.usage.InputTokens) + remote.OutputNanoUsdPerMillion*int64(price.usage.OutputTokens)) / 1_000_000
		if want := map[bool]int64{true: himp6Session, false: himp6Run}[model == himp6Frontier]; cost != want {
			t.Errorf("at the listed prices a call of %s costs %d, want %d", model, cost, want)
		}
	}
	// the list's entries alone: its read time moves
	entries, err := json.Marshal(listing.Entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(entries)
}

// Steps 1 to 3 as the report tells them, and the Holds.
func (self *himp6Bench) checkReport(t testing.TB, report *search.Report) {
	t.Helper()
	plan := report.Plan
	if plan.AdmissionRuns != 120 || plan.ReservedNanoUsd != 60*himp6Dollar || plan.Stop != "family budget" {
		t.Errorf("the search set aside %+v", plan)
	}
	ids, order := self.stage.TaskIds(), slices.Concat(himp6Failing, himp6Split, himp6InTurn)
	if len(report.Tasks) != len(order) {
		t.Fatalf("the search took %d tasks, want %d", len(report.Tasks), len(order))
	}
	sessions, runs, spent := 0, 0, uint64(0)
	seen := map[string]bool{}
	for index, task := range report.Tasks {
		if task.TaskId != ids[order[index]] || task.Stop != "" {
			t.Errorf("task %d of the round is %s (%q), want %s", index+1, task.TaskId, task.Stop, ids[order[index]])
		}
		// one round: the two proposers, then the composer, once each
		scopes := []search.Scope{}
		runs, spent = runs+1, spent+himp6Run
		for _, entry := range task.Entries {
			scopes = append(scopes, entry.Scope)
			if seen[entry.SessionId] || len(entry.Proposals) != 1 || entry.Proposals[0].SpentNanoUsd != himp6Session || entry.Refusal != "" || entry.Probe == nil || entry.Probe.SpentNanoUsd != himp6Run {
				t.Fatalf("the session %s of %s: %+v", entry.SessionId, task.TaskId, entry)
			}
			seen[entry.SessionId] = true
			sessions, runs, spent = sessions+1, runs+1, spent+entry.Proposals[0].SpentNanoUsd+entry.Probe.SpentNanoUsd
		}
		if !slices.Equal(scopes, []search.Scope{search.Procedure, search.Domain, search.Compose}) {
			t.Errorf("%s had the sessions %v", task.TaskId, scopes)
		}
		if index+1 == len(himp6Failing)+len(himp6Split) && (sessions != 42 || runs != 56 || spent != 532*himp6Dollar) {
			t.Errorf("the 14 tasks took %d sessions and %d runs at %d", sessions, runs, spent)
		}
	}
	const left = 32 * himp6Dollar
	if report.Sessions != 48 || report.Runs != 64 || report.ProtocolNanoUsd != 576*himp6Dollar || report.RunNanoUsd != 32*himp6Dollar || report.LeftNanoUsd != left {
		t.Errorf("the report gives %d sessions at %d, %d runs at %d and %d left", report.Sessions, report.ProtocolNanoUsd, report.Runs, report.RunNanoUsd, report.LeftNanoUsd)
	}
	if sessions != report.Sessions || runs != report.Runs || spent != report.ProtocolNanoUsd+report.RunNanoUsd {
		t.Errorf("the tasks' records hold %d sessions and %d runs at %d, not the report's", sessions, runs, spent)
	}
	if next := uint64(3*himp6Session + 4*himp6Run); next <= report.LeftNanoUsd {
		t.Errorf("the search stopped with %d left, room for a task of %d", report.LeftNanoUsd, next)
	}
	if report.Change == nil || !slices.Equal(report.Change.Edits, []harnessbench.ImprovementEdit{{File: himp6Prompt, Text: himp6Better}}) || report.Measurement != nil {
		t.Errorf("the round's candidate: %+v", report.Change)
	}
	if len(self.sessions) != report.Sessions || len(self.probes) != report.Probes || report.Probes != report.Sessions {
		t.Errorf("the bench ran %d sessions and %d probes, the report says %d and %d", len(self.sessions), len(self.probes), report.Sessions, report.Probes)
	}
}

// HIMP-6's steps, its Holds and its Also line.
func testHimp6(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "HIMP-6", 1, "default")
	closing := openParClose(t, "HIMP-6", "the case holds each charge of the ledger and what is left of the cap to the search's report, to the nano-dollar",
		"the bench's search signs nothing, and its report is held to the ledger")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM13b, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
		if err != nil || len(stage.Tasks) != 50 {
			t.Fatalf("stage the bench's 50 tasks: %+v, %v", stage, err)
		}
		plans := newUserPlanWorld(t, ctx, newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, himp6Extension()))
		device := plans.enrollAlone(t, ctx, "bench-search", 1, nil).devices[0]
		networkId := device.Sidecar().Identity().NetworkId
		plans.paidLot(ctx, networkId, himp6Cap)
		plans.ledger.setBudget(networkId, &computemodel.ComputeBudgetLine{
			SubjectId: networkId, Budget: "family", Period: computemodel.ComputeBudgetPeriodMonth, CapNanoUsd: himp6Cap,
		})
		bench := &himp6Bench{plans: plans, device: device, app: device.app(t, ctx), stage: stage}
		acknowledgeUserModel9(t, ctx, device.terminal(t, ctx, executable))
		hearCaseApp(t, bench.app)
		listed := bench.catalog(t)
		closing.Screens().Showed("laptop", "the app's catalog", listed)
		closing.Screens().Says("laptop", "the app's catalog", himp6Name(himp6Family[0]), himp6Name(himp6Family[1]))
		closing.Plant(closing.currentCapture(), "a trajectory of the bench", himp6Canary)
		closing.settings.Privacy.UnshownKindReasons["a trajectory of the bench"] = "the search's report names tasks, sessions and spend, and no app shows a trajectory"

		// the pack's own sessions spent $300 of the cap before the search
		for range himp6PackCost / himp6Session {
			if _, _, err := bench.call(ctx, himp6Frontier, []*sidecar.InferMessage{
				{Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: "Write the family's pack."}}},
			}, "A pack."); err != nil {
				t.Fatal(err)
			}
		}
		packs, spent := bench.charged(ctx, t)
		if packs[himp6Frontier] != 25 || spent[himp6Frontier] != himp6PackCost || len(packs) != 1 {
			t.Fatalf("the pack's sessions were charged %v at %v", packs, spent)
		}

		pass := bench.pass(t, "himp6-round", spent[himp6Frontier])
		report := bench.search(ctx, t, pass, bench.record(false))
		bench.checkReport(t, report)
		// the ledger holds the same: each session and run charged once, and admission's $60 beside what the report calls left
		counts, charges := bench.charged(ctx, t)
		if counts[himp6Frontier] != 25+48 || charges[himp6Frontier] != himp6PackCost+report.ProtocolNanoUsd {
			t.Errorf("the ledger charged %d calls of the frontier model at %d", counts[himp6Frontier], charges[himp6Frontier])
		}
		if counts[himp6Family[0]]+counts[himp6Family[1]] != report.Runs || charges[himp6Family[0]]+charges[himp6Family[1]] != report.RunNanoUsd {
			t.Errorf("the ledger charged the family's models %v at %v", counts, charges)
		}
		if left := bench.left(ctx, t); left != report.LeftNanoUsd+report.Plan.ReservedNanoUsd {
			t.Errorf("the ledger has %d left, the report %d beside %d set aside", left, report.LeftNanoUsd, report.Plan.ReservedNanoUsd)
		}
		qualification.at(t, ctx, plans, 0, device)

		// a second round finds no room for a task after admission's share, and a model that fails or splits on nothing gets
		// no search: neither makes a call
		calls, held := len(plans.provider.Calls()), bench.left(ctx, t)
		for _, none := range []struct {
			id, stop string
			passed   bool
		}{{id: "himp6-second", stop: "family budget"}, {id: "himp6-passed", stop: "all tasks passed", passed: true}} {
			again := bench.search(ctx, t, bench.pass(t, none.id, himp6Cap-held), bench.record(none.passed))
			if again.Plan.Stop != none.stop || len(again.Tasks) != 0 || again.Sessions != 0 || again.Runs != 0 || again.ProtocolNanoUsd != 0 || again.RunNanoUsd != 0 || again.LeftNanoUsd != held {
				t.Errorf("%s: %+v under %+v", none.id, again, again.Plan)
			}
		}
		if count := len(plans.provider.Calls()); count != calls || bench.left(ctx, t) != held {
			t.Errorf("a search with nothing to do made %d calls", count-calls)
		}
		// a round's candidate is no release: the models' list is as it was
		if after := bench.catalog(t); after != listed {
			t.Errorf("the search changed the catalog:\n%s\n%s", listed, after)
		}
		if refusals := plans.provider.Refusals(); len(refusals) != 0 {
			t.Errorf("the provider refused %d requests: %+v", len(refusals), refusals[0])
		}
		if plans.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Error("the broker logged nothing to read")
		}
		plans.serviceLog.Forbid("a trajectory of the bench", []byte(himp6Canary))
		if findings := plans.serviceLog.Scan(); len(findings) != 0 {
			t.Errorf("the broker's log shows the bench's text: %v", findings)
		}
		closing.finish(ctx, t)
		if !t.Failed() {
			qualification.complete()
		}
	})
}
