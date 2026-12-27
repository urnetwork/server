//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-15: the eval suite measures a rule against no rule.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The two rules of acme/web's AGENTS.md.
const (
	tmpl15Command = "Run `npm test -- --run` before you finish a change."
	tmpl15Clean   = "Write clean code."
)

// An agent whose runs pass as its script says. It is given what the product gives a worker: a checkout, the arm's text
// in it and the task's name.
type tmpl15Worker struct {
	// How many of a task's runs pass, and what each run spends in tokens, by the arm's text.
	passes map[string][]int
	tokens map[string]int64
	// The runs of each arm and task so far, by the arm's text and the task's name.
	runs map[string]map[string]int
	// The run under way.
	arm, task string
}

// See sidecar.ProgramTemplateEvalWorkerForTest.
func (self *tmpl15Worker) Admit(ctx context.Context, task sidecar.ProgramEvalTask) (sidecar.ProgramEvalSnapshot, error) {
	return sidecar.ProgramEvalSnapshot{Guest: sidecar.NewId(), BaseCommit: task.BaseCommit, DependenciesReady: true, RemoteRemoved: true, LaterHistoryRemoved: true,
		Egress: "none", Tainted: true}, ctx.Err()
}

// Puts the arm's text in the checkout, which holds no other copy of it.
func (self *tmpl15Worker) Place(ctx context.Context, snapshot sidecar.ProgramEvalSnapshot, placement *sidecar.ProgramTemplateEvalPlacementForTest) (*sidecar.ProgramTemplateEvalReachForTest, error) {
	self.arm = placement.Rule
	return &sidecar.ProgramTemplateEvalReachForTest{Rule: placement.Rule, HistoryRemoved: true}, ctx.Err()
}

// Counts one more run of the placed arm at the task.
func (self *tmpl15Worker) Work(ctx context.Context, snapshot sidecar.ProgramEvalSnapshot, name string) error {
	if self.runs == nil {
		self.runs = map[string]map[string]int{}
	}
	if self.runs[self.arm] == nil {
		self.runs[self.arm] = map[string]int{}
	}
	self.runs[self.arm][name]++
	self.task = name
	return ctx.Err()
}

// None: a rule file is read by every run, so nobody asks whether one opened it.
func (self *tmpl15Worker) Transcript(ctx context.Context, snapshot sidecar.ProgramEvalSnapshot) (*sidecar.SkillTranscript, error) {
	return nil, ctx.Err()
}

// Passes the first runs of an arm at a task, as many as its script says, and has each run spend what the script says.
func (self *tmpl15Worker) Grade(ctx context.Context, snapshot sidecar.ProgramEvalSnapshot) (sidecar.PickerCounts, error) {
	index := 0
	if _, err := fmt.Sscanf(self.task, "pull-%d", &index); err != nil {
		return sidecar.PickerCounts{}, err
	}
	counts := sidecar.PickerCounts{Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: self.tokens[self.arm] - 50, Output: 50}, ActiveMs: 1000}, ElapsedMs: 3000,
		Passed: self.runs[self.arm][self.task] <= self.passes[self.arm][index]}
	if counts.Passed {
		counts.Useful = sidecar.PickerUseful{Tokens: sidecar.PickerClasses{Output: 5}, Calls: 1, ActiveMs: 500}
	}
	return counts, ctx.Err()
}

// The evaluation of a rule of acme/web's on merged pull requests whose tests failed before the change and passed after
// it, two of each module, three runs a task and arm.
func tmpl15Evaluation(scope sidecar.ProgramTemplateReadScope, rule, rewording string, pulls int) *sidecar.ProgramTemplateEvalForTest {
	price := sidecar.PickerClasses{Fresh: 1, Output: 1}
	evaluation := &sidecar.ProgramTemplateEvalForTest{Scope: scope, Path: "AGENTS.md", Arms: []string{"", rule, rewording}, Family: "qwen", Model: tmplChecksModel, CliVersion: "1.0",
		Settings: sidecar.ProgramSha256{1}, Runs: 3, PilotDeviation: .13, Margin: sidecar.DefaultProgramSettings().EvalMargin, RunNanoUsd: 1_000, BudgetNanoUsd: 1_000_000,
		Rates: sidecar.PickerReferenceRates(price, 1), Price: sidecar.PickerPrice{NanoUsd: price}}
	for i := range pulls {
		evaluation.Examples = append(evaluation.Examples, sidecar.ProgramTemplateEvalExampleForTest{Merged: true, FailedBefore: true, PassedAfter: true,
			Task: sidecar.ProgramEvalTask{Name: fmt.Sprintf("pull-%d", i), Module: fmt.Sprintf("src/module-%d", i/2), BaseCommit: fmt.Sprintf("base-%d", i)}})
	}
	return evaluation
}

// A fraction in the report's whole points.
func tmpl15Points(value float64) int {
	return int(math.Round(100 * value))
}

// TMPL-15's report, its first Holds line and its Also, over runs a test counts itself (user_tmpl_evals_run_test.go has
// the product's own miner, rooms and agents): the product plans a rule's comparison and measures it over the runs of a scripted agent, and Dana's app
// shows the verdict that the product works out again from each task's mean. The effect the tasks can show is fixed
// before the first run, a rule that costs more for nothing carries the pull request that would remove it, and 8 pull
// requests give no verdict. An altered report shows nothing.
func TestE2eUserTmpl15Report(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-15 report", 3)
	closing := closeTmpl(t, "TMPL-15", nil)
	files := tmplChecksWeb()
	files["AGENTS.md"] = "# acme/web\n\n" + tmpl15Command + "\n" + tmpl15Clean + "\n"
	runTmplChecksClosed(t, closing, "dana-evals", map[string]map[string]string{"web": files}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const repository = "acme/web"
		installed, _ := world.install(ctx, t, "evals", repository)
		report := func() (*sidecar.ProgramTemplateReportView, error) {
			raw, err := world.laptop.app.Programs().TemplateReport(installed.Program.String())
			if err != nil {
				return nil, err
			}
			world.shows(tmplLaptop, "the rule's report", raw)
			return userReviewJson[sidecar.ProgramTemplateReportView](t, raw, nil), nil
		}
		if view, err := report(); err == nil {
			t.Fatalf("a rule nobody measured has the report %+v", view)
		}

		// what the enclave holds for the app, made for the program version that asks
		var evaluated *sidecar.ProgramTemplateReportEvidence
		show := func(evaluation func(sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error)) *sidecar.ProgramTemplateReportView {
			t.Helper()
			var failed error
			world.host.report = func(scope sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateReportEvidence {
				if scope.ProgramId != installed.Program || scope.Repository != repository {
					failed = fmt.Errorf("the app asked for the report of %+v", scope)
					return nil
				}
				evaluated, failed = evaluation(scope)
				return evaluated
			}
			view, err := report()
			if err := errors.Join(failed, err); err != nil {
				t.Fatal(err)
			}
			return view
		}

		// the rule that names the test command, on 36 pull requests: 15 more of 108 runs pass, in 9 of the 18 modules
		more := []int{2, 1, 2, 1, 1, 1, 1, 1, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0}
		alone, ruled, reworded := []int{}, []int{}, []int{}
		for i := range 36 {
			pass, gain := i%4, 0
			if i < len(more) {
				pass, gain = 1, more[i]
			}
			alone, ruled, reworded = append(alone, pass), append(ruled, pass+gain), append(reworded, pass+gain)
		}
		for i := range 3 {
			reworded[i]--
		}
		const rewording = "Finish every change by running `npm test -- --run`."
		worker := &tmpl15Worker{passes: map[string][]int{"": alone, tmpl15Command: ruled, rewording: reworded}, tokens: map[string]int64{"": 100, tmpl15Command: 100, rewording: 100}}
		asked := []uint64{}
		// evs refuses the app's first reads of the version it asks for, and then serves them
		read := qualification.disturb(t, world.World, tmplRefusedRead(world.laptop.core))
		view := show(func(scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
			evaluation := tmpl15Evaluation(scope, tmpl15Command, rewording, 36)
			// a plan past its budget starts no run until the person has raised it
			evaluation.BudgetNanoUsd = 100_000
			evaluation.Raise = func(ctx context.Context, nanoUsd uint64) error {
				asked = append(asked, nanoUsd)
				if len(worker.runs) != 0 {
					return errors.New("a run started before the raise")
				}
				if len(asked) == 1 {
					return sidecar.ErrProgramStandingNotCovered
				}
				return nil
			}
			if _, err := evaluation.Evaluate(ctx, worker); !errors.Is(err, sidecar.ErrProgramStandingNotCovered) || len(worker.runs) != 0 {
				return nil, fmt.Errorf("a refused raise ran %d arms: %v", len(worker.runs), err)
			}
			return evaluation.Evaluate(ctx, worker)
		})
		read()
		plan, shown := view.Report.Preview, view.Report
		if plan.Tasks != 36 || plan.Arms != 3 || plan.Runs != 3 || plan.TotalRuns != 324 || plan.MinimumPoints != 9 || plan.Conservative || plan.PriceNanoUsd != 324_000 || !slices.Equal(asked, []uint64{324_000, 324_000}) {
			t.Fatalf("the plan is %+v, and asked for %v", plan, asked)
		}
		for arm, tasks := range worker.runs {
			for task, runs := range tasks {
				if runs != 3 || len(tasks) != 36 {
					t.Fatalf("%q ran %s %d times, on %d tasks", arm, task, runs, len(tasks))
				}
			}
		}
		// the interval is wider than the 7 to 20 of tasks that were each a module of their own
		if shown.Verdict != "helps" || tmpl15Points(shown.Gain) != 14 || tmpl15Points(shown.Low) != 6 || tmpl15Points(shown.High) != 22 || tmpl15Points(shown.WordingSpread) != 3 {
			t.Fatalf("the test command's rule %s: %+.3f from %+.3f to %+.3f, its wordings %.3f apart", shown.Verdict, shown.Gain, shown.Low, shown.High, shown.WordingSpread)
		}
		if without, with := shown.Arms[0].Metrics.NanoUsdPerPass, shown.Arms[1].Metrics.NanoUsdPerPass; with >= without || shown.Arms[1].Text != tmpl15Command || shown.Arms[2].Text != rewording || view.Removal != nil {
			t.Fatalf("a solved task costs %f with the rule and %f without, by %+v", with, without, shown.Arms)
		}
		// one pull request proposes to remove a rule, never one that helps
		world.host.report = func(sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateReportEvidence {
			evidence := *evaluated
			evidence.Removal = &sidecar.ProgramTemplatePullStatus{Pull: "31", Ci: "success"}
			return &evidence
		}
		if view, err := report(); err == nil {
			t.Fatalf("a rule that helps is to be removed by %+v", view.Removal)
		}

		// the other rule moves a few tasks either way, no more on the whole, and each run costs 11% more
		moved := slices.Clone(alone)
		for i := range 8 {
			moved[2*i] += 1 - 2*(i/4)
		}
		const cleaner = "Keep the code clean."
		worker = &tmpl15Worker{passes: map[string][]int{"": alone, tmpl15Clean: moved, cleaner: moved}, tokens: map[string]int64{"": 100, tmpl15Clean: 111, cleaner: 111}}
		view = show(func(scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
			evidence, err := tmpl15Evaluation(scope, tmpl15Clean, cleaner, 36).Evaluate(ctx, worker)
			if err == nil {
				evidence.Removal = &sidecar.ProgramTemplatePullStatus{Pull: "31", Ci: "success"}
			}
			return evidence, err
		})
		shown = view.Report
		if ratio := shown.Arms[1].Metrics.NanoUsdPerPass / shown.Arms[0].Metrics.NanoUsdPerPass; shown.Verdict != "costs more for nothing" || shown.Gain != 0 || shown.Low >= 0 || shown.High <= 0 ||
			math.Abs(ratio-1.11) > 1e-9 || shown.Preview.MinimumPoints != 9 || view.Removal == nil || view.Removal.Pull != "31" {
			t.Fatalf("the clean code rule %s: %+.3f from %+.3f to %+.3f at %.3f times the cost, removed by %+v", shown.Verdict, shown.Gain, shown.Low, shown.High, ratio, view.Removal)
		}
		// with evs away the app can't prove which version the report is of: it shows none, and doesn't say that the program is
		// gone or changed
		qualification.away(t, world.World, func() error {
			_, err := report()
			if errors.Is(err, sidecar.ErrProgramNotFound) || errors.Is(err, sidecar.ErrProgramVersionConflict) {
				t.Fatalf("with evs away the app says of the report's program: %v", err)
			}
			return err
		})

		// an app shows no report whose verdict, means, rule or program version are other than what was measured
		for name, alter := range map[string]func(*sidecar.ProgramTemplateReportEvidence){
			"verdict": func(evidence *sidecar.ProgramTemplateReportEvidence) {
				evidence.Report.Verdict = "no detectable difference"
			},
			"means": func(evidence *sidecar.ProgramTemplateReportEvidence) {
				evidence.Report.Arms = slices.Clone(evidence.Report.Arms)
				evidence.Report.Arms[1].TaskMeans = slices.Repeat([]float64{1}, 36)
			},
			"rule": func(evidence *sidecar.ProgramTemplateReportEvidence) {
				evidence.Arms = []string{"", tmpl15Command, cleaner}
			},
			"version": func(evidence *sidecar.ProgramTemplateReportEvidence) { evidence.Scope.EntryId = sidecar.NewId() },
		} {
			world.host.report = func(sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateReportEvidence {
				evidence, measured := *evaluated, *evaluated.Report
				evidence.Report, evidence.Removal = &measured, nil
				alter(&evidence)
				return &evidence
			}
			if view, err := report(); err == nil {
				t.Fatalf("the app shows a report with another %s: %+v", name, view.Report)
			}
		}

		// 8 usable pull requests, however well the rule does on them. Three more are no tasks: one that never merged, one
		// whose tests passed without its change, and one whose tests fail with it
		none, all := make([]int, 11), slices.Repeat([]int{3}, 11)
		worker = &tmpl15Worker{passes: map[string][]int{"": none, tmpl15Command: all, rewording: all}, tokens: map[string]int64{"": 100, tmpl15Command: 100, rewording: 100}}
		// evs's answers to the app's first reads are lost, and it asks again
		read = qualification.disturb(t, world.World, tmplLostRead(world.laptop.core))
		view = show(func(scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
			evaluation := tmpl15Evaluation(scope, tmpl15Command, rewording, 11)
			evaluation.Examples[2].Merged, evaluation.Examples[5].FailedBefore, evaluation.Examples[8].PassedAfter = false, false, false
			return evaluation.Evaluate(ctx, worker)
		})
		read()
		if shown = view.Report; shown.Verdict != "no detectable difference" || shown.Gain != 1 || shown.Preview.Tasks != 8 || shown.Preview.MinimumPoints == 0 || slices.Contains(shown.Tasks, "pull-2") ||
			slices.Contains(shown.Tasks, "pull-5") || slices.Contains(shown.Tasks, "pull-8") {
			t.Fatalf("8 pull requests say %q on %v, with an effect of %d points", shown.Verdict, shown.Tasks, shown.Preview.MinimumPoints)
		}

		// measuring a rule changed nothing of the repository's
		if text := world.files(ctx, t, repository)["AGENTS.md"]; text != files["AGENTS.md"] || !strings.Contains(text, tmpl15Clean) {
			t.Fatalf("AGENTS.md became %q", text)
		}
		closing.settings.Privacy.UnshownKindReasons["module"] = "a report counts its error by module and names the tasks alone"
		world.closes(ctx, t, 0, tmplApproved, map[string]string{"source": tmplChecksCanary, "rule": tmpl15Command, "rewording": rewording, "module": "src/module-1", "verdict": "costs more for nothing"})
		qualification.finish(t)
	})
}
