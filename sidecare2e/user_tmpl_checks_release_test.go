//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-7 and TMPL-9 across releases: a version that names a tool whose terms the project can't take is in no release,
// and an update that changes a check starts its marks again (DESIGN-COMPUTE.md §41.13, §41.21).
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// TMPL-7, its Also. A release whose Guardrails names jqwik or qlty reads without Guardrails, which nobody can install
// then, not even by a preview read before. Its other templates stay, and the true release's installs once.
func TestE2eUserTmpl7Refused(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-7 refused", 1)
	closing := closeTmpl(t, "TMPL-7", nil)
	runTmplChecksClosed(t, closing, "dana-terms", map[string]map[string]string{"web": tmplChecksWeb()}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		gallery := func() []string {
			raw, err := world.laptop.app.Programs().Templates()
			ids := []string{}
			for _, row := range *userReviewJson[[]sidecar.ProgramTemplateRow](t, raw, err) {
				ids = append(ids, row.Id)
			}
			return ids
		}
		whole := gallery()
		if !slices.Contains(whole, "guardrails") {
			t.Fatalf("the release has %v", whole)
		}
		request := tmplChecksRequest(t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/web"})
		// what she looked at before each of these releases came
		seen := tmplChecksRequest(t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/web", PreviewSha256: world.preview(t, "guardrails", "acme/web").PreviewSha256})
		before := world.installCounts(ctx, t)
		for _, edit := range []func(check map[string]any){
			func(check map[string]any) { check["tool"] = "jqwik" },
			func(check map[string]any) { check["command"] = append(check["command"].([]any), "qlty@1.0") },
			func(check map[string]any) { check["licence"] = "" },
		} {
			release := newTemplateRelease(t, func(archives map[string]*templateArchive) {
				template := archives["guardrails"].template()
				template["version"] = tmplNextVersion
				edit(template["checks"].([]any)[0].(map[string]any))
			})
			func() {
				defer sidecar.SetProgramTemplateReleaseForTest(release, nil)()
				if left := gallery(); !slices.Equal(left, slices.DeleteFunc(slices.Clone(whole), func(id string) bool { return id == "guardrails" })) {
					t.Fatalf("a release whose Guardrails has a refused tool shows %v", left)
				}
				if raw, err := world.laptop.app.Programs().Preview(request); err == nil {
					t.Fatalf("a refused Guardrails has a preview: %s", raw)
				}
				if raw, err := world.laptop.app.Programs().Install(seen); err == nil {
					t.Fatalf("a refused Guardrails installs by an earlier preview: %s", raw)
				}
				if after := world.installCounts(ctx, t); after.programs != before.programs || after.requests != before.requests || after.writes != before.writes {
					t.Fatalf("a refused Guardrails changed %+v to %+v", before, after)
				}
			}()
		}
		raw, err := world.laptop.app.Programs().Preview(request)
		if err != nil {
			t.Fatalf("the true release's Guardrails: %s %v", raw, err)
		}
		world.shows(tmplLaptop, "the app's preview", raw, "acme/web")
		preview := world.preview(t, "guardrails", "acme/web")
		if !preview.CanInstall || preview.Runner != tmplChecksRunner || len(preview.Unsupported) != 0 {
			t.Fatalf("the true release's preview: runner %q, unsupported %v, can install %t", preview.Runner, preview.Unsupported, preview.CanInstall)
		}
		// a chaos run loses evs's answer to what she files then, which asks her once and installs once
		filed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		asked, card := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/web"}, preview)
		filed()
		if waiting := world.installCounts(ctx, t); waiting.programs != before.programs+1 || waiting.requests != before.requests+1 || waiting.writes != before.writes {
			t.Fatalf("one install that waits for her yes changed %+v to %+v", before, waiting)
		}
		world.allow(ctx, t, card)
		world.finish(ctx, t, asked, preview)
		// her yes answered the one request, nothing asks her again, and the install pushed once
		if after := world.installCounts(ctx, t); after.programs != before.programs+1 || after.requests != before.requests || len(world.git.Pushes()) != 1 {
			t.Fatalf("one approved install changed %+v to %+v, with %d pushes", before, after, len(world.git.Pushes()))
		}
		world.unshown("finding")
		world.closes(ctx, t, 0, tmplApproved, map[string]string{"source": tmplChecksCanary, "repository": "acme/web", "finding": "noExplicitAny"})
		qualification.finish(t)
	})
}

// TMPL-9, its Also. An update that changes golangci-lint clears the mark on its finding and keeps the one on
// staticcheck's, which it leaves alone.
func TestE2eUserTmpl9Update(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-9 update", 1)
	closing := closeTmpl(t, "TMPL-9", nil)
	files := map[string]string{"go.mod": "module acme.example/api\n\ngo 1.27\n", "gates.go": tmplChecksCritic(1, 2), ".golangci.yml": tmplChecksGolangci,
		"wait.go":     "package api\n\nimport \"time\"\n\nfunc wait() {\n\ttime.Sleep(10)\n}\n",
		"api_test.go": "package api\n\nimport \"testing\"\n\nfunc TestGates(t *testing.T) {}\n"}
	runTmplChecksClosed(t, closing, "dana-moved", map[string]map[string]string{"api": files}, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		const repository = "acme/api"
		result, _ := world.install(ctx, t, "guardrails", repository)
		world.host.fix = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
			tree["gates.go"] = strings.ReplaceAll(tree["gates.go"], " == true", "")
			tree["wait.go"] = strings.ReplaceAll(tree["wait.go"], "time.Sleep(10)", "time.Sleep(10 * time.Second)")
			return tree, nil
		}
		world.runDue(ctx, t, tmplChecksTrigger, 1)
		world.awaitOutcome(ctx, t, result.Program, sidecar.ProgramScheduleCompleted)
		marks := func() map[string]int {
			counts := map[string]int{}
			for _, row := range world.checks(t, result.Program).Rows {
				if 0 < row.Health.NotUseful {
					counts[row.Tool] = row.Health.NotUseful
				}
			}
			return counts
		}
		for _, tool := range []string{"gocritic", "staticcheck"} {
			view := world.checks(t, result.Program)
			row := tmplChecksRow(view, tool)
			if row == nil || len(row.Findings) == 0 {
				t.Fatalf("Monday's run has no finding of %s: %+v", tool, view.Rows)
			}
			if err := world.laptop.app.Programs().TemplateFinding(tmplChecksRequest(t, &sidecar.ProgramTemplateCheckRequest{ProgramId: result.Program, EntryId: view.EntryId, Rule: row.Health.Rule, FindingId: &row.Findings[0].Id})); err != nil {
				t.Fatal(err)
			}
			if err := flushCaseRecord(ctx, world.writer); err != nil {
				t.Fatal(err)
			}
		}
		if counts := marks(); len(counts) != 2 || counts["gocritic"] != 1 || counts["staticcheck"] != 1 {
			t.Fatalf("Dana's marks: %v", counts)
		}

		release := newTemplateRelease(t, func(archives map[string]*templateArchive) {
			template := archives["guardrails"].template()
			template["version"] = tmplNextVersion
			for _, row := range template["checks"].([]any) {
				if check := row.(map[string]any); check["tool"] == "golangci-lint" {
					check["command"] = append(check["command"].([]any), "--concurrency=2")
				}
			}
		})
		defer sidecar.SetProgramTemplateReleaseForTest(release, nil)()
		// a chaos run loses evs's answer to the update that her laptop files, which moves the one program once
		filed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		moved := world.update(ctx, t, "guardrails", repository)
		filed()
		if moved.Program != result.Program {
			t.Fatalf("the update made another program: %+v", moved)
		}
		if counts := marks(); len(counts) != 1 || counts["staticcheck"] != 1 {
			t.Fatalf("the marks after golangci-lint changed: %v", counts)
		}
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 2), map[string]string{"source": "sleeping for 10 nanoseconds", "repository": repository, "finding": "boolExprSimplify", "mark": "not_useful"})
		qualification.finish(t)
	})
}
