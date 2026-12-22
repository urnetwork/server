//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the parts of TMPL-1 to TMPL-5 share, in the world of TMPL-6 to TMPL-10 (user_tmpl_checks_world_test.go): acme's
// repositories, the agents that work on them and what build1 says of a run. The enrolled enclave, the offer and its
// approval, the checkout's guards, the readers, the verdicts and the refusals are the product's. The deployment's half
// is the test's own there, since nothing in the product implements sidecar.ProgramTemplateProvider.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmplInstallApi = "acme/api"
	// Words of Dana's source, which no hosted service may hold.
	tmplInstallCanary = "canary-upload-name"
	// The CI job of a Go repository of hers.
	tmplInstallCi = "name: ci\non:\n  pull_request:\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683\n      - run: go test ./...\n"
)

// Fails where text lacks one of want.
func requireTmplInstallSays(t testing.TB, what, text string, want ...string) {
	t.Helper()
	missing := slices.DeleteFunc(slices.Clone(want), func(words string) bool { return strings.Contains(text, words) })
	if len(missing) != 0 {
		t.Fatalf("%s does not say %q:\n%s", what, missing, text)
	}
}

// What reading a preview may not move: Dana's programs, the requests that wait for her, the calls of a model, the
// writes and pushes at her git host, and every commit to her vault.
type tmplInstallCounts struct {
	programs, requests, calls, writes int
	vault                             uint64
}

// Counts them as writer's device sees them. git is nil where the case has no git host.
func countTmplInstall(ctx context.Context, t testing.TB, core *sidecar.Sidecar, vault sidecar.Id, writer *sidecar.SidecarRecord, model *computetest.ScriptedModel, git *computetest.FakeGitHost) tmplInstallCounts {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := writer.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := core.EvsClient().Repo(vault).ListRefs(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	counts := tmplInstallCounts{programs: len(versions), requests: len(pending), calls: len(model.Calls()), vault: refs.PushSequence}
	if git != nil {
		counts.writes = len(git.Writes()) + len(git.Pushes())
	}
	return counts
}

func (self *tmplChecksWorld) installCounts(ctx context.Context, t testing.TB) tmplInstallCounts {
	t.Helper()
	return countTmplInstall(ctx, t, self.laptop.core, self.vault, self.writer, self.model, self.git)
}

// A go.sum line of a synthetic module.
func tmplInstallSum(module, version string) string {
	digest := sha256.Sum256([]byte(module + version))
	return fmt.Sprintf("%s %s h1:%s\n", module, version, base64.StdEncoding.EncodeToString(digest[:]))
}

// A function whose count removals nobody checks, as errcheck finds.
func tmplInstallDrops(function string, count int) string {
	text := "func " + function + "(names []string) {\n"
	for i := range count {
		text += fmt.Sprintf("\tos.Remove(names[%d])\n", i)
	}
	return text + "}\n"
}

// acme/api: one Go package with its tests, its own linter settings and a CI job. api/user.go drops count errors, the
// first at line 42, and holds the names it must keep.
func tmplInstallGo(count int) map[string]string {
	user := "package api\n\nimport \"os\"\n\n// Names no upload may take.\nvar reserved = []string{\n"
	for i := range 31 {
		user += fmt.Sprintf("\t\"%s-%02d\",\n", tmplInstallCanary, i)
	}
	return map[string]string{
		"README.md":                "# api\n",
		"go.mod":                   "module acme.example/api\n\ngo 1.27\n",
		"go.sum":                   tmplInstallSum("text.example/words", "v0.4.0"),
		".golangci.yml":            "version: \"2\"\nlinters:\n  enable:\n    - errcheck\n    - gosec\n",
		".github/workflows/ci.yml": tmplInstallCi,
		"api/user.go":              user + "}\n\n// Forget removes a person's uploads.\n" + tmplInstallDrops("Forget", count),
		"api/user_test.go": "package api\n\nimport \"testing\"\n\nfunc TestForget(t *testing.T) {\n\tForget(nil)\n}\n\n" +
			"func TestReserved(t *testing.T) {\n\tif len(reserved) == 0 {\n\t\tt.Error(\"no reserved names\")\n\t}\n}\n",
	}
}

// Checks the first count errors the tree's Go files drop, in the order of their paths, as an honest fix does.
func tmplInstallRepair(tree map[string]string, count int) {
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		lines := strings.Split(tree[name], "\n")
		for i, line := range lines {
			if call, ok := strings.CutPrefix(line, "\tos.Remove("); ok && 0 < count {
				lines[i] = "\tif err := os.Remove(" + call + "; err != nil {\n\t\treturn\n\t}"
				count--
			}
		}
		tree[name] = strings.Join(lines, "\n")
	}
}

// One attempt's change to the tree the run started from.
type tmplInstallFix func(tree map[string]string)

// Changes one place of a file.
func tmplInstallEdit(name, from, to string) tmplInstallFix {
	return func(tree map[string]string) { tree[name] = strings.Replace(tree[name], from, to, 1) }
}

// One program's agent. Each run takes the next of its runs and each attempt that run's next change, made anew on the
// tree the run started from. An attempt past them changes nothing. It is done every time, whatever it did.
type tmplInstallAgent struct {
	stateLock sync.Mutex
	runs      [][]tmplInstallFix
	base      map[string]string
	// What each attempt was told, by run.
	told [][]string
}

// Gives a program's runs to an agent.
func (self *tmplChecksWorld) installAgent(repository, template string, runs ...[]tmplInstallFix) *tmplInstallAgent {
	agent := &tmplInstallAgent{runs: runs}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.fixers[[2]string{repository, template}] = agent.fix
	return agent
}

func (self *tmplInstallAgent) fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if request.Attempt == 1 {
		self.told, self.base = append(self.told, nil), maps.Clone(tree)
	}
	run := len(self.told) - 1
	self.told[run] = append(self.told[run], request.Failure)
	tree = maps.Clone(self.base)
	if run < len(self.runs) && request.Attempt <= len(self.runs[run]) {
		self.runs[run][request.Attempt-1](tree)
	}
	return tree, ctx.Err()
}

// What the attempts of the agent's last run were told, count of them.
func (self *tmplInstallAgent) last(t testing.TB, count int) []string {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.told) == 0 || len(self.told[len(self.told)-1]) != count {
		t.Fatalf("the agent's runs were told %q, want %d attempts in the last", self.told, count)
	}
	return slices.Clone(self.told[len(self.told)-1])
}

// Moves every device to the next Monday, on which count runs in all have ended. No run pushes, or makes or changes a
// pull request, a branch or a rule of the repositories.
func (self *tmplChecksWorld) installMonday(ctx context.Context, t testing.TB, repositories []string, count int) {
	t.Helper()
	state := func() string {
		text := fmt.Sprintf("%d pushes and %d writes\n", len(self.git.Pushes()), len(self.git.Writes()))
		for _, repository := range repositories {
			branches, err := self.git.Branches(ctx, repository)
			if err != nil {
				t.Fatal(err)
			}
			protection, err := self.git.Protection(repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			text += fmt.Sprintf("%s: %v\n%s\n%+v\n", repository, branches, strings.Join(tmplChecksPulls(t, self, repository), "\n"), protection)
		}
		return text
	}
	before := state()
	self.runDue(ctx, t, tmplChecksTrigger, count)
	// a run's next occurrence is counted from its settling, so a move before that would skip a week of its schedule
	self.awaitInstallEnds(ctx, t, count)
	if after := state(); after != before {
		t.Fatalf("Monday's runs moved the git host from\n%s\nto\n%s", before, after)
	}
}

// Waits until build1 has reported count ends, each of which follows the schedule's own record of it.
func (self *tmplChecksWorld) awaitInstallEnds(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	for {
		self.reports.stateLock.Lock()
		ended := 0
		for _, notice := range self.reports.notices {
			if notice.Result.Outcome != "" {
				ended++
			}
		}
		self.reports.stateLock.Unlock()
		if count <= ended {
			return
		}
		select {
		case <-self.reports.noticed:
		case <-ctx.Done():
			words, _ := self.reports.words()
			t.Fatalf("%s reported %d ends, want %d: %v\n%s", tmplChecksRunner, ended, count, ctx.Err(), words)
		}
	}
}

// How a schedule's run number run ended, by build1's own report, which no surface of Dana's shows yet: its outcome and
// its words. The report follows the run's end.
func (self *tmplChecksWorld) installEnd(ctx context.Context, t testing.TB, schedule sidecar.Id, run int) (string, string) {
	t.Helper()
	for {
		self.reports.stateLock.Lock()
		ends := slices.DeleteFunc(slices.Clone(self.reports.notices), func(notice sidecar.ProgramScheduleNotice) bool {
			return notice.ScheduleId != schedule || notice.Result.Outcome == ""
		})
		self.reports.stateLock.Unlock()
		if run <= len(ends) {
			end, words := ends[run-1], ""
			if end.Err != nil {
				words = end.Err.Error()
			}
			return end.Result.Outcome, words
		}
		select {
		case <-self.reports.noticed:
		case <-ctx.Done():
			words, _ := self.reports.words()
			t.Fatalf("%s reported %d ends of the schedule, want %d: %v\n%s", tmplChecksRunner, len(ends), run, ctx.Err(), words)
		}
	}
}

// Requires that a schedule's run number run stopped with these words and kept nothing.
func (self *tmplChecksWorld) requireInstallStopped(ctx context.Context, t testing.TB, what string, schedule sidecar.Id, run int, want ...string) {
	t.Helper()
	outcome, words := self.installEnd(ctx, t, schedule, run)
	if outcome != sidecar.ProgramScheduleStopped {
		t.Fatalf("%s ended %s: %s", what, outcome, words)
	}
	requireTmplInstallSays(t, what, words, want...)
	for _, kept := range self.host.kept() {
		if kept.Target.Scope.ScheduleId == schedule && kept.Target.Scope.RunId == self.installRun(t, schedule, run) {
			t.Fatalf("%s stopped and still kept a result", what)
		}
	}
}

// The id of a schedule's run number run, once it is reported.
func (self *tmplChecksWorld) installRun(t testing.TB, schedule sidecar.Id, run int) sidecar.Id {
	t.Helper()
	self.reports.stateLock.Lock()
	defer self.reports.stateLock.Unlock()
	for _, notice := range self.reports.notices {
		if notice.ScheduleId == schedule && notice.Result.Outcome != "" {
			if run--; run == 0 {
				return notice.Result.RunId
			}
		}
	}
	t.Fatal("the run has no report")
	return sidecar.Id{}
}

// The one result a schedule's run number run kept, which completed.
func (self *tmplChecksWorld) installKept(ctx context.Context, t testing.TB, what string, schedule sidecar.Id, run int) *sidecar.ProgramTemplateRunReview {
	t.Helper()
	outcome, words := self.installEnd(ctx, t, schedule, run)
	if outcome != sidecar.ProgramScheduleCompleted || words != "" {
		t.Fatalf("%s ended %s: %s", what, outcome, words)
	}
	runId := self.installRun(t, schedule, run)
	kept := slices.DeleteFunc(self.host.kept(), func(each *tmplChecksRun) bool { return each.Target.Scope.RunId != runId })
	if len(kept) != 1 {
		t.Fatalf("%s kept %d results", what, len(kept))
	}
	return &kept[0].Review
}

// What golangci-lint printed in each reading of a repository's scheduled runs, as findings by linter.
func (self *tmplChecksWorld) installLints(t testing.TB, repository string) []map[string]int {
	t.Helper()
	readings := []map[string]int{}
	for _, command := range self.host.ran(repository, "run") {
		if command.Check.Tool != "golangci-lint" {
			continue
		}
		report := struct{ Issues []struct{ FromLinter string } }{}
		if err := json.Unmarshal([]byte(command.Output), &report); err != nil {
			t.Fatalf("golangci-lint printed %q: %v", command.Output, err)
		}
		found := map[string]int{}
		for _, issue := range report.Issues {
			found[issue.FromLinter]++
		}
		readings = append(readings, found)
	}
	return readings
}

// The tests of the finished work that fail on the code the run started from: the repository's own Go suite, run on the
// base with the work's test files.
func tmplInstallWitness(ctx context.Context, run *tmplChecksChecker, base, candidate map[string]string) (map[string]bool, error) {
	tree := maps.Clone(base)
	for name, text := range candidate {
		if strings.HasSuffix(name, "_test.go") {
			tree[name] = text
		}
	}
	failed := map[string]bool{}
	for key := range run.tools {
		tool, version, _ := strings.Cut(key, "@")
		if tool != "Go" {
			continue
		}
		output, _, err := run.run(ctx, tree, sidecar.ProgramTemplateCheck{Tool: tool, Version: version, Command: []string{"go", "test", "-json", "-shuffle=on", "-count=1", "./..."}}, run.host.pins[key], nil)
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(output)) {
			var event struct{ Action, Package, Test string }
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				return nil, fmt.Errorf("go test printed %q: %w", line, err)
			}
			if event.Action == "fail" {
				failed[event.Package+"/"+event.Test] = true
			}
		}
	}
	return failed, nil
}
