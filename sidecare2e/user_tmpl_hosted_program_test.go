//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-7, TMPL-10, TMPL-17 and TMPL-18 on the product's own provider and Dana's git host. What needs changes no
// real check leaves, the bench's own runs or a share link stands in the part tests beside them.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-7. build1 fetches each tool itself and holds it to the release's checksum before any starts. A tampered Biome
// stops the first run and Dana reads why. No tool starts without its telemetry switch, and nothing but the tools' host
// and her git host is asked for anything.
func TestE2eUserTmpl7(t *testing.T) {
	const web, engine = "acme/web", "acme/engine"
	qualification := qualifyUserReview(t, "TMPL-7", 2)
	closing := closeTmpl(t, "TMPL-7", nil)
	repositories := map[string]map[string]string{"web": tmplChecksWeb(), "engine": {
		"Cargo.toml": "[package]\nname = \"engine\"\n", "Cargo.lock": "version = 4\n",
		"src/lib.rs": "// " + tmplChecksCanary + "\npub fn double(value: u32) -> u32 {\n    value * 2\n}\n\n#[test]\nfn doubles() {}\n",
	}}
	withTmplHostedClose(t, closing, "dana-hosted-pins", repositories, tmplHostedQuiet, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		preview := world.preview(t, "guardrails", web)
		index := slices.IndexFunc(preview.Checks, func(check sidecar.ProgramTemplateCheck) bool { return check.Tool == "Biome" })
		if index < 0 {
			t.Fatalf("Guardrails runs no Biome on %s: %+v", web, preview.Checks)
		}
		biome := preview.Checks[index]
		serve := func(page *computetest.FakeWebPage) {
			t.Helper()
			if !world.own.web.SetPage(tmplOwnTools, "/"+biome.Command[0]+"-"+biome.Version, page) {
				t.Fatal("the tools' host took no Biome")
			}
		}
		genuine := tmplHostedQuiet(biome.Tool, biome.Version)
		serve(&computetest.FakeWebPage{ContentType: "application/octet-stream", Body: append(slices.Clone(genuine), "\n# another build\n"...)})
		request := world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: web}, preview)
		world.awaitOutcome(ctx, t, world.asked[[2]string{web, "guardrails"}].Program, sidecar.ProgramScheduleStopped)
		if answer, err := world.laptop.app.Programs().Install(request); err == nil || !strings.Contains(err.Error(), "Biome "+biome.Version+": checksum doesn't match the lockfile") {
			t.Fatalf("a tampered Biome's install answered %s: %v", answer, err)
		}
		if pulls := tmplChecksPulls(t, world.tmplChecksWorld, web); len(pulls) != 0 || len(world.git.Pushes()) != 0 {
			t.Fatalf("a tampered Biome opened %v and pushed %d times", pulls, len(world.git.Pushes()))
		}

		// with the lockfile's own build Dana installs it again
		world.reports.awaitStopped(ctx, t, "checksum doesn't match")
		world.reports.forget()
		// a chaos run's tools' host breaks off half of it at first: that is no other build, and the first run asks again
		page, broke := qualification.disturbTool(t, genuine)
		serve(page)
		preview = world.preview(t, "guardrails", web)
		again := world.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: web, Again: true}, preview)
		installed := world.installed(ctx, t, again, "guardrails", web, "ur/guardrails/install", 1)
		broke()
		world.merge(ctx, t, web, world.installPull(t, web, installed).Number, tmplChecksDana)
		plan := world.preview(t, "guardrails", engine)
		// or the git host's answer to a first run's push is lost: the next try finds the branch there and opens its one draft
		pushed := qualification.disturbGit(t, world.git, tmplLostGit("git.push", engine))
		world.installs(ctx, t, plan)
		pushed()
		if pushes := slices.DeleteFunc(world.git.Pushes(), func(push *computetest.FakeGitPush) bool { return push.Repository != engine }); len(pushes) != 1 {
			t.Fatalf("one first run made %d pushes", len(pushes))
		}
		evals := world.preview(t, "evals", web)
		world.installs(ctx, t, evals)
		if text := world.files(ctx, t, web)[".ur/evals/env"]; !strings.Contains(text, "DO_NOT_TRACK=1\n") {
			t.Fatalf("the eval suite's environment file:\n%s", text)
		}
		for repository, preview := range map[string]*sidecar.ProgramTemplatePreview{web: preview, engine: plan} {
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
		for _, asked := range world.own.web.Requests() {
			if asked.Host != tmplOwnTools {
				t.Fatalf("the enclave asked %s for %s", asked.Host, asked.Path)
			}
		}
		if calls := len(world.model.Calls()); calls != 0 {
			t.Fatalf("the first runs called a model %d times", calls)
		}
		closing.settings.Privacy.UnshownKindReasons["the source"], closing.settings.Privacy.UnshownKindReasons["a finding"] = tmplHostedUnshown, tmplHostedUnshown
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 4), map[string]string{"the source": tmplChecksCanary, "the repository": engine, "a finding": "Unexpected any. Specify"})
		qualification.finish(t)
	})
}

// TMPL-10. Guardrails on Dana's six repositories, one in each language: her own tools and settings stay, each baseline is
// recorded once by build1, and a change's own findings are noted on its lines, an export nothing uses among them.
func TestE2eUserTmpl10(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-10", 2)
	closing := closeTmpl(t, "TMPL-10", nil)
	guarded, repositories := tmplChecksGuardedRepositories(), map[string]map[string]string{}
	for _, row := range guarded {
		repositories[row.name] = row.files
	}
	withTmplHostedClose(t, closing, "dana-hosted-guard", repositories, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		for i, row := range guarded {
			guardTmplRepository(ctx, t, world.tmplChecksWorld, row, func(preview *sidecar.ProgramTemplatePreview) *sidecar.ProgramTemplateResult {
				// a chaos run's git host doesn't hand out one repository's files to its first run at first, or doesn't say how
				// the CI of another's stands: build1 asks again, and each has one push and one pull request
				over := func() {}
				switch i {
				case len(guarded) / 2:
					over = qualification.disturbGit(t, world.git, tmplUnreadFiles(preview.Repository))
				case len(guarded) - 1:
					over = qualification.disturbGit(t, world.git, tmplUnreadCi(preview.Repository))
				}
				installed := world.installs(ctx, t, preview)
				over()
				return installed
			})
		}
		// one push of build1's for each repository, beside the change that Cleo proposed there
		installs := map[string]int{}
		for _, push := range world.git.Pushes() {
			if push.Ref == "refs/heads/ur/guardrails/install" {
				installs[push.Repository]++
			}
		}
		if len(installs) != len(guarded) || len(world.git.Pushes()) != 2*len(guarded) || len(world.model.Calls()) != 0 {
			t.Fatalf("six first runs made the pushes %v of %d, and %d model calls", installs, len(world.git.Pushes()), len(world.model.Calls()))
		}
		closing.settings.Privacy.UnshownKindReasons["the source"], closing.settings.Privacy.UnshownKindReasons["a finding"] = tmplHostedUnshown, tmplHostedUnshown
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, len(guarded)), map[string]string{"the source": tmplChecksCanary, "the repository": "acme/engine", "a finding": "This expression contains a magic number"})
		qualification.finish(t)
	})
}

// TMPL-16: a template measured before it ships.
func TestE2eUserTmpl16(t *testing.T) {
	t.Skip("not run: no release holds a measurement (programtemplates/evals/report.json is empty until a bench release runs TT-1 to TT-12 on real models), so the product's offer names no measured setup (sidecar.ProgramTemplateOffer.Cell). " +
		"TestE2eUserTmpl16Bench holds steps 1 and 2, the gallery's figures and step 3's preview on a repository host of its own, and TestE2eUserTmpl1 a preview on the product that shows no figure")
}

// TMPL-17. A release ships the next Guardrails alone, and Dana's runs on until her own Update: one approval on her phone,
// before which Monday's run waits, then build1's "Changes checks:" pull request, which asks her once more and holds only
// the pins, the settings and the baseline with the new rule's finding. The copy she changed gets a proposal.
func TestE2eUserTmpl17(t *testing.T) {
	const web = "acme/web"
	qualification := qualifyUserReview(t, "TMPL-17", 2)
	closing := closeTmpl(t, "TMPL-17", nil)
	api := tmplInstallGo(0)
	api["api/client.go"] = "package api\n\nimport \"net/http\"\n\nfunc Ping() {\n\tresponse, _ := http.Get(\"https://api.example\")\n\t_ = response\n}\n"
	withTmplHostedClose(t, closing, "dana-hosted-update", map[string]map[string]string{"api": api, "web": tmplInstallGo(0)}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		installed := world.installs(ctx, t, world.preview(t, "guardrails", tmplInstallApi))
		hers := world.installs(ctx, t, world.preview(t, "guardrails", web))
		dana := world.programs(t)
		// the edit of a program's instructions stands among the import's methods, as in ur
		world.laptop.serve(t, sidecar.ProgramImportDaemonMethods(world.laptop.daemon))
		if changed := tmplEdits(t, world.laptop, hers.Program, tmpl17Hers); !changed.Reapprove {
			t.Fatalf("the app does not say that %s's schedule waits for her: %+v", web, changed)
		}
		dana.pushed(ctx, t)
		var before, after string
		release := world.own.release(t, func(archives map[string]*templateArchive) { before, after = tmpl17Edit(t, archives) })
		defer sidecar.SetProgramTemplateReleaseForTest(release, nil)()
		if update := dana.page(t, installed.Program).TemplateUpdate; update == nil || update.InstalledVersion != tmplVersion || update.Version != tmplNextVersion || update.Proposal || update.Repository != tmplInstallApi {
			t.Fatalf("the program's page offers %+v", update)
		}

		// the app and the terminal show one diff, and showing it files nothing
		counts := world.installCounts(ctx, t)
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi, Update: true}
		preview := dana.preview(t, request)
		pins, config := templateChange(preview.Changes, "checks.json"), templateChange(preview.Changes, ".golangci.yml")
		if preview.Previous != tmplVersion || preview.Version != tmplNextVersion || preview.Proposal || !preview.CanInstall || pins == nil || !strings.Contains(pins.After, `"`+after+`"`) || strings.Contains(pins.After, `"`+before+`"`) ||
			config == nil || strings.Contains(config.Before, tmpl17Rule) || !strings.Contains(config.After, "- "+tmpl17Rule+"\n") {
			t.Fatalf("the update's preview: %+v", preview.Changes)
		}
		dry := userReviewJson[sidecar.ProgramTemplatePreview](t, world.laptop.run(t, ctx, "program", "update", "guardrails", "--repo="+tmplInstallApi, "--dry-run", "--json"), nil)
		mine := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: web, Update: true}
		proposal := dana.preview(t, mine)
		merged := templateChange(proposal.Changes, "agents/fixer.md")
		if dry.PreviewSha256 != preview.PreviewSha256 || !proposal.Proposal || proposal.CanInstall || merged == nil || merged.Action != "merge" || !strings.Contains(merged.After, tmpl17Done) || !strings.HasSuffix(merged.After, tmpl17Hers) {
			t.Fatalf("the terminal's dry run is of %s, and the copy she changed gets %+v", dry.PreviewSha256, proposal.Changes)
		}
		world.shows(tmplLaptop, "the app's update of the copy she changed", merged.After, strings.TrimSpace(tmpl17Hers))
		mine.PreviewSha256 = proposal.PreviewSha256
		if answer, err := world.laptop.app.Programs().Install(tmplRequest(t, mine)); err == nil {
			t.Fatalf("a proposal was installed over her changes: %s", answer)
		}
		if after := world.installCounts(ctx, t); after != counts {
			t.Fatalf("reading an update changed %+v to %+v", counts, after)
		}

		// until she approves, Monday's run ends with nothing done and the schedule waits for her
		// evs has her Update, and her laptop never heard so: one card waits
		asked := qualification.disturb(t, world.World, tmplLostPush(world.laptop.core, 1))
		filed, card := world.ask(ctx, t, request, preview)
		asked()
		waits := func(row *sidecar.ProgramListSchedule) bool { return row.Paused && row.WaitsOn == "approval" }
		dana.awaitSchedule(ctx, t, installed.Program, "the schedule to wait for the update's approval", waits)
		trigger, err := sidecar.ParseProgramTrigger(tmpl17Trigger, preview.Zone, nil)
		if err != nil {
			t.Fatal(err)
		}
		due, ok := trigger.Next(world.calendar.Now())
		if !ok {
			t.Fatalf("%q is never due", tmpl17Trigger)
		}
		fetched := len(world.own.web.Requests())
		world.calendar.expire(ctx, t, due)
		dana.awaitSchedule(ctx, t, installed.Program, "the schedule still to wait past its due time", waits)
		// so is the copy she changed, whose words want an approval of their own (DESIGN-COMPUTE 29.10), and both ends are
		// looked at before the update's own
		for _, schedule := range []sidecar.Id{installed.Schedule, hers.Schedule} {
			world.reports.awaitUncovered(ctx, t, schedule)
		}
		if len(world.own.web.Requests()) != fetched || len(world.git.Pushes()) != counts.writes-len(world.git.Writes()) {
			t.Fatal("a run started before the update's approval")
		}

		// approved, the update's own pull request asks her on her phone and holds no fix
		world.reports.forget()
		allowed := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.allow(ctx, t, card)
		allowed()
		shown := world.parked(ctx, t, "Open pull request: Changes checks: Guardrails "+tmplNextVersion+" in "+tmplInstallApi)
		// it names each file it changes, as every parked change does (§41.29), and the diff she read before her Update showed the rule
		touches := []string{".golangci.yml", ".ur/guardrails/manifest.json", ".ur/guardrails/pins.json", preview.Baseline}
		slices.Sort(touches)
		requireTmplInstallSays(t, "the update on the phone", shown.Text, "| 4 files:\n    |   "+strings.Join(touches, "\n    |   "))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		moved := world.installed(ctx, t, filed, "guardrails", tmplInstallApi, "ur/guardrails/update", 1)
		pull := world.installPull(t, tmplInstallApi, moved)
		main, files := world.files(ctx, t, tmplInstallApi), map[string]string{}
		if files, err = world.git.Files(ctx, tmplInstallApi, pull.HeadCommit); err != nil {
			t.Fatal(err)
		}
		touched := []string{}
		for name, text := range files {
			if main[name] != text {
				touched = append(touched, name)
			}
		}
		slices.Sort(touched)
		if !slices.Equal(touched, touches) || len(files) != len(main) {
			t.Fatalf("the update changes %v, want %v", touched, touches)
		}
		if pull.Title != "Changes checks: Guardrails "+tmplNextVersion || moved.Findings != 1 || !strings.Contains(files[".golangci.yml"], tmpl17Rule) || !strings.Contains(files[".ur/guardrails/pins.json"], after) || !strings.Contains(files[preview.Baseline], tmpl17Rule) {
			t.Fatalf("the update opened %q with %d findings and the baseline %s", pull.Title, moved.Findings, files[preview.Baseline])
		}
		if held := dana.version(ctx, t, hers.Program); held.Program.Template.Version != tmplVersion || !strings.HasSuffix(held.Program.Agents[0].Spec.Instructions, tmpl17Hers) {
			t.Fatalf("the copy she changed moved to %s", held.Program.Template.Version)
		}
		if version := dana.version(ctx, t, installed.Program); version.Program.Template.Version != tmplNextVersion || dana.page(t, installed.Program).TemplateUpdate != nil {
			t.Fatalf("the updated program is at %s", version.Program.Template.Version)
		}
		closing.settings.Privacy.UnshownKindReasons["a finding"] = tmplHostedUnshown
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, tmplApproved, tmplApproved, progApproval(tmplChecksRunner)),
			map[string]string{"the repository": tmplInstallApi, "her words": strings.TrimSpace(tmpl17Hers), "a finding": "response body must be closed"})
		qualification.finish(t)
	})
}

// TMPL-18 from an install on the product. Dana's Guardrails program exports as any program, and Sam's copy says whose it
// is until his own words change it. The console's gallery installs over the same preview, and no agent can.
// TestE2eUserTmpl18Program carries the file by a share link instead.
func TestE2eUserTmpl18(t *testing.T) {
	const web = "acme/web"
	qualification := qualifyUserReview(t, "TMPL-18", 2)
	closing := closeTmpl(t, "TMPL-18", nil)
	withTmplHostedClose(t, closing, "dana-hosted-share", map[string]map[string]string{"api": tmplInstallGo(0), "web": tmplInstallGo(0)}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		installed := world.installs(ctx, t, world.preview(t, "guardrails", tmplInstallApi))
		dana := world.programs(t)
		dana.laptop.serve(t, sidecar.ProgramExportDaemonMethods(dana.laptop.daemon))
		program := dana.version(ctx, t, installed.Program).Program
		tmpl18Export(t, dana, program, world.shipped)
		path := filepath.Join(t.TempDir(), "guardrails.agentx")
		tmpl18ExportFile(t, dana.laptop, program.Id, path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sam := tmpl18Sam(ctx, t, world.World, world.model, userReviewRuntimeDirectory(t))
		sam.closing = closing
		tmpl18Copy(ctx, t, sam, path, fmt.Sprintf("%x", sha256.Sum256(data)), program)
		if row := dana.page(t, program.Id, tmpl18Unchanged).Program; row.TemplateOrigin != tmpl18Unchanged {
			t.Fatalf("Sam's edit changed Dana's program to %q", row.TemplateOrigin)
		}

		// her ur is the shipped one, whose templates hold no pins yet, so its console takes no preview of this world's
		// release. TestE2eUserTmpl18Program holds the gallery's keys, its question and its y
		tmpl18OtherConsole(ctx, t, dana)
		pushes := len(world.git.Pushes())
		preview := world.preview(t, "guardrails", web)
		// evs refuses the request at first
		asked := qualification.disturb(t, world.World, tmplRefusedPush(world.laptop.core, 1))
		_, shown := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: web}, preview)
		asked()
		// her no is one too where her phone sends it twice
		denied := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		s12SdkResult(ctx, t, "turn the request down", func(callback sdk.SidecarResultCallback) {
			userDecideShown(world.phone.app.GetApprovals(), shown, sdk.SidecarDecisionDeny, callback)
		})
		if err := flushCaseRecord(ctx, world.answers); err != nil {
			t.Fatal(err)
		}
		denied()
		tmpl18Agent(ctx, t, dana)
		if len(world.git.Pushes()) != pushes || len(tmplChecksPulls(t, world.tmplChecksWorld, web)) != 0 {
			t.Fatalf("a request Dana turned down reached %s", web)
		}
		closing.Effects().Refused(tmplDelivery, web+": Install Guardrails "+tmplVersion)
		const words = "Sam's own words"
		closing.settings.Privacy.UnshownKindReasons[words] = "a program's page shows whose it is, and the words stand in its signed definition"
		tmplRecord(closing, "Sam's vault", sam.vault, nil, nil, sam.writer)
		world.closes(ctx, t, 1, slices.Concat(tmplApproved, []tmplEntry{tmplAsked, tmplAnswered}), map[string]string{"the repository": web, words: strings.TrimSpace(tmpl18Sams)})
		qualification.finish(t)
	}, func(_ testing.TB, world *tmplChecksWorld) { world.provides = true })
}
