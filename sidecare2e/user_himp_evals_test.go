//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-7: the eval suite drafts edits of a rule from a quarter of its tasks and measures them on the others.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	himp7Repository = "acme/web"
	// The rule of acme/web's AGENTS.md, and the rewording its evaluation measures beside it.
	himp7Rule      = "run `npm test` before you finish"
	himp7Rewording = "end every change with a run of `npm test`"
	// The drafting model Dana picks, whose provider sees what it is sent.
	himp7Drafter = "engy-frontier-high"
	// The command that both drafts tell an agent to run.
	himp7Command = "npm test"
	// What the two drafting sessions are about, in their order.
	himp7Agents = "how the agents work"
	himp7Needs  = "what this repository needs"
	// The draft that changes nothing but cost, and the one that says where the fixtures live.
	himp7Idle  = "run `npm test` before you finish, and read its whole output twice"
	himp7Helps = "run `npm test` before you finish; its fixtures live in `test/fixtures`"
	// What one run of the worker costs, and one drafting session.
	himp7RunNanoUsd, himp7SessionNanoUsd = 10_000_000, 50_000_000
	himp7ReportShown                     = "the eval suite's report"
)

// The rule in its file, as its runs have it.
func himp7AsWritten() sidecar.ProgramEvalRule {
	return sidecar.ProgramEvalRule{Path: "AGENTS.md", Text: himp7Rule}
}

// Gives Dana's phone the signed policy that every device holds, whose disclosures its approvals show.
func himp7Policy(t testing.TB, phone *sidecar.Sidecar) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Clock: sidecar.RealClock{}, Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(phone, device.Store, device.Gate); err != nil {
		t.Fatal(err)
	}
}

// Dana with an eval suite on acme/web.
type himp7Dana struct {
	*tmplChecksWorld
	program sidecar.Id
	tasks   []sidecar.ProgramEvalTask
	// What a run of the drafts' arms costs now, and how often a drafting model's price was asked for.
	runNanoUsd atomic.Uint64
	quoted     atomic.Int64
}

// The enclave's price for the drafts of one rule: the product's own count of their runs, at what a run costs.
func (self *himp7Dana) quote(model string) (sidecar.ProgramTemplateDraftQuote, error) {
	self.quoted.Add(1)
	plan, err := sidecar.NewProgramEvalDraftPlan(self.tasks, himp7AsWritten(), model, nil)
	if err != nil {
		return sidecar.ProgramTemplateDraftQuote{}, err
	}
	preview := plan.Preview()
	return sidecar.ProgramTemplateDraftQuote{Model: model, Label: string(sidecar.ComputeLabelNone), DisclosureId: "inference:engy", DisclosureVersion: 1,
		ExtraNanoUsd: uint64(preview.AdditionalRuns)*self.runNanoUsd.Load() + uint64(preview.DraftSessions)*himp7SessionNanoUsd}, nil
}

// The drafts' setting on the suite's page in Dana's app, which offers it once no run of the suite is under way.
func (self *himp7Dana) setting(t testing.TB) *sidecar.ProgramTemplateDraftSettings {
	t.Helper()
	page := &sidecar.ProgramPage{}
	awaitPassiveVaultWithinT3(t, t.Context(), tmplChecksRunWait, "the suite's last run to end in Dana's app", func(context.Context) (bool, error) {
		raw, err := self.laptop.app.Programs().Show(self.program.String())
		page = userReviewJson[sidecar.ProgramPage](t, raw, err)
		if page.Schedule == nil {
			return false, fmt.Errorf("the eval suite's page has no schedule: %s", raw)
		}
		return page.Schedule.LastOutcome != sidecar.ProgramScheduleRunning, nil
	})
	if page.TemplateDrafts == nil || page.TemplateDrafts.Repository != himp7Repository {
		t.Fatalf("the eval suite's page has no setting for drafts after a run that ended %s", page.Schedule.LastOutcome)
	}
	return page.TemplateDrafts
}

// Dana's review of another choice of drafting model, "" for none.
func (self *himp7Dana) review(t testing.TB, model string) (*sidecar.ProgramTemplateRequest, string, error) {
	t.Helper()
	setting := self.setting(t)
	asked := &sidecar.ProgramTemplateRequest{Template: "evals", DraftChange: true, ProgramId: &setting.ProgramId, EntryId: &setting.EntryId, DraftModel: model}
	raw, err := self.laptop.app.Programs().Preview(tmplChecksRequest(t, asked))
	return asked, raw, err
}

// Turns drafts on or off from the suite's page, with Dana's approval on her phone, which says each of words. It opens no
// pull request and starts no run.
func (self *himp7Dana) choose(ctx context.Context, t testing.TB, model string, words ...string) *sidecar.ProgramTemplatePreview {
	t.Helper()
	// her phone first reads what each agent of the suite's last run left in the vault
	awaitPassiveVaultWithinT3(t, ctx, tmplChecksRunWait, "Dana's phone to read what the suite's runs left", func(step context.Context) (bool, error) {
		if err := self.answers.Reader().Sync(step, self.vault); err != nil && churnLoadTransient(err) == "" {
			return false, err
		} else if err != nil {
			return false, nil
		}
		return true, nil
	})
	asked, raw, err := self.review(t, model)
	preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	if !preview.CanInstall || !preview.DraftChange || len(preview.Files) != 0 || preview.Repository != himp7Repository || (preview.Drafts != nil) != (model != "") {
		t.Fatalf("the review of %q as the drafting model is %s", model, raw)
	}
	pulls, runs := len(self.host.opened()), len(self.host.kept())
	_, shown := self.ask(ctx, t, asked, preview)
	for _, word := range append(words, himp7Repository, "No installation, branch, pull request or immediate run.") {
		if !strings.Contains(shown.Text, word) {
			t.Errorf("the phone's card does not say %q:\n%s", word, shown.Text)
		}
	}
	self.allow(ctx, t, shown)
	approvalId, err := sidecar.ParseId(shown.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	asked.Pending = &approvalId
	raw, err = self.laptop.app.Programs().Install(tmplChecksRequest(t, asked))
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	if result.Pending != "" || !result.DraftChange || result.Branch != "" || result.Program != self.program {
		t.Fatalf("the approved change of the drafting model to %q came to %s", model, raw)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if setting := self.setting(t); setting.DraftModel != model {
		t.Fatalf("the page names the drafting model %q, and Dana chose %q", setting.DraftModel, model)
	}
	if len(self.host.opened()) != pulls || len(self.host.kept()) != runs {
		t.Errorf("a changed setting opened %d pull requests and started %d runs", len(self.host.opened())-pulls, len(self.host.kept())-runs)
	}
	return preview
}

// The rule's three arms, measured by the product's own statistics over a scripted agent's runs, as the enclave holds them
// for scope. The rule passes one run more on every other task, and its rewording one run fewer than it on one.
func (self *himp7Dana) measured(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
	alone, ruled := []int{}, []int{}
	for i := range self.tasks {
		alone, ruled = append(alone, 1), append(ruled, himp7Passes(i))
	}
	reworded := slices.Clone(ruled)
	reworded[0]--
	worker := &tmpl15Worker{passes: map[string][]int{"": alone, himp7Rule: ruled, himp7Rewording: reworded}, tokens: map[string]int64{"": 100, himp7Rule: 100, himp7Rewording: 100}}
	evidence, err := tmpl15Evaluation(scope, himp7Rule, himp7Rewording, len(self.tasks)).Evaluate(ctx, worker)
	if err == nil && len(worker.runs) != 3 {
		err = fmt.Errorf("the suite ran %d arms", len(worker.runs))
	}
	return evidence, err
}

// The suite's report in Dana's app, where the enclave holds the three arms and drafts.
func (self *himp7Dana) report(ctx context.Context, t testing.TB, drafts ...sidecar.ProgramTemplateDraftEvidence) (*sidecar.ProgramTemplateReportView, error) {
	t.Helper()
	var failed error
	self.host.report = func(scope sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateReportEvidence {
		if scope.ProgramId != self.program || scope.Repository != himp7Repository {
			failed = fmt.Errorf("the app asked for the report of %+v", scope)
			return nil
		}
		evidence, err := self.measured(ctx, scope)
		if err != nil {
			failed = err
			return nil
		}
		evidence.Drafts = drafts
		return evidence
	}
	raw, err := self.laptop.app.Programs().TemplateReport(self.program.String())
	if failed != nil {
		t.Fatal(failed)
	}
	if err != nil {
		return nil, err
	}
	self.shows(tmplLaptop, himp7ReportShown, raw)
	return userReviewJson[sidecar.ProgramTemplateReportView](t, raw, nil), nil
}

// Checks that the report has the suite's three arms and no draft.
func (self *himp7Dana) checkThreeArms(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	view, err := self.report(ctx, t)
	if err != nil {
		t.Fatalf("the report %s: %v", when, err)
	}
	if plan := view.Report.Preview; plan.Tasks != 36 || plan.Arms != 3 || plan.Runs != 3 || plan.TotalRuns != 324 || len(view.Report.Arms) != 3 || len(view.Drafts) != 0 {
		t.Errorf("%s the suite ran %+v and shows %d drafts", when, plan, len(view.Drafts))
	}
}

// How many of a task's three runs pass under the rule as written.
func himp7Passes(index int) int {
	return 1 + index%2
}

// A run's own checkout: the task's base commit in a guest of its own, with nothing to fetch and no way out.
func himp7Snapshot(task sidecar.ProgramEvalTask) sidecar.ProgramEvalSnapshot {
	return sidecar.ProgramEvalSnapshot{Guest: sidecar.NewId(), BaseCommit: task.BaseCommit, DependenciesReady: true, RemoteRemoved: true, LaterHistoryRemoved: true, Egress: "none", Tainted: true}
}

// The drafting phase's surroundings: Dana's answer to its cost, the runs of the rule as written and a scripted model.
type himp7Drafting struct {
	// What the model answers, by what it is asked to write about.
	answers map[string]string
	// Dana's no to the cost. Nil is her yes.
	refusal error
	// The costs she was asked for, the tasks whose runs were opened, the runs that crossed to the model, what it was
	// asked to write about, what it read, and the tasks whose checkout a draft's command ran in.
	costs    []sidecar.ProgramEvalDraftPreview
	opened   []string
	crossed  map[sidecar.Id]bool
	scopes   []string
	evidence []string
	checked  []string
}

// A run's words in the evidence, which name its task.
func himp7Worked(name string) string {
	return "I worked on " + name + "."
}

func (self *himp7Drafting) sources() *sidecar.ProgramEvalDraftSources {
	self.crossed = map[sidecar.Id]bool{}
	return &sidecar.ProgramEvalDraftSources{
		AdmitSpend: func(ctx context.Context, preview sidecar.ProgramEvalDraftPreview) error {
			self.costs = append(self.costs, preview)
			return errors.Join(self.refusal, ctx.Err())
		},
		AsWritten: func(ctx context.Context, task sidecar.ProgramEvalTask, index int) (*sidecar.ProgramEvalTrajectory, error) {
			run := sidecar.NewId()
			return &sidecar.ProgramEvalTrajectory{Run: run, Snapshot: himp7Snapshot(task), Private: true, Read: func(ctx context.Context) (string, string, error) {
				if !self.crossed[run] {
					return "", "", fmt.Errorf("a private run of %s was opened before it crossed", task.Name)
				}
				self.opened = append(self.opened, task.Name)
				return himp7Worked(task.Name), "a patch", ctx.Err()
			}}, ctx.Err()
		},
		Cross: func(ctx context.Context, run sidecar.Id, model string) error {
			if model != himp7Drafter {
				return fmt.Errorf("a private run crossed to %s", model)
			}
			self.crossed[run] = true
			return ctx.Err()
		},
		Draft: func(ctx context.Context, ask *sidecar.ProgramEvalDraftAsk) (*sidecar.ProgramEvalDraftAnswer, error) {
			if ask.Model != himp7Drafter || ask.Rule != himp7Rule || !strings.Contains(ask.Instructions, "AGENTS.md") {
				return nil, fmt.Errorf("%s was to edit the rule %q, asked %q", ask.Model, ask.Rule, ask.Instructions)
			}
			self.scopes, self.evidence = append(self.scopes, ask.Scope), append(self.evidence, ask.Evidence)
			return &sidecar.ProgramEvalDraftAnswer{Text: self.answers[ask.Scope], Commands: []string{himp7Command}}, ctx.Err()
		},
		Check: func(ctx context.Context, task sidecar.ProgramEvalTask, command string) (*sidecar.ProgramEvalCommand, error) {
			if command != himp7Command {
				return nil, fmt.Errorf("%q ran for a draft", command)
			}
			self.checked = append(self.checked, task.Name)
			return &sidecar.ProgramEvalCommand{Snapshot: himp7Snapshot(task)}, ctx.Err()
		},
	}
}

// The runs of the rule as written, of its rewording and of a draft on the tasks the draft was not written from. The draft
// passes more[task] runs more than the rule, at nanoUsd a run.
func (self *himp7Dana) grades(measuredOn []string, more map[string]int, nanoUsd uint64) []sidecar.ProgramEvalDraftGrade {
	rows := []sidecar.ProgramEvalDraftGrade{}
	for i, task := range self.tasks {
		if !slices.Contains(measuredOn, task.Name) {
			continue
		}
		arm := func(passes int, nanoUsd uint64) []sidecar.ProgramEvalGrade {
			grades := []sidecar.ProgramEvalGrade{}
			for run := range 3 {
				grades = append(grades, sidecar.ProgramEvalGrade{Snapshot: himp7Snapshot(task), Passed: run < passes, NanoUsd: nanoUsd})
			}
			return grades
		}
		reworded := himp7Passes(i)
		if len(rows) == 0 {
			reworded--
		}
		rows = append(rows, sidecar.ProgramEvalDraftGrade{Task: task.Name, AsWritten: arm(himp7Passes(i), himp7RunNanoUsd),
			Wordings: [][]sidecar.ProgramEvalGrade{arm(reworded, himp7RunNanoUsd)}, Draft: arm(himp7Passes(i)+more[task.Name], nanoUsd)})
	}
	return rows
}

// HIMP-7's report, its costs and its Also, as far as they go without the product's own miner, runner and pull requests.
// Dana turns drafts on from her eval suite's page and approves their model, disclosure and cost on her phone. The
// product draws the quarter of the tasks to draft from, hands the drafting model those runs alone and measures its two
// drafts on the other tasks, over a scripted agent's runs, and Dana's app shows both verdicts and the helping draft's
// diff. AGENTS.md stays as it is.
func TestE2eUserHimp7Report(t *testing.T) {
	qualification := qualifyUserReview(t, "HIMP-7 report", 2)
	closing := closeTmpl(t, "HIMP-7", nil)
	files := tmplChecksWeb()
	files["AGENTS.md"] = "# acme/web\n\n" + himp7Rule + "\n"
	runTmplChecksClosed(t, closing, "dana-drafts", map[string]map[string]string{"web": files}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		dana := &himp7Dana{tmplChecksWorld: world}
		dana.runNanoUsd.Store(himp7RunNanoUsd)
		for _, example := range tmpl15Evaluation(sidecar.ProgramTemplateReadScope{}, himp7Rule, himp7Rewording, 36).Examples {
			dana.tasks = append(dana.tasks, example.Task)
		}
		world.host.quote = dana.quote
		himp7Policy(t, world.phone.core)
		// evs took the install and its answer is lost: one program and one pull request come of it
		filed := qualification.disturb(t, world.World, userLostPush(1, world.vault))
		installed, _ := world.install(ctx, t, "evals", himp7Repository)
		filed()
		dana.program = installed.Program

		// Also. with drafts off, as they start, the suite runs its three arms and prices no drafting model
		if setting := dana.setting(t); setting.DraftModel != "" || dana.quoted.Load() != 0 {
			t.Errorf("a new eval suite drafts with %q, and asked %d times for a price", setting.DraftModel, dana.quoted.Load())
		}
		dana.checkThreeArms(ctx, t, "before drafts were on")
		off, err := sidecar.NewProgramEvalDraftPlan(dana.tasks, himp7AsWritten(), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if drafts, err := off.Drafts(ctx, nil); err != nil || len(drafts) != 0 || off.Preview().AdditionalRuns != 0 || len(off.Preview().MeasuredOn) != 36 {
			t.Errorf("with drafts off %d drafts were made by %+v: %v", len(drafts), off.Preview(), err)
		}

		// Step 1. drafts that cost more than Dana approved for a run are no choice until she raises that
		dana.runNanoUsd.Store(1_000_000_000)
		if _, raw, err := dana.review(t, himp7Drafter); err == nil {
			t.Errorf("drafts past the run's budget can be turned on: %s", raw)
		}
		dana.runNanoUsd.Store(himp7RunNanoUsd)
		// 162 more runs at $0.01 and two sessions at $0.05. Her one yes stands though the answer to it is lost
		approved := qualification.disturb(t, world.World, userLostPushBy(world.phone.core.Identity().ClientId, world.vault))
		chosen := dana.choose(ctx, t, himp7Drafter, "Drafts use "+himp7Drafter+" (none). Two private sessions and comparisons add up to $1.72 per run.",
			"This acknowledges disclosure inference:engy version 1 for these drafts alone.")
		if chosen.Drafts.ExtraNanoUsd != 1_720_000_000 || chosen.RunNanoUsd < chosen.Drafts.ExtraNanoUsd {
			t.Errorf("the drafts add %+v to a run of %d", chosen.Drafts, chosen.RunNanoUsd)
		}
		approved()

		// a no to the cost opens no run and asks no model
		plan := func() *sidecar.ProgramEvalDraftPlan {
			plan, err := sidecar.NewProgramEvalDraftPlan(dana.tasks, himp7AsWritten(), himp7Drafter, nil)
			if err != nil {
				t.Fatal(err)
			}
			return plan
		}
		declined := &himp7Drafting{refusal: sidecar.ErrProgramStandingNotCovered}
		if drafts, err := plan().Drafts(ctx, declined.sources()); !errors.Is(err, sidecar.ErrProgramStandingNotCovered) || len(drafts) != 0 || len(declined.costs) != 1 || len(declined.crossed) != 0 || len(declined.scopes) != 0 {
			t.Errorf("after Dana's no to the cost: %d drafts of %d runs in %d sessions, %v", len(drafts), len(declined.crossed), len(declined.scopes), err)
		}

		// Step 2. the drafting model reads the rule's runs of 9 tasks, and none of the 27 it is measured on
		drafting := &himp7Drafting{answers: map[string]string{himp7Agents: himp7Idle, himp7Needs: himp7Helps}}
		drawn := plan()
		split := drawn.Preview()
		drafts, err := drawn.Drafts(ctx, drafting.sources())
		if err != nil {
			t.Fatalf("draft the rule: %v", err)
		}
		if len(split.DraftedFrom) != 9 || len(split.MeasuredOn) != 27 || split.DraftSessions != 2 || split.AdditionalRuns != 162 || len(drafting.costs) != 1 ||
			!slices.Equal(drafting.scopes, []string{himp7Agents, himp7Needs}) || len(drafting.crossed) != 27 || len(drafting.opened) != 27 || len(drafts) != 2 {
			t.Fatalf("%d drafts of %+v, with %d costs asked, %d runs opened, for %q", len(drafts), split, len(drafting.costs), len(drafting.opened), drafting.scopes)
		}
		// each draft's command ran once before the draft was measured, in a checkout of a task it was drafted from
		if len(drafting.checked) != 2 || !slices.Contains(split.DraftedFrom, drafting.checked[0]) || drafting.checked[1] != drafting.checked[0] {
			t.Errorf("the drafts' commands ran in the checkouts of %q", drafting.checked)
		}
		for _, evidence := range drafting.evidence {
			for _, task := range dana.tasks {
				want := 0
				if !slices.Contains(split.MeasuredOn, task.Name) {
					want = 3
				}
				if count := strings.Count(evidence, himp7Worked(task.Name)); count != want || slices.Contains(split.DraftedFrom, task.Name) != (want == 3) {
					t.Errorf("the drafting model read %d runs of %s, not %d", count, task.Name, want)
				}
			}
		}

		// Step 3. the arms run the other 27: one draft moves a task each way and costs 12% more; the other passes one run
		// more on 7 tasks, each beside another of its module's
		moved, more, modules, moves := map[string]int{}, map[string]int{}, map[string]int{}, map[int]string{}
		for i, task := range dana.tasks {
			if !slices.Contains(split.MeasuredOn, task.Name) {
				continue
			}
			// up from one pass of three, and down from two, in modules of their own
			if move := 3 - 2*himp7Passes(i); moves[move] == "" && moves[-move] != task.Module {
				moves[move], moved[task.Name] = task.Module, move
			}
			if modules[task.Module]++; modules[task.Module] == 2 && len(more) < 7 {
				more[task.Name] = 1
			}
		}
		evidence := func() []sidecar.ProgramTemplateDraftEvidence {
			return []sidecar.ProgramTemplateDraftEvidence{
				{Draft: drafts[0], Grades: dana.grades(split.MeasuredOn, moved, himp7RunNanoUsd*112/100)},
				{Draft: drafts[1], Grades: dana.grades(split.MeasuredOn, more, himp7RunNanoUsd), Pull: &sidecar.ProgramTemplatePullStatus{Pull: "32", Ci: "success"}},
			}
		}
		view, err := dana.report(ctx, t, evidence()...)
		if err != nil || len(view.Drafts) != 2 {
			t.Fatalf("the report of two drafts is %+v: %v", view, err)
		}
		idle, helps := view.Drafts[0], view.Drafts[1]
		closing.Screens().Says("Dana's "+tmplLaptop, himp7ReportShown, "costs more for nothing", "Drafted from 9 tasks, measured on 27")
		// a draft with no detectable difference at a higher cost, by its verdict's name in DESIGN-COMPUTE 41.19
		if idle.Report.Verdict != "costs more for nothing" || idle.Report.Scope != himp7Agents || tmpl15Points(idle.Report.Gain) != 0 || idle.Report.Low >= 0 || idle.Report.High <= 0 ||
			idle.Report.ProposedRule != "" || idle.Pull != nil || idle.After.NanoUsdPerPass <= idle.Before.NanoUsdPerPass {
			t.Errorf("the draft that changes nothing but cost: %+v with %+v", idle, idle.Report)
		}
		if helps.Report.Verdict != "helps" || helps.Report.Scope != himp7Needs || tmpl15Points(helps.Report.Gain) != 9 || helps.Report.Low <= sidecar.DefaultProgramSettings().EvalMargin ||
			helps.Report.ProposedRule != himp7Helps || helps.After.Pass <= helps.Before.Pass {
			t.Errorf("the draft that names the fixtures: %+v with %+v", helps, helps.Report)
		}

		// Step 4. what its pull request carries: the diff and the report
		if helps.Model != himp7Drafter || helps.Report.Summary != "Drafted from 9 tasks, measured on 27" || !slices.Equal(helps.Report.Preview.DraftedFrom, split.DraftedFrom) ||
			!slices.Equal(helps.Report.Preview.MeasuredOn, split.MeasuredOn) || helps.Pull == nil || helps.Pull.Pull != "32" || helps.Change.Path != "AGENTS.md" ||
			!slices.Equal(helps.Change.DiffLines(), []string{"- " + himp7Rule, "+ " + himp7Helps}) {
			t.Errorf("the helping draft reads %q of %s: %+v", helps.Change.DiffLines(), helps.Change.Path, helps.Report)
		}

		// Holds. a run with a remote, a later history or a way out, or one that isn't marked, is no evidence, and neither is a
		// pull request for a draft that helps nothing or a grade of a task the draft was written from
		for name, alter := range map[string]func(drafts []sidecar.ProgramTemplateDraftEvidence){
			"a remote": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[1].Grades[0].Draft[0].Snapshot.RemoteRemoved = false
			},
			"a later history": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[1].Grades[0].Draft[0].Snapshot.LaterHistoryRemoved = false
			},
			"a way out": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[1].Grades[0].AsWritten[0].Snapshot.Egress = "internet"
			},
			"no mark": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[0].Grades[0].Draft[2].Snapshot.Tainted = false
			},
			"another commit": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[0].Grades[0].Draft[0].Snapshot.BaseCommit = "main"
			},
			"a pull for no use": func(drafts []sidecar.ProgramTemplateDraftEvidence) {
				drafts[0].Pull = &sidecar.ProgramTemplatePullStatus{Pull: "33", Ci: "success"}
			},
			"a source task": func(drafts []sidecar.ProgramTemplateDraftEvidence) { drafts[1].Grades[0].Task = split.DraftedFrom[0] },
		} {
			altered := evidence()
			alter(altered)
			if view, err := dana.report(ctx, t, altered...); err == nil {
				t.Errorf("the app shows the report of drafts with %s: %+v", name, view.Drafts)
			}
		}

		// Also. a drafting model that would keep the rule adds no arm
		keeping := &himp7Drafting{answers: map[string]string{himp7Agents: "Keep the rule as it is.", himp7Needs: "keep the rule as it is"}}
		if kept, err := plan().Drafts(ctx, keeping.sources()); err != nil || len(kept) != 0 || len(keeping.scopes) != 2 || len(keeping.checked) != 0 {
			t.Errorf("a model that keeps the rule made %d drafts in %d sessions: %v", len(kept), len(keeping.scopes), err)
		}
		dana.checkThreeArms(ctx, t, "with the rule kept")

		// Also. and off again
		dana.choose(ctx, t, "", "Drafts off")
		dana.checkThreeArms(ctx, t, "once drafts were off again")

		// nothing changed in the repository, and nothing but the install was proposed to it
		if text := world.files(ctx, t, himp7Repository)["AGENTS.md"]; text != files["AGENTS.md"] {
			t.Errorf("AGENTS.md became %q", text)
		}
		if pulls := world.host.opened(); len(pulls) != 1 {
			t.Errorf("the eval suite opened %d pull requests", len(pulls))
		}
		closing.settings.Privacy.UnshownKindReasons["module"] = "a report names its tasks and the files of its rule, and no task's module"
		// the install, and the drafting model on and off again
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 3), map[string]string{"source": tmplChecksCanary, "rule": himp7Rule, "idle draft": himp7Idle, "helping draft": himp7Helps,
			"module": "src/module-1", "verdict": "costs more for nothing"})
		qualification.finish(t)
	})
}
