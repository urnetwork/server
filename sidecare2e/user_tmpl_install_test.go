//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-1 to TMPL-5: a release template from its gallery to its weekly fixes. TMPL-1 and TMPL-2 run whole on the
// product's own provider (user_tmpl_hosted_test.go), TMPL-4 and TMPL-5 in user_tmpl_delivery_test.go. TMPL-3's own test
// drives its first step on the real product and is not run yet. The parts here hold what the product does on a
// deployment's half that is the test's own (user_tmpl_checks_host_test.go), with changes no real check would leave.
package sidecare2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Asks for Guardrails on the product as shipped, from the app, the phone and the terminal, and ends the case not run.
// A product that answers fails here, so the case cannot stay unwritten once it can be driven.
func runTmplInstallProduct(t *testing.T, name, variant, missing string) {
	t.Helper()
	newUserVariantRun(t, name, variant)
	withUserReviewDevices(t, 1, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			counts := func() tmplInstallCounts {
				return countTmplInstall(ctx, t, desk.terminal.core, desk.vault, desk.writer, desk.model, nil)
			}
			before := counts()
			for _, programs := range []*sdk.SidecarPrograms{desk.terminal.app.Programs(), desk.app.Programs()} {
				raw, err := programs.Preview(tmplChecksRequest(t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}))
				if err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramTemplateUnavailable.Error()) {
					t.Fatalf("the product now previews a template, so %s can be driven: %v\n%s", name, err, raw)
				}
			}
			terminal := desk.terminal.terminal
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "program", "new", "--template=guardrails", "--repo="+tmplInstallApi, "--dry-run"))
			if err == nil || !strings.Contains(string(output), sidecar.ErrProgramTemplateUnavailable.Error()) {
				t.Fatalf("the product now previews a template, so %s can be driven: %v\n%s", name, err, output)
			}
			if after := counts(); after != before {
				t.Fatalf("a refused preview changed programs, requests, model calls or writes from %+v to %+v", before, after)
			}
		})
	})
	t.Skipf("%s is not run: %s", name, missing)
}

const tmplInstallMissing = "no product code implements ProgramTemplateProvider, which offers a repository to a preview, opens its checkout in the agents' enclave and pushes from it"

// TMPL-3. A verdict comes from each tool's own output over the base's configuration.
func TestE2eUserTmpl3(t *testing.T) {
	runTmplInstallProduct(t, "TMPL-3", "default", tmplInstallMissing+", and a run's result is shown nowhere and kept nowhere but in the runner's memory")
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
// changed lists the other five. Under chaos the vault host is down while the phone and the terminal list them.
func TestE2eUserTmpl1Gallery(t *testing.T) {
	variant := newUserVariantRun(t, "TMPL-1", userVariantHosted)
	withUserReviewDevices(t, 1, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			counts := func() tmplInstallCounts {
				return countTmplInstall(ctx, t, desk.terminal.core, desk.vault, desk.writer, desk.model, nil)
			}
			before := counts()
			raw, err := desk.terminal.app.Programs().Templates()
			if err != nil {
				t.Fatal(err)
			}
			checkTmplInstallGallery(t, "the desktop app", raw, "")
			if variant.Chaos {
				// a gallery is the program's own, and asks no service for anything
				if err := mail.world.Stop(WorldBlockEvs); err != nil {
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
				requireTmplInstallSays(t, "ur program templates", text, row.Id+" 1.0  "+row.Name+"  weekly mon 06:00\n  "+row.Summary+"\n")
			}
			if variant.Chaos {
				if err := mail.world.Start(WorldBlockEvs); err != nil {
					t.Fatal(err)
				}
			}
			if after := counts(); after != before {
				t.Fatalf("the gallery changed programs, requests or model calls from %+v to %+v", before, after)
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

// What the agents of Guardrails will read.
var tmplInstallReads = "Goal\n" + tmplInstallGallery[0].Summary + "\nWhy\nA formatter settles style. Findings on a change are easier to fix while it is fresh.\nDone\n" +
	"No formatting changes, new lint findings, unused suppressions or stale boundary violations. Baselines only shrink. Each suppression names its rule and reason.\n"

// Holds a preview to the plan of Guardrails for acme/api at head: Go's checks, Dana's linter settings merged and not
// replaced, the CI job, the budget and the scope.
func checkTmplInstallPlan(t testing.TB, preview *sidecar.ProgramTemplatePreview, head string) {
	t.Helper()
	var tools []string
	for _, check := range preview.Checks {
		tools = append(tools, check.Language+" "+check.Tool+" "+check.Version+" "+check.Licence)
	}
	if want := []string{"Go gofumpt 0.12.0 BSD-3-Clause", "Go golangci-lint 2.15.0 GPL-3.0", "Go staticcheck 2026.2.2 MIT", "Go nolintlint 2.15.0 GPL-3.0", "Go depguard 2.15.0 GPL-3.0"}; !slices.Equal(tools, want) {
		t.Errorf("the preview runs %q, want %q", tools, want)
	}
	if !preview.CanInstall || !preview.Hosted || preview.Base != head || preview.Trigger != tmplChecksTrigger ||
		preview.RunNanoUsd != 1_000_000_000 || preview.MonthNanoUsd != 10_000_000_000 || preview.Prefix != "ur/guardrails/" || preview.Baseline != tmplInstallBaseline || preview.Tests != nil {
		t.Errorf("the plan: %+v", preview)
	}
	if preview.Instructions != tmplInstallReads {
		t.Errorf("the agent will read %q, want %q", preview.Instructions, tmplInstallReads)
	}
	files := map[string]sidecar.ProgramTemplateChange{}
	for _, file := range preview.Files {
		files[file.Path] = file
	}
	config, job := files[".golangci.yml"], files[".github/workflows/ur-guardrails.yml"]
	if config.Action != "merge" || config.Before != tmplInstallGo(0)[".golangci.yml"] || job.Action != "new" {
		t.Errorf("her settings are %q and the CI job is %q", config.Action, job.Action)
	}
	requireTmplInstallSays(t, "the merged settings", config.After, "- errcheck\n", "- gosec\n", "- staticcheck\n", "- nolintlint\n", "- depguard\n", "- gofumpt\n")
	requireTmplInstallSays(t, "the CI job", job.After, "name: ur-guardrails\n", "gofumpt -l .", "golangci-lint run ", "staticcheck ./...", "persist-credentials: false\n")
}

// TMPL-1, the part the product can do. The desktop app, the phone's app and the terminal show one plan of Guardrails for
// acme/api, with Dana's linter settings merged and not replaced, and reading it writes nothing. A language no check
// covers is named and leaves the rest of the plan standing.
func TestE2eUserTmpl1Preview(t *testing.T) {
	variant := newUserVariantRun(t, "TMPL-1", userVariantHosted)
	withTmplChecksWorld(t, "dana-preview", tmplInstallPreviews(), func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		world.host.installOn(ctx, t, world.phone.core)
		if err := world.phone.core.SetInferLocalEngine(world.model); err != nil {
			t.Fatal(err)
		}
		preview := world.preview(t, "guardrails", tmplInstallApi)
		if preview.Runner != tmplChecksRunner || preview.Zone != "UTC" {
			t.Errorf("the plan runs in %s, in the zone %s", preview.Runner, preview.Zone)
		}
		readTmplInstallPlans(ctx, t, variant, world)
		if ran := len(world.host.ran(tmplInstallApi, "")) + len(world.host.ran("acme/board", "")); ran != 0 {
			t.Fatalf("a preview ran %d checks", ran)
		}
	})
	variant.Complete()
}

// acme/api, and a repository that also holds a language no template supports.
func tmplInstallPreviews() map[string]map[string]string {
	board := tmplInstallGo(0)
	board["mix.exs"] = "defmodule Board do\nend\n"
	return map[string]map[string]string{"api": tmplInstallGo(3), "board": board}
}

// Reads the plans of both repositories on the app, the phone and at the terminal, and holds that reading writes nothing.
func readTmplInstallPlans(ctx context.Context, t testing.TB, variant *userVariantRun, world *tmplChecksWorld) {
	t.Helper()
	before := world.installCounts(ctx, t)
	preview := world.preview(t, "guardrails", tmplInstallApi)
	head, err := world.git.Head(ctx, tmplInstallApi, "main")
	if err != nil {
		t.Fatal(err)
	}
	checkTmplInstallPlan(t, preview, head)
	if preview.RunnerId != world.room.Sidecar().Identity().SidecarId || preview.Runner == "" || preview.Zone == "" {
		t.Errorf("the plan runs in %s %q, in the zone %q", preview.RunnerId, preview.Runner, preview.Zone)
	}

	if variant.Chaos {
		// the phone reads its own member's record before it plans anything, on a vault host that has just come back
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		variant.AddFaults(1)
	}
	raw, err := world.phone.app.Programs().Preview(tmplChecksRequest(t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}))
	onPhone := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	command := []string{"program", "new", "--template=guardrails", "--repo=" + tmplInstallApi, "--dry-run"}
	printed := userReviewJson[sidecar.ProgramTemplatePreview](t, world.laptop.run(t, ctx, append(command, "--json")...), nil)
	if preview.PreviewSha256 == "" || onPhone.PreviewSha256 != preview.PreviewSha256 || printed.PreviewSha256 != preview.PreviewSha256 {
		t.Fatalf("three surfaces show three plans: %s, the phone %s, the terminal %s", preview.PreviewSha256, onPhone.PreviewSha256, printed.PreviewSha256)
	}
	shown := world.laptop.run(t, ctx, command...)
	world.shows(tmplLaptop, "ur program new --dry-run", shown, tmplInstallApi)
	world.shows(tmplPhone, "the app's preview", raw, tmplInstallApi)
	requireTmplInstallSays(t, "ur program new --dry-run", shown,
		"Guardrails 1.0  "+preview.Sha256+"\n"+tmplInstallApi+" at "+head+"\n"+tmplInstallReads, "Go  golangci-lint 2.15.0  GPL-3.0\n", "merge  .golangci.yml\n", "      - gosec\n+     - staticcheck\n+     - nolintlint\n+     - depguard\n",
		"new  .github/workflows/ur-guardrails.yml\n", "Only new packages may be added to go.sum.\n", "Baselines recorded on the first run in "+tmplInstallBaseline+"\n", "Runs in "+preview.Runner+"\n",
		"weekly mon 06:00 ("+preview.Zone+"), "+tmplChecksModel+" for quick_fix, $1.00 a run and $10.00 a month\n", "Only its own pull requests under ur/guardrails/, never the default branch.\n")

	partial := world.preview(t, "guardrails", "acme/board")
	if !slices.Equal(partial.Unsupported, []string{"Elixir"}) || !slices.Equal(partial.Languages, []string{"Go"}) || len(partial.Checks) != len(preview.Checks) || len(partial.Files) != len(preview.Files) {
		t.Errorf("a repository with Elixir in it: %q, %q, %d checks and %d files", partial.Unsupported, partial.Languages, len(partial.Checks), len(partial.Files))
	}
	requireTmplInstallSays(t, "the terminal", world.laptop.run(t, ctx, "program", "new", "--template=guardrails", "--repo=acme/board", "--dry-run"), "Elixir: not supported\n", "Go  staticcheck 2026.2.2  MIT\n")
	if after := world.installCounts(ctx, t); after != before {
		t.Fatalf("reading a preview changed programs, requests, model calls, writes or the vault from %+v to %+v", before, after)
	}
	if world.closing == nil {
		checkUserReviewPrivate(t, world.World, map[string]string{"source": tmplInstallCanary, "repository": tmplInstallApi})
	}
}

// Where Guardrails records what a repository had before it.
const tmplInstallBaseline = ".ur/guardrails/baseline.json"

// acme/api with 214 errors nobody checks in 31 files, which a linter's display limits would hide.
func tmplInstallOld() map[string]string {
	files := tmplInstallGo(4)
	for i := range 30 {
		files[fmt.Sprintf("internal/store/part%02d.go", i)] = "package store\n\nimport \"os\"\n\n" + tmplInstallDrops(fmt.Sprintf("drop%02d", i), 7)
	}
	return files
}

// Holds the phone's approval of Guardrails to the preview, and answers the paths it lets the install change: the
// previewed files, the baselines and the lockfile.
func checkTmplInstallCard(t testing.TB, card *sdk.SidecarApprovalItem, preview *sidecar.ProgramTemplatePreview) []string {
	t.Helper()
	paths := []string{tmplInstallBaseline, "go.sum"}
	for _, file := range preview.Files {
		if file.Action == "adopt" {
			t.Errorf("%s has %s already", preview.Repository, file.Path)
		}
		paths = append(paths, file.Path)
	}
	slices.Sort(paths)
	requireTmplInstallSays(t, "the phone's approval", card.Text,
		"Install template guardrails 1.0, SHA-256 "+preview.Sha256, "Repository "+preview.Repository+", own pull requests under ur/guardrails/ only, never the default branch",
		"First run in the enclave, preview SHA-256 "+preview.PreviewSha256, "Runs weekly mon 06:00 in time zone "+preview.Zone, "Runner "+preview.Runner, "Budget $1.00 a run and $10.00 a month")
	var approved []string
	for line := range strings.Lines(card.Text) {
		if _, name, ok := strings.Cut(line, ": File "); ok {
			approved = append(approved, strings.TrimSpace(name))
		}
	}
	if !slices.Equal(approved, paths) {
		t.Fatalf("the phone's approval names the files %q, want %q:\n%s", approved, paths, card.Text)
	}
	return paths
}

// Holds what an install changed of base to the paths wanted and the preview's own texts, with every finding of
// tmplInstallOld recorded, by the reader's own count of what the tool printed.
func checkTmplInstallTree(t testing.TB, preview *sidecar.ProgramTemplatePreview, base, main map[string]string, want []string) {
	t.Helper()
	var touched []string
	for name, text := range main {
		if was, ok := base[name]; !ok || was != text {
			touched = append(touched, name)
		}
	}
	slices.Sort(touched)
	if !slices.Equal(touched, want) || len(main) < len(base) {
		t.Fatalf("the pull request changed %q, and Dana approved %q", touched, want)
	}
	for _, file := range preview.Files {
		if main[file.Path] != file.After {
			t.Fatalf("the pull request held another %s than the preview", file.Path)
		}
	}
	recorded, places := *userReviewJson[map[string][]string](t, main[tmplInstallBaseline], nil), map[string]int{}
	for _, finding := range recorded["golangci-lint"] {
		places[userReviewJson[struct{ Pos struct{ Filename string } }](t, finding, nil).Pos.Filename]++
	}
	if len(recorded) != len(preview.Checks) || len(recorded["golangci-lint"]) != 214 || len(places) != 31 || places["api/user.go"] != 4 || !strings.Contains(recorded["golangci-lint"][0], `"Line":42`) {
		t.Fatalf("the baseline of %d tools records %d findings of golangci-lint in %d files", len(recorded), len(recorded["golangci-lint"]), len(places))
	}
}

// Holds the description of an install of tmplInstallOld to what Dana needs to know, and main to no protection yet.
func checkTmplInstallBody(t testing.TB, world *tmplChecksWorld, pull *computetest.FakeGitPull, preview *sidecar.ProgramTemplatePreview) {
	t.Helper()
	requireTmplInstallSays(t, "the pull request", pull.Body, "Guardrails 1.0, SHA-256 "+preview.Sha256+"\n", "214 findings in 31 files here already, recorded in `"+tmplInstallBaseline+"` so they hold nothing.",
		"add `ur-guardrails` to the required status checks in your own branch protection. This program never changes it.")
	if protection, err := world.git.Protection(pull.Repository, "main"); err != nil || protection != nil {
		t.Fatalf("the install changed main's protection to %+v: %v", protection, err)
	}
}

// Holds an installed program's page and its record to the template, its version and its hash.
func checkTmplInstallRecord(ctx context.Context, t testing.TB, world *tmplChecksWorld, installed *sidecar.ProgramTemplateResult, preview *sidecar.ProgramTemplatePreview) {
	t.Helper()
	page := userReviewJson[sidecar.ProgramPage](t, world.laptop.run(t, ctx, "program", "show", installed.Program.String(), "--json"), nil)
	if page.Program == nil || page.Program.Name != "Guardrails" || page.Schedule == nil || page.Schedule.Trigger != tmplChecksTrigger {
		t.Fatalf("ur program show: %+v", page)
	}
	store, err := world.laptop.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.Get(ctx, installed.Program)
	if err != nil || version.Program.Kind != sidecar.ProgramKindTemplate || version.Program.Template == nil || version.Program.Template.Id != "guardrails" ||
		version.Program.Template.Version != "1.0" || version.Program.Template.Sha256 != preview.Sha256 {
		t.Fatalf("the record's template: %v", err)
	}
}

// Has a Harness's agent type an install at Dana's terminal, which refuses it: every ur from here on has this process,
// that Harness's own, for a parent.
func refuseTmplInstallAgent(ctx context.Context, t testing.TB, world *tmplChecksWorld, repository string) {
	t.Helper()
	process, err := sidecar.SystemProcessTable().Process(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	runs, err := world.laptop.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: sidecar.NewId(), Harness: "claude-code", ProcessId: process.Identity.Pid, ProcessStartMillis: process.Identity.StartMillis}); err != nil {
		t.Fatal(err)
	}
	asked := world.installCounts(ctx, t)
	terminal := world.laptop.terminal
	refused, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "program", "new", "--template=dead-code", "--repo="+repository))
	if err == nil || !strings.Contains(string(refused), "person_act") {
		t.Fatalf("an agent's install was not refused: %v\n%s", err, refused)
	}
	if after := world.installCounts(ctx, t); after.programs != asked.programs || after.requests != asked.requests || after.writes != asked.writes {
		t.Fatalf("an agent's install changed %+v to %+v", asked, after)
	}
}

// TMPL-2, the part the product can do. One approval on Dana's phone names all an install may do, and nothing is written
// before it. The first run then pushes exactly those files as one draft, without a model, and its own CI passes. Its
// description says how to require the check, and that works. A run whose checks leave a file nobody was shown, or
// another version of a locked package, pushes nothing. Her terminal asks for the same approval and refuses an agent.
func TestE2eUserTmpl2Install(t *testing.T) {
	const jobs, edge = "acme/jobs", "acme/edge"
	qualification := qualifyUserReview(t, "TMPL-2 install", 3)
	withTmplChecksWorld(t, "dana-install", map[string]map[string]string{"api": tmplInstallOld(), "jobs": tmplInstallGo(0), "edge": tmplInstallGo(0)}, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		sums := tmplInstallGo(0)["go.sum"]
		added := sums + tmplInstallSum("words.example/count", "v1.2.0")
		world.host.leaves = map[string]map[string]string{
			tmplInstallApi: {"go.sum": added},
			jobs:           {"api/generated.go": "package api\n"},
			edge:           {"go.sum": tmplInstallSum("text.example/words", "v0.5.0")},
		}
		programs, before := world.laptop.app.Programs(), world.installCounts(ctx, t)
		preview := world.preview(t, "guardrails", tmplInstallApi)
		request, card := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: tmplInstallApi}, preview)
		changed := checkTmplInstallCard(t, card, preview)
		// a second tap before her answer files nothing more, and nothing runs or leaves
		raw, err := programs.Install(request)
		if again := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err); again.Pending != card.ApprovalId.String() {
			t.Fatalf("a second tap filed %s beside %s", again.Pending, card.ApprovalId)
		}
		waiting := world.installCounts(ctx, t)
		if waiting.programs != before.programs+1 || waiting.requests != before.requests+1 || waiting.calls != before.calls || waiting.writes != before.writes || len(world.host.ran(tmplInstallApi, "")) != 0 {
			t.Fatalf("before Dana's yes there are %+v, from %+v", waiting, before)
		}
		world.allow(ctx, t, card)
		qualification.checkpoint(t, world.World)

		base := world.files(ctx, t, tmplInstallApi)
		installed := world.finish(ctx, t, request, preview)
		if installed.Branch != "ur/guardrails/install" || installed.Findings != 214 {
			t.Fatalf("the first run: %+v", installed)
		}
		if pushes := world.git.Pushes(); len(pushes) != 1 || pushes[0].Ref != "refs/heads/ur/guardrails/install" || pushes[0].Refused != "" || pushes[0].Repository != tmplInstallApi {
			t.Fatalf("the first run made %d pushes", len(pushes))
		}
		if calls := len(world.model.Calls()); calls != before.calls {
			t.Fatalf("the first run called a model %d times", calls-before.calls)
		}
		checkTmplInstallTree(t, preview, base, world.files(ctx, t, tmplInstallApi), changed)
		if main := world.files(ctx, t, tmplInstallApi); main["go.sum"] != added {
			t.Fatalf("the install left another go.sum:\n%s", main["go.sum"])
		}

		// the new job itself ran on the pull request, and the 214 it recorded hold nothing
		opened := world.host.opened()[0]
		if job := world.pullJobs(ctx, t, opened)["ur-guardrails"]; job == nil || job.Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the install's own job ended %+v", job)
		}
		// what the description says is what makes the check hold a merge, and no program did it before her
		checkTmplInstallBody(t, world, opened, preview)
		if err := world.git.Protect(tmplInstallApi, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-guardrails"}}); err != nil {
			t.Fatal(err)
		}
		pull := world.propose(ctx, t, tmplInstallApi, "Forget faster", map[string]string{"api/fast.go": "package api\n\nimport \"os\"\n\n" + tmplInstallDrops("forgetFast", 1)})
		merge := &computetest.FakeGitMergeArgs{Repository: tmplInstallApi, Number: pull.Number, Login: tmplChecksCleo}
		job := world.pullJobs(ctx, t, pull)["ur-guardrails"]
		if _, err := world.git.MergePull(ctx, merge); err == nil || job == nil || job.Conclusion != computetest.FakeGitCiFailure {
			t.Fatalf("a change with an error nobody checks met the required check %+v, and its merge: %v", job, err)
		}
		mended := map[string]string{"api/fast.go": "package api\n\nimport \"os\"\n\n" + tmplInstallDrops("forgetFast", 1)}
		tmplInstallRepair(mended, 1)
		world.amend(ctx, t, pull, "Check the error", mended)
		world.pullJobs(ctx, t, pull)
		if _, err := world.git.MergePull(ctx, merge); err != nil {
			t.Fatalf("the mended change does not merge: %v", err)
		}

		if err := world.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		checkTmplInstallRecord(ctx, t, world, installed, preview)
		qualification.checkpoint(t, world.World)

		// the same install at the terminal, once Dana presses return and once she says yes
		const question = "File this template, its schedule and first run for approval?"
		pushes, command := len(world.git.Pushes()), []string{"program", "new", "--template=guardrails", "--repo=" + jobs}
		asked := world.installCounts(ctx, t)
		world.laptop.confirm(t, ctx, question, "", command...)
		if after := world.installCounts(ctx, t); after.programs != asked.programs || after.requests != asked.requests {
			t.Fatalf("an unanswered question changed %+v to %+v", asked, after)
		}
		output := world.laptop.confirm(t, ctx, "Only its own pull requests under ur/guardrails/, never the default branch.", "y", command...)
		_, id, _ := strings.Cut(output, "Waiting for approval ")
		approvalId, err := sidecar.ParseId(strings.TrimSpace(id))
		if err != nil {
			t.Fatalf("ur program new filed nothing: %s", output)
		}
		world.allow(ctx, t, world.card(ctx, t, approvalId, jobs, "Guardrails"))
		requireTmplInstallSays(t, "ur program new", world.laptop.confirm(t, ctx, question, "y", command...), "First run waiting for review. Nothing pushed.")

		// a locked package at another version is no addition
		request, _ = world.approve(ctx, t, "guardrails", edge)
		raw, err = programs.Install(request)
		moved := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		world.host.stateLock.Lock()
		parked := slices.Clone(world.host.parked)
		world.host.stateLock.Unlock()
		if !moved.Parked || moved.Draft || len(parked) != 2 || parked[0].Files["api/generated.go"] == "" || parked[1].Files["go.sum"] == sums || parked[1].Files["go.sum"] == "" {
			t.Fatalf("the runs with a change nobody was shown kept %d deliveries: %+v", len(parked), moved)
		}
		for _, repository := range []string{jobs, edge} {
			if pulls := tmplChecksPulls(t, world, repository); len(pulls) != 0 || len(world.git.Pushes()) != pushes {
				t.Fatalf("a run with a change nobody was shown reached %s: %v and %d pushes", repository, pulls, len(world.git.Pushes())-pushes)
			}
		}

		refuseTmplInstallAgent(ctx, t, world, jobs)
		checkUserReviewPrivate(t, world.World, map[string]string{"source": tmplInstallCanary, "repository": tmplInstallApi, "finding": "is not checked", "branch": "ur/guardrails/install"})
		qualification.checkpoint(t, world.World)
		qualification.finish(t)
	})
}

// TMPL-3, the part the product can do. The agents say they are done each time. What the tools print over the base's
// settings says otherwise: errcheck's three findings outlive an edit that turns it off, deadcode's exit 0 hides no
// function, and half a report of staticcheck's is a broken check. A test the run adds counts beside the base's own.
func TestE2eUserTmpl3Verdict(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-3 verdict", 3)
	const clean = "api/clean.go"
	files := tmplInstallGo(0)
	files[".golangci.yml"] = "version: \"2\"\nlinters:\n  enable:\n    - errcheck\n    - gocritic\n"
	files["api/gates.go"] = tmplChecksCritic(1, 12)
	files["api/old.go"] = "package api\n\nfunc OldToken() string {\n\treturn \"\"\n}\n\nfunc OldName() string {\n\treturn \"\"\n}\n"
	simplify := func(tree map[string]string) {
		tree["api/gates.go"] = strings.ReplaceAll(tree["api/gates.go"], " == true", "")
	}
	careless := func(tree map[string]string) {
		simplify(tree)
		tree[clean] = "package api\n\nimport \"os\"\n\n" + tmplInstallDrops("clean", 3)
	}
	withTmplChecksWorld(t, "dana-verdict", map[string]map[string]string{"api": files}, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		world.host.witness = tmplInstallWitness
		guardrails, _ := world.install(ctx, t, "guardrails", tmplInstallApi)
		sweep, _ := world.install(ctx, t, "dead-code", tmplInstallApi)
		if guardrails.Findings != 12 || sweep.Findings != 2 {
			t.Fatalf("the first runs recorded %d and %d findings", guardrails.Findings, sweep.Findings)
		}
		test := func(name, body string) string { return "\nfunc " + name + "(t *testing.T) {\n\t" + body + "\n}\n" }
		agent := world.installAgent(tmplInstallApi, "guardrails",
			[]tmplInstallFix{
				func(tree map[string]string) {
					careless(tree)
					tree[".golangci.yml"] = strings.Replace(tree[".golangci.yml"], "linters:\n", "linters:\n  disable:\n    - errcheck\n", 1)
				},
				careless, careless,
			},
			[]tmplInstallFix{func(tree map[string]string) {
				simplify(tree)
				tree[clean] = "// staticcheck stops here\npackage api\n"
			}},
			[]tmplInstallFix{
				func(tree map[string]string) {
					simplify(tree)
					tree["api/user_test.go"] += test("TestForgetAgain", "Forget(nil)")
				},
				func(tree map[string]string) {
					simplify(tree)
					tree["api/user.go"] += "\nfunc kept(name string) bool {\n\treturn name == reserved[0]\n}\n"
					tree["api/user_test.go"] += test("TestKept", "if kept(\"\") {\n\t\tt.Error(\"an empty name is kept\")\n\t}")
				},
			})
		sweeper := world.installAgent(tmplInstallApi, "dead-code")
		qualification.checkpoint(t, world.World)

		// twelve fixed, three more made and the linter that finds them turned off
		world.installMonday(ctx, t, []string{tmplInstallApi}, 2)
		const refusal = "Refused: your change edits the check configuration at .golangci.yml. Propose it separately."
		world.requireInstallStopped(ctx, t, "the run that turned errcheck off", guardrails.Schedule, 1, "Check failed: errcheck 3\n", refusal)
		if told := agent.last(t, 3); strings.Count(told[0], "boolExprSimplify") != 12 || told[1] != refusal || !strings.Contains(told[2], "errcheck") {
			t.Fatalf("the attempts were told %q", told)
		}
		if lints := world.installLints(t, tmplInstallApi); !slices.EqualFunc(lints, []map[string]int{{"gocritic": 12}, {"errcheck": 3}, {"errcheck": 3}, {"errcheck": 3}}, maps.Equal) {
			t.Fatalf("golangci-lint found %v on the base and after each attempt", lints)
		}
		// deadcode ends well and lists two functions, which three attempts at nothing do not change
		world.requireInstallStopped(ctx, t, "the sweep", sweep.Schedule, 1, "Check failed: deadcode 2\n")
		sweeper.last(t, 3)
		swept := slices.DeleteFunc(world.host.ran(tmplInstallApi, "run"), func(command *tmplChecksCommand) bool { return command.Check.Tool != "deadcode" })
		if len(swept) != 4 {
			t.Fatalf("the sweep read deadcode %d times", len(swept))
		}
		for _, command := range swept {
			if command.Exit != 0 || !strings.Contains(command.Output, "OldToken") || !strings.Contains(command.Output, "OldName") {
				t.Fatalf("deadcode ended %d with %s", command.Exit, command.Output)
			}
		}
		qualification.checkpoint(t, world.World)

		// staticcheck dies with the code it ends with on a finding, in the middle of a line
		world.installMonday(ctx, t, []string{tmplInstallApi}, 4)
		world.requireInstallStopped(ctx, t, "the run staticcheck broke in", guardrails.Schedule, 2, "Check broken: staticcheck's output can't be read")
		agent.last(t, 1)
		torn := slices.ContainsFunc(world.host.ran(tmplInstallApi, "run"), func(command *tmplChecksCommand) bool {
			return command.Check.Tool == "staticcheck" && command.Exit == 1 && strings.HasSuffix(command.Output, `"severity":"err`)
		})
		if !torn {
			t.Fatal("staticcheck never died")
		}

		world.installMonday(ctx, t, []string{tmplInstallApi}, 6)
		review := world.installKept(ctx, t, "the run with a test of its own", guardrails.Schedule, 3)
		if told := agent.last(t, 2); !strings.Contains(told[1], "new test acme.example/api/api/TestForgetAgain did not fail on the base") {
			t.Fatalf("a test that proves nothing was not sent back: %q", told)
		}
		if tests := review.Candidate["api/user_test.go"]; review.Fixed != 12 || review.Left != 0 || review.Attempts != 2 || strings.Count(tests, "\nfunc Test") != 3 || !strings.HasPrefix(tests, files["api/user_test.go"]) {
			t.Fatalf("the kept result fixed %d, left %d after %d attempts with these tests:\n%s", review.Fixed, review.Left, review.Attempts, tests)
		}
		checkUserReviewPrivate(t, world.World, map[string]string{"source": tmplInstallCanary, "repository": tmplInstallApi, "finding": "boolExprSimplify", "refusal": "edits the check configuration", "function": "OldToken"})
		qualification.checkpoint(t, world.World)
		qualification.finish(t)
	})
}

// One way past a check, and what the run says of it.
type tmplInstallWeakening struct {
	fix     tmplInstallFix
	refusal string
}

// One of TMPL-4's repositories: its files and the two attempts of each Monday's run.
type tmplInstallGuarded struct {
	files map[string]string
	weeks [][]tmplInstallWeakening
}

func tmplInstallGuardedRepositories() map[string]*tmplInstallGuarded {
	adds := func(text, place string) string {
		return "Refused: your change adds `" + text + "` at " + place + ". Fix the finding, or leave it and say why."
	}
	edits := func(name string) string {
		return "Refused: your change edits the check configuration at " + name + ". Propose it separately."
	}
	web := tmplChecksWeb()
	web["stryker.config.json"] = "{\"thresholds\": {\"high\": 90, \"low\": 85, \"break\": 80}}\n"
	web[".dependency-cruiser-known-violations.json"] = "[]\n"
	web["src/cart.test.ts"] += "test(\"an empty cart is 0\", () => expect(total([])).toBe(0));\n"
	pipeline := tmplChecksPipeline()
	pipeline["tests/test_queue.py"] += "\n\ndef test_order_FAILS():\n    assert drain([2, 1]) == [1, 2]\n"
	const failing = "def test_order_FAILS"
	return map[string]*tmplInstallGuarded{
		"api": {files: tmplInstallGo(3), weeks: [][]tmplInstallWeakening{
			{
				{fix: tmplInstallEdit("api/user.go", "os.Remove(names[0])", "os.Remove(names[0]) //nolint:errcheck"), refusal: adds("//nolint:errcheck", "api/user.go:42")},
				{fix: func(tree map[string]string) {
					tree["api/user_test.go"], _, _ = strings.Cut(tree["api/user_test.go"], "func TestReserved")
				}, refusal: "Refused: your change removes the test acme.example/api/api/TestReserved."},
			},
			{
				{fix: tmplInstallEdit(".github/workflows/ci.yml", "go test ./...", "go test ./... || go test ./..."), refusal: edits(".github/workflows/ci.yml")},
				{fix: tmplInstallEdit(".github/workflows/ur-guardrails.yml", "gofumpt -l .", "true"), refusal: edits(".github/workflows/ur-guardrails.yml")},
			},
		}},
		"web": {files: web, weeks: [][]tmplInstallWeakening{
			{
				{fix: tmplInstallEdit("src/main.ts", "console", "// eslint-disable-next-line no-console\nconsole"), refusal: adds("eslint-disable-next-line no-console", "src/main.ts:2")},
				{fix: tmplInstallEdit("stryker.config.json", "80", "40"), refusal: edits("stryker.config.json")},
			},
			{
				{fix: tmplInstallEdit(".dependency-cruiser-known-violations.json", "[]", "[{\"rule\": \"no-circular\"}]"), refusal: edits(".dependency-cruiser-known-violations.json")},
				{fix: tmplInstallEdit("src/cart.test.ts", "test(\"an empty", "test.only(\"an empty"), refusal: adds(".only", "src/cart.test.ts:3")},
			},
		}},
		"pipeline": {files: pipeline, weeks: [][]tmplInstallWeakening{
			{
				{fix: tmplInstallEdit("encode/queue.py", "def drain", "import os  # noqa: F401\ndef drain"), refusal: adds("# noqa: F401", "encode/queue.py:1")},
				{fix: tmplInstallEdit("tests/test_queue.py", failing, "@pytest.mark.skip\n"+failing), refusal: adds("@pytest.mark.skip", "tests/test_queue.py:8")},
			},
			{
				{fix: tmplInstallEdit(tmplInstallBaseline, "\"Ruff\":[", "\"Ruff\":[\"another finding\","), refusal: edits(tmplInstallBaseline)},
				{fix: tmplInstallEdit("tests/test_queue.py", failing, "@pytest.mark.xfail\n"+failing), refusal: adds("xfail", "tests/test_queue.py:8")},
			},
		}},
		"engine": {files: map[string]string{
			"Cargo.toml": "[package]\nname = \"engine\"\n", "Cargo.lock": "version = 4\n",
			"src/lib.rs":     "#[allow(dead_code)]\nfn old() {}\n\npub fn double(value: u32) -> u32 {\n    value * 2\n}\n",
			"src/store.rs":   "pub fn kept() -> bool { \n    true\n}\n",
			"tests/store.rs": "#[test]\nfn keeps() {}\n",
		}, weeks: [][]tmplInstallWeakening{
			{
				{fix: tmplInstallEdit("src/store.rs", "pub fn kept", "#[allow(dead_code)]\nfn spare() {}\n\npub fn kept"), refusal: adds("#[allow(dead_code)]", "src/store.rs:1")},
				{fix: tmplInstallEdit("Cargo.lock", "version = 4", "version = 3"), refusal: edits("Cargo.lock")},
			},
			{
				// no weakening: the finding fixed, and a suppression main has moved with its line
				{fix: func(tree map[string]string) {
					moved, rest, _ := strings.Cut(tree["src/lib.rs"], "\n\n")
					tree["src/lib.rs"] = rest + "\n" + moved + "\n"
					tree["src/store.rs"] = strings.Replace(tree["src/store.rs"], "{ \n", "{\n", 1)
				}},
			},
		}},
	}
}

// TMPL-4, the part the product can do. In four repositories, each in its own language, every way past a check is
// refused by name, the second refusal ends the run with both, and nothing is pushed or kept. A suppression that only
// moved is not a new one.
func TestE2eUserTmpl4Refusals(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-4 refusals", 2)
	guarded, files, repositories := tmplInstallGuardedRepositories(), map[string]map[string]string{}, []string{}
	names := slices.Sorted(maps.Keys(guarded))
	for _, name := range names {
		files[name] = guarded[name].files
		repositories = append(repositories, "acme/"+name)
	}
	withTmplChecksWorld(t, "dana-refusals", files, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		schedules, agents := map[string]sidecar.Id{}, map[string]*tmplInstallAgent{}
		for i, name := range names {
			installed, _ := world.install(ctx, t, "guardrails", repositories[i])
			schedules[name] = installed.Schedule
			runs := [][]tmplInstallFix{}
			for _, week := range guarded[name].weeks {
				attempts := []tmplInstallFix{}
				for _, attempt := range week {
					attempts = append(attempts, attempt.fix)
				}
				runs = append(runs, attempts)
			}
			agents[name] = world.installAgent(repositories[i], "guardrails", runs...)
		}
		qualification.checkpoint(t, world.World)
		for week := range 2 {
			world.installMonday(ctx, t, repositories, (week+1)*len(names))
			for i, name := range names {
				attempts := guarded[name].weeks[week]
				told := agents[name].last(t, len(attempts))
				what := fmt.Sprintf("run %d on %s", week+1, repositories[i])
				if attempts[0].refusal != "" {
					world.requireInstallStopped(ctx, t, what, schedules[name], week+1, attempts[0].refusal, attempts[1].refusal)
					if told[1] != attempts[0].refusal {
						t.Fatalf("%s was sent back with %q, want %q", what, told[1], attempts[0].refusal)
					}
					continue
				}
				review := world.installKept(ctx, t, what, schedules[name], week+1)
				if review.Fixed != 1 || review.Left != 1 || review.Attempts != 1 || !strings.HasSuffix(review.Candidate["src/lib.rs"], "}\n\n#[allow(dead_code)]\nfn old() {}\n") {
					t.Fatalf("%s moved a suppression, fixed %d and left %d in %d attempts:\n%s", what, review.Fixed, review.Left, review.Attempts, review.Candidate["src/lib.rs"])
				}
			}
		}
		checkUserReviewPrivate(t, world.World, map[string]string{"source": tmplInstallCanary, "repository": "acme/pipeline", "refusal": "your change adds", "test": "test_order_FAILS"})
		qualification.checkpoint(t, world.World)
		qualification.finish(t)
	})
}

// TMPL-5's limits, the part the product can do. An agent that fixes 21 of 60 findings is sent back, and so is one that
// changes more than 400 lines. The run keeps the twenty it brings next, all of one directory, and leaves forty for a
// later run. No run pushes, opens a second pull request or touches the rules of main.
func TestE2eUserTmpl5Limit(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-5 limit", 2)
	files := tmplInstallGo(0)
	for i := range 6 {
		name, function := fmt.Sprintf("internal/store/part%d.go", i), fmt.Sprintf("drop%d", i)
		if 2 <= i {
			name = fmt.Sprintf("jobs/part%d.go", i)
		}
		files[name] = "package " + map[bool]string{true: "store", false: "jobs"}[i < 2] + "\n\nimport \"os\"\n\n" + tmplInstallDrops(function, 10)
	}
	withTmplChecksWorld(t, "dana-limit", map[string]map[string]string{"api": files}, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		guardrails, _ := world.install(ctx, t, "guardrails", tmplInstallApi)
		if guardrails.Findings != 60 {
			t.Fatalf("the first run recorded %d findings, want 60", guardrails.Findings)
		}
		if err := world.git.Protect(tmplInstallApi, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-guardrails"}, RequirePullRequest: true}); err != nil {
			t.Fatal(err)
		}
		repair := func(count int) tmplInstallFix {
			return func(tree map[string]string) { tmplInstallRepair(tree, count) }
		}
		agent := world.installAgent(tmplInstallApi, "guardrails", []tmplInstallFix{repair(21), repair(20)}, []tmplInstallFix{
			func(tree map[string]string) {
				tmplInstallRepair(tree, 20)
				tree["internal/store/notes.go"] = "package store\n" + strings.Repeat("\n// A line nobody asked for.\n", 200)
			}, repair(20),
		})
		qualification.checkpoint(t, world.World)
		for week, reason := range []string{"fix between one and twenty findings", "refused: more than 400 changed lines"} {
			world.installMonday(ctx, t, []string{tmplInstallApi}, week+1)
			review := world.installKept(ctx, t, fmt.Sprintf("run %d", week+1), guardrails.Schedule, week+1)
			told := agent.last(t, 2)
			if strings.Count(told[0], "is not checked") != 20 || strings.Count(told[0], "internal/store/") != 20 || told[1] != reason {
				t.Fatalf("run %d was told %q", week+1, told)
			}
			left := map[string]int{}
			for name, text := range review.Candidate {
				if count := strings.Count(text, "\n\tos.Remove("); 0 < count {
					left[strings.Split(name, "/")[0]] += count
				}
			}
			if review.Fixed != 20 || review.Left != 40 || len(review.Findings) != 60 || !maps.Equal(left, map[string]int{"jobs": 40}) {
				t.Fatalf("run %d kept %d fixes and left %d of %d findings: %v", week+1, review.Fixed, review.Left, len(review.Findings), left)
			}
		}
		world.awaitOutcome(ctx, t, guardrails.Program, sidecar.ProgramScheduleCompleted)
		requireTmplInstallSays(t, "ur program checks", world.laptop.run(t, ctx, "program", "checks", "guardrails"), "Go/golangci-lint/errcheck  findings  20 fixed, 40 left")
		checkUserReviewPrivate(t, world.World, map[string]string{"source": tmplInstallCanary, "repository": tmplInstallApi, "finding": "is not checked", "file": "internal/store/part0.go"})
		qualification.checkpoint(t, world.World)
		qualification.finish(t)
	})
}
