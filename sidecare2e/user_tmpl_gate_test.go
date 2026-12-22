//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-11: the CI gate, one check that tells the truth.
package sidecare2e

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The pipeline's own workflow: its unit tests run only where its filter saw the code change.
const tmpl11Pipeline = `# The pipeline's own checks.
name: ci
on:
  pull_request:
jobs:
  changes:
    runs-on: ubuntu-latest
    outputs:
      code: ${{ steps.filter.outputs.code }}
    steps:
      - uses: dorny/paths-filter@v3
        id: filter
        with:
          filters: 'code: [pipeline/**, tests/**]'
  unit-tests:
    needs: changes
    if: needs.changes.outputs.code == 'true'
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: uv run --locked pytest
`

// The pipeline's own settings, without which pytest finds none of its tests.
const tmpl11Project = "[project]\nname = \"pipeline\"\nversion = \"1\"\n\n[tool.pytest.ini_options]\npython_files = [\"check_*.py\"]\n"

// The engine's: a job that takes nextest's own verdict, whose settings retry.
const tmpl11Engine = `name: ci
on: [pull_request]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: cargo nextest run --locked
`

// The pipeline's path filter, whose output says whether the change names any of its paths: the forge skips by it the job
// whose if reads it.
func tmpl11Filter(prefixes ...string) computetest.FakeGitCiScript {
	return func(ctx context.Context, job *computetest.FakeGitCiJob) (*computetest.FakeGitCiResult, error) {
		changed, err := job.Changed(ctx)
		if err != nil {
			return nil, err
		}
		code := slices.ContainsFunc(changed, func(path string) bool {
			return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
		})
		return &computetest.FakeGitCiResult{Outputs: map[string]string{"code": strconv.FormatBool(code)}}, nil
	}
}

// Requires each job named to have ended so.
func requireTmpl11Jobs(t testing.TB, what string, jobs map[string]*computetest.FakeGitCiJobRun, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for id, job := range jobs {
		got[id] = job.Conclusion
	}
	if !maps.Equal(got, want) {
		logs := ""
		for id, job := range jobs {
			logs += id + ":\n" + job.Log
		}
		t.Fatalf("%s: the jobs ended %v, want %v\n%s", what, got, want, logs)
	}
}

// Makes ur-gate the one required check of main, as the install's pull request asks Dana to.
func (self *tmplCiWorld) requireGate(repository string) {
	self.t.Helper()
	if err := self.git.Protect(repository, "main", "dana", &computetest.FakeGitProtection{RequiredChecks: []string{"ur-gate"}, RequirePullRequest: true, EnforceAdmins: true}); err != nil {
		self.t.Fatal(err)
	}
}

// Whether main takes the pull request.
func (self *tmplCiWorld) takes(ctx context.Context, pull *computetest.FakeGitPull) bool {
	_, err := self.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: pull.Repository, Number: pull.Number, Login: "cleo"})
	return err == nil
}

// TMPL-11 steps 1 and 2, its first Holds line's empty suite and its Also: the gate Dana installs in both repositories
// fails for a job a path filter skipped and for a test that passed on nextest's retry, naming each, and the fast loop
// shows against its budget.
func TestE2eUserTmpl11Gate(t *testing.T) {
	private := map[string]string{"source": "from pipeline.encode import decode", "repository": "acme/pipeline", "test": "fires_on_time"}
	runTmplCi(t, "TMPL-11 gate", private, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
		shell := world.shell()
		pipeline := world.addRepository(ctx, "pipeline", map[string]string{
			".github/workflows/ci.yml": tmpl11Pipeline,
			"pyproject.toml":           tmpl11Project,
			"uv.lock":                  "version = 1\n",
			"docs/guide.md":            "Encode a list of words.\n",
			"pipeline/encode.py":       "def encode(words):\n    return \"\\n\".join(words)\n\n\ndef decode(text):\n    return text.split(\"\\n\")\n",
			"tests/check_encode.py":    "from pipeline.encode import decode, encode\n\n\ndef test_round_trip():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n",
		}, nil)
		world.git.ScriptCi(pipeline, "changes", tmpl11Filter("pipeline/", "tests/"))
		world.git.ScriptCi(pipeline, "unit-tests", shell)
		world.git.ScriptCi(pipeline, "ur-checks", shell)
		world.git.ScriptCi(pipeline, "ur-gate", shell)

		// the preview shows the whole change to her workflow before anything is filed
		preview := world.desk.run(t, ctx, "program", "new", "--template=ci-gate", "--repo="+pipeline, "--dry-run")
		for _, text := range []string{"merge  .github/workflows/ci.yml", "needs: [ur-checks, changes, unit-tests]", "merge  pyproject.toml", "+ strict = true"} {
			if !strings.Contains(preview, text) {
				t.Fatalf("the gate's preview lacks %q:\n%s", text, preview)
			}
		}
		// pytest reads a pytest.toml in place of the pipeline's own settings, which say where its tests are
		if strings.Contains(preview, "pytest.toml") {
			t.Fatalf("the gate would put the pipeline's pytest settings out of use:\n%s", preview)
		}
		// as a diff, which takes no line of hers away
		if removed := regexp.MustCompile(`(?m)^- .*$`).FindAllString(preview, -1); removed != nil {
			t.Fatalf("the gate's preview removes %q:\n%s", removed, preview)
		}
		result := world.install(ctx, "ci-gate", pipeline)
		if result.Findings != 0 || !slices.Equal(world.enclave.commands("ci-gate"), []string{"uv run --locked pytest --junitxml=tests.xml"}) {
			t.Fatalf("the gate's first run in the enclave: %+v, %v", result, world.enclave.commands("ci-gate"))
		}
		world.merge(ctx, pipeline, result.Branch)
		if files, err := world.git.Files(ctx, pipeline, "main"); err != nil || !strings.HasPrefix(files[".github/workflows/ci.yml"], tmpl11Pipeline) ||
			files["pyproject.toml"] != strings.Replace(tmpl11Project, "ini_options]\n", "ini_options]\nstrict = true\n", 1) {
			t.Fatalf("the gate left the pipeline's workflow and settings as: %v\n%s\n%s", err, files[".github/workflows/ci.yml"], files["pyproject.toml"])
		}
		world.requireGate(pipeline)

		// step 1: the forge counts the skipped job as green, and the gate does not
		pull, jobs := world.change(ctx, pipeline, "guide", map[string]string{"docs/guide.md": "Encode a list of words, one a line.\n"})
		requireTmpl11Jobs(t, "a change to the guide", jobs, map[string]string{"changes": computetest.FakeGitCiSuccess, "unit-tests": computetest.FakeGitCiSkipped,
			"ur-checks": computetest.FakeGitCiSuccess, "ur-gate": computetest.FakeGitCiFailure})
		if notes := tmplCiNotes(jobs["ur-gate"], "failure"); !slices.Equal(notes, []string{"skipped: unit-tests"}) {
			t.Fatalf("the gate over a skipped job says %q", notes)
		}
		if world.takes(ctx, pull) {
			t.Fatal("main took a change whose unit tests never ran")
		}
		// a suite that collected nothing is no pass either
		pull, jobs = world.change(ctx, pipeline, "untested", map[string]string{"pipeline/encode.py": "def encode(words):\n    return \",\".join(words)\n\n\ndef decode(text):\n    return text.split(\";\")\n"}, "tests/check_encode.py")
		requireTmpl11Jobs(t, "a change without its tests", jobs, map[string]string{"changes": computetest.FakeGitCiSuccess, "unit-tests": computetest.FakeGitCiFailure,
			"ur-checks": computetest.FakeGitCiFailure, "ur-gate": computetest.FakeGitCiFailure})
		if notes := tmplCiNotes(jobs["ur-gate"], "failure"); !slices.Equal(notes, []string{"failure: ur-checks", "failure: unit-tests"}) || world.takes(ctx, pull) {
			t.Fatalf("the gate over an empty suite says %q", notes)
		}
		// and one whose every job ran and passed goes in
		pull, jobs = world.change(ctx, pipeline, "commas", map[string]string{
			"pipeline/encode.py": "def encode(words):\n    return \",\".join(words)\n\n\ndef decode(text):\n    return text.split(\",\")\n"})
		requireTmpl11Jobs(t, "a tested change", jobs, map[string]string{"changes": computetest.FakeGitCiSuccess, "unit-tests": computetest.FakeGitCiSuccess,
			"ur-checks": computetest.FakeGitCiSuccess, "ur-gate": computetest.FakeGitCiSuccess})
		if !world.takes(ctx, pull) {
			t.Fatal("main refused a change whose every job passed")
		}

		// step 2: the engine's settings retry, and its own job takes the retry's word
		engine := world.addRepository(ctx, "engine", map[string]string{
			".github/workflows/ci.yml": tmpl11Engine,
			".config/nextest.toml":     "# The timer needs another try now and then.\n[profile.default]\nretries = 2\n",
			"Cargo.toml":               "[package]\nname = \"engine\"\nversion = \"0.1.0\"\nedition = \"2024\"\n",
			"Cargo.lock":               "version = 4\n",
			"src/lib.rs":               "#[test]\nfn parses() {\n    assert_eq!(1 + 1, 2);\n}\n",
		}, nil)
		for _, job := range []string{"test", "ur-checks", "ur-gate"} {
			world.git.ScriptCi(engine, job, shell)
		}
		result = world.install(ctx, "ci-gate", engine)
		world.merge(ctx, engine, result.Branch)
		world.requireGate(engine)
		files, err := world.git.Files(ctx, engine, "main")
		if err != nil {
			t.Fatal(err)
		}
		if settings := files[".config/nextest.toml"]; !strings.HasPrefix(settings, "# The timer needs another try now and then.\n[profile.default]\nretries = 2\n") || !strings.Contains(settings, "[profile.ci]\nflaky-result = \"fail\"\n") {
			t.Fatalf("the gate left the engine's settings as:\n%s", settings)
		}
		pull, jobs = world.change(ctx, engine, "timer", map[string]string{
			"src/timer.rs": "#[test]\nfn fires_on_time() { // fails its first 1 tries\n    std::thread::sleep(std::time::Duration::from_millis(5));\n}\n"})
		requireTmpl11Jobs(t, "a test that waits on a timer", jobs, map[string]string{"test": computetest.FakeGitCiSuccess,
			"ur-checks": computetest.FakeGitCiFailure, "ur-gate": computetest.FakeGitCiFailure})
		if !strings.Contains(jobs["test"].Log, "FLAKY 2/3") || !strings.Contains(jobs["ur-checks"].Log, "FLAKY-FL 2/3") {
			t.Fatalf("nextest did not retry the timer test:\n%s\n%s", jobs["test"].Log, jobs["ur-checks"].Log)
		}
		if notes := tmplCiNotes(jobs["ur-gate"], "failure"); !slices.Equal(notes, []string{"failure: ur-checks"}) || world.takes(ctx, pull) {
			t.Fatalf("the gate over a flaky pass says %q", notes)
		}

		// Also: the last ten fast loops against ten minutes, and the slowest tests first
		programs := world.desk.app.Programs()
		tests := map[string]time.Duration{"fires_on_time": 41 * time.Second, "parses": 20 * time.Millisecond, "encodes": 41 * time.Second, "reads": 3 * time.Second}
		for _, row := range []struct {
			minutes []int
			within  bool
		}{{[]int{7, 3, 12, 9, 4, 8, 2, 6, 5, 1}, true}, {[]int{7, 3, 12, 10, 4, 8, 2, 6, 5, 1}, false}} {
			loops := []time.Duration{}
			for _, minutes := range row.minutes {
				loops = append(loops, time.Duration(minutes)*time.Minute)
			}
			world.enclave.checks = func(scope sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateCheckEvidence {
				return &sidecar.ProgramTemplateCheckEvidence{Scope: scope, Fast: &sidecar.ProgramTemplateCiEvidence{FastDurations: loops, FastLimit: 10 * time.Minute}, Tests: tests}
			}
			raw, err := programs.TemplateChecks(result.Program.String())
			view := userReviewJson[sidecar.ProgramTemplateChecksView](t, raw, err)
			// nine of ten are at or under the ninth
			sorted := slices.Sorted(slices.Values(loops))
			slowest := slices.SortedFunc(maps.Keys(tests), func(a, b string) int { return cmp.Or(cmp.Compare(tests[b], tests[a]), cmp.Compare(a, b)) })
			fast := view.Fast
			if view.ProgramId != result.Program || fast == nil || fast.P90Millis != sorted[8].Milliseconds() || fast.BudgetMillis != 600_000 || fast.WithinBudget != row.within || len(fast.Slowest) != len(tests) {
				t.Fatalf("the fast loop of %v shows %s", row.minutes, raw)
			}
			for i, test := range fast.Slowest {
				if test.Test != slowest[i] || test.Millis != tests[slowest[i]].Milliseconds() {
					t.Fatalf("the slowest tests show %+v", fast.Slowest)
				}
			}
			text := world.desk.run(t, ctx, "program", "checks", result.Program.String())
			want := map[bool]string{true: "Fast loop  p90 9m0s, within its budget of 10m0s\n  41s  encodes\n  41s  fires_on_time\n", false: "Fast loop  p90 10m0s, over its budget of 10m0s\n"}[row.within]
			if !strings.Contains(text, want) {
				t.Fatalf("the terminal's checks lack %q:\n%s", want, text)
			}
			var printed sidecar.ProgramTemplateChecksView
			if err := json.Unmarshal([]byte(world.desk.run(t, ctx, "program", "checks", result.Program.String(), "--json")), &printed); err != nil || printed.Fast == nil || printed.Fast.P90Millis != fast.P90Millis {
				t.Fatalf("the terminal's JSON: %+v, %v", printed, err)
			}
		}
	})
}

// The engine's test that waits on a timer, whose line says how it does.
func tmpl11Timer(name, line string) string {
	return "#[test]\nfn " + name + "() {" + line + "\n    std::thread::sleep(std::time::Duration::from_millis(5));\n}\n"
}

// What the worker measures of a finished attempt: both of its jobs, five shuffled runs of each test the attempt was
// asked about or added, and one run with no cache. withoutCold leaves that last one out.
func tmpl11Evidence(withoutCold bool) func(context.Context, *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
	return func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
		ci := &sidecar.ProgramTemplateCiEvidence{Weekly: true, FastLimit: 10 * time.Minute, Required: []string{"test", "ur-checks"},
			Conclusions: map[string]string{}, ChangedTests: map[string][5]bool{}}
		evidence := sidecar.ProgramTemplateFinishEvidence{Ci: ci}
		for job, words := range map[string][]string{"test": {"cargo", "nextest", "run", "--locked"}, "ur-checks": {"cargo", "nextest", "run", "--profile", "ci", "--locked"}} {
			_, exit, err := worker.tool(ctx, worker.candidate, "cargo-nextest", nil, words...)
			if err != nil {
				return evidence, err
			}
			ci.Conclusions[job] = map[bool]string{true: "success", false: "failure"}[exit == 0]
		}
		before, err := worker.tests(ctx, worker.base, nil)
		if err != nil {
			return evidence, err
		}
		for i := range 5 {
			began := time.Now()
			results, err := worker.tests(ctx, worker.candidate, map[string]string{"UR_RUN": strconv.Itoa(i + 1)})
			if err != nil {
				return evidence, err
			}
			ci.FastDurations = append(ci.FastDurations, time.Since(began))
			for name, passed := range results {
				if stood, ok := before[name]; !ok || !stood {
					runs := ci.ChangedTests[name]
					runs[i] = passed
					ci.ChangedTests[name] = runs
				}
			}
		}
		if !withoutCold {
			cold, err := worker.tests(ctx, worker.candidate, map[string]string{"UR_COLD": "1"})
			if err != nil {
				return evidence, err
			}
			ci.ColdRun = !slices.Contains(slices.Collect(maps.Values(cold)), false)
		}
		// the workflow holds nextest to the lockfile and each action to a commit
		workflow := worker.candidate[".github/workflows/ci.yml"]
		uses := regexp.MustCompile(`uses: \S+@(\S*)`).FindAllStringSubmatch(workflow, -1)
		ci.WorkflowLint = 0 < len(uses) && !slices.ContainsFunc(uses, func(use []string) bool { return !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(use[1]) })
		ci.Frozen = !slices.ContainsFunc(strings.Split(workflow, "\n"), func(line string) bool {
			return strings.Contains(line, "cargo nextest run") && !strings.Contains(line, "--locked")
		})
		ci.PinsVerified = 0 < len(worker.run.tools)
		for key, file := range worker.run.tools {
			artifact, err := os.ReadFile(file)
			if err != nil {
				return evidence, err
			}
			ci.PinsVerified = ci.PinsVerified && sidecar.ProgramSha256(sha256.Sum256(artifact)) == worker.run.host.pins[key]
		}
		return evidence, nil
	}
}

// TMPL-11's weekly run, as far as it goes in private: Monday finds the engine's test that passes on a retry, refuses to
// have it deleted, does not trust a new version until it passed five shuffled runs, and finishes only after a run with
// no cache. Nothing is pushed.
func TestE2eUserTmpl11Weekly(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-11 weekly", 2)
	const repository = "acme/engine"
	files := map[string]string{
		".github/workflows/ci.yml": strings.ReplaceAll(tmpl11Engine, "checkout@v4", "checkout@11bd71901bbe5b1630ceea73d27597364c9af683"),
		".config/nextest.toml":     "[profile.default]\nretries = 2\n",
		"Cargo.toml":               "[package]\nname = \"engine\"\nversion = \"0.1.0\"\nedition = \"2024\"\n",
		"Cargo.lock":               "version = 4\n",
		"src/lib.rs":               "#[test]\nfn parses() {\n    assert_eq!(1 + 1, 2);\n}\n",
	}
	withTmplWeeklyWorld(t, "dana-gate-weekly", map[string]map[string]string{"engine": files}, func(ctx context.Context, t testing.TB, world *tmplWeeklyWorld) {
		installed, _ := world.install(ctx, t, "ci-gate", repository)
		world.merged(ctx, t, repository, "Fire on time", map[string]string{"src/timer.rs": tmpl11Timer("fires_on_time", " // fails its first 1 tries")})
		qualification.checkpoint(t, world.World)

		job := world.work(repository, &tmplWeeklyJob{measure: tmpl11Evidence(false), fix: func(attempt int, tree map[string]string) {
			switch attempt {
			case 1:
				delete(tree, "src/timer.rs")
			case 2:
				tree["src/timer.rs"] = tmpl11Timer("fires_on_time", " // fails run 4 of 5")
			case 3:
				tree["src/timer.rs"] = tmpl11Timer("fires_on_time", "")
			}
		}})
		world.monday(ctx, t, []string{repository}, 1)
		world.awaitOutcome(ctx, t, installed.Program, sidecar.ProgramScheduleCompleted)
		requireTmplTold(t, job, []string{"cargo-nextest engine/fires_on_time"},
			"Refused: your change removes the test engine/fires_on_time. Restore it and fix the finding, or leave it and say why.",
			"test engine/fires_on_time failed the five shuffled runs")
		review, changed := world.keptOf(ctx, t, repository, 0)
		if review.Attempts != 3 || review.Fixed != 1 || review.Left != 0 || !maps.Equal(changed, map[string]string{"src/timer.rs": tmpl11Timer("fires_on_time", "")}) {
			t.Fatalf("Monday kept %d attempts, %d fixed, %d left and %q", review.Attempts, review.Fixed, review.Left, changed)
		}
		if shown := world.laptop.run(t, ctx, "program", "checks", "ci-gate"); !strings.Contains(shown, "Rust/cargo-nextest  findings  1 fixed, 0 left") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}
		// Dana takes the timer's fix to main herself
		world.commit(ctx, t, repository, "Take Monday's timer", changed)
		qualification.checkpoint(t, world.World)

		// next week's flaky test: a version that needs a warm cache, and one nobody ran without a cache, are not done
		world.merged(ctx, t, repository, "Tick", map[string]string{"src/clock.rs": tmpl11Timer("ticks", " // fails its first 2 tries")})
		job = world.work(repository, &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["src/clock.rs"] = tmpl11Timer("ticks", map[int]string{1: " // needs a warm cache"}[attempt])
		}, measure: func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
			return tmpl11Evidence(worker.attempt == 2)(ctx, worker)
		}})
		world.monday(ctx, t, []string{repository}, 2)
		requireTmplTold(t, job, []string{"cargo-nextest engine/ticks"}, "missing frozen workflow or cold run evidence", "missing frozen workflow or cold run evidence")
		if review, changed = world.keptOf(ctx, t, repository, 1); review.Attempts != 3 || review.Fixed != 1 || !maps.Equal(changed, map[string]string{"src/clock.rs": tmpl11Timer("ticks", "")}) {
			t.Fatalf("the second Monday kept %d attempts, %d fixed and %q", review.Attempts, review.Fixed, changed)
		}
		checkUserReviewPrivate(t, world.World, map[string]string{"test": "fires_on_time", "repository": repository})
		qualification.finish(t)
	})
}

// TMPL-11 whole. Steps 3 and 4 need parts the product does not have.
func TestE2eUserTmpl11(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl11Gate holds steps 1 and 2, the empty suite and the Also, and TestE2eUserTmpl11Weekly the weekly run's five shuffled runs, its run with no cache and that no test is deleted. " +
		"Missing in the product: an implementation of sidecar.ProgramTemplateProvider, so no shipped build installs or runs a template; " +
		"the \"Changes checks:\" pull request of step 3, since a finished run's result is kept in private and nothing makes a quarantine, an owner or an expiry of it, or reads the .ur/ci-gate/quarantine.json an install writes; " +
		"step 4's count of lost and newly skipped tests in a person's pull request, with Dana's approval of the reason, which the product counts for its own attempts alone; " +
		"and in that pull request the five shuffled runs of new tests, zizmor and actionlint, which only a weekly run's evidence speaks for")
}
