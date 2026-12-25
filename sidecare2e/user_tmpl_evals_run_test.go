//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-15 on the product's own miner, rooms, agents and pull request (DESIGN-COMPUTE §41.19): acme/web is on Dana's git
// host, its history holds merged pull requests with their tests, and build1 measures its two rules by a scripted model
// whose agents work with bash in rooms of their own.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmpl15Repository = "acme/web"
	tmpl15Tests      = "AGENTS.md#Tests"
	tmpl15Style      = "AGENTS.md#Style"
	// The two rules as they stand in AGENTS.md, each to the next heading.
	tmpl15TestsRule = "## Tests\n\nRun `go test ./...` before you finish a change.\n\n"
	tmpl15StyleRule = "## Style\n\nWrite clean code.\n"
	// The writer's rewordings of them.
	tmpl15TestsReworded = "## Tests\n\nEnd every change with a run of `go test ./...`."
	tmpl15StyleReworded = "## Style\n\nKeep the code clean."
	// What one run without a rule reads and writes, and one with the rule that costs 11% more, in two turns.
	tmpl15InputTokens, tmpl15CostlyInputTokens, tmpl15OutputTokens = 515, 598, 15
)

// acme/web: a Go package with the two rules, and Dana's choice to measure each part of the file by itself.
func tmpl15Files() map[string]string {
	return map[string]string{
		"go.mod":                   "module acme.example/web\n\ngo 1.27\n",
		"AGENTS.md":                "# acme/web\n\n" + tmpl15TestsRule + tmpl15StyleRule,
		".ur/evals/plan":           "// each part of the file by itself\nrule " + tmpl15Tests + "\nrule " + tmpl15Style + "\n",
		"shop/cart.go":             "package shop\n\n// " + tmplChecksCanary + "\nfunc total() int { return 0 }\n",
		"shop/cart_test.go":        "package shop\n\nimport \"testing\"\n\nfunc TestTotal(t *testing.T) {\n\tif total() != 0 {\n\t\tt.Fail()\n\t}\n}\n",
		".github/workflows/ci.yml": tmplInstallCi,
	}
}

// One part of a module: its file, its function and the test that calls it.
type tmpl15Part struct {
	module, function string
}

// The path of the function's file.
func (self tmpl15Part) file() string { return self.module + "/" + self.function + ".go" }

// The path of its test's file.
func (self tmpl15Part) testFile() string { return self.module + "/" + self.function + "_test.go" }

// The name of its test.
func (self tmpl15Part) testName() string {
	return "TestPart" + strings.TrimPrefix(self.function, "part")
}

// The title of the pull request that adds it.
func (self tmpl15Part) title() string {
	return "Add " + self.function + " to " + self.module + ", as the others are"
}

// What the function's file holds.
func (self tmpl15Part) source() string {
	return "package " + self.module + "\n\nfunc " + self.function + "() int { return 1 }\n"
}

// What the test's file holds.
func (self tmpl15Part) test() string {
	return "package " + self.module + "\n\nimport \"testing\"\n\nfunc " + self.testName() + "(t *testing.T) {\n\tif " + self.function + "() != 1 {\n\t\tt.Fail()\n\t}\n}\n"
}

// Two parts of each module.
func tmpl15PartOf(index int) tmpl15Part {
	return tmpl15Part{module: fmt.Sprintf("module%02d", index/2), function: fmt.Sprintf("part%02d", index)}
}

// Cleo's merged pull requests, squashed and merged in turn, each with one part and the test that fails without it.
func (self *tmplHostedWorld) mergeParts(ctx context.Context, t testing.TB, from, to int) {
	t.Helper()
	for index := from; index < to; index++ {
		part := tmpl15PartOf(index)
		self.mergePart(ctx, t, index, part.title(), map[string]string{part.file(): part.source(), part.testFile(): part.test()})
	}
}

// Merges a pull request of Cleo's into the history, by turns squashed and with a merge commit.
func (self *tmplHostedWorld) mergePart(ctx context.Context, t testing.TB, index int, title string, files map[string]string) {
	t.Helper()
	method := computetest.FakeGitMergeSquash
	if index%2 == 1 {
		method = computetest.FakeGitMergeCommit
	}
	if _, err := self.git.AddMergedPull(ctx, &computetest.FakeGitMergedPullArgs{Repository: tmpl15Repository, Author: tmplChecksCleo, MergedBy: tmplChecksDana, Title: title,
		Branch: fmt.Sprintf("cleo/history-%02d", index), Files: files, Method: method}); err != nil {
		t.Fatalf("merge %q into the history: %v", title, err)
	}
}

// What one arm's agents do: how many of a task's three runs solve it, by the task's number.
type tmpl15Arm struct {
	// The rule's text as an agent reads it, "" for no rule.
	rule   string
	passes []int
	input  uint64
}

// Scripts one rule's evaluation: the writer's rewording, then three runs of each arm and task. An agent looks for its
// own arm's text in AGENTS.md, and for anything it may not have, before it writes the part.
func (self *tmplHostedWorld) scriptRule(t testing.TB, name, before, reworded string, arms []tmpl15Arm) {
	t.Helper()
	turns := []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{AfterUserText: "Word the text below another way."}, Text: []string{reworded}, Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 20}}}
	said := func(text string) string { return strings.Split(strings.TrimSpace(text), "\n")[2] }
	// the arms with a rule come first: their prompts hold the bare one's too
	slices.SortStableFunc(arms, func(a, b tmpl15Arm) int {
		return strings.Compare(b.rule[:min(len(b.rule), 1)], a.rule[:min(len(a.rule), 1)])
	})
	for number, arm := range arms {
		for index, passes := range arm.passes {
			part := tmpl15PartOf(index)
			prompt, holds := "Your task:\n"+part.title(), "! grep -q -F '"+said(before)+"' AGENTS.md"
			if arm.rule != "" {
				prompt = "This repository's rules, from " + name + ":\n" + arm.rule + "\n\n" + prompt
				holds = "grep -q -F '" + said(arm.rule) + "' AGENTS.md"
			}
			usage := &sidecar.InferUsage{InputTokens: arm.input, OutputTokens: tmpl15OutputTokens}
			for run := range 3 {
				id := fmt.Sprintf("%s-%d-%02d-%d", strings.TrimPrefix(name, "AGENTS.md#"), number, index, run)
				command := "ls " + part.module
				if run < passes {
					command = holds + " && test ! -e .git && test ! -e " + part.testFile() + " && mkdir -p " + part.module + " && printf '" + strings.ReplaceAll(part.source(), "\n", `\n`) + "' > " + part.file()
				}
				turns = append(turns,
					&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Usage: usage,
						ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: "bash", Arguments: tmplChecksRequest(t, map[string]string{"command": command})}}},
					&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Usage: usage, Text: []string{"I worked on " + part.function + "."}})
			}
		}
	}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// Moves to the next Monday, on which build1 measures what is due.
func (self *tmplHostedWorld) evalsMonday(ctx context.Context, t testing.TB) {
	t.Helper()
	trigger, err := sidecar.ParseProgramTrigger(tmplChecksTrigger, "UTC", nil)
	if err != nil {
		t.Fatal(err)
	}
	due, ok := trigger.Next(self.calendar.Now())
	if !ok {
		t.Fatalf("%q is never due", tmplChecksTrigger)
	}
	self.calendar.expire(ctx, t, due)
}

// What the schedule's run number run came to, as build1 keeps it and Dana's laptop shows it.
func (self *tmplHostedWorld) evalsResult(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, run int) *sidecar.ProgramTemplateRunResult {
	t.Helper()
	defer self.explains(ctx, t)
	if outcome, words := self.installEnd(ctx, t, installed.Schedule, run); outcome != sidecar.ProgramScheduleCompleted || words != "" {
		t.Fatalf("run %d ended %s: %s", run, outcome, words)
	}
	return self.result(ctx, t, installed, run)
}

// TMPL-15. Dana's history holds 36 merged pull requests with their tests. On Monday build1 measures both rules of her
// AGENTS.md on them, three arms and three runs of each: the test command helps, and "write clean code" moves nothing
// but the cost, so one pull request proposes to remove it, with the report, for her to merge.
func TestE2eUserTmpl15(t *testing.T) {
	defer watchTmplHeap(t, "templateEval", "harnessAgent", "privacyMatcher", "CaseClose", "foldRun", "Folder")()
	qualification := qualifyUserReview(t, "TMPL-15", 2)
	closing := closeTmpl(t, "TMPL-15", nil)
	withTmplHostedClose(t, closing, "dana-evals-run", map[string]map[string]string{"web": tmpl15Files()}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		// build1 reads its paths again after each of hundreds of runs
		closing.currentCapture().HoldChunks()
		world.mergeParts(ctx, t, 0, 36)
		preview := world.preview(t, "evals", tmpl15Repository)
		installed := world.installs(ctx, t, preview)

		// 15 more of 108 runs pass with the test command, in 9 of the 18 modules, and 3 fewer of those with its rewording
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
		world.scriptRule(t, tmpl15Tests, tmpl15TestsRule, tmpl15TestsReworded, []tmpl15Arm{{passes: alone, input: tmpl15InputTokens},
			{rule: tmpl15TestsRule, passes: ruled, input: tmpl15InputTokens}, {rule: tmpl15TestsReworded + "\n", passes: reworded, input: tmpl15InputTokens}})
		// the other rule moves a few tasks either way, no more on the whole, and each run costs 11% more
		moved := slices.Clone(alone)
		for i := range 8 {
			moved[2*i] += 1 - 2*(i/4)
		}
		world.scriptRule(t, tmpl15Style, tmpl15StyleRule, tmpl15StyleReworded, []tmpl15Arm{{passes: alone, input: tmpl15InputTokens},
			{rule: tmpl15StyleRule, passes: moved, input: tmpl15CostlyInputTokens}, {rule: tmpl15StyleReworded + "\n", passes: moved, input: tmpl15CostlyInputTokens}})

		// evs refuses what build1 writes next after it claimed the run: the runs go on, and each of the 648 counts once
		held := qualification.disturb(t, world.World, tmplRefusedPush(world.room.Sidecar(), 2))
		began, pushes := time.Now(), len(world.git.Pushes())
		world.evalsMonday(ctx, t)
		shown := world.parked(ctx, t, "Open pull request: Eval suite: 1 change to a rule in "+tmpl15Repository)
		held()
		t.Logf("648 runs of agents took %s", time.Since(began).Round(time.Second))
		if left := world.model.Remaining(); left != 0 {
			t.Fatalf("%d of the scripted turns were never asked for", left)
		}
		if len(world.git.Pushes()) != pushes {
			t.Fatal("the program pushed before Dana's tap")
		}
		// evs has her yes, and her phone never heard so
		answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		answered()
		result := world.evalsResult(ctx, t, installed, 2)
		const (
			helps = "helps: +14 points, 95% interval +6 to +22, more than its rewording's spread of 3"
			// INTEGRATION.md's text says 9 points. A rule's first report has no earlier spread to plan from and takes the
			// widest there is (DESIGN-COMPUTE §41.19), which over 36 tasks in 18 modules is 67
			costly = "no detectable difference: it may help or hurt by up to 67 points, and it costs 11% more per solved task"
		)
		if result.Changes == nil || result.Words != "Eval suite: "+tmpl15Tests+" "+helps+"; "+tmpl15Style+" "+costly+"; pull request "+result.Changes.Pull+" is ready for review" ||
			len(result.Reports) != 2 || result.Delivery != nil {
			t.Fatalf("Monday came to %+v", result)
		}
		for _, report := range result.Reports {
			// nothing of a report is written to Dana's host but what her tap opened
			if report.Runs != 3 || report.Model != tmplChecksModel || report.Commit != "" || report.Sha256 == (sidecar.ProgramSha256{}) {
				t.Fatalf("the record names the report %+v", report)
			}
		}
		// the whole report stays in the enclave, and her laptop says so in the report's words
		if raw, err := world.laptop.app.Programs().TemplateRuleReport(installed.Program.String(), tmpl15Tests); err == nil || !strings.Contains(err.Error(), "agents' enclave that measured it") || !strings.Contains(err.Error(), helps) {
			t.Fatalf("the laptop answers the report with %s: %v", raw, err)
		}

		// the removal is one pull request with its report, and merging it is hers
		delivery := result.Changes
		if delivery == nil || delivery.State != sidecar.ProgramTemplateDeliveryReady || len(delivery.Findings) != 1 || delivery.Title != "Eval suite: 1 change to a rule" {
			t.Fatalf("the removal went out as %+v", delivery)
		}
		pulls := world.pulls(t, tmpl15Repository, "ur/evals/rules-")
		if len(pulls) != 1 || fmt.Sprint(pulls[0].Number) != delivery.Pull || !pulls[0].Open || pulls[0].Draft || pulls[0].HeadCommit != delivery.Head {
			t.Fatalf("the host holds %+v", pulls)
		}
		requireTmplInstallSays(t, "the description", pulls[0].Body, "- remove `"+tmpl15Style+"`: `"+costly+"`", `"verdict": "costs more for nothing"`, `"runs": 324`, "kept in the agents' enclave")
		for _, rule := range []string{tmpl15Tests, "helps"} {
			if strings.Contains(pulls[0].Body, rule) {
				t.Fatalf("the description speaks of the rule that helps:\n%s", pulls[0].Body)
			}
		}
		main := world.files(ctx, t, tmpl15Repository)
		world.merge(ctx, t, tmpl15Repository, pulls[0].Number, tmplChecksDana)
		main["AGENTS.md"] = "# acme/web\n\n" + tmpl15TestsRule
		if merged := world.files(ctx, t, tmpl15Repository); !maps.Equal(merged, main) {
			t.Fatalf("the pull request changes more than the one rule: %q", merged["AGENTS.md"])
		}

		// no agent was told of the tests that graded it, and nothing else of the evaluation reached the host
		for _, call := range world.model.Calls() {
			for _, message := range call.Request.Messages {
				if text := fmt.Sprintf("%+v", message); strings.Contains(text, "TestPart") || strings.Contains(text, "hidden test") {
					t.Fatalf("a model was told of a test: %s", text)
				}
			}
		}
		for _, push := range world.git.Pushes() {
			if !strings.HasPrefix(push.Ref, "refs/heads/ur/evals/install") && !strings.HasPrefix(push.Ref, "refs/heads/ur/evals/rules-") {
				t.Fatalf("the program pushed %s", push.Ref)
			}
		}
		closing.Effects().Did(tmplDelivery, tmpl15Repository+": Eval suite: 1 change to a rule")
		world.unshown("the source", "a rule", "a rewording", "a task")
		// for each rule a rewording, and two calls of each of its 324 agents
		world.closes(ctx, t, 2*(1+2*324), slices.Concat(tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"the source": tmplChecksCanary, "the repository": tmpl15Repository,
			"a rule": "Write clean code.", "a rewording": "Keep the code clean.", "a task": tmpl15PartOf(7).title()})
		qualification.finish(t)
	}, func(t testing.TB, world *tmplChecksWorld) {
		// 648 agents have most of the ten minutes such a case may take. They wait on the vault, not for a processor, and
		// each batch for its last agent, so a rule's 324 work in six batches
		world.life, world.runWait, world.parallel = 9*time.Minute, 8*time.Minute, 54
	})
}

// TMPL-15's weeks and its Also. Eight of eleven pull requests are tasks: one never merged, one's test passes without its
// change, and one's test fails with it. However well the rule does on eight, there is no verdict. A week with no change
// runs nothing, and once Dana edits the rule the next one measures it again, planned from the spread of the first.
func TestE2eUserTmpl15Weeks(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-15 weeks", 3)
	closing := closeTmpl(t, "TMPL-15", nil)
	files := tmpl15Files()
	files[".ur/evals/plan"] = "rule " + tmpl15Tests + "\n"
	withTmplHostedClose(t, closing, "dana-evals-weeks", map[string]map[string]string{"web": files}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		// build1 reads its paths again after each of hundreds of runs
		closing.currentCapture().HoldChunks()
		world.mergeParts(ctx, t, 0, 4)
		// its test needs nothing of it, and the other's test fails with it, until main drops that one
		world.mergePart(ctx, t, 50, "Say what the shop's cart is for", map[string]string{"shop/words.go": "package shop\n", "shop/words_test.go": "package shop\n\nimport \"testing\"\n\nfunc TestWords(t *testing.T) {\n\ttotal()\n}\n"})
		world.mergePart(ctx, t, 51, "Add a discount to the shop's cart", map[string]string{"shop/discount.go": "package shop\n\nfunc discount() int { return 1 }\n",
			"shop/discount_test.go": "package shop\n\nimport \"testing\"\n\nfunc TestDiscount(t *testing.T) {\n\tif discount() != 2 {\n\t\tt.Fatal(\"no discount\")\n\t}\n}\n"})
		if _, err := world.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: tmpl15Repository, Branch: "main", Author: tmplChecksDana, Message: "Drop the discount's test", Removes: []string{"shop/discount_test.go"}}); err != nil {
			t.Fatal(err)
		}
		world.mergeParts(ctx, t, 4, 8)
		open := tmpl15PartOf(9)
		world.propose(ctx, t, tmpl15Repository, open.title(), map[string]string{open.file(): open.source(), open.testFile(): open.test()})
		installed := world.installs(ctx, t, world.preview(t, "evals", tmpl15Repository))

		// one more of three runs passes in every other task, whatever the wording
		alone, ruled := slices.Repeat([]int{1}, 8), slices.Repeat([]int{2, 1}, 4)
		script := func(rule, reworded string) {
			world.scriptRule(t, tmpl15Tests, rule, reworded, []tmpl15Arm{{passes: alone, input: tmpl15InputTokens}, {rule: rule, passes: ruled, input: tmpl15InputTokens},
				{rule: reworded + "\n", passes: ruled, input: tmpl15InputTokens}})
		}
		script(tmpl15TestsRule, tmpl15TestsReworded)
		// evs has what build1 writes next after it claimed the run, and build1 hears no answer: each of the 72 counts once
		held := qualification.disturb(t, world.World, tmplLostPush(world.room.Sidecar(), 2))
		world.evalsMonday(ctx, t)
		first := world.evalsResult(ctx, t, installed, 2)
		held()
		if first.Words != "Eval suite: "+tmpl15Tests+" no detectable difference: too few tasks to tell" || len(first.Reports) != 1 || first.Changes != nil || world.model.Remaining() != 0 {
			t.Fatalf("eight tasks came to %+v, with %d turns left", first, world.model.Remaining())
		}

		// nothing changed
		calls := len(world.model.Calls())
		// evs refuses what the quiet week came to, and then takes it
		ended := qualification.disturb(t, world.World, tmplRefusedPush(world.room.Sidecar(), 2))
		world.evalsMonday(ctx, t)
		quiet := world.evalsResult(ctx, t, installed, 3)
		ended()
		if quiet.Words != "Eval suite: no rule, model or version changed since the last reports; nothing ran" || quiet.State != sidecar.ProgramTemplateRunQuiet || len(quiet.Reports) != 1 ||
			quiet.Reports[0].Sha256 != first.Reports[0].Sha256 || len(world.model.Calls()) != calls {
			t.Fatalf("a week with no change came to %+v, with %d calls of a model", quiet, len(world.model.Calls())-calls)
		}

		// her edit is another rule, measured again with what the first weeks' runs say of the spread
		edited := strings.Replace(tmpl15TestsRule, "before you finish a change", "before you end any change", 1)
		world.commit(ctx, t, tmpl15Repository, "Say when the tests run", map[string]string{"AGENTS.md": "# acme/web\n\n" + edited + tmpl15StyleRule})
		script(edited, tmpl15TestsReworded)
		// evs refuses the reads that prove the run's approval at first
		proved := qualification.disturb(t, world.World, tmplRefusedProof(world.room.Sidecar()))
		world.evalsMonday(ctx, t)
		again := world.evalsResult(ctx, t, installed, 4)
		proved()
		if again.Words != "Eval suite: "+tmpl15Tests+" no detectable difference: it may help or hurt by up to 25 points" || len(again.Reports) != 1 || again.Changes != nil ||
			again.Reports[0].RuleSha256 == first.Reports[0].RuleSha256 || again.Reports[0].Sha256 == first.Reports[0].Sha256 || world.model.Remaining() != 0 {
			t.Fatalf("the edited rule came to %+v, with %d turns left", again, world.model.Remaining())
		}
		if pulls := world.pulls(t, tmpl15Repository, "ur/evals/rules-"); len(pulls) != 0 {
			t.Fatalf("no verdict proposes %+v", pulls)
		}
		closing.Effects().Refused(tmplDelivery, tmpl15Repository+": Eval suite: 1 change to a rule")
		world.unshown("the source", "a rule", "a task")
		// twice a rewording, and two calls of each of 72 agents
		world.closes(ctx, t, 2*(1+2*72), tmplApproved, map[string]string{"the source": tmplChecksCanary, "the repository": tmpl15Repository, "a rule": "before you end any change", "a task": tmpl15PartOf(7).title()})
		qualification.finish(t)
	})
}

// TMPL-15's step 1, on a model Dana pays for. Eight tasks cost more than one run's $10, so build1 asks her once, on her
// phone, with the plan, the price and the smallest effect it could detect. Her no measures nothing and calls no model.
// The next week she raises it, and the runs go on by themselves.
func TestE2eUserTmpl15Raise(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-15 raise", 2)
	closing := newCaseClose(t, "TMPL-15", nil)
	closing.leaveOut("the seller is the test's own script, whose charges the case holds to the run's budget, and the broker sees Dana's raise alone", sidecartest.CaseCheckMoney)
	files := tmpl15Files()
	files[".ur/evals/plan"] = "rule " + tmpl15Tests + "\n"
	withTmplPaidWorld(t, closing, "dana-evals-raise", map[string]map[string]string{"web": files}, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		// build1 reads its paths again after each of hundreds of runs
		closing.currentCapture().HoldChunks()
		world.mergeParts(ctx, t, 0, 8)
		installed := world.installs(ctx, t, world.preview(t, "evals", tmpl15Repository))

		const plan = "Measure " + tmpl15Tests + ": 8 tasks, 3 arms and 3 runs of each, 72 runs in all, about $"
		calls := len(world.model.Calls())
		asked := func(decision string) {
			t.Helper()
			world.evalsMonday(ctx, t)
			shown := world.parked(ctx, t, plan)
			for _, says := range []string{"'s budget to $", " a run, from $10.00", "Smallest detectable effect: "} {
				if !strings.Contains(shown.Text, says) {
					t.Fatalf("the phone asks without %q:\n%s", says, shown.Text)
				}
			}
			if len(world.model.Calls()) != calls {
				t.Fatal("an agent ran before Dana's answer")
			}
			world.paid.follow(ctx, world.room)
			// evs has her answer, and her phone never heard so: build1 is told once
			answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
			world.answer(ctx, t, shown, decision)
			answered()
		}
		asked(sdk.SidecarDecisionDeny)
		refused := world.evalsResult(ctx, t, installed, 2)
		if refused.Words != "Eval suite: you didn't raise its budget; nothing was measured" || len(refused.Reports) != 0 || refused.Changes != nil || len(world.model.Calls()) != calls {
			t.Fatalf("her no came to %+v, with %d calls of a model", refused, len(world.model.Calls())-calls)
		}

		// one more of three runs passes in every other task, whatever the wording
		alone, ruled := slices.Repeat([]int{1}, 8), slices.Repeat([]int{2, 1}, 4)
		world.scriptRule(t, tmpl15Tests, tmpl15TestsRule, tmpl15TestsReworded, []tmpl15Arm{{passes: alone, input: tmpl15InputTokens},
			{rule: tmpl15TestsRule, passes: ruled, input: tmpl15InputTokens}, {rule: tmpl15TestsReworded + "\n", passes: ruled, input: tmpl15InputTokens}})
		asked(sdk.SidecarDecisionApprove)
		result := world.evalsResult(ctx, t, installed, 3)
		if result.Words != "Eval suite: "+tmpl15Tests+" no detectable difference: too few tasks to tell" || len(result.Reports) != 1 || result.Reports[0].Model != tmplPaidModelPick || world.model.Remaining() != 0 {
			t.Fatalf("her yes came to %+v, with %d turns left", result, world.model.Remaining())
		}
		// she was asked once a week, and nothing more waits for her
		if waiting := world.pending(t); slices.ContainsFunc(waiting, func(text string) bool { return strings.Contains(text, plan) }) {
			t.Fatalf("the phone still asks %q", waiting)
		}
		closing.Effects().Refused(tmplDelivery, tmpl15Repository+": Eval suite: 1 change to a rule")
		world.unshown("the source", "a task")
		asks := progApproval(tmplChecksRunner)
		world.closes(ctx, t, 1+2*72, slices.Concat(tmplApproved, asks[:2], asks), map[string]string{"the source": tmplChecksCanary, "the repository": tmpl15Repository, "a task": tmpl15PartOf(7).title(), "the plan": plan})
		qualification.finish(t)
	})
}
