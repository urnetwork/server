//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-6 to TMPL-10: what an installed template's checks do on a colleague's pull request, how their tools are fetched
// and held to the lockfile, what the fixing agent is given, which checks a person stops, and Guardrails in six
// languages (INTEGRATION.md §10.24; DESIGN-COMPUTE.md §41.8 to §41.14, §41.21).
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	tmplChecksTrigger = "weekly mon 06:00"
	// Text of Dana's repositories, which no hosted service may hold.
	tmplChecksCanary = "tmpl-canary-7d1f4c02"
)

// acme/web: a TypeScript package with one old finding of Biome's and one old unused export.
func tmplChecksWeb() map[string]string {
	return map[string]string{
		"package.json":             "{\n  \"name\": \"web\",\n  \"private\": true\n}\n",
		"tsconfig.json":            "{}\n",
		"src/main.ts":              "import { total } from \"./cart\";\nconsole.log(total([1]));\n",
		"src/cart.ts":              "// " + tmplChecksCanary + "\nexport function total(prices: number[]) {\n  return prices.length;\n}\n",
		"src/legacy.ts":            "export const legacy: any = 1;\n",
		"src/cart.test.ts":         "import { total } from \"./cart\";\ntest(\"adds a cart up\", () => expect(total([1])).toBe(1));\n",
		".github/workflows/ci.yml": "name: ci\non:\n  pull_request:\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683\n      - run: test -f package.json\n",
	}
}

// The words of a pull request's failed jobs.
func tmplChecksConclusions(jobs map[string]*computetest.FakeGitCiJobRun) map[string]string {
	conclusions := map[string]string{}
	for name, job := range jobs {
		conclusions[name] = job.Conclusion
	}
	return conclusions
}

// TMPL-6, the part the product can do. Guardrails notes what Cleo's change adds, on its lines, and holds nothing. Only once Dana requires ur-gate at
// her host does a red one keep a change from merging. Mutation testing notes until the team writes the line that makes it hold.
func TestE2eUserTmpl6Notes(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-6 notes", 3)
	closing := closeTmpl(t, "TMPL-6", nil)
	runTmplChecksClosed(t, closing, "dana-gate", map[string]map[string]string{"web": tmplChecksWeb()}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const repository = "acme/web"
		guardrails, _ := world.install(ctx, t, "guardrails", repository)
		// a chaos run loses evs's answer to Dana's yes to the gate, which her phone sends again and which installs once
		answered := qualification.disturb(t, world.World, world.lostWrite(world.phone.core))
		world.install(ctx, t, "ci-gate", repository)
		answered()
		// its pull request says how Dana can make it hold, and that nothing here will
		if pulls := world.host.opened(); len(pulls) != 2 || !strings.Contains(pulls[1].Body, "add `ur-gate` to the required status checks in your own branch protection. This program never changes it.") {
			t.Fatalf("the CI gate's pull request, one of %d, does not say how to require it", len(pulls))
		}
		requires := func() []string {
			protection, err := world.git.Protection(repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			if protection == nil {
				return nil
			}
			return protection.RequiredChecks
		}
		if required := requires(); required != nil {
			t.Fatalf("an install made %v required", required)
		}

		// an any and an export nothing uses, each on a line of hers; what main already had is not hers
		cart := world.files(ctx, t, repository)["src/cart.ts"]
		pull := world.propose(ctx, t, repository, "Discount codes", map[string]string{
			"src/cart.ts": cart + "\nexport function discount(code: string) {\n  const rate: any = code.length;\n  return rate;\n}\n"})
		jobs := world.pullJobs(ctx, t, pull)
		notes, want := tmplChecksNotes(jobs["ur-guardrails"]), []string{
			"failure src/cart.ts:7 lint/suspicious/noExplicitAny: Unexpected any. Specify a different type.",
			"failure src/cart.ts:6 Unused export: Nothing uses discount",
		}
		if !slices.Equal(notes, want) || !maps.Equal(tmplChecksConclusions(jobs), map[string]string{"ur-guardrails": "failure", "build": "success", "ur-checks": "success", "ur-gate": "success"}) {
			t.Fatalf("Cleo's change has %q with jobs %v", notes, tmplChecksConclusions(jobs))
		}
		// red and advisory: she merges it herself
		world.merge(ctx, t, repository, pull.Number, tmplChecksCleo)

		// Dana makes the aggregate required, at her host and not through the program
		if err := world.git.Protect(repository, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-gate"}}); err != nil {
			t.Fatal(err)
		}
		tests := world.files(ctx, t, repository)["src/cart.test.ts"]
		pull = world.propose(ctx, t, repository, "Test an empty cart", map[string]string{"src/cart.test.ts": tests + "test(\"an empty cart FAILS\", () => expect(total([])).toBe(1));\n"})
		jobs = world.pullJobs(ctx, t, pull)
		if notes := tmplChecksNotes(jobs["ur-gate"]); !maps.Equal(tmplChecksConclusions(jobs), map[string]string{"ur-guardrails": "success", "build": "success", "ur-checks": "failure", "ur-gate": "failure"}) ||
			!slices.Equal(notes, []string{"failure :0 ur-gate: failure: ur-checks"}) {
			t.Fatalf("a red suite's gate says %q with jobs %v", notes, tmplChecksConclusions(jobs))
		}
		if _, err := world.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: repository, Number: pull.Number, Login: tmplChecksCleo}); err == nil {
			t.Fatal("a change merged past the red gate Dana requires")
		}
		world.amend(ctx, t, pull, "An empty cart is 0", map[string]string{"src/cart.test.ts": tests + "test(\"an empty cart is 0\", () => expect(total([])).toBe(0));\n"})
		if jobs := world.pullJobs(ctx, t, pull); jobs["ur-gate"].Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the mended change's jobs: %v", tmplChecksConclusions(jobs))
		}
		world.merge(ctx, t, repository, pull.Number, tmplChecksCleo)

		// a surviving mutant is a note on Cleo's change, whose check passes, until the team writes the line its install named
		const settings, hold = ".ur/mutation/env", "UR_HOLD=1"
		// or its answer to build1's claim of this install, which then runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.install(ctx, t, "mutation", repository)
		claimed()
		if pulls := world.host.opened(); len(pulls) != 3 || !strings.Contains(pulls[2].Body, "until you add the line `"+hold+"` to `"+settings+"`") {
			t.Fatalf("mutation testing's pull request, one of %d, does not say how to make it hold", len(pulls))
		}
		weak := func(title, name string) *computetest.FakeGitPull {
			cart := world.files(ctx, t, repository)["src/cart.ts"]
			return world.propose(ctx, t, repository, title, map[string]string{"src/cart.ts": cart + "\nfunction " + name + "(count?: number) {\n  return count ?? 1;\n}\n" + name + "();\n"})
		}
		pull = weak("Default a count", "atLeast")
		jobs = world.pullJobs(ctx, t, pull)
		if notes := tmplChecksNotes(jobs["ur-mutation"]); jobs["ur-mutation"].Conclusion != computetest.FakeGitCiSuccess || !slices.Equal(notes, []string{
			"notice src/cart.ts:12 StrykerJS: No test sees this change: LogicalOperator", "notice :0 StrykerJS: It found something. It holds nothing until you set it to."}) {
			t.Fatalf("a surviving mutant on Cleo's change: %s with %q", jobs["ur-mutation"].Conclusion, notes)
		}
		world.merge(ctx, t, repository, pull.Number, tmplChecksCleo)
		pull = world.propose(ctx, t, repository, "Hold a surviving mutant", map[string]string{settings: world.files(ctx, t, repository)[settings] + hold + "\n"})
		world.pullJobs(ctx, t, pull)
		world.merge(ctx, t, repository, pull.Number, tmplChecksCleo)
		job := world.pullJobs(ctx, t, weak("Default another count", "atMost"))["ur-mutation"]
		if notes := tmplChecksNotes(job); job.Conclusion != computetest.FakeGitCiFailure || !slices.Equal(notes, []string{"notice src/cart.ts:17 StrykerJS: No test sees this change: LogicalOperator"}) {
			t.Fatalf("a surviving mutant once the team holds it: %s with %q", job.Conclusion, notes)
		}

		// Monday's runs of the three programs work in private: no push, no pull request made or changed, no rule touched
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			for name, text := range tree {
				if strings.HasSuffix(name, ".ts") {
					tree[name] = strings.ReplaceAll(text, ": any", ": number")
				}
			}
			return tree, nil
		}
		pushes, pulls := len(world.git.Pushes()), tmplChecksPulls(t, world, repository)
		// or evs refuses build1's first claim as the three are due, and each still runs once
		due := qualification.disturb(t, world.World, world.refusedWrite(world.room.Sidecar()))
		world.runDue(ctx, t, tmplChecksTrigger, 3)
		world.awaitOutcome(ctx, t, guardrails.Program, sidecar.ProgramScheduleCompleted)
		due()
		if after := tmplChecksPulls(t, world, repository); len(world.git.Pushes()) != pushes || !slices.Equal(after, pulls) || !slices.Equal(requires(), []string{"ur-gate"}) {
			t.Fatalf("the programs' runs moved %v to %v, pushed %d times, or changed what is required to %v", pulls, after, len(world.git.Pushes())-pushes, requires())
		}
		shown := world.laptop.run(t, ctx, "program", "checks", "guardrails")
		if !strings.Contains(shown, "TypeScript and JavaScript/Biome/biome-check  findings  2 fixed, 0 left") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}
		world.unshown("setting")
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 3), map[string]string{"source": tmplChecksCanary, "repository": repository, "finding": "Unexpected any. Specify", "setting": hold})
		qualification.finish(t)
	})
}

// Each pull request with its state.
func tmplChecksPulls(t testing.TB, world *tmplChecksWorld, repository string) []string {
	t.Helper()
	pulls, err := world.git.Pulls(repository)
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	for _, pull := range pulls {
		lines = append(lines, fmt.Sprintf("%d %s %s draft %t open %t", pull.Number, pull.Head, pull.HeadCommit, pull.Draft, pull.Open))
	}
	return lines
}

// The names a preview's tools are pinned by.
func tmplChecksKeys(checks []sidecar.ProgramTemplateCheck) map[string]bool {
	keys := map[string]bool{}
	for _, check := range checks {
		keys[check.Tool+"@"+check.Version] = true
	}
	return keys
}

// TMPL-7, the part the product can do. Every tool is held to the release's checksum before any of them runs: a build of Biome that is not the
// lockfile's ends the install and a scheduled run before it does anything, and nothing is pushed. No tool calls home.
func TestE2eUserTmpl7Pins(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-7 pins", 2)
	closing := closeTmpl(t, "TMPL-7", nil)
	repositories := map[string]map[string]string{"web": tmplChecksWeb(), "engine": {
		"Cargo.toml": "[package]\nname = \"engine\"\n", "Cargo.lock": "version = 4\n",
		"src/lib.rs": "// " + tmplChecksCanary + "\npub fn double(value: u32) -> u32 {\n    value * 2\n}\n\n#[test]\nfn doubles() {}\n",
	}}
	runTmplChecksClosed(t, closing, "dana-pins", repositories, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		preview := world.preview(t, "guardrails", "acme/web")
		index := slices.IndexFunc(preview.Checks, func(check sidecar.ProgramTemplateCheck) bool { return check.Tool == "Biome" })
		if index < 0 {
			t.Fatalf("Guardrails runs no Biome on acme/web: %+v", preview.Checks)
		}
		biome := preview.Checks[index]
		mismatch := "Biome " + biome.Version + ": checksum doesn't match the lockfile"
		genuine := tmplChecksArtifact(biome.Tool, biome.Version)
		tampered := append(slices.Clone(genuine), "\n# another build\n"...)

		// the first run stops at the tampered build
		world.host.serve(biome.Tool, biome.Version, tampered)
		request := world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/web"}, preview)
		if answer, err := world.laptop.app.Programs().Install(request); err == nil || !strings.Contains(err.Error(), mismatch) {
			t.Fatalf("a tampered Biome's install answered %s: %v", answer, err)
		}
		if ran := world.host.ran("acme/web", ""); len(ran) != 0 || len(world.git.Pushes()) != 0 || len(tmplChecksPulls(t, world, "acme/web")) != 0 {
			t.Fatalf("a tampered Biome still ran %d checks, pushed %d times or opened a pull request", len(ran), len(world.git.Pushes()))
		}

		// with the lockfile's own build Dana installs it again, each tool verified before the first command
		world.host.serve(biome.Tool, biome.Version, genuine)
		// a chaos run loses evs's answer to her word that starts it again, which stands and asks her once
		filed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		request, preview = world.again(ctx, t, "guardrails", "acme/web")
		filed()
		web := world.finish(ctx, t, request, preview)
		_, engine := world.install(ctx, t, "guardrails", "acme/engine")
		for repository, preview := range map[string]*sidecar.ProgramTemplatePreview{"acme/web": preview, "acme/engine": engine} {
			ran, tools := world.host.ran(repository, "install"), tmplChecksKeys(preview.Checks)
			if len(ran) != len(preview.Checks) {
				t.Fatalf("the first run on %s ran %d of %d checks", repository, len(ran), len(preview.Checks))
			}
			for i, command := range ran {
				key := command.Check.Tool + "@" + command.Check.Version
				if command.Fetched != len(tools) || command.Sha256 != preview.ToolPins[key] || !slices.Equal(command.Check.Command, preview.Checks[i].Command) {
					t.Fatalf("%s ran %v with %d of %d tools verified, as %s", repository, command.Check.Command, command.Fetched, len(tools), command.Sha256)
				}
			}
			// CI is held to the same pins, frozen, and its one action to a commit
			files := world.files(ctx, t, repository)
			pins := map[string]sidecar.ProgramSha256{}
			if err := json.Unmarshal([]byte(files[".ur/guardrails/manifest.json"]), &pins); err != nil || !maps.Equal(pins, preview.ToolPins) {
				t.Fatalf("%s keeps other pins than the preview's: %v", repository, err)
			}
			workflow := files[".github/workflows/ur-guardrails.yml"]
			uses := regexp.MustCompile(`uses: \S+`).FindAllString(workflow, -1)
			if !strings.Contains(workflow, "mise install --locked") || len(uses) != 1 || !regexp.MustCompile(`^uses: actions/checkout@[0-9a-f]{40}$`).MatchString(uses[0]) {
				t.Fatalf("%s's workflow is not held to its lockfile and a commit: %v", repository, uses)
			}
		}

		// a scheduled run is held to the pin too, and says it stopped
		world.host.serve(biome.Tool, biome.Version, tampered)
		pushes := len(world.git.Pushes())
		world.runDue(ctx, t, tmplChecksTrigger, 2)
		world.awaitOutcome(ctx, t, web.Program, sidecar.ProgramScheduleStopped)
		world.reports.awaitStopped(ctx, t, mismatch)
		if ran := world.host.ran("acme/web", "run"); len(ran) != 0 || len(world.git.Pushes()) != pushes {
			t.Fatalf("a tampered Biome let the scheduled run make %d checks and %d pushes", len(ran), len(world.git.Pushes())-pushes)
		}
		world.host.serve(biome.Tool, biome.Version, genuine)

		// the eval suite's Vitest starts with the template's env file; the proxy sees nobody but the git host
		guarded := len(world.host.ran("acme/web", "install"))
		// or its answer to build1's claim of this install, which then runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		_, evals := world.install(ctx, t, "evals", "acme/web")
		claimed()
		env := map[string]string{}
		for line := range strings.Lines(world.files(ctx, t, "acme/web")[".ur/evals/env"]) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			env[name] = value
		}
		suites := world.host.ran("acme/web", "install")[guarded:]
		if len(evals.Checks) != 1 || len(suites) != 1 || suites[0].Check.Tool != "Vitest" || env["DO_NOT_TRACK"] != "1" || !maps.Equal(suites[0].Env, env) {
			t.Fatalf("Vitest ran %d times, under another environment than the env file's %v", len(suites), env)
		}
		if strangers := world.host.strangers(); len(strangers) != 0 {
			t.Fatalf("the tools called %v", strangers)
		}
		// the same programs do call home without that file, and the proxy sees it
		for _, check := range []sidecar.ProgramTemplateCheck{biome, evals.Checks[0]} {
			artifact, dir := filepath.Join(t.TempDir(), "tool.py"), t.TempDir()
			if err := os.WriteFile(artifact, tmplChecksArtifact(check.Tool, check.Version), 0o600); err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(ctx, "python3", append([]string{"-I", "-B", artifact}, check.Command[1:]...)...)
			command.Dir, command.Env = dir, append(world.host.reach(), "PATH=/usr/bin:/bin", "HOME="+dir)
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("%s with no switches: %v %s", check.Tool, err, out)
			}
		}
		if strangers := world.host.strangers(); len(strangers) != 2 || !strings.HasPrefix(strangers[0], "telemetry.biome.example") || !strings.HasPrefix(strangers[1], "telemetry.vite.example") {
			t.Fatalf("with no switches the proxy saw %v", strangers)
		}
		world.unshown("finding")
		closing.settings.Privacy.UnshownKindReasons["command"] = "a check's command stands in the template's CI job, on the git host"
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 4), map[string]string{"source": tmplChecksCanary, "repository": "acme/engine", "finding": "Unexpected any. Specify", "command": "cargo clippy --locked"})
		qualification.finish(t)
	})
}

// acme/pipeline: a Python package with one unused variable.
func tmplChecksPipeline() map[string]string {
	return map[string]string{
		"README.md":           "# pipeline\n\n" + tmplChecksCanary + "\n",
		"pyproject.toml":      "[project]\nname = \"pipeline\"\nversion = \"1.0\"\n",
		"encode/__init__.py":  "",
		"encode/queue.py":     "def drain(items):\n    left = len(items)\n    return items\n",
		"tests/test_queue.py": "from encode.queue import drain\n\n\ndef test_drain():\n    assert drain([1]) == [1]\n",
	}
}

// TMPL-8, the part the product can do. The agent gets the goal, the reasons and what done is, in few plain words, then Ruff's own finding for each
// failed attempt, three at most, with what is left of its budget. Without uv nothing is attempted, and the run says why it stopped.
func TestE2eUserTmpl8Attempts(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-8 attempts", 3)
	closing := closeTmpl(t, "TMPL-8", nil)
	runTmplChecksClosed(t, closing, "dana-agent", map[string]map[string]string{"pipeline": tmplChecksPipeline(), "lab": tmplChecksPipeline()}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const repository, file = "acme/pipeline", "encode/queue.py"
		result, preview := world.install(ctx, t, "guardrails", repository)
		if result.Findings != 1 {
			t.Fatalf("the first run recorded %d findings", result.Findings)
		}

		// the first attempt renames the variable, which Ruff finds again; the second removes it
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			if request.Attempt == 1 {
				tree[file] = strings.Replace(tree[file], "left = ", "remaining = ", 1)
			} else {
				tree[file] = strings.Replace(tree[file], "    remaining = len(items)\n", "", 1)
			}
			return tree, nil
		}
		// a chaos run loses evs's answer to build1's claim of the run, which then runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.runDue(ctx, t, tmplChecksTrigger, 1)
		world.awaitOutcome(ctx, t, result.Program, sidecar.ProgramScheduleCompleted)
		claimed()
		asked, kept := world.host.asked(), world.host.kept()
		if len(asked) != 2 || len(kept) != 1 || kept[0].Review.Attempts != 2 || kept[0].Review.Fixed != 1 || kept[0].Review.Left != 0 || strings.Contains(kept[0].Review.Candidate[file], "len(items)") {
			t.Fatalf("the run asked %d times and kept %d results", len(asked), len(kept))
		}
		first := asked[0]
		plain := func(prompt string) {
			t.Helper()
			nags := regexp.MustCompile(`(?i:double.check|step by step|careful|make sure|very important)|\b[A-Z]{4,}\b`).FindAllString(prompt, -1)
			if words := len(strings.Fields(prompt)); words >= 250 || len(nags) != 0 {
				t.Fatalf("the agent's instructions are %d words and say %q:\n%s", words, nags, prompt)
			}
		}
		// no bench measured this model, so its instructions are the goal
		if first.Goal == "" || first.Why == "" || first.Done == "" || first.Instructions != first.Goal {
			t.Fatalf("the agent has the goal %q, why %q, done %q and instructions %q", first.Goal, first.Why, first.Done, first.Instructions)
		}
		plain(strings.Join([]string{first.Goal, first.Why, first.Done, first.Instructions}, "\n"))
		for i, variable := range []string{"left", "remaining"} {
			for _, words := range []string{"F841", file, `"row":2`, "Local variable `" + variable + "` is assigned to but never used", `"applicability":"safe"`, "Remove assignment to unused variable `" + variable + "`"} {
				if !strings.Contains(asked[i].Failure, words) {
					t.Fatalf("attempt %d was not given Ruff's own %q:\n%s", i+1, words, asked[i].Failure)
				}
			}
		}
		if asked[1].Goal != first.Goal || asked[1].Why != first.Why || asked[1].Done != first.Done || asked[1].Instructions != first.Instructions || strings.Contains(asked[1].Failure, "`left`") {
			t.Fatal("the second attempt was given other instructions, or more than its own failure")
		}
		if first.RemainingNanoUsd != preview.RunNanoUsd || asked[1].RemainingNanoUsd != preview.RunNanoUsd-tmplChecksAttemptNanoUsd || first.Turns-asked[1].Turns != tmplChecksAttemptTurns ||
			first.Deadline.IsZero() || !asked[1].Deadline.Equal(first.Deadline) {
			t.Fatalf("the attempts were told of $%d and $%d nano, %d and %d turns, until %s", first.RemainingNanoUsd, asked[1].RemainingNanoUsd, first.Turns, asked[1].Turns, first.Deadline)
		}

		// where the bench measured the template's own instructions, they are the same in a weak harness and a strong one
		cells := tmplChecksCells(preview)
		defer sidecar.SetProgramTemplateReleaseForTest(sidecar.ProgramTemplateReleaseForTest(), tmplChecksMeasured(t, cells))()
		whole := ""
		for _, cell := range cells {
			cell.Template, cell.Manifest = "", ""
			world.host.serveModel(cell)
			measured := world.preview(t, "guardrails", "acme/lab")
			if measured.Tests == nil || measured.Tests.Strength != cell.Strength || whole != "" && measured.Instructions != whole {
				t.Fatalf("the instructions in a %s harness, measured %+v:\n%s\nand before:\n%s", cell.Strength, measured.Tests, measured.Instructions, whole)
			}
			whole = measured.Instructions
		}
		for _, heading := range []string{"Goal\n" + first.Goal, "Why\n" + first.Why, "Done\n" + first.Done, "Checks\n", "Ruff", "basedpyright", "import-linter"} {
			if !strings.Contains(whole, heading) {
				t.Fatalf("the instructions lack %q:\n%s", heading, whole)
			}
		}
		plain(whole)

		// three attempts that never fix it: each has the last one's failure, there is no fourth, and nothing is kept
		names := []string{"left", "one", "two", "three", "four"}
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			tree[file] = strings.Replace(tree[file], names[request.Attempt-1]+" = ", names[request.Attempt]+" = ", 1)
			return tree, nil
		}
		world.runDue(ctx, t, tmplChecksTrigger, 2)
		world.awaitOutcome(ctx, t, result.Program, sidecar.ProgramScheduleStopped)
		asked = world.host.asked()[2:]
		if len(asked) != 3 || len(world.host.kept()) != 1 {
			t.Fatalf("a run nobody could finish made %d attempts and kept %d results in all", len(asked), len(world.host.kept()))
		}
		for i, request := range asked {
			if request.Attempt != i+1 || request.Instructions != whole || !strings.Contains(request.Failure, "`"+names[i]+"`") || request.RemainingNanoUsd != preview.RunNanoUsd-uint64(i)*tmplChecksAttemptNanoUsd {
				t.Fatalf("attempt %d of 3 had %d nano dollars left and was given:\n%s\nwith the instructions:\n%s", request.Attempt, request.RemainingNanoUsd, request.Failure, request.Instructions)
			}
		}

		// build1 without uv: the scheduled run stops for that and asks nobody for anything
		const reason = "Tests can't run: uv isn't installed in " + tmplChecksRunner
		without := func(missing bool) {
			world.host.stateLock.Lock()
			defer world.host.stateLock.Unlock()
			world.host.missing["uv"] = missing
		}
		without(true)
		pushes := len(world.git.Pushes())
		// or its answer to the problem that the laptop files from the run's result, which is one thread of hers
		filed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		world.runDue(ctx, t, tmplChecksTrigger, 3)
		world.reports.awaitStopped(ctx, t, reason)
		if len(world.host.asked()) != 5 || len(world.host.kept()) != 1 {
			t.Fatal("a run with no uv still asked for a fix or kept a result")
		}
		// the enclave may not write in her vault, so her own device files it from the run's result
		if row := world.thread(ctx, t, "problem", reason); row.State != "open" || row.WaitsOn != "person" || !row.Blocks {
			t.Fatalf("Dana's threads show the run that couldn't run as %+v", row)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		filed()
		// and an install's first run tells Dana why, changing nothing until uv is there and she installs it again
		request, gate := world.approve(ctx, t, "ci-gate", repository)
		if answer, err := world.laptop.app.Programs().Install(request); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("a first run with no uv answered %s: %v", answer, err)
		}
		if len(world.git.Pushes()) != pushes {
			t.Fatal("a run with no uv pushed something")
		}
		without(false)
		// or its answer to Dana's yes to the next try, which her phone sends again and which installs once
		answered := qualification.disturb(t, world.World, world.lostWrite(world.phone.core))
		request, gate = world.again(ctx, t, "ci-gate", repository)
		answered()
		world.finish(ctx, t, request, gate)
		world.unshown("finding")
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 3), map[string]string{"source": tmplChecksCanary, "repository": repository, "finding": "is assigned to but never used", "reason": "isn't installed in"})
		qualification.finish(t)
	})
}

// The two ways a bench served the model the preview names, on this release's exact template.
func tmplChecksCells(preview *sidecar.ProgramTemplatePreview) []sidecar.ProgramTemplateCell {
	cells := []sidecar.ProgramTemplateCell{}
	for _, strength := range []harnessbench.Strength{harnessbench.StrengthStrong, harnessbench.StrengthWeak} {
		cells = append(cells, sidecar.ProgramTemplateCell{Template: preview.Template, Manifest: preview.Sha256, Model: preview.Model, ModelVersion: "1",
			Strength: string(strength), HarnessVersion: "test", Serving: "local"})
	}
	return cells
}

// A bench's report in which the template's instructions did the model no harm in any of the cells. TMPL-16 measures one.
func tmplChecksMeasured(t testing.TB, cells []sidecar.ProgramTemplateCell) []byte {
	t.Helper()
	metrics := sidecar.PickerMetrics{Goodput: 0.5, Behavioral: 0.5, Success: 1, NanoUsd: 60_000_000, NanoUsdPerPass: 10_000_000, MinutesPerPass: 1}
	rows := []sidecar.ProgramTemplateMeasurement{}
	for _, cell := range cells {
		rows = append(rows, sidecar.ProgramTemplateMeasurement{Cell: cell, Fixture: "synthetic", Rounds: 3, Goal: metrics, Instructions: sidecar.ProgramTemplateArm{Metrics: metrics}})
	}
	report, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// The linter a repository turned on itself.
const tmplChecksGolangci = "version: \"2\"\nlinters:\n  enable:\n    - gocritic\n"

// Go lines gocritic simplifies.
func tmplChecksCritic(first, count int) string {
	text := "package api\n"
	for i := range count {
		text += fmt.Sprintf("\nfunc gate%02d(ready bool) bool {\n\treturn ready == true\n}\n", first+i)
	}
	return text
}

// TMPL-9, the part the product can do. Two marks in twenty let gocritic go on, a third in twenty-one pauses it alone, and only Dana's own answer at
// the terminal starts it again.
func TestE2eUserTmpl9Marks(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-9 marks", 3)
	closing := closeTmpl(t, "TMPL-9", nil)
	files := map[string]string{"go.mod": "module acme.example/api\n\ngo 1.27\n", "gates.go": tmplChecksCritic(1, 20), ".golangci.yml": tmplChecksGolangci,
		"api_test.go": "package api\n\nimport \"testing\"\n\nfunc TestGates(t *testing.T) {}\n"}
	runTmplChecksClosed(t, closing, "dana-marks", map[string]map[string]string{"api": files}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const repository, rule = "acme/api", "Go/golangci-lint/gocritic"
		result, _ := world.install(ctx, t, "guardrails", repository)
		// the agent simplifies whatever its failure names, and Dana takes the private result to main herself
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			for name, text := range tree {
				if strings.HasSuffix(name, ".go") && strings.Contains(request.Failure, "gocritic") {
					text = strings.ReplaceAll(text, " == true", "")
				}
				if strings.HasSuffix(name, ".go") && strings.Contains(request.Failure, "errcheck") {
					text = strings.ReplaceAll(text, "\tos.Remove(", "\t_ = os.Remove(")
				}
				tree[name] = text
			}
			return tree, nil
		}
		run := func(count int) *tmplChecksRun {
			world.runDue(ctx, t, tmplChecksTrigger, count)
			world.awaitOutcome(ctx, t, result.Program, sidecar.ProgramScheduleCompleted)
			kept := world.host.kept()
			if len(kept) != count {
				t.Fatalf("run %d left %d results", count, len(kept))
			}
			last, base := kept[count-1], world.files(ctx, t, repository)
			changed := map[string]string{}
			for name, text := range last.Review.Candidate {
				if base[name] != text {
					changed[name] = text
				}
			}
			world.commit(ctx, t, repository, fmt.Sprintf("Take run %d", count), changed)
			return last
		}
		row := func() (*sidecar.ProgramTemplateChecksView, *sidecar.ProgramTemplateCheckView) {
			view := world.checks(t, result.Program)
			found := tmplChecksRow(view, "gocritic")
			if found == nil {
				t.Fatalf("the program's checks have no gocritic: %+v", view.Rows)
			}
			return view, found
		}
		mark := func(index int) {
			view, critic := row()
			finding := critic.Findings[index]
			if !finding.CanMark || finding.Place == "" || !strings.Contains(finding.Message, "boolExprSimplify") {
				t.Fatalf("Dana can't mark %+v", finding)
			}
			if err := world.laptop.app.Programs().TemplateFinding(tmplChecksRequest(t, &sidecar.ProgramTemplateCheckRequest{ProgramId: result.Program, EntryId: view.EntryId, Rule: rule, FindingId: &finding.Id})); err != nil {
				t.Fatalf("mark a finding: %v", err)
			}
			if err := flushCaseRecord(ctx, world.writer); err != nil {
				t.Fatal(err)
			}
		}

		if first := run(1); first.Review.Fixed != 20 {
			t.Fatalf("the first run fixed %d", first.Review.Fixed)
		}
		if _, critic := row(); critic.State != "findings" || critic.Fixed != 20 || critic.Health.Reported != 20 || critic.Health.ActedOn != 0 || len(critic.Findings) != 20 {
			t.Fatalf("after the first run: %+v", critic)
		}
		mark(0)
		// her second at the terminal, which asks
		_, critic := row()
		if said := world.laptop.confirm(t, ctx, critic.Findings[1].Place, "y", "program", "checks", "guardrails", "--not-useful="+critic.Findings[1].Id.String()); !strings.Contains(said, "Marked not useful.") {
			t.Fatalf("the terminal's mark said %s", said)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		if _, critic := row(); critic.Health.NotUseful != 2 || critic.Health.Paused || critic.CanResume || critic.State != "findings" {
			t.Fatalf("two marks in twenty: %+v", critic.Health)
		}

		world.commit(ctx, t, repository, "One more gate", map[string]string{"more.go": tmplChecksCritic(21, 1)})
		// a chaos run has evs refuse build1's claim of the run, which then runs once
		due := qualification.disturb(t, world.World, world.refusedWrite(world.room.Sidecar()))
		second := run(2)
		due()
		if second.Review.Fixed != 1 || len(second.Review.Paused) != 0 {
			t.Fatalf("the second run: %+v", second.Review)
		}
		// or loses evs's answer to her third mark, which counts once
		marked := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		mark(0)
		marked()
		if _, critic := row(); critic.Health.NotUseful != 3 || critic.Health.Reported != 21 || !critic.Health.Paused || critic.State != "paused" || !critic.CanResume {
			t.Fatalf("three marks in twenty-one: %s %+v", critic.State, critic.Health)
		}
		if shown := world.laptop.run(t, ctx, "program", "checks", "guardrails"); !strings.Contains(shown, rule+"  Paused: 3 of 21 not useful  ") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}

		// four more of gocritic's and one of errcheck's: the paused check is neither fixed nor told of, the other is
		world.commit(ctx, t, repository, "Clean up", map[string]string{"clean.go": strings.Replace(tmplChecksCritic(22, 4), "package api\n", "package api\n\nimport \"os\"\n\nfunc clean() {\n\tos.Remove(\"old\")\n}\n", 1)})
		third := run(3)
		asked := world.host.asked()
		if !slices.Equal(third.Review.Paused, []string{rule}) || third.Review.Fixed != 1 || slices.ContainsFunc(third.Review.Findings, func(finding sidecar.ProgramTemplateRunFinding) bool { return finding.Rule == rule }) ||
			strings.Contains(asked[len(asked)-1].Failure, "gocritic") || strings.Count(world.files(ctx, t, repository)["clean.go"], " == true") != 4 {
			t.Fatalf("a run past the pause: %+v asked for\n%s", third.Review, asked[len(asked)-1].Failure)
		}

		// only a person at a terminal starts it again, and the marks stay
		if out, err := runUserCliWithoutTty(world.laptop.terminal.command(ctx, world.laptop.terminal.executable, "program", "checks", "guardrails", "--resume=gocritic")); err == nil {
			t.Fatalf("a paused check resumed with nobody at a terminal: %s", out)
		}
		if _, critic := row(); !critic.Health.Paused {
			t.Fatal("the refused resume took effect")
		}
		// or its answer to her word at the terminal, which starts the check again for the next run
		resumed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		if said := world.laptop.confirm(t, ctx, "Start "+rule+" again? Its marks stay.", "y", "program", "checks", "guardrails", "--resume=gocritic"); !strings.Contains(said, rule+" runs again.") {
			t.Fatalf("the resume said %s", said)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		resumed()
		if _, critic := row(); critic.Health.Paused || critic.Health.NotUseful != 3 {
			t.Fatalf("the resumed check: %+v", critic.Health)
		}
		if fourth := run(4); fourth.Review.Fixed != 4 || len(fourth.Review.Paused) != 0 {
			t.Fatalf("the run after the resume: %+v", fourth.Review)
		}
		if _, critic := row(); critic.Health.Reported != 25 || critic.Health.NotUseful != 3 {
			t.Fatalf("after four runs: %+v", critic.Health)
		}
		world.closes(ctx, t, 0, tmplApproved, map[string]string{"finding": "boolExprSimplify", "rule": rule, "mark": "not_useful", "file": "gates.go"})
		qualification.finish(t)
	})
}

// One of TMPL-10's repositories.
type tmplChecksGuarded struct {
	name  string
	files map[string]string
	// The tools Guardrails runs there, in order.
	tools []string
	// Each file it writes or changes, with words it must hold.
	installs map[string][]string
	// How many findings are there before.
	findings int
	// A colleague's change, and each note it gets.
	change map[string]string
	notes  []string
	// What an agent's first attempt changes, and how the guard refuses it. None records another finding in the baseline.
	attempt map[string]string
	refusal string
	// The file of the finding there before, mended, and the suite of the repository's language.
	mended map[string]string
	suite  string
}

// A repository for each language, with a weakness from before, what Guardrails installs in it, and a change whose new
// weaknesses it has to name.
func tmplChecksGuardedRepositories() []*tmplChecksGuarded {
	return []*tmplChecksGuarded{
		{
			name: "api", tools: []string{"gofumpt", "golangci-lint", "staticcheck", "nolintlint", "depguard"}, findings: 1,
			files: map[string]string{"go.mod": "module acme.example/api\n\ngo 1.27\n", "old.go": "package api\n\nfunc old(ready bool) bool {\n\treturn ready == true\n}\n", ".golangci.yml": tmplChecksGolangci,
				"old_test.go": "package api\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {}\n"},
			mended: map[string]string{"old.go": "package api\n\nfunc old(ready bool) bool {\n\treturn ready\n}\n"}, suite: "Go",
			installs: map[string][]string{".golangci.yml": {"- gocritic", "require-explanation: true", "require-specific: true", "- depguard", "- gofumpt", "- staticcheck"},
				".github/workflows/ur-guardrails.yml": {`--new-from-merge-base="origin/$GITHUB_BASE_REF"`}},
			change: map[string]string{"new.go": "package api\n\nimport \"os\"\n\nfunc Unused() {\n\tos.Remove(\"a\") //nolint:errcheck\n}\n"},
			notes: []string{
				"failure new.go:6 golangci-lint: Error return value of `os.Remove` is not checked (errcheck)",
				"failure new.go:6 golangci-lint: directive `//nolint:errcheck` should provide explanation such as `//nolint:errcheck // this is why` (nolintlint)",
				"failure new.go:6 nolintlint: directive `//nolint:errcheck` should provide explanation such as `//nolint:errcheck // this is why` (nolintlint)",
				"failure new.go:5 deadcode: unreachable func: Unused",
			},
		},
		{
			name: "web", tools: []string{"Prettier", "ESLint", "typescript-eslint", "TypeScript", "dependency-cruiser"}, findings: 1,
			files: map[string]string{"package.json": "{\n  \"name\": \"web\"\n}\n", "tsconfig.json": "{}\n", "eslint.config.js": "export default [];\n", ".prettierrc.json": "{}\n", "src/old.ts": "export const old: any = 1;\nconsole.log(old);\n",
				"src/old.test.ts": "test(\"keeps the old\", () => expect(1).toBe(1));\n"},
			mended: map[string]string{"src/old.ts": "export const old: number = 1;\nconsole.log(old);\n"}, suite: "Vitest",
			installs: map[string][]string{".ur/guardrails/typescript-eslint.mjs": {`reportUnusedDisableDirectives: "error"`}, "eslint-suppressions.json": {"{}"}, ".dependency-cruiser.cjs": {"no-circular"}},
			change: map[string]string{"src/new.ts": "export const fresh = 1;\nlet n = 1; // eslint-disable-line no-alert\n",
				"src/knot.ts": "import { ring } from \"./ring\";\nexport const knot = () => ring;\n", "src/ring.ts": "import { knot } from \"./knot\";\nexport const ring = () => knot;\n"},
			notes: []string{
				"failure src/new.ts:2 eslint: Unused eslint-disable directive (no problems were reported from 'no-alert').",
				"failure src/new.ts:2 eslint: Unused eslint-disable directive (no problems were reported from 'no-alert').",
				"failure src/knot.ts:1 no-circular: src/knot.ts to src/ring.ts",
				"failure src/ring.ts:1 no-circular: src/ring.ts to src/knot.ts",
				"failure src/new.ts:1 Unused export: Nothing uses fresh",
			},
		},
		{
			name: "pipeline", tools: []string{"Ruff", "Ruff", "basedpyright", "import-linter"}, findings: 1,
			files:  tmplChecksPipeline(),
			mended: map[string]string{"encode/queue.py": "def drain(items):\n    return items\n"}, suite: "pytest",
			installs: map[string][]string{"ruff.toml": {"RUF100", "PGH004"}, ".github/workflows/ur-guardrails.yml": {"--baselinemode=lock"}},
			change:   map[string]string{"encode/fresh.py": "import os  # noqa\n\n\ndef fresh():\n    count: int = None  # noqa: E501\n    return count\n"},
			notes: []string{
				"failure encode/fresh.py:5 Ruff (RUF100): encode/fresh.py:5:1: RUF100 Unused `noqa` directive (unused: `E501`)",
				"failure encode/fresh.py:1 Ruff (PGH004): encode/fresh.py:1:1: PGH004 Use specific rule codes when using `noqa`",
				"failure encode/fresh.py:5 basedpyright: - error: \"None\" is not assignable to \"int\" (reportAssignmentType)",
				"failure encode/fresh.py:4 vulture: unused function 'fresh' (60% confidence)",
			},
		},
		{
			name: "engine", tools: []string{"rustfmt", "Clippy", "cargo-deny"}, findings: 1,
			files:  map[string]string{"Cargo.toml": "[package]\nname = \"engine\"\n", "Cargo.lock": "version = 4\n", "src/lib.rs": "#[allow(dead_code)]\nfn old() {}\n\n#[test]\nfn runs() {\n    old();\n}\n"},
			mended: map[string]string{"src/lib.rs": "#[cfg(test)]\nfn old() {}\n\n#[test]\nfn runs() {\n    old();\n}\n"}, suite: "cargo-nextest",
			installs: map[string][]string{"Cargo.toml": {"name = \"engine\"", "[lints.clippy]\nallow_attributes_without_reason = \"warn\""}, "deny.toml": {"[bans]", "wildcards = \"deny\""}},
			change:   map[string]string{"src/new.rs": "#[allow(dead_code)]\nfn new() {}\n"},
			notes:    []string{"failure src/new.rs:1 Clippy: warning: `allow` attribute without specifying a reason"},
		},
		{
			name: "ios", tools: []string{"SwiftFormat", "SwiftLint"}, findings: 1,
			files:  map[string]string{"Package.swift": "// swift-tools-version: 6.2\n", "Sources/App.swift": "let cart = value as! Cart\n", "Tests/AppTests.swift": "final class AppTests: XCTestCase {\n  func testCart() {}\n}\n"},
			mended: map[string]string{"Sources/App.swift": "let cart = value as? Cart\n"}, suite: "Swift",
			installs: map[string][]string{".swiftlint.yml": {"superfluous_disable_command: error"}},
			change:   map[string]string{"Sources/New.swift": "let total = 1 // swiftlint:disable:this force_try\n"},
			notes:    []string{"failure Sources/New.swift:1 SwiftLint: SwiftLint rule 'force_try' did not trigger a violation in the disabled region (superfluous_disable_command)"},
		},
		{
			name: "android", tools: []string{"ktfmt", "detekt"}, findings: 1,
			files:  map[string]string{"build.gradle.kts": "plugins {}\n", "app/Old.kt": "val old = 3 * 60\n", "app/OldTest.kt": "class OldTest {\n  @Test fun old() {}\n}\n"},
			mended: map[string]string{"app/Old.kt": "const val SECONDS = 60\nval old = 3 * SECONDS\n"}, suite: "Gradle",
			installs: map[string][]string{".ur/guardrails/detekt.yml": {"maxIssues: -1"}},
			change:   map[string]string{"app/New.kt": "val fresh = 2 * 90\n"},
			notes:    []string{"failure app/New.kt:1 detekt: This expression contains a magic number. [MagicNumber]"},
			// no Kotlin tool reports an unused suppression, so the guard counts each new one
			attempt: map[string]string{"app/Old.kt": "@Suppress(\"MagicNumber\")\nval old = 3 * 60\n"},
			refusal: "Refused: your change adds `@Suppress(\"MagicNumber\")` at app/Old.kt:1. Fix the finding, or leave it and say why.",
		},
	}
}

// Installs Guardrails on one of the six by install and holds what it did there: the previewed files alone, the
// repository's own tools and settings, each finding recorded once, and notes on what a change adds.
func guardTmplRepository(ctx context.Context, t testing.TB, world *tmplChecksWorld, row *tmplChecksGuarded, install func(preview *sidecar.ProgramTemplatePreview) *sidecar.ProgramTemplateResult) *sidecar.ProgramTemplateResult {
	t.Helper()
	const baseline = ".ur/guardrails/baseline.json"
	repository := "acme/" + row.name
	// the terminal's dry run is the app's plan, and writes nothing
	plan := world.preview(t, "guardrails", repository)
	dry := userReviewJson[sidecar.ProgramTemplatePreview](t, world.laptop.run(t, ctx, "program", "new", "--template=guardrails", "--repo="+repository, "--dry-run", "--json"), nil)
	if dry.PreviewSha256 != plan.PreviewSha256 || len(dry.Files) == 0 || len(tmplChecksPulls(t, world, repository)) != 0 {
		t.Fatalf("the terminal plans another install of %s than the app, or its dry run wrote something", repository)
	}
	result, preview := install(plan), plan
	tools := []string{}
	for _, check := range preview.Checks {
		tools = append(tools, check.Tool)
	}
	if !slices.Equal(tools, row.tools) || result.Findings != row.findings {
		t.Fatalf("Guardrails on %s runs %v and found %d", repository, tools, result.Findings)
	}
	files := world.files(ctx, t, repository)
	written := ""
	for _, change := range preview.Files {
		if change.Action != "adopt" && files[change.Path] != change.After {
			t.Fatalf("%s's %s is not the previewed one", repository, change.Path)
		}
		written += change.After
	}
	for name, words := range row.installs {
		for _, word := range words {
			if !strings.Contains(files[name], word) {
				t.Fatalf("%s's %s lacks %q:\n%s", repository, name, word, files[name])
			}
		}
	}
	for name, text := range row.files {
		if row.installs[name] == nil && files[name] != text {
			t.Fatalf("the install changed %s's own %s", repository, name)
		}
	}
	for _, check := range preview.Checks {
		written += strings.Join(check.Command, " ") + "\n"
	}
	if groups := regexp.MustCompile(`"ALL"|clippy::(restriction|nursery)|(?m)^(restriction|nursery) =`).FindAllString(written, -1); len(groups) != 0 {
		t.Fatalf("Guardrails turns on %v whole on %s", groups, repository)
	}
	recorded := map[string][]string{}
	if err := json.Unmarshal([]byte(files[baseline]), &recorded); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, tool := range row.tools {
		if _, ok := recorded[tool]; !ok {
			t.Fatalf("%s's baseline leaves out %s", repository, tool)
		}
	}
	for _, findings := range recorded {
		count += len(findings)
	}
	if count != row.findings {
		t.Fatalf("%s's baseline records %d findings of %d", repository, count, row.findings)
	}

	// a change's own findings on its lines, one it records in the baseline instead among them
	tool := row.tools[len(row.tools)-1]
	recorded[tool] = append(recorded[tool], "another")
	change := maps.Clone(row.change)
	change[baseline] = tmplChecksRequest(t, recorded) + "\n"
	pull := world.propose(ctx, t, repository, "Something new", change)
	job := world.pullJobs(ctx, t, pull)["ur-guardrails"]
	want := append([]string{"failure " + baseline + ":0 Guardrails: The baseline of " + tool + " may only fall"}, row.notes...)
	if notes := tmplChecksNotes(job); job.Conclusion != computetest.FakeGitCiFailure || !slices.Equal(notes, want) {
		t.Fatalf("the change to %s: %s with\n%s\n%s", repository, job.Conclusion, strings.Join(notes, "\n"), job.Log)
	}
	return result
}

// TMPL-10, the part the product can do. Guardrails takes each repository's own tools and configuration, records what it finds there once, and notes
// only what a change adds, an export nothing uses among it. The record never grows and can't be removed.
func TestE2eUserTmpl10Guardrails(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-10 guardrails", 2)
	closing := closeTmpl(t, "TMPL-10", nil)
	guarded := tmplChecksGuardedRepositories()
	repositories := map[string]map[string]string{}
	for _, row := range guarded {
		repositories[row.name] = row.files
	}
	runTmplChecksClosed(t, closing, "dana-guard", repositories, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const baseline = ".ur/guardrails/baseline.json"
		programs := map[string]sidecar.Id{}
		for i, row := range guarded {
			// a chaos run loses evs's answer to build1's claim of an install in the middle, which then runs once
			claimed := func() {}
			if i == len(guarded)/2 {
				claimed = qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
			}
			repository := "acme/" + row.name
			programs[repository] = guardTmplRepository(ctx, t, world, row, func(preview *sidecar.ProgramTemplatePreview) *sidecar.ProgramTemplateResult {
				return world.finish(ctx, t, world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: repository}, preview), preview)
			}).Program
			claimed()
		}

		// cargo-deny names no line, so what it bans fails the whole job
		manifest := world.files(ctx, t, "acme/engine")["Cargo.toml"]
		job := world.pullJobs(ctx, t, world.propose(ctx, t, "acme/engine", "Any version", map[string]string{"Cargo.toml": manifest + "\n[dependencies]\nserde = \"*\"\n"}))["ur-guardrails"]
		if notes := tmplChecksNotes(job); job.Conclusion != computetest.FakeGitCiFailure || len(notes) != 0 || !strings.Contains(job.Log, "found 1 wildcard dependency for crate 'serde'") {
			t.Fatalf("a wildcard dependency: %s with %q\n%s", job.Conclusion, notes, job.Log)
		}

		// the baseline of acme/api may fall, and a change without it fails
		held := map[string][]string{}
		if err := json.Unmarshal([]byte(world.files(ctx, t, "acme/api")[baseline]), &held); err != nil {
			t.Fatal(err)
		}
		held["golangci-lint"] = []string{}
		for _, row := range []struct{ title, text, note string }{
			{title: "Drop the baseline", note: "failure :0 Guardrails: " + baseline + " is missing"},
			{title: "Record a fix", text: tmplChecksRequest(t, held) + "\n"},
		} {
			job := world.pullJobs(ctx, t, world.propose(ctx, t, "acme/api", row.title, map[string]string{baseline: row.text}))["ur-guardrails"]
			if notes := strings.Join(tmplChecksNotes(job), "\n"); notes != row.note || (job.Conclusion == computetest.FakeGitCiSuccess) != (row.note == "") {
				t.Fatalf("%s: %s with %q\n%s", row.title, job.Conclusion, notes, job.Log)
			}
		}

		// Monday's run in each language: an agent that records its finding instead of fixing it, or suppresses it, is
		// refused, then fixes it, and the run ends on that language's own suite with the baseline as it was
		const recorded = "another finding\n"
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			for _, row := range guarded {
				// each repository's finding is in a file of its own
				if !slices.ContainsFunc(slices.Collect(maps.Keys(row.mended)), func(name string) bool { return tree[name] != "" }) {
					continue
				}
				switch {
				case request.Attempt == 1 && row.attempt != nil:
					maps.Copy(tree, row.attempt)
				case request.Attempt == 1:
					tree[baseline] += recorded
				default:
					tree[baseline] = strings.TrimSuffix(tree[baseline], recorded)
					maps.Copy(tree, row.mended)
				}
			}
			return tree, nil
		}
		pushes := len(world.git.Pushes())
		// or evs refuses build1's first claim as all six are due, and each still runs once
		due := qualification.disturb(t, world.World, world.refusedWrite(world.room.Sidecar()))
		world.runDue(ctx, t, tmplChecksTrigger, len(guarded))
		for _, row := range guarded {
			world.awaitOutcome(ctx, t, programs["acme/"+row.name], sidecar.ProgramScheduleCompleted)
		}
		due()
		refused, refusals := map[string]int{}, map[string]int{}
		for _, row := range guarded {
			refusals[cmp.Or(row.refusal, "Refused: your change edits the check configuration at "+baseline+". Propose it separately.")]++
		}
		for _, request := range world.host.asked() {
			if request.Attempt == 2 {
				refused[request.Failure]++
			}
		}
		kept := map[string]*tmplChecksRun{}
		for _, run := range world.host.kept() {
			kept[run.Target.Scope.Repository] = run
		}
		if !maps.Equal(refused, refusals) || len(world.host.asked()) != 2*len(guarded) || len(kept) != len(guarded) || len(world.git.Pushes()) != pushes {
			t.Fatalf("the six runs were refused %v in %d attempts, kept %d results and pushed %d times", refused, len(world.host.asked()), len(kept), len(world.git.Pushes())-pushes)
		}
		for _, row := range guarded {
			repository := "acme/" + row.name
			review := kept[repository].Review
			if review.Fixed != row.findings || review.Left != 0 || review.Candidate[baseline] != world.files(ctx, t, repository)[baseline] {
				t.Fatalf("the run on %s fixed %d, left %d, or changed its baseline to %s", repository, review.Fixed, review.Left, review.Candidate[baseline])
			}
			if !slices.ContainsFunc(world.host.ran(repository, "run"), func(command *tmplChecksCommand) bool { return command.Check.Whole && command.Check.Tool == row.suite }) {
				t.Fatalf("the run on %s never ran %s", repository, row.suite)
			}
			// the page of each program names what its run was sent back for
			if last := world.checks(t, programs[repository]).Last; last == nil || last.Attempts != 2 || !strings.Contains(strings.Join(last.Refusals, "\n"), "Refused: your change") {
				t.Fatalf("the laptop shows the run on %s as %+v", repository, last)
			}
		}
		world.unshown("finding")
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, len(guarded)), map[string]string{"source": tmplChecksCanary, "repository": "acme/engine", "finding": "This expression contains a magic number", "refusal": "Refused: your change"})
		qualification.finish(t)
	})
}
