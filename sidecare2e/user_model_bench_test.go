//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-10: what URnetwork's bench decides about three models, and what a person then gets of it. The bench's own rules
// decide from its runs' rows, which three scripted models give; the decisions are signed into the compute policy, and a
// person's device verifies it, lists the models and runs one. The bench host itself, with its task fixtures, lives in a
// private repository that is not written yet, so no row here comes from a Harness run. user_model_probe_test.go holds the
// probe that comes before a measurement.
package sidecare2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userModel10Strong = directFixtureOther
	userModel10Near   = "fixture-near"
	userModel10Weak   = directFixtureModelPart
	userModel10Window = 16 * 1024
	userModel10MaxOut = 500
	userModel10Day    = "2026-12-21"
	// A build under test carries no release of its own to pin.
	userModel10Harness  = "sidecar-fixture-r1"
	userModel10Workflow = "Read the whole task, change one file, then check it."
	userModel10Pack     = `{"effort":"off","workflow":"` + userModel10Workflow + `","examples":["Rename a field: read it, edit it, run the check.","Fix a total: find the sum, correct it, run the check."]}`
	userModel10Cost     = 40_000_000
)

// The bench's tasks and what the scripted models make of each: whether one passes task index in round, at a strength.
type userModel10Bench struct {
	stage *harnessbench.Stage
	runs  uint64
	asked []harnessbench.PairRequest
}

// The pins of one model's measurement at one serving.
func userModel10Pins(model, quantization string) harnessbench.Provenance {
	return harnessbench.Provenance{
		Serving: harnessbench.ServingPin{Provider: "engy", Quantization: quantization}, HarnessVersion: userModel10Harness,
		Model: "engy-" + model + "-off", ModelVersion: model + "-r1", FixtureVersion: "bench-fixtures-r1",
		Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered,
	}
}

// Every task's validity runs, as they must come out.
func (self *userModel10Bench) controls() []harnessbench.TaskControl {
	controls := []harnessbench.TaskControl{}
	for _, id := range self.stage.TaskIds() {
		controls = append(controls,
			harnessbench.TaskControl{TaskId: id, FixtureVersion: "bench-fixtures-r1", Verdict: harnessbench.CheckerFail},
			harnessbench.TaskControl{TaskId: id, Oracle: true, FixtureVersion: "bench-fixtures-r1", Verdict: harnessbench.CheckerPass})
	}
	return controls
}

// One run's row on the bench: a fresh run id, the task's own profile and limit, and the model's verdict and cost.
func (self *userModel10Bench) run(taskId string, limit harnessbench.RunLimit, passed bool, cost uint64) harnessbench.TaskRun {
	self.runs++
	row := harnessbench.TaskRun{TaskId: taskId, Checker: harnessbench.CheckerFail, Record: harnessbench.RecordClean, AppliedLimit: limit, ChargeNanoUsd: &cost}
	binary.BigEndian.PutUint64(row.RunId[8:], self.runs)
	if task, staged := self.stage.Task(taskId); staged {
		row.Profile, row.BashEnabled = task.Profile, task.BashEnabled
	}
	if passed {
		row.Checker = harnessbench.CheckerPass
	}
	turns, elapsed := 4, 30*time.Second
	row.Turns, row.Elapsed = &turns, &elapsed
	return row
}

// Runs a scripted model as many times as the bench asks. A weak harness costs a quarter less.
func (self *userModel10Bench) compare(ctx context.Context, model string, passes func(task, round int, weak bool) bool) (harnessbench.PairedComparison, error) {
	self.asked = nil
	return harnessbench.RunPairs(ctx, userModel10Pins(model, "fp8"), self.controls(), self.rounds(passes))
}

// The rounds the bench asks for, of a model that passes as passes says.
func (self *userModel10Bench) rounds(passes func(task, round int, weak bool) bool) harnessbench.PairRunner {
	return func(ctx context.Context, request harnessbench.PairRequest) ([]harnessbench.Round, error) {
		self.asked = append(self.asked, request)
		rounds := []harnessbench.Round{}
		for number := request.FirstRound; number < request.FirstRound+request.RoundCount; number++ {
			for _, strength := range []harnessbench.Strength{harnessbench.StrengthStrong, harnessbench.StrengthWeak} {
				weak, cost := strength == harnessbench.StrengthWeak, uint64(userModel10Cost)
				if weak {
					cost -= userModel10Cost / 4
				}
				round := harnessbench.Round{Number: number, Strength: strength, Provenance: request.Provenance}
				for index, task := range self.stage.Tasks {
					round.Tasks = append(round.Tasks, self.run(task.TaskId, task.Limit, passes(index, number, weak), cost))
				}
				rounds = append(rounds, round)
			}
		}
		return rounds, ctx.Err()
	}
}

// One calibration or held-out run, whose useful share is all of a passing run's work.
func (self *userModel10Bench) observe(request harnessbench.CalibrationRequest, passed bool) harnessbench.CalibrationObservation {
	observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: userModel10Cost, Run: self.run(request.TaskId, request.Limit, passed, userModel10Cost)}
	if passed {
		observation.UsefulNanoUsd, observation.UsefulTime = userModel10Cost, *observation.Run.Elapsed
	}
	return observation
}

// The bench measures three models, settles two and leaves the third at its default; a pack for the weak one ships and an
// edit format that gains nothing does not. A person's catalog shows only what was measured, and the pack reaches the
// weak model's runs.
func TestE2eUserModel10(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-10", 1, "default")
	closing := newUserModelClose(t, "MODEL-10", "the bench's runs are the case's own figures, and the case reads that Dana's one call went to the weak model with its pack", userModelSaved)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
		if err != nil || stage.PartialPreflight() {
			t.Fatalf("stage the bench's tasks: %v", err)
		}
		bench := &userModel10Bench{stage: stage}
		count := len(stage.Tasks)

		// A task that passes with no agent, or fails its own oracle, stops the bench before a model runs.
		for _, oracle := range []bool{false, true} {
			controls := bench.controls()
			index := slices.IndexFunc(controls, func(control harnessbench.TaskControl) bool { return control.Oracle == oracle })
			controls[index].Verdict = map[bool]harnessbench.CheckerVerdict{false: harnessbench.CheckerPass, true: harnessbench.CheckerFail}[oracle]
			ran := false
			if _, err := harnessbench.RunPairs(ctx, userModel10Pins(userModel10Weak, "fp8"), controls, func(context.Context, harnessbench.PairRequest) ([]harnessbench.Round, error) {
				ran = true
				return nil, nil
			}); err == nil || ran {
				t.Fatalf("the bench went on past an invalid task (oracle %t): %v", oracle, err)
			}
		}

		// The strong model: about 5 points better in a weak harness, and cheaper there.
		strong, err := bench.compare(ctx, userModel10Strong, func(task, round int, weak bool) bool { return weak || task >= 4 || round%3 != 1 })
		if err != nil {
			t.Fatal(err)
		}
		report, reported := strong.Report()
		strength, measured := strong.Selection(false)
		if !reported || strength != harnessbench.StrengthWeak || !measured || strong.NextRound() != 0 || len(bench.asked) != 1 || bench.asked[0].RoundCount != 3 ||
			report.RoundCount != 3 || 100*report.Interval.Difference < 4*report.Interval.Denominator || 100*report.Interval.Difference > 6*report.Interval.Denominator ||
			100*report.Interval.Lower <= -3*report.Interval.Denominator || !report.ComparableCost {
			t.Fatalf("the strong model: %s, measured %t after %v: %+v", strength, measured, bench.asked, report)
		}
		// The report names pass^3, the cost of a solved task and results by size, at both strengths.
		if report.WeakTasks.Pass3 != (harnessbench.PairedPassCount{Passed: count, Total: count}) || report.StrongTasks.Pass3.Passed != count-4 ||
			report.Weak.TotalChargeNanoUsd/uint64(report.Weak.PassedRunCount) >= report.Strong.TotalChargeNanoUsd/uint64(report.Strong.PassedRunCount) ||
			report.WeakTasks.Small.Total+report.WeakTasks.Medium.Total+report.WeakTasks.Large.Total != 3*count ||
			report.WeakTasks.Small.Total == 0 || report.WeakTasks.Medium.Total == 0 || report.WeakTasks.Large.Total == 0 {
			t.Fatalf("the strong model's report: %+v", report)
		}
		// The model near the line: three more rounds, one at a time, and still undecided.
		near, err := bench.compare(ctx, userModel10Near, func(task, _ int, weak bool) bool {
			return task >= 7 || (weak && task < 3) || (!weak && task >= 3)
		})
		if err != nil {
			t.Fatal(err)
		}
		if strength, measured := near.Selection(false); strength != harnessbench.StrengthStrong || measured || near.NextRound() != 0 || len(bench.asked) != 4 {
			t.Fatalf("the model near the line: %s, measured %t after %+v", strength, measured, bench.asked)
		}
		for index, request := range bench.asked[1:] {
			if request.FirstRound != 4+index || request.RoundCount != 1 {
				t.Fatalf("the bench asked for %+v past the third round", bench.asked)
			}
		}
		// The weak model: far better in a strong harness.
		weak, err := bench.compare(ctx, userModel10Weak, func(task, _ int, weak bool) bool { return !weak || task%3 != 0 })
		if err != nil {
			t.Fatal(err)
		}
		if strength, measured := weak.Selection(false); strength != harnessbench.StrengthStrong || !measured || len(bench.asked) != 1 {
			t.Fatalf("the weak model: %s, measured %t after %v", strength, measured, bench.asked)
		}

		// The weak model's pack and edit format run on tasks held out of everything that made them.
		pins := userModel10Pins(userModel10Weak, "fp8")
		calibrated, err := harnessbench.CalibrateModel(ctx, pins, harnessbench.StrengthStrong, []string{"off"}, func(_ context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
			return bench.observe(request, true), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		training, held := []string{}, map[string]bool{}
		trial := func(gain bool) func(context.Context, harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
			return func(_ context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
				held[request.Trial.TaskId] = true
				solved := slices.Index(stage.TaskIds(), request.Trial.TaskId)%2 == 0
				return bench.observe(request.Trial, solved || (gain && request.Enabled)), nil
			}
		}
		pack, err := harnessbench.NewTeacherRelease("fixture", userModel10Harness, nil).Measure(ctx, calibrated, "teacher_pack",
			func(_ context.Context, request harnessbench.TeacherRequest) (harnessbench.TeacherCandidate, error) {
				training = request.TrainingIds
				return harnessbench.TeacherCandidate{Content: userModel10Pack, CostNanoUsd: userModel10Cost}, nil
			}, func(ctx context.Context, request harnessbench.SettingRequest, content string) (harnessbench.CalibrationObservation, error) {
				if (content == userModel10Pack) != request.Enabled {
					return harnessbench.CalibrationObservation{}, errors.New("the arms did not differ by the pack alone")
				}
				return trial(true)(ctx, request)
			})
		if err != nil {
			t.Fatal(err)
		}
		if pack.Content != userModel10Pack || !pack.Decision.Measured || !pack.Decision.Enabled || pack.Decision.GoodputLower <= 0 {
			t.Fatalf("the pack's held-out result: %+v", pack.Decision)
		}
		format, err := calibrated.MeasureSetting(ctx, "edit_format", false, trial(false))
		if err != nil {
			t.Fatal(err)
		}
		if format.Enabled || format.On.Passed != format.Off.Passed {
			t.Fatalf("the edit format's held-out result: %+v", format)
		}
		if len(training) == 0 || len(held) == 0 || len(training)+len(held) != count || slices.ContainsFunc(training, func(id string) bool { return held[id] }) {
			t.Fatalf("%d tasks taught and %d were held out of %d", len(training), len(held), count)
		}

		// The decisions ship in the signed policy. Only a measured model says so.
		changes := map[string]func(model *sidecar.ComputePolicyDirectModel){
			userModel10Strong: func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrength(strong.Strength()), true, userModel10Day
			},
			userModel10Near: func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength = sidecar.HarnessStrength(near.Strength())
			},
			userModel10Weak: func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrength(weak.Strength()), true, userModel10Day
				if err := json.Unmarshal([]byte(pack.Content), &model.Amplifiers.TeacherPack); err != nil {
					t.Fatal(err)
				}
				if format.Enabled {
					model.Amplifiers.EditFormat = "apply_patch"
				}
			},
		}
		world.publishUserModel10(t, ctx, changes)

		// A person's device verifies it. Its catalog tells a measured strength from a default one.
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		dana := plans.enrollAlone(t, ctx, "dana-bench", 1, nil)
		laptop := dana.devices[0]
		world.paidLot(ctx, laptop.Sidecar().Identity().NetworkId, directFixtureFunding)
		terminal := laptop.terminal(t, ctx, executable)
		listed := terminal.planRun(t, ctx, "models", "--provider=engy")
		for model, want := range map[string]string{
			userModel10Strong: "harness: weak (measured " + userModel10Day + ")",
			userModel10Near:   "harness: strong (not yet measured)",
			userModel10Weak:   "harness: strong (measured " + userModel10Day + ")",
		} {
			_, entry, found := strings.Cut(listed, "engy-"+model+"-off")
			lines := strings.SplitN(entry, "\n", 3)
			if !found || len(lines) < 2 || strings.TrimSpace(lines[1]) != want {
				t.Fatalf("ur models shows %s without %q:\n%s", model, want, listed)
			}
		}
		app := laptop.app(t, ctx)
		raw, err := app.Models().Catalog()
		if err != nil {
			t.Fatal(err)
		}
		listing := &sidecar.InferModelsListing{}
		if err := json.Unmarshal([]byte(raw), listing); err != nil {
			t.Fatal(err)
		}
		shown := 0
		for _, entry := range listing.Entries {
			switch entry.Name {
			case "engy-" + userModel10Strong + "-off", "engy-" + userModel10Weak + "-off":
				shown++
				if !entry.Signed || !entry.Measured || entry.MeasuredOn != userModel10Day {
					t.Fatalf("the app's measured model: %+v", entry)
				}
			case "engy-" + userModel10Near + "-off":
				shown++
				if entry.Measured || entry.MeasuredOn != "" || entry.HarnessStrength != sidecar.HarnessStrengthStrong {
					t.Fatalf("the app's unmeasured model: %+v", entry)
				}
			}
		}
		if shown != 3 {
			t.Fatalf("the app lists %d of the three models: %s", shown, raw)
		}
		qualification.at(t, ctx, plans, 0, laptop)

		// Dana's own run on the weak model carries the pack, once.
		acknowledgeUserModel9(t, ctx, terminal)
		taught := make(chan string, 1)
		turn := directFixtureTurn()
		turn.OnAccept = func(_ string, body []byte) { taught <- string(body) }
		world.provider.Script(turn)
		runs := bench.runs
		chat := newUserPlanChat(t, ctx, app, laptop, "bench-chat", "engy-"+userModel10Weak+"-off")
		if err := chat.exchange(ctx, "Count the jars.", directFixtureAnswer); err != nil {
			t.Fatal(err)
		}
		requireUserModelRuns(ctx, t, laptop.Sidecar(), userModel10Run(t, laptop, chat.id))
		if body := <-taught; strings.Count(body, userModel10Workflow) != 1 || strings.Contains(body, "apply_patch") {
			t.Fatalf("the weak model's request does not carry the shipped pack alone: %s", body)
		}
		if bench.runs != runs {
			t.Fatal("a person's run reached the bench")
		}

		// The provider changes its quantization: the measurement no longer stands, and its rows count for no other serving.
		published, changed := userModel10Pins(userModel10Weak, "fp8"), userModel10Pins(userModel10Weak, "int4")
		reasons, err := harnessbench.RerunReasons(published, changed)
		if err != nil || !slices.Equal(reasons, []harnessbench.RerunReason{harnessbench.RerunServingChanged}) {
			t.Fatalf("a changed quantization asks for %v: %v", reasons, err)
		}
		if reasons, err := harnessbench.RerunReasons(published, published); err != nil || len(reasons) != 0 {
			t.Fatalf("an unchanged serving asks for %v: %v", reasons, err)
		}
		if _, err := harnessbench.RunPairs(ctx, changed, bench.controls(), func(_ context.Context, request harnessbench.PairRequest) ([]harnessbench.Round, error) {
			rounds := []harnessbench.Round{}
			for number := 1; number <= request.RoundCount; number++ {
				for _, strength := range []harnessbench.Strength{harnessbench.StrengthStrong, harnessbench.StrengthWeak} {
					round := harnessbench.Round{Number: number, Strength: strength, Provenance: published}
					for _, task := range stage.Tasks {
						round.Tasks = append(round.Tasks, bench.run(task.TaskId, task.Limit, true, userModel10Cost))
					}
					rounds = append(rounds, round)
				}
			}
			return rounds, nil
		}); err == nil {
			t.Fatal("the bench took the old serving's rows for the new one")
		}
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {"harness: weak (measured " + userModel10Day + ")", "harness: strong (not yet measured)"}, {laptop.Name, userModelChatView}: {directFixtureAnswer}})
		qualification.complete()
	})
}

// Adds the third model, gives all three a window a Harness prompt fits, and signs the changes into the next policy. The
// models of a seller beside engy are signed as nobody measured them.
func (self *directComputeWorld) publishUserModel10(t testing.TB, ctx context.Context, changes map[string]func(model *sidecar.ComputePolicyDirectModel)) {
	t.Helper()
	self.provider.AddModel(&computetest.FakeInferenceModel{ModelId: userModel10Near, ContextWindow: userModel10Window, MaxOutput: userModel10MaxOut,
		InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 1_000_000, ZeroRetention: true})
	policy := *self.policy.Policy
	policy.Version++
	direct := self.provider.PolicyDirect()
	for _, model := range direct.Models {
		change, known := changes[model.Model]
		if !known {
			t.Fatalf("the bench says nothing of %s", model.Model)
		}
		change(model)
	}
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{direct}
	exposures := []*computeservice.ComputeDirectExposure{{Provider: computeservice.ComputeProviderIdEngy, ModelId: directFixtureOther,
		WorstCaseNanoUsd: 2 * (userModel10Window + userModel10MaxOut) * 1000}}
	for _, seller := range self.sellers {
		line := seller.policyDirect()
		policy.Direct.Providers = append(policy.Direct.Providers, line)
		exposures = append(exposures, &computeservice.ComputeDirectExposure{Provider: seller.id, ModelId: line.Models[0].ProviderModelId,
			WorstCaseNanoUsd: (userModel10Window + userModel10MaxOut) * 1000})
	}
	models := []*protocol.InferCatalogModel{}
	for _, line := range policy.Direct.Providers {
		targets := []*protocol.InferCatalogTarget{}
		for _, target := range line.Targets {
			targets = append(targets, &protocol.InferCatalogTarget{Method: target.Method, Path: target.Path})
		}
		for _, model := range line.Models {
			price := int64(1_000_000_000)
			if model.Model == directFixtureOther {
				price *= 2
			}
			models = append(models, &protocol.InferCatalogModel{
				Provider: line.Slug, Model: model.Model, ProviderModelId: model.ProviderModelId,
				Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT, Label: string(sidecar.ComputeLabelNone),
				Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: userModel10Window, MaxOutput: userModel10MaxOut,
				InputNanoUsdPerMillion: price, OutputNanoUsdPerMillion: price, Tools: true, Modalities: []string{"text"},
				Host: line.ApiHost, ReceiverHotkey: line.ReceiverHotkey, Targets: targets,
			})
		}
	}
	signed, err := self.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.policy = signed
	self.tickets.Publish(signed)
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	now := self.clock.Now()
	if err := computeservice.NewComputeCatalogStore(db, self.settings.Broker).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 2, PublishedTime: now, ExposureTime: now,
		Answer:    &protocol.InferCatalogAnswer{Version: 2, PublishedMs: now.UnixMilli(), Models: models},
		Exposures: exposures,
	}); err != nil {
		t.Fatal(fmt.Errorf("publish the models' windows: %w", err))
	}
	if err := self.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if err := self.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.awaitBroker(ctx)
}
