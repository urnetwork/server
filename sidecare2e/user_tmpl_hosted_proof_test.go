//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-12's and TMPL-13's fixes on the product's own provider (DESIGN-COMPUTE §41.29): build1 runs the pinned tools in
// its container, the run's own agent writes the tests there, and what proves them is what those tools report to the
// Harness. testdata/tmpl/ci.py stands in for the tools, which this image lacks, and writes their reports' real forms.
package sidecare2e

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The tools' host serves the scripted suites and mutation tool, and the checks' own stand-in for any other.
func tmplHostedProver(tool, version string) []byte {
	if words := tmplWeeklyPrograms[tool]; words != nil {
		// the enclave calls uv by its own name
		return tmplWeeklyArtifact(tool+"@"+version, words[:1])
	}
	return tmplChecksArtifact(tool, version)
}

// A shell command that writes a file of the checkout.
func tmplHostedWrites(name, text string) string {
	return "cat > " + name + " <<'WRITTEN'\n" + text + "WRITTEN\n"
}

// Runs the repository's Monday over the agent's two attempts, the first of which the run refuses with the words refused,
// and answers what the second one delivered after Dana's tap. yes runs while her phone holds the question, and over once build1 has her answer.
func (self *tmplHostedWorld) proves(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, repository, line string, commands [2]string, refused string, yes func() (over func())) (*sidecar.ProgramTemplateRunResult, *sidecar.ProgramTemplateRunDelivery) {
	t.Helper()
	asked := len(self.model.Calls())
	turns := tmplAgentAttempt(t, tmplAgentFirst, "first", commands[0], "The first try is in.")
	turns = append(turns, tmplAgentAttempt(t, tmplAgentAgain, "second", commands[1], "The second try is in.")...)
	turns = append(turns, tmplAgentReviewed()...)
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	self.evalsMonday(ctx, t)
	shown := self.parked(ctx, t, line)
	calls := self.model.Calls()[asked:]
	if len(calls) != len(turns) || self.model.Remaining() != 0 {
		t.Fatalf("the run made %d calls and left %d turns", len(calls), self.model.Remaining())
	}
	if told := tmplAgentTold(calls[2]); !strings.Contains(told, refused) {
		t.Fatalf("the second attempt was not told %q:\n%s", refused, told)
	}
	answered := yes()
	self.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
	answered()
	if outcome, words := self.installEnd(ctx, t, installed.Schedule, 2); outcome != sidecar.ProgramScheduleCompleted {
		t.Fatalf("Monday's run ended %s: %s", outcome, words)
	}
	run := self.result(ctx, t, installed, 2)
	if run.State != sidecar.ProgramTemplateRunPassed || run.Attempts != 2 {
		t.Fatalf("Monday came to %+v", run)
	}
	return run, requireTmplDelivery(t, "Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
}

// TMPL-12 on the product's own provider. The agent's first try has a test that passes and sees no mutant, which the run
// finds out by itself. Its second kills both survivors, and the pull request says of each test what the run saw.
func TestE2eUserTmpl12Own(t *testing.T) {
	const repository, added, record = "acme/api", "api/edge_test.go", ".ur/mutation/score.json"
	const head = "package api\n\nimport \"testing\"\n"
	limits := strings.Join(strings.SplitAfter(tmpl12Limits(), "}\n")[:2], "")
	files := map[string]string{
		"go.mod": "module api.example\n\ngo 1.27\n", "api/limit.go": "package api\n\nfunc Limit00(n int) bool {\n\treturn n > 0\n}\n",
		"api/limit_test.go": head + "\nfunc TestLimit(t *testing.T) {\n\tif !Limit00(9) {\n\t\tt.Fatal(\"9 is over the limit\")\n\t}\n}\n",
	}
	qualification := qualifyUserReview(t, "TMPL-12 own", 2)
	closing := closeTmpl(t, "TMPL-12", nil)
	withTmplHostedClose(t, closing, "dana-own-mutants", map[string]map[string]string{"api": files}, tmplHostedProver, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		weekly := newTmplWeeklyWorld(t, world.tmplChecksWorld)
		installed := world.installs(ctx, t, world.preview(t, "mutation", repository))
		weekly.merged(ctx, t, repository, "Limit more", map[string]string{"api/limit.go": limits})

		blind := "\nfunc TestLimit01Edge(t *testing.T) {\n\tif Limit01(0) {\n\t\tt.Fatal(\"0 is over the limit\")\n\t}\n}\n"
		edges := head + tmpl12Test(0, "") + tmpl12Test(1, "")
		// evs refuses the reads that prove the run's approval at first, and the agent's two attempts stand
		proved := qualification.disturb(t, world.World, tmplRefusedProof(world.room.Sidecar()))
		run, fixes := world.proves(ctx, t, installed, repository, "Open pull request: Mutation testing, 2 fixes in "+repository,
			[2]string{tmplHostedWrites(added, head+tmpl12Test(0, "")+blind), tmplHostedWrites(added, edges)}, "new test api.example/api/TestLimit01Edge has no mutant it fails on",
			func() func() {
				proved()
				return qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
			})
		if run.Fixed != 2 || run.Left != 0 || run.Score == nil || run.Score.Killed != 2 || run.Score.Covered != 2 {
			t.Fatalf("Monday came to %+v with the score %+v", run, run.Score)
		}
		changed := world.delivered(ctx, t, repository, fixes)
		world.delivers(repository, "Mutation testing: 2 fixes")
		if changed[record] == "" || changed[added] != edges || len(changed) != 2 {
			t.Fatalf("the fixes change %q", changed)
		}
		for i, name := range []string{"TestLimit00Edge", "TestLimit01Edge"} {
			requireTmplInstallSays(t, "the tests' pull request", world.body(t, repository, fixes), name+": passes 5 runs on the unchanged code and fails on CONDITIONALS_BOUNDARY at "+tmpl12Place(i))
		}
		world.closes(ctx, t, 5, slices.Concat(tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"source": "func Limit01(n int) bool", "test": "TestLimit01Edge", "words": "The second try is in."})
		qualification.finish(t)
	})
}

// TMPL-13 on the product's own provider. The agent's first property throws away half of its inputs, which the run reads
// in Hypothesis's own statistics. Its second keeps the input that failed, and holds on the mended encoder alone.
func TestE2eUserTmpl13Own(t *testing.T) {
	const repository = "acme/pipeline"
	const old = "\n\ndef test_two():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"
	files := map[string]string{"pyproject.toml": "[project]\nname = \"pipeline\"\nversion = \"1\"\n", "uv.lock": "version = 1\n", "pipeline/encode.py": tmpl13Encode,
		tmpl13File: "from pipeline.encode import decode, encode\n" + old}
	qualification := qualifyUserReview(t, "TMPL-13 own", 2)
	closing := closeTmpl(t, "TMPL-13", nil)
	withTmplHostedClose(t, closing, "dana-own-properties", map[string]map[string]string{"pipeline": files}, tmplHostedProver, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		newTmplWeeklyWorld(t, world.tmplChecksWorld)
		installed := world.installs(ctx, t, world.preview(t, "properties", repository))

		fixed := tmpl13Property("@example([\"a,b\"])\n", "words") + old
		// evs has the run's claim, and build1 never heard so: its agent works once
		claimed := qualification.disturb(t, world.World, tmplLostPush(world.room.Sidecar(), 1))
		run, fix := world.proves(ctx, t, installed, repository, "Open pull request: Property tests and fuzzing, 1 fix in "+repository, [2]string{
			tmplHostedWrites(tmpl13File, tmpl13Property("", "words and \",\" not in \"\".join(words)")+old),
			tmplHostedWrites(tmpl13File, fixed) + tmplHostedWrites("pipeline/encode.py", tmpl13Fixed),
		}, "invalid property or missing regression: tests.test_encode/test_round_trip: it discarded 50 of 100 inputs, and fewer than one in ten may be", func() func() {
			claimed()
			return qualification.disturb(t, world.World, tmplRefusedPush(world.phone.core, 1))
		})
		world.delivers(repository, "Property tests and fuzzing: 1 fix")
		if changed := world.delivered(ctx, t, repository, fix); !maps.Equal(changed, map[string]string{"pipeline/encode.py": tmpl13Fixed, tmpl13File: fixed}) {
			t.Fatalf("the property's pull request changes %q in %+v", changed, run)
		}
		requireTmplInstallSays(t, "the property's pull request", world.body(t, repository, fix), "test_round_trip", "- `pipeline/encode.py`")
		world.closes(ctx, t, 5, slices.Concat(tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"source": "from pipeline.encode import", "property": "test_round_trip", "words": "The second try is in."})
		qualification.finish(t)
	})
}
