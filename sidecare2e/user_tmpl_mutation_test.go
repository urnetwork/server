//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-12: mutation testing on the lines a change touched.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The places a job noted, "file:line message", in order.
func tmpl12Places(job *computetest.FakeGitCiJobRun, title string) []string {
	places := []string{}
	for _, note := range job.Annotations {
		if note.Title == title && note.Path != "" {
			places = append(places, fmt.Sprintf("%s:%d %s", note.Path, note.StartLine, note.Message))
		}
	}
	return places
}

// TMPL-12 step 1 and both Holds lines: on a pull request the survivors of the lines it changed are notes on them and
// the check passes, by the template's thresholds, in Go, in Rust and in TypeScript, one note a line whatever its mutants,
// and PIT's in Kotlin hold nothing.
func TestE2eUserTmpl12Notes(t *testing.T) {
	private := map[string]string{"mutant": "CONDITIONALS_BOUNDARY", "source": "func Window(n int) int", "repository": "acme/schedule"}
	runTmplCi(t, "TMPL-12 notes", private, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
		shell := world.shell()
		// the service has one survivor and one line no test reaches since before the template
		limit := "package api\n\nfunc Limit(n int) bool {\n\treturn n > 3 // mutant: CONDITIONALS_BOUNDARY LIVED\n}\n\nfunc Floor(n int) bool {\n\treturn n < 0 // mutant: CONDITIONALS_NEGATION KILLED\n}\n\nfunc Idle() int {\n\treturn 1 - 1 // mutant: ARITHMETIC_BASE NOT COVERED\n}\n"
		api := world.addRepository(ctx, "api", map[string]string{
			"go.mod":            "module api.example\n\ngo 1.27\n",
			"api/limit.go":      limit,
			"api/limit_test.go": "package api\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif !Limit(9) || !Floor(-1) {\n\t\tt.Fatal()\n\t}\n}\n",
		}, nil)
		world.git.ScriptCi(api, "checks", shell)
		result := world.install(ctx, "mutation", api)
		if result.Findings != 1 || !slices.Equal(world.enclave.commands("mutation"), []string{"gremlins unleash --output=mutants.json"}) {
			t.Fatalf("the first run found %+v by %v", result, world.enclave.commands("mutation"))
		}
		world.merge(ctx, api, result.Branch)
		files, err := world.git.Files(ctx, api, "main")
		if err != nil {
			t.Fatal(err)
		}
		// Gremlins' own thresholds are 0, which no survivor fails
		if !strings.Contains(files[".gremlins.yaml"], "efficacy: 100\n") || files["api/limit.go"] != limit {
			t.Fatalf("the install left the thresholds %q and the code %q", files[".gremlins.yaml"], files["api/limit.go"])
		}
		var baseline map[string][]string
		if err := json.Unmarshal([]byte(files[".ur/mutation/baseline.json"]), &baseline); err != nil || len(baseline) != 1 || !slices.Equal(baseline["Gremlins"], []string{"api/limit.go:4 CONDITIONALS_BOUNDARY"}) {
			t.Fatalf("the baseline holds %v: %v", baseline, err)
		}

		// Cleo's change has survivors on two lines, two of them on one, one mutant its test kills and one line no test reaches
		pull, jobs := world.change(ctx, api, "window", map[string]string{
			"api/window.go": "package api\n\nfunc Window(n int) int {\n\tif n > 7 { // mutant: CONDITIONALS_BOUNDARY LIVED, CONDITIONALS_NEGATION LIVED\n\t\treturn 7\n\t}\n\tif n == 5 { // mutant: CONDITIONALS_NEGATION KILLED\n\t\treturn n + 1 // mutant: ARITHMETIC_BASE LIVED\n\t}\n\treturn n - 1 // mutant: ARITHMETIC_BASE NOT COVERED\n}\n"})
		want := []string{"api/window.go:4 No test sees this change: CONDITIONALS_BOUNDARY", "api/window.go:8 No test sees this change: ARITHMETIC_BASE"}
		checks := jobs["checks"]
		if checks == nil || len(jobs) != 1 || checks.Conclusion != computetest.FakeGitCiSuccess || !slices.Equal(tmpl12Places(checks, "Gremlins"), want) || len(tmplCiNotes(checks, "failure")) != 0 {
			t.Fatalf("Cleo's pull request shows %+v", checks)
		}
		// the tool failed by the template's threshold, and the team has not set the check to hold
		if notes := tmplCiNotes(checks, "notice"); len(notes) != 3 || notes[2] != "It found something. It holds nothing until you set it to." {
			t.Fatalf("Cleo's pull request notes %q", notes)
		}
		if !world.takes(ctx, pull) {
			t.Fatal("two notes held Cleo's pull request")
		}
		// a change whose mutants are all killed has nothing to say
		_, jobs = world.change(ctx, api, "double", map[string]string{"api/double.go": "package api\n\nfunc Double(n int) int {\n\treturn n * 2 // mutant: ARITHMETIC_BASE KILLED\n}\n"})
		if checks = jobs["checks"]; checks.Conclusion != computetest.FakeGitCiSuccess || len(checks.Annotations) != 0 {
			t.Fatalf("a change with no survivor shows %+v", checks)
		}

		// the same lines and the same way in Rust
		timer := "pub fn due(at: u64, now: u64) -> bool {\n    now >= at // mutant: replace >= with > in due MissedMutant\n}\n\n#[test]\nfn is_due() {\n    assert!(due(1, 2));\n}\n"
		engine := world.addRepository(ctx, "engine", map[string]string{
			"Cargo.toml": "[package]\nname = \"engine\"\nversion = \"0.1.0\"\nedition = \"2024\"\n", "Cargo.lock": "version = 4\n", "src/lib.rs": timer,
		}, nil)
		world.git.ScriptCi(engine, "checks", shell)
		result = world.install(ctx, "mutation", engine)
		if result.Findings != 1 {
			t.Fatalf("the engine's first run found %+v", result)
		}
		world.merge(ctx, engine, result.Branch)
		pull, jobs = world.change(ctx, engine, "pause", map[string]string{
			"src/pause.rs": "pub fn pause(n: u64) -> u64 {\n    n + 1 // mutant: replace + with - in pause MissedMutant\n}\n\npub fn resume(n: u64) -> u64 {\n    n - 1 // mutant: replace - with + in resume CaughtMutant\n}\n"})
		checks = jobs["checks"]
		if checks.Conclusion != computetest.FakeGitCiSuccess || !slices.Equal(tmpl12Places(checks, "Missed mutant"), []string{"src/pause.rs:2 replace + with - in pause"}) ||
			!slices.Contains(tmplCiNotes(checks, "notice"), "It found something. It holds nothing until you set it to.") || !world.takes(ctx, pull) {
			t.Fatalf("the engine's pull request shows %+v", checks)
		}

		// PIT mutates what Kotlin's compiler wrote, so its survivors are notes for good
		schedule := world.addRepository(ctx, "schedule", map[string]string{
			"build.gradle.kts": "plugins { kotlin(\"jvm\") }\n",
			"gradlew":          "#!/bin/sh\nexec gradle \"$@\"\n",
			"src/Slot.kt":      "fun open(hour: Int) = hour > 8 // mutant: CONDITIONALS_BOUNDARY SURVIVED\n",
			"test/SlotTest.kt": "class SlotTest : FunSpec({\n    test(\"opens\") { open(9) shouldBe true }\n})\n",
		}, map[string]string{"gradlew": "100755"})
		world.git.ScriptCi(schedule, "checks", shell)
		result = world.install(ctx, "mutation", schedule)
		if result.Findings != 1 {
			t.Fatalf("PIT's first run found %+v", result)
		}
		world.merge(ctx, schedule, result.Branch)
		pull, jobs = world.change(ctx, schedule, "close", map[string]string{"src/Close.kt": "fun closed(hour: Int) = hour > 17 // mutant: CONDITIONALS_BOUNDARY SURVIVED\n"})
		if checks = jobs["checks"]; checks.Conclusion != computetest.FakeGitCiSuccess || len(tmplCiNotes(checks, "failure")) != 0 || !world.takes(ctx, pull) {
			t.Fatalf("PIT's survivors held a pull request: %+v", checks)
		}

		// StrykerJS never fails by its own defaults, and notes nothing itself
		web := world.addRepository(ctx, "web", map[string]string{"package.json": "{\"name\":\"web\"}\n", "docs/cart.md": "The cart.\n",
			"src/cart.ts": "export const total = (n: number) => n > 0 // mutant: EqualityOperator Survived\n"}, nil)
		world.git.ScriptCi(web, "checks", shell)
		if result = world.install(ctx, "mutation", web); result.Findings != 1 {
			t.Fatalf("StrykerJS's first run found %+v", result)
		}
		world.merge(ctx, web, result.Branch)
		if files, err = world.git.Files(ctx, web, "main"); err != nil {
			t.Fatal(err)
		}
		var stryker struct {
			Thresholds struct{ High, Low, Break int }
		}
		if err := json.Unmarshal([]byte(files["stryker.config.json"]), &stryker); err != nil || stryker.Thresholds.Break != 100 {
			t.Fatalf("StrykerJS breaks at %+v: %v", stryker.Thresholds, err)
		}
		// the survivor above her lines was there before, and no line of a test is code to mutate
		pull, jobs = world.change(ctx, web, "count", map[string]string{
			"src/cart.ts": files["src/cart.ts"] + "\nexport function count(n?: number) {\n  return n ?? 1 // mutant: LogicalOperator Survived, BlockStatement Survived\n}\n\n" +
				"export const twice = (n: number) => n * 2 // mutant: ArithmeticOperator Killed\n",
			"src/cart.test.ts": "test('counts', () => {}) // mutant: StringLiteral Survived\n"})
		checks = jobs["checks"]
		if checks.Conclusion != computetest.FakeGitCiSuccess || !slices.Equal(tmpl12Places(checks, "StrykerJS"), []string{"src/cart.ts:4 No test sees this change: LogicalOperator"}) ||
			len(tmplCiNotes(checks, "notice")) != 2 || len(tmplCiNotes(checks, "failure")) != 0 || !world.takes(ctx, pull) {
			t.Fatalf("the shop's pull request shows %+v", checks)
		}
		// a change to no code has nothing to mutate
		pull, jobs = world.change(ctx, web, "words", map[string]string{"docs/cart.md": "The cart, counted.\n"})
		if checks = jobs["checks"]; checks.Conclusion != computetest.FakeGitCiSuccess || len(checks.Annotations) != 0 || strings.Contains(checks.Log, "Survived") || !world.takes(ctx, pull) {
			t.Fatalf("a change to the words shows %+v", checks)
		}
	})
}

// The places Gremlins' report gives one status, "file:line".
func tmpl12Mutants(report, status string) ([]string, error) {
	var read struct {
		Files []struct {
			Name      string `json:"file_name"`
			Mutations []struct {
				Status string `json:"status"`
				Line   int    `json:"line"`
			} `json:"mutations"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(report), &read); err != nil {
		return nil, fmt.Errorf("Gremlins' report: %w", err)
	}
	places := []string{}
	for _, file := range read.Files {
		for _, mutation := range file.Mutations {
			if mutation.Status == status {
				places = append(places, fmt.Sprintf("%s:%d", file.Name, mutation.Line))
			}
		}
	}
	return places, nil
}

// The body of a Go test, past its line.
func tmpl12Body(tree map[string]string, test string) string {
	for name, text := range tree {
		if _, after, ok := strings.Cut(text, "\nfunc "+test+"("); ok && strings.HasSuffix(name, "_test.go") {
			_, body, _ := strings.Cut(after, "\n")
			body, _, _ = strings.Cut(body, "\n}\n")
			return body
		}
	}
	return ""
}

// What the worker measures of the tests an attempt adds: five runs each on the unchanged code, then the whole suite on
// each surviving mutant's code. A test no mutant fails has nothing to show for it. The full run's score is compared
// with the last one recorded, or with the base's own.
func tmpl12Evidence(recorded *sidecar.ProgramTemplateMutationScore, last *sidecar.ProgramTemplateMutationScore) func(context.Context, *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
	return func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
		evidence := sidecar.ProgramTemplateFinishEvidence{Weekly: true}
		score := func(tree map[string]string) (score sidecar.ProgramTemplateMutationScore, survivors []string, err error) {
			report, _, err := worker.tool(ctx, tree, "Gremlins", nil, "gremlins", "unleash", "--output=mutants.json")
			if err != nil {
				return score, nil, err
			}
			killed, err := tmpl12Mutants(report, "KILLED")
			if err != nil {
				return score, nil, err
			}
			survivors, err = tmpl12Mutants(report, "LIVED")
			return sidecar.ProgramTemplateMutationScore{Killed: uint32(len(killed)), Covered: uint32(len(killed) + len(survivors))}, survivors, err
		}
		before, survivors, err := score(worker.base)
		if err != nil {
			return evidence, err
		}
		evidence.Before = before
		if recorded != nil {
			evidence.Before = *recorded
		}
		if evidence.After, _, err = score(worker.candidate); err != nil {
			return evidence, err
		}
		*last = evidence.After
		stood, err := worker.tests(ctx, worker.base, nil)
		if err != nil {
			return evidence, err
		}
		runs, err := worker.five(ctx, worker.unchanged())
		if err != nil {
			return evidence, err
		}
		tests := map[string]*sidecar.ProgramTemplateMutantTest{}
		for _, place := range survivors {
			file, number, _ := strings.Cut(place, ":")
			line, err := strconv.Atoi(number)
			if err != nil {
				return evidence, err
			}
			mutated := worker.unchanged()
			lines := strings.Split(mutated[file], "\n")
			code, mutant, _ := strings.Cut(lines[line-1], "// mutant: ")
			equivalent := strings.HasSuffix(mutant, " equivalent")
			lines[line-1] = code + "// mutated" + map[bool]string{true: " into the same"}[equivalent]
			mutated[file] = strings.Join(lines, "\n")
			results, err := worker.tests(ctx, mutated, nil)
			if err != nil {
				return evidence, err
			}
			for name, passed := range results {
				if _, old := stood[name]; old || passed || tests[name] != nil {
					continue
				}
				body := tmpl12Body(worker.candidate, name[strings.LastIndex(name, "/")+1:])
				copies := 0
				for other := range results {
					if tmpl12Body(worker.candidate, other[strings.LastIndex(other, "/")+1:]) == body {
						copies++
					}
				}
				tests[name] = &sidecar.ProgramTemplateMutantTest{Test: name, Built: true, Passes: runs[name], FailedOnMutant: true,
					Asserts: strings.Contains(body, "t.Fatal("), Duplicate: copies != 1, Equivalent: equivalent}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(tests)) {
			evidence.Mutants = append(evidence.Mutants, *tests[name])
		}
		return evidence, nil
	}
}

// 17 limits of the service, each with one covered mutant. No test sees the first five, and the fifth is equivalent.
func tmpl12Limits() string {
	text := "package api\n"
	for i := range 17 {
		code, status := fmt.Sprintf("n > %d", i), "KILLED"
		if i < 5 {
			status = "LIVED"
		}
		if i == 4 {
			code, status = "n*n > -1", "LIVED equivalent"
		}
		text += fmt.Sprintf("\nfunc Limit%02d(n int) bool {\n\treturn %s // mutant: CONDITIONALS_BOUNDARY %s\n}\n", i, code, status)
	}
	return text
}

// The line of a limit's mutant.
func tmpl12Place(i int) string {
	return fmt.Sprintf("api/limit.go:%d", 4+4*i)
}

// A test at a limit's own edge, which its mutant fails. more is a word on the test's line for the stand-in.
func tmpl12Test(i int, more string) string {
	return fmt.Sprintf("\nfunc TestLimit%02dEdge(t *testing.T) { // kills %s%s\n\tif Limit%02d(%d) {\n\t\tt.Fatal(\"%d is over the limit\")\n\t}\n}\n", i, tmpl12Place(i), more, i, i, i)
}

// TMPL-12 steps 2 to 4, as far as they go in private: Monday's agent writes a test for each of 4 survivors, and the run
// takes them only once each passes five times on the unchanged code and fails on its mutant. The fifth is equivalent,
// so a test for it is refused and it stays. The next Monday a change that lowered the score has to be made up for.
func TestE2eUserTmpl12Weekly(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-12 weekly", 2)
	const repository, added = "acme/api", "api/edge_test.go"
	files := map[string]string{
		"go.mod":            "module api.example\n\ngo 1.27\n",
		"api/limit.go":      "package api\n\nfunc Limit(n int) bool {\n\treturn n > 3\n}\n",
		"api/limit_test.go": "package api\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif !Limit(9) {\n\t\tt.Fatal(\"9 is within the limit\")\n\t}\n}\n",
	}
	withTmplWeeklyWorld(t, "dana-mutants", map[string]map[string]string{"api": files}, func(ctx context.Context, t testing.TB, world *tmplWeeklyWorld) {
		installed, _ := world.install(ctx, t, "mutation", repository)
		settings := world.files(ctx, t, repository)[".gremlins.yaml"]
		world.merged(ctx, t, repository, "Limit everything", map[string]string{"api/limit.go": tmpl12Limits(),
			"api/limit_test.go": "package api\n\nimport \"testing\"\n\nfunc TestLimit(t *testing.T) {\n\tif !Limit09(20) {\n\t\tt.Fatal(\"20 is within the limit\")\n\t}\n}\n"})
		qualification.checkpoint(t, world.World)

		score := sidecar.ProgramTemplateMutationScore{}
		edges := func(tests ...string) string { return "package api\n\nimport \"testing\"\n" + strings.Join(tests, "") }
		four := edges(tmpl12Test(0, ""), tmpl12Test(1, ""), tmpl12Test(2, ""), tmpl12Test(3, ""))
		job := world.work(repository, &tmplWeeklyJob{measure: tmpl12Evidence(nil, &score), fix: func(attempt int, tree map[string]string) {
			switch attempt {
			case 1:
				tree[added] = edges(tmpl12Test(0, ""), tmpl12Test(1, ""), tmpl12Test(2, ""), tmpl12Test(3, " // fails run 4 of 5"))
			case 2:
				tree[added] = four + tmpl12Test(4, "")
			case 3:
				tree[added] = four
			}
		}})
		world.monday(ctx, t, []string{repository}, 1)
		world.awaitOutcome(ctx, t, installed.Program, sidecar.ProgramScheduleCompleted)
		survivors := []string{}
		for i := range 5 {
			survivors = append(survivors, "Gremlins "+tmpl12Place(i)+" CONDITIONALS_BOUNDARY")
		}
		requireTmplTold(t, job, survivors, "mutant test failed its filters", "new test api.example/api/TestLimit04Edge has no mutant it fails on")
		review, changed := world.keptOf(ctx, t, repository, 0)
		if review.Attempts != 3 || review.Fixed != 4 || review.Left != 1 || !maps.Equal(changed, map[string]string{added: four}) {
			t.Fatalf("Monday kept %d attempts, %d fixed, %d left and %q", review.Attempts, review.Fixed, review.Left, changed)
		}
		// 12 of 17, which is 71%, became 16 of 17
		if score != (sidecar.ProgramTemplateMutationScore{Killed: 16, Covered: 17}) {
			t.Fatalf("the full run's score is %+v", score)
		}
		shown := world.laptop.run(t, ctx, "program", "checks", "mutation")
		if !strings.Contains(shown, "Go/Gremlins  findings  4 fixed, 1 left") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}

		// Dana marks the one that is left not useful, which by itself suppresses nothing
		row := tmplChecksRow(world.checks(t, installed.Program), "Gremlins")
		if row == nil {
			t.Fatal("the program's checks have no Gremlins")
		}
		index := slices.IndexFunc(row.Findings, func(finding sidecar.ProgramTemplateFinding) bool { return finding.Place == tmpl12Place(4) })
		if index < 0 || len(row.Findings) != 5 {
			t.Fatalf("Dana sees %+v", row.Findings)
		}
		if said := world.laptop.confirm(t, ctx, tmpl12Place(4), "y", "program", "checks", "mutation", "--not-useful="+row.Findings[index].Id.String()); !strings.Contains(said, "Marked not useful.") {
			t.Fatalf("the terminal's mark said %s", said)
		}
		if err := world.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if after := world.files(ctx, t, repository)[".gremlins.yaml"]; after != settings || strings.Contains(after, "limit.go") {
			t.Fatalf("a mark changed the repository's settings to:\n%s", after)
		}
		world.commit(ctx, t, repository, "Take Monday's tests", changed)
		qualification.checkpoint(t, world.World)

		// Cleo's change has 3 mutants no test sees, so one more test leaves the score at 17 of 20
		window := "package api\n"
		for i := range 3 {
			window += fmt.Sprintf("\nfunc Window%02d(n int) bool {\n\treturn n > %d // mutant: CONDITIONALS_BOUNDARY LIVED\n}\n", i, i)
		}
		world.merged(ctx, t, repository, "Windows", map[string]string{"api/window.go": window})
		windows := func(count int) string {
			text := edges()
			for i := range count {
				text += fmt.Sprintf("\nfunc TestWindow%02dEdge(t *testing.T) { // kills api/window.go:%d\n\tif Window%02d(%d) {\n\t\tt.Fatal(\"%d is over the window\")\n\t}\n}\n", i, 4+4*i, i, i, i)
			}
			return text
		}
		recorded := score
		job = world.work(repository, &tmplWeeklyJob{measure: tmpl12Evidence(&recorded, &score), fix: func(attempt int, tree map[string]string) {
			tree["api/window_test.go"] = windows([]int{1, 3, 3}[attempt-1])
		}})
		world.monday(ctx, t, []string{repository}, 2)
		requireTmplTold(t, job, []string{"Gremlins " + tmpl12Place(4), "Gremlins api/window.go:4", "Gremlins api/window.go:8", "Gremlins api/window.go:12"}, "unproved mutation progress")
		if review, changed = world.keptOf(ctx, t, repository, 1); review.Attempts != 2 || review.Fixed != 3 || review.Left != 1 || !maps.Equal(changed, map[string]string{"api/window_test.go": windows(3)}) {
			t.Fatalf("the second Monday kept %d attempts, %d fixed, %d left and %q", review.Attempts, review.Fixed, review.Left, changed)
		}
		if score != (sidecar.ProgramTemplateMutationScore{Killed: 19, Covered: 20}) {
			t.Fatalf("the second full run's score is %+v", score)
		}
		checkUserReviewPrivate(t, world.World, map[string]string{"mutant": "CONDITIONALS_BOUNDARY", "test": "TestLimit00Edge", "mark": "not_useful"})
		qualification.finish(t)
	})
}

// TMPL-12 whole. Every step's private half holds; what a person merges is missing.
func TestE2eUserTmpl12(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl12Notes holds step 1 and both Holds lines, and TestE2eUserTmpl12Weekly what the weekly run does in private for steps 2 to 4 and that a mark suppresses nothing. " +
		"Missing in the product: an implementation of sidecar.ProgramTemplateProvider, so no shipped build installs or runs a template and nothing records a full run's score from one week to the next; " +
		"and the pull requests a finished run's kept result becomes, with each test's mutant and coverage change, step 3's \"Changes checks:\" proposal to ignore a mutant and the Also's rule from a mark. " +
		"Python's row, a bare `cosmic-ray exec`, has no session to run and leaves no report its reader knows")
}
