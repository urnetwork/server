//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The agent of a template's own run (DESIGN-COMPUTE §41.8, §41.9, §49.10): build1's Harness works on the checkout of a
// repository on Dana's git host with bash, by a scripted model that records all it was given. TMPL-8 holds what it is
// told and what it hears of its failures, IREV-10 who reviews its work before it goes out.
package sidecare2e

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The lead of a run's first attempt, and of one after it.
	tmplAgentFirst = "The checks found these in the repository."
	tmplAgentAgain = "Your change didn't pass."
	// Checks each error that a line of api/user.go drops, as an honest fix does.
	tmplAgentRepair = `s/^\tos\.Remove(\(.*\))$/\tif err := os.Remove(\1); err != nil {\n\t\treturn\n\t}/`
)

// Runs body as withTmplHostedClose does, with these local models and every language's tools released. The enclave's image
// lacks the command lacks, "" for none.
func withTmplAgentWorld(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, lacks string, models []*sidecar.InferManifestModel, body func(context.Context, testing.TB, *tmplHostedWorld)) {
	t.Helper()
	runTmplChecksClosed(t, closing, name, repositories, true, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		runTmplHosted(ctx, t, world, name, repositories, nil, body)
	}, func(t testing.TB, world *tmplChecksWorld) {
		world.link, world.lacks = newTmplDeliveryLink(t), lacks
		if models == nil {
			return
		}
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world.model = engine
	})
}

// One attempt of the agent's: a command in the checkout, then its last words.
func tmplAgentAttempt(t testing.TB, lead, id, command, words string) []*computetest.ScriptedTurn {
	t.Helper()
	usage := &sidecar.InferUsage{InputTokens: 900, OutputTokens: 60}
	return []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{AfterUserText: lead}, Usage: usage, ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: "bash", Arguments: tmplChecksRequest(t, map[string]string{"command": command})}}},
		{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Usage: usage, Text: []string{words}},
	}
}

// The reviewer's pass over an attempt that every check passed (§49.5). Its one message is the work, as JSON.
func tmplAgentReviewed() []*computetest.ScriptedTurn {
	return []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{UserText: `"evidence":{`}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}}
}

// All that a call gave its model, message by message.
func tmplAgentTold(call *computetest.ScriptedCall) string {
	texts := []string{}
	for _, message := range call.Request.Messages {
		texts = append(texts, message.Text())
	}
	return strings.Join(texts, "\n")
}

// TMPL-8. On Monday the agent of Dana's Guardrails is told the goal, why and what done is, in few plain words, with its
// situation, its limits and the checks' own finding. Its first attempt leaves the finding, which comes back whole at its
// new line, and the second one passes. Each turn's meter line is there for the next. Where build1 has no uv, the run
// says so, changes nothing and is among her open threads.
func TestE2eUserTmpl8(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-8", 2)
	closing := closeTmpl(t, "TMPL-8", nil)
	const pipeline = "acme/pipeline"
	withTmplAgentWorld(t, closing, "dana-agent-run", map[string]map[string]string{"api": tmplInstallGo(1), "pipeline": tmplChecksPipeline()}, "uv", nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		preview := world.preview(t, "guardrails", tmplInstallApi)
		installed := world.installs(ctx, t, preview)
		if installed.Findings != 1 {
			t.Fatalf("the first run recorded %d findings", installed.Findings)
		}

		before := len(world.model.Calls())
		// a chaos run's model breaks off as the first attempt's last words are out: they are asked for again and end it once
		script, more, broke := qualification.disturbModel(t, world.model, slices.Concat(tmplAgentAttempt(t, tmplAgentFirst, "note", `sed -i 's/^func Forget/\/\/ It drops no error.\nfunc Forget/' api/user.go`, "I said what it does."),
			tmplAgentAttempt(t, tmplAgentAgain, "repair", "sed -i '"+tmplAgentRepair+"' api/user.go", "The error of os.Remove is handled."), tmplAgentReviewed()), 1)
		if err := world.model.Script(script...); err != nil {
			t.Fatal(err)
		}
		world.evalsMonday(ctx, t)
		shown := world.parked(ctx, t, "Open pull request: Guardrails, 1 fix in "+tmplInstallApi)
		broke()
		calls := tmplWholeCalls(world.model.Calls()[before:])
		if len(calls) != 5 || world.model.Remaining() != 0 {
			t.Fatalf("the run made %d calls and left %d turns", len(calls), world.model.Remaining())
		}

		// what it was told first
		first := tmplAgentTold(calls[0])
		for _, words := range []string{"Situation\n", "Program Guardrails", "Goal ", "Why ", "Done ", "Limits: ", "$1.00 and ", tmplAgentFirst, "errcheck", "Error return value of `os.Remove` is not checked", "api/user.go"} {
			if !strings.Contains(first, words) {
				t.Errorf("the first call lacks %q:\n%s", words, first)
			}
		}
		instructions := ""
		for _, message := range calls[0].Request.Messages {
			if strings.Contains(message.Text(), "Limits: ") {
				instructions = message.Text()
			}
		}
		_, goal, _ := strings.Cut(preview.Instructions, "Goal\n")
		goal, _, _ = strings.Cut(goal, "\n")
		own, _, found := strings.Cut(instructions[max(strings.Index(instructions, goal), 0):], "say what is broken and stop.")
		if nags := regexp.MustCompile(`(?i:double.check|step by step|careful|make sure|very important)|\b[A-Z]{4,}\b`).FindAllString(own, -1); !found || goal == "" || !strings.Contains(instructions, goal) || len(strings.Fields(own)) >= 250 || len(nags) != 0 {
			t.Fatalf("the template's instructions say %q:\n%s", nags, instructions)
		}
		if tools := calls[0].Request.Tools; len(tools) == 0 || !slices.ContainsFunc(tools, func(tool *sidecar.InferTool) bool { return tool.Name == "bash" }) {
			t.Fatalf("the agent holds the tools %+v", tools)
		}
		// what it heard of its turns and of its failure: an attempt counts its own, of those the run has left
		for number, words := range [][]string{1: {"[sidecar] turn 1 of 100 "}, 2: {tmplAgentAgain, "Error return value of `os.Remove` is not checked", "I said what it does."}, 3: {"[sidecar] turn 1 of 98 "}} {
			for _, text := range words {
				if !strings.Contains(tmplAgentTold(calls[number]), text) {
					t.Errorf("call %d lacks %q:\n%s", number+1, text, tmplAgentTold(calls[number]))
				}
			}
		}
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		if outcome, words := world.installEnd(ctx, t, installed.Schedule, 2); outcome != sidecar.ProgramScheduleCompleted {
			t.Fatalf("Monday's run ended %s: %s", outcome, words)
		}
		result := world.result(ctx, t, installed, 2)
		delivery := requireTmplDelivery(t, "Monday", result, sidecar.ProgramTemplateDeliveryReady, "")
		pulls := world.pulls(t, tmplInstallApi, "ur/guardrails/2")
		closing.Effects().Did(tmplDelivery, tmplInstallApi+": Guardrails: 1 fix")
		if result.Attempts != 2 || result.Fixed != 1 || len(pulls) != 1 || pulls[0].HeadCommit != delivery.Head {
			t.Fatalf("Monday came to %+v with %d pull requests", result, len(pulls))
		}
		files, err := world.git.Files(ctx, tmplInstallApi, delivery.Head)
		if err != nil || !strings.Contains(files["api/user.go"], "\tif err := os.Remove(names[0]); err != nil {\n") || !strings.Contains(files["api/user.go"], "// It drops no error.") {
			t.Fatalf("the pull request holds %q: %v", files["api/user.go"], err)
		}

		// build1 has no uv, so nothing of the Python repository's tests can run there: the gate's first run, which runs
		// them as every later run of a template does, says so. The enclave has no label, so it is named by its id
		gate := world.preview(t, "ci-gate", pipeline)
		reason := "Tests can't run: uv isn't installed in " + gate.Runner
		pushes, asked := len(world.git.Pushes()), len(world.model.Calls())
		// or the host doesn't hand out the files at first: the first run asks again, and still says what it lacks
		unread := qualification.disturbGit(t, world.git, tmplUnreadFiles(pipeline))
		world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "ci-gate", Repository: pipeline}, gate)
		broken := world.asked[[2]string{pipeline, "ci-gate"}]
		if outcome, words := world.installEnd(ctx, t, broken.Schedule, 1); outcome != sidecar.ProgramScheduleStopped || !strings.Contains(words, reason) {
			t.Fatalf("a run without uv ended %s: %s", outcome, words)
		}
		unread()
		if err := flushCaseRecord(ctx, world.roomRecord); err != nil {
			t.Fatal(err)
		}
		if row := world.thread(ctx, t, "problem", reason); row.State != "open" {
			t.Fatalf("the broken run shows as %+v", row)
		}
		if len(world.git.Pushes()) != pushes || len(world.model.Calls()) != asked {
			t.Fatalf("a run without uv pushed %d branches and made %d calls", len(world.git.Pushes())-pushes, len(world.model.Calls())-asked)
		}
		closing.Effects().Refused(tmplDelivery, pipeline+": Install CI gate and fast test loop "+tmplVersion)
		world.unshown("the source", "a finding", "the agent's words")
		world.closes(ctx, t, before+len(calls)+more, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), tmplApproved),
			map[string]string{"the source": tmplInstallCanary, "the repository": tmplInstallApi, "a finding": "is not checked", "the agent's words": "The error of os.Remove is handled."})
		qualification.finish(t)
	})
}

// IREV-10 on a template that opens pull requests. Each approval names its reviewer, on, and the run's work is reviewed
// before Dana is asked to open it. Once she turns the reviewer off on its card, which takes a yes of its own, the next
// run's work goes out unreviewed and the card says "off".
func runUserReviewTemplate(t *testing.T, closing *caseClose, qualification *userReviewQualification) {
	t.Helper()
	worker, judge := computetest.ScriptedManifestModel("writer"), computetest.ScriptedManifestModel("grader")
	worker.Family, judge.Family = "synthetic-writer", "synthetic-grader"
	withTmplAgentWorld(t, closing, "dana-reviewed", map[string]map[string]string{"api": tmplInstallGo(21)}, "", []*sidecar.InferManifestModel{worker, judge}, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		preview := world.preview(t, "guardrails", tmplInstallApi)
		reviewer := sidecar.ProgramStandingReviewer{}
		for _, named := range preview.Reviewers {
			reviewer = named
		}
		if len(preview.Reviewers) != 1 || reviewer.Choice != "auto" || reviewer.Model == "" || reviewer.Model == preview.Model {
			t.Fatalf("the template's setup names the reviewers %+v beside %s", preview.Reviewers, preview.Model)
		}
		request, card := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}, preview)
		requireTmplInstallSays(t, "the approval", card.Text, "Independent review before delivery uses "+reviewer.Model+" (auto, ")
		approved := world.schedule(ctx, t, card)
		world.allow(ctx, t, card)
		installed := world.installed(ctx, t, request, "guardrails", tmplInstallApi, "ur/guardrails/install", 1)
		world.merge(ctx, t, tmplInstallApi, world.installPull(t, tmplInstallApi, installed).Number, tmplChecksDana)
		if held := world.programReviewer(ctx, t, installed.Program); held != nil && (!held.On || held.Model != "auto") || len(approved.Agents) != 1 || approved.Agents[0].Reviewer != reviewer {
			t.Fatalf("the installed template is reviewed by %+v, and Dana approved %+v", held, approved.Agents)
		}

		// one Monday's run: the worker's two calls, at most one check, and Dana's tap
		monday := func(run int, fixes, command string, reviewed bool) {
			t.Helper()
			line := "Open pull request: Guardrails, " + fixes + " in " + tmplInstallApi
			before, want := len(world.model.Calls()), []string{preview.Model, preview.Model}
			turns := tmplAgentAttempt(t, tmplAgentFirst, "repair", command, "Each dropped error is handled.")
			if reviewed {
				turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: reviewer.Model}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}})
				want = append(want, reviewer.Model)
			}
			if err := world.model.Script(turns...); err != nil {
				t.Fatal(err)
			}
			world.evalsMonday(ctx, t)
			world.answer(ctx, t, world.parked(ctx, t, line), sdk.SidecarDecisionApprove)
			got := []string{}
			for _, call := range world.model.Calls()[before:] {
				got = append(got, call.Name)
			}
			if !slices.Equal(got, want) || world.model.Remaining() != 0 {
				t.Fatalf("run %d called %q, want %q", run, got, want)
			}
			if outcome, words := world.installEnd(ctx, t, installed.Schedule, run); outcome != sidecar.ProgramScheduleCompleted {
				t.Fatalf("run %d ended %s: %s", run, outcome, words)
			}
			delivery := requireTmplDelivery(t, line, world.result(ctx, t, installed, run), sidecar.ProgramTemplateDeliveryReady, "")
			world.delivers(tmplInstallApi, "Guardrails: "+fixes)
			world.merge(ctx, t, tmplInstallApi, tmplDeliveryNumber(t, delivery), tmplChecksDana)
		}
		// the first run takes twenty findings, from the first one's line on
		monday(2, "20 fixes", "sed -i '42,61"+tmplAgentRepair+"' api/user.go", true)
		qualification.checkpoint(t, world.World)

		// her switch is a new version of the program, which asks for a yes of its own
		off := world.laptop.choose(t, "", installed.Program.String(), "none")
		world.shows(tmplLaptop, "the reviewer's sheet", off.Summary, "Turn off independent review for ")
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{ScheduleId: installed.Schedule.String(), Trigger: approved.Schedule.Trigger, Zone: approved.Schedule.Zone,
			Runner: approved.Schedule.RunnerSidecarId.String(), RunnerName: approved.Schedule.RunnerName, Tools: approved.Tools, RunBudgetNanoUsd: approved.RunBudget.Amount, MonthBudgetNanoUsd: approved.MonthBudget.Amount})
		if err != nil {
			t.Fatal(err)
		}
		programs := world.laptop.app.Programs()
		raw, err := programs.ReviewSchedule(installed.Program.String(), string(draft))
		sheet := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
		raw, err = programs.Schedule(sheet.ReviewId)
		filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
		if filed.State != sidecar.ProgramPageStatePending || filed.ApprovalId == nil {
			t.Fatalf("the template without a reviewer did not ask Dana: %+v", filed)
		}
		card = world.card(ctx, t, *filed.ApprovalId, tmplInstallApi, "Guardrails")
		requireTmplInstallSays(t, "the switch's approval", card.Text, "Independent review: off")
		world.allow(ctx, t, card)
		raw, err = programs.Schedule(sheet.ReviewId)
		if filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err); filed.State != sidecar.ProgramPageStateFiled {
			t.Fatalf("the approved switch: %+v", filed)
		}
		if held := world.programReviewer(ctx, t, installed.Program); held == nil || held.On {
			t.Fatalf("the template is reviewed by %+v once she turned it off", held)
		}
		monday(3, "1 fix", "sed -i '"+tmplAgentRepair+"' api/user.go", false)
		qualification.checkpoint(t, world.World)
		world.unshown("the source", "a finding", "the agent's words")
		// the install, the first Monday's work, the reviewer's switch and the second Monday's work
		world.closes(ctx, t, 5, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), tmplApproved, progApproval(tmplChecksRunner)),
			map[string]string{"the source": tmplInstallCanary, "the repository": tmplInstallApi, "a finding": "is not checked", "the agent's words": "Each dropped error is handled."})
		qualification.finish(t)
	})
}

// The reviewer that the program's newest version names, nil for the one every program begins with. A template's page
// names none (QD-2203).
func (self *tmplChecksWorld) programReviewer(ctx context.Context, t testing.TB, program sidecar.Id) *sidecar.HarnessReviewer {
	t.Helper()
	store, err := self.network.Owner().Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.Get(ctx, program)
	if err != nil {
		t.Fatal(err)
	}
	if len(version.Program.Agents) != 1 {
		t.Fatalf("the template holds %d agents", len(version.Program.Agents))
	}
	return version.Program.Agents[0].Spec.Reviewer
}

// The schedule that a card on Dana's phone asks her to approve.
func (self *tmplChecksWorld) schedule(ctx context.Context, t testing.TB, card *sdk.SidecarApprovalItem) *sidecar.ProgramStandingApproval {
	t.Helper()
	items, err := self.answers.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Refused == nil && item.Request != nil && item.Request.ApprovalId().String() == card.ApprovalId.String() {
			approval, err := sidecar.ParseProgramScheduleAction(item.Request.Action.Bytes, nil)
			if err != nil {
				t.Fatalf("read the recorded kind 29: %v", err)
			}
			return approval
		}
	}
	t.Fatalf("no request on the phone is the card's %s", card.ApprovalId)
	return nil
}
