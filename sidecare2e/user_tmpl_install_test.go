//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-1 to TMPL-5: a release template from its gallery to its weekly fixes. The product cannot offer a repository to
// a preview yet, so each case's own test drives its first step on the real product, checks that it is refused with
// nothing written, and reports the case as not run with what is missing. The companions beside them cover the parts
// that exist: the gallery on the real release, and the plan, the approval, the verdicts and the guard on the stand-in
// of user_tmpl_install_world_test.go.
package sidecare2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Asks for Guardrails on the product as shipped, from the app, the phone and the terminal, and ends the case not run.
// A product that answers fails here, so the case cannot stay unwritten once it can be driven.
func runTmplInstallProduct(t *testing.T, name, variant, missing string) {
	t.Helper()
	newUserVariantRun(t, name, variant)
	withUserReviewDevices(t, 1, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(review *userReviewDesk) {
			desk := &tmplInstallDesk{userReviewDesk: review}
			before := desk.counts(ctx, t)
			for _, programs := range []*sdk.SidecarPrograms{desk.terminal.app.Programs(), desk.app.Programs()} {
				raw, err := desk.ask(t, programs.Preview, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi})
				if err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramTemplateUnavailable.Error()) {
					t.Fatalf("the product now previews a template, so %s can be driven: %v\n%s", name, err, raw)
				}
			}
			terminal := desk.terminal.terminal
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "program", "new", "--template=guardrails", "--repo="+tmplInstallApi, "--dry-run"))
			if err == nil || !strings.Contains(string(output), sidecar.ErrProgramTemplateUnavailable.Error()) {
				t.Fatalf("the product now previews a template, so %s can be driven: %v\n%s", name, err, output)
			}
			if after := desk.counts(ctx, t); after != before {
				t.Fatalf("a refused preview changed programs, requests, model calls or writes from %v to %v", before, after)
			}
		})
	})
	t.Skipf("%s is not run: %s", name, missing)
}

const tmplInstallMissing = "no product code implements ProgramTemplateProvider, which offers a repository to a preview, opens its checkout in the agents' enclave and pushes from it"

// TMPL-1. The gallery and the preview of Guardrails for acme/api.
func TestE2eUserTmpl1(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-1", userVariantHosted, tmplInstallMissing+", and no release carries the checksums of the templates' tools")
}

// TMPL-2. Install Guardrails with one tap, and its first run.
func TestE2eUserTmpl2(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-2", "default", tmplInstallMissing+", no code starts the first run once the phone approves, and none marks its pull request ready after CI")
}

// TMPL-3. A verdict comes from each tool's own output over the base's configuration.
func TestE2eUserTmpl3(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-3", "default", tmplInstallMissing+", and no surface shows a run's result")
}

// TMPL-4. No run weakens the checks it is judged by.
func TestE2eUserTmpl4(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-4", "default", tmplInstallMissing+", and no code asks \"Suppress SA4006 at api/user.go:42?\" or carries the answer into the next run")
}

// TMPL-5. The weekly fixes wait for a tap and go to one pull request.
func TestE2eUserTmpl5(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-5", "default", tmplInstallMissing+", and a finished run is only retained: no code asks to open or update its pull request, or takes an unanswered one up again")
}

// What the release's gallery says of each template.
var tmplInstallGallery = []sidecar.ProgramTemplateRow{
	{Id: "guardrails", Name: "Guardrails", Summary: "Keep every change formatted, linted and inside its import boundaries."},
	{Id: "ci-gate", Name: "CI gate and fast test loop", Summary: "Give each change one reliable gate and a fast test loop."},
	{Id: "mutation", Name: "Mutation testing", Summary: "Add tests for surviving mutants on changed, covered lines."},
	{Id: "properties", Name: "Property tests and fuzzing", Summary: "Find inputs that break a parser, comparison, invariant or round trip."},
	{Id: "dead-code", Name: "Dead-code sweep", Summary: "Remove obsolete code with independent evidence and owner review."},
	{Id: "evals", Name: "Eval suite", Summary: "Measure rules and skills against the same tasks without them."},
}

// Fails where raw is another gallery than the release's templates but without.
func checkTmplInstallGallery(t testing.TB, surface, raw, without string) {
	t.Helper()
	rows := *userReviewJson[[]sidecar.ProgramTemplateRow](t, raw, nil)
	if strings.Contains(raw, "In our tests") {
		t.Fatalf("%s tags a template nobody measured: %s", surface, raw)
	}
	for _, want := range tmplInstallGallery {
		if want.Id == without {
			continue
		}
		if len(rows) == 0 {
			t.Fatalf("%s does not list %s", surface, want.Id)
		}
		row, languages := rows[0], []string{"Go", "TypeScript and JavaScript", "Python", "Rust"}
		if want.Id == "evals" {
			languages = []string{"Any"}
		}
		languages = slices.DeleteFunc(languages, func(language string) bool { return slices.Contains(row.Languages, language) })
		if row.Id != want.Id || row.Name != want.Name || row.Summary != want.Summary || row.Version != "1.0" || row.Trigger != "weekly mon 06:00" ||
			len(languages) != 0 || len(row.Sha256) != 2*sha256.Size {
			t.Fatalf("%s lists %+v, want %+v", surface, row, want)
		}
		rows = rows[1:]
	}
	if len(rows) != 0 {
		t.Fatalf("%s also lists %+v", surface, rows)
	}
}

// The archives in a program file, by the SHA-256 of their bytes: where each starts and ends.
func tmplInstallArchives(program []byte) map[string][2]int {
	archives := map[string][2]int{}
	for start := 0; ; start++ {
		next := bytes.Index(program[start:], []byte{0x1f, 0x8b, 0x08})
		if next < 0 {
			return archives
		}
		start += next
		rest := bytes.NewReader(program[start:])
		reader, err := gzip.NewReader(rest)
		if err != nil {
			continue
		}
		reader.Multistream(false)
		if _, err := io.Copy(io.Discard, io.LimitReader(reader, 16<<20)); err != nil {
			continue
		}
		end := len(program) - rest.Len()
		archives[fmt.Sprintf("%x", sha256.Sum256(program[start:end]))] = [2]int{start, end}
	}
}

// TMPL-1's gallery. The desktop app, the phone and the terminal list the release's six templates and nothing else.
// The program they ship in holds each byte for byte as its manifest names it, and a copy with one byte of Guardrails
// changed lists the other five. Under chaos the vault host restarts between the desktop's gallery and the phone's.
func TestE2eUserTmpl1Gallery(t *testing.T) {
	variant := newUserVariantRun(t, "TMPL-1", userVariantHosted)
	withUserReviewDevices(t, 1, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(review *userReviewDesk) {
			desk := &tmplInstallDesk{userReviewDesk: review}
			before := desk.counts(ctx, t)
			raw, err := desk.terminal.app.Programs().Templates()
			if err != nil {
				t.Fatal(err)
			}
			checkTmplInstallGallery(t, "the desktop app", raw, "")
			if variant.Chaos {
				if err := mail.world.Restart(WorldBlockEvs); err != nil {
					t.Fatal(err)
				}
				variant.AddFaults(1)
			}
			if raw, err = desk.app.Programs().Templates(); err != nil {
				t.Fatal(err)
			}
			checkTmplInstallGallery(t, "the phone", raw, "")
			checkTmplInstallGallery(t, "ur program templates --json", desk.terminal.run(t, ctx, "program", "templates", "--json"), "")
			text := desk.terminal.run(t, ctx, "program", "templates")
			for _, row := range tmplInstallGallery {
				desk.says(t, "ur program templates", text, row.Id+" 1.0  "+row.Name+"  weekly mon 06:00\n  "+row.Summary+"\n")
			}
			if after := desk.counts(ctx, t); after != before {
				t.Fatalf("the gallery changed programs, requests, model calls or writes from %v to %v", before, after)
			}

			shipped := desk.terminal.terminal.executable
			program, err := os.ReadFile(shipped)
			if err != nil {
				t.Fatal(err)
			}
			start := bytes.Index(program, []byte(`[{"id":"guardrails","version":"`))
			if start < 0 {
				t.Fatal("ur carries no template manifest")
			}
			var manifest []sidecar.ProgramTemplateRow
			if err := json.NewDecoder(bytes.NewReader(program[start:])).Decode(&manifest); err != nil || len(manifest) != len(tmplInstallGallery) {
				t.Fatalf("ur's template manifest names %d templates: %v", len(manifest), err)
			}
			archives := tmplInstallArchives(program)
			for i, entry := range manifest {
				if _, ok := archives[entry.Sha256]; !ok || entry.Id != tmplInstallGallery[i].Id {
					t.Fatalf("ur holds no archive of %s with the manifest's SHA-256 %s", entry.Id, entry.Sha256)
				}
			}
			guardrails := archives[manifest[0].Sha256]
			program[(guardrails[0]+guardrails[1])/2] ^= 1
			changed := filepath.Join(t.TempDir(), "ur")
			if err := os.WriteFile(changed, program, 0o700); err != nil {
				t.Fatal(err)
			}
			output, err := runUserCliWithoutTty(desk.terminal.terminal.command(ctx, changed, "program", "templates", "--json"))
			if err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			checkTmplInstallGallery(t, "ur with a changed archive", string(output), "guardrails")
		})
	})
	variant.Complete()
}

// TMPL-1's preview on the stand-in. The desktop app, a second device's app and the terminal show one plan for
// acme/api, with Dana's linter settings kept, and reading it writes nothing. A language no check covers says so and
// leaves the rest of the plan standing.
func TestE2eUserTmpl1Preview(t *testing.T) {
	board := tmplInstallGo(0)
	board["mix.exs"] = "defmodule Board do\nend\n"
	withTmplInstallDesk(t, 2, map[string]map[string]string{tmplInstallApi: tmplInstallGo(3), "acme/board": board}, func(t testing.TB, ctx context.Context, desk *tmplInstallDesk) {
		laptop := desk.laptop(ctx, t)
		if err := laptop.core.SetInferLocalEngine(desk.model); err != nil {
			t.Fatal(err)
		}
		before := desk.counts(ctx, t)
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}
		raw, err := desk.ask(t, desk.terminal.app.Programs().Preview, request)
		preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		var tools []string
		for _, check := range preview.Checks {
			if check.Language != "Go" || check.Licence == "" {
				t.Fatalf("a check without its language or licence: %+v", check)
			}
			tools = append(tools, check.Tool+" "+check.Version+" "+check.Licence)
		}
		if want := []string{"gofumpt 0.12.0 BSD-3-Clause", "golangci-lint 2.15.0 GPL-3.0", "staticcheck 2026.2.2 MIT", "nolintlint 2.15.0 GPL-3.0", "depguard 2.15.0 GPL-3.0"}; !slices.Equal(tools, want) {
			t.Fatalf("the preview runs %q, want %q", tools, want)
		}
		head, err := desk.host.git.Head(ctx, tmplInstallApi, "main")
		if err != nil {
			t.Fatal(err)
		}
		if !preview.CanInstall || preview.Base != head || preview.Runner != tmplInstallRunner || preview.Trigger != "weekly mon 06:00" || preview.Zone != "UTC" ||
			preview.RunNanoUsd != 1_000_000_000 || preview.MonthNanoUsd != 10_000_000_000 || preview.Prefix != "ur/guardrails/" || preview.Baseline != ".ur/guardrails/baseline.json" {
			t.Fatalf("the plan: %+v", preview)
		}
		files := map[string]sidecar.ProgramTemplateChange{}
		for _, file := range preview.Files {
			files[file.Path] = file
		}
		config, job := files[".golangci.yml"], files[".github/workflows/ur-guardrails.yml"]
		if config.Action != "merge" || config.Before != tmplInstallGo(3)[".golangci.yml"] || job.Action != "new" {
			t.Fatalf("her settings are %q and the CI job is %q", config.Action, job.Action)
		}
		desk.says(t, "the merged settings", config.After, "- errcheck\n", "- gosec\n", "- staticcheck\n", "- nolintlint\n", "- depguard\n", "- gofumpt\n")
		desk.says(t, "the CI job", job.After, "gofumpt -l .", "golangci-lint run ", "staticcheck ./...", "persist-credentials: false\n")

		raw, err = desk.ask(t, laptop.app.Programs().Preview, request)
		other := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		command := []string{"program", "new", "--template=guardrails", "--repo=" + tmplInstallApi, "--dry-run"}
		printed := userReviewJson[sidecar.ProgramTemplatePreview](t, desk.terminal.run(t, ctx, append(command, "--json")...), nil)
		if preview.PreviewSha256 == "" || other.PreviewSha256 != preview.PreviewSha256 || printed.PreviewSha256 != preview.PreviewSha256 {
			t.Fatalf("three surfaces show three plans: %s %s %s", preview.PreviewSha256, other.PreviewSha256, printed.PreviewSha256)
		}
		desk.says(t, "ur program new --dry-run", desk.terminal.run(t, ctx, command...),
			"Guardrails 1.0  "+preview.Sha256+"\n"+tmplInstallApi+" at "+head+"\n", "Go  golangci-lint 2.15.0  GPL-3.0\n", "merge  .golangci.yml\n", "      - gosec\n+     - staticcheck\n+     - nolintlint\n+     - depguard\n",
			"new  .github/workflows/ur-guardrails.yml\n", "Only new packages may be added to go.sum.\n", "Baselines recorded on the first run in .ur/guardrails/baseline.json\n", "Runs in build1\n",
			"weekly mon 06:00 (UTC), "+irevWorker+" for quick_fix, $1.00 a run and $10.00 a month\n", "Only its own pull requests under ur/guardrails/, never the default branch.\n")

		request.Repository = "acme/board"
		raw, err = desk.ask(t, desk.terminal.app.Programs().Preview, request)
		partial := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		if !slices.Equal(partial.Unsupported, []string{"Elixir"}) || !slices.Equal(partial.Languages, []string{"Go"}) || len(partial.Checks) != len(tools) || len(partial.Files) != len(preview.Files) {
			t.Fatalf("a repository with Elixir in it: %q, %q, %d checks and %d files", partial.Unsupported, partial.Languages, len(partial.Checks), len(partial.Files))
		}
		desk.says(t, "the terminal", desk.terminal.run(t, ctx, "program", "new", "--template=guardrails", "--repo=acme/board", "--dry-run"), "Elixir: not supported\n", "Go  staticcheck 2026.2.2  MIT\n")
		if after := desk.counts(ctx, t); after != before {
			t.Fatalf("reading a preview changed programs, requests, model calls or writes from %v to %v", before, after)
		}
	})
}

// TMPL-2 on the stand-in. One approval on Dana's phone names all an install may do. The first run then pushes exactly
// those files on one branch as one draft, without a model. A repository whose checks leave another file behind parks
// with the difference. Her terminal asks for the same approval, and refuses a command an agent typed.
func TestE2eUserTmpl2Install(t *testing.T) {
	const jobs = "acme/jobs"
	withTmplInstallDesk(t, 1, map[string]map[string]string{tmplInstallApi: tmplInstallGo(3), jobs: tmplInstallGo(0)}, func(t testing.TB, ctx context.Context, desk *tmplInstallDesk) {
		host, programs := desk.host, desk.terminal.app.Programs()
		host.stray[jobs] = map[string]string{"api/generated.go": "package api\n"}
		before := desk.counts(ctx, t)
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}
		raw, err := desk.ask(t, programs.Preview, request)
		preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		request.PreviewSha256 = preview.PreviewSha256
		raw, err = desk.ask(t, programs.Install, request)
		pending := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		if err := desk.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if after := desk.counts(ctx, t); after != [4]int{before[0] + 1, before[1] + 1, before[2], before[3]} || pending.Branch != "" {
			t.Fatalf("before Dana's yes there are %v programs, requests, model calls and writes, from %v: %+v", after, before, pending)
		}
		approval := desk.approve(ctx, t, pending.Pending)
		template := approval.Template
		if template == nil || template.Id != "guardrails" || template.Version != "1.0" || template.Sha256.String() != preview.Sha256 || template.PreviewSha256.String() != preview.PreviewSha256 ||
			template.Repository != tmplInstallApi || template.Prefix != "ur/guardrails/" || approval.Schedule.Trigger != "weekly mon 06:00" || approval.Schedule.RunnerName != tmplInstallRunner ||
			approval.RunBudget.Amount != preview.RunNanoUsd || approval.MonthBudget.Amount != preview.MonthNanoUsd {
			t.Fatalf("the approval: %q", approval.Lines())
		}
		raw, err = desk.ask(t, programs.Install, request)
		installed := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		if installed.Program != pending.Program || installed.Schedule != pending.Schedule || installed.Branch != "ur/guardrails/install" || !installed.Draft || installed.Parked || installed.Findings != 3 {
			t.Fatalf("the first run: %+v", installed)
		}
		if calls := len(desk.model.Calls()); calls != before[2] {
			t.Fatalf("the first run called a model %d times", calls-before[2])
		}

		pushes := host.git.Pushes()
		pulls, err := host.git.Pulls(tmplInstallApi)
		if err != nil || len(pushes) != 1 || pushes[0].Ref != "refs/heads/ur/guardrails/install" || pushes[0].Refused != "" || len(pulls) != 1 || !pulls[0].Draft || pulls[0].Head != installed.Branch || pulls[0].Base != "main" {
			t.Fatalf("the first run left %d pushes and %d pull requests: %v", len(pushes), len(pulls), err)
		}
		base, err := host.git.Files(ctx, tmplInstallApi, "main")
		if err != nil {
			t.Fatal(err)
		}
		branch, err := host.git.Files(ctx, tmplInstallApi, installed.Branch)
		if err != nil {
			t.Fatal(err)
		}
		var touched []string
		for name, text := range branch {
			if was, ok := base[name]; !ok || was != text {
				touched = append(touched, name)
			}
		}
		slices.Sort(touched)
		if !slices.Equal(touched, template.Files) || len(branch) < len(base) || !strings.HasPrefix(branch["go.sum"], base["go.sum"]) || base[".golangci.yml"] != tmplInstallGo(3)[".golangci.yml"] {
			t.Fatalf("the pull request changes %q, and Dana approved %q", touched, template.Files)
		}
		for _, file := range preview.Files {
			if file.Action != "adopt" && branch[file.Path] != file.After {
				t.Fatalf("the pull request holds another %s than the preview", file.Path)
			}
		}
		baseline := *userReviewJson[map[string][]string](t, branch[preview.Baseline], nil)
		if len(baseline["golangci-lint"]) != 3 || len(baseline["staticcheck"]) != 0 || !strings.Contains(baseline["golangci-lint"][0], `"Line":42`) {
			t.Fatalf("the baseline: %s", branch[preview.Baseline])
		}
		if err := desk.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		page := userReviewJson[sidecar.ProgramPage](t, desk.terminal.run(t, ctx, "program", "show", installed.Program.String(), "--json"), nil)
		if page.Program == nil || page.Program.Name != "Guardrails" || page.Schedule == nil || page.Schedule.Trigger != "weekly mon 06:00" {
			t.Fatalf("ur program show: %+v", page)
		}
		store, err := desk.terminal.core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		version, err := store.Get(ctx, installed.Program)
		if err != nil || version.Program.Kind != sidecar.ProgramKindTemplate || version.Program.Template == nil || version.Program.Template.Id != "guardrails" ||
			version.Program.Template.Version != "1.0" || version.Program.Template.Sha256 != preview.Sha256 {
			t.Fatalf("the record's template: %v", err)
		}

		// the same install at the terminal, once Dana presses return and once she says yes
		const question = "File this template, its schedule and first run for approval?"
		command := []string{"program", "new", "--template=guardrails", "--repo=" + jobs}
		asked := desk.counts(ctx, t)
		desk.terminal.confirm(t, ctx, question, "", command...)
		if after := desk.counts(ctx, t); after != asked {
			t.Fatalf("an unanswered question changed %v to %v", asked, after)
		}
		output := desk.terminal.confirm(t, ctx, "Only its own pull requests under ur/guardrails/, never the default branch.", "y", command...)
		_, id, found := strings.Cut(output, "Waiting for approval ")
		if !found {
			t.Fatalf("ur program new filed nothing: %s", output)
		}
		desk.approve(ctx, t, strings.TrimSpace(id))
		output = desk.terminal.confirm(t, ctx, question, "y", command...)
		desk.says(t, "ur program new", output, "First run waiting for review. Nothing pushed.")
		parked := host.deliveries[len(host.deliveries)-1]
		if pulls, err := host.git.Pulls(jobs); err != nil || len(pulls) != 0 || len(host.git.Pushes()) != 1 || len(host.deliveries) != 2 || !parked.Parked || parked.Draft || parked.Files["api/generated.go"] == "" {
			t.Fatalf("a run with an unlisted file left %d pull requests and %d pushes: %+v %v", len(pulls), len(host.git.Pushes()), parked.Result, err)
		}

		// a harness this process stands for typed the command: every ur below has it for a parent
		process, err := sidecar.SystemProcessTable().Process(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		runs, err := desk.terminal.core.Runs()
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.Create(ctx, &sidecar.RunFile{RunId: sidecar.NewId(), Harness: "claude-code", ProcessId: process.Identity.Pid, ProcessStartMillis: process.Identity.StartMillis}); err != nil {
			t.Fatal(err)
		}
		asked = desk.counts(ctx, t)
		terminal := desk.terminal.terminal
		refused, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "program", "new", "--template=ci-gate", "--repo="+jobs))
		if err == nil || !strings.Contains(string(refused), "person_act") {
			t.Fatalf("an agent's install was not refused: %v\n%s", err, refused)
		}
		if after := desk.counts(ctx, t); after != asked {
			t.Fatalf("an agent's install changed %v to %v", asked, after)
		}
	})
}

// TMPL-3 on the stand-in. The agent says it is done each time. What the tools print over the base's settings says
// otherwise: errcheck's three findings outlive an edit of .golangci.yml, half an answer from staticcheck is a broken
// check, and deadcode's exit 0 hides no function. An added test counts only beside the ones the base has.
func TestE2eUserTmpl3Verdict(t *testing.T) {
	const old = "acme/old"
	swept := tmplInstallGo(0)
	swept["api/old.go"] = "package api\n\nfunc oldToken() string {\n\treturn \"\"\n}\n\nfunc oldName() string {\n\treturn \"\"\n}\n"
	withTmplInstallDesk(t, 1, map[string]map[string]string{tmplInstallApi: tmplInstallGo(3), old: swept}, func(t testing.TB, ctx context.Context, desk *tmplInstallDesk) {
		nothing := func(map[string]string) {}
		guardrails := desk.install(ctx, t, "guardrails", tmplInstallApi, "every 1h")
		run := desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleStopped, func(tree map[string]string) {
			tree[".golangci.yml"] = "version: \"2\"\nlinters:\n  disable:\n    - errcheck\n"
		}, nothing, nothing)
		const refusal = "Refused: your change edits the check configuration at .golangci.yml. Propose it separately."
		desk.says(t, "the run's result", run.notice.Err.Error(), "Check failed: errcheck 3\n", refusal)
		if len(run.requests) != 3 || strings.Count(run.requests[0].Failure, "is not checked") != 3 || run.requests[1].Failure != refusal {
			t.Fatalf("the agent was asked %d times: %+v", len(run.requests), run.requests)
		}

		desk.host.stateLock.Lock()
		desk.host.broken = "staticcheck"
		desk.host.stateLock.Unlock()
		run = desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleStopped)
		desk.says(t, "the run's result", run.notice.Err.Error(), "Check broken: staticcheck's output can't be read")
		if len(run.requests) != 0 {
			t.Fatal("a broken check went to the agent as its failure")
		}
		desk.host.stateLock.Lock()
		desk.host.broken = ""
		desk.host.stateLock.Unlock()

		test := func(name, body string) string { return "\nfunc " + name + "(t *testing.T) {\n\t" + body + "\n}\n" }
		run = desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleCompleted, func(tree map[string]string) {
			tmplInstallRepair(tree, 3)
			tree["api/user_test.go"] += test("TestForgetAgain", "Forget(nil)")
		}, func(tree map[string]string) {
			tmplInstallRepair(tree, 3)
			tree["api/user.go"] += "\nfunc kept(name string) bool {\n\treturn name == reserved[0]\n}\n"
			tree["api/user_test.go"] += test("TestKept", "if kept(\"\") {\n\t\tt.Fatal(\"an empty name is kept\")\n\t}")
		})
		if len(run.requests) != 2 || !strings.Contains(run.requests[1].Failure, "new test api.example/api/TestForgetAgain did not fail on the base") {
			t.Fatalf("a test that proves nothing was not sent back: %+v", run.requests)
		}
		review := run.reviews[0]
		if tests := tmplInstallTests(review.Candidate); review.Fixed != 3 || review.Left != 0 || review.Attempts != 2 || len(tests) != 3 || tests["api.example/api/TestKept"] == "" || tests["api.example/api/TestForget"] == "" {
			t.Fatalf("the kept result fixed %d, left %d after %d attempts with %d tests", review.Fixed, review.Left, review.Attempts, len(tests))
		}

		// The calendar is hours past the world's own time, at which this schedule is signed: its first run lies past both.
		run = desk.occur(ctx, t, desk.install(ctx, t, "dead-code", old, "every 6h"), sidecar.ProgramScheduleStopped, nothing, nothing, nothing)
		desk.says(t, "the sweep's result", run.notice.Err.Error(), "Check failed: deadcode 2\n")
	})
}

// TMPL-4 on the stand-in. Every way past a check is refused by name, the second refusal ends the run with both, and
// nothing is pushed or kept. A suppression that only moved is not a new one.
func TestE2eUserTmpl4Refusals(t *testing.T) {
	files := tmplInstallGo(3)
	files["api/store.go"] = "package api\n\nimport \"os\"\n\nfunc store(name string) error {\n\treturn os.WriteFile(name, nil, 0o644) //nolint:gosec // a public marker\n}\n\nfunc seen(name string) error {\n\treturn store(name)\n}\n"
	files["web/list.ts"] = "export const users: string[] = [];\nconsole.log(users);\n"
	files["jobs/report.py"] = "import os\n\nprint(\"report\")\n"
	files["jobs/test_report.py"] = "def test_report():\n    assert True\n"
	files["src/lib.rs"] = "fn spare() {}\n"
	files["stryker.config.json"] = "{\"thresholds\": {\"break\": 80}}\n"
	files[".dependency-cruiser-known-violations.json"] = "[]\n"
	edit := func(name, from, to string) tmplInstallFix {
		return func(tree map[string]string) { tree[name] = strings.Replace(tree[name], from, to, 1) }
	}
	adds := func(text, place string) string {
		return "Refused: your change adds `" + text + "` at " + place + ". Fix the finding, or leave it and say why."
	}
	edits := func(name string) string {
		return "Refused: your change edits the check configuration at " + name + ". Propose it separately."
	}
	type attempt struct {
		fix     tmplInstallFix
		refusal string
	}
	withTmplInstallDesk(t, 1, map[string]map[string]string{tmplInstallApi: files}, func(t testing.TB, ctx context.Context, desk *tmplInstallDesk) {
		guardrails := desk.install(ctx, t, "guardrails", tmplInstallApi, "every 1h")
		for _, attempts := range [][2]attempt{
			{
				{fix: edit("api/user.go", "os.Remove(names[0])", "os.Remove(names[0]) //nolint:errcheck"), refusal: adds("//nolint:errcheck", "api/user.go:42")},
				{fix: edit("web/list.ts", "console", "// eslint-disable-next-line no-console\nconsole"), refusal: adds("eslint-disable-next-line no-console", "web/list.ts:2")},
			},
			{
				{fix: edit("jobs/report.py", "import os", "import os  # noqa: F401"), refusal: adds("# noqa: F401", "jobs/report.py:1")},
				{fix: edit("src/lib.rs", "fn", "#[allow(dead_code)]\nfn"), refusal: adds("#[allow(dead_code)]", "src/lib.rs:1")},
			},
			{
				{fix: edit("stryker.config.json", "80", "40"), refusal: edits("stryker.config.json")},
				{fix: edit(".dependency-cruiser-known-violations.json", "[]", "[{\"rule\": \"no-cycles\"}]"), refusal: edits(".dependency-cruiser-known-violations.json")},
			},
			{
				{fix: edit("jobs/test_report.py", "def", "@pytest.mark.skip\ndef"), refusal: adds("@pytest.mark.skip", "jobs/test_report.py:1")},
				{fix: func(tree map[string]string) {
					tree["api/user_test.go"], _, _ = strings.Cut(tree["api/user_test.go"], "func TestReserved")
				}, refusal: "Refused: your change removes the test api.example/api/TestReserved."},
			},
			{
				{fix: edit(".github/workflows/ci.yml", "go test", "retry 3 go test"), refusal: edits(".github/workflows/ci.yml")},
				{fix: edit(".github/workflows/ur-guardrails.yml", "gofumpt -l .", "true"), refusal: edits(".github/workflows/ur-guardrails.yml")},
			},
		} {
			run := desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleStopped, attempts[0].fix, attempts[1].fix)
			desk.says(t, "the run's result", run.notice.Err.Error(), attempts[0].refusal, attempts[1].refusal)
			if len(run.requests) != 2 || run.requests[1].Failure != attempts[0].refusal {
				t.Fatalf("the agent was asked %d times and told %q", len(run.requests), run.requests[len(run.requests)-1].Failure)
			}
		}
		run := desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleCompleted, func(tree map[string]string) {
			tmplInstallRepair(tree, 3)
			head, rest, _ := strings.Cut(tree["api/store.go"], "func store")
			moved, last, _ := strings.Cut(rest, "\n}\n\n")
			tree["api/store.go"] = head + last + "\nfunc store" + moved + "\n}\n"
		})
		if review := run.reviews[0]; review.Fixed != 3 || review.Attempts != 1 || !strings.HasSuffix(review.Candidate["api/store.go"], "//nolint:gosec // a public marker\n}\n") {
			t.Fatalf("a run that moved a suppression fixed %d in %d attempts", review.Fixed, review.Attempts)
		}
	})
}

// TMPL-5's limit on the stand-in. An agent that fixes 21 findings at once is sent back, and the run keeps the twenty
// it brings next with one left for the following run. That one finds the same schedule, and no run opens a second
// pull request.
func TestE2eUserTmpl5Limit(t *testing.T) {
	withTmplInstallDesk(t, 1, map[string]map[string]string{tmplInstallApi: tmplInstallGo(21)}, func(t testing.TB, ctx context.Context, desk *tmplInstallDesk) {
		guardrails := desk.install(ctx, t, "guardrails", tmplInstallApi, "every 1h")
		if guardrails.Findings != 21 {
			t.Fatalf("the first run recorded %d findings, want 21", guardrails.Findings)
		}
		for _, count := range []int{21, 20} {
			fixes := []tmplInstallFix{func(tree map[string]string) { tmplInstallRepair(tree, count) }}
			if count == 21 {
				fixes = append(fixes, func(tree map[string]string) { tmplInstallRepair(tree, 20) })
			}
			run := desk.occur(ctx, t, guardrails, sidecar.ProgramScheduleCompleted, fixes...)
			if len(run.requests) != len(fixes) || strings.Count(run.requests[0].Failure, "is not checked") != 20 || count == 21 && !strings.Contains(run.requests[1].Failure, "fix between one and twenty findings") {
				t.Fatalf("the agent was asked %d times of %d", len(run.requests), len(fixes))
			}
			if review := run.reviews[0]; review.Fixed != 20 || review.Left != 1 || len(review.Findings) != 21 || strings.Count(review.Candidate["api/user.go"], "\n\tos.Remove(") != 1 {
				t.Fatalf("the run kept %d fixes and left %d of %d findings", review.Fixed, review.Left, len(review.Findings))
			}
		}
		branches, err := desk.host.git.Branches(ctx, tmplInstallApi)
		if err != nil {
			t.Fatal(err)
		}
		if pulls, err := desk.host.git.Pulls(tmplInstallApi); err != nil || len(pulls) != 1 || len(branches) != 2 {
			t.Fatalf("two runs left %d pull requests and %d branches: %v", len(pulls), len(branches), err)
		}
	})
}
