//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The first part of a template run's fix (DESIGN-COMPUTE §41.8, §41.29) on the product's own provider and Dana's git
// host: what the checks' own tools fix by themselves, in build1's container, before its agent is asked for the rest.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The checks' stand-in tools, whose golangci-lint also fixes: with --fix it rewrites every line that gocritic finds,
// leaves a cache and a changed setting beside them, and reports what is left as ever.
func tmplFixingArtifact(tool, version string) []byte {
	artifact := tmplChecksArtifact(tool, version)
	if tool != "golangci-lint" {
		return artifact
	}
	header, body, _ := strings.Cut(string(artifact), "\n")
	return fmt.Appendf(nil, `%s
import glob as _glob, sys as _sys
if "--fix" in _sys.argv:
    for _name in _glob.glob("**/*.go", recursive=True):
        with open(_name, encoding="utf-8") as _file:
            _text = _file.read()
        with open(_name, "w", encoding="utf-8") as _file:
            _file.write(_text.replace(" == true", ""))
    for _name in (".golangci.yml", "lint-cache.go"):
        with open(_name, "a", encoding="utf-8") as _file:
            _file.write("# written by --fix\n")
%s`, header, body)
}

// TMPL-8's first step where a tool can fix some of it. On Monday golangci-lint fixes two of three findings by itself,
// and build1's agent starts from that with the third alone. A week later the one new finding is fixed with no agent at
// all: the reviewer reads the tool's work, and Dana's tap opens it.
func TestE2eUserTmpl8ToolFixes(t *testing.T) {
	const repository = tmplInstallApi
	qualification := qualifyUserReview(t, "TMPL-8 tool fixes", 2)
	closing := closeTmpl(t, "TMPL-8", nil)
	files := tmplInstallGo(1)
	maps.Copy(files, map[string]string{".golangci.yml": tmplChecksGolangci, "gates.go": tmplChecksCritic(1, 2)})
	withTmplHostedClose(t, closing, "dana-tool-fixes", map[string]map[string]string{"api": files}, tmplFixingArtifact, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		installed := world.installs(ctx, t, world.preview(t, "guardrails", repository))
		if installed.Findings != 3 {
			t.Fatalf("the first run recorded %d findings", installed.Findings)
		}
		world.merge(ctx, t, repository, world.installPull(t, repository, installed).Number, tmplChecksDana)
		settings := world.files(ctx, t, repository)[".golangci.yml"]

		// what the pull request of one Monday's run came to, once Dana said yes
		delivers := func(run int, fixes string, attempts, fixed int) map[string]string {
			t.Helper()
			if outcome, words := world.installEnd(ctx, t, installed.Schedule, run); outcome != sidecar.ProgramScheduleCompleted {
				t.Fatalf("run %d ended %s: %s", run, outcome, words)
			}
			result := world.result(ctx, t, installed, run)
			delivery := requireTmplDelivery(t, fixes, result, sidecar.ProgramTemplateDeliveryReady, "")
			world.delivers(repository, "Guardrails: "+fixes)
			if result.State != sidecar.ProgramTemplateRunPassed || result.Attempts != attempts || result.Fixed != fixed || result.Left != 0 {
				t.Fatalf("run %d came to %s in %d attempts, with %d fixed and %d left", run, result.State, result.Attempts, result.Fixed, result.Left)
			}
			delivered, err := world.git.Files(ctx, repository, delivery.Head)
			if err != nil {
				t.Fatal(err)
			}
			if _, cached := delivered["lint-cache.go"]; cached || delivered[".golangci.yml"] != settings {
				t.Fatalf("run %d delivered what the tool wrote beside its fix: %q", run, delivered[".golangci.yml"])
			}
			world.merge(ctx, t, repository, tmplDeliveryNumber(t, delivery), tmplChecksDana)
			return delivered
		}

		before := len(world.model.Calls())
		// a chaos run's model breaks off as the agent's last words are out: the tool's work is not lost with them
		turns := slices.Concat(tmplAgentAttempt(t, tmplAgentFirst, "repair", "grep '== true' gates.go || echo 'gates.go is fixed already'; sed -i '"+tmplAgentRepair+"' api/user.go", "The error of os.Remove is handled."),
			tmplAgentReviewed())
		script, _, broke := qualification.disturbModel(t, world.model, turns, 1)
		if err := world.model.Script(script...); err != nil {
			t.Fatal(err)
		}
		world.evalsMonday(ctx, t)
		shown := world.parked(ctx, t, "Open pull request: Guardrails, 3 fixes in "+repository)
		broke()
		calls := tmplWholeCalls(world.model.Calls()[before:])
		if len(calls) != len(turns) || world.model.Remaining() != 0 {
			t.Fatalf("the run made %d calls and left %d turns", len(calls), world.model.Remaining())
		}
		first := tmplAgentTold(calls[0])
		for _, words := range []string{"What these tools fix by themselves is fixed there already, so a line may have moved: golangci-lint.", "Error return value of `os.Remove` is not checked"} {
			if !strings.Contains(first, words) {
				t.Errorf("the first call lacks %q:\n%s", words, first)
			}
		}
		if strings.Contains(first, "boolExprSimplify") {
			t.Errorf("the agent is asked for what the tool fixed:\n%s", first)
		}
		if told := tmplAgentTold(calls[1]); !strings.Contains(told, "gates.go is fixed already") {
			t.Errorf("the agent's checkout lacks the tool's fix:\n%s", told)
		}
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		if delivered := delivers(2, "3 fixes", 1, 3); strings.Contains(delivered["gates.go"], "== true") || !strings.Contains(delivered["api/user.go"], "\tif err := os.Remove(names[0]); err != nil {\n") {
			t.Fatalf("the pull request holds %q and %q", delivered["gates.go"], delivered["api/user.go"])
		}

		// the next Monday's one finding is the tool's alone: the reviewer is the only model asked
		world.commit(ctx, t, repository, "One more gate", map[string]string{"more.go": tmplChecksCritic(3, 1)})
		before = len(world.model.Calls())
		if err := world.model.Script(tmplAgentReviewed()...); err != nil {
			t.Fatal(err)
		}
		world.evalsMonday(ctx, t)
		shown = world.parked(ctx, t, "Open pull request: Guardrails, 1 fix in "+repository)
		if asked := len(world.model.Calls()) - before; asked != 1 || world.model.Remaining() != 0 {
			t.Fatalf("the tool's own work took %d calls, with %d turns left", asked, world.model.Remaining())
		}
		// or the host doesn't say how CI stands as build1 waits for it, which then asks again
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(repository))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		if delivered := delivers(3, "1 fix", 0, 1); strings.Contains(delivered["more.go"], "== true") {
			t.Fatalf("the pull request holds %q", delivered["more.go"])
		}
		unread()
		world.unshown("the source", "a finding", "the agent's words")
		world.closes(ctx, t, before+1, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner)),
			map[string]string{"the source": tmplInstallCanary, "the repository": repository, "a finding": "is not checked", "the agent's words": "The error of os.Remove is handled."})
		qualification.finish(t)
	})
}
