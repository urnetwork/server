//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-18: the device's own local model on every surface that lists models, and where it stands among the others. The
// world is user_pick_fixture_test.go's, on a build that also ships Gemma 4 12B, and the tags are worked out again from the
// release's files by user_pick_published_test.go's reader.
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
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	// The model of a desktop with 32 GiB, which no projection covers.
	userPickGemma12b = "local-gemma-4-12b-off"
	// what the router says of a model the person's own list of allowed models leaves out
	userPickNotAllowed = "no glob of allow matches it"
	// how the console paints a row that runs on this device
	userPickHighlight = "\x1b[1;36m"
)

// A desktop with half of userPickDesktop's memory, and none of it the graphics processor's own.
var userPickSmallDesktop = sidecar.InferDeviceCapabilities{Platform: "linux/amd64", Class: sidecar.InferDeviceClassDesktop, MemoryByteCount: 32 * userPickGib}

// Gives one case figures of its own for these combinations on task, in place of the shared ones where there are any.
func replaceUserPickFigures(t *testing.T, task sidecar.PickerTask, figures ...userPickFigure) {
	t.Helper()
	shared := userPickFigures[task]
	replaced := slices.DeleteFunc(slices.Clone(shared), func(figure userPickFigure) bool {
		return slices.ContainsFunc(figures, func(other userPickFigure) bool { return other.combination == figure.combination })
	})
	userPickFigures[task] = append(replaced, figures...)
	t.Cleanup(func() { userPickFigures[task] = shared })
}

// The fixture's release with a price line, and no projection, for the two local models it leaves out.
func userPickOwnRelease() *sidecar.PickerRelease {
	release := userPickRelease()
	for _, line := range []struct {
		id    string
		watts int64
	}{{id: userPickGemma12b, watts: 150}, {id: userPickGemmaE2b, watts: 5}} {
		release.Models = append(release.Models, sidecar.PickerModel{Id: line.id, Route: "local", Provider: "local", Family: "gemma", Serving: "fixture", Open: true,
			Price: sidecar.PickerPrice{Watts: line.watts}})
	}
	return release
}

// Ships Gemma 4 12B with the build, beside the models the fixture's build has, and release as its projections. Devices
// enrolled after it read both.
func shipUserPickRelease(t testing.TB, release *sidecar.PickerRelease) {
	t.Helper()
	manifest := newUserPickEngine(t, userPickDesktop).Manifest()
	model := computetest.ScriptedManifestModel("gemma-4-12b")
	model.MinMemoryByteCount = 32 * userPickGib
	manifest.Models = append(manifest.Models, model)
	sidecar.UseInferReleaseManifestForTest(t, manifest)
	sidecar.UseInferReleaseProjectionsForTest(t, release)
}

// A person who has the release's projections file and nothing else.
func readUserPickRelease(t testing.TB, release *sidecar.PickerRelease) *userPickReader {
	t.Helper()
	document, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	return newUserPickReader(t, document, nil)
}

// Holds the device's own model to its place in the picker of every type, as the app opens it and under Show all, which is
// also what stands beside every combination a person puts together (T48): the first row, on this device, free, with the
// tag the published figures give. refused is the policy's reason where the policy has the row greyed.
func (self *userPickSeat) checkOwn(t testing.TB, when string, reader *userPickReader, own, refused string) {
	t.Helper()
	for _, task := range sidecar.PickerTasks() {
		for _, all := range []bool{false, true} {
			where := fmt.Sprintf("%s's %s, all %t, %s", self.name, task.Label(), all, when)
			view := self.picker(t, task, all)
			if len(view.Rows) == 0 || view.Rows[0].Id != own {
				t.Errorf("%s opens with %v, want %s", where, userPickIds(view.Rows), own)
				continue
			}
			row := view.Rows[0]
			if !row.Own || !row.Local || !row.Free || row.Group != userPickOnDevice || row.Price != userPickLocalPrice || row.Privacy != "on this device" ||
				row.Worker.Kind != sidecar.InferCatalogKindLocal {
				t.Errorf("%s has its own model as %+v", where, row)
			}
			text := reader.tag(task, own)
			if shown := userPickTagText(&row.Tag); shown != text {
				t.Errorf("%s has its own model with %q, want %q", where, shown, text)
			}
			disabled := refused
			if strings.HasPrefix(text, "Can't do ") {
				disabled = text
			}
			passes := row.Tag.Display != ""
			if row.Disabled != disabled || (row.Rank != 0) != (passes && disabled == "") || slices.Contains(view.Recommendations, own) != (passes && disabled == "") {
				t.Errorf("%s has its own model disabled %q, ranked %d, recommended %v, want it disabled %q", where, row.Disabled, row.Rank, view.Recommendations, disabled)
			}
			for index, other := range view.Rows[1:] {
				if other.Own {
					t.Errorf("%s has %s as its own model too, at %d", where, other.Id, index+1)
				}
			}
		}
	}
}

// Asks the app for an agent of task on model with these tools.
func (self *userPickSeat) toolAgent(t testing.TB, ctx context.Context, name string, task sidecar.PickerTask, model string, tools ...string) *userPlanChat {
	t.Helper()
	parent := self.workspace(t)
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	spec, err := json.Marshal(map[string]any{"name": name, "model": model, "task": task, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	id, err := view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s on %s: %v", name, self.name, err)
	}
	return &userPlanChat{name: name, parent: parent, view: view, id: id, events: events}
}

// One line of what models_list answers an agent.
type userPickListed struct {
	Name     string `json:"name"`
	Session  string `json:"session"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Local    bool   `json:"local"`
	Free     bool   `json:"free"`
	Tags     map[sidecar.PickerTask]struct {
		Display   string `json:"display"`
		Status    string `json:"status"`
		Projected bool   `json:"projected"`
		Measured  string `json:"measured"`
	} `json:"tags"`
}

// A turn of the worker at Chutes that calls one tool, as the answer to the message match names.
func userPickCallTurn(match *computetest.ScriptedMatch, id, name, arguments string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: arguments}},
		Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}
}

// A turn of the worker at Chutes that ends the run with text.
func userPickSaidTurn(match *computetest.ScriptedMatch, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, Text: []string{text}, Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}
}

// What the worker at Chutes read as the result of its call of that id, and the whole message it stood in.
func (self *userPickWorld) toolResult(t testing.TB, id string) string {
	t.Helper()
	for _, call := range slices.Backward(self.chutes.Calls()) {
		for _, message := range call.Request.Messages {
			if message.ToolCallId == id {
				return message.Text()
			}
		}
	}
	t.Fatalf("no call to Chutes carries the result of %s", id)
	return ""
}

// The models an agent on this device reads with models_list, which the agent asks for in one exchange.
func (self *userPickSeat) listedModels(t testing.TB, ctx context.Context, chat *userPlanChat, model string) []*userPickListed {
	t.Helper()
	const id, answer = "list-models", "I read the list."
	if err := self.world.chutes.Script(userPickCallTurn(&computetest.ScriptedMatch{Model: model}, id, "models_list", "{}"),
		userPickSaidTurn(&computetest.ScriptedMatch{Model: model, AfterToolCallId: id}, answer)); err != nil {
		t.Fatal(err)
	}
	self.exchange(t, ctx, chat, userPickQuestion, "Which models could you call?", answer)
	return readUserPickListed(t, self.world.toolResult(t, id))
}

// The models an agent's models_list answered.
func readUserPickListed(t testing.TB, result string) []*userPickListed {
	t.Helper()
	from, to := strings.Index(result, "{"), strings.LastIndex(result, "}")
	list := struct {
		Models []*userPickListed `json:"models"`
	}{}
	if from < 0 || to < from {
		t.Fatalf("models_list answers %q", result)
	}
	if err := json.Unmarshal([]byte(result[from:to+1]), &list); err != nil || len(list.Models) == 0 {
		t.Fatalf("models_list answers %q: %v", result, err)
	}
	return list.Models
}

// One painted cell of the console with its colors, which userPar12Screen drops.
var userPickPainted = regexp.MustCompile("\x1b\\[([0-9]+);([0-9]+)H((?:\x1b\\[[0-9;]*m|[^\x1b])*)")

// Holds the console's list to view, row by row, each in the highlight color where it runs on this device and in no color
// where it doesn't.
func checkUserPickConsole(t testing.TB, frame string, view *sidecar.InferPicker) {
	t.Helper()
	painted := map[int]string{}
	for _, cell := range userPickPainted.FindAllStringSubmatch(frame, -1) {
		if at, err := strconv.Atoi(cell[1]); err == nil && cell[3] != "" {
			painted[at] = cell[3]
		}
	}
	lines := []string{}
	for _, at := range slices.Sorted(maps.Keys(painted)) {
		if plain := userPar12Color.ReplaceAllString(painted[at], ""); strings.HasPrefix(plain, "› ") || strings.HasPrefix(plain, "  ") {
			lines = append(lines, painted[at])
		}
	}
	rows := []*sidecar.InferPickerRow{}
	for _, id := range view.Recommendations {
		rows = append(rows, view.Entry(id))
	}
	rows = append(rows, userPickByTier(view)...)
	if len(lines) < len(rows) {
		t.Errorf("the console lists %d of %d rows:\n%s", len(lines), len(rows), strings.Join(lines, "\n"))
		return
	}
	for index, row := range rows {
		plain := userPar12Color.ReplaceAllString(lines[index], "")
		if !strings.Contains(plain, row.Worker.Name) || row.Free && !strings.Contains(plain, userPickLocalPrice) {
			t.Errorf("the console's row %d reads %q, want %s", index, plain, row.Id)
		}
		if strings.HasPrefix(lines[index], userPickHighlight) != row.Local || strings.Contains(lines[index], "\x1b[") != row.Local {
			t.Errorf("the console paints %s, local %t, as %q", row.Id, row.Local, lines[index])
		}
	}
}

// Every listing starts with the device's own model, which is free and sends nothing anywhere. It is Best where nothing
// does more for the person's money and time, the private choice where something does, and greyed or without a number where
// it can't do the work, and never missing.
func TestE2eUserPick18(t *testing.T) {
	const (
		bench    = "tags-2026-12"
		day      = "2026-12-20"
		ownBest  = userPickBestWhy + " · Local · free"
		cant     = "Can't do big builds"
		hardBugs = "Not recommended for hard bugs"
		filesE4b = "Free: no charge, electricity only; finishes fewer, 53% against 91%, and takes about 11 times as long."
	)
	replaceUserPickFigures(t, sidecar.PickerFiles,
		userPickFigure{combination: userPickGemmaE4b, successPct: 53, ratio: 13.5, minutes: 11},
		userPickFigure{combination: userPickQwen + userPickMentor + userPickQwenBig, successPct: 85, ratio: 19.2, minutes: 1.2},
		userPickFigure{combination: userPickQwen + userPickFallback + userPickQwenBig, successPct: 85, ratio: 12.5, minutes: 1.1})
	qualification := readUserPlanQualification(t, "PICK-18", 2, "hosted")
	var published *harnessbench.TagPublication
	runUserPickBench(t, bench, func(t testing.TB, ctx context.Context, bench *userPickBench) {
		bench.release = userPickOwnRelease()
		bench.measure(ctx, userPickArm{task: sidecar.PickerChat, combination: userPickBaseline, date: day, passes: 23, spent: userPickBenchSpent(1), takes: 4 * time.Minute})
		// its electricity is under a tenth of what the floor of its tokens charges it
		bench.measure(ctx, userPickArm{task: sidecar.PickerChat, combination: userPickGemmaE2b, date: day, passes: 13, spent: userPickBenchSpent(15), takes: 16 * time.Minute})
		published = bench.publication(t)
	})
	closing := newCaseClose(t, "PICK-18", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		release := userPickOwnRelease()
		shipUserPickRelease(t, release)
		reader := readUserPickRelease(t, release)
		dana := world.enrollAlone(t, ctx, "dana-own", 2, nil)
		sam := world.enrollAlone(t, ctx, "sam-own", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		small := world.seat(t, ctx, closing, "the 32 GiB desktop", dana.devices[1], userPickSmallDesktop)
		laptop := world.seat(t, ctx, closing, "sam's laptop", sam.devices[0], userPickLaptop)
		phone := world.seat(t, ctx, closing, "sam's phone", sam.devices[1], userPickPhone)
		unspent := []func(){world.watchBalance(t, ctx, desktop.device), world.watchBalance(t, ctx, laptop.device)}
		owns := []struct {
			seat *userPickSeat
			own  string
		}{{seat: desktop, own: userPickGemma26b}, {seat: small, own: userPickGemma12b}, {seat: laptop, own: userPickGemmaE4b}, {seat: phone, own: userPickGemmaE2b}}
		for _, each := range owns {
			each.seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickEngy)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Holds, and step 6: on each device and every type the first row is the device's own model, and each tag is the one
		// its electricity, and never less than a hundredth of the reference price a token, gives.
		for _, each := range owns {
			each.seat.checkOwn(t, "at first", reader, each.own, "")
			reader.checkPicker(t, each.seat)
			recommended := readUserBotAgentsJson[struct {
				Name string `json:"name"`
			}](t, each.seat.app.Models().Recommended)
			if recommended.Name != each.own {
				t.Errorf("%s recommends %q for itself, want %s", each.seat.name, recommended.Name, each.own)
			}
			listing := readUserBotAgentsJson[sidecar.InferModelsListing](t, each.seat.app.Models().Catalog)
			if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
				return entry.Name == each.own && entry.Kind == sidecar.InferCatalogKindLocal && entry.Unavailable == ""
			}) {
				t.Errorf("%s's catalog lacks %s", each.seat.name, each.own)
			}
		}

		// Step 1: Operations. The most private row is Best already, so no other says it is.
		ops := desktop.picker(t, sidecar.PickerOps, false)
		checkUserPickCards(t, "the desktop's Operations", ops, userPickCard{id: userPickGemma26b, tag: "35×" + userPickProjected, why: ownBest})
		desktop.show(t, "Operations", ops)
		closing.Screens().Says(desktop.name, "Operations", userPickLocalPrice, "35×"+userPickProjected, ownBest)

		// Step 2: Files and data. A pair in verified hardware shows the same 35×, and the more private row leads.
		files := desktop.picker(t, sidecar.PickerFiles, false)
		tied := userPickGemma26b + userPickMentor + userPickQwenBig
		checkUserPickCards(t, "the desktop's Files and data", files, userPickCard{id: userPickGemma26b, tag: "35×" + userPickProjected, why: ownBest})
		for _, want := range []struct {
			id, tag, group string
			rank           int
		}{
			{id: userPickGemma26b, tag: "35×" + userPickProjected, group: userPickOnDevice, rank: 1},
			{id: tied, tag: "35×" + userPickProjected, group: userPickInTee, rank: 2},
			{id: userPickQwen, tag: "20×" + userPickProjected, group: userPickInTee, rank: 3},
		} {
			if row := files.Entry(want.id); row == nil || row.Tag.Display != want.tag || row.Group != want.group || row.Rank != want.rank {
				t.Errorf("Files and data has %s as %+v, want %+v", want.id, row, want)
			}
		}

		// Step 3: Hard bugs, where it finishes too little to have a number and keeps its place.
		bugs := desktop.picker(t, sidecar.PickerHardBug, false)
		checkUserPickCards(t, "the desktop's Hard bugs", bugs, userPickCard{id: userPickQwen, tag: "4.0×" + userPickProjected, why: userPickBestWhy})
		if row := bugs.Entry(userPickGemma26b); row == nil || row.Tag.Display != "" || row.Tag.Status != hardBugs || row.Disabled != "" {
			t.Errorf("Hard bugs has the desktop's own model as %+v", row)
		}
		desktop.show(t, "Hard bugs", bugs)
		closing.Screens().Says(desktop.name, "Hard bugs", userPickLocalPrice, hardBugs, "4.0×"+userPickProjected)

		// Step 4: Sam's laptop. On Big builds it is the one row that can't do them and shows, and it can't be picked.
		build := laptop.picker(t, sidecar.PickerBuild, false)
		if ids := userPickGroup(build, userPickOnDevice); len(ids) == 0 || ids[0] != userPickGemmaE4b {
			t.Errorf("Big builds lists %v on the laptop", ids)
		}
		for _, row := range build.Rows {
			if (row.Disabled != "") != (row.Id == userPickGemmaE4b) {
				t.Errorf("Big builds lists %s, disabled %q", row.Id, row.Disabled)
			}
		}
		if row := build.Entry(userPickGemmaE4b); row == nil || row.Disabled != cant || row.Tag.Display != "" {
			t.Errorf("Big builds has the laptop's own model as %+v", row)
		} else if err := laptop.pick(sidecar.PickerBuild, row); err == nil || len(laptop.picks(t)) != 0 {
			t.Errorf("the greyed model was picked for Big builds: %v, %v", err, laptop.picks(t))
		}
		if hidden := userPickGemmaE4b + userPickMentor + userPickQwenBig; build.Entry(hidden) != nil || laptop.picker(t, sidecar.PickerBuild, true).Entry(hidden) == nil {
			t.Errorf("%s is not hidden on Big builds, or not under Show all either", hidden)
		}
		laptop.show(t, "Big builds", build)
		closing.Screens().Says(laptop.name, "Big builds", userPickLocalPrice, cant)
		checkUserPickCards(t, "the laptop's Chat", laptop.picker(t, sidecar.PickerChat, false), userPickCard{id: userPickGemmaE4b, tag: "42×" + userPickProjected, why: ownBest})

		// Step 5: Files and data on the laptop, where others do more and none is as private.
		laptopFiles := laptop.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the laptop's Files and data", laptopFiles,
			userPickCard{id: userPickQwen, tag: "20×" + userPickProjected, why: userPickBestWhy},
			userPickCard{id: userPickGemmaE4b, tag: "13×" + userPickProjected,
				why: "Most private · Local · free · stays on this device · 5th for Files and data · Best 20×" + userPickProjected})
		if row := laptopFiles.Entry(userPickGemmaE4b); row == nil || row.Tag.Detail != filesE4b || row.Rank != 5 {
			t.Errorf("Files and data has the laptop's own model as %+v, want %q", row, filesE4b)
		}

		// Step 6: no figure covers the phone's model or the 32 GiB desktop's. The smaller one that desktop also runs has its
		// own tags, below it.
		for _, seat := range []*userPickSeat{phone, small} {
			view := seat.picker(t, sidecar.PickerFiles, false)
			seat.show(t, "Files and data", view)
			closing.Screens().Says(seat.name, "Files and data", userPickLocalPrice, userPickNoTag)
		}
		for _, task := range sidecar.PickerTasks() {
			view := small.picker(t, task, true)
			below := slices.Index(userPickGroup(view, userPickOnDevice), userPickGemmaE4b)
			if row := view.Entry(userPickGemmaE4b); below < 1 || row.Own || userPickTagText(&row.Tag) != reader.tag(task, userPickGemmaE4b) {
				t.Errorf("the 32 GiB desktop has Gemma 4 E4B on %s at %d as %+v", task.Label(), below, row)
			}
		}

		// Step 7: the same rows at Dana's terminal, in the console and in what an agent reads.
		cli := desktop.consoleTerminal(t, ctx)
		output := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerFiles), "--json")
		raw := struct {
			Rows []map[string]any `json:"rows"`
		}{}
		if err := json.Unmarshal([]byte(output), &raw); err != nil || len(raw.Rows) != len(files.Rows) {
			t.Fatalf("ur models --json lists %d rows, want %d: %v\n%s", len(raw.Rows), len(files.Rows), err, output)
		}
		for index, row := range files.Rows {
			got := raw.Rows[index]
			rank, _ := got["rank"].(float64)
			if got["id"] != row.Id || got["local"] != row.Local || got["free"] != row.Free || int(rank) != row.Rank {
				t.Errorf("ur models --json has %v, %v, %v, %v at %d, want %s, %t, %t, %d", got["id"], got["local"], got["free"], got["rank"], index, row.Id, row.Local, row.Free, row.Rank)
			}
		}
		if first := raw.Rows[0]; first["id"] != userPickGemma26b || first["local"] != true || first["free"] != true || first["rank"] != 1.0 {
			t.Errorf("ur models --json starts with %v", first)
		}
		listed := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerFiles))
		closing.Screens().Showed(desktop.name, "ur models", listed)
		closing.Screens().Says(desktop.name, "ur models", sidecar.ModelTierEnterprise.Words(), userPickLocalPrice+" · on this device · 35×"+userPickProjected)

		window := openUserPar12Console(ctx, t, "desk-own", cli.command(ctx, cli.executable, "harness", "--agent", "desk-own", "--task="+string(sidecar.PickerFiles)))
		window.open(ctx, t, "Model")
		desktop.awaitFor(t, ctx, window, sidecar.PickerFiles)
		frame := ""
		window.await(ctx, t, "the whole list", func(screen *userPar12Screen) bool {
			frame = window.painted()
			return screen.holds("Show all") && parseUserPar12Screen(frame).painted()
		})
		checkUserPickConsole(t, frame, files)
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		window.leave(ctx, t)

		models := desktop.listedModels(t, ctx, desktop.toolAgent(t, ctx, "desk-list", sidecar.PickerFiles, userPickQwen, "models_list"), userPickQwen)
		if first := models[0]; first.Name != userPickGemma26b || !first.Local || !first.Free {
			t.Errorf("models_list starts with %+v", first)
		}
		for index, model := range models {
			if model.Local != model.Free || model.Local && 0 < index && !models[index-1].Local {
				t.Errorf("models_list has %s at %d, local %t, free %t", model.Name, index, model.Local, model.Free)
			}
			for _, task := range sidecar.PickerTasks() {
				tag := model.Tags[task]
				if text := userPickTagText(&sidecar.PickerTag{Display: tag.Display, Status: tag.Status}); text != reader.tag(task, model.Name) {
					t.Errorf("models_list has %s on %s with %q, want %q", model.Name, task, text, reader.tag(task, model.Name))
				}
			}
		}

		// The recommended model of Operations is Dana's in one tap, and her question goes nowhere.
		if err := desktop.pick(sidecar.PickerOps, ops.Entry(userPickGemma26b)); err != nil {
			t.Fatalf("pick the desktop's own model: %v", err)
		}
		before := len(world.chutes.Calls())
		desktop.answerLocal(t, userPickGemma26b, "The pump ran twice.")
		desktop.exchange(t, ctx, desktop.agent(t, ctx, "desk-ops", sidecar.PickerOps, ""), userPickQuestion, "How often did the pump run?", "The pump ran twice.")
		if calls := len(world.chutes.Calls()); calls != before {
			t.Errorf("Chutes took %d calls of a run on the desktop's own model", calls-before)
		}

		// Holds: TEE only and a floor of AP leave the device's own model where it was. A list of allowed models without it
		// greys it, and the row says so.
		seats := []*userPickSeat{desktop, small}
		choose := func(change string, holds func(settings *sidecar.InferModelsSettings) bool) {
			t.Helper()
			if err := desktop.app.Models().SetSettings(change); err != nil {
				t.Fatalf("change the models settings to %s: %v", change, err)
			}
			for _, seat := range seats {
				seat.awaitSettings(t, ctx, change, holds)
			}
		}
		keeps := func(when string, refused string) {
			t.Helper()
			for index, seat := range seats {
				seat.checkOwn(t, when, reader, owns[index].own, refused)
			}
		}
		choose(`{"tee_only":true}`, func(settings *sidecar.InferModelsSettings) bool { return settings.TeeOnly })
		keeps("under TEE only", "")
		choose(`{"tee_only":false,"allow":["chutes-*"]}`, func(settings *sidecar.InferModelsSettings) bool {
			return !settings.TeeOnly && slices.Equal(settings.Allow, []string{"chutes-*"})
		})
		keeps("with only Chutes allowed", userPickNotAllowed)
		row := desktop.picker(t, sidecar.PickerChat, false).Rows[0]
		if row.Worker.RefusedBy != sidecar.ComputeModelRuleAllow {
			t.Errorf("the greyed model is refused by %q", row.Worker.RefusedBy)
		}
		if err := desktop.pick(sidecar.PickerChat, row); err == nil {
			t.Error("the greyed model was picked for Chat")
		}
		desktop.checkRefused(t, ctx, sidecar.ComputeModelRuleAllow, userPickGemma26b)
		choose(`{"allow":["*"]}`, func(settings *sidecar.InferModelsSettings) bool { return slices.Equal(settings.Allow, []string{"*"}) })
		world.savePolicy(t, ctx, dana, `{"compute":{"assurance_floor":"AP","providers":["*"]}}`)
		for _, seat := range seats {
			awaitUserHelp(t, ctx, seat.name+"'s picker under a floor of AP", func() bool { return seat.picker(t, sidecar.PickerFiles, false).Entry(userPickEngy) == nil })
		}
		keeps("under a floor of AP", "")

		// Also: the bench runs Gemma 4 E2B on Chat. It finishes enough there, and Sam's phone recommends it by what was
		// counted.
		measured := newUserPickReader(t, published.Projections, published.Results)
		tag := measured.tag(sidecar.PickerChat, userPickGemmaE2b)
		world.publishTags(t, ctx, published.Results, phone.device, laptop.device)
		if row := phone.awaitTag(t, ctx, sidecar.PickerChat, userPickGemmaE2b, tag); tag != "18×" || row.Tag.Measured != day || row.Tag.Source != bench {
			t.Errorf("the phone's own model shows %+v once it was measured, and the published files give %q", row, tag)
		}
		chat := phone.picker(t, sidecar.PickerChat, false)
		checkUserPickCards(t, "the phone's Chat once its model was measured", chat,
			userPickCard{id: userPickQwen, tag: "21×" + userPickProjected, why: userPickBestWhy},
			userPickCard{id: userPickGemmaE2b, tag: tag, why: "Most private · Local · free · stays on this device · 2nd for Chat · Best 21×" + userPickProjected})
		phone.show(t, "Chat", chat)
		closing.Screens().Says(phone.name, "Chat", userPickLocalPrice, tag)
		phone.checkOwn(t, "once it was measured", measured, userPickGemmaE2b, "")
		measured.checkPicker(t, phone)
		measured.checkPicker(t, laptop)
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		world.checkCalls(t, ctx, closing, small.device, dana.vault, userPickQwen+" tee", userPickQwen+" tee", userPickGemma26b+" local")
		for _, check := range unspent {
			check()
		}
		world.checkNoPlans(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// The end of a case whose people signed in to no plan: the companies that sell one heard nothing from any device, and no
// key the world knows is where it may not be.
func (self *userPickWorld) checkNoPlans(t testing.TB) {
	t.Helper()
	for _, request := range slices.Concat(self.companies.browser.Requests(), self.companies.code.Requests(), self.companies.chat.Requests(), self.companies.grok.Requests()) {
		t.Errorf("a company nobody signed in to was asked %s %s%s", request.Method, request.Host, request.Path)
	}
	self.checkSecrets(t, nil)
}
