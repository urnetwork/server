//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The Monday runs of TMPL-11 to TMPL-14, in the world of TMPL-6 to TMPL-10 (user_tmpl_checks_world_test.go): build1
// hosts the schedule, reads the repository, runs its checks, asks an agent for work and judges what comes back.
//
// The agent is a script of the case's, and the worker's checkout runs testdata/tmpl/ci.py. What proves a fix the product
// collects by itself, by that checkout's runs of its own rows, and what it says of the work is what a case holds. The one
// thing the worker brings is what a host's finished CI run comes to (TMPL-11), which no run on a commit that hasn't left
// can read.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The program each tool is a command of, with the words before its arguments.
var tmplWeeklyPrograms = map[string][]string{
	"pytest": {"uv", "run", "--locked", "pytest"}, "Hypothesis": {"uv", "run", "--locked", "pytest"},
	"Go": {"go"}, "rapid": {"go"}, "go fix": {"go"}, "deadcode": {"deadcode"}, "staticcheck": {"staticcheck"},
	"unparam": {"golangci-lint"}, "go mod tidy": {"go"}, "Gremlins": {"gremlins"},
	"knip": {"knip"}, "Vitest": {"vitest"}, "fast-check": {"vitest"},
	"cargo-nextest": {"cargo"}, "proptest": {"cargo"}, "cargo-mutants": {"cargo"},
	"cargo-shear": {"cargo"}, "Clippy": {"cargo"}, "cargo-semver-checks": {"cargo"},
}

// A file only that repository has, by which a tree says whose it is.
var tmplWeeklyFiles = map[string]string{"go.mod": "acme/api", "Cargo.toml": "acme/engine", "package.json": "acme/web", "pyproject.toml": "acme/pipeline"}

// What a repository's runs do past their checks.
type tmplWeeklyJob struct {
	// The agent's work: it edits the tree the attempt starts from, which is the last attempt's.
	fix func(attempt int, tree map[string]string)
	// The agent's last words after an attempt, nil for none.
	words func(attempt int) string
	// What the repository's CI came to on the finished attempt, nil where the product may not ask the worker for a word.
	measure func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error)
	// What each attempt was told, in order.
	told []string
}

// The checks' world for the templates that run each week, with the jobs they leave at the git host.
type tmplWeeklyWorld struct {
	*tmplChecksWorld
	jobsLock sync.Mutex
	jobs     map[string]*tmplWeeklyJob
}

// One attempt under the worker's own measurements.
type tmplWeeklyWorker struct {
	run             *tmplChecksChecker
	attempt         int
	base, candidate map[string]string
}

// Runs body over acme's repositories with the pinned tools of testdata/tmpl/ci.py, in the enclave and in CI. The world
// joins closing.
func withTmplWeeklyWorld(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplWeeklyWorld)) {
	t.Helper()
	runTmplChecksClosed(t, closing, name, repositories, false, func(ctx context.Context, t testing.TB, checks *tmplChecksWorld) {
		body(ctx, t, newTmplWeeklyWorld(t, checks))
	})
}

// The weekly runs of a world that has its repositories and its runner.
func newTmplWeeklyWorld(t testing.TB, checks *tmplChecksWorld) *tmplWeeklyWorld {
	t.Helper()
	world := &tmplWeeklyWorld{tmplChecksWorld: checks, jobs: map[string]*tmplWeeklyJob{}}
	world.publish(t)
	checks.host.fix = world.fix
	checks.host.witness = world.witness
	checks.host.finish = world.evidence
	return world
}

// Puts the tools in the registry build1 fetches from, with their pins, and where a CI runner finds them.
func (self *tmplWeeklyWorld) publish(t testing.TB) {
	t.Helper()
	func() {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		for _, key := range tmplCiInventory {
			tool := key[:strings.LastIndex(key, "@")]
			if tool == "go fuzz" || tool == "Atheris" {
				// a script of the template's own around the suite's program
				artifact := fmt.Appendf(nil, "# %s\nimport os, sys\nos.environ[\"PATH\"] = %q\nos.execv(\"/bin/sh\", [\"sh\", *sys.argv[1:]])\n", key, self.host.ci+":/usr/bin:/bin")
				self.host.pins[key], self.host.registry[key] = sha256.Sum256(artifact), artifact
				continue
			}
			words := tmplWeeklyPrograms[tool]
			if words == nil {
				continue
			}
			artifact := tmplWeeklyArtifact(key, words)
			self.host.pins[key], self.host.registry[key] = sha256.Sum256(artifact), artifact
		}
	}()
	script := filepath.Join(t.TempDir(), "ci.py")
	if err := os.WriteFile(script, tmplCiScript, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range tmplCiPrograms {
		if err := os.WriteFile(filepath.Join(self.host.ci, name), fmt.Appendf(nil, "#!/bin/sh\nexec python3 -I -B %s %s \"$@\"\n", script, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// The released form of a tool of testdata/tmpl/ci.py: the script, started with words before its own.
func tmplWeeklyArtifact(key string, words []string) []byte {
	return fmt.Appendf(nil, "#!/usr/bin/env -S python3 -I -B\n# %s\nimport sys\nsys.argv[1:1], sys.stderr = [\"%s\"], sys.stdout\n%s", key, strings.Join(words, "\", \""), tmplCiScript)
}

// Sets what the repository's next runs do. No run is under way.
func (self *tmplWeeklyWorld) work(repository string, job *tmplWeeklyJob) *tmplWeeklyJob {
	self.jobsLock.Lock()
	defer self.jobsLock.Unlock()
	self.jobs[repository] = job
	return job
}

// The work an agent does on a repository.
func (self *tmplWeeklyWorld) jobOf(repository string) (*tmplWeeklyJob, error) {
	self.jobsLock.Lock()
	defer self.jobsLock.Unlock()
	job := self.jobs[repository]
	if job == nil {
		return nil, fmt.Errorf("no agent works on %q", repository)
	}
	return job, nil
}

// Has the job of the repository the tree is of answer the fix.
func (self *tmplWeeklyWorld) fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
	repository := ""
	for file, name := range tmplWeeklyFiles {
		if _, ok := tree[file]; ok {
			repository = name
		}
	}
	job, err := self.jobOf(repository)
	if err != nil {
		return nil, err
	}
	job.told = append(job.told, request.Failure)
	job.fix(request.Attempt, tree)
	if job.words != nil && request.Reply != nil {
		request.Reply.Text = job.words(request.Attempt)
	}
	return tree, ctx.Err()
}

// A repository's work, and the worker of this try at it.
func (self *tmplWeeklyWorld) workerOf(run *tmplChecksChecker, base, candidate map[string]string) (*tmplWeeklyJob, *tmplWeeklyWorker, error) {
	job, err := self.jobOf(run.target.Scope.Repository)
	if err != nil {
		return nil, nil, err
	}
	return job, &tmplWeeklyWorker{run: run, attempt: len(job.told), base: base, candidate: candidate}, nil
}

// The tests of the finished work that fail on the code the run started from.
func (self *tmplWeeklyWorld) witness(ctx context.Context, run *tmplChecksChecker, base, candidate map[string]string) (map[string]bool, error) {
	_, worker, err := self.workerOf(run, base, candidate)
	if err != nil {
		return nil, err
	}
	results, err := worker.tests(ctx, worker.unchanged(), nil)
	if err != nil {
		return nil, err
	}
	failed := map[string]bool{}
	for name, passed := range results {
		if !passed {
			failed[name] = true
		}
	}
	return failed, nil
}

// What the repository's worker measured to prove its work.
func (self *tmplWeeklyWorld) evidence(ctx context.Context, run *tmplChecksChecker, base, candidate map[string]string) (sidecar.ProgramTemplateFinishEvidence, error) {
	job, worker, err := self.workerOf(run, base, candidate)
	if err != nil {
		return sidecar.ProgramTemplateFinishEvidence{}, err
	}
	if job.measure == nil {
		return sidecar.ProgramTemplateFinishEvidence{}, fmt.Errorf("%s's worker was asked what proves its fix", run.target.Scope.Repository)
	}
	return job.measure(ctx, worker)
}

// Monday: every installed program runs, count runs in all ended, and none of them pushed anything or touched a pull
// request.
func (self *tmplWeeklyWorld) monday(ctx context.Context, t testing.TB, repositories []string, count int) {
	t.Helper()
	pulls := func() []string {
		lines := []string{}
		for _, repository := range repositories {
			lines = append(lines, tmplChecksPulls(t, self.tmplChecksWorld, repository)...)
		}
		return lines
	}
	pushes, before := len(self.git.Pushes()), pulls()
	self.runDue(ctx, t, tmplChecksTrigger, count)
	if after := pulls(); len(self.git.Pushes()) != pushes || !slices.Equal(after, before) {
		t.Fatalf("Monday's runs pushed %d times and moved %v to %v", len(self.git.Pushes())-pushes, before, after)
	}
}

// The one result the repository's runs kept since the first skip of them, with the files it changes.
func (self *tmplWeeklyWorld) keptOf(ctx context.Context, t testing.TB, repository string, skip int) (*sidecar.ProgramTemplateRunReview, map[string]string) {
	t.Helper()
	runs := slices.DeleteFunc(self.host.kept(), func(run *tmplChecksRun) bool { return run.Target.Scope.Repository != repository })
	if len(runs) != skip+1 {
		t.Fatalf("%s's runs kept %d results, want %d", repository, len(runs), skip+1)
	}
	review, base, changed := &runs[skip].Review, self.files(ctx, t, repository), map[string]string{}
	for name, text := range review.Candidate {
		if before, ok := base[name]; !ok || before != text {
			changed[name] = text
		}
	}
	for name := range base {
		if _, ok := review.Candidate[name]; !ok {
			changed[name] = ""
		}
	}
	return review, changed
}

// Cleo's pull request, which she merges with its checks advisory.
func (self *tmplWeeklyWorld) merged(ctx context.Context, t testing.TB, repository, title string, files map[string]string) {
	t.Helper()
	pull := self.propose(ctx, t, repository, title, files)
	self.ci(ctx, t, repository, pull.Head)
	self.merge(ctx, t, repository, pull.Number, tmplChecksCleo)
}

// Requires what each attempt was told: the first the findings that hold those words, the others exactly the reason the
// one before it was not taken.
func requireTmplTold(t testing.TB, job *tmplWeeklyJob, findings []string, reasons ...string) {
	t.Helper()
	if len(job.told) != len(reasons)+1 || !slices.Equal(job.told[1:], reasons) {
		t.Fatalf("the attempts were told %q, want %q after the findings", job.told, reasons)
	}
	for _, words := range findings {
		if !strings.Contains(job.told[0], words) {
			t.Fatalf("the first attempt was not given %q:\n%s", words, job.told[0])
		}
	}
}

// The base's code under the finished work's tests.
func (self *tmplWeeklyWorker) unchanged() map[string]string {
	test := func(name string) bool {
		return strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "tests/") || strings.HasSuffix(name, ".test.ts")
	}
	tree := maps.Clone(self.base)
	maps.DeleteFunc(tree, func(name, _ string) bool { return test(name) })
	for name, text := range self.candidate {
		if test(name) {
			tree[name] = text
		}
	}
	return tree
}

// Runs one of the fetched tools in a copy of tree that holds nothing of another run.
func (self *tmplWeeklyWorker) tool(ctx context.Context, tree map[string]string, tool string, env map[string]string, command ...string) (string, int, error) {
	for key := range self.run.tools {
		at := strings.LastIndex(key, "@")
		if key[:at] != tool {
			continue
		}
		output, exit, err := self.run.run(ctx, tree, sidecar.ProgramTemplateCheck{Tool: tool, Version: key[at+1:], Command: command}, self.run.host.pins[key], env)
		if errors.Is(err, fs.ErrNotExist) {
			// a profile with no report
			err = nil
		}
		return string(output), exit, err
	}
	return "", 0, fmt.Errorf("the run fetched no %s", tool)
}

// Runs the repository's whole suite. Each test is named as the product names it.
func (self *tmplWeeklyWorker) tests(ctx context.Context, tree map[string]string, env map[string]string) (map[string]bool, error) {
	results := map[string]bool{}
	for key := range self.run.tools {
		tool := key[:strings.LastIndex(key, "@")]
		command := map[string][]string{
			"Go": {"go", "test", "-json", "-shuffle=on", "-count=1", "./..."}, "rapid": {"go", "test", "-json", "-shuffle=on", "-count=1", "./..."},
			"Hypothesis":    {"uv", "run", "--locked", "pytest", "--junitxml=tests.xml"},
			"cargo-nextest": {"cargo", "nextest", "run", "--profile", "ci", "--locked"},
			"Vitest":        {"vitest", "run", "--reporter=json", "--retry=0"},
		}[tool]
		if command == nil {
			continue
		}
		output, _, err := self.tool(ctx, tree, tool, env, command...)
		if err != nil {
			return nil, err
		}
		switch command[0] {
		case "go":
			for line := range strings.Lines(output) {
				var event struct{ Action, Package, Test string }
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					return nil, fmt.Errorf("go test printed %q: %w", line, err)
				}
				if event.Test != "" && event.Action != "run" {
					results[event.Package+"/"+event.Test] = event.Action == "pass"
				}
			}
		case "vitest":
			var report struct {
				TestResults []struct {
					Name             string
					AssertionResults []struct{ FullName, Status string }
				}
			}
			if err := json.Unmarshal([]byte(output), &report); err != nil {
				return nil, err
			}
			for _, suite := range report.TestResults {
				for _, test := range suite.AssertionResults {
					results[suite.Name+"/"+test.FullName] = test.Status == "passed"
				}
			}
		default:
			var report struct {
				Suites []struct {
					Cases []struct {
						Class string     `xml:"classname,attr"`
						Name  string     `xml:"name,attr"`
						Marks []struct{} `xml:",any"`
					} `xml:"testcase"`
				} `xml:"testsuite"`
			}
			if err := xml.Unmarshal([]byte(output), &report); err != nil {
				return nil, err
			}
			for _, suite := range report.Suites {
				for _, test := range suite.Cases {
					results[test.Class+"/"+test.Name] = len(test.Marks) == 0
				}
			}
		}
	}
	if len(results) == 0 {
		return nil, errors.New("the suite ran no test")
	}
	return results, nil
}
