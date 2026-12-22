//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-11: the CI gate, one check that tells the truth.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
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
	runTmplCi(t, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
		shell := world.shell()
		pipeline := world.addRepository(ctx, "pipeline", map[string]string{
			".github/workflows/ci.yml": tmpl11Pipeline,
			"pyproject.toml":           "[project]\nname = \"pipeline\"\nversion = \"1\"\n",
			"uv.lock":                  "version = 1\n",
			"docs/guide.md":            "Encode a list of words.\n",
			"pipeline/encode.py":       "def encode(words):\n    return \"\\n\".join(words)\n\n\ndef decode(text):\n    return text.split(\"\\n\")\n",
			"tests/test_encode.py":     "from pipeline.encode import decode, encode\n\n\ndef test_round_trip():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n",
		}, nil)
		world.git.ScriptCi(pipeline, "changes", tmpl11Filter("pipeline/", "tests/"))
		world.git.ScriptCi(pipeline, "unit-tests", shell)
		world.git.ScriptCi(pipeline, "ur-checks", shell)
		world.git.ScriptCi(pipeline, "ur-gate", shell)

		// the preview shows the whole change to her workflow before anything is filed
		preview := world.desk.run(t, ctx, "program", "new", "--template=ci-gate", "--repo="+pipeline, "--dry-run")
		for _, text := range []string{"merge  .github/workflows/ci.yml", "needs: [ur-checks, changes, unit-tests]", "# The pipeline's own checks.", "new  pytest.toml"} {
			if !strings.Contains(preview, text) {
				t.Fatalf("the gate's preview lacks %q:\n%s", text, preview)
			}
		}
		result := world.install(ctx, "ci-gate", pipeline)
		if result.Findings != 0 || !slices.Equal(world.enclave.commands("ci-gate"), []string{"uv run --locked pytest --junitxml=tests.xml"}) {
			t.Fatalf("the gate's first run in the enclave: %+v, %v", result, world.enclave.commands("ci-gate"))
		}
		world.merge(ctx, pipeline, result.Branch)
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
		pull, jobs = world.change(ctx, pipeline, "untested", map[string]string{"pipeline/encode.py": "def encode(words):\n    return \",\".join(words)\n\n\ndef decode(text):\n    return text.split(\";\")\n"}, "tests/test_encode.py")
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

// TMPL-11 whole. Steps 3 and 4 and the weekly run's two Holds lines need parts the product does not have.
func TestE2eUserTmpl11(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl11Gate holds steps 1 and 2, the empty suite and the Also. Missing in the product: " +
		"the enclave's worker and host of a template's schedule (sidecar.ProgramTemplateProvider has no implementation, and only cmd_daemon.go calls HostLocalProgramSchedules), " +
		"so no weekly run; the pull request a run's kept review becomes, with step 3's quarantine; and step 4's count of lost and newly skipped tests in CI with Dana's approval of the reason")
}
