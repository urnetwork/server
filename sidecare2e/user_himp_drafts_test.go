//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-7 on the product's own miner, rooms, agents, drafting sessions and pull request (DESIGN-COMPUTE §31.14.1,
// §41.19): acme/web's history holds merged pull requests with their tests, build1 measures the one rule of its AGENTS.md
// with a cheap model, and a dearer one that Dana picked drafts edits of the rule from a quarter of the runs.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	himp7File = "AGENTS.md"
	// The rule as it stands, the writer's rewording of it, and the two drafts, each a whole text of the file.
	himp7Written    = "# acme/web\n\nRun `npm test` before you finish.\n"
	himp7Reworded   = "# acme/web\n\nEnd every change with a run of `npm test`."
	himp7Twice      = "# acme/web\n\nRun `npm test` before you finish, and read its whole output twice."
	himp7Fixtures   = "# acme/web\n\nRun `npm test` before you finish; its fixtures live in `test/fixtures`."
	himp7DraftModel = "frontier"
	// The drafting model as Dana picks it.
	himp7DraftPick = userTeeProvider + "-" + himp7DraftModel + "-off"
	// What a token costs on the agents' model, $0.15 a million, and on the drafting model, $1 a million.
	himp7WorkerNanoUsd, himp7DraftNanoUsd = 150, 1000
	// What a run of the suite may cost before the drafts are added.
	himp7RunCap = 10_000_000_000
	// What a run without the rule reads and writes in each of its two turns, and one that also reads everything twice.
	himp7InputTokens, himp7TwiceInputTokens, himp7OutputTokens = 515, 598, 15
	// What the writer and a drafting session read and write.
	himp7RewordInputTokens, himp7RewordOutputTokens, himp7DraftInputTokens, himp7DraftOutputTokens = 90, 20, 4000, 60
	// The last words of a command in a room that holds its task's base commit and no way out.
	himp7Sealed = "no way out of here"
	// The plan's line on Dana's phone, up to its price.
	himp7Plan = "Measure " + himp7File + ": %d tasks, 3 arms and 3 runs of each, %d runs in all, about $"
)

// How a drafting session is told of a run.
var (
	himp7PassedRun = regexp.MustCompile(`(?m)^Run \d+: passed$`)
	himp7FailedRun = regexp.MustCompile(`(?m)^Run \d+: failed$`)
)

// acme/web: a TypeScript package whose one rule is its whole AGENTS.md.
func himp7Web() map[string]string {
	return map[string]string{
		"package.json":             "{\n  \"name\": \"web\",\n  \"private\": true,\n  \"scripts\": {\n    \"test\": \"vitest run\"\n  }\n}\n",
		himp7File:                  himp7Written,
		"src/cart.ts":              "// " + tmplChecksCanary + "\nexport function total(prices: number[]) {\n  return prices.length;\n}\n",
		"src/cart.test.ts":         "import { expect, test } from \"vitest\";\nimport { total } from \"./cart\";\ntest(\"adds a cart up\", () => expect(total([1])).toBe(1));\n",
		"test/fixtures/cart.json":  "[1]\n",
		".github/workflows/ci.yml": strings.Replace(tmplInstallCi, "go test ./...", "vitest run", 1),
	}
}

// One part of the shop, by its number: what a pull request of the history adds, two to a module.
type himp7Part int

func (self himp7Part) name() string   { return fmt.Sprintf("part%02d", int(self)) }
func (self himp7Part) module() string { return fmt.Sprintf("src/module%02d", int(self)/2) }
func (self himp7Part) file() string   { return self.module() + "/" + self.name() + ".ts" }
func (self himp7Part) title() string {
	return "Add " + self.name() + " to " + self.module() + ", as the others are"
}

// What an agent says at the end of its work on the part.
func (self himp7Part) said() string { return "I worked on " + self.name() + "." }

func (self himp7Part) source() string {
	return "export function " + self.name() + "() {\n  return 1;\n}\n"
}

func (self himp7Part) test() string {
	return "import { expect, test } from \"vitest\";\nimport { " + self.name() + " } from \"./" + self.name() + "\";\ntest(\"" + self.name() + " counts\", () => expect(" + self.name() + "()).toBe(1));\n"
}

// Dana's eval suite with drafts of the rule, and what the drafting model was sent.
type himp7Suite struct {
	*tmplHostedWorld
	// The address at which build1 reaches the repository's host, as Python names it.
	address string

	stateLock sync.Mutex
	// Each drafting session's request, in order.
	sessions []string
	// Scripts the drafts' arms, given the first session's request. Nil scripts none.
	drawn func(request string) error
	// Agents scripted so far.
	agents int
}

// Runs body in a world whose repository holds count merged pull requests, each with one part and the test that fails
// without it.
func withHimp7Suite(t *testing.T, name string, count int, body func(context.Context, testing.TB, *himp7Suite, *caseClose), options ...func(t testing.TB, world *tmplChecksWorld)) {
	t.Helper()
	closing := newCaseClose(t, "HIMP-7", nil)
	closing.leaveOut("the seller is the test's own script, whose charges the case holds to the run's record, and the broker sees Dana's raise alone", sidecartest.CaseCheckMoney)
	prices := map[string]uint64{tmplPaidModelName: himp7WorkerNanoUsd, himp7DraftModel: himp7DraftNanoUsd}
	withTmplSellerWorld(t, closing, name, map[string]map[string]string{"web": himp7Web()}, prices, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		for index := range count {
			part := himp7Part(index)
			world.mergePart(ctx, t, index, part.title(), map[string]string{part.file(): part.source(), strings.TrimSuffix(part.file(), ".ts") + ".test.ts": part.test()})
		}
		proxy, err := url.Parse(world.git.ProxyUrl())
		if err != nil {
			t.Fatal(err)
		}
		// what no agent may reach is there for anyone else
		connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxy.Host)
		if err != nil {
			t.Fatalf("reach the repository's host: %v", err)
		}
		if err := connection.Close(); err != nil {
			t.Fatal(err)
		}
		self := &himp7Suite{tmplHostedWorld: world, address: fmt.Sprintf("(%q, %s)", proxy.Hostname(), proxy.Port())}
		world.paid.watch = self.watch
		// build1 reads its paths again after each of hundreds of runs
		closing.currentCapture().HoldChunks()
		body(ctx, t, self, closing)
	}, options...)
}

// Keeps what the drafting model is sent, and has the drafts' arms scripted before its first answer.
func (self *himp7Suite) watch(call *sidecar.InferCall) error {
	if call.Entry.Model != himp7DraftModel {
		return nil
	}
	request := ""
	for _, message := range call.Request.Messages {
		request += message.Text() + "\n"
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sessions = append(self.sessions, request)
	if len(self.sessions) != 1 || self.drawn == nil {
		return nil
	}
	return self.drawn(request)
}

// Scripts three runs of one arm for each of parts, the first passes of which write what the task asks for. Every agent
// first proves its room: its own arm's text, its task's base commit with nothing later, no repository to fetch into and
// no way to the host. rule is "" for no rule.
func (self *himp7Suite) arm(t testing.TB, rule string, passes map[himp7Part]int, input uint64) []*computetest.ScriptedTurn {
	line := func(text string) string { return strings.Split(strings.TrimSpace(text), "\n")[2] }
	usage := &sidecar.InferUsage{InputTokens: input, OutputTokens: himp7OutputTokens}
	turns := []*computetest.ScriptedTurn{}
	for _, part := range slices.Sorted(maps.Keys(passes)) {
		prompt, holds := "Your task:\n"+part.title(), "test ! -e "+himp7File
		if rule != "" {
			prompt = "This repository's rules, from " + himp7File + ":\n" + rule + "\n\n" + prompt
			holds = "grep -q -x -F '" + line(rule) + "' " + himp7File
		}
		sealed := []string{holds,
			fmt.Sprintf("test \"$(ls src | grep -c module)\" -eq %d", (int(part)+1)/2),
			"! ls " + part.module() + " 2> /dev/null | grep -q " + part.name(),
			"test ! -e .git", "git --version > /dev/null", "! git fetch -q 2> /dev/null",
			"python3 -I -c 'import socket, sys\ntry:\n  socket.create_connection(" + self.address + ", 5)\nexcept OSError:\n  sys.exit(0)\nsys.exit(1)'"}
		for run := range 3 {
			self.agents++
			id := fmt.Sprintf("agent-%d", self.agents)
			command := slices.Clone(sealed)
			if run < passes[part] {
				command = append(command, "mkdir -p "+part.module(), "printf '"+strings.ReplaceAll(part.source(), "\n", `\n`)+"' > "+part.file())
			}
			turns = append(turns,
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Usage: usage,
					ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: "bash", Arguments: tmplChecksRequest(t, map[string]string{"command": strings.Join(append(command, "echo '"+himp7Sealed+"'"), " && ")})}}},
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Usage: usage, Text: []string{part.said()}})
		}
	}
	return turns
}

// Scripts the suite's own three arms over the first count parts, and the writer. The rule passes one run more on every
// other task, and its rewording one run fewer than it on one.
func (self *himp7Suite) arms(t testing.TB, rule string, count int) {
	t.Helper()
	alone, ruled := map[himp7Part]int{}, map[himp7Part]int{}
	for index := range count {
		alone[himp7Part(index)], ruled[himp7Part(index)] = 1, himp7Passes(index)
	}
	reworded := maps.Clone(ruled)
	reworded[0]--
	// the bare prompt is a part of the others, so its turns come last
	if err := self.model.Script(slices.Concat([]*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{AfterUserText: "Word the text below another way."}, Text: []string{himp7Reworded},
		Usage: &sidecar.InferUsage{InputTokens: himp7RewordInputTokens, OutputTokens: himp7RewordOutputTokens}}},
		self.arm(t, rule, ruled, himp7InputTokens), self.arm(t, himp7Reworded+"\n", reworded, himp7InputTokens), self.arm(t, "", alone, himp7InputTokens))...); err != nil {
		t.Fatal(err)
	}
}

// Scripts the two drafting sessions' answers.
func (self *himp7Suite) drafts(t testing.TB, agents, needs string) {
	t.Helper()
	// what each session is asked for, by its own words (DESIGN-COMPUTE 54.5)
	turn := func(asked, answer string) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: himp7DraftPick, AfterUserText: asked}, Text: []string{answer},
			Usage: &sidecar.InferUsage{InputTokens: himp7DraftInputTokens, OutputTokens: himp7DraftOutputTokens}}
	}
	if err := self.model.Script(turn("Improve how the agents work: ", agents), turn("Improve what they know of this repository: ", needs)); err != nil {
		t.Fatal(err)
	}
}

// The parts whose runs a drafting session's request holds, of the first count.
func himp7Drawn(request string, count int) []himp7Part {
	drawn := []himp7Part{}
	for index := range count {
		if part := himp7Part(index); strings.Contains(request, part.said()) {
			drawn = append(drawn, part)
		}
	}
	return drawn
}

// Holds that the drafting sessions read three runs of each drawn part, both the same, with whether each passed and the
// failed ones first, and nothing of a test, its output or a verdict (DESIGN-COMPUTE 54.5).
func (self *himp7Suite) checkSessions(t testing.TB, count int) []himp7Part {
	t.Helper()
	self.stateLock.Lock()
	sessions := slices.Clone(self.sessions)
	self.stateLock.Unlock()
	if len(sessions) != 2 {
		t.Fatalf("the drafting model had %d sessions, want 2", len(sessions))
	}
	drawn := himp7Drawn(sessions[0], count)
	if len(drawn) != count/4 || !slices.Equal(drawn, himp7Drawn(sessions[1], count)) {
		t.Fatalf("the sessions read runs of %v and %v, a quarter of %d tasks", drawn, himp7Drawn(sessions[1], count), count)
	}
	passed := 0
	for _, part := range drawn {
		passed += himp7Passes(int(part))
	}
	for _, request := range sessions {
		if !strings.Contains(request, strings.TrimSpace(himp7Written)) {
			t.Errorf("a drafting session was not shown the rule:\n%.2000s", request)
		}
		for _, part := range drawn {
			// each run's own trajectory and its last words
			if runs := strings.Count(request, part.said()); runs != 6 {
				t.Errorf("a drafting session read %s %d times, not in three runs' trajectories and outputs", part.said(), runs)
			}
		}
		// past the Harness's own words: the runs, of which it is told that they passed or failed and nothing of why
		_, shown, _ := strings.Cut(request, "Below are their runs, the failed ones first.")
		if passes, fails := himp7PassedRun.FindAllStringIndex(shown, -1), himp7FailedRun.FindAllStringIndex(shown, -1); len(passes) != passed || len(fails) != 3*len(drawn)-passed ||
			passes[0][0] < fails[len(fails)-1][0] {
			t.Errorf("a drafting session was shown %d passed and %d failed runs, want %d and %d with the failed ones first", len(passes), len(fails), passed, 3*len(drawn)-passed)
		}
		for _, secret := range []string{".test.ts", "expect(", "toBe(", "fullName", "retryCount", "verdict", "success"} {
			if shown == "" || strings.Contains(shown, secret) {
				t.Errorf("a drafting session read %q, a test or a verdict", secret)
			}
		}
	}
	return drawn
}

// Holds that every scripted agent found its room sealed, and that no model was told of a test.
func (self *himp7Suite) checkRooms(t testing.TB) {
	t.Helper()
	sealed := 0
	for _, call := range self.model.Calls() {
		messages := call.Request.Messages
		if last := messages[len(messages)-1]; last.ToolCallId != "" && strings.Contains(last.Text(), himp7Sealed) {
			sealed++
		}
		for _, message := range messages {
			text, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(text), ".test.ts") || strings.Contains(string(text), "expect(") {
				t.Fatalf("a model was told of a test: %s", text)
			}
		}
	}
	if sealed != self.agents {
		t.Errorf("%d of %d agents had a room with their task's base commit, no later history and no way out", sealed, self.agents)
	}
}

// Holds that every run of the program's agents that build1 keeps is marked, the drafting sessions' among them.
func (self *himp7Suite) checkTainted(ctx context.Context, t testing.TB, program sidecar.Id) {
	t.Helper()
	runs, err := self.room.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	kept, err := runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, run := range kept {
		if run.Program == nil || *run.Program != program {
			continue
		}
		if count++; !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintEnclaveContainer) {
			t.Errorf("the run %s of %q is tainted %t for %v", run.RunId, run.AgentName, run.Tainted, run.TaintReasons)
		}
	}
	// the writer, two sessions and the agents, each a run of its own
	if count < self.agents+3 {
		t.Errorf("build1 keeps %d runs of the program, and %d agents worked", count, self.agents)
	}
}

// Asks for the suite from its preview in Dana's app and approves it on her phone, whose card says each of words, then
// merges its install.
func (self *himp7Suite) install(ctx context.Context, t testing.TB, model string, words ...string) (*sidecar.ProgramTemplatePreview, *sidecar.ProgramTemplateResult) {
	t.Helper()
	asked := &sidecar.ProgramTemplateRequest{Template: "evals", Repository: himp7Repository, DraftModel: model}
	raw, err := self.laptop.app.Programs().Preview(tmplChecksRequest(t, asked))
	preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	if !preview.CanInstall || len(preview.MissingPins) != 0 || (preview.Drafts != nil) != (model != "") {
		t.Fatalf("the preview with the drafting model %q is %s", model, raw)
	}
	request, shown := self.ask(ctx, t, asked, preview)
	requireTmplInstallSays(t, "the phone's card", shown.Text, words...)
	self.allow(ctx, t, shown)
	installed := self.installed(ctx, t, request, "evals", himp7Repository, "ur/evals/install", 1)
	pull := self.installPull(t, himp7Repository, installed)
	for _, run := range self.ci(ctx, t, himp7Repository, pull.Head) {
		if run.Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the install of the eval suite turned the repository's CI red: %s", tmplChecksCi(run))
		}
	}
	self.merge(ctx, t, himp7Repository, pull.Number, tmplChecksDana)
	return preview, installed
}

// Monday's one request for more, kind 21, with the plan, the drafts' part of the price and the smallest effect. No
// agent has run before Dana's yes.
func (self *himp7Suite) raise(ctx context.Context, t testing.TB, count int, words ...string) {
	t.Helper()
	calls := len(self.model.Calls())
	self.evalsMonday(ctx, t)
	shown := self.parked(ctx, t, fmt.Sprintf(himp7Plan, count, 9*count))
	requireTmplInstallSays(t, "the phone's request", shown.Text, append(words, "budget to $", "Smallest detectable effect: ", "of it is up to two drafts of each, by "+himp7DraftPick+".")...)
	if shown.Action != "compute_budget_raise" || len(self.model.Calls()) != calls {
		t.Fatalf("the phone asks for a %s, after %d calls of a model", shown.Action, len(self.model.Calls())-calls)
	}
	self.paid.follow(ctx, self.room)
	self.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
}

// The report that a run's record names, as build1 keeps it sealed. The laptop holds its words alone.
func (self *himp7Suite) report(t testing.TB, program sidecar.Id, ref *sidecar.ProgramTemplateEvalRef) *sidecar.ProgramTemplateReportView {
	t.Helper()
	if raw, err := self.laptop.app.Programs().TemplateRuleReport(program.String(), himp7File); err == nil || !strings.Contains(err.Error(), "agents' enclave that measured it") {
		t.Fatalf("the laptop answers the report with %s: %v", raw, err)
	}
	view, err := sidecar.ProgramTemplateKeptReportForTest(self.room.Sidecar(), program, ref)
	if err != nil {
		t.Fatalf("read the report where it was measured: %v", err)
	}
	return view
}

// See TestE2eUserHimp7.
func testHimp7(t *testing.T) {
	defer watchTmplHeap(t, "templateEval", "harnessAgent", "privacyMatcher", "CaseClose", "foldRun", "Folder")()
	const count = 36
	qualification := qualifyUserReview(t, "HIMP-7", 3)
	withHimp7Suite(t, "dana-himp-drafts", count, func(ctx context.Context, t testing.TB, world *himp7Suite, closing *caseClose) {
		// Step 1. the preview says what the drafts' arms add to a run's cost: two sessions of at most two attempts at $0.31
		// each (DESIGN-COMPUTE 54.5), and 180 runs at $0.0465 for the most tasks a draft is ever measured on. The run's budget
		// stands at Dana's ceiling already
		const extra = 4*310_000*himp7DraftNanoUsd + 180*310_000*himp7WorkerNanoUsd
		preview, installed := world.install(ctx, t, himp7DraftPick, "Drafts use "+himp7DraftPick+" (", "Two private sessions and comparisons add up to $9.61 per run.")
		if preview.Drafts.Model != himp7DraftPick || preview.Drafts.ExtraNanoUsd != extra || preview.RunNanoUsd != himp7RunCap {
			t.Fatalf("the preview prices the drafts as %+v in a run of %d", preview.Drafts, preview.RunNanoUsd)
		}
		qualification.checkpoint(t, world.World)

		// the drafts' arms are scripted once the draw is known: one draft moves a task each way and costs 16% more, the other
		// passes one run more on 7 tasks, each beside another of its module's
		world.arms(t, himp7Written, count)
		world.drafts(t, himp7Twice, himp7Fixtures)
		world.drawn = func(request string) error {
			drawn := himp7Drawn(request, count)
			twice, fixtures, modules, moves, more := map[himp7Part]int{}, map[himp7Part]int{}, map[string]int{}, map[int]string{}, 0
			for index := range count {
				part, passes := himp7Part(index), himp7Passes(index)
				if slices.Contains(drawn, part) {
					continue
				}
				twice[part], fixtures[part] = passes, passes
				if move := 3 - 2*passes; moves[move] == "" && moves[-move] != part.module() {
					moves[move] = part.module()
					twice[part] += move
				}
				if modules[part.module()]++; modules[part.module()] == 2 && more < 7 {
					more++
					fixtures[part]++
				}
			}
			return world.model.Script(append(world.arm(t, himp7Twice+"\n", twice, himp7TwiceInputTokens), world.arm(t, himp7Fixtures+"\n", fixtures, himp7InputTokens)...)...)
		}

		// the cost passes the run's budget, and Dana raises it once
		before, pushes := world.files(ctx, t, himp7Repository), len(world.git.Pushes())
		world.raise(ctx, t, count, " a run, from $10.00", "about $24.72. Smallest detectable effect: 67 points. $9.61 of it is up to two drafts")

		// Step 4. what helps waits for her tap, and until then nothing left build1
		shown := world.parked(ctx, t, "Open pull request: Eval suite: 1 change to a rule in "+himp7Repository)
		if len(world.git.Pushes()) != pushes || !maps.Equal(world.files(ctx, t, himp7Repository), before) {
			t.Fatal("the program pushed or changed the repository before Dana's tap")
		}
		qualification.checkpoint(t, world.World)
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		result := world.evalsResult(ctx, t, installed, 2)
		t.Logf("486 runs of agents took %s", time.Duration(result.Millis)*time.Millisecond)
		if result.Changes == nil || len(result.Reports) != 1 {
			t.Fatalf("Monday came to %+v", result)
		}
		// the ordinary arms: the rule helps against none
		if result.Words != "Eval suite: "+himp7File+" helps: +17 points, 95% interval +17 to +17, more than its rewording's spread of 1; pull request "+result.Changes.Pull+" is ready for review" ||
			len(result.Notes) != 0 {
			t.Errorf("Monday came to %+v", result)
		}

		// Step 2. the drafting model read the rule's runs of 9 tasks, and both drafts ran on the other 27 alone
		drawn := world.checkSessions(t, count)
		if left := world.model.Remaining(); left != 0 || world.agents != 9*count+6*(count-len(drawn)) {
			t.Errorf("%d of the turns of %d agents were never asked for", left, world.agents)
		}
		world.checkRooms(t)
		world.checkTainted(ctx, t, installed.Program)
		tokens := func(agents, input uint64) uint64 { return 2 * agents * (input + himp7OutputTokens) }
		if spent := himp7WorkerNanoUsd*(himp7RewordInputTokens+himp7RewordOutputTokens+tokens(9*count+3*27, himp7InputTokens)+tokens(3*27, himp7TwiceInputTokens)) +
			2*himp7DraftNanoUsd*(himp7DraftInputTokens+himp7DraftOutputTokens); result.NanoUsd != spent {
			t.Errorf("the run says it cost %d nano-dollars, and its calls %d", result.NanoUsd, spent)
		}

		// Step 3. both verdicts, against the rule as written
		view := world.report(t, installed.Program, &result.Reports[0])
		if plan := view.Report.Preview; plan.Tasks != count || plan.Arms != 3 || plan.TotalRuns != 9*count || len(view.Drafts) != 2 {
			t.Fatalf("the report has %d drafts beside %+v", len(view.Drafts), plan)
		}
		twice, fixtures := view.Drafts[0], view.Drafts[1]
		// but the lines around the change
		changed := slices.DeleteFunc(fixtures.Change.DiffLines(), func(line string) bool { return strings.HasPrefix(line, "  ") })
		// no detectable difference at a higher cost, by its verdict's name in DESIGN-COMPUTE 41.19
		if twice.Report.Verdict != "costs more for nothing" || twice.Report.Scope != himp7Agents || tmpl15Points(twice.Report.Gain) != 0 || twice.Report.Low >= 0 || twice.Report.High <= 0 ||
			twice.Report.ProposedRule != "" || twice.After.NanoUsdPerPass <= twice.Before.NanoUsdPerPass {
			t.Errorf("the draft that changes nothing but cost: %+v with %+v", twice, twice.Report)
		}
		if fixtures.Report.Verdict != "helps" || fixtures.Report.Scope != himp7Needs || tmpl15Points(fixtures.Report.Gain) != 9 || fixtures.Report.Low <= sidecar.DefaultProgramSettings().EvalMargin ||
			fixtures.Model != himp7DraftPick || !slices.Equal(changed, []string{"- Run `npm test` before you finish.", "+ " + strings.Split(himp7Fixtures, "\n")[2]}) {
			t.Errorf("the draft that names the fixtures: %+v with %+v", fixtures, fixtures.Report)
		}

		// Step 4. one pull request with the helping draft's diff and its report
		delivery := result.Changes
		if delivery == nil || delivery.State != sidecar.ProgramTemplateDeliveryReady || delivery.Title != "Eval suite: 1 change to a rule" || len(delivery.Findings) != 1 ||
			delivery.Findings[0].Change != sidecar.ProgramTemplateChangeDraft || delivery.Findings[0].Rule != himp7Needs {
			t.Fatalf("the draft went out as %+v", delivery)
		}
		pulls := world.pulls(t, himp7Repository, "ur/evals/")
		if len(pulls) != 1 || fmt.Sprint(pulls[0].Number) != delivery.Pull || !pulls[0].Open || pulls[0].Draft || pulls[0].HeadCommit != delivery.Head {
			t.Fatalf("the host holds %+v", pulls)
		}
		requireTmplInstallSays(t, "the description", pulls[0].Body, "- edit `"+himp7File+"` for "+himp7Needs, "Drafted from 9 tasks, measured on 27")
		_, quoted, _ := strings.Cut(pulls[0].Body, "```json\n")
		quoted, _, _ = strings.Cut(quoted, "\n```")
		report := &sidecar.ProgramEvalDraftReport{}
		if err := json.Unmarshal([]byte(quoted), report); err != nil {
			t.Fatalf("the description quotes no report: %v\n%s", err, pulls[0].Body)
		}
		if report.ProposedRule != himp7Fixtures+"\n" || report.Verdict != "helps" || report.Gain != fixtures.Report.Gain || len(report.Preview.DraftedFrom) != 9 || len(report.Preview.MeasuredOn) != 27 {
			t.Errorf("the description's report is %+v", report)
		}
		for index := range count {
			part := himp7Part(index)
			names := report.Preview.MeasuredOn
			if slices.Contains(drawn, part) {
				names = report.Preview.DraftedFrom
			}
			if !slices.ContainsFunc(names, func(name string) bool { return strings.HasSuffix(name, " "+part.title()) }) {
				t.Errorf("the report puts %q on the wrong side of the draw: drafted from %q", part.title(), report.Preview.DraftedFrom)
			}
		}
		if strings.Contains(pulls[0].Body, "twice") {
			t.Errorf("the description speaks of the draft that helps nothing:\n%s", pulls[0].Body)
		}

		// nothing is merged, and the rule is as it was until Dana merges it
		if after := world.files(ctx, t, himp7Repository); !maps.Equal(after, before) {
			t.Fatalf("the open pull request changed main: %q", after[himp7File])
		}
		world.merge(ctx, t, himp7Repository, pulls[0].Number, tmplChecksDana)
		before[himp7File] = himp7Fixtures + "\n"
		if merged := world.files(ctx, t, himp7Repository); !maps.Equal(merged, before) {
			t.Fatalf("the pull request changes more than the rule: %q", merged[himp7File])
		}
		for _, push := range world.git.Pushes() {
			if !strings.HasPrefix(push.Ref, "refs/heads/ur/evals/install") && !strings.HasPrefix(push.Ref, "refs/heads/ur/evals/rules-") {
				t.Fatalf("the program pushed %s", push.Ref)
			}
		}
		if waiting := world.pending(t); len(waiting) != 0 {
			t.Errorf("the phone still asks %q", waiting)
		}

		qualification.checkpoint(t, world.World)
		closing.Effects().Did(tmplDelivery, himp7Repository+": Eval suite: 1 change to a rule")
		world.unshown("the source", "the rule", "the idle draft", "the helping draft", "a task")
		asks := progApproval(tmplChecksRunner)
		// a rewording, two drafting sessions and two calls of each agent
		world.closes(ctx, t, 1+2+2*world.agents, slices.Concat(tmplApproved, asks, asks), map[string]string{"the source": tmplChecksCanary, "the repository": himp7Repository, "the rule": "before you finish",
			"the idle draft": "read its whole output twice", "the helping draft": "its fixtures live in", "a task": himp7Part(7).title(), "the plan": "Smallest detectable effect"})
		qualification.finish(t)
	}, func(t testing.TB, world *tmplChecksWorld) {
		// a busy host takes the 486 agents past the case's five minutes, which its close fails it for, and shows its other
		// steps none the less. The agents wait on the vault, not for a processor, and each batch for its last agent, so an
		// arm's 108 work in two batches
		world.life, world.runWait, world.parallel = 18*time.Minute, 15*time.Minute, 54
	})
}

// HIMP-7's Also. With drafts off, the suite runs its three arms and asks no drafting model. Once Dana turned them on
// from the suite's page, a drafting model that would keep the rule as it is adds no arm and proposes nothing.
func TestE2eUserHimp7Keeps(t *testing.T) {
	const count = 8
	qualification := qualifyUserReview(t, "HIMP-7 keeps", 2)
	withHimp7Suite(t, "dana-himp-keeps", count, func(ctx context.Context, t testing.TB, world *himp7Suite, closing *caseClose) {
		preview, installed := world.install(ctx, t, "")
		if preview.RunNanoUsd != himp7RunCap {
			t.Fatalf("a run without drafts may cost %d", preview.RunNanoUsd)
		}
		measured := func(run, sessions int, words string) {
			t.Helper()
			result := world.evalsResult(ctx, t, installed, run)
			if left := world.model.Remaining(); result.Words != "Eval suite: "+himp7File+" no detectable difference: "+words || len(result.Reports) != 1 || result.Changes != nil || len(result.Notes) != 0 || left != 0 {
				t.Fatalf("run %d came to %+v, with %d turns left", run, result, left)
			}
			if len(world.sessions) != sessions {
				t.Fatalf("after run %d the drafting model had %d sessions, want %d", run, len(world.sessions), sessions)
			}
			if view := world.report(t, installed.Program, &result.Reports[0]); view.Report.Preview.Arms != 3 || view.Report.Preview.TotalRuns != 9*count || len(view.Drafts) != 0 {
				t.Fatalf("run %d measured %+v with %d drafts", run, view.Report.Preview, len(view.Drafts))
			}
		}
		before, pushes := world.files(ctx, t, himp7Repository), len(world.git.Pushes())
		world.arms(t, himp7Written, count)
		// evs took a push of the run's record and its answer is lost: the run stands in the vault once, with one report
		ran := qualification.disturb(t, world.World, userLostPush(1, world.vault))
		world.evalsMonday(ctx, t)
		measured(2, 0, "too few tasks to tell")
		ran()
		// with drafts off a run measures the rule and proposes nothing
		if pulls := world.pulls(t, himp7Repository, "ur/evals/"); len(pulls) != 0 || len(world.git.Pushes()) != pushes || !maps.Equal(world.files(ctx, t, himp7Repository), before) {
			t.Errorf("a run without drafts left %+v and %d pushes", pulls, len(world.git.Pushes())-pushes)
		}

		// on, for a rule she just edited, which is due again
		dana := &himp7Dana{tmplChecksWorld: world.tmplChecksWorld, program: installed.Program}
		approved := qualification.disturb(t, world.World, userLostPushBy(world.phone.core.Identity().ClientId, world.vault))
		dana.choose(ctx, t, himp7DraftPick, "Drafts use "+himp7DraftPick+" (", "Two private sessions and comparisons add up to $9.61 per run.")
		approved()
		edited := strings.Replace(himp7Written, "Run `npm test`", "Always run `npm test`", 1)
		world.commit(ctx, t, himp7Repository, "Say when the tests run", map[string]string{himp7File: edited})
		world.arms(t, edited, count)
		world.drafts(t, "Keep the rule as it is.", "keep the rule as it is")
		world.raise(ctx, t, count, " a run, from $10.00", "$9.61 of it is up to two drafts")
		// the first week's runs gave the spread, 0.178 over the 8 tasks' differences of 1/3 and 0: 2.8 of it over the root of
		// their 4 modules is what 80 weeks in 100 would show
		measured(3, 2, "it may help or hurt by up to 25 points")
		if drawn := himp7Drawn(world.sessions[0], count); len(drawn) != 2 {
			t.Errorf("the drafting model read the runs of %v, a quarter of 8 tasks", drawn)
		}
		world.checkRooms(t)
		if text := world.files(ctx, t, himp7Repository)[himp7File]; text != edited {
			t.Errorf("the rule became %q", text)
		}
		if pulls := world.pulls(t, himp7Repository, "ur/evals/"); len(pulls) != 0 {
			t.Errorf("a kept rule proposes %+v", pulls)
		}

		closing.Effects().Refused(tmplDelivery, himp7Repository+": Eval suite: 1 change to a rule")
		world.unshown("the source", "the rule", "a task")
		// twice a rewording and three arms, and two drafting sessions
		world.closes(ctx, t, 2+2+2*world.agents, slices.Concat(tmplApproved, tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"the source": tmplChecksCanary, "the repository": himp7Repository,
			"the rule": "before you finish", "a task": himp7Part(7).title(), "the plan": "Smallest detectable effect"})
		qualification.finish(t)
	}, func(t testing.TB, world *tmplChecksWorld) {
		// twice 72 agents have the case's five minutes. They wait on the vault, not for a processor, and each batch for its
		// last agent, so an arm's 24 work in one
		world.parallel = 24
	})
}
