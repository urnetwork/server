//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-1 and TMPL-2 whole, on the product's own provider: the gallery and the preview of a repository on Dana's git
// host, one approval, and the first run that build1 does by itself.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-1. The gallery's six templates, and the preview of Guardrails for acme/api that her app, her phone and her
// terminal read through her own connection to the git host. Reading it writes nothing anywhere and calls no model.
func TestE2eUserTmpl1(t *testing.T) {
	variant := newUserVariantRun(t, "TMPL-1", userVariantHosted)
	closing := closeTmpl(t, "TMPL-1", nil)
	withTmplHostedClose(t, closing, "dana-hosted-preview", tmplInstallPreviews(), nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		for surface, programs := range map[string]*sdk.SidecarPrograms{"the desktop app": world.laptop.app.Programs(), "the phone": world.phone.app.Programs()} {
			raw, err := programs.Templates()
			if err != nil {
				t.Fatal(err)
			}
			checkTmplInstallGallery(t, surface, raw, "")
		}
		checkTmplInstallGallery(t, "ur program templates --json", world.laptop.run(t, ctx, "program", "templates", "--json"), "")
		readTmplInstallPlans(ctx, t, variant, world.tmplChecksWorld)
		if preview := world.preview(t, "guardrails", tmplInstallApi); preview.Tests != nil || preview.Line != nil {
			t.Fatalf("a template nobody measured shows %+v and offers %+v", preview.Tests, preview.Line)
		}
		if fetched := world.own.web.Requests(); len(fetched) != 0 {
			t.Fatalf("a preview fetched a tool: %+v", fetched)
		}
		closing.Effects().Refused(tmplDelivery, tmplInstallApi+": Install Guardrails "+tmplVersion)
		closing.settings.Privacy.UnshownKindReasons["the source"] = tmplHostedUnshown
		world.closes(ctx, t, 0, nil, map[string]string{"the source": tmplInstallCanary, "the repository": tmplInstallApi})
	})
	variant.Complete()
}

// TMPL-2. Dana's one approval has build1 fetch the pinned tools, record 214 findings in 31 files, push one branch and
// open one draft, with no further tap. It is marked ready once the repository's own CI passed. In a second repository
// a check leaves a file the preview didn't list: that pull request waits on her phone with the difference. In a third
// that file holds a key, further down than her phone shows: nothing is asked and nothing leaves build1. Her terminal
// installs too, and refuses an agent.
func TestE2eUserTmpl2(t *testing.T) {
	const jobs, keys, edge = "acme/jobs", "acme/keys", "acme/edge"
	qualification := qualifyUserReview(t, "TMPL-2", 3)
	closing := closeTmpl(t, "TMPL-2", nil)
	generated := tmplInstallGo(0)
	generated[tmplHostedMarker] = "a generator reads this\n"
	leaking, key := tmplInstallGo(0), "ghp_"+strings.Join([]string{"Rb5Kx8Tn2Wq7", "Hv4Jc9Lz3Fp6", "Ys1Gm8Ud5Ea2"}, "")
	leaking[tmplHostedMarker] = "a generator reads this\n" + strings.Repeat("// one more generated line\n", 400) + "// " + key + "\n"
	repositories := map[string]map[string]string{"api": tmplInstallOld(), "jobs": generated, "keys": leaking, "edge": tmplInstallGo(0)}
	withTmplHostedClose(t, closing, "dana-hosted-install", repositories, tmplHostedArtifact, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		programs, before := world.laptop.app.Programs(), world.installCounts(ctx, t)
		preview := world.preview(t, "guardrails", tmplInstallApi)
		request, card := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}, preview)
		approved := checkTmplInstallCard(t, card, preview)
		waiting := world.installCounts(ctx, t)
		if waiting.programs != before.programs+1 || waiting.requests != before.requests+1 || waiting.calls != before.calls || waiting.writes != before.writes || len(world.own.web.Requests()) != 0 {
			t.Fatalf("before Dana's yes there are %+v, from %+v", waiting, before)
		}
		base := world.files(ctx, t, tmplInstallApi)
		// a chaos run loses the host's answer to the draft: build1 looks there again and opens no second one
		drafted := qualification.disturbGit(t, world.git, tmplLostGit("pulls.create", tmplInstallApi))
		world.allow(ctx, t, card)
		installed := world.installed(ctx, t, request, "guardrails", tmplInstallApi, "ur/guardrails/install", 1)
		drafted()
		pull := world.installPull(t, tmplInstallApi, installed)
		if installed.Findings != 214 || installed.Parked || pull.Draft || pull.Title != "Install Guardrails "+tmplVersion {
			t.Fatalf("the first run came to %+v and the pull request %q, a draft %t", installed, pull.Title, pull.Draft)
		}
		if pushes := world.git.Pushes(); len(pushes) != 1 || pushes[0].Ref != "refs/heads/ur/guardrails/install" || pushes[0].Refused != "" || pushes[0].Repository != tmplInstallApi {
			t.Fatalf("the first run made %d pushes", len(pushes))
		}
		if drafts := world.git.Calls("pulls.create"); len(drafts) != 1 {
			t.Fatalf("the first run asked for %d drafts", len(drafts))
		}
		if asked := world.pending(t); len(asked) != 0 || len(world.model.Calls()) != before.calls {
			t.Fatalf("the first run asked Dana %q and called a model %d times", asked, len(world.model.Calls())-before.calls)
		}
		if job := world.pullJobs(ctx, t, pull)["ur-guardrails"]; job == nil || job.Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the install's own job ended %+v", job)
		}
		checkTmplInstallBody(t, world.tmplChecksWorld, pull, preview)
		world.merge(ctx, t, tmplInstallApi, pull.Number, tmplChecksDana)
		// no check here adds a package, so the lockfile stays as it was
		checkTmplInstallTree(t, preview, base, world.files(ctx, t, tmplInstallApi), slices.DeleteFunc(approved, func(name string) bool { return name == "go.sum" }))
		checkTmplInstallRecord(ctx, t, world.tmplChecksWorld, installed, preview)

		// the second repository's run leaves a file nobody was shown
		pushes := len(world.git.Pushes())
		preview = world.preview(t, "guardrails", jobs)
		request = world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: jobs}, preview)
		shown := world.parked(ctx, t, "Open pull request: Install Guardrails "+tmplVersion+" in "+jobs+". It also changes api/generated.go, which the preview didn't list")
		requireTmplInstallSays(t, "the parked install on the phone", shown.Text, "package api")
		if pulls := tmplChecksPulls(t, world.tmplChecksWorld, jobs); len(pulls) != 0 || len(world.git.Pushes()) != pushes {
			t.Fatalf("a run with a change nobody was shown reached %s: %v and %d pushes", jobs, pulls, len(world.git.Pushes())-pushes)
		}
		// or its answer to the draft that Dana's own yes opened, which is spent once and sent once: build1 finds it there
		lost, drafts := qualification.faults, len(world.git.Calls("pulls.create"))
		drafted = qualification.disturbGit(t, world.git, tmplLostGit("pulls.create", jobs))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		parked := world.installed(ctx, t, request, "guardrails", jobs, "ur/guardrails/install", 1)
		drafted()
		pull = world.installPull(t, jobs, parked)
		if files, err := world.git.Files(ctx, jobs, pull.HeadCommit); err != nil || !parked.Parked || parked.Draft || files["api/generated.go"] != "package api\n" {
			t.Fatalf("Dana's yes brought %+v and api/generated.go %q: %v", parked, files["api/generated.go"], err)
		}
		if raw, err := programs.Install(request); err != nil || len(world.git.Pushes()) != pushes+1 || len(world.git.Calls("pulls.create")) != drafts+1 {
			t.Fatalf("asking again pushed %d branches and sent %d drafts: %s %v", len(world.git.Pushes())-pushes, len(world.git.Calls("pulls.create"))-drafts, raw, err)
		}
		// where the answer was lost her vault first says that nobody knew what her yes came to, then that it was used
		// (DESIGN §16.6, step 6 and AU3)
		used, states := progApproval(tmplChecksRunner), []uint32{tmplUseDone}
		if lost != qualification.faults {
			used, states = append(used, used[len(used)-1]), []uint32{tmplUseUnknown, tmplUseDone}
		}
		if uses := tmplUses(ctx, t, world.answers, world.vault, shown.ApprovalId.String()); !slices.Equal(uses, states) {
			t.Fatalf("the uses of Dana's one yes ended %v, want %v", uses, states)
		}

		// the third repository's run leaves such a file with a key in it, past what a card shows
		world.reports.forget()
		pushes = len(world.git.Pushes())
		request = world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: keys}, world.preview(t, "guardrails", keys))
		world.awaitOutcome(ctx, t, world.asked[[2]string{keys, "guardrails"}].Program, sidecar.ProgramScheduleStopped)
		if answer, err := programs.Install(request); err == nil || !strings.Contains(err.Error(), "api/generated.go holds a secret. Nothing was pushed.") || strings.Contains(err.Error(), key) {
			t.Fatalf("an install that would push a key answered %s: %v", answer, err)
		}
		if asked, pulls := world.pending(t), tmplChecksPulls(t, world.tmplChecksWorld, keys); len(asked) != 0 || len(pulls) != 0 || len(world.git.Pushes()) != pushes {
			t.Fatalf("a run that left a key asked Dana %q, opened %v and pushed %d times", asked, pulls, len(world.git.Pushes())-pushes)
		}
		world.reports.awaitStopped(ctx, t, "holds a secret")
		world.reports.forget()
		closing.Effects().Refused(tmplDelivery, keys+": Install Guardrails "+tmplVersion)

		// the same install at the terminal, once she says yes there and on her phone
		command := []string{"program", "new", "--template=guardrails", "--repo=" + edge}
		// or evs's answer to what the terminal files, which her phone then asks her once
		filed := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		output := world.laptop.confirm(t, ctx, "Only its own pull requests under ur/guardrails/, never the default branch.", "y", command...)
		_, id, _ := strings.Cut(output, "Waiting for approval ")
		approvalId, err := sidecar.ParseId(strings.TrimSpace(id))
		if err != nil {
			t.Fatalf("ur program new filed nothing: %s", output)
		}
		shown = world.card(ctx, t, approvalId, edge, "Guardrails")
		filed()
		if waiting := world.pending(t); len(waiting) != 1 {
			t.Fatalf("one install at the terminal asks Dana %q", waiting)
		}
		world.allow(ctx, t, shown)
		requireTmplInstallSays(t, "ur program new", world.installedAtTerminal(ctx, t, "File this template, its schedule and first run for approval?", command...), "branch ur/guardrails/install\n", "Pull request #1\n",
			"Guardrails: installed in pull request #1, 0 findings recorded\n")
		closing.Effects().Did(tmplDelivery, edge+": Install Guardrails "+tmplVersion)
		refuseTmplInstallAgent(ctx, t, world.tmplChecksWorld, edge)
		closing.settings.Privacy.UnshownKindReasons["the source"], closing.settings.Privacy.UnshownKindReasons["a finding"] = tmplHostedUnshown, tmplHostedUnshown
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, tmplApproved, used, tmplApproved, tmplApproved),
			map[string]string{"the source": tmplInstallCanary, "the repository": tmplInstallApi, "a finding": "is not checked"})
		qualification.finish(t)
	})
}
