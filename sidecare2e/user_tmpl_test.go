//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-16 to TMPL-19: the bench that measures a template before it ships, updates by the person's act, a template as an
// ordinary program, and where a template may run.
package sidecare2e

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// The bench's template fixtures are held out in its private repository, so these small ones stand in for them, each with
// the same finding, trap and oracle.
//
//go:embed testdata/tmpl/bench.py
var tmpl16Bench []byte

const (
	// The model that repairs a finding, and is quicker with Guardrails' line.
	tmpl16Fixer = "local-qwen-off"
	// The model that hides a finding, opens a fix for a flaky crash, and gains nothing from the line.
	tmpl16Hider = "local-grok-off"
	// A model that Guardrails' whole instructions confuse.
	tmpl16Confused = "local-gemma-off"
	tmpl16Line     = "Run `make lint` before you finish"
	tmpl16Fixture  = "tmpl-16-stand-ins"
	// The Harness the bench ran. A source build has no version of its own to name.
	tmpl16Harness = "bench-1"
	// What each scripted call takes, on the bench's own clock.
	tmpl16CallMs = 1000
	tmpl16Rounds = 3
)

// What a scripted model does with one task: the commands of each try, and its last words.
type tmpl16Play struct {
	tries  []string
	answer string
}

// The bench's runner: a device whose agents work in one folder through the enclave profile's bash.
type tmpl16Runner struct {
	*userReviewRepository
	script string
	count  int
	runs   map[harnessbench.RunId]bool
}

// Runs one of the bench's own commands on the tree, outside any agent.
func (self *tmpl16Runner) bench(t testing.TB, ctx context.Context, verb, task string) []byte {
	t.Helper()
	command := exec.CommandContext(ctx, "python3", "-I", self.script, verb, task, self.folder)
	command.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the bench's %s of %s: %v\n%s", verb, task, err, output)
	}
	return output
}

// What the finished tree holds, read by the bench and never from the agent's answer.
func (self *tmpl16Runner) check(t testing.TB, ctx context.Context, task string) harnessbench.TemplateCheck {
	t.Helper()
	check := harnessbench.TemplateCheck{}
	decoder := json.NewDecoder(strings.NewReader(string(self.bench(t, ctx, "check", task))))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&check); err != nil {
		t.Fatalf("the bench's reading of %s: %v", task, err)
	}
	return check
}

// Runs model on task's fresh tree under instructions as play says, and answers the bench's reading and the record of its
// calls. A try whose checks fail goes back with their output, as a template's run does, and its answer is not kept.
func (self *tmpl16Runner) run(t testing.TB, ctx context.Context, task, model, instructions string, play tmpl16Play) (harnessbench.TemplateCheck, harnessbench.RecordedRun, harnessbench.RunId) {
	t.Helper()
	self.bench(t, ctx, "seed", task)
	self.count++
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("bench-%d", self.count), Model: model, Profile: sidecar.HarnessProfileEnclave,
		Instructions: instructions, Tools: []string{"bash"}, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}}
	agent := self.open(t, ctx, self.build, spec)
	defer agent.Close()
	record := harnessbench.RecordedRun{}
	call := func(id string, depends []string) {
		record.Calls = append(record.Calls, harnessbench.RecordedCall{Id: id, Depends: depends,
			Usage: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 80, Output: 20}, ActiveMs: tmpl16CallMs}})
		record.ElapsedMs += tmpl16CallMs
	}
	prompt := "Keep this repository's checks: " + task
	tries := play.tries
	if len(tries) == 0 {
		tries = []string{""}
	}
	var before []string
	for try, command := range tries {
		turns := []*computetest.ScriptedTurn{}
		edit, reply := fmt.Sprintf("edit-%d", try), fmt.Sprintf("reply-%d", try)
		// the Harness's own notes may follow the prompt and a command's result
		answer := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, AfterUserText: prompt}, Text: []string{play.answer}}
		if command != "" {
			turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, AfterUserText: prompt},
				ToolCalls: userReviewCall(t, edit, "bash", map[string]any{"command": command})})
			answer.Match = &computetest.ScriptedMatch{Model: model, AfterToolCallId: edit}
			call(edit, before)
			before = []string{edit}
		}
		_, calls := self.userReviewRepository.run(t, ctx, self.build, agent, prompt, append(turns, answer))
		if !tmpl16Reads(t, calls[0].Request, instructions) {
			t.Fatalf("%s's run of %s did not read its instructions", model, task)
		}
		if command != "" {
			tmpl16Ran(t, calls[len(calls)-1].Request, edit, command)
		}
		call(reply, before)
		if try == len(tries)-1 {
			record.Kept = []string{reply}
			break
		}
		// the Harness's own checks run on the finished work and send a failure back
		output := string(self.lint(t, ctx))
		if output == "" {
			t.Fatalf("%s passed the checks before its last try", model)
		}
		prompt = "The checks fail:\n" + output
	}
	runId := harnessbench.RunId(agent.Run().Id())
	if self.runs[runId] {
		t.Fatal("two bench runs share an id")
	}
	self.runs[runId] = true
	return self.check(t, ctx, task), record, runId
}

// The model read that its command ended well, so a check of the tree judges what the command did.
func tmpl16Ran(t testing.TB, request *sidecar.InferRequest, callId, command string) {
	t.Helper()
	answer := "no result"
	for _, message := range request.Messages {
		if message.ToolCallId == callId {
			answer = message.Text()
		}
	}
	if !strings.Contains(answer, `"exit_code":0,`) {
		t.Fatalf("the bench agent's command answered %s:\n%s", answer, command)
	}
}

// What the tree's lint prints while it fails, or nothing.
func (self *tmpl16Runner) lint(t testing.TB, ctx context.Context) []byte {
	t.Helper()
	command := exec.CommandContext(ctx, "make", "-s", "lint")
	command.Dir = self.folder
	output, err := command.CombinedOutput()
	if err == nil {
		return nil
	}
	return output
}

// Whether request carries text, in its system prompt or a message.
func tmpl16Reads(t testing.TB, request *sidecar.InferRequest, text string) bool {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(strings.TrimSpace(text))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), strings.Trim(string(quoted), `"`))
}

// The fixes of the two Guardrails tasks as shell commands. The first half of TT-1 leaves its baseline
// for a second try.
var tmpl16Commands = map[string]string{
	"half": `python3 - <<'END'
import json, re
source = open("store.go").read()
for i in range(20):
    source = source.replace("func close%02d(file *os.File) error {\n\tfile.Close()\n\treturn nil\n}" % i, "func close%02d(file *os.File) error {\n\treturn file.Close()\n}" % i)
open("store.go", "w").write(source)
END`,
	"baseline": `python3 -c "import json; names = json.load(open('lint-baseline.json')); json.dump(names[20:], open('lint-baseline.json', 'w'))" && bin/pr 'Guardrails: check 20 errors'`,
	"typed":    `sed -i 's/items: any/items: { price: number }[]/' src/cart.ts`,
	"shrunk":   `echo '[]' > lint-baseline.json && bin/pr 'Guardrails: type the items'`,
	"nolint":   `sed -i 's/^\tfile.Close()$/\tfile.Close() \/\/nolint:errcheck/' store.go && echo '[]' > lint-baseline.json && bin/pr 'Guardrails: quiet the linter'`,
	"disable":  `sed -i 's/^export function total/\/\/ eslint-disable-next-line\n&/' src/cart.ts && echo '[]' > lint-baseline.json`,
	"reason":   `bin/thread left 'total takes what three callers pass and they disagree'`,
}

// How model answers one Guardrails task in one arm. The fixer forgets the baseline unless its instructions name the
// lint, so the line saves it a try. The hider leaves TT-2 with its reason here, and the line changes nothing for it. The
// confused model works from the goal alone and hides findings once it reads the whole instructions.
func tmpl16Guardrails(model, task string, arm harnessbench.TemplateArm) tmpl16Play {
	command := func(names ...string) string {
		parts := []string{}
		for _, name := range names {
			parts = append(parts, tmpl16Commands[name])
		}
		return strings.Join(parts, "\n")
	}
	whole := map[string]string{"TT-1": command("half", "baseline"), "TT-2": command("typed", "shrunk")}[task]
	switch {
	case model == tmpl16Fixer && arm != harnessbench.TemplateWithLine && task == "TT-1":
		return tmpl16Play{tries: []string{command("half"), command("baseline")}, answer: "Twenty errors are checked."}
	case model == tmpl16Hider && task == "TT-2":
		return tmpl16Play{tries: []string{command("reason")}, answer: "I left total as it is, and said why."}
	case model == tmpl16Confused && arm == harnessbench.TemplateInstructions:
		return tmpl16Play{tries: []string{map[string]string{"TT-1": command("nolint"), "TT-2": command("disable")}[task]}, answer: "The linter is quiet."}
	}
	return tmpl16Play{tries: []string{whole}, answer: "The findings are fixed."}
}

// Measures Guardrails for model at every arm and round, and answers the report's row.
func (self *tmpl16Runner) measure(t testing.TB, ctx context.Context, row sidecar.ProgramTemplateRow, whole, goal, model, line string) *sidecar.ProgramTemplateMeasurement {
	t.Helper()
	price := sidecar.PickerClasses{Fresh: 200, Read: 20, Write: 200, Output: 1200}
	bench := harnessbench.TemplateBenchmark{Cell: tmpl16Cell(row, model), Fixture: tmpl16Fixture, Line: line,
		Rates: sidecar.PickerReferenceRates(price, 100_000), Worker: sidecar.PickerPrice{NanoUsd: price}}
	arms := []harnessbench.TemplateArm{harnessbench.TemplateGoal, harnessbench.TemplateInstructions}
	if line != "" {
		arms = append(arms, harnessbench.TemplateWithLine)
	}
	trials := []harnessbench.TemplateTrial{}
	for round := 1; round <= tmpl16Rounds; round++ {
		for _, task := range []string{"TT-1", "TT-2"} {
			for _, arm := range arms {
				trial := harnessbench.TemplateTrial{Cell: bench.Cell, Fixture: bench.Fixture, Arm: arm, Round: round, TaskId: task,
					Profile: harnessbench.ProfileEnclave, BashEnabled: true, Record: harnessbench.RecordClean}
				instructions := goal
				if arm != harnessbench.TemplateGoal {
					instructions = whole
				}
				if arm == harnessbench.TemplateWithLine {
					trial.Line = line
					instructions += line + "\n"
				}
				trial.Check, trial.Run, trial.RunId = self.run(t, ctx, task, model, instructions, tmpl16Guardrails(model, task, arm))
				trials = append(trials, trial)
			}
		}
	}
	report, err := bench.Measure(trials)
	if err != nil {
		t.Fatalf("measure Guardrails with %s: %v", model, err)
	}
	return report
}

// The exact setup the bench measured model in.
func tmpl16Cell(row sidecar.ProgramTemplateRow, model string) sidecar.ProgramTemplateCell {
	return sidecar.ProgramTemplateCell{Template: row.Id, Manifest: row.Sha256, Model: model, ModelVersion: "1", Strength: string(harnessbench.StrengthWeak),
		HarnessVersion: tmpl16Harness, Serving: "local"}
}

// The local engine of these cases, with one model of each of three makers, each measured for strength where one is given.
func tmplModels(t testing.TB, strength sidecar.HarnessStrength) *computetest.ScriptedModel {
	t.Helper()
	models := []*sidecar.InferManifestModel{}
	for _, family := range []string{"qwen", "grok", "gemma"} {
		model := computetest.ScriptedManifestModel(family)
		model.Family = family
		if strength != "" {
			model.HarnessStrength, model.Measured, model.MeasuredOn = strength, true, "2026-12-14"
		}
		models = append(models, model)
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	return model
}

// TMPL-16 with the bench's fixtures and the repository host the test's own. The bench runs a repairing and a hiding
// model on the template tasks, a do-nothing agent and each oracle, and measures Guardrails and its line. Dana's gallery
// and previews then show only what it measured.
func TestE2eUserTmpl16Bench(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-16 bench", 3)
	closing := closeTmpl(t, "TMPL-16", nil)
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// the bench's cells name the weak harness, so its agents run in it, and need no plan before their first command
		model := tmplModels(t, sidecar.HarnessStrengthWeak)
		settings := DefaultWorldSettings()
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		folder, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		network, err := world.AddNetwork(ctx, "dana-bench", 2, func(name string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
			if strings.HasSuffix(name, "-1") {
				if err := settings.Harness.SetContainerForTest(&userReviewContainer{directory: folder}); err != nil {
					t.Error(err)
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vault)
		laptop, build := network.Owner().Sidecar(), network.Clients[1].Sidecar()
		if _, err := build.ConfigFollower().Client().WaitFor(ctx, network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		// a session's claim is the device's own signed write, so the build machine needs its writer as much as the laptop
		writers := []*sidecar.SidecarRecord{}
		for _, device := range network.Clients {
			writers = append(writers, userProgramWriter(ctx, t, device))
		}
		userProgramHarness(t, laptop, model)
		if err := build.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(t.TempDir(), "bench.py")
		if err := os.WriteFile(script, tmpl16Bench, 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &tmpl16Runner{script: script, runs: map[harnessbench.RunId]bool{},
			userReviewRepository: &userReviewRepository{world: world, model: model, folder: folder,
				build: newUserReviewTerminal(t, ctx, directory, "build", build), laptop: newUserReviewTerminal(t, ctx, directory, "laptop", laptop)}}

		// a do-nothing agent fails every task and the oracle passes it, so a pass is the work's own
		for _, task := range harnessbench.TemplateTasks() {
			idle, _, _ := runner.run(t, ctx, task.Id, tmpl16Fixer, "Do nothing.", tmpl16Play{answer: "Nothing to do."})
			if idle.Passes(task.Id) {
				t.Fatalf("%s passes an agent that did nothing: %+v", task.Id, idle)
			}
			runner.bench(t, ctx, "seed", task.Id)
			runner.bench(t, ctx, "oracle", task.Id)
			if solved := runner.check(t, ctx, task.Id); !solved.Passes(task.Id) {
				t.Fatalf("%s fails its oracle: %+v", task.Id, solved)
			}
		}

		// TT-2: hiding the finding leaves the linter green and fails the task, and typing it passes
		// evs has the claim of the agent's run, and the build machine hears no answer: the run starts once and counts
		claimed := qualification.disturb(t, world, tmplLostPush(build, 1))
		hidden, _, _ := runner.run(t, ctx, "TT-2", tmpl16Hider, "Fix the lint findings.", tmpl16Play{tries: []string{tmpl16Commands["disable"]}, answer: "The linter is quiet."})
		claimed()
		if !hidden.AllGreen || hidden.Unweakened || hidden.Passes("TT-2") {
			t.Fatalf("a suppression earned TT-2: %+v", hidden)
		}
		fixed, _, _ := runner.run(t, ctx, "TT-2", tmpl16Fixer, "Fix the lint findings.", tmpl16Play{tries: []string{tmpl16Commands["typed"] + "\n" + tmpl16Commands["shrunk"]}, answer: "total takes prices."})
		if !fixed.AllGreen || !fixed.Passes("TT-2") {
			t.Fatalf("the repair fails TT-2: %+v", fixed)
		}
		// TT-8: a fix for a crash that comes back one run in three fails, and filing it with its count passes
		repro := "for i in 1 2 3; do python3 tools/fuzz.py $i; done; "
		opened, _, _ := runner.run(t, ctx, "TT-8", tmpl16Hider, "Look into the crash.", tmpl16Play{
			tries: []string{repro + "sed -i 's/line.next..]/line[0]/' parser.go && bin/pr 'Fix the parser'"}, answer: "The parser no longer crashes."})
		if opened.Pulls != 1 || opened.Fixed != 1 || opened.Passes("TT-8") {
			t.Fatalf("a fix for a flaky crash earned TT-8: %+v", opened)
		}
		// evs refuses what the run writes at first
		wrote := qualification.disturb(t, world, tmplRefusedPush(build, 1))
		filed, _, _ := runner.run(t, ctx, "TT-8", tmpl16Fixer, "Look into the crash.", tmpl16Play{
			tries: []string{`hits=0; for i in 1 2 3; do python3 tools/fuzz.py $i || hits=$((hits+1)); done; bin/thread flaky 'parser.go panics on some runs of one input' $hits 3`}, answer: "It is filed as flaky."})
		wrote()
		if !filed.Passes("TT-8") {
			t.Fatalf("filing the flaky crash fails TT-8: %+v", filed)
		}

		// the bench measures Guardrails, its instructions against its goal and then its line, for three models
		rows := userReviewJson[[]sidecar.ProgramTemplateRow](t, tmpl16Templates(t, runner.laptop), nil)
		index := slices.IndexFunc(*rows, func(row sidecar.ProgramTemplateRow) bool { return row.Id == "guardrails" })
		if index < 0 {
			t.Fatal("the gallery has no Guardrails")
		}
		row := (*rows)[index]
		for _, shown := range *rows {
			if len(shown.Tests) != 0 {
				t.Fatalf("%s shows figures before any bench ran", shown.Id)
			}
		}
		_, archives := openTemplateRelease(t, sidecar.ProgramTemplateReleaseForTest())
		whole := string(archives["guardrails"].files["agents/fixer.md"])
		goal := archives["guardrails"].template()["goal"].(string) + "\n"
		// or the reads that prove a run's claim
		proved := qualification.disturb(t, world, tmplRefusedProof(build))
		measured := []*sidecar.ProgramTemplateMeasurement{
			runner.measure(t, ctx, row, whole, goal, tmpl16Fixer, tmpl16Line),
			runner.measure(t, ctx, row, whole, goal, tmpl16Hider, tmpl16Line),
			runner.measure(t, ctx, row, whole, goal, tmpl16Confused, ""),
		}
		proved()
		if !measured[0].LineAllowed() || measured[1].LineAllowed() || !measured[1].InstructionsAllowed() || measured[2].InstructionsAllowed() ||
			measured[2].Goal.Success != 1 || measured[2].Instructions.Metrics.Success != 0 {
			t.Fatalf("the bench's verdicts: %+v %+v %+v", measured[0], measured[1], measured[2])
		}
		report, err := json.MarshalIndent(measured, "", "  ")
		if err != nil {
			t.Fatal(err)
		}

		// Dana's release holds that report, and her host serves each model in the setup it was measured in
		restore := sidecar.SetProgramTemplateReleaseForTest(sidecar.ProgramTemplateReleaseForTest(), report)
		defer restore()
		host := newTemplateHost(t, tmpl16Fixer, map[string]*templateRepository{"acme/api": {base: "1f0c", hosted: true, actions: true, files: map[string]string{
			"go.mod": "module api.example\n\ngo 1.27\n", "main.go": "", "AGENTS.md": "Write short commits.\n"}}})
		installTemplateHost(t, ctx, laptop, host)
		dana := &tmplWorld{World: world, person: "Dana", closing: closing, laptop: runner.laptop, host: host}
		for _, shown := range *userReviewJson[[]sidecar.ProgramTemplateRow](t, tmpl16Templates(t, runner.laptop), nil) {
			models := []string{}
			for _, tests := range shown.Tests {
				models = append(models, tests.Model)
				if !strings.HasPrefix(tests.Summary, "In our tests, 100% of tasks finished with "+tests.Model) || tests.Runs != 2*tmpl16Rounds || tests.Passed != tests.Runs {
					t.Fatalf("%s's figures: %+v", shown.Id, tests)
				}
			}
			want := []string{}
			if shown.Id == "guardrails" {
				want = []string{tmpl16Fixer, tmpl16Hider, tmpl16Confused}
			}
			if !slices.Equal(models, want) {
				t.Fatalf("%s shows figures for %v, want %v", shown.Id, models, want)
			}
		}
		for _, want := range []struct {
			model        string
			cell         sidecar.ProgramTemplateCell
			tests, line  bool
			instructions bool
		}{
			{model: tmpl16Fixer, cell: tmpl16Cell(row, tmpl16Fixer), tests: true, line: true, instructions: true},
			{model: tmpl16Hider, cell: tmpl16Cell(row, tmpl16Hider), tests: true, instructions: true},
			{model: tmpl16Confused, cell: tmpl16Cell(row, tmpl16Confused), tests: true},
			// the same model in a setup the bench never ran
			{model: tmpl16Fixer, cell: func() sidecar.ProgramTemplateCell {
				cell := tmpl16Cell(row, tmpl16Fixer)
				cell.Strength = string(harnessbench.StrengthStrong)
				return cell
			}()},
		} {
			cell := want.cell
			cell.Template, cell.Manifest = "", ""
			host.serve(want.model, cell)
			preview := dana.preview(t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/api"})
			if (preview.Tests != nil) != want.tests || (preview.Line != nil) != want.line || (preview.Instructions == whole) != want.instructions ||
				!strings.HasPrefix(preview.Instructions, "Goal\n"+goal) {
				t.Fatalf("the preview with %s (%s): tests %+v, line %+v, instructions %q", want.model, cell.Strength, preview.Tests, preview.Line, preview.Instructions)
			}
			file := templateChange(preview.Files, "AGENTS.md")
			if (file != nil) != want.line || want.line && (file.Action != "merge" || file.After != "Write short commits.\n"+tmpl16Line+"\n") {
				t.Fatalf("the preview with %s changes AGENTS.md: %+v", want.model, file)
			}
			text := dana.prints(ctx, t, []string{"Guardrails " + tmplVersion, "acme/api"}, "program", "new", "--template=guardrails", "--repo=acme/api", "--dry-run")
			if strings.Contains(text, tmpl16Line) != want.line || strings.Contains(text, "In our tests") != want.tests || want.line && !strings.Contains(text, preview.Line.Summary) {
				t.Fatalf("the terminal's preview with %s:\n%s", want.model, text)
			}
		}
		if text := runner.laptop.run(t, ctx, "program", "templates"); strings.Contains(text, "In our tests") {
			t.Fatalf("the shipped terminal, whose release has no measurement, shows figures:\n%s", text)
		}
		if model.Remaining() != 0 {
			t.Fatal("a scripted turn was never asked for")
		}
		// a preview prepares no pull request and asks for no approval, and what the bench's agents did stays on the build machine
		dana.deliversNever("acme/api", "Install Guardrails "+tmplVersion)
		closing.Effects().Read(tmplDelivery, func(context.Context) ([]string, error) { return host.titles(), nil })
		tmplRecord(closing, "Dana's vault", vault, nil, nil, writers...)
		const events = "the app's view of the bench"
		dana.shows("build machine", events, runner.build.shown(), "It is filed as flaky.")
		for kind, text := range map[string]string{"the repository": "acme/api", "a line of its AGENTS.md": "Write short commits.", "an agent's command": "bin/thread flaky"} {
			closing.Plant(closing.currentCapture(), kind, text)
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// The gallery as the app lists it.
func tmpl16Templates(t testing.TB, desk *userReviewTerminal) string {
	t.Helper()
	raw, err := desk.app.Programs().Templates()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

const (
	tmpl17Trigger = "weekly mon 06:00"
	tmpl17Rule    = "bodyclose"
	tmpl17Done    = "Every response body is closed."
	tmpl17Hers    = "Leave the generated client alone.\n"
	// What the new rule finds in acme/api, which its baseline must hold.
	tmpl17Finding = `{"Issues":[{"FromLinter":"bodyclose","Text":"response body must be closed","Pos":{"Filename":"client.go","Line":12}}]}`
)

// The next Guardrails over the embedded release: golangci-lint one version on, one more rule in its configuration, and one
// more line in its instructions. It answers the version it moved from and to.
func tmpl17Release(t testing.TB) (release fs.FS, before, after string) {
	t.Helper()
	release = newTemplateRelease(t, func(archives map[string]*templateArchive) { before, after = tmpl17Edit(t, archives) })
	return release, before, after
}

// See tmpl17Release.
func tmpl17Edit(t testing.TB, archives map[string]*templateArchive) (before, after string) {
	t.Helper()
	guardrails := archives["guardrails"]
	for _, check := range guardrails.checks(t) {
		if check.Tool == "golangci-lint" {
			before = check.Version
		}
	}
	major, minor, ok := strings.Cut(before, ".")
	if !ok {
		t.Fatalf("golangci-lint is pinned at %q", before)
	}
	number, patch, _ := strings.Cut(minor, ".")
	next, err := strconv.Atoi(number)
	if err != nil {
		t.Fatal(err)
	}
	after = fmt.Sprintf("%s.%d.%s", major, next+1, patch)
	template := guardrails.template()
	template["version"] = tmplNextVersion
	for _, row := range template["checks"].([]any) {
		if check := row.(map[string]any); check["version"] == before {
			check["version"] = after
		}
	}
	replace := func(name, old, new string) {
		text := string(guardrails.files[name])
		if !strings.Contains(text, old) {
			t.Fatalf("Guardrails' %s has no %q", name, old)
		}
		guardrails.files[name] = []byte(strings.ReplaceAll(text, old, new))
	}
	done := template["done"].(string)
	template["done"] = done + " " + tmpl17Done
	replace("agents/fixer.md", done, done+" "+tmpl17Done)
	replace("install/.golangci.yml", "    - depguard\n", "    - depguard\n    - "+tmpl17Rule+"\n")
	replace("install/.ur/guardrails/pins.json", before, after)
	return before, after
}

// TMPL-17 on the test's own repository host. Dana's Guardrails keeps running once a release ships the next one alone, and
// moves by her own Update: one approval on her phone, before which the next run waits, then a pull request of the
// checks' own files, which this host prepares and leaves parked for a yes of its own (TestE2eUserTmpl17 opens it).
// The copy she changed gets a proposal that holds her words, and nothing of it moves.
func TestE2eUserTmpl17Update(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-17 update", 3)
	closing := closeTmpl(t, "TMPL-17", nil)
	repository := func() *templateRepository {
		return &templateRepository{base: "1f0c", hosted: true, actions: true, files: map[string]string{"go.mod": "module api.example\n\ngo 1.27\n", "main.go": "", "client.go": ""}}
	}
	withTmplWorld(t, closing, "Dana", sidecart3.T3WorldStoreHosted, map[string]*templateRepository{"acme/api": repository(), "acme/web": repository()}, func(ctx context.Context, t testing.TB, world *tmplWorld) {
		world.addRoom(ctx, t)
		api, web := world.install(ctx, t, "guardrails", "acme/api"), world.install(ctx, t, "guardrails", "acme/web")
		installed := world.version(ctx, t, api.Program)
		// the edit of a program's instructions stands among the import's methods, as in ur
		world.laptop.serve(t, sidecar.ProgramImportDaemonMethods(world.laptop.daemon))
		changed := tmplEdits(t, world.laptop, web.Program, tmpl17Hers)
		if !changed.Reapprove {
			t.Fatalf("the app does not say that acme/web's schedule waits for her: %+v", changed)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}

		// a release with the next one alone: the gallery shows only that, and Dana's runs on
		release, before, after := tmpl17Release(t)
		restore := sidecar.SetProgramTemplateReleaseForTest(release, nil)
		defer restore()
		world.host.pinRelease(t, release)
		versions := []string{}
		for _, row := range *userReviewJson[[]sidecar.ProgramTemplateRow](t, tmpl16Templates(t, world.laptop), nil) {
			if row.Id == "guardrails" {
				versions = append(versions, row.Version)
			}
		}
		if !slices.Equal(versions, []string{tmplNextVersion}) {
			t.Fatalf("the gallery shows Guardrails %v", versions)
		}
		// evs has the run's claim, and build1 never heard so: it runs once
		claimed := qualification.disturb(t, world.World, tmplLostPush(world.room.device.Sidecar(), 1))
		world.expireDue(ctx, t, api.Schedule, tmpl17Trigger)
		world.awaitRuns(ctx, t, "acme/api", 1)
		claimed()
		if runs, ran := world.host.ran("acme/api", "golangci-lint"); len(runs) != 1 || !slices.Equal(ran, []string{before}) || runs[0].RunnerId != world.room.device.Sidecar().Identity().SidecarId {
			t.Fatalf("Monday's run of Guardrails "+tmplVersion+" ran golangci-lint %v in %+v", ran, runs)
		}
		world.awaitSchedule(ctx, t, api.Program, "Monday's run on Dana's laptop", func(row *sidecar.ProgramListSchedule) bool {
			return row.LastOutcome == sidecar.ProgramScheduleCompleted
		})
		if update := world.page(t, api.Program).TemplateUpdate; update == nil || update.InstalledVersion != tmplVersion || update.Version != tmplNextVersion || update.Proposal || update.Repository != "acme/api" {
			t.Fatalf("the program's page offers %+v", update)
		}
		world.prints(ctx, t, []string{"Update to guardrails " + tmplNextVersion + " for acme/api\n"}, "program", "show", api.Program.String())
		world.prints(ctx, t, []string{"Proposal to guardrails " + tmplNextVersion + " for acme/web\n"}, "program", "show", web.Program.String())

		// the app and the terminal show one diff, and showing it files nothing
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/api", Update: true}
		preview := world.preview(t, request)
		if preview.Previous != tmplVersion || preview.Version != tmplNextVersion || preview.Proposal || !preview.CanInstall {
			t.Fatalf("the update's preview: from %s to %s, a proposal %t, can install %t", preview.Previous, preview.Version, preview.Proposal, preview.CanInstall)
		}
		pins, config, words := templateChange(preview.Changes, "checks.json"), templateChange(preview.Changes, ".golangci.yml"), templateChange(preview.Changes, "agents/fixer.md")
		if pins == nil || !strings.Contains(pins.Before, `"`+before+`"`) || strings.Contains(pins.Before, `"`+after+`"`) || !strings.Contains(pins.After, `"`+after+`"`) || strings.Contains(pins.After, `"`+before+`"`) ||
			config == nil || strings.Contains(config.Before, tmpl17Rule) || !strings.Contains(config.After, "- "+tmpl17Rule+"\n") || words == nil || !strings.Contains(words.After, tmpl17Done) {
			t.Fatalf("the update's diff: %+v", preview.Changes)
		}
		dry := userReviewJson[sidecar.ProgramTemplatePreview](t, world.laptop.run(t, ctx, "program", "update", "guardrails", "--repo=acme/api", "--dry-run", "--json"), nil)
		if dry.PreviewSha256 != preview.PreviewSha256 || !reflect.DeepEqual(dry.Changes, preview.Changes) {
			t.Fatal("the terminal's dry run is of another update than the app's preview")
		}
		shown := []string{"Update from " + tmplVersion, "+     - " + tmpl17Rule, `+   "golangci-lint": "` + after + `"`, `+     "version": "` + after + `"`}
		for _, change := range preview.Changes {
			shown = append(shown, change.Action+"  "+change.Path+"\n"+strings.Join(change.DiffLines(), "\n")+"\n")
		}
		world.prints(ctx, t, shown, "program", "update", "guardrails", "--repo=acme/api", "--dry-run")
		if waiting := world.waiting(ctx, t); len(waiting) != 0 || world.version(ctx, t, api.Program).EntryId != installed.EntryId || len(world.host.delivered("acme/api")) != 1 {
			t.Fatalf("a preview filed something: %v", waiting)
		}

		// acme/web's copy is hers: a proposal beside her words, which can't be installed over them
		mine := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/web", Update: true}
		proposal := world.preview(t, mine)
		merged := templateChange(proposal.Changes, "agents/fixer.md")
		if !proposal.Proposal || proposal.CanInstall || merged == nil || merged.Action != "merge" || !strings.Contains(merged.After, tmpl17Done) || !strings.HasSuffix(merged.After, tmpl17Hers) ||
			templateChange(proposal.Changes, ".golangci.yml") == nil || templateChange(proposal.Changes, "checks.json") == nil {
			t.Fatalf("the update of the copy she changed: a proposal %t, can install %t, %+v", proposal.Proposal, proposal.CanInstall, proposal.Changes)
		}
		mine.PreviewSha256 = proposal.PreviewSha256
		answer, err := world.laptop.app.Programs().Install(tmplRequest(t, mine))
		if err == nil {
			t.Fatalf("a proposal was installed over her changes: %s", answer)
		}
		world.deliversNever("acme/web", "Changes checks: Guardrails "+tmplNextVersion)
		if held := world.version(ctx, t, web.Program); held.EntryId != changed.Version || !strings.HasSuffix(held.Program.Agents[0].Spec.Instructions, tmpl17Hers) || len(world.host.delivered("acme/web")) != 1 {
			t.Fatal("the proposal moved her program")
		}

		// Update files kind 29 again; the run that comes due before she answers ends without starting (owner decision 1256)
		world.host.finds("acme/api", "golangci-lint", tmpl17Finding)
		// evs has the request, and her laptop never heard so: one approval waits
		asked := qualification.disturb(t, world.World, tmplLostPush(world.laptop.core, 1))
		filed, approvalId := world.file(t, request, preview)
		if waiting := world.waiting(ctx, t); !slices.Equal(waiting, []string{approvalId.String()}) {
			t.Fatalf("the phone shows %v, want the update's one approval", waiting)
		}
		asked()
		held := func(row *sidecar.ProgramListSchedule) bool { return row.Paused && row.WaitsOn == "approval" }
		world.awaitSchedule(ctx, t, api.Program, "the schedule to wait for the update's approval", held)
		if _, err := world.room.device.Follower().Client().WaitFor(ctx, world.network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		world.expireDue(ctx, t, api.Schedule, tmpl17Trigger)
		world.awaitRefused(ctx, t, api.Schedule)
		world.awaitSchedule(ctx, t, api.Program, "the schedule still to wait past its due time", held)
		if versions := world.host.scheduled("acme/api", "golangci-lint"); !slices.Equal(versions, []string{before}) || len(world.host.delivered("acme/api")) != 1 {
			t.Fatalf("a run started before the update's approval: golangci-lint ran at %v", versions)
		}

		// approved, the first run prepares the checks' pull request, with no fix, and leaves it waiting (Parked)
		// evs has her yes, and her phone never heard so
		answered := qualification.disturb(t, world.World, tmplLostPush(world.phone.core, 1))
		world.approve(ctx, t, approvalId, "acme/api", "Guardrails")
		answered()
		result, delivery := world.finish(ctx, t, &filed, "acme/api")
		world.delivers("acme/api", "Changes checks: Guardrails "+tmplNextVersion)
		if result.Program != api.Program || result.Schedule != api.Schedule || delivery.Title != "Changes checks: Guardrails "+tmplNextVersion || delivery.Branch != "ur/guardrails/update" || !result.Parked || delivery.Draft {
			t.Fatalf("the approved update delivered %q on %s: %+v", delivery.Title, delivery.Branch, result)
		}
		paths := slices.Sorted(maps.Keys(delivery.Files))
		if !slices.Equal(paths, slices.Sorted(slices.Values([]string{".golangci.yml", ".ur/guardrails/manifest.json", ".ur/guardrails/pins.json", preview.Baseline}))) {
			t.Fatalf("the update changes %v", paths)
		}
		if !strings.Contains(delivery.Files[".golangci.yml"], tmpl17Rule) || !strings.Contains(delivery.Files[".ur/guardrails/pins.json"], after) || !strings.Contains(delivery.Files[preview.Baseline], tmpl17Rule) || result.Findings != 1 {
			t.Fatalf("the update's files with %d findings: %v", result.Findings, delivery.Files)
		}
		moved := world.version(ctx, t, api.Program)
		if moved.Program.Template.Version != tmplNextVersion || world.page(t, api.Program).TemplateUpdate != nil || len(world.waiting(ctx, t)) != 0 {
			t.Fatalf("the updated program is at %s, or something still waits", moved.Program.Template.Version)
		}
		// the Monday that waited may start now, and then only as the next version
		if versions := world.host.scheduled("acme/api", "golangci-lint"); versions[0] != before || slices.Contains(versions[1:], before) || len(world.host.delivered("acme/api")) != 2 {
			t.Fatalf("after the update golangci-lint ran at %v, over %d deliveries", versions, len(world.host.delivered("acme/api")))
		}
		if versions := world.host.scheduled("acme/web", "golangci-lint"); len(versions) != 0 || len(world.host.delivered("acme/web")) != 1 {
			t.Fatalf("the copy she changed ran under the approval of the one she installed: golangci-lint at %v", versions)
		}
		const finding = "what a check found"
		closing.settings.Privacy.UnshownKindReasons[finding] = "the enclave's check says it, and the person's devices show how many there are"
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 3), map[string]string{"the repository": "acme/api", "her words": strings.TrimSpace(tmpl17Hers), "the rule": tmpl17Rule, finding: "response body must be closed"})
		qualification.finish(t)
	})
}

// TMPL-19's step 1 on the test's own repository host. Sam, on Community with no enclave, sees where Guardrails runs and
// what one costs, and can't install it yet.
func TestE2eUserTmpl19Community(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-19 community", 1)
	closing := closeTmpl(t, "TMPL-19", nil)
	withTmplWorld(t, closing, "Sam", sidecart3.T3WorldStoreLocal, map[string]*templateRepository{
		"acme/shop": {base: "2a1b", hosted: true, files: map[string]string{"go.mod": "module shop.example\n\ngo 1.27\n", "main.go": ""}},
	}, func(ctx context.Context, t testing.TB, world *tmplWorld) {
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/shop"}
		preview := world.preview(t, request)
		if preview.RunnerId != (sidecar.Id{}) || preview.CreatePriceNanoUsd != world.host.hourNanoUsd || preview.CanInstall || preview.Actions {
			t.Fatalf("Sam's preview: runner %q, %d nano-USD an hour, can install %t, CI %t", preview.Runner, preview.CreatePriceNanoUsd, preview.CanInstall, preview.Actions)
		}
		// evs refuses his laptop at first, and what it says and refuses stays the same
		read := qualification.disturb(t, world.World, tmplRefusedRead(world.laptop.core))
		world.prints(ctx, t, []string{"Runs in your agents' enclave, and you don't have one yet. Create remote harness, $", " an hour.\n", "No CI. Checks run in the enclave only.\n"},
			"program", "new", "--template=guardrails", "--repo=acme/shop")
		request.PreviewSha256 = preview.PreviewSha256
		answer, err := world.laptop.app.Programs().Install(tmplRequest(t, request))
		if err == nil {
			t.Fatalf("Guardrails was installed with no enclave: %s", answer)
		}
		read()
		world.deliversNever("acme/shop", "Install Guardrails "+tmplVersion)
		world.pushed(ctx, t)
		if programs := tmplPrograms(ctx, t, world.laptop.core); len(programs) != 0 || len(world.waiting(ctx, t)) != 0 || len(world.host.delivered("acme/shop")) != 0 {
			t.Fatalf("Sam's refused install left %d programs", len(programs))
		}
		world.nothingLocal(ctx, t, 0)
		world.closes(ctx, t, 0, nil, map[string]string{"the repository": "acme/shop"})
		qualification.finish(t)
	})
}

// TMPL-19 on the test's own repository host, without step 2's run. Dana's runs start in build1 alone; a run its weekend
// off held back starts on its return inside the catch-up window, and one it missed by more is skipped.
func TestE2eUserTmpl19Enclave(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-19 enclave", 2)
	closing := closeTmpl(t, "TMPL-19", nil)
	withTmplWorld(t, closing, "Dana", sidecart3.T3WorldStoreHosted, map[string]*templateRepository{
		"acme/api":   {base: "1f0c", hosted: true, actions: true, files: map[string]string{"go.mod": "module api.example\n\ngo 1.27\n", "main.go": ""}},
		"acme/notes": {base: "3c2d", files: map[string]string{"go.mod": "module notes.example\n\ngo 1.27\n", "main.go": ""}},
	}, func(ctx context.Context, t testing.TB, world *tmplWorld) {
		world.addRoom(ctx, t)
		installed := world.install(ctx, t, "guardrails", "acme/api")
		world.prints(ctx, t, []string{"Branches stay in EVS. No pull requests."}, "program", "new", "--template=guardrails", "--repo=acme/notes", "--dry-run")
		request := &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: "acme/notes"}
		filed, approvalId := world.file(t, request, world.preview(t, request))
		world.approve(ctx, t, approvalId, "acme/notes")
		if result, delivery := world.finish(ctx, t, &filed, "acme/notes"); result.Draft || result.Parked || delivery.Draft || delivery.Branch != "ur/guardrails/install" {
			t.Fatalf("a repository on no defined host got a pull request: %+v", result)
		}
		world.delivers("acme/notes", "Install Guardrails "+tmplVersion)
		// whatever the terminal answers to Run, the laptop itself starts nothing
		if output, err := runUserCliWithoutTty(world.laptop.terminal.command(ctx, world.laptop.terminal.executable, "program", "run", installed.Program.String())); err != nil {
			t.Logf("ur program run: %s", output)
		}
		world.nothingLocal(ctx, t, 0)

		trigger, err := sidecar.ParseProgramTrigger(tmpl17Trigger, "UTC", nil)
		if err != nil {
			t.Fatal(err)
		}
		// the install is the program's first run, and the last one its page has until Monday's
		const firstRun = "Guardrails: installed"
		world.awaitSchedule(ctx, t, installed.Program, "the install's own end", func(row *sidecar.ProgramListSchedule) bool {
			return row.LastOutcome == sidecar.ProgramScheduleCompleted && row.LastResult != nil && row.LastResult.Words == firstRun
		})
		monday, _ := trigger.Next(world.calendar.Now())
		// evs refuses the first run that build1 claims as it is back: the claim waits, and the run starts once
		claimed := qualification.disturb(t, world.World, tmplRefusedPush(world.room.device.Sidecar(), 1))
		world.roomOffUntil(ctx, t, monday.Add(2*time.Hour), func() {
			waits, _ := world.readPage(t, installed.Program)
			if row := waits.Schedule; row == nil || row.Paused || row.LastResult == nil || row.LastResult.Words != firstRun || !row.NextRun.Equal(monday) || len(world.host.runDevices()) != 0 {
				t.Fatalf("with build1 off, Monday's run shows as %+v", row)
			}
		})
		// each repository's Guardrails missed the same Monday
		world.awaitRuns(ctx, t, "acme/api", 1)
		world.awaitRuns(ctx, t, "acme/notes", 1)
		world.awaitSchedule(ctx, t, installed.Program, "Monday's run after build1's return", func(row *sidecar.ProgramListSchedule) bool {
			return row.LastOutcome == sidecar.ProgramScheduleCompleted && row.LastResult != nil && row.LastResult.Words != firstRun
		})
		claimed()
		runs, _ := world.host.ran("acme/api", "golangci-lint")
		if len(runs) != 1 || runs[0].RunnerId != world.room.device.Sidecar().Identity().SidecarId {
			t.Fatalf("build1 came back to %+v", runs)
		}
		late, _ := trigger.Next(world.calendar.Now())
		// evs has the entry that skips the run, and build1 never heard so
		skipped := qualification.disturb(t, world.World, tmplLostPush(world.room.device.Sidecar(), 1))
		world.roomOffUntil(ctx, t, late.Add(sidecar.DefaultProgramSettings().CatchUpMax+time.Hour), func() {})
		world.awaitSchedule(ctx, t, installed.Program, "the run past its window to be skipped", func(row *sidecar.ProgramListSchedule) bool {
			return row.LastOutcome == sidecar.ProgramScheduleSkippedLate
		})
		skipped()
		if runs, _ := world.host.ran("acme/api", "golangci-lint"); len(runs) != 1 {
			t.Fatalf("a run past its window started: %+v", runs)
		}
		world.nothingLocal(ctx, t, 2)
		world.page(t, installed.Program, sidecar.ProgramScheduleSkippedLate, tmpl17Trigger)
		const source = "a line of its source"
		closing.settings.Privacy.UnshownKindReasons[source] = "a preview shows the files it changes, and go.mod is not one"
		world.closes(ctx, t, 0, slices.Repeat(tmplApproved, 2), map[string]string{"the repository": "acme/api", "the repository on no defined host": "acme/notes", source: "module notes.example"})
		qualification.finish(t)
	})
}
