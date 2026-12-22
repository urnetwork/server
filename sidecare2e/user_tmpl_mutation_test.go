//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-12: mutation testing on the lines a change touched.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
// the check passes, by the template's thresholds, in Go and in Rust, and PIT's in Kotlin hold nothing.
func TestE2eUserTmpl12Notes(t *testing.T) {
	runTmplCi(t, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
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

		// Cleo's change has two survivors, one mutant its test kills and one line no test reaches
		pull, jobs := world.change(ctx, api, "window", map[string]string{
			"api/window.go": "package api\n\nfunc Window(n int) int {\n\tif n > 7 { // mutant: CONDITIONALS_BOUNDARY LIVED\n\t\treturn 7\n\t}\n\tif n == 5 { // mutant: CONDITIONALS_NEGATION KILLED\n\t\treturn n + 1 // mutant: ARITHMETIC_BASE LIVED\n\t}\n\treturn n - 1 // mutant: ARITHMETIC_BASE NOT COVERED\n}\n"})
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

		// StrykerJS never fails by its own defaults
		web := world.addRepository(ctx, "web", map[string]string{"package.json": "{\"name\":\"web\"}\n", "src/cart.ts": "export const total = 1\n"}, nil)
		raw, err := world.desk.app.Programs().Preview(fmt.Sprintf(`{"template":"mutation","repository":%q}`, web))
		preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		index := slices.IndexFunc(preview.Files, func(change sidecar.ProgramTemplateChange) bool { return change.Path == "stryker.config.json" })
		if index < 0 {
			t.Fatalf("StrykerJS gets no settings: %+v", preview.Files)
		}
		var stryker struct {
			Thresholds struct{ High, Low, Break int }
		}
		if err := json.Unmarshal([]byte(preview.Files[index].After), &stryker); err != nil || stryker.Thresholds.Break != 100 {
			t.Fatalf("StrykerJS breaks at %+v: %v", stryker.Thresholds, err)
		}
	})
}

// TMPL-12 whole. Steps 2 to 4 and the Also are the weekly run's.
func TestE2eUserTmpl12(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl12Notes holds step 1 and both Holds lines. Missing in the product: " +
		"the enclave's worker and host of a template's schedule (sidecar.ProgramTemplateProvider has no implementation, and only cmd_daemon.go calls HostLocalProgramSchedules), " +
		"so nothing writes a test for a survivor or records the full run's score; and the pull requests a run's kept review becomes, " +
		"with step 3's \"Changes checks:\" proposal to ignore a mutant and the Also's suppression rule from a mark")
}
