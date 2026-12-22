//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-14: the dead-code sweep.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-14's finders and its Also: knip's export, the function deadcode lists although it exits 0, and the call go fix
// would rewrite are findings the install records and deletes nothing for, a pull request sees them as notes, and once
// Dana applies go fix's own rewrite a second run has nothing to change. No finder is an OpenRewrite recipe.
func TestE2eUserTmpl14Finders(t *testing.T) {
	runTmplCi(t, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
		shell := world.shell()
		sources := map[string]map[string]string{
			"web": {
				"package.json":     "{\"name\":\"web\"}\n",
				"src/flags.ts":     "export const legacyCart = true\nexport const total = 1\n",
				"src/cart.ts":      "import { total } from './flags'\nconsole.log(total)\n",
				"src/cart.test.ts": "import './cart'\ntest('adds up', () => {})\n",
				"docs/labels.md":   "The labels.\n",
			},
			"api": {
				"go.mod":         "module api.example\n\ngo 1.27\n",
				"main.go":        "package main\n\nimport \"os\"\n\nfunc main() {\n\tos.Stdout.Write(Read(os.Stdin))\n}\n",
				"read.go":        "package main\n\nimport (\n\t\"io\"\n\t\"io/ioutil\"\n)\n\nfunc Read(body io.Reader) []byte {\n\tdata, _ := ioutil.ReadAll(body)\n\treturn data\n}\n",
				"hook.go":        "package main\n\nimport _ \"unsafe\"\n\n// Called by the runtime's tracer alone.\n//\n//go:linkname traceHook runtime/trace.hook\nfunc traceHook() {}\n",
				"docs/labels.md": "The labels.\n",
			},
		}
		baselines := map[string]map[string]int{"web": {"knip": 1}, "api": {"deadcode": 1, "go fix": 1}}
		repositories := map[string]string{}
		for _, name := range []string{"web", "api"} {
			repository := world.addRepository(ctx, name, sources[name], nil)
			repositories[name] = repository
			world.git.ScriptCi(repository, "checks", shell)
			preview := world.desk.run(t, ctx, "program", "new", "--template=dead-code", "--repo="+repository, "--dry-run")
			if lower := strings.ToLower(preview); strings.Contains(lower, "openrewrite") || strings.Contains(lower, "rewrite-") {
				t.Fatalf("the sweep would run an OpenRewrite recipe:\n%s", preview)
			}
			result := world.install(ctx, "dead-code", repository)
			world.merge(ctx, repository, result.Branch)
			files, err := world.git.Files(ctx, repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range sources[name] {
				if files[path] != content {
					t.Fatalf("installing the sweep changed %s to %q", path, files[path])
				}
			}
			var baseline map[string][]string
			if err := json.Unmarshal([]byte(files[".ur/dead-code/baseline.json"]), &baseline); err != nil {
				t.Fatal(err)
			}
			total := 0
			for tool, count := range baselines[name] {
				total += count
				if len(baseline[tool]) != count {
					t.Fatalf("%s's baseline on %s holds %q", tool, repository, baseline[tool])
				}
			}
			if result.Findings != total {
				t.Fatalf("the first run on %s found %d, want %d", repository, result.Findings, total)
			}
			text := strings.Join(slices.Concat(baseline["knip"], baseline["deadcode"], baseline["go fix"]), "\n")
			for _, dead := range map[string][]string{"web": {"src/flags.ts", "legacyCart"}, "api": {"hook.go", "traceHook", "read.go", "+\tdata, _ := io.ReadAll(body)"}}[name] {
				if !strings.Contains(text, dead) {
					t.Fatalf("the baseline of %s lacks %q:\n%s", repository, dead, text)
				}
			}
		}
		if ran := world.enclave.commands("dead-code"); !slices.Equal(ran, []string{"knip --reporter json", "deadcode -json ./...", "go fix -diff ./..."}) {
			t.Fatalf("the finders ran as %q", ran)
		}

		// a change beside them is not held by what was dead before it
		api := repositories["api"]
		pull, jobs := world.change(ctx, api, "labels", map[string]string{"docs/labels.md": "The labels, sorted.\n"})
		checks := jobs["checks"]
		if checks == nil || checks.Conclusion != computetest.FakeGitCiSuccess || !slices.Equal(tmplCiNotes(checks, "notice"), []string{"It found something. It holds nothing until you set it to."}) || !world.takes(ctx, pull) {
			t.Fatalf("a change to the labels shows %+v", checks)
		}
		// step 3's rewrite, as go fix printed it, and its second run
		fixed := strings.NewReplacer("\t\"io/ioutil\"\n", "", "ioutil.ReadAll(", "io.ReadAll(").Replace(sources["api"]["read.go"])
		pull, jobs = world.change(ctx, api, "ioutil", map[string]string{"read.go": fixed})
		if checks = jobs["checks"]; checks.Conclusion != computetest.FakeGitCiSuccess || len(checks.Annotations) != 0 || !world.takes(ctx, pull) {
			t.Fatalf("go fix's second run shows %+v", checks)
		}

		// the sweep lists the export for Dana at her terminal without a run to report, and says so
		var view sidecar.ProgramTemplateChecksView
		world.enclave.checks = func(scope sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateCheckEvidence {
			return &sidecar.ProgramTemplateCheckEvidence{Scope: scope}
		}
		receipt := world.enclave.receiptFor(api)
		raw, err := world.desk.app.Programs().TemplateChecks(receipt.Program.String())
		if view = *userReviewJson[sidecar.ProgramTemplateChecksView](t, raw, err); len(view.Rows) < 3 || view.Open != nil || view.Changes != nil {
			t.Fatalf("the sweep's checks before its first weekly run: %s", raw)
		}
		for _, row := range view.Rows {
			if row.State != "unavailable" || row.Fixed != 0 || row.Left != 0 {
				t.Fatalf("a check that never ran shows %+v", row)
			}
		}
	})
}

// TMPL-14 whole. Every step is what the weekly run does with a finding.
func TestE2eUserTmpl14(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl14Finders holds the finders of steps 1 to 3, go fix's second run and the Also. Missing in the product: " +
		"the enclave's worker and host of a template's schedule (sidecar.ProgramTemplateProvider has no implementation, and only cmd_daemon.go calls HostLocalProgramSchedules), " +
		"so no deletion with its outside signal; the pull request a run's kept review becomes; step 2's thread to the owner; " +
		"and a cargo-semver-checks row in dead-code.json for step 4")
}
