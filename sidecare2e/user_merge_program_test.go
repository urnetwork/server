//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-13: a person's prompt and the agents it launched as one program, exported with its history to a colleague whose
// vault takes the agents and instructions alone, and a share that says when its frozen file is no longer whole.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// effects of the case: the versions of the program in Dana's vault, and Sam's copies by the file each came from
	merge13Version = "program version in Dana's vault"
	merge13Copy    = "program in Sam's vault"

	merge13Entry       = "rehearsal"
	merge13Prompt      = "Find a free stage time for the rehearsal and draft the note to the cast."
	merge13Times       = "Look up the free stage times in the synthetic hall plan."
	merge13TimesAnswer = "The synthetic stage is free at seven on Thursday."
	merge13Tone        = "Read the note to the cast and say whether it is friendly."
	merge13ToneAnswer  = "The note to the cast reads friendly enough."
	merge13Answer      = "The cast meets at seven on Thursday, and the note is ready."
)

// The agents of Dana's program with the instructions its file carries: her prompt, and what her agent told each helper.
func merge13Instructions() map[string]string {
	return map[string]string{merge13Entry: merge13Prompt, "times": merge13Times, "tone": merge13Tone}
}

// MERGE-13. Dana's prompt launches two helpers, and all three runs are one program with one version until she stars it.
// Sam reviews her export with its history and imports it into his own vault: the file's digest, the agents and their
// instructions, and no session and no run. A removed piece of a share's file makes the share unavailable, which her list
// says and the link answers with 404.
func TestE2eUserMerge13(t *testing.T) {
	qualification := qualifyUserReview(t, "MERGE-13", 3)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "MERGE-13", defaultPebbleCaseCloseSettings("MERGE-13"))
	var engine *computetest.ScriptedModel
	withProgramShareWorldOn(t, func(t testing.TB) { engine = merge13Models(t) }, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		for kind, words := range map[string]string{"Dana's prompt": merge13Prompt, "a helper's instructions": merge13Times, "a helper's answer": merge13TimesAnswer, "the agent's answer": merge13Answer} {
			closing.Plant(closing.currentCapture(), kind, words)
		}
		dana := merge13Dana(ctx, t, world, shares, engine)
		dana.closing = closing
		program := merge13Launched(ctx, t, qualification, dana, shares)

		sam := tmpl18Sam(ctx, t, world, engine, dana.directory)
		sam.closing = closing
		merge13Import(ctx, t, qualification, dana, sam, program)

		merge13Pruned(ctx, t, world, qualification, dana, sam, shares, program)
		if waiting := dana.pending(ctx, t); len(waiting) != 0 {
			t.Errorf("%d approvals are left waiting", len(waiting))
		}
		if remaining := engine.Remaining(); remaining != 0 {
			t.Errorf("%d scripted turns were not asked for", remaining)
		}
		merge13Closes(ctx, t, closing, dana, sam, program)
		qualification.finish(t)
	}, closing.join)
}

// The case's last step, while everybody's devices are open: the program's two versions, the share and Sam's copy are
// each there once, Dana's vault holds the one approval of the share and Sam's holds none, and each device said what
// happened.
func merge13Closes(ctx context.Context, t testing.TB, closing *caseClose, dana, sam *tmplWorld, program sidecar.Id) {
	t.Helper()
	versions := func(world *tmplWorld, of func(*protocol.ProgramBody) string) func(context.Context) ([]string, error) {
		return func(ctx context.Context) ([]string, error) {
			if err := world.writer.Reader().Sync(ctx, world.vault); err != nil {
				return nil, err
			}
			entries, _ := world.writer.Reader().EntriesOfKinds(world.vault, 0, sidecar.RecordKindProgram)
			held := []string{}
			for _, entry := range entries {
				body := &protocol.ProgramBody{}
				if err := proto.Unmarshal(entry.Body, body); err != nil {
					return nil, err
				}
				held = append(held, of(body))
			}
			return held, nil
		}
	}
	closing.Effects().Read(merge13Version, versions(dana, func(body *protocol.ProgramBody) string {
		if body.GetFavorite() {
			return "starred"
		}
		return "started"
	}))
	closing.Effects().Read(merge13Copy, versions(sam, func(body *protocol.ProgramBody) string { return body.GetSource() }))
	closing.Effects().Read(progShareEffect, func(context.Context) ([]string, error) {
		raw, err := dana.laptop.app.Programs().Show(program.String())
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, share := range userReviewJson[sidecar.ProgramPage](t, raw, nil).Shares {
			ids = append(ids, share.ShareId)
		}
		return ids, nil
	})
	// the front the desktops serve their link behind asks for its names with a key of its own
	if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
		t.Fatal(err)
	}
	tmplRecord(closing, "Dana's vault", dana.vault, map[sidecar.Id]string{dana.laptop.core.Identity().SidecarId: tmplLaptop, dana.phoneId: tmplPhone},
		tmplApproved, dana.writer, dana.answers)
	tmplRecord(closing, "Sam's vault", sam.vault, nil, nil, sam.writer)
	closing.finish(ctx, t)
}

// The model of every agent here, its window wide enough for the whole tool set: a smaller one is not given agent_launch
// (§7.4).
func merge13Models(t testing.TB) *computetest.ScriptedModel {
	t.Helper()
	qwen := computetest.ScriptedManifestModel("qwen")
	qwen.Family, qwen.ContextWindow = "qwen", 256*1024
	engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{qwen}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
	return engine
}

// Dana's laptop, the first of the share world's desktops, with her agents repo, its app and its terminal.
func merge13Dana(ctx context.Context, t testing.TB, world *World, shares *programShareWorld, engine *computetest.ScriptedModel) *tmplWorld {
	t.Helper()
	first := shares.desktops[0].device
	dana := &tmplWorld{World: world, person: "Dana", phoneId: shares.desk.app.Core().Identity().SidecarId, network: &WorldNetwork{T3Network: first.Network},
		directory: userReviewRuntimeDirectory(t), vault: shares.desk.vault, model: engine, writer: shares.desk.writer, answers: shares.desk.answers, gate: shares.desk.gate}
	for _, desktop := range shares.desktops {
		dana.network.Clients = append(dana.network.Clients, desktop.device)
	}
	me, err := userBotAgentsClient(t, first).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Dana's agents repo: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world, dana.network, me.AgentsRepoId, me.InboxRepoId)
	userProgramHarness(t, first.Sidecar(), engine)
	// a helper's answer goes to its parent unreviewed, which IREV's cases are about
	turnOffUserBotReview(ctx, t, first.Sidecar())
	dana.laptop = newUserReviewTerminal(t, ctx, dana.directory, "laptop", first.Sidecar())
	dana.laptop.serve(t, sidecar.ProgramShareDaemonMethods(dana.laptop.daemon), sidecar.ProgramExportDaemonMethods(dana.laptop.daemon))
	return dana
}

// The program versions of the vault in the log's order, as writer holds them.
func merge13Versions(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, vault sidecar.Id) []*protocol.ProgramBody {
	t.Helper()
	if err := writer.Reader().Sync(ctx, vault); err != nil {
		t.Fatal(err)
	}
	entries, _ := writer.Reader().EntriesOfKinds(vault, 0, sidecar.RecordKindProgram)
	versions := []*protocol.ProgramBody{}
	for _, entry := range entries {
		body := &protocol.ProgramBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("read a program's version: %v", err)
		}
		versions = append(versions, body)
	}
	return versions
}

// The tool calls that came back as errors on Dana's laptop, whichever agent made them.
type merge13Failures struct {
	stateLock sync.Mutex
	texts     []string
}

// Keeps event where it ends a tool call with an error.
func (self *merge13Failures) take(event *sidecar.HarnessEvent) {
	var failed bool
	if event.Type != sidecar.HarnessEventToolExecutionEnd || !event.Decode("isError", &failed) || !failed {
		return
	}
	var call string
	var result struct {
		Content []*sidecar.HarnessPiBlock `json:"content"`
	}
	event.Decode("toolCallId", &call)
	event.Decode("result", &result)
	for _, block := range result.Content {
		call += ": " + block.Text()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.texts = append(self.texts, call)
}

// The errors so far, each its call's id and its text.
func (self *merge13Failures) all() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.texts)
}

// Step 1. Dana types one prompt in `ur harness`, whose agent launches two helpers, and stars the program. Her list and
// the program's page show the three agents in one run, each run's signed root names the program on her other desktop, and
// the vault holds the version her prompt started and the one her star wrote. Answers the program's id.
func merge13Launched(ctx context.Context, t testing.TB, qualification *userReviewQualification, dana *tmplWorld, shares *programShareWorld) sidecar.Id {
	t.Helper()
	launch := func(name, instructions string) map[string]any {
		return map[string]any{"name": name, "model": tmplModel, "instructions": instructions}
	}
	if err := dana.model.Script(safeDeskPlanned([]*computetest.ScriptedTurn{
		safeUserTurn(merge13Prompt, "launch-times", "agent_launch", launch("times", merge13Times)),
		safeUserSay(merge13Times, merge13TimesAnswer),
		safeNextTurn("launch-times", "launch-tone", "agent_launch", launch("tone", merge13Tone)),
		safeUserSay(merge13Tone, merge13ToneAnswer),
		safeNextTurn("launch-tone", "wait-times", "agent_wait", map[string]any{"agent": "times"}),
		safeNextTurn("wait-times", "wait-tone", "agent_wait", map[string]any{"agent": "tone"}),
		safeDeskSay("wait-tone", merge13Answer),
	})...); err != nil {
		t.Fatal(err)
	}
	harness, err := dana.laptop.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	failures := &merge13Failures{}
	defer harness.Subscribe(failures.take)()
	agent := dana.laptop.open(t, merge13Entry, tmplModel)
	dana.laptop.prompt(t, ctx, agent.Name(), merge13Prompt)
	if turn := dana.laptop.turn(t, ctx, agent); turn.message != "" || agent.Run().Tainted() {
		t.Fatalf("Dana's prompt ended %q: %s", turn.reason, turn.message)
	}
	if refused := failures.all(); len(refused) != 0 {
		t.Fatalf("Dana's agents were refused: %q", refused)
	}
	dana.shows(tmplLaptop, irevRuns, dana.laptop.shown(), merge13TimesAnswer, merge13Answer)
	dana.pushed(ctx, t)

	raw, err := dana.laptop.app.Programs().List("{}")
	list := userReviewJson[sidecar.ProgramListView](t, raw, err)
	if len(list.All) != 1 || list.All[0].Name != merge13Prompt || list.All[0].Kind != sidecar.ProgramKindPrompt || list.All[0].AgentsTotal != 3 ||
		list.All[0].Favorite || len(list.Favorites) != 0 || len(list.External) != 0 {
		t.Fatalf("Dana's list of one program: %s", raw)
	}
	program := list.All[0].Id
	// evs takes the star's version and its answer is lost: the laptop pushes it again, and the vault holds it once
	starred := qualification.disturb(t, dana.World, userLostPush(1, dana.vault))
	if output := dana.laptop.run(t, ctx, "program", "favorite", program.String()); !strings.Contains(output, "is in your favorites") {
		t.Fatalf("ur program favorite: %s", output)
	}
	dana.pushed(ctx, t)
	starred()
	if output := dana.laptop.run(t, ctx, "program", "ls", "--favorites"); output != program.String()+"  prompt  "+merge13Prompt+"\n" {
		t.Errorf("Dana's favorites: %s", output)
	}

	// one run holds the launches, on the page and in the terminal
	page := dana.page(t, program)
	names := []string{}
	for _, node := range page.Nodes {
		names = append(names, node.Name)
	}
	slices.Sort(names)
	edges := []sidecar.ProgramEdge{{From: merge13Entry, To: "times", Kind: sidecar.ProgramEdgeLaunches}, {From: merge13Entry, To: "tone", Kind: sidecar.ProgramEdgeLaunches}}
	pageEdges := slices.SortedFunc(slices.Values(page.Edges), func(a, b sidecar.ProgramEdge) int { return cmp.Compare(a.To, b.To) })
	if !slices.Equal(names, []string{merge13Entry, "times", "tone"}) || !slices.Equal(pageEdges, edges) || len(page.Runs) != 1 ||
		page.Runs[0].Entry != merge13Entry || page.Runs[0].RunId != agent.Run().Id() || len(page.Runs[0].Agents) != 3 || !page.Program.Favorite {
		t.Fatalf("the program's page: nodes %v, edges %v, %d runs", names, pageEdges, len(page.Runs))
	}
	dana.prints(ctx, t, []string{merge13Prompt, "Agents (entry " + merge13Entry + ")", merge13Entry + " launches times", merge13Entry + " launches tone", "  3 agents"},
		"program", "show", program.String())

	// every run's root names the program where another of Dana's devices reads it
	other, err := shares.desktops[1].device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	runs := map[sidecar.Id]string{}
	for _, launched := range harness.Agents() {
		runs[launched.Run().Id()] = launched.Name()
	}
	if len(runs) != 3 {
		t.Fatalf("Dana's laptop ran %v", slices.Collect(maps.Values(runs)))
	}
	for run, name := range runs {
		view, err := other.SessionReader().Open(ctx, dana.vault, run)
		if err != nil || len(view.Nodes) == 0 {
			t.Fatalf("read %s's run on Dana's other desktop: %v", name, err)
		}
		root := slices.MinFunc(view.Nodes, func(a, b *sidecar.SessionReadNode) int { return cmp.Compare(a.Seq, b.Seq) })
		if root.Invalid != nil || root.Body == nil || !bytes.Equal(root.Body.GetProgramId(), program.Bytes()) || root.WriterSidecarId != dana.laptop.core.Identity().SidecarId {
			t.Errorf("%s's run is not signed as the program's", name)
		}
	}
	versions := merge13Versions(ctx, t, other, dana.vault)
	if len(versions) != 2 || versions[0].GetFavorite() || !versions[1].GetFavorite() {
		t.Fatalf("the vault holds %d versions of the program, want the prompt's and the star's", len(versions))
	}
	for _, version := range versions {
		if !bytes.Equal(version.GetProgramId(), program.Bytes()) || version.GetStartingPrompt() != merge13Prompt {
			t.Error("a version is of another program or prompt")
		}
	}
	if dana.closing != nil {
		dana.closing.Effects().Did(merge13Version, "started")
		dana.closing.Effects().Did(merge13Version, "starred")
	}
	return program
}

// Step 2. Dana's terminal exports the program with its history, and Sam reviews and imports the file: nothing starts
// from his review, and his vault takes the three agents and their instructions, no session and no run.
func merge13Import(ctx context.Context, t testing.TB, qualification *userReviewQualification, dana, sam *tmplWorld, program sidecar.Id) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rehearsal.agentx")
	exported := dana.laptop.confirm(t, ctx, "History: included", "y", "program", "export", program.String(), "-o", path, "--history")
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file)
	digest := hex.EncodeToString(sum[:])
	if !strings.Contains(exported, "sha256 "+digest) {
		t.Errorf("ur program export names another file than it wrote: %s", exported)
	}
	merge13File(t, file)

	calls, versions := len(dana.model.Calls()), len(merge13Versions(ctx, t, sam.writer, sam.vault))
	raw, err := sam.laptop.app.Programs().ReviewImport(path)
	sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	agents := []string{}
	for _, agent := range sheet.Agents {
		agents = append(agents, agent.Name)
	}
	if slices.Sort(agents); sheet.Sha256 != digest || sheet.FileKind != sidecar.ProgramKindPrompt || sheet.Entry != merge13Entry || sheet.Trusted ||
		sheet.Schedule != nil || !slices.Equal(agents, []string{merge13Entry, "times", "tone"}) {
		t.Fatalf("Sam's import sheet: %s", raw)
	}
	if !sheet.History.InFile || sheet.History.ByteCount == 0 || sheet.History.Imported || !sheet.History.Untrusted || strings.Contains(raw, merge13Times) {
		t.Errorf("the sheet's history: %+v", sheet.History)
	}
	idle := func(after string, want int) {
		t.Helper()
		harness, err := sam.laptop.core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		if err := sam.writer.Reader().Sync(ctx, sam.vault); err != nil {
			t.Fatal(err)
		}
		sessions, _ := sam.writer.Reader().EntriesOfKinds(sam.vault, 0, sidecar.RecordKindSessionEntry, sidecar.RecordKindSessionBlob, sidecar.RecordKindModelCall)
		if count := len(merge13Versions(ctx, t, sam.writer, sam.vault)); len(harness.Agents()) != 0 || len(dana.model.Calls()) != calls || len(sessions) != 0 || count != want {
			t.Fatalf("%s left Sam %d agents, %d model calls, %d session entries and %d program versions", after, len(harness.Agents()), len(dana.model.Calls())-calls, len(sessions), count)
		}
	}
	idle("the review", versions)

	// as with Dana's star: Sam's copy is his once
	copied := qualification.disturb(t, sam.World, userLostPush(1, sam.vault))
	output := sam.laptop.confirm(t, ctx, "untrusted, stay in the file and are not imported", "y", "program", "import", path)
	imported := tmpl18Imported(t, output)
	sam.pushed(ctx, t)
	copied()
	idle("the import", versions+1)
	row := sam.page(t, imported)
	if row.Program.Source != digest || row.Program.Kind != sidecar.ProgramKindImported || row.Program.Trusted || row.Program.Favorite || imported == program ||
		len(row.Runs) != 0 || len(row.Nodes) != 3 || len(row.Edges) != 2 || !slices.Contains(row.Actions, "trust") {
		t.Fatalf("Sam's copy: %+v, %d runs, %d agents, %d edges", row.Program, len(row.Runs), len(row.Nodes), len(row.Edges))
	}
	// confirm held the sheet to its words on the history; what the terminal prints after the yes is the import's own
	sam.shows(tmplLaptop, "ur program import", output, "Imported program "+imported.String(), "untrusted: its runs start tainted until you trust it")
	if sam.closing != nil {
		sam.closing.Effects().Did(merge13Copy, digest)
	}
	raw, err = sam.laptop.app.Programs().ReviewTrust(imported.String())
	trust := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	want := merge13Instructions()
	for _, agent := range trust.Agents {
		if instructions, found := want[agent.Name]; !found || agent.Instructions != instructions || agent.Model != tmplModel {
			t.Errorf("Sam's %s on %s reads %q", agent.Name, agent.Model, agent.Instructions)
		}
		delete(want, agent.Name)
	}
	if len(want) != 0 || trust.Source != digest || trust.Trusted {
		t.Errorf("Sam's copy lacks %v of source %s", want, trust.Source)
	}
	sam.shows(tmplLaptop, "the trust sheet", raw, merge13Prompt, merge13Times)
}

// The file holds each agent's instructions and each run's own session, with what was asked and answered.
func merge13File(t testing.TB, file []byte) {
	t.Helper()
	members, err := computetest.ReadProgramArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string][]byte{}
	for _, member := range members {
		held[member.Header.Name] = member.Data
	}
	answers := map[string]string{merge13Entry: merge13Answer, "times": merge13TimesAnswer, "tone": merge13ToneAnswer}
	for name, instructions := range merge13Instructions() {
		if written := string(held["agents/"+name+".md"]); written != instructions {
			t.Errorf("the file's %s reads %q", name, written)
		}
		session, err := computetest.ReadPiSession(held["sessions/"+name+".jsonl"])
		if err != nil {
			t.Errorf("the file's session of %s: %v", name, err)
			continue
		}
		for _, words := range []string{instructions, answers[name]} {
			if !slices.ContainsFunc(session.Entries, func(entry *computetest.PiSessionEntry) bool { return strings.Contains(entry.Text, words) }) {
				t.Errorf("%s's session lacks %q", name, words)
			}
		}
	}
}

// Step 3. Dana shares the program and Sam downloads the file at its link. She removes one piece of the frozen file from
// her vault: her list then shows the share unavailable, and the link's page and download answer 404.
func merge13Pruned(ctx context.Context, t testing.TB, world *World, qualification *userReviewQualification, dana, sam *tmplWorld, shares *programShareWorld, program sidecar.Id) {
	t.Helper()
	// the share asks for Dana's yes and is published by it: whichever answer of evs is lost, she is asked and it is shared once
	published := qualification.disturb(t, world, userLostPush(1, dana.vault))
	review := tmpl18Share(ctx, t, dana, shares, dana.version(ctx, t, program).Program)
	published()
	if len(review.Agents) != 3 {
		t.Errorf("the share holds %d agents", len(review.Agents))
	}
	if dana.closing != nil {
		dana.closing.Effects().Did(progShareEffect, review.ShareId)
	}
	shares.serve(ctx, t, world, shares.desktops[0])
	credential, signIn, err := model.MintNetworkSignIn(ctx, sam.network.OwnerUserId, sam.network.NetworkId, "password", false)
	if err != nil || signIn == nil || credential == "" {
		t.Fatalf("sign Sam in: %v", err)
	}
	visitor := shares.browser(t, world, credential)
	response, file := visitor.open(ctx, t, shares.page+"/program.agentx")
	if digest := sha256.Sum256(file); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.AgentxSha256 {
		t.Fatalf("the whole file: status %d, %d bytes", response.StatusCode, len(file))
	}
	shared := func(unavailable bool) {
		t.Helper()
		page := dana.page(t, program)
		if len(page.Shares) != 1 || page.Shares[0].ShareId != review.ShareId || page.Shares[0].Unavailable != unavailable {
			t.Errorf("the page's shares, want unavailable %t: %+v", unavailable, page.Shares)
		}
		shown := dana.laptop.run(t, ctx, "program", "show", program.String())
		if !strings.Contains(shown, "Shared at programs-") || strings.Contains(shown, "unavailable: a piece of its file was removed") != unavailable {
			t.Errorf("ur program show, want unavailable %t:\n%s", unavailable, shown)
		}
		if unavailable {
			dana.shows(tmplLaptop, "ur program show, after the piece is gone", shown, "unavailable: a piece of its file was removed")
		}
	}
	shared(false)

	entries, _ := dana.writer.Reader().EntriesOfKinds(dana.vault, 0, sidecar.RecordKindProgramShare)
	body := &protocol.ProgramShareBody{}
	if len(entries) != 1 || proto.Unmarshal(entries[0].Body, body) != nil || len(body.GetBlobEntryIds()) == 0 {
		t.Fatalf("the vault holds %d shares", len(entries))
	}
	piece, err := sidecar.IdFromBytes(body.GetBlobEntryIds()[0])
	if err != nil {
		t.Fatal(err)
	}
	eraseUserVaultEntry(t, ctx, dana.writer, dana.vault, piece)
	dana.pushed(ctx, t)
	shared(true)
	for _, path := range []string{shares.page + "/program.agentx", shares.page + "/graph", shares.page} {
		if response, body := visitor.open(ctx, t, path); response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte(merge13Entry)) {
			t.Errorf("the pruned share's %s answered %d", strings.TrimPrefix(path, shares.page), response.StatusCode)
		}
	}
}
