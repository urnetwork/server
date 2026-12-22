//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-14: the dead-code sweep.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-14's finders and its Also: knip's export, the function deadcode lists although it exits 0, and the call go fix
// would rewrite are findings the install records and deletes nothing for, a pull request sees them as notes, and once
// Dana applies go fix's own rewrite a second run has nothing to change. No finder is an OpenRewrite recipe.
func TestE2eUserTmpl14Finders(t *testing.T) {
	private := map[string]string{"export": "legacyCart", "function": "traceHook", "source": "runtime/trace.hook"}
	runTmplCi(t, "TMPL-14 finders", private, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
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

// The unused exports of knip's report, or the functions of deadcode's, by name.
func tmpl14Dead(report string) (map[string]bool, error) {
	names := map[string]bool{}
	if strings.HasPrefix(report, "{") {
		var knip struct {
			Issues []struct{ Exports []struct{ Name string } }
		}
		if err := json.Unmarshal([]byte(report), &knip); err != nil {
			return nil, err
		}
		for _, file := range knip.Issues {
			for _, export := range file.Exports {
				names[export.Name] = true
			}
		}
		return names, nil
	}
	var packages []struct{ Funcs []struct{ Name string } }
	if err := json.Unmarshal([]byte(report), &packages); err != nil {
		return nil, err
	}
	for _, one := range packages {
		for _, function := range one.Funcs {
			names[function.Name] = true
		}
	}
	return names, nil
}

// What the worker measures of each name the work removed: whether a flag it was behind is gone since flags, the flags
// of last month, whether its own code calls it deprecated or a linker directive enters it, and whether the work still
// names it, builds, and leaves the finder nothing new.
func tmpl14Removals(ctx context.Context, worker *tmplWeeklyWorker, flags string, finder string, command ...string) ([]sidecar.ProgramTemplateSweepEvidence, error) {
	dead := []map[string]bool{}
	for _, tree := range []map[string]string{worker.base, worker.candidate} {
		report, _, err := worker.tool(ctx, tree, finder, nil, command...)
		if err != nil {
			return nil, err
		}
		names, err := tmpl14Dead(report)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: %s", finder, err, report)
		}
		dead = append(dead, names)
	}
	results, err := worker.tests(ctx, worker.candidate, nil)
	if err != nil {
		return nil, err
	}
	built := !slices.Contains(slices.Collect(maps.Values(results)), false)
	clean := !slices.ContainsFunc(slices.Collect(maps.Keys(dead[1])), func(name string) bool { return !dead[0][name] })
	evidence := []sidecar.ProgramTemplateSweepEvidence{}
	for _, name := range slices.Sorted(maps.Keys(dead[0])) {
		if dead[1][name] {
			continue
		}
		removal := sidecar.ProgramTemplateSweepEvidence{Referenced: worker.names(name), BuildPassed: built, SecondSweepClean: clean, Formatted: worker.formatted()}
		for path, text := range worker.base {
			for i, line := range strings.Split(text, "\n") {
				if flag := regexp.MustCompile(`\b` + name + `\b.*// behind the flag (\S+)$`).FindStringSubmatch(line); flag != nil {
					quoted := strconv.Quote(flag[1])
					removal.RemovedFlag = strings.Contains(flags, quoted) && !strings.Contains(worker.base["flags.json"], quoted)
				}
				if strings.HasPrefix(line, "//go:linkname "+name+" ") {
					removal.ExternalEntry = true
				}
				if !strings.HasPrefix(line, "func "+name+"(") {
					continue
				}
				comment := strings.Join(strings.Split(text, "\n")[:i], "\n")
				removal.DeprecatedWithNoCallers = strings.Contains(comment, "// Deprecated: ")
				if removal.Public = path != "main.go" && 'A' <= name[0] && name[0] <= 'Z'; removal.Public {
					// a function other modules may call is gone, which their build would tell them
					removal.ApiChecked, removal.Breaking = true, true
				}
			}
		}
		evidence = append(evidence, removal)
	}
	return evidence, nil
}

// TMPL-14's weekly run, as far as it goes in private. knip's word is not enough: of two unused exports the run takes the
// removal of the one whose flag is gone, and leaves the other. Of two functions deadcode lists, one is entered by the
// linker and stays, and removing the public one would break its callers, so only go fix's rewrite is done.
func TestE2eUserTmpl14Weekly(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-14 weekly", 2)
	repositories := []string{"acme/web", "acme/api"}
	const (
		version = "export const cartVersion = 3\n"
		hook    = "package main\n\nimport _ \"unsafe\"\n\n// Called by the runtime's tracer alone.\n//\n//go:linkname traceHook runtime/trace.hook\nfunc traceHook() {}\n"
		legacy  = "package main\n\n// Deprecated: use Read.\nfunc ReadLegacy() []byte {\n\treturn nil\n}\n"
		read    = "package main\n\nimport (\n\t\"io\"\n\t\"io/ioutil\"\n)\n\nfunc Read(body io.Reader) []byte {\n\tdata, _ := ioutil.ReadAll(body)\n\treturn data\n}\n"
		flags   = "{\"legacy-cart\": true, \"new-total\": true}\n"
	)
	rewritten := strings.NewReplacer("\t\"io/ioutil\"\n", "", "ioutil.ReadAll(", "io.ReadAll(").Replace(read)
	withTmplWeeklyWorld(t, "dana-sweep", map[string]map[string]string{
		"web": {"package.json": "{\"name\":\"web\"}\n", "flags.json": flags, "src/version.ts": version,
			"src/flags.ts": "export const legacyCart = true // behind the flag legacy-cart\nexport const total = 1\n",
			"src/cart.ts":  "import { total } from './flags'\nconsole.log(total)\n", "src/cart.test.ts": "import './cart'\ntest('adds up', () => {})\n"},
		"api": {"go.mod": "module api.example\n\ngo 1.27\n", "main.go": "package main\n\nimport \"os\"\n\nfunc main() {\n\tos.Stdout.Write(Read(os.Stdin))\n}\n",
			"read.go": read, "hook.go": hook, "legacy.go": legacy,
			"read_test.go": "package main\n\nimport \"testing\"\n\nfunc TestRead(t *testing.T) {\n\tif len(Read(t.Input())) != 0 {\n\t\tt.Fatal(\"read more than there is\")\n\t}\n}\n"},
	}, func(ctx context.Context, t testing.TB, world *tmplWeeklyWorld) {
		programs := map[string]sidecar.Id{}
		for repository, findings := range map[string]int{"acme/web": 2, "acme/api": 3} {
			result, _ := world.install(ctx, t, "dead-code", repository)
			if result.Findings != findings {
				t.Fatalf("the first run on %s found %d, want %d", repository, result.Findings, findings)
			}
			programs[repository] = result.Program
		}
		// the cart's flag went for good
		world.commit(ctx, t, "acme/web", "Remove the legacy cart's flag", map[string]string{"flags.json": "{\"new-total\": true}\n"})
		qualification.checkpoint(t, world.World)

		web := world.work("acme/web", &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["src/flags.ts"] = "export const total = 1\n"
			delete(tree, "src/version.ts")
			if attempt != 1 {
				tree["src/version.ts"] = version
			}
		}, measure: func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
			removals, err := tmpl14Removals(ctx, worker, flags, "knip", "knip", "--reporter", "json")
			return sidecar.ProgramTemplateFinishEvidence{Deletions: removals}, err
		}})
		api := world.work("acme/api", &tmplWeeklyJob{fix: func(attempt int, tree map[string]string) {
			tree["read.go"], tree["hook.go"], tree["legacy.go"] = rewritten, hook, legacy
			switch attempt {
			case 1:
				delete(tree, "hook.go")
			case 2:
				delete(tree, "legacy.go")
			}
		}, measure: func(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
			removals, err := tmpl14Removals(ctx, worker, "", "deadcode", "deadcode", "-json", "./...")
			if err != nil {
				return sidecar.ProgramTemplateFinishEvidence{}, err
			}
			// go fix again, over its own rewrite
			again, exit, err := worker.tool(ctx, worker.candidate, "go fix", nil, "go", "fix", "-diff", "./...")
			if err != nil {
				return sidecar.ProgramTemplateFinishEvidence{}, err
			}
			results, err := worker.tests(ctx, worker.candidate, nil)
			if err != nil {
				return sidecar.ProgramTemplateFinishEvidence{}, err
			}
			rewrite := sidecar.ProgramTemplateSweepEvidence{Codemod: true, DeprecatedWithNoCallers: !worker.names("ioutil"), BuildPassed: results["api.example/./TestRead"],
				SecondSweepClean: true, SecondRunUnchanged: exit == 0 && strings.TrimSpace(again) == "", Formatted: worker.formatted()}
			return sidecar.ProgramTemplateFinishEvidence{Deletions: append(removals, rewrite)}, nil
		}})
		world.monday(ctx, t, repositories, 2)
		for _, repository := range repositories {
			world.awaitOutcome(ctx, t, programs[repository], sidecar.ProgramScheduleCompleted)
		}

		requireTmplTold(t, web, []string{"legacyCart", "cartVersion"}, "leave in place and ask the owner")
		review, changed := world.keptOf(ctx, t, "acme/web", 0)
		if review.Attempts != 2 || review.Fixed != 1 || review.Left != 1 || !maps.Equal(changed, map[string]string{"src/flags.ts": "export const total = 1\n"}) {
			t.Fatalf("Monday kept %d attempts, %d fixed, %d left and %q of the web's", review.Attempts, review.Fixed, review.Left, changed)
		}
		requireTmplTold(t, api, []string{"traceHook", "ReadLegacy", "ioutil.ReadAll("}, "leave in place and ask the owner", "propose deprecation instead of removal")
		if review, changed = world.keptOf(ctx, t, "acme/api", 0); review.Attempts != 3 || review.Fixed != 1 || review.Left != 2 || !maps.Equal(changed, map[string]string{"read.go": rewritten}) {
			t.Fatalf("Monday kept %d attempts, %d fixed, %d left and %q of the API's", review.Attempts, review.Fixed, review.Left, changed)
		}
		for repository, lines := range map[string][]string{
			"acme/web": {"TypeScript and JavaScript/knip  findings  1 fixed, 1 left"},
			"acme/api": {"Go/deadcode  findings  0 fixed, 2 left", "Go/go fix  findings  1 fixed, 0 left"},
		} {
			shown := world.laptop.run(t, ctx, "program", "checks", programs[repository].String())
			for _, line := range lines {
				if !strings.Contains(shown, line) {
					t.Fatalf("ur program checks lacks %q for %s:\n%s", line, repository, shown)
				}
			}
		}
		qualification.checkpoint(t, world.World)
		checkUserReviewPrivate(t, world.World, map[string]string{"export": "legacyCart", "function": "traceHook", "flag": "legacy-cart"})
		qualification.finish(t)
	})
}

// TMPL-14 whole. What a person reviews, and step 4's own check, are missing.
func TestE2eUserTmpl14(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl14Finders holds the finders of steps 1 to 3, go fix's second run and the Also, and TestE2eUserTmpl14Weekly what a run takes as a deletion, leaves for its owner or would deprecate. " +
		"Missing in the product: an implementation of sidecar.ProgramTemplateProvider, so no shipped build installs or runs a template and nothing finds a deletion's outside signal; " +
		"the pull request a finished run's kept result becomes, which would name that signal; step 2's thread to the owner; " +
		"and a cargo-semver-checks row in dead-code.json for step 4")
}
