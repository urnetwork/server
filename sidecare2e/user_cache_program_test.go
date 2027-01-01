//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-14: Dana's daily digest over three days. Its fixed text and its tools follow the skill in the cached head of
// every run, and the date and the day's inputs come after it, so two days send one head; the template's update before
// the third day changes it from the program's text on, which that run writes once.
package sidecare2e

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache14NotesPath = "rehearsal/notes.md"
	cache14Notes     = "# Rehearsals\nBring the blue score to the north hall.\n"
	// The template's text as the digest was made from it, and as its update left it.
	cache14Text = "You write Dana's daily digest. Read the rehearsal notes first, then list each rehearsal with its hall and hour, " +
		"the pieces to bring, and one question for the conductor. Keep it under two hundred words."
	cache14UpdatedText = cache14Text + " Close with the weather's effect on the open-air rehearsals."
	cache14Digest      = "One rehearsal in the north hall. Bring the blue score."
)

// One day's run: what Dana gave it and what the provider received of it.
type cache14Day struct {
	date   string
	agenda string
	run    *sidecar.ProgramRunResult
	calls  []*computetest.FakeInferenceCall
}

// The parts of a run's request in the order the provider's cache reads them.
type cache14Head struct {
	salt   string
	system string
	tools  string
	// The text blocks before the first answer: the program's own, then what the day brought.
	opening []*cache11Content
}

// Reads the notes, then answers with the digest. A request it has no answer for fails the test by its last message.
func cache14Respond(t testing.TB, repoId func() sidecar.Id) func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	return func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		body := &cache11MessagesBody{}
		if json.Unmarshal(call.Body, body) != nil || len(body.Messages) == 0 {
			t.Errorf("the model was sent no message: %.900q", call.Body)
			return nil
		}
		last, message := []*cache11Content{}, body.Messages[len(body.Messages)-1].Content
		if json.Unmarshal(message, &last) != nil || len(last) == 0 {
			t.Errorf("the model has no answer for %.900q", message)
			return nil
		}
		if slices.ContainsFunc(last, func(block *cache11Content) bool { return block.Type == "tool_result" }) {
			if !strings.Contains(string(last[0].Content), "Bring the blue score") {
				t.Errorf("the model has no answer for %.900q", message)
				return nil
			}
			return &computetest.FakeInferenceTurn{Deltas: []string{cache14Digest}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 16}}
		}
		return &computetest.FakeInferenceTurn{
			Deltas: []string{"I will read the notes."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 32},
			ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "toolu_notes_1", Name: sidecar.HarnessToolEvsRead, Arguments: fmt.Sprintf(`{"repo":%q,"path":%q}`, repoId(), cache14NotesPath),
			}},
		}
	}
}

// CACHE-14 on the stock runner: three days of Dana's digest, of which two share a head and the third writes its own
// once.
func runUserCache14(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readCacheStackRun(t, "CACHE-14")
	closing := stock.close(t)
	executable := buildUserGatewayUr(t)
	settings := defaultCacheStackSettings()
	settings.HarnessClock = true
	// runs within the cap may share a head; a day apart they do not
	settings.BurstCap = 30 * time.Minute
	settings.PolicyLifetime = 7 * 24 * time.Hour
	var notes sidecar.Id
	runCacheStackCase(t, settings, cache14Respond(t, func() sidecar.Id { return notes }), func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-daily-digest", 2)
		dana := callers[0]
		running := dana.device.Sidecar()
		userDirectDisclosureView(t, ctx, running, 2, 0)
		if err := dana.acknowledge(ctx); err != nil {
			t.Fatal(err)
		}
		repo, err := running.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
		if err != nil {
			t.Fatal(err)
		}
		notes = repo.RepoId()
		userProgramWrite(ctx, t, repo, cache14NotesPath, []byte(cache14Notes))
		harness, err := running.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		cli := newUserGatewayCli(t, ctx, executable, running, dana.Router)
		for _, method := range slices.Concat(sidecar.ProgramDaemonMethods(cli.daemon), sidecar.ProgramImportDaemonMethods(cli.daemon), cli.daemon.HarnessMethods()) {
			if err := cli.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		app := openCacheStackApp(t, ctx, cli, running)
		view, err := app.NewHarness("{}")
		if err != nil {
			t.Fatalf("open the agents in Dana's app: %v", err)
		}

		programs, err := running.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		// Dana takes the template from the file it is published in
		file := filepath.Join(cli.home, "daily-digest.agentx")
		writeCache14File(t, file)
		cli.confirm(t, ctx, "Import this program? It stays untrusted until you trust it.", "program", "import", file)
		// each version is Dana's once her vault holds it
		push := func() {
			t.Helper()
			if err := flushCaseRecord(ctx, records[0]); err != nil {
				t.Fatalf("push the digest's version: %v", err)
			}
		}
		push()
		imported, err := programs.List(ctx)
		if err != nil || len(imported) != 1 || imported[0].Program.Name != "Daily digest" || imported[0].Program.Trusted ||
			imported[0].Program.Agents[0].Spec.Instructions != cache14Text {
			t.Fatalf("Dana's programs after the import: %+v, %v", imported, err)
		}
		program := imported[0].Program
		// no file may choose who reviews its agents' work, so Dana does, on the program's card
		turnOffCache14Review(t, view, program)
		push()
		if reviewed, err := programs.Get(ctx, program.Id); err != nil || reviewed.Program.Trusted || reviewed.Program.Agents[0].Spec.Reviewer == nil ||
			reviewed.Program.Agents[0].Spec.Reviewer.On {
			t.Fatalf("the digest after Dana turned its review off: %+v, %v", reviewed, err)
		}
		// a program from a file starts untrusted, until Dana has read its text
		cli.confirm(t, ctx, fmt.Sprintf("Trust program %s?", program.Id), "program", "trust", program.Id.String())
		push()

		days := []*cache14Day{}
		run := func(agenda string, start func(day *cache14Day) (string, error)) {
			t.Helper()
			day := &cache14Day{date: world.harnessClock.Now().Format(time.DateOnly), agenda: agenda, run: &sidecar.ProgramRunResult{}}
			answered, err := start(day)
			if err != nil || json.Unmarshal([]byte(answered), day.run) != nil || day.run.Program != program.Id || day.run.Tainted {
				t.Fatalf("day %d's run: %s, %v", len(days)+1, answered, err)
			}
			agent, ok := harness.Agent(day.run.Agent)
			if !ok {
				t.Fatalf("day %d's agent is not on Dana's device", len(days)+1)
			}
			count := 2 * (len(days) + 1)
			world.settles.await(t, ctx, count)
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			calls := world.provider.Calls()
			if len(calls) != count || len(world.provider.Refusals()) != 0 {
				t.Fatalf("the provider took %d calls and refused %d by day %d, want %d and none", len(calls), len(world.provider.Refusals()), len(days)+1, count)
			}
			day.calls = calls[count-2:]
			days = append(days, day)
		}
		byTerminal := func(day *cache14Day) (string, error) {
			output, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "program", "run", program.Id.String(),
				"--input=date="+day.date, "--input=agenda="+day.agenda, "--json"))
			closing.Screens().Showed(cache21DeskLaptop, cacheRunTerminal, string(output))
			return string(output), err
		}
		nextDay := func() {
			t.Helper()
			world.harnessClock.Advance(24 * time.Hour)
			if stock.chaos && len(days) == 1+int(stock.seed%2) {
				cutCacheBroker(ctx, world.directComputeWorld, world.callCount, dana, fmt.Sprintf("day %d", len(days)+1))
				stock.faults++
			}
		}

		run("scene two at ten", byTerminal)
		nextDay()
		run("scene four at noon", func(day *cache14Day) (string, error) {
			inputs, err := json.Marshal(map[string]string{"date": day.date, "agenda": day.agenda})
			if err != nil {
				return "", err
			}
			return app.Programs().Run(program.Id.String(), string(inputs))
		})
		nextDay()
		// Only the release's own templates, which check a repository, offer a program their update. Dana takes this one's
		// new text into her program in the app, over the version it shows her.
		review := &sidecar.ProgramTrustReview{}
		if shown, err := app.Programs().ReviewTrust(program.Id.String()); err != nil || json.Unmarshal([]byte(shown), review) != nil ||
			!review.Trusted || len(review.Agents) != 1 || review.Agents[0].Instructions != cache14Text {
			t.Fatalf("the app shows another digest than the one Dana trusted: %s, %v", shown, err)
		}
		saved := &sidecar.ProgramInstructionsResult{}
		if answered, err := app.Programs().SetInstructions(program.Id.String(), review.Version.String(), "", cache14UpdatedText, true); err != nil ||
			json.Unmarshal([]byte(answered), saved) != nil || !saved.Changed || saved.ProgramId != program.Id || saved.Version == review.Version {
			t.Fatalf("take the template's update in the app: %s, %v", answered, err)
		}
		push()
		run("the finale at three", byTerminal)

		checkCache14Heads(t, days)
		world.book(ctx, running.Identity().NetworkId, len(world.provider.Calls()))
		world.heldDirect(ctx, dana, 0)
		checkCacheStackMoney(t, ctx, world.client(dana.device), settings, world.usages())
		showCacheStackRecord(t, ctx, records[0], records[1], len(world.provider.Calls()))
		needles := map[string]string{"the program's text": "You write Dana's daily digest", "a day's input": "scene four at noon", "the notes": "Bring the blue score"}
		world.checkDirectLog(needles)
		plantUserCache(closing, closing.currentCapture(), needles, nil)
		closing.Screens().Says(cache21DeskLaptop, cacheRunTerminal, program.Id.String())
		closing.Screens().Says(cacheStackOther, cacheStackRecorded, needles["a day's input"], needles["the notes"])
		stock.completed = true
		closing.finish(ctx, t)
	})
}

// Dana turns off independent review on program's card (§49.10), whose call would come on top of the two of each day. Her
// switch for the agents nobody watches leaves a program's own alone.
func turnOffCache14Review(t testing.TB, view *sdk.SidecarHarness, program *sidecar.Program) {
	t.Helper()
	preview := &sidecar.HarnessReviewerPreview{}
	if read, err := view.ReviewerPreview("", program.Id.String(), "none"); err != nil || json.Unmarshal([]byte(read), preview) != nil ||
		preview.Choice.On || preview.Summary != fmt.Sprintf("Turn off independent review for program %q?", program.Name) {
		t.Fatalf("the app shows another review switch on the program's card: %s, %v", read, err)
	}
	if err := view.SetReviewer("", program.Id.String(), "none", preview.Quote, true); err != nil {
		t.Fatalf("turn off the program's review in the app: %v", err)
	}
}

// Writes the digest's template to path, as its author publishes it: one agent, its fixed text and its one tool, and the
// two things each day brings.
func writeCache14File(t testing.TB, path string) {
	t.Helper()
	spec, err := json.Marshal(map[string]any{
		"model": cacheStackMarkedModel, "profile": sidecar.HarnessProfileLocal, "tools": []string{sidecar.HarnessToolEvsRead}, "budget": nil,
		"role": "Writes the digest", "task": sidecar.PickerChat,
	})
	if err != nil {
		t.Fatal(err)
	}
	members, hashes := []*computetest.ProgramArchiveMember{nil}, map[string]string{}
	member := func(name string, data []byte) *computetest.ProgramArchiveMember {
		return &computetest.ProgramArchiveMember{Data: data,
			Header: &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(data)), Format: tar.FormatPAX}}
	}
	for _, file := range []struct {
		name string
		data []byte
	}{
		{name: "agents/digest.json", data: spec},
		{name: "agents/digest.md", data: []byte(cache14Text)},
		{name: "graph.json", data: []byte(`{"nodes":["digest"],"edges":[]}`)},
	} {
		digest := sha256.Sum256(file.data)
		members, hashes[file.name] = append(members, member(file.name, file.data)), hex.EncodeToString(digest[:])
	}
	manifest, err := json.Marshal(map[string]any{
		"format": 1, "id": sidecar.NewId(), "kind": sidecar.ProgramKindPrompt, "name": "Daily digest", "description": "The day's rehearsals, read from the notes.",
		"created": time.Now().UTC(), "source": "", "entry": "digest", "files": hashes,
		"inputs": []sidecar.ProgramInput{
			{Name: "date", Kind: sidecar.ProgramInputDate, Prompt: "The day to write about"},
			{Name: "agenda", Kind: sidecar.ProgramInputText, Prompt: "What the day holds"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	members[0] = member("agentx.json", manifest)
	data, err := computetest.WriteProgramArchive(members)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The part of a call that a later run may share: its tools and its system text.
func readCache14Head(t testing.TB, call *computetest.FakeInferenceCall) *cache14Head {
	t.Helper()
	body := &cache11MessagesBody{}
	system := []*cache11Content{}
	if err := errors.Join(json.Unmarshal(call.Body, body), json.Unmarshal(body.System, &system)); err != nil {
		t.Fatal(err)
	}
	head := &cache14Head{tools: string(body.Tools)}
	texts := []string{}
	for _, block := range system {
		texts = append(texts, block.Text)
	}
	head.salt, head.system = sidecar.InferCacheSaltCut(strings.Join(texts, ""))
	if head.salt == "" || len(body.Messages) == 0 || body.Messages[0].Role != "user" {
		t.Fatal("a run's request starts with no salt line, or with no message of Dana's")
	}
	for _, message := range body.Messages {
		if message.Role != "user" {
			break
		}
		blocks := []*cache11Content{}
		if err := json.Unmarshal(message.Content, &blocks); err != nil {
			t.Fatal(err)
		}
		head.opening = append(head.opening, blocks...)
	}
	return head
}

// Blocks and their markers, for a failure's message.
func cache14Blocks(blocks []*cache11Content) string {
	texts := []string{}
	for _, block := range blocks {
		texts = append(texts, fmt.Sprintf("%.400q marked %q", block.Text, block.CacheControl))
	}
	return strings.Join(texts, ", ")
}

// Holds the three days to the case: one head for two days, the day's own words after it, and one rewrite on the third.
func checkCache14Heads(t testing.TB, days []*cache14Day) {
	t.Helper()
	heads := []*cache14Head{}
	for index, day := range days {
		name := fmt.Sprintf("day %d", index+1)
		head := readCache14Head(t, day.calls[0])
		text := cache14Text
		if index == 2 {
			text = cache14UpdatedText
		}
		if len(head.opening) < 2 || head.opening[0].Text != text || len(head.opening[0].CacheControl) == 0 {
			t.Fatalf("%s's head does not end with the program's fixed text: %s", name, cache14Blocks(head.opening))
		}
		brought := ""
		for _, block := range head.opening[1:] {
			brought += block.Text + "\n"
		}
		// the date the Harness read from the clock, then the inputs Dana gave
		date, inputs := strings.Index(brought, "Local time "+day.date), strings.Index(brought, "date (date): "+day.date)
		if date < 0 || inputs < date || !strings.Contains(brought[inputs:], "agenda (text): "+day.agenda) {
			t.Fatalf("%s's first message does not open with its date and inputs: %q", name, brought)
		}
		for _, changing := range []string{day.date, day.agenda, day.run.Run.String()} {
			if strings.Contains(head.system+head.tools+head.opening[0].Text, changing) {
				t.Fatalf("%s's head holds %q, which changes from run to run", name, changing)
			}
		}
		if !strings.Contains(head.tools, `"`+sidecar.HarnessToolEvsRead+`"`) || strings.Contains(head.system, text) || head.system == "" {
			t.Fatalf("%s's head is not the skill, the program's tool, then its text", name)
		}
		// what the run said once it never says otherwise: the first call's blocks open the second's
		again := readCache14Head(t, day.calls[1])
		for at, block := range head.opening {
			if len(again.opening) <= at || again.opening[at].Type != block.Type || again.opening[at].Text != block.Text {
				t.Fatalf("%s's first message changed at block %d between its two calls:\nfirst  %s\nsecond %s", name, at+1, cache14Blocks(head.opening), cache14Blocks(again.opening))
			}
		}
		// the run writes its head once, and its next call reads it
		first, second := day.calls[0].Usage, day.calls[1].Usage
		if first.CachedInputTokens != 0 || first.CacheWriteTokens == 0 || second.CachedInputTokens < first.CacheWriteTokens ||
			second.CacheWriteTokens >= first.CacheWriteTokens {
			t.Fatalf("%s did not write its head once and read it: %+v, then %+v", name, first, second)
		}
		if again.salt != head.salt || again.system != head.system || again.tools != head.tools {
			t.Fatalf("%s's two calls sent two heads", name)
		}
		heads = append(heads, head)
	}
	for index := range 2 {
		if heads[index].system != heads[index+1].system || heads[index].tools != heads[index+1].tools {
			t.Fatalf("the skill or the tools of day %d differ from day %d's", index+2, index+1)
		}
		if heads[index].salt == heads[index+1].salt {
			t.Fatalf("days %d and %d share a salt line, a day apart", index+1, index+2)
		}
	}
	if heads[0].opening[0].Text != heads[1].opening[0].Text || heads[1].opening[0].Text == heads[2].opening[0].Text {
		t.Fatal("the program's text changed with no update, or stayed through one")
	}
}
