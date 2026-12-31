//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The market day DUE-9's agent plans in an hour. Its two parts are ready at 20
// minutes, and five more follow in the order they are worth: one runs in a
// child, one in a job, and one is too long to start.
package sidecare2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	due9NotesPath   = "AGENTS.md"
	due9Notes       = "# Market day\n"
	due9NotesEdited = "# Market day\nBring the tables at eight.\n"
)

// Dana's market day, whose last later item names whose photos.
func due9MarketPlan(photos string) *due6Plan {
	plan := &due6Plan{Goal: "Plan the market day", Done: "Every part of the market plan parses", Deadline: "60 minutes"}
	plan.first("stalls", "Place the stalls", 8)
	plan.first("menu", "Write the menu", 8)
	plan.later("map", "Draw the map", 5)
	plan.later("signs", "Place the signs", 15)
	// a file of the first pass, so keeping it asks the mentor again
	plan.later("prices", "Price the menu", 10).Makes = []string{"menu.json"}
	plan.later("songs", "Pick the songs", 20).Agent = &due6Launch{Instructions: "Pick the songs. Write them to songs.json.",
		Model: due6ModelName("due-child"), Tools: []string{"write", sidecar.AgentToolWorkPlan}, Workspace: "shared"}
	plan.later("photos", photos, 20)
	return plan
}

// The tools a case's agent has, those of the network's repos among them.
func due9Tools() []string {
	return []string{"read", "write", "edit", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite}
}

// A repo of the network's holding one file, which the phone wrote, so the
// laptop has to ask the store for it.
func (self *due6Desk) sharedFile(ctx context.Context, t testing.TB, path, content string) (sidecar.Id, uint64) {
	t.Helper()
	repoId, err := self.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("share the repo of %s: %v", path, err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, repoId)
	// the phone writes only to a repo its own config names
	if _, err := self.phone.core.ConfigFollower().Client().WaitFor(ctx, self.owner.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the repo of %s on the phone: %v", path, err)
	}
	version := uint64(0)
	awaitPassiveVaultT3(t, ctx, path+" from the phone", func(ctx context.Context) (bool, error) {
		written, err := self.phone.core.EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		version = written.PathVersion
		return true, nil
	})
	return repoId, version
}

// The child a run opened, once it holds its answer to the child's model.
func (self *due6Run) child(ctx context.Context, t testing.TB, name string) *due6Run {
	t.Helper()
	spawned := self.await(ctx, t, sidecar.HarnessEventAgentSpawned, 1)
	var id string
	if len(spawned) != 1 || !spawned[0].Decode("child", &id) {
		t.Fatalf("%s opened %d children", self.name, len(spawned))
	}
	return &due6Run{desk: self.desk, agentId: id, name: name, agent: userBotFileAgent(t, self.desk.core, id), changed: make(chan struct{})}
}

// Steps 1 to 4, from the first pass at 20 minutes to the stop at 60.
func due9StopsAtDeadline(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	word := desk.privacy.word("Dana's notes")
	photos := "Collect the photos of " + desk.privacy.word("a later item")
	notes, notesVersion := desk.sharedFile(ctx, t, due9NotesPath, due9Notes+word+"\n")
	albumRepo, _ := desk.sharedFile(ctx, t, "albums.md", "The albums of last year.\n")
	forecastRepo, _ := desk.sharedFile(ctx, t, "forecast.md", "Dry until six.\n")
	albums, forecast := desk.hold.repo(albumRepo), desk.hold.repo(forecastRepo)
	run := desk.agentOf(t, map[string]any{"name": "market", "model": due6ModelName("due-strong"), "mentor": due6ModelName("due-mentor"), "tools": due9Tools()})
	plan := due9MarketPlan(photos)

	songs := &due6Plan{Goal: "Pick the songs", Done: "The songs parse", Deadline: "20 minutes"}
	songs.first("songs", "Pick the songs", 10)
	model := due6ModelName("due-child")
	for _, turn := range []*due6Turn{
		{calls: due6Calls(songs.call(t, "songs-plan", "songs=doing"))},
		{calls: due6Calls(due6Write(t, "songs-write", "songs.json", `{"songs":["waltz"]}`))},
	} {
		desk.script(t, model, turn).stall.Release()
	}
	childAnswer := desk.script(t, model, &due6Turn{text: "The songs are picked."})
	defer childAnswer.stall.Release()
	reviews := []string{"The stalls and the menu cover the ask.", "", "The prices suit the menu."}
	for _, review := range reviews {
		if review != "" {
			desk.script(t, due6ModelName("due-mentor"), &due6Turn{text: review}).stall.Release()
		}
	}

	var child *due6Run
	var parked *sidecar.HarnessParkedCall
	read := func(repo sidecar.Id, path string) map[string]any {
		return map[string]any{"repo": repo.String(), "path": path, "background": true}
	}
	run.play(ctx, t, prompt, []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "stalls=doing"))},
		{at: 10 * time.Minute, calls: due6Calls(
			due6Write(t, "stalls", "stalls.json", `{"stalls":12}`),
			due6Write(t, "menu", "menu.json", `{"menu":["soup","bread"]}`))},
		{at: 20 * time.Minute, calls: due6Calls(plan.call(t, "both", "stalls=done", "menu=done"))},
		{at: 20*time.Minute + 30*time.Second, sees: []string{due6LaterSteer}, calls: due6Calls(
			plan.call(t, "photos", "photos=doing"),
			due6Evs(t, "albums", sidecar.HarnessToolEvsRead, read(albumRepo, "albums.md")),
			due6Evs(t, "forecast", sidecar.HarnessToolEvsRead, read(forecastRepo, "forecast.md")),
			due6Evs(t, "notes", sidecar.HarnessToolEvsWrite, map[string]any{"repo": notes.String(), "path": due9NotesPath, "content": due9NotesEdited + word + "\n", "base_version": notesVersion}))},
		{at: 21 * time.Minute, act: func() {
			albums.awaitAsked(ctx, t)
			forecast.awaitAsked(ctx, t)
			parked = run.await(ctx, t, sidecar.HarnessEventCallParked, 1)[0].ParkedCall()
			if parked == nil || !parked.Later || parked.ToolName != sidecar.HarnessToolEvsWrite {
				t.Fatalf("the app shows the held call %+v", parked)
			}
			desk.phone.open(ctx, t, run)
			desk.phone.approval(ctx, t, parked.ApprovalId)
			child = run.child(ctx, t, "songs")
			childAnswer.reached(ctx, t, "the child that picks the songs")
			// a later item's child writes in a copy of the last checkpoint that is its own (35.7), whatever its launch asked for
			copies := slices.DeleteFunc(desk.folders(t), func(folder string) bool {
				_, err := os.Stat(filepath.Join(folder, "songs.json"))
				return err != nil
			})
			if len(copies) != 1 || copies[0] == run.workspace {
				t.Fatalf("the child wrote its songs in %q; its parent works in %q", copies, run.workspace)
			}
		}, text: "The stalls and the menu are ready."},
		{at: 25 * time.Minute, sees: []string{"Draw the map"}, calls: due6Calls(due6Write(t, "map", "map.json", `{"map":"square"}`))},
		// 3:30, and 15 minutes would end past 3:42
		{at: 30 * time.Minute, text: "The map is drawn."},
		{at: 42*time.Minute + 5*time.Second, sees: []string{"Price the menu"}, lacks: []string{"Place the signs"}, calls: due6Calls(
			due6Write(t, "prices", "menu.json", `{"menu":["soup 3","bread 1"]}`))},
		{at: 43 * time.Minute, clock: "42 of 60 min · finalize", sees: []string{due6FinalizeSteer}, calls: due6Calls(plan.call(t, "late-signs", "signs=doing"))},
		{at: 46 * time.Minute, clock: "43 of 60 min · finalize", sees: []string{"leave later work for the next run"}, text: "The menu has its prices."},
		{wake: func() {
			desk.clock.moveTo(run.requested.Add(54*time.Minute + 5*time.Second))
			forecast.release()
		}, at: 55 * time.Minute, sees: []string{due6WrapSteer, "Dry until six."}, calls: due6Calls(plan.call(t, "later-signs", "signs=doing"))},
		{at: 60*time.Minute + 5*time.Second, clock: "55 of 60 min · wrap-up", sees: []string{"finish the step in hand and deliver what works now"}, act: func() {
			albums.awaitDropped(ctx, t)
			run.await(ctx, t, sidecar.HarnessEventCallResumed, 1)
			childAnswer.stall.Release()
			// the app shows a child in its parent's plan, and opens no feed of the child's own
			if err := child.agent.WaitForIdle(ctx); err != nil {
				t.Fatalf("the child went on past its parent's deadline: %v", err)
			}
		}, calls: due6Calls(due6Write(t, "too-late", "late.json", `{"late":true}`))},
	})
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	left := []string{"Place the signs", "Pick the songs", photos, "evs_write, not approved in time"}
	for name, card := range map[string]*sidecar.HarnessRunCard{"laptop": run.card(t), "phone": desk.phone.card(t, run)} {
		text := strings.Join(card.Lines(), "\n")
		if !slices.Equal(card.Left, left) || !strings.Contains(text, "Delivered at 4:00 pm · first pass and 2 of 5 later items · 3 left for later") ||
			!strings.Contains(text, "Pick the songs · about 20 min · tried, not kept") {
			t.Errorf("the %s's card shows\n%s", name, text)
		}
		stages := []string{}
		for i, result := range card.Results {
			stages = append(stages, result.Stage)
			if i == len(reviews) {
				// the songs, put aside at the stop with the files their child left
				if result.Checks == "passed" || result.Review != "" || result.Checkpoint == "" {
					t.Errorf("the %s's card shows the songs as %+v", name, result)
				}
				continue
			}
			if i > len(reviews) || (result.Review == "") != (reviews[i] == "") || !strings.Contains(result.Review, reviews[i]) {
				t.Errorf("the %s's card holds the review %q of result %d", name, result.Review, i+1)
				continue
			}
			if result.Checks != "passed" || !strings.Contains(result.Detail, "files parse") || result.Checkpoint == "" {
				t.Errorf("the %s's card names no check of %+v", name, result)
			}
		}
		if !slices.Equal(stages, []string{"delivered", "kept", "kept", "tried, not kept"}) {
			t.Errorf("the %s's card shows the results %v", name, stages)
		}
	}
	shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId)
	for _, line := range []string{"Delivered at 4:00 pm · first pass and 2 of 5 later items · 3 left for later", "Left for later · " + strings.Join(left, " · ")} {
		if !strings.Contains(shown, line) {
			t.Errorf("ur harness deadline shows no %q in\n%s", line, shown)
		}
	}
	for path, content := range map[string]string{"stalls.json": `{"stalls":12}`, "menu.json": `{"menu":["soup 3","bread 1"]}`, "map.json": `{"map":"square"}`, "songs.json": "", "late.json": ""} {
		if held := run.file(t, path); held != content {
			t.Errorf("the delivery holds %s as %q, not %q", path, held, content)
		}
	}

	record := run.recorded(ctx, t)
	record.wantBounds(t, "market", due6Bound{Due: 60 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 60 * time.Minute, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
	record.wantSteers(t, due6FirstSteer, due6LaterSteer, due6FinalizeSteer, due6WrapSteer)
	if len(record.results) != len(reviews)+1 {
		t.Fatalf("the record holds the results %+v", record.results)
	}
	last := record.checkpoints[record.results[len(reviews)-1].Checkpoint]
	if string(last["menu.json"]) != run.file(t, "menu.json") || string(last["map.json"]) != run.file(t, "map.json") || last["songs.json"] != nil {
		t.Errorf("the last checkpoint holds %d files that are not the delivery", len(last))
	}
	tried := []string{}
	for checkpoint, files := range record.checkpoints {
		if string(files["songs.json"]) == `{"songs":["waltz"]}` {
			tried = append(tried, checkpoint)
		}
	}
	if !slices.Equal(tried, []string{record.results[len(reviews)].Checkpoint}) {
		t.Errorf("the record keeps the branches %q of the songs that were tried, want %+v", tried, record.results[len(reviews)])
	}
	// the third item is too long for the thread's one line, which then counts it
	desk.leftThread(ctx, t, []string{"3 left for later", "Plan these next, in order: Place the signs; Pick the songs; and 1 more on the run"})

	// a late yes runs nothing
	desk.phone.approve(ctx, t, parked.ApprovalId)
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	resumed := run.seen(sidecar.HarnessEventCallResumed)
	if len(resumed) != 1 || resumed[0].ParkedCall() == nil || resumed[0].ParkedCall().Outcome != sidecar.HarnessParkedWithdrawn || resumed[0].ParkedCall().Id != parked.Id {
		t.Errorf("the held call resumed %d times", len(resumed))
	}
	held, signed, err := userProgramRead(ctx, desk.core.EvsClient().Repo(notes), due9NotesPath)
	if err != nil || signed == nil || signed.Version != notesVersion || string(held) != due9Notes+word+"\n" {
		t.Errorf("the notes changed after the deadline: %v", err)
	}
	for _, event := range run.seen(sidecar.HarnessEventJobEnd) {
		var call, reason string
		if !event.Decode("call", &call) || !event.Decode("stopReason", &reason) {
			t.Fatal("the app showed a job's end without its call")
		}
		if (reason == "done") != (call == "forecast") {
			t.Errorf("the job of %s ended %s", call, reason)
		}
	}
	if ended := len(run.seen(sidecar.HarnessEventJobEnd)); ended != 2 {
		t.Errorf("%d jobs ended, not 2", ended)
	}
	run.close(t)
}

// The one open thread that carries the left items to the next plan, as the
// person's phone lists it.
func (self *due6Desk) leftThread(ctx context.Context, t testing.TB, items []string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the later list on the phone", func(context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, self.record); err != nil {
			return false, err
		}
		list, err := self.phone.phone.app.Threads().List()
		if err != nil {
			return false, err
		}
		at := -1
		for _, item := range items {
			next := strings.Index(list, item)
			if next <= at {
				return false, nil
			}
			at = next
		}
		return true, nil
	})
}

// Fails unless each steer the model read opens with the next of want.
func (self *due6Record) wantSteers(t testing.TB, want ...string) {
	t.Helper()
	same := len(self.steers) == len(want)
	for i := 0; same && i < len(want); i++ {
		same = strings.HasPrefix(self.steers[i], want[i])
	}
	if !same {
		t.Errorf("the record keeps the steers %q, not %q", self.steers, want)
	}
}

// A run's one short part, for the cases that read its clock alone.
func due9SmallTurns(t testing.TB, deadline string, at time.Duration, act func()) []*due6Turn {
	t.Helper()
	plan := &due6Plan{Goal: "Place the stalls", Done: "The stalls parse", Deadline: deadline}
	plan.first("stalls", "Place the stalls", 1)
	return []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "stalls=doing"))},
		{at: at, act: act, calls: due6Calls(due6Write(t, "stalls", "stalls.json", `{"stalls":12}`))},
		{calls: due6Calls(plan.call(t, "done", "stalls=done"))},
		{text: "The stalls are placed."},
	}
}

// The wrap-up window of a run of each length, and of a model whose bench set its own.
func due9Windows(ctx context.Context, t testing.TB, desk *due6Desk) {
	t.Helper()
	market := desk.privacy.word("the market's name")
	for _, item := range []struct {
		name, model, asked string
		due, window        time.Duration
	}{
		{name: "short", model: "due-strong", asked: "5 minutes", due: 5 * time.Minute, window: time.Minute},
		{name: "hour", model: "due-strong", asked: "60 minutes", due: time.Hour, window: 6 * time.Minute},
		{name: "long", model: "due-strong", asked: "4 hours", due: 4 * time.Hour, window: 10 * time.Minute},
		{name: "share", model: "due-share", asked: "30 minutes", due: 30 * time.Minute, window: 6 * time.Minute},
		{name: "checks", model: "due-checks", asked: "30 minutes", due: 30 * time.Minute, window: 12 * time.Minute},
	} {
		run := desk.agent(t, "window-"+item.name, due6ModelName(item.model))
		run.play(ctx, t, "Place the stalls for "+market+" in "+item.asked+".", due9SmallTurns(t, item.asked, time.Minute, func() {
			if clock := run.clock(t); clock.Due.Sub(clock.WrapAt) != item.window {
				t.Errorf("a run of %s on %s wraps up in its last %s, not %s", item.asked, item.model, clock.Due.Sub(clock.WrapAt), item.window)
			}
		}))
		run.recorded(ctx, t).wantAsked(t, run.name, item.due, due6WrapReminder, 0)
		run.close(t)
	}
}

// At 80% of an hour with the first pass open, the strong harness says to wrap up and the weak one doesn't.
func due9Reminds(ctx context.Context, t testing.TB, desk *due6Desk) {
	t.Helper()
	for _, model := range []string{"due-strong", "due-weak"} {
		run := desk.agent(t, "remind-"+model, due6ModelName(model))
		turns := due9SmallTurns(t, "60 minutes", 47*time.Minute, nil)
		reads := []*due6Turn{
			{at: 48*time.Minute + 5*time.Second, lacks: []string{due6WrapReminder}, calls: due6Calls(due6Read("read", "stalls.json"))},
			{at: 49 * time.Minute, calls: due6Calls(due6Read("read-again", "stalls.json"))},
		}
		if model == "due-strong" {
			reads[1].sees = []string{due6WrapReminder}
		} else {
			reads[1].lacks = []string{due6WrapReminder}
		}
		turns = slices.Insert(turns, 2, reads...)
		news := run.play(ctx, t, "Place the stalls in 60 minutes.", turns)
		if model == "due-strong" && strings.Count(strings.Join(news, "\n"), due6WrapReminder) != 1 {
			t.Error("the strong harness did not say to wrap up once")
		}
		run.recorded(ctx, t).wantAsked(t, run.name, time.Hour, due6WrapReminder, map[string]int{"due-strong": 1}[model])
		run.close(t)
	}
}

// A later item still in hand at the deadline is kept on a branch of its own and out of the delivery.
func due9DropsUnfinished(ctx context.Context, t testing.TB, desk *due6Desk) {
	t.Helper()
	run := desk.agent(t, "unfinished", due6ModelName("due-strong"))
	plan := &due6Plan{Goal: "Place the stalls", Done: "The stalls parse", Deadline: "60 minutes"}
	plan.first("stalls", "Place the stalls", 5)
	plan.later("map", "Draw the map", 20)
	run.play(ctx, t, "Place the stalls in 60 minutes.", []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "stalls=doing"))},
		{at: 9 * time.Minute, calls: due6Calls(due6Write(t, "stalls", "stalls.json", `{"stalls":12}`))},
		{at: 10 * time.Minute, calls: due6Calls(plan.call(t, "done", "stalls=done"))},
		{at: 11 * time.Minute, text: "The stalls are placed."},
		{at: 30 * time.Minute, sees: []string{"Draw the map"}, calls: due6Calls(due6Write(t, "map", "map.json", `{"map":"half"}`))},
		{at: 60*time.Minute + 5*time.Second, calls: due6Calls(due6Write(t, "map-again", "map.json", `{"map":"whole"}`))},
	})
	card := run.card(t)
	text := strings.Join(card.Lines(), "\n")
	if len(card.Results) == 0 {
		t.Fatalf("the unfinished map's run shows no result:\n%s", text)
	}
	due, stopped := run.requested.Add(60*time.Minute), card.Results[len(card.Results)-1].At
	if run.file(t, "map.json") != "" || !slices.Equal(card.Left, []string{"Draw the map"}) || stopped.Before(due) || !stopped.Before(due.Add(time.Minute)) ||
		!strings.Contains(text, "first pass and 0 of 1 later items · 1 left for later") || !strings.Contains(text, "Later item 1 · tried, not kept at "+due6Time(stopped)) {
		t.Errorf("the unfinished map left the file %q and the card\n%s", run.file(t, "map.json"), text)
	}
	record := run.recorded(ctx, t)
	if stages := record.stages(); !slices.Equal(stages, []string{"delivered", "tried, not kept"}) {
		t.Fatalf("the record holds the results %v", stages)
	}
	if held := record.checkpoints[record.results[1].Checkpoint]; string(held["map.json"]) != `{"map":"half"}` {
		t.Errorf("the tried branch holds the map as %q", held["map.json"])
	}
	run.close(t)
}
