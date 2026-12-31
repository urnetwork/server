//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-10: the bench's find tasks, run on Dana's laptop against her own history. Each model finds what she described,
// what it names, what was renamed, what it just made and what an ignore file names. Then the release as a whole: how soon
// another program's file and build1's push are found, and whether a save of hers that crosses an agent's write loses an
// edit. The runs' Coverage says how many finds and saves there were, and nothing of them.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// The bench's models, by the names the release's manifest lists them under.
const (
	userFile10Strong = "file10-strong"
	userFile10Weak   = "file10-weak"
	// How long one change may stay unfound before the bench gives up on it.
	userFile10GiveUp = 30 * time.Second
)

// One file of Dana's history: what she asked for when an agent wrote it, and how she describes it now. The weak model
// passes on fewer of her words. No path says what its file is about, so only the history can find it.
type userFile10Described struct {
	path, asked, described, short string
}

var userFile10History = []userFile10Described{
	{path: "docs/q3-figures.md", asked: "Write up what the ferry line earned this summer, for the board.", described: "what the ferry line earned this summer", short: "ferry line earned"},
	{path: "docs/rota-v2.md", asked: "Draft who stands watch on the night boats next month.", described: "who stands watch on the night boats", short: "night boats watch"},
	{path: "plans/east-9.md", asked: "Plan how we mend the cracked slipway before the frost.", described: "the cracked slipway before the frost", short: "cracked slipway"},
	{path: "letters/moreau.md", asked: "Write to the widow who gave us the old lantern.", described: "the widow who gave us the old lantern", short: "old lantern widow"},
	{path: "docs/bylaw-7.md", asked: "Set down the rule about dogs on the upper deck.", described: "the rule about dogs on the upper deck", short: "dogs upper deck"},
	{path: "notes/0412.md", asked: "Note what the diver saw under the third pylon.", described: "what the diver saw under the third pylon", short: "diver third pylon"},
	{path: "docs/tariff-b.md", asked: "List what we charge lorries that come after midnight.", described: "what we charge lorries after midnight", short: "lorries after midnight"},
	{path: "plans/pilot-9.md", asked: "Sketch the trial with the electric tug.", described: "the trial with the electric tug", short: "electric tug trial"},
	{path: "letters/town-2.md", asked: "Answer the council about the noise at dawn.", described: "the answer to the council about the noise at dawn", short: "council noise dawn"},
	{path: "docs/kit-list.md", asked: "Say what every new deckhand should pack.", described: "what every new deckhand should pack", short: "new deckhand pack"},
	{path: "notes/wreck-3.md", asked: "Record where the sunken barge lies.", described: "where the sunken barge lies", short: "sunken barge"},
	{path: "docs/form-12.md", asked: "Make the sheet people sign when they rent a kayak.", described: "the sheet people sign when they rent a kayak", short: "rent kayak sheet"},
	{path: "plans/gala.md", asked: "Plan the evening when the lighthouse turns a hundred.", described: "the evening when the lighthouse turns a hundred", short: "lighthouse turns hundred"},
	{path: "docs/annex-c.md", asked: "Explain how to read the old brass barometer.", described: "how to read the old brass barometer", short: "brass barometer"},
	{path: "notes/survey-5.md", asked: "Count the nests on the north breakwater.", described: "the nests on the north breakwater", short: "nests north breakwater"},
	{path: "letters/claim-88.md", asked: "Tell the insurer how the crane hit the fuel shed.", described: "how the crane hit the fuel shed", short: "crane fuel shed"},
	{path: "docs/memo-31.md", asked: "Sum up why the winter crew wants warmer gloves.", described: "why the winter crew wants warmer gloves", short: "warmer gloves winter crew"},
	{path: "plans/route-x.md", asked: "Work out the crossing for when the river freezes.", described: "the crossing for when the river freezes", short: "river freezes crossing"},
	{path: "docs/table-f.md", asked: "Put together how long each engine ran in May.", described: "how long each engine ran in May", short: "engine ran may"},
	{path: "notes/idea-2.md", asked: "Jot down the idea of selling soup at the pier.", described: "the idea of selling soup at the pier", short: "selling soup pier"},
}

// A file found by its name: the words a strong model passes on, and a weak one's.
type userFile10Named struct {
	path, words, short string
}

// Files nobody described, each with a neighbour whose name says nearly the same.
var (
	userFile10Names = []userFile10Named{
		{path: "guides/mooring-lines.md", words: "mooring lines", short: "mooring-lines.md"},
		{path: "guides/tide-table-2026.md", words: "the tide table", short: "tide table"},
		{path: "src/ledger/post.go", words: "ledger post", short: "ledger post"},
		{path: "guides/ferry-timetable.md", words: "ferry timetable", short: "timetable"},
		{path: "photos/launch-day.jpg", words: "the launch day photo", short: "launch day"},
		{path: "src/radar/sweep_test.go", words: "sweep_test.go", short: "sweep_test.go"},
		{path: "guides/Safety-Drill.md", words: "safety drill", short: "safety drill"},
		{path: "sheets/crew-wages.csv", words: "crew wages", short: "crew-wages.csv"},
		{path: "guides/winter-storage.md", words: "winter storage", short: "winter storage"},
		{path: "src/queue/retry.go", words: "retry.go", short: "queue/retry.go"},
	}
	userFile10Neighbours = []string{"archive/old-mooring-lines.md", "archive/old-tide-table.md", "src/ledger/post_test.go", "archive/old-ferry-timetable.md",
		"photos/before-launch-day.jpg", "src/radar/sweep.go", "archive/old-safety-drill.md", "archive/old-crew-wages.csv", "archive/old-winter-storage.md", "src/queue/retry_test.go"}

	// in each agent's own workspace: the name a file had, and the one it has
	userFile10Renamed = [][2]string{{"drafts/harbour-walk.md", "guides/quay-tour.md"}, {"drafts/mast-paint.md", "guides/rigging-coat.md"}, {"drafts/bell-code.md", "guides/signal-list.md"}}
	userFile10Fresh   = []string{"log/fog-watch.md", "log/pump-check.md", "log/rope-count.md", "log/gate-keys.md", "log/lamp-oil.md"}
	userFile10Ignored = []string{"exports/ledger-2026.csv", "exports/berths-2026.csv", "log/anchor-notes.bak"}
)

// What a file of the bench's holds, so its text is told from its name.
const userFile10Text = "Synthetic page of the bench, marker heron-ledger.\n"

// The words a name is asked for by.
func userFile10Words(path string) string {
	name := filepath.Base(path)
	return strings.NewReplacer("-", " ", "_", " ").Replace(strings.TrimSuffix(name, filepath.Ext(name)))
}

// The bench's find tasks, its stale window and its crossing edits, and what Coverage counts of them.
func TestE2eUserFile10(t *testing.T) {
	models := []*sidecar.InferManifestModel{userParDeskModel(userFile10Strong, sidecar.HarnessStrengthStrong), userParDeskModel(userFile10Weak, sidecar.HarnessStrengthWeak)}
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-10", name: "dana-bench",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckRecord: "the case reads each run's Coverage from the vault and through run_coverage",
			sidecartest.CaseCheckOnce:   "the bench counts each crossing's edits, which is what a write made twice would change",
		},
		configure: func(settings *userToolWorldSettings) {
			settings.Models, settings.ComputerCount, settings.Timeout = models, 2, 9*time.Minute
			settings.DeskMethods = func(device *sidecart3.T3Device) []*sidecar.DaemonMethod {
				return append(userFileReachMethods(device), sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: t.Context()})...)
			}
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		// evs answers a device that follows Dana's vault with its whole signed history, again after each entry
		reach.closing.currentCapture().HoldChunks()
		reach.useModels(t, models)
		// a run this long is reminded of its next step, in the words of its own plan
		reach.desk.model.own = append(reach.desk.model.own, "the plan")
		closing, targets := reach.closing, harnessbench.DefaultFindSettings()
		reach.keepHistory(t)
		closing.Plant(closing.currentCapture(), "a prompt", userFile10History[3].asked)
		closing.Plant(closing.currentCapture(), "a file's name", userFile10History[15].path)

		harbour := reach.addRepo(ctx, t, "harbour")
		seedUserFile10(ctx, t, reach, harbour)

		// 1. each model of the catalog finds the same files, and its report meets both shares
		benched := []*userFile10Model{newUserFile10Model(ctx, t, reach, userFile10Strong), newUserFile10Model(ctx, t, reach, userFile10Weak)}
		for _, model := range benched {
			model.findAll(ctx, t, reach, harbour)
			report, err := harnessbench.MeasureFinds(model.pins, model.strength, model.trials, targets)
			if err != nil {
				t.Fatal(err)
			}
			for _, missed := range report.Misses(targets) {
				t.Errorf("%s misses its target: %s", model.name, missed)
			}
			// Also: the share of its finds that a history link served.
			shown := fmt.Sprintf("%s: by description %+v, by name %+v, each task %+v; a history link served %.0f%% of its finds, and came first in %d of %d",
				model.name, report.Described, report.Named, report.Tasks, report.LinkedPercent(), report.LinkedFirst, report.Linked)
			if report.Linked < len(userFile10History) {
				t.Errorf("a history link served fewer finds than were by description: %s", shown)
			}
			t.Log(shown)
		}

		// 2. the stale window of another program's files and of build1's pushes
		windows := map[harnessbench.FindChange][]time.Duration{
			harnessbench.FindOutside: outsideUserFile10(ctx, t, reach, targets.StaleCount),
			harnessbench.FindPushed:  pushedUserFile10(ctx, t, reach, harbour, targets.StaleCount),
		}

		// 3. every order of her save and an agent's write, on two lines and on one
		cross := newUserFile10Cross(ctx, t, reach, harbour)
		orders := cross.all(ctx, t)
		release, err := harnessbench.MeasureFindRelease(windows, orders, cross.made, targets)
		if err != nil {
			t.Fatal(err)
		}
		for _, missed := range release.Misses(targets) {
			t.Errorf("the release misses its target: %s", missed)
		}
		t.Logf("the release: p%d stale windows %v, %d crossings of %d edits, %d lost", targets.StalePercentile, release.Stale, release.Crossings, release.Edits, release.Lost)

		// Holds: Coverage counts all of it, and holds no path, no word and no text.
		mcpSession := reach.openMcp(ctx, t)
		for _, model := range benched {
			counts := reach.userFile10Coverage(ctx, t, mcpSession, model.agent.Run().Id())
			finds, linked := uint64(0), uint64(0)
			for _, find := range counts.GetFinds() {
				finds += find.GetCount()
				if find.GetLinked() {
					linked += find.GetCount()
				}
			}
			if want := uint64(len(model.trials)); finds != want || linked != model.linkedCount() || len(counts.GetFinds()) < 2 {
				t.Errorf("Coverage counts %d finds of %s, %d of them by a link, want %d and %d: %v", finds, model.name, linked, want, model.linkedCount(), counts)
			}
		}
		if counts, want := reach.userFile10Coverage(ctx, t, mcpSession, cross.agent.Run().Id()), cross.tally.Coverage(); !proto.Equal(counts, want) {
			t.Errorf("Coverage counts %v of the crossed file's session, want %v", counts, want)
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", reach.desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", "It is written.", "That is done.")
	})
}

// Dana's history: a repo of files, twenty of which an agent wrote when she asked for each in her own words.
func seedUserFile10(ctx context.Context, t testing.TB, reach *userFileReach, harbour *userFileRepo) {
	t.Helper()
	desk := reach.desk
	writes := []*sidecar.EvsPathWrite{}
	add := func(path string) {
		writes = append(writes, &sidecar.EvsPathWrite{Path: path, Content: strings.NewReader(userFile10Text)})
	}
	for index := range 160 {
		add(fmt.Sprintf("%s/%s-%03d.md", []string{"docs", "plans", "letters", "notes"}[index%4], []string{"page", "item", "copy", "sheet", "part"}[index%5], index))
	}
	for _, named := range userFile10Names {
		add(named.path)
	}
	for _, path := range userFile10Neighbours {
		add(path)
	}
	for batch := range slices.Chunk(writes, 100) {
		if _, err := harbour.repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: batch}); err != nil {
			t.Fatalf("fill the harbour repo: %v", err)
		}
	}
	// a weak agent writes to a repo by ur, as its harness offers it no tool of evs's
	writer := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-writes", Model: userParDeskModelName(userFile10Weak)})
	for index, file := range userFile10History {
		id := fmt.Sprintf("seed-%d", index)
		desk.script(
			userFileStep(&computetest.ScriptedMatch{AfterUserText: file.asked}, userToolScriptedCall(t, id, "ur",
				map[string]any{"command": "ur evs write " + harbour.url(file.path), "stdin": userFile10Text})),
			userFileSays(&computetest.ScriptedMatch{AfterToolCallId: id}, "It is written."),
		)
		if saved := desk.prompt(ctx, writer, file.asked).call(t, id); saved.failed {
			t.Fatalf("the agent could not write %s: %s", file.path, saved.text)
		}
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	last := userFile10History[len(userFile10History)-1]
	awaitPassiveVaultT3(t, ctx, "the laptop's history to hold what Dana asked for", func(context.Context) (bool, error) {
		return userFoundFile(findUserFiles(t, desk.app, map[string]any{"query": last.described}), harbour.url(last.path)) != nil, nil
	})
}

// A model under the bench: one agent of it, and what its finds gave.
type userFile10Model struct {
	name     string
	strength harnessbench.Strength
	agent    sidecar.HarnessAgent
	pins     harnessbench.Provenance
	trials   []harnessbench.FindTrial
}

// Opens the model as the app's catalog and ur models list it.
func newUserFile10Model(ctx context.Context, t testing.TB, reach *userFileReach, model string) *userFile10Model {
	t.Helper()
	name := userParDeskModelName(model)
	raw, err := reach.desk.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), listing); err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name })
	if at < 0 {
		t.Fatalf("the app's catalog lists no %s: %s", name, raw)
	}
	printed := reach.desk.mustRun(ctx, "models", "show", name)
	// A strong agent has the tools the tasks use. Without thread_file it isn't asked to account for what it leaves
	// uncommitted in its folder, which is no task of the bench's.
	strength, spec := harnessbench.StrengthStrong, &sidecar.HarnessAgentSpec{Name: "bench-" + model, Model: name, Tools: []string{sidecar.AgentToolWorkPlan, "find", "write", "git"}}
	if listing.Entries[at].HarnessStrength == sidecar.HarnessStrengthWeak {
		strength, spec.Tools = harnessbench.StrengthWeak, nil
	}
	if !strings.Contains(printed, name) {
		t.Errorf("ur models show %s prints\n%s", name, printed)
	}
	return &userFile10Model{name: name, strength: strength,
		agent: reach.desk.startAgent(ctx, spec),
		pins: harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: "local"}, HarnessVersion: "file10-" + cmp.Or(strings.TrimSpace(sidecar.Version), "build"),
			Model: name, ModelVersion: model + "-r1", FixtureVersion: "find-tasks-r1", Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingLocal}}
}

func (self *userFile10Model) weak() bool { return self.strength == harnessbench.StrengthWeak }

// Runs calls one after another under one prompt. A strong model plans what it is to change first.
func (self *userFile10Model) ask(ctx context.Context, t testing.TB, reach *userFileReach, prompt string, writes bool, calls ...*computetest.ScriptedToolCall) *userToolTurn {
	t.Helper()
	if writes && !self.weak() {
		calls = append([]*computetest.ScriptedToolCall{userParPlan(t, "plan-"+calls[0].Id, prompt)}, calls...)
	}
	return askUserFileSteps(ctx, t, reach, self.agent, prompt, calls...)
}

// Has agent make each call after it heard what the last one gave, whatever notes the Harness adds between.
func askUserFileSteps(ctx context.Context, t testing.TB, reach *userFileReach, agent sidecar.HarnessAgent, prompt string, calls ...*computetest.ScriptedToolCall) *userToolTurn {
	t.Helper()
	match := &computetest.ScriptedMatch{AfterUserText: prompt}
	turns := []*computetest.ScriptedTurn{}
	for _, call := range calls {
		turns = append(turns, userFileStep(match, call))
		match = &computetest.ScriptedMatch{AfterToolCallId: call.Id}
	}
	reach.desk.script(append(turns, userFileSays(match, "That is done."))...)
	return reach.desk.prompt(ctx, agent, prompt)
}

// A command as the model runs it: a strong one's own tool, or the weak one's ur.
func (self *userFile10Model) call(t testing.TB, id, tool, command string, args map[string]any) *computetest.ScriptedToolCall {
	t.Helper()
	if self.weak() {
		return userToolScriptedCall(t, id, "ur", map[string]any{"command": "ur " + tool + " " + command})
	}
	return userToolScriptedCall(t, id, tool, args)
}

// A write of a whole file, as the scripted model calls it.
func (self *userFile10Model) write(t testing.TB, id, path, text string) *computetest.ScriptedToolCall {
	t.Helper()
	return userToolScriptedCall(t, id, "write", map[string]any{"path": path, "content": text})
}

// A git command, as the scripted model runs it.
func (self *userFile10Model) git(t testing.TB, id string, args ...string) *computetest.ScriptedToolCall {
	t.Helper()
	return self.call(t, id, "git", strings.Join(args, " "), map[string]any{"args": args})
}

// Runs one find task: what comes before the find in the same turn, then the find, in the words the model passes on.
func (self *userFile10Model) find(ctx context.Context, t testing.TB, reach *userFileReach, task harnessbench.FindTask, prompt, words, wanted string, before ...*computetest.ScriptedToolCall) {
	t.Helper()
	id := fmt.Sprintf("%s-find-%d", self.strength, len(self.trials))
	runs, err := reach.desk.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	counted := func() (finds, linked uint64) {
		run, err := runs.Get(self.agent.Run().Id())
		if err != nil {
			t.Fatal(err)
		}
		if run.Files != nil {
			for _, find := range run.Files.Finds {
				finds += find.Count
				if find.Linked {
					linked += find.Count
				}
			}
		}
		return finds, linked
	}
	finds, linked := counted()
	turn := self.ask(ctx, t, reach, prompt, len(before) != 0, append(before, self.call(t, id, "find", words, map[string]any{"query": words}))...)
	found := turn.call(t, id)
	for _, step := range before {
		if done := turn.call(t, step.Id); done.failed {
			t.Fatalf("%s could not make the file it is to find: %s", self.name, done.text)
		}
	}
	if found.failed {
		t.Fatalf("%s's find of %q failed: %s", self.name, words, found.text)
	}
	place, why := userFile10Place(userFileResult(found.text), wanted)
	if place != 1 {
		t.Logf("%s asked for %s by %q and has it at %d of\n%s", self.name, wanted, words, place, found.text)
	}
	if task == harnessbench.FindDescription && 0 < place && !strings.HasPrefix(why, "you called it ") {
		t.Errorf("%s found %s, which only Dana's words describe, as %q", self.name, wanted, why)
	}
	nowFinds, nowLinked := counted()
	if nowFinds != finds+1 {
		t.Errorf("the run of %s counts %d finds after one more, %d before", self.name, nowFinds, finds)
	}
	self.trials = append(self.trials, harnessbench.FindTrial{Provenance: self.pins, Strength: self.strength, TaskId: fmt.Sprintf("%s-%d", task, len(self.trials)),
		Task: task, Place: place, Linked: linked < nowLinked})
}

// Where wanted stands among the files a find printed, from 1, and why it is there.
func userFile10Place(result, wanted string) (int, string) {
	place := 0
	for line := range strings.Lines(result) {
		path, why, row := strings.Cut(strings.TrimSpace(line), " — ")
		if !row {
			continue
		}
		place++
		if path == wanted {
			return place, why
		}
	}
	return 0, ""
}

// The finds a history link served.
func (self *userFile10Model) linkedCount() uint64 {
	count := uint64(0)
	for _, trial := range self.trials {
		if trial.Linked {
			count++
		}
	}
	return count
}

// Every find task, on this model.
func (self *userFile10Model) findAll(ctx context.Context, t testing.TB, reach *userFileReach, harbour *userFileRepo) {
	t.Helper()
	word := func(long, short string) string {
		if self.weak() {
			return short
		}
		return long
	}
	for _, file := range userFile10History {
		self.find(ctx, t, reach, harnessbench.FindDescription, "Where is "+file.described+"?", word(file.described, file.short), harbour.shown(file.path))
	}
	for _, file := range userFile10Names {
		self.find(ctx, t, reach, harnessbench.FindName, "Look up "+file.words+" for me.", word(file.words, file.short), harbour.shown(file.path))
	}

	// its own workspace: files moved since they were written, files an ignore file names, and files it makes as it goes
	id := func(what string, index int) string { return fmt.Sprintf("%s-%s-%d", self.strength, what, index) }
	setup := []*computetest.ScriptedToolCall{self.write(t, id("rules", 0), ".gitignore", "exports/\n*.bak\n"), self.git(t, id("init", 0), "init")}
	for index, path := range userFile10Ignored {
		setup = append(setup, self.write(t, id("ignored", index), path, userFile10Text))
	}
	for index, names := range userFile10Renamed {
		setup = append(setup, self.write(t, id("draft", index), names[0], fmt.Sprintf("%s%d\n", userFile10Text, index)), self.git(t, id("add", index), "add", names[0]),
			self.git(t, id("move", index), "mv", names[0], names[1]))
	}
	made := self.ask(ctx, t, reach, "Set up the watch office's folder.", true, setup...)
	for _, step := range setup {
		if done := made.call(t, step.Id); done.failed {
			t.Fatalf("%s could not set up its folder: %s", self.name, done.text)
		}
	}
	for _, names := range userFile10Renamed {
		words := userFile10Words(names[0])
		self.find(ctx, t, reach, harnessbench.FindRenamed, "Fetch the "+words+" page.", words, names[1])
	}
	for index, path := range userFile10Fresh {
		words := userFile10Words(path)
		self.find(ctx, t, reach, harnessbench.FindFresh, "Start the "+words+" page and show it.", words, path, self.write(t, id("fresh", index), path, userFile10Text))
	}
	for _, path := range userFile10Ignored {
		words := userFile10Words(path)
		self.find(ctx, t, reach, harnessbench.FindIgnored, "Is the "+words+" file still there?", words, path)
	}
}

// How long files another program writes in Dana's folder stay unfound, from before each write.
func outsideUserFile10(ctx context.Context, t testing.TB, reach *userFileReach, count int) []time.Duration {
	t.Helper()
	folder := reach.watchFolder(ctx, t, "notes", map[string]string{"first.md": userFile10Text})
	windows := []time.Duration{}
	for index := range count {
		name := fmt.Sprintf("buoy-%03d.md", index)
		began := time.Now()
		if err := os.WriteFile(filepath.Join(folder, name), []byte(userFile10Text), 0o600); err != nil {
			t.Fatal(err)
		}
		awaitUserFile10Found(ctx, t, reach, began, name, "/notes/"+name)
		windows = append(windows, time.Since(began))
	}
	return windows
}

// How long build1's pushes stay unfound on the laptop, from when each landed. The first find after it already gives it.
func pushedUserFile10(ctx context.Context, t testing.TB, reach *userFileReach, harbour *userFileRepo, count int) []time.Duration {
	t.Helper()
	build1 := *harbour
	build1.repo = openUserFileWriter(ctx, t, reach.network.Devices()[1]).Repo(harbour.id)
	windows, late := []time.Duration{}, 0
	for index := range count {
		name := fmt.Sprintf("beacon-%03d.md", index)
		build1.save(ctx, t, "log/"+name, userFile10Text)
		began := time.Now()
		if awaitUserFile10Found(ctx, t, reach, began, name, harbour.url("log/"+name)) != 1 {
			late++
		}
		windows = append(windows, time.Since(began))
	}
	if late != 0 {
		t.Errorf("%d of build1's %d pushes were missing from the first find after they landed", late, count)
	}
	return windows
}

// Finds name in Dana's app until a path that ends so is there, and answers how many finds that took.
func awaitUserFile10Found(ctx context.Context, t testing.TB, reach *userFileReach, began time.Time, name, ends string) int {
	t.Helper()
	for finds := 1; ; finds++ {
		found := findUserFiles(t, reach.desk.app, map[string]any{"query": name})
		if slices.ContainsFunc(found.Files, func(file *sidecar.FileFindMatch) bool { return strings.HasSuffix(file.Path, ends) }) {
			return finds
		}
		if err := ctx.Err(); err != nil || userFile10GiveUp < time.Since(began) {
			t.Fatalf("%s is not found %s after it was written, by %d finds: %v", name, time.Since(began), finds, err)
		}
	}
}

// What Dana and the agent do to one file. An open comes before its save, and a read before its write.
type userFile10Act string

const (
	userFile10Opens  userFile10Act = "she opens"
	userFile10Saves  userFile10Act = "she saves"
	userFile10Reads  userFile10Act = "it reads"
	userFile10Writes userFile10Act = "it writes"
)

// Every order of the four.
func userFile10Orders() [][]userFile10Act {
	return [][]userFile10Act{
		{userFile10Opens, userFile10Saves, userFile10Reads, userFile10Writes},
		{userFile10Opens, userFile10Reads, userFile10Saves, userFile10Writes},
		{userFile10Opens, userFile10Reads, userFile10Writes, userFile10Saves},
		{userFile10Reads, userFile10Opens, userFile10Saves, userFile10Writes},
		{userFile10Reads, userFile10Opens, userFile10Writes, userFile10Saves},
		{userFile10Reads, userFile10Writes, userFile10Opens, userFile10Saves},
	}
}

// Dana's editor in the agent's own session, the agent, and what each crossing came to.
type userFile10Cross struct {
	reach   *userFileReach
	harbour *userFileRepo
	notes   *open6Notes
	files   *open6Files
	agent   sidecar.HarnessAgent
	made    []harnessbench.FindCrossing
	// What Dana was shown of her files, as the session's Coverage is to count it.
	tally *sidecar.RunFileCounts
}

// Starts the agent that crosses between Dana's files and the network's, and the notes of what each crossing came to.
func newUserFile10Cross(ctx context.Context, t testing.TB, reach *userFileReach, harbour *userFileRepo) *userFile10Cross {
	t.Helper()
	reach.desk.app.SetFileHost(userFile10Picker{})
	return &userFile10Cross{reach: reach, harbour: harbour, notes: &open6Notes{repo: harbour.repo, url: harbour.remote}, files: &open6Files{device: "laptop", app: reach.desk.app},
		agent: reach.desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-crosses", Model: userParDeskModelName(userFile10Strong),
			Tools: []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite}}),
		tally: &sidecar.RunFileCounts{}}
}

// The laptop's own save sheet, where Dana takes the folder she is offered.
type userFile10Picker struct{}

func (self userFile10Picker) Export(string) (string, error) {
	return `{"kind":"folder","target":"reports"}`, nil
}
func (self userFile10Picker) Share(string) (string, error) {
	return `{"kind":"share","target":"a colleague"}`, nil
}

// Crosses every order on two lines and on one, and a conflict once with each of Dana's choices. It answers the orders.
func (self *userFile10Cross) all(ctx context.Context, t testing.TB) []string {
	t.Helper()
	names := []string{}
	for index, order := range userFile10Orders() {
		name := strings.Trim(fmt.Sprint(order), "[]")
		names = append(names, name)
		self.cross(ctx, t, name, order, false, "")
		choice := ""
		switch index {
		case 2:
			choice = "resolve"
		case 4:
			choice = "copy"
		}
		self.cross(ctx, t, name, order, true, choice)
	}
	for _, choice := range []string{"theirs", "mine"} {
		self.cross(ctx, t, names[2], userFile10Orders()[2], true, choice)
	}
	return names
}

// Adds said to the end of text's line that starts with start.
func userFile10Edit(t testing.TB, text, start, said string) string {
	t.Helper()
	lines := strings.SplitAfter(text, "\n")
	at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, start) })
	if at < 0 {
		t.Fatalf("the crossed file lost its line %q: %q", start, text)
	}
	lines[at] = strings.TrimSuffix(lines[at], "\n") + said + "\n"
	return strings.Join(lines, "")
}

// One crossing on a file of its own. choice is what Dana does about a conflict, "" where none can come.
func (self *userFile10Cross) cross(ctx context.Context, t testing.TB, name string, order []userFile10Act, sameLine bool, choice string) {
	t.Helper()
	index := len(self.made)
	path := fmt.Sprintf("crossed/berth-%02d.md", index)
	const hers = "first:"
	its := "last:"
	if sameLine {
		its = hers
	}
	danaSaid, agentSaid := fmt.Sprintf(" Dana moored %02d.", index), fmt.Sprintf(" The agent moored %02d.", index)
	self.harbour.save(ctx, t, path, "first: open.\n\nOne.\n\nTwo.\n\nThree.\n\nFour.\n\nlast: open.\n")
	var opened *sidecar.FileEditorResult
	var read, state string
	var readVersion, agentVersion uint64
	args := sidecar.FileOpenArgs{Path: self.harbour.url(path), AgentId: self.agent.Id().String()}
	agentWrite := func(id, text string, base uint64) *computetest.ScriptedToolCall {
		return userToolScriptedCall(t, id, sidecar.HarnessToolEvsWrite, map[string]any{"repo": self.harbour.id.String(), "path": path,
			"content": userFile10Edit(t, text, its, agentSaid), "base_version": base, "message": "Moor it"})
	}
	agentRead := func(id string) *computetest.ScriptedToolCall {
		return userToolScriptedCall(t, id, sidecar.HarnessToolEvsRead, map[string]any{"repo": self.harbour.id.String(), "path": path})
	}
	for _, act := range order {
		switch act {
		case userFile10Opens:
			opened = self.files.open(t, args)
			self.tally.Opens++
			if opened.ReadOnly != "" || opened.State != sidecar.HarnessFileOpened {
				t.Fatalf("Dana's editor opened %s as %+v", path, opened)
			}
		case userFile10Reads:
			id := fmt.Sprintf("cross-read-%d", index)
			if shown := askUserFileSteps(ctx, t, self.reach, self.agent, fmt.Sprintf("Read berth %02d.", index), agentRead(id)).call(t, id); shown.failed {
				t.Fatalf("the agent could not read %s: %s", path, shown.text)
			}
			text, signed := self.notes.head(ctx, t, path)
			read, readVersion = text, signed.Version
		case userFile10Writes:
			id := fmt.Sprintf("cross-write-%d", index)
			prompt := fmt.Sprintf("Moor berth %02d.", index)
			calls := []*computetest.ScriptedToolCall{userParPlan(t, "plan-"+id, prompt), agentWrite(id, read, readVersion)}
			now, signed := self.notes.head(ctx, t, path)
			stale := signed.Version != readVersion
			if stale {
				// refused, it reads what stands and puts its own line there
				calls = append(calls, agentRead(id+"-again"), agentWrite(id+"-anew", now, signed.Version))
			}
			turn := askUserFileSteps(ctx, t, self.reach, self.agent, prompt, calls...)
			if wrote := turn.call(t, id); wrote.failed != stale {
				t.Errorf("in %q the agent's write on version %d of %d answered %q", name, readVersion, signed.Version, wrote.text)
			}
			if wrote := turn.call(t, calls[len(calls)-1].Id); wrote.failed {
				t.Fatalf("the agent could not write %s: %s", path, wrote.text)
			}
			_, signed = self.notes.head(ctx, t, path)
			agentVersion = signed.Version
		case userFile10Saves:
			saved := self.save(t, opened, userFile10Edit(t, opened.Text, hers, danaSaid), "")
			crossed := agentVersion != 0 && opened.VersionNumber < agentVersion
			want := sidecar.HarnessFileSaved
			if crossed && sameLine {
				want = sidecar.HarnessFileConflict
			} else if crossed {
				want = sidecar.HarnessFileMerged
			}
			if saved.State != want {
				t.Errorf("in %q Dana's save of %s answered %s, want %s", name, path, saved.State, want)
			}
			if state = saved.State; state == sidecar.HarnessFileConflict {
				text := ""
				if choice == "resolve" {
					now, _ := self.notes.head(ctx, t, path)
					text = userFile10Edit(t, now, hers, danaSaid)
				}
				state = self.save(t, opened, text, choice).State
			}
			if index == 0 {
				// she takes a copy of what she saved once, which Coverage counts too
				if _, err := self.files.app.Files().Export(opened.SessionId, "export"); err != nil {
					t.Fatalf("export %s: %v", path, err)
				}
				self.tally.Exports++
			}
		}
	}
	self.files.leave(t, opened.SessionId)

	// both edits are in the file, or where her choice says: her copy, her draft, or the version she wrote over
	text, _ := self.notes.head(ctx, t, path)
	kept := []string{text}
	switch choice {
	case "copy":
		copied, _ := self.notes.head(ctx, t, strings.TrimSuffix(path, ".md")+" (my copy).md")
		kept = append(kept, copied)
	case "theirs":
		again := self.files.open(t, args)
		self.tally.Opens++
		if again.State != sidecar.HarnessFileDraft {
			t.Errorf("Dana's own edit of %s is kept as %q, want a draft", path, again.State)
		}
		kept = append(kept, again.Text)
		if err := self.files.app.Files().Discard(again.SessionId); err != nil {
			t.Fatalf("drop the draft of %s: %v", path, err)
		}
	case "mine":
		var before bytes.Buffer
		if _, err := self.harbour.repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: agentVersion}, &before); err != nil {
			t.Fatalf("read the version Dana wrote over: %v", err)
		}
		kept = append(kept, before.String())
	}
	crossing := harnessbench.FindCrossing{Order: name, SameLine: sameLine, Edits: 2}
	for _, said := range []string{danaSaid, agentSaid} {
		if !strings.Contains(strings.Join(kept, "\n"), said) {
			crossing.Lost++
			t.Errorf("in %q, on one line %t, chosen %q, the edit%q is lost from %q (her save %s)", name, sameLine, choice, said, kept, state)
		}
		if choice == "" || choice == "resolve" {
			if strings.Count(text, said) != 1 {
				t.Errorf("in %q, on one line %t, the file holds the edit%q %d times: %q", name, sameLine, said, strings.Count(text, said), text)
			}
		}
	}
	self.made = append(self.made, crossing)
}

// Saves from Dana's editor and counts what she is told of it.
func (self *userFile10Cross) save(t testing.TB, opened *sidecar.FileEditorResult, text, choice string) *sidecar.FileEditorResult {
	t.Helper()
	saved := self.files.save(t, opened.SessionId, text, choice)
	switch saved.File().Action {
	case sidecar.HarnessFileSaved, sidecar.HarnessFileCopied:
		self.tally.Saves++
	case sidecar.HarnessFileMerged:
		self.tally.Merges++
	case sidecar.HarnessFileConflict:
		self.tally.Conflicts++
	case sidecar.HarnessFileDraft:
		self.tally.Drafts++
	default:
		t.Errorf("a save answered %+v", saved)
	}
	return saved
}

// What the run's newest Coverage counts, as Dana's phone reads it from the vault and an agent outside the Harness through
// run_coverage. No Coverage of the run may hold a name, a word or a text of the bench's.
func (self *userFileReach) userFile10Coverage(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, runId sidecar.Id) *protocol.FileCounts {
	t.Helper()
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the runs' Coverage on the phone: %v", err)
	}
	private := []string{"heron-ledger", "moored", "crossed/", "berth-", "buoy-", "beacon-"}
	for _, file := range userFile10History {
		private = append(private, file.path, filepath.Base(file.path), file.described, file.short)
	}
	for _, file := range userFile10Names {
		private = append(private, file.path, filepath.Base(file.path), file.words)
	}
	for _, path := range slices.Concat(userFile10Fresh, userFile10Ignored) {
		private = append(private, path, userFile10Words(path))
	}
	for _, names := range userFile10Renamed {
		private = append(private, names[0], names[1], userFile10Words(names[0]))
	}
	var newest *protocol.Coverage
	newestSeq := uint64(0)
	for _, entry := range self.phoneRecord.Reader().Entries(self.vaultId) {
		header := entry.Header.Header
		if entry.Kind() != sidecar.RecordKindCoverage || !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		body := &protocol.Coverage{}
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatal("the phone cannot read a Coverage entry of the bench's")
		}
		for _, value := range private {
			if bytes.Contains(bytes.ToLower(entry.Body), []byte(strings.ToLower(value))) {
				t.Errorf("a Coverage entry holds %q", value)
			}
		}
		if newestSeq < header.GetSeq() {
			newest, newestSeq = body, header.GetSeq()
		}
	}
	if newest.GetFiles() == nil {
		t.Fatalf("the run's newest Coverage counts none of its files: %v", newest)
	}
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "run_coverage", Arguments: map[string]any{"run": sidecar.EvsKeyId(runId), "untrusted": "include"}})
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("run_coverage answered %+v, %v", reply, err)
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Data struct {
			Rows []struct {
				Files *sidecar.RunFileCounts `json:"files"`
			} `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal(encoded, &answer); err != nil || len(answer.Data.Rows) != 1 || !proto.Equal(answer.Data.Rows[0].Files.Coverage(), newest.GetFiles()) {
		t.Errorf("run_coverage answers %s of counts %v: %v", encoded, newest.GetFiles(), err)
	}
	return newest.GetFiles()
}
