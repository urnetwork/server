//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-11 whole: what the CI gate asks of a person's own pull request, and the quarantine its weekly run proposes
// (user_tmpl_delivery_world_test.go, user_tmpl_weekly_world_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The pipeline's own job, held by no path filter.
const tmplDeliveryPipeline = `name: ci
on: [pull_request]
jobs:
  unit-tests:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: uv run --locked pytest
`

// Runs body where Dana's connection carries what the pinned tools' weekly runs come to, in a world that joins closing.
func withTmplWeeklyDeliveryWorld(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplDeliveryWorld, *tmplWeeklyWorld)) {
	t.Helper()
	withTmplDeliveryClose(t, closing, name, repositories, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		body(ctx, t, world, newTmplWeeklyWorld(t, world.tmplChecksWorld))
	})
}

// Sets the day of the CI's machines to the schedule's.
func (self *tmplDeliveryWorld) dateRunners(t testing.TB) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nexec /bin/date -d @%d \"$@\"\n", self.calendar.Now().Unix())
	if err := os.WriteFile(filepath.Join(self.host.ci, "date"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Requires a pull request's jobs to have ended so, and the gate's notes on its suite to be exactly these, the note on
// the linters mise.lock doesn't pin left out.
func (self *tmplDeliveryWorld) requireGate(ctx context.Context, t testing.TB, pull *computetest.FakeGitPull, want map[string]string, notes ...string) {
	t.Helper()
	jobs := self.pullJobs(ctx, t, pull)
	got := slices.DeleteFunc(tmplChecksNotes(jobs["ur-checks"]), func(note string) bool { return strings.Contains(note, "mise.lock pins no") })
	for i, note := range got {
		got[i] = strings.Replace(note, " :0 ur-gate:", "", 1)
	}
	if !maps.Equal(tmplChecksConclusions(jobs), want) || !slices.Equal(got, notes) {
		t.Fatalf("%s: the jobs ended %v with %q, want %v with %q\n%s", pull.Title, tmplChecksConclusions(jobs), got, want, notes, jobs["ur-checks"].Log)
	}
}

// TMPL-11. A change that loses one of the pipeline's tests and skips another fails the gate Dana requires, whoever's it
// is, until she merges the reasons in a "Changes checks:" pull request. On Monday the engine's timer test fails and
// passes in one run and no attempt mends it, so the program proposes its quarantine, with Dana as its owner for 14 days.
// Once she merges that, the test still runs and holds nothing, and no test was deleted.
func TestE2eUserTmpl11(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-11", 2)
	closing := closeTmpl(t, "TMPL-11", nil)
	const (
		pipeline, engine = "acme/pipeline", "acme/engine"
		tests            = "tests/test_encode.py"
		approved         = ".ur/ci-gate/approved.json"
		quarantine       = ".ur/ci-gate/quarantine.json"
		proposal         = "Changes checks: CI gate and fast test loop, 1 proposal"
		head             = "from pipeline.encode import decode, encode\n"
		round            = "\n\ndef test_round_trip():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"
		empty            = "def test_empty():\n    assert decode(encode([\"\"])) == [\"\"]\n"
		old              = "\n\ndef test_old_form():\n    assert encode([\"a\"]) == \"a\"\n"
	)
	timer := tmpl11Timer("fires_on_time", " // fails its first 1 tries")
	passed := func(own string) map[string]string {
		return map[string]string{own: computetest.FakeGitCiSuccess, "ur-checks": computetest.FakeGitCiSuccess, "ur-gate": computetest.FakeGitCiSuccess}
	}
	refused := func(own string) map[string]string {
		return map[string]string{own: computetest.FakeGitCiSuccess, "ur-checks": computetest.FakeGitCiFailure, "ur-gate": computetest.FakeGitCiFailure}
	}
	withTmplWeeklyDeliveryWorld(t, closing, "dana-gate-whole", map[string]map[string]string{
		"pipeline": {".github/workflows/ci.yml": tmplDeliveryPipeline, "uv.lock": "version = 1\n", "pipeline/encode.py": "def encode(words):\n    return \"\\n\".join(words)\n\n\ndef decode(text):\n    return text.split(\"\\n\")\n",
			"pyproject.toml": "[project]\nname = \"pipeline\"\nversion = \"1\"\n", tests: head + round + "\n\n" + empty + old},
		"engine": {".github/workflows/ci.yml": strings.ReplaceAll(tmpl11Engine, "checkout@v4", "checkout@11bd71901bbe5b1630ceea73d27597364c9af683"), ".config/nextest.toml": "[profile.default]\nretries = 2\n",
			"Cargo.toml": "[package]\nname = \"engine\"\nversion = \"0.1.0\"\nedition = \"2024\"\n", "Cargo.lock": "version = 4\n", "src/lib.rs": "#[test]\nfn parses() {\n    assert_eq!(1 + 1, 2);\n}\n"},
	}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld, weekly *tmplWeeklyWorld) {
		// whether the engine's timer fires late on the CI's machines
		var late atomic.Bool
		environment := append(world.host.reach(), "PATH="+world.host.ci+":/usr/local/bin:/usr/bin:/bin")
		world.git.ScriptCi(engine, "", func(ctx context.Context, job *computetest.FakeGitCiJob) (*computetest.FakeGitCiResult, error) {
			env := slices.Clone(environment)
			if !late.Load() {
				env = append(env, "UR_TIMER=on time")
			}
			return computetest.FakeGitCiShell(&computetest.FakeGitCiShellArgs{Env: env})(ctx, job)
		})
		world.dateRunners(t)
		installed := map[string]*sidecar.ProgramTemplateResult{}
		for _, repository := range []string{pipeline, engine} {
			installed[repository], _ = world.install(ctx, t, "ci-gate", repository)
			if err := world.git.Protect(repository, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-gate"}, RequirePullRequest: true}); err != nil {
				t.Fatal(err)
			}
		}
		blocked := func(pull *computetest.FakeGitPull) {
			t.Helper()
			if _, err := world.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: pull.Repository, Number: pull.Number, Login: tmplChecksCleo}); err == nil {
				t.Fatalf("%s merged past the gate Dana requires", pull.Title)
			}
		}

		// one test lost and one skipped, each named
		lost := []string{"failure 1 test lost, 1 more skipped", "failure lost: tests.test_encode.test_old_form", "failure skipped: tests.test_encode.test_empty"}
		kept := head + "import pytest\n" + round + "\n\n@pytest.mark.skip(reason=\"decided elsewhere\")\n" + empty
		pull := world.propose(ctx, t, pipeline, "Drop the old form", map[string]string{tests: kept})
		world.requireGate(ctx, t, pull, refused("unit-tests"), lost...)
		blocked(pull)
		// no change approves itself
		rows := "[\n" + `  {"test": "tests.test_encode.test_old_form", "change": "lost", "reason": "no caller uses the old form"},` + "\n" + `  {"test": "tests.test_encode.test_empty", "change": "skipped", "reason": "an empty list is decided elsewhere"}` + "\n]\n"
		own := world.propose(ctx, t, pipeline, "Drop the old form and say so", map[string]string{tests: kept, approved: rows})
		world.requireGate(ctx, t, own, refused("unit-tests"), append([]string{`failure Only a pull request titled "Changes checks:" adds to the quarantine or the approved tests`}, lost...)...)
		blocked(own)
		// Dana merges the reasons on their own, and then the change goes in
		reasons := world.propose(ctx, t, pipeline, "Changes checks: two tests of the old form", map[string]string{approved: rows})
		world.requireGate(ctx, t, reasons, passed("unit-tests"))
		world.merge(ctx, t, pipeline, reasons.Number, tmplChecksDana)
		world.amend(ctx, t, pull, "Say why in the change", map[string]string{"docs/encode.md": "One word a line.\n"})
		world.requireGate(ctx, t, pull, passed("unit-tests"))
		world.merge(ctx, t, pipeline, pull.Number, tmplChecksCleo)

		// a test that waits on a timer went in on a good day, and on Monday nobody mends it
		added := world.propose(ctx, t, engine, "Fire on time", map[string]string{"src/timer.rs": timer})
		world.requireGate(ctx, t, added, passed("test"))
		world.merge(ctx, t, engine, added.Number, tmplChecksCleo)
		job := weekly.work(engine, &tmplWeeklyJob{measure: tmpl11Evidence(false), fix: func(_ int, tree map[string]string) {
			tree["src/timer.rs"] = tmpl11Timer("fires_on_time", " // fails run 4 of 5")
		}})
		weekly.work(pipeline, &tmplWeeklyJob{measure: tmpl11Evidence(false), fix: func(int, map[string]string) {}})
		// build1 claims the first run and hears no answer: it starts each program once
		claimed := qualification.disturb(t, world.World, tmplLostPush(world.room.Sidecar(), 1))
		world.monday(ctx, t, 2)
		claimed()
		world.dateRunners(t)
		shown := world.waiting(ctx, t, "Open pull request: "+proposal+" in "+engine)
		// evs has her yes, and her phone never heard so
		answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		answered()
		world.delivers(engine, proposal)
		run := world.result(ctx, t, installed[engine], 1)
		if len(job.told) != 3 || run.Delivery != nil || run.Fixed != 0 {
			t.Fatalf("three attempts at the timer test were told %q and came to %+v", job.told, run)
		}
		changes := run.Changes
		if changes == nil || changes.State != sidecar.ProgramTemplateDeliveryReady || len(changes.Findings) != 1 || changes.Findings[0].Change != sidecar.ProgramTemplateChangeQuarantine || changes.Findings[0].Place != "engine.fires_on_time" {
			t.Fatalf("Monday proposed %+v", changes)
		}
		proposed, err := world.git.Files(ctx, engine, changes.Branch)
		if err != nil {
			t.Fatal(err)
		}
		expires := world.calendar.Now().UTC().Add(14 * 24 * time.Hour).Format("2006-01-02")
		listed := []map[string]string{}
		if err := json.Unmarshal([]byte(proposed[quarantine]), &listed); err != nil || len(listed) != 1 ||
			!maps.Equal(listed[0], map[string]string{"test": "engine.fires_on_time", "owner": tmplChecksDana, "reason": "fails and passes in one run", "expires": expires}) {
			t.Fatalf("the quarantine is %q: %v", proposed[quarantine], err)
		}
		before := world.files(ctx, t, engine)
		delete(before, quarantine)
		delete(proposed, quarantine)
		if !maps.Equal(before, proposed) || proposed["src/timer.rs"] != timer {
			t.Fatalf("the proposal changes more than the quarantine: %q", proposed)
		}
		quarantined, err := world.git.Pull(engine, tmplDeliveryNumber(t, changes))
		if err != nil {
			t.Fatal(err)
		}
		if quarantined.Title != proposal {
			t.Fatalf("the proposal is titled %q", quarantined.Title)
		}
		requireTmplInstallSays(t, "the proposal", quarantined.Body, "engine.fires_on_time", "dana owns it until "+expires+", and it still runs")

		// a late timer holds Cleo's change until the quarantine is merged, after which the test still runs
		late.Store(true)
		pull = world.propose(ctx, t, engine, "Parse more", map[string]string{"src/more.rs": "#[test]\nfn parses_more() {\n    assert_eq!(2 + 1, 3);\n}\n"})
		world.requireGate(ctx, t, pull, refused("test"), "failure failed: engine.fires_on_time")
		blocked(pull)
		world.merge(ctx, t, engine, quarantined.Number, tmplChecksDana)
		world.amend(ctx, t, pull, "Say more", map[string]string{"docs/parse.md": "Numbers alone.\n"})
		world.requireGate(ctx, t, pull, passed("test"), "notice quarantined: engine.fires_on_time")
		world.merge(ctx, t, engine, pull.Number, tmplChecksCleo)
		if main := world.files(ctx, t, engine); main["src/timer.rs"] != timer {
			t.Fatalf("the timer test on main is %q", main["src/timer.rs"])
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"test": "fires_on_time", "repository": engine, "proposal": proposal, "owner's file": quarantine})
		qualification.finish(t)
	})
}
