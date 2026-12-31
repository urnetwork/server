//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-12 to TMPL-14 whole: the Monday runs of mutation testing, properties and the dead-code sweep over the pinned
// tools of testdata/tmpl/ci.py, with what each delivers, asks and proposes over Dana's connection
// (user_tmpl_delivery_world_test.go, user_tmpl_weekly_world_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// A delivery's branch as the files it changes against main, an empty text for one it deletes.
func (self *tmplDeliveryWorld) delivered(ctx context.Context, t testing.TB, repository string, delivery *sidecar.ProgramTemplateRunDelivery) map[string]string {
	t.Helper()
	base := self.files(ctx, t, repository)
	branch, err := self.git.Files(ctx, repository, delivery.Branch)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string]string{}
	for name, text := range branch {
		if before, ok := base[name]; !ok || before != text {
			changed[name] = text
		}
	}
	for name := range base {
		if _, ok := branch[name]; !ok {
			changed[name] = ""
		}
	}
	return changed
}

// The text of a delivery's pull request.
func (self *tmplDeliveryWorld) body(t testing.TB, repository string, delivery *sidecar.ProgramTemplateRunDelivery) string {
	t.Helper()
	pull, err := self.git.Pull(repository, tmplDeliveryNumber(t, delivery))
	if err != nil {
		t.Fatal(err)
	}
	return pull.Body
}

// TMPL-12. Monday's agent writes a test for each of 4 survivors, and the pull request names each test's mutant once it
// passes five times on the unchanged code and fails on that mutant. The fifth is equivalent: a test for it is refused,
// and a "Changes checks:" pull request proposes ignoring it with the reason, which a mark never does. The score, 12 of
// 17, is recorded as it rises, and a change that lowers it has to be made up for the next Monday.
func TestE2eUserTmpl12(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-12", 2)
	closing := closeTmpl(t, "TMPL-12", nil)
	const (
		repository, added = "acme/api", "api/edge_test.go"
		ignored, record   = ".ur/mutation/ignored.json", ".ur/mutation/score.json"
		reason            = "equivalent, a square is never below zero"
		proposal          = "Changes checks: Mutation testing, 1 proposal"
	)
	files := map[string]string{
		"go.mod":            "module api.example\n\ngo 1.27\n",
		"api/limit.go":      "package api\n\nfunc Limit(n int) bool {\n\treturn n > 3\n}\n",
		"api/limit_test.go": "package api\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif !Limit(9) {\n\t\tt.Fatal(\"9 is within the limit\")\n\t}\n}\n",
	}
	withTmplWeeklyDeliveryWorld(t, closing, "dana-mutants", map[string]map[string]string{"api": files}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld, weekly *tmplWeeklyWorld) {
		installed, _ := world.install(ctx, t, "mutation", repository)
		settings := world.files(ctx, t, repository)[".gremlins.yaml"]
		weekly.merged(ctx, t, repository, "Limit everything", map[string]string{"api/limit.go": tmpl12Limits(),
			"api/limit_test.go": "package api\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif !Limit09(20) {\n\t\tt.Fatal(\"20 is within the limit\")\n\t}\n}\n"})

		edges := func(tests ...string) string { return "package api\n\nimport \"testing\"\n" + strings.Join(tests, "") }
		four := edges(tmpl12Test(0, ""), tmpl12Test(1, ""), tmpl12Test(2, ""), tmpl12Test(3, ""))
		job := weekly.work(repository, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			switch attempt {
			case 1:
				tree[added] = edges(tmpl12Test(0, ""), tmpl12Test(1, ""), tmpl12Test(2, ""), tmpl12Test(3, " // fails run 4 of 5"))
			case 2:
				tree[added] = four + tmpl12Test(4, "")
			case 3:
				tree[added] = four
			}
		}, words: func(int) string {
			return "CONDITIONALS_BOUNDARY at " + tmpl12Place(4) + ": " + reason
		}})
		world.monday(ctx, t, 1)
		survivors := []string{}
		for i := range 5 {
			survivors = append(survivors, "Gremlins "+tmpl12Place(i)+" CONDITIONALS_BOUNDARY")
		}
		requireTmplTold(t, job, survivors, "mutant test failed its filters: api.example/api/TestLimit03Edge didn't pass five runs on the unchanged code", "new test api.example/api/TestLimit04Edge has no mutant it fails on")
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: Mutation testing, 4 fixes in "+repository), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Mutation testing: 4 fixes")
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: "+proposal+" in "+repository), sdk.SidecarDecisionApprove)
		world.delivers(repository, proposal)
		run := world.result(ctx, t, installed, 1)
		fixes := requireTmplDelivery(t, "Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		// 12 of 17, which is 71%, became 16 of 17
		if run.Fixed != 4 || run.Left != 1 || run.Score == nil || run.Score.Killed != 16 || run.Score.Covered != 17 {
			t.Fatalf("Monday came to %+v with the score %+v", run, run.Score)
		}
		changed := world.delivered(ctx, t, repository, fixes)
		recorded := sidecar.ProgramTemplateMutationScore{}
		if err := json.Unmarshal([]byte(changed[record]), &recorded); err != nil || recorded != *run.Score {
			t.Fatalf("the branch records the score %q: %v", changed[record], err)
		}
		delete(changed, record)
		if !maps.Equal(changed, map[string]string{added: four}) {
			t.Fatalf("the fixes change %q", changed)
		}
		body := world.body(t, repository, fixes)
		for i := range 4 {
			requireTmplInstallSays(t, "the tests' pull request", body, fmt.Sprintf("TestLimit%02dEdge: passes 5 runs on the unchanged code and fails on CONDITIONALS_BOUNDARY at %s; coverage ", i, tmpl12Place(i)))
		}

		// the equivalent one is ignored by its line, with the reason, and only in the pull request of its own
		changes := run.Changes
		if changes == nil || changes.State != sidecar.ProgramTemplateDeliveryReady || len(changes.Findings) != 1 || changes.Findings[0].Change != sidecar.ProgramTemplateChangeIgnore || changes.Findings[0].Place != tmpl12Place(4) {
			t.Fatalf("Monday proposed %+v", changes)
		}
		proposed, rows := world.delivered(ctx, t, repository, changes), []map[string]string{}
		if err := json.Unmarshal([]byte(proposed[ignored]), &rows); err != nil || len(proposed) != 1 || len(rows) != 1 || rows[0]["file"] != "api/limit.go" || rows[0]["mutant"] != "CONDITIONALS_BOUNDARY" || rows[0]["reason"] != reason {
			t.Fatalf("the proposal changes %q: %v", proposed, err)
		}
		requireTmplInstallSays(t, "the proposal", world.body(t, repository, changes), reason)

		// a mark on it suppresses nothing by itself
		row := tmplChecksRow(world.checks(t, installed.Program), "Gremlins")
		if row == nil {
			t.Fatal("the program's checks have no Gremlins")
		}
		index := slices.IndexFunc(row.Findings, func(finding sidecar.ProgramTemplateFinding) bool { return finding.Place == tmpl12Place(4) })
		if index < 0 {
			t.Fatalf("Dana sees %+v", row.Findings)
		}
		if said := world.laptop.confirm(t, ctx, tmpl12Place(4), "y", "program", "checks", "mutation", "--not-useful="+row.Findings[index].Id.String()); !strings.Contains(said, "Marked not useful.") {
			t.Fatalf("the terminal's mark said %s", said)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		if after := world.files(ctx, t, repository); after[".gremlins.yaml"] != settings || after[ignored] != "" && strings.Contains(after[ignored], "limit.go") {
			t.Fatalf("a mark changed the repository's settings to:\n%s\n%s", after[".gremlins.yaml"], after[ignored])
		}
		if shown := world.laptop.run(t, ctx, "program", "checks", "mutation"); !strings.Contains(shown, "Mutation score 94%: 16 of 17 covered mutants caught") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, fixes), tmplChecksDana)
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, changes), tmplChecksDana)

		// Cleo's change has 3 mutants no test sees: one more test isn't enough, and the ignored one asks for none
		window := "package api\n"
		for i := range 3 {
			window += fmt.Sprintf("\nfunc Window%02d(n int) bool {\n\treturn n > %d // mutant: CONDITIONALS_BOUNDARY LIVED\n}\n", i, i)
		}
		weekly.merged(ctx, t, repository, "Windows", map[string]string{"api/window.go": window})
		windows := func(count int) string {
			text := edges()
			for i := range count {
				text += fmt.Sprintf("\nfunc TestWindow%02dEdge(t *testing.T) {\n\tif Window%02d(%d) {\n\t\tt.Fatal(\"%d is over the window\")\n\t}\n}\n", i, i, i, i)
			}
			return text
		}
		job = weekly.work(repository, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["api/window_test.go"] = windows([]int{1, 3, 3}[attempt-1])
		}})
		// evs refuses the reads that prove the run's approval at first: it goes on with the attempts it has
		proved := qualification.disturb(t, world.World, tmplRefusedProof(world.room.Sidecar()))
		world.monday(ctx, t, 2)
		proved()
		if len(job.told) != 2 || strings.Contains(job.told[0], tmpl12Place(4)) || !strings.Contains(job.told[1], "is below the recorded 16 of 17 (94%)") {
			t.Fatalf("the second Monday's attempts were told %q", job.told)
		}
		shown := world.waiting(ctx, t, "Open pull request: Mutation testing, 3 fixes in "+repository)
		// evs has her yes, and her phone never heard so
		answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		answered()
		world.delivers(repository, "Mutation testing: 3 fixes")
		run = world.result(ctx, t, installed, 2)
		fixes = requireTmplDelivery(t, "the second Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if run.Fixed != 3 || run.Score == nil || run.Score.Killed != 19 || run.Changes != nil {
			t.Fatalf("the second Monday came to %+v with the score %+v", run, run.Score)
		}
		if changed = world.delivered(ctx, t, repository, fixes); changed["api/window_test.go"] != windows(3) || changed[record] == "" || len(changed) != 2 {
			t.Fatalf("the second Monday's fixes change %q", changed)
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner), progApproval(tmplChecksRunner)), map[string]string{"mutant": "CONDITIONALS_BOUNDARY", "test": "TestLimit00Edge", "mark": "not_useful", "reason": reason})
		qualification.finish(t)
	})
}

// TMPL-13. The checks of the encoder find nothing, so Monday asks its agent for the round trip it has no property for:
// one that hides the bug behind what it discards doesn't count, and the one that finds it is delivered with the fix and
// the failing input as its example. Ten minutes of fuzzing the parser find a crash that comes back one time in three, so
// there is no fix, and it waits on Dana in a thread with its hits. The quiet target's result says how long it ran.
func TestE2eUserTmpl13(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-13", 2)
	closing := closeTmpl(t, "TMPL-13", nil)
	const pipeline, api = "acme/pipeline", "acme/api"
	target := func(name string) string {
		return "\nfunc " + name + "(f *testing.F) {\n\tf.Add([]byte{7})\n\tf.Fuzz(func(t *testing.T, body []byte) { Parse(body) })\n}\n"
	}
	withTmplWeeklyDeliveryWorld(t, closing, "dana-properties", map[string]map[string]string{
		"pipeline": {"pyproject.toml": "[project]\nname = \"pipeline\"\nversion = \"1\"\n", "uv.lock": "version = 1\n", "pipeline/encode.py": tmpl13Encode,
			tmpl13File: "from pipeline.encode import decode, encode\n\n\ndef test_two():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"},
		"api": {"go.mod": "module api.example\n\ngo 1.27\n", "api/parser.go": "package api\n\nfunc Parse(body []byte) byte {\n\tif len(body) == 0 {\n\t\treturn 0\n\t}\n\treturn body[0]\n}\n",
			"api/parser_test.go": "package api\n\nimport \"testing\"\n\nfunc TestParse(t *testing.T) {\n\tif Parse([]byte{7}) != 7 {\n\t\tt.Fatal(\"lost a byte\")\n\t}\n}\n"},
	}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld, weekly *tmplWeeklyWorld) {
		installed := map[string]*sidecar.ProgramTemplateResult{}
		for _, repository := range []string{pipeline, api} {
			installed[repository], _ = world.install(ctx, t, "properties", repository)
		}
		weekly.merged(ctx, t, api, "Fuzz the parser", map[string]string{
			"api/parser.go":    "package api\n\nfunc Parse(body []byte) byte {\n\tif len(body) == 0 {\n\t\treturn 0\n\t}\n\treturn body[len(body)-1] // crashes FuzzParser 1 in 3, 4 hits\n}\n",
			"api/fuzz_test.go": "package api\n\nimport \"testing\"\n" + target("FuzzParser") + target("FuzzQuiet")})

		old := "\n\ndef test_two():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"
		fixed := tmpl13Property("@example([\"a,b\"])\n", "words") + old
		job := weekly.work(pipeline, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			switch attempt {
			case 1:
				// the bug hidden behind what the property no longer tries
				tree[tmpl13File] = tmpl13Property("", "words and \",\" not in \"\".join(words)") + old
			case 2:
				tree[tmpl13File], tree["pipeline/encode.py"] = tmpl13Property("", "words")+old, tmpl13Fixed
			case 3:
				tree[tmpl13File] = fixed
			}
		}})
		// build1 claims the first of the two runs and hears no answer
		claimed := qualification.disturb(t, world.World, tmplLostPush(world.room.Sidecar(), 1))
		world.monday(ctx, t, 2)
		claimed()
		requireTmplTold(t, job, []string{"pipeline/encode.py: encode and decode (a round trip)"}, "invalid property or missing regression: tests.test_encode/test_round_trip: it discarded 50 of 100 inputs, and fewer than one in ten may be",
			"invalid property or missing regression: tests.test_encode/test_round_trip: it keeps no input that failed")
		shown := world.waiting(ctx, t, "Open pull request: Property tests and fuzzing, 1 fix in "+pipeline)
		// evs refuses her yes at first, and her phone keeps it
		answered := qualification.disturb(t, world.World, tmplRefusedPush(world.phone.core, 1))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		answered()
		world.delivers(pipeline, "Property tests and fuzzing: 1 fix")
		run := world.result(ctx, t, installed[pipeline], 1)
		fix := requireTmplDelivery(t, "the encoder's Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if changed := world.delivered(ctx, t, pipeline, fix); !maps.Equal(changed, map[string]string{"pipeline/encode.py": tmpl13Fixed, tmpl13File: fixed}) {
			t.Fatalf("the property's pull request changes %q", changed)
		}
		requireTmplInstallSays(t, "the property's pull request", world.body(t, pipeline, fix), "test_round_trip", "- `pipeline/encode.py`")

		// the parser: nobody was asked for a fix, and nothing left
		const crash, quiet = "Flaky crash in api/FuzzParser: 1 of 3, 4 hits", "api/FuzzQuiet: 10 CPU-minutes, coverage flat since minute 6"
		run = world.result(ctx, t, installed[api], 1)
		if said := []string{}; run.Delivery != nil || run.Attempts != 0 || func() bool {
			for _, note := range run.Notes {
				said = append(said, note.Text)
			}
			slices.Sort(said)
			return !slices.Equal(said, []string{crash, quiet})
		}() {
			t.Fatalf("the parser's Monday came to %+v", run)
		}
		if row := world.thread(ctx, t, "problem", crash); row.WaitsOn != "person" {
			t.Fatalf("the flaky crash waits as %+v", row)
		}
		printed := world.laptop.run(t, ctx, "program", "checks", installed[api].Program.String())
		if !strings.Contains(printed, crash) || !strings.Contains(printed, quiet) || strings.Contains(strings.ToLower(printed), "no bugs") {
			t.Fatalf("ur program checks shows:\n%s", printed)
		}
		if pulls := world.pulls(t, api, "ur/properties/"); len(pulls) != 0 {
			t.Fatalf("a crash that comes and goes opened %+v", pulls)
		}
		// what a run left behind it is in no repository, nor in Dana's own copy
		for _, repository := range []string{pipeline, api} {
			for name := range world.files(ctx, t, repository) {
				if strings.Contains(name, "testdata/fuzz") || strings.Contains(name, ".hypothesis") {
					t.Fatalf("%s holds %s", repository, name)
				}
			}
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"source": "from pipeline.encode import", "target": "FuzzParser", "property": "test_round_trip"})
		qualification.finish(t)
	})
}

// TMPL-14 on its TypeScript and Go repositories. Monday deletes the export whose flag is gone and names that flag's
// removal; the export nothing speaks for is asked of Dana, whose yes is the signal the next Monday deletes it under. Of
// two functions deadcode lists, the deprecated one goes with go fix's rewrite, and the one the linker enters stays,
// whatever its agent did and Dana answers.
func TestE2eUserTmpl14(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-14", 3)
	closing := closeTmpl(t, "TMPL-14", nil)
	const (
		web, api = "acme/web", "acme/api"
		version  = "export const cartVersion = 3\n"
		hook     = "package main\n\nimport _ \"unsafe\"\n\n// Called by the runtime's tracer alone.\n//\n//go:linkname traceHook runtime/trace.hook\nfunc traceHook() {}\n"
		legacy   = "package main\n\n// Deprecated: use Read.\nfunc ReadLegacy() []byte {\n\treturn nil\n}\n"
		read     = "package main\n\nimport (\n\t\"io\"\n\t\"io/ioutil\"\n)\n\nfunc Read(body io.Reader) []byte {\n\tdata, _ := ioutil.ReadAll(body)\n\treturn data\n}\n"
		remove   = "knip finds no use of cartVersion, and nothing outside the code says it is gone. Remove it?"
		used     = "deadcode finds no use of traceHook, but a linker directive enters it. Is it still used?"
	)
	rewritten := strings.NewReplacer("\t\"io/ioutil\"\n", "", "ioutil.ReadAll(", "io.ReadAll(").Replace(read)
	withTmplWeeklyDeliveryWorld(t, closing, "dana-sweep", map[string]map[string]string{
		"web": {"package.json": "{\"name\":\"web\",\"private\":true}\n", "flags.json": "{\n  \"legacy-cart\": true,\n  \"new-total\": true\n}\n", "src/version.ts": version,
			"src/flags.ts": "export const legacyCart = true // behind the flag legacy-cart\nexport const total = 1\n",
			"src/cart.ts":  "import { total } from './flags'\nconsole.log(total)\n", "src/cart.test.ts": "import './cart'\ntest('adds up', () => {})\n"},
		"api": {"go.mod": "module api.example\n\ngo 1.27\n", "main.go": "package main\n\nimport \"os\"\n\nfunc main() {\n\tos.Stdout.Write(Read(os.Stdin))\n}\n",
			"read.go": read, "hook.go": hook, "legacy.go": legacy,
			"read_test.go": "package main\n\nimport \"testing\"\n\nfunc TestRead(t *testing.T) {\n\tif len(Read(t.Input())) != 0 {\n\t\tt.Fatal(\"read more than there is\")\n\t}\n}\n"},
	}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld, weekly *tmplWeeklyWorld) {
		installed := map[string]*sidecar.ProgramTemplateResult{}
		for repository, findings := range map[string]int{web: 2, api: 3} {
			installed[repository], _ = world.install(ctx, t, "dead-code", repository)
			if installed[repository].Findings != findings {
				t.Fatalf("the first run on %s found %d, want %d", repository, installed[repository].Findings, findings)
			}
		}
		// the cart's flag went for good
		world.commit(ctx, t, web, "Remove the legacy cart's flag", map[string]string{"flags.json": "{\n  \"new-total\": true\n}\n"})
		removal, err := world.git.Head(ctx, web, "main")
		if err != nil {
			t.Fatal(err)
		}

		job := weekly.work(web, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["src/flags.ts"] = "export const total = 1\n"
			delete(tree, "src/version.ts")
			if attempt != 1 {
				tree["src/version.ts"] = version
			}
		}})
		hooks := weekly.work(api, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["read.go"], tree["hook.go"] = rewritten, hook
			delete(tree, "legacy.go")
			if attempt == 1 {
				delete(tree, "hook.go")
			}
		}})
		// evs refuses what build1 writes next after its claims, what one of its runs asks of Dana
		sent := qualification.disturb(t, world.World, tmplRefusedPush(world.room.Sidecar(), 3))
		world.monday(ctx, t, 2)
		// knip's word is not enough: the agent isn't given the other export, and may not delete it on its own
		requireTmplTold(t, job, []string{"legacyCart", "the flag legacy-cart was removed on "}, "leave in place and ask the owner")
		requireTmplTold(t, hooks, []string{"ReadLegacy", "it is marked deprecated and has no callers", "ioutil.ReadAll("}, "leave in place and ask the owner")
		if strings.Contains(job.told[0], "cartVersion") || strings.Contains(hooks.told[0], "traceHook") {
			t.Fatalf("the agents were given what nothing outside the code speaks for:\n%s\n%s", job.told[0], hooks.told[0])
		}
		// both wait on her phone before she answers either
		sweep, legacyCalls := world.waiting(ctx, t, "Open pull request: Dead-code sweep, 1 fix in "+web), world.waiting(ctx, t, "Open pull request: Dead-code sweep, 2 fixes in "+api)
		sent()
		world.answer(ctx, t, sweep, sdk.SidecarDecisionApprove)
		world.delivers(web, "Dead-code sweep: 1 fix")
		run := world.result(ctx, t, installed[web], 1)
		fix := requireTmplDelivery(t, "the web's Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if changed := world.delivered(ctx, t, web, fix); run.Fixed != 1 || run.Left != 1 || !maps.Equal(changed, map[string]string{"src/flags.ts": "export const total = 1\n"}) {
			t.Fatalf("the web's sweep fixed %d, left %d and changes %q", run.Fixed, run.Left, changed)
		}
		requireTmplInstallSays(t, "the web's pull request", world.body(t, web, fix), "outside signal: `the flag legacy-cart was removed on ", " in "+removal[:12]+"`")
		world.answer(ctx, t, legacyCalls, sdk.SidecarDecisionApprove)
		world.delivers(api, "Dead-code sweep: 2 fixes")
		swept := world.result(ctx, t, installed[api], 1)
		calls := requireTmplDelivery(t, "the API's Monday", swept, sidecar.ProgramTemplateDeliveryReady, "")
		if changed := world.delivered(ctx, t, api, calls); swept.Fixed != 2 || swept.Left != 1 || !maps.Equal(changed, map[string]string{"read.go": rewritten, "legacy.go": ""}) {
			t.Fatalf("the API's sweep fixed %d, left %d and changes %q", swept.Fixed, swept.Left, changed)
		}
		requireTmplInstallSays(t, "the API's pull request", world.body(t, api, calls), "outside signal: `it is marked deprecated and has no callers`")
		asked, entered := world.thread(ctx, t, "question", remove), world.thread(ctx, t, "question", used)
		world.merge(ctx, t, web, tmplDeliveryNumber(t, fix), tmplChecksDana)
		world.merge(ctx, t, api, tmplDeliveryNumber(t, calls), tmplChecksDana)

		// her yes to the one is its outside signal, and her yes to the other keeps it. evs has the first, and her laptop never
		// heard so
		decided := qualification.disturb(t, world.World, tmplLostPush(world.laptop.core, 1))
		world.decideFinding(ctx, t, asked, "Yes")
		decided()
		world.decideFinding(ctx, t, entered, "Yes")
		job = weekly.work(web, &tmplWeeklyJob{fix: func(_ int, tree map[string]string) { delete(tree, "src/version.ts") }})
		hooks = weekly.work(api, &tmplWeeklyJob{fix: func(_ int, tree map[string]string) { delete(tree, "hook.go") }})
		world.monday(ctx, t, 4)
		requireTmplTold(t, job, []string{"cartVersion", "its owner said so"})
		sweep = world.waiting(ctx, t, "Open pull request: Dead-code sweep, 1 fix in "+web)
		answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.answer(ctx, t, sweep, sdk.SidecarDecisionApprove)
		answered()
		world.delivers(web, "Dead-code sweep: 1 fix")
		fix = requireTmplDelivery(t, "the web's second Monday", world.result(ctx, t, installed[web], 2), sidecar.ProgramTemplateDeliveryReady, "")
		if changed := world.delivered(ctx, t, web, fix); !maps.Equal(changed, map[string]string{"src/version.ts": ""}) {
			t.Fatalf("the second sweep changes %q", changed)
		}
		requireTmplInstallSays(t, "the second pull request", world.body(t, web, fix), "outside signal: `its owner said so`")
		if swept = world.result(ctx, t, installed[api], 2); swept.Delivery != nil || swept.Fixed != 0 || swept.Left != 1 || len(hooks.told) != 0 || world.files(ctx, t, api)["hook.go"] != hook {
			t.Fatalf("a function the linker enters came to %+v", swept)
		}
		asks := progApproval(tmplChecksRunner)
		world.unshown("export")
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, tmplApproved, asks, asks, asks), map[string]string{"export": "legacyCart", "function": "traceHook", "flag": "legacy-cart", "question": remove})
		qualification.finish(t)
	})
}

// TMPL-14, step 4. A function others can import stays. When the agent on Dana's Rust engine removes one beside the
// dead helper it was given, cargo-semver-checks calls that a break, the agent is told to mark it deprecated instead,
// and the pull request proposes that.
func TestE2eUserTmpl14Engine(t *testing.T) {
	const (
		repository = "acme/engine"
		helper     = "#[deprecated = \"rounding moved to the ledger\"]\nfn round_old(value: u32) -> u32 {\n    value / 10 * 10\n}\n\n"
		public     = "/// The total before rounding was settled. No crate here calls it.\npub fn old_total(value: u32) -> u32 {\n    value / 10 * 10\n}\n\n"
		rest       = "#[test]\nfn adds() {\n    assert_eq!(1 + 1, 2);\n}\n"
	)
	proposed := strings.Replace(public, "pub fn", "#[deprecated = \"use the ledger's total\"]\npub fn", 1) + rest
	qualification := qualifyUserReview(t, "TMPL-14 engine", 2)
	closing := closeTmpl(t, "TMPL-14", nil)
	withTmplWeeklyDeliveryWorld(t, closing, "dana-sweep-api", map[string]map[string]string{"engine": {
		"Cargo.toml": "[package]\nname = \"engine\"\nversion = \"0.1.0\"\nedition = \"2024\"\n", "Cargo.lock": "version = 4\n", "src/lib.rs": helper + public + rest,
	}}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld, weekly *tmplWeeklyWorld) {
		installed, _ := world.install(ctx, t, "dead-code", repository)
		if installed.Findings != 1 {
			t.Fatalf("the first run found %d, want the helper alone", installed.Findings)
		}
		job := weekly.work(repository, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["src/lib.rs"] = rest
			if attempt != 1 {
				tree["src/lib.rs"] = proposed
			}
		}})
		// evs refuses the reads that prove the run's approval at first
		proved := qualification.disturb(t, world.World, tmplRefusedProof(world.room.Sidecar()))
		world.monday(ctx, t, 1)
		proved()
		requireTmplTold(t, job, []string{"round_old", "it is marked deprecated and has no callers"},
			"cargo-semver-checks: new finding this breaks callers of the public API; mark it deprecated instead of removing it: function_missing, function engine::old_total, previously in file src/lib.rs:7\nfix between one and twenty findings")
		if strings.Contains(job.told[0], "old_total") {
			t.Fatalf("the agent was given a function others can import:\n%s", job.told[0])
		}
		shown := world.waiting(ctx, t, "Open pull request: Dead-code sweep, 1 fix in "+repository)
		answered := qualification.disturb(t, world.World, tmplRefusedPush(world.phone.core, 1))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		answered()
		world.delivers(repository, "Dead-code sweep: 1 fix")
		run := world.result(ctx, t, installed, 1)
		delivery := requireTmplDelivery(t, "the engine's Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if changed := world.delivered(ctx, t, repository, delivery); run.Fixed != 1 || run.Left != 0 || run.Attempts != 2 || !maps.Equal(changed, map[string]string{"src/lib.rs": proposed}) {
			t.Fatalf("the sweep fixed %d, left %d in %d attempts and changes %q", run.Fixed, run.Left, run.Attempts, changed)
		}
		requireTmplInstallSays(t, "the pull request", world.body(t, repository, delivery), "outside signal: `it is marked deprecated and has no callers`")
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"function": "old_total", "helper": "round_old", "signal": "marked deprecated and has no callers"})
		qualification.finish(t)
	})
}
