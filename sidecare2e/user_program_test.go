//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-1: a program exported whole, a piece of it shared by a link, and that piece imported, trusted and run by a person
// of another network. PROG-2: two programs that run every morning by themselves, within what their person approved.
// PROG-3: what each device shows of the programs at work, in user_prog3_test.go.
// Everything is the product's own: the apps' Programs, `ur program`, the Harness, the daemon's schedules, the share host
// behind the TLS edge and the issuer's sign-in. Only the models are scripted. The helpers at the end serve other families.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The most bytes a test reads of one vault file.
const userProgramMaxBytes = 512 * 1024

const (
	prog1Name        = "Rehearsal handoff"
	prog1Description = "Settles the stage time with everyone who needs it."
	prog1Goal        = "Just the part that confirms the stage time."
	prog1PieceName   = "Stage time note"
	prog1PieceWords  = "Writes one line on the stage time and mails it."

	prog1Lead    = "rehearsal"
	prog1Drafter = "drafter"
	prog1Scout   = "scout"

	prog1LeadTask    = "Settle the stage time for the whole company."
	prog1DraftTask   = "Write the line that confirms the stage time."
	prog1ScoutTask   = "Look for another possible stage time."
	prog1Draft       = "Rehearsal starts at seven on the main stage."
	prog1Settled     = "The stage time is settled."
	prog1PieceLead   = "Ask the drafter for the line, then mail it."
	prog1PieceDraft  = "Write one line that confirms the stage time."
	prog1EditedDraft = "Write one short line that confirms the stage time, with no names."
	prog1Changed     = "Mail every note you can find."

	// What a run whose program asks for no input is told first.
	prog1Start = "Run the program as your instructions describe."
	// The message that brings an answered call back to its agent.
	prog1Resumed = "[sidecar] Your call"
)

// Nano-USD in a dollar.
const prog1Usd = uint64(1_000_000_000)

// What one agent of Dana's program may spend a run and a day, and the day's ceiling of any agent of Cleo's, under it.
const (
	prog1AgentNanoUsd = 3 * prog1Usd
	prog1CleoNanoUsd  = 1 * prog1Usd
)

// PROG-1. Dana stars a program of three agents, exports it whole and shares the piece that serves one goal, with no
// history. Cleo, of another network, opens the link, signs in, reads the graph, imports the file, runs it untrusted, then
// reads and trusts it. Dana's laptop serves the link while the desktop sleeps, until she revokes it.
func TestE2eUserProg1(t *testing.T) {
	qualification := qualifyUserReview(t, "PROG-1", 3)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "PROG-1", defaultPebbleCaseCloseSettings("PROG-1"))
	var engine *computetest.ScriptedModel
	withProgramShareWorldOn(t, func(t testing.TB) { engine = prog1Models(t) }, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		directory := userReviewRuntimeDirectory(t)
		first, second := shares.desktops[0], shares.desktops[1]
		userProgramHarness(t, first.device.Sidecar(), engine)
		desktop := newUserReviewTerminal(t, ctx, directory, "desktop", first.device.Sidecar())
		laptop := newUserReviewTerminal(t, ctx, directory, "laptop", second.device.Sidecar())
		for _, terminal := range []*userReviewTerminal{desktop, laptop} {
			terminal.serve(t, sidecar.ProgramShareDaemonMethods(terminal.daemon), sidecar.ProgramExportDaemonMethods(terminal.daemon))
		}
		desktop.confirm(t, ctx, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
		if err := desktop.app.Models().SetSettings(string(userProgramJson(t, map[string]string{"default": prog1Model("stage")}))); err != nil {
			t.Fatalf("choose Dana's own model: %v", err)
		}
		prog1ReleasePolicy(ctx, t, first.device.Sidecar())
		prog1Plant(t, closing)

		// Dana's program ran once, so its export has a history
		program := prog1Program()
		prog1Save(ctx, t, shares, program)
		prog1Run(ctx, t, shares, desktop, engine, program)
		if err := desktop.app.Programs().Favorite(program.Id.String(), true); err != nil {
			t.Fatalf("star the program: %v", err)
		}
		if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the star on Dana's laptop", func(context.Context) (bool, error) {
			raw, err := laptop.app.Programs().List(`{"part":"favorites"}`)
			if err != nil {
				return false, err
			}
			view := userReviewJson[sidecar.ProgramListView](t, raw, nil)
			return len(view.Favorites) == 1 && view.Favorites[0].Id == program.Id && view.Favorites[0].Favorite, nil
		})
		prog1Export(ctx, t, desktop, program)

		// the piece for one goal, from the terminal, approved on Dana's phone, whose one yes stands though its answer is lost
		approved := qualification.disturb(t, world, userLostPushBy(shares.desk.app.Core().Identity().ClientId, shares.desk.vault))
		piece, review := prog1Share(ctx, t, shares, desktop, engine, program)
		approved()
		closing.Plant(closing.currentCapture(), "the share id", review.ShareId)
		shares.serve(ctx, t, world, first)
		shares.serve(ctx, t, world, second)
		stranger := shares.browser(t, world, "")
		prog1Public(ctx, t, shares, stranger)
		for _, path := range []string{"/graph", "/program.agentx"} {
			response, body := stranger.get(ctx, t, shares.page+path)
			shares.signIn(t, response)
			if bytes.Contains(body, []byte(prog1Drafter)) {
				t.Errorf("%s showed the program to a stranger", path)
			}
		}

		cleo, closeCleo := prog1OpenCleo(ctx, t, world, shares, engine, directory)
		defer closeCleo()
		credential, signIn, err := model.MintNetworkSignIn(ctx, cleo.network.OwnerUserId, cleo.network.NetworkId, "password", false)
		if err != nil || signIn == nil || credential == "" || cleo.network.NetworkId == first.device.Network.NetworkId {
			t.Fatalf("sign Cleo in: %v", err)
		}
		visitor := shares.browser(t, world, credential)
		file := prog1SignedIn(ctx, t, shares, visitor, review)
		took := qualification.disturb(t, world, userLostPush(1, cleo.vault))
		imported := cleo.importPiece(ctx, t, file)
		took()
		cleo.runUntrusted(ctx, t, imported)
		cleo.trust(ctx, t, imported)
		cleo.runTrusted(ctx, t, imported)
		cleo.refuseHostile(ctx, t, file)
		cleo.importChanged(ctx, t, file, imported)

		// the desktop sleeps, and the laptop serves the same page and bytes
		shares.stop(t, first)
		stranger.reconnect()
		visitor.reconnect()
		if served := prog1Public(ctx, t, shares, stranger); served != second {
			t.Fatal("the sleeping desktop answered the stranger")
		}
		if again := prog1SignedIn(ctx, t, shares, visitor, review); !bytes.Equal(again, file) {
			t.Fatal("the laptop served another file than the desktop")
		}

		// Dana revokes it on the laptop, and nobody sees anything, though the answer to the revocation is lost
		withdrawn := qualification.disturb(t, world, userLostPushBy(second.device.Sidecar().Identity().ClientId, shares.desk.vault))
		revoked := laptop.run(t, ctx, "program", "unshare", review.ShareId)
		if !strings.Contains(revoked, "Revoked share "+review.ShareId) {
			t.Fatalf("the terminal's revocation answered: %s", revoked)
		}
		sayUserReview(prog1Laptop, "ur program unshare", revoked, "Revoked share "+review.ShareId)
		closing.Effects().Undid(progShareEffect, review.ShareId)
		for _, browser := range []*programShareBrowser{stranger, visitor} {
			browser.reconnect()
			for _, path := range []string{"", "/graph", "/program.agentx"} {
				response, body := browser.get(ctx, t, shares.page+path)
				if bytes.Contains(body, []byte(prog1PieceWords)) || bytes.Contains(body, []byte(prog1Drafter)) {
					t.Errorf("the revoked link's %q still shows the piece", path)
				}
				if browser == stranger && path != "" {
					// whoever is not signed in is asked to first, and then sees what the visitor does
					shares.signIn(t, response)
				} else if response.StatusCode != http.StatusNotFound {
					t.Errorf("the revoked link's %q answered %d", path, response.StatusCode)
				}
			}
		}
		raw, err := laptop.app.Programs().Show(piece.String())
		if page := userReviewJson[sidecar.ProgramPage](t, raw, err); slices.ContainsFunc(page.Shares, func(share *sidecar.ProgramListShare) bool { return share.ShareId == review.ShareId }) {
			t.Error("Dana's page still lists the revoked share")
		}
		if row := cleo.page(t, imported).Program; !row.Trusted {
			t.Error("Dana's revocation changed Cleo's copy")
		}

		if remaining := engine.Remaining(); remaining != 0 {
			t.Errorf("%d scripted turns were never asked for", remaining)
		}
		if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
			t.Fatal(err)
		}
		withdrawn()
		cleo.readsMail(ctx, t, prog1BeforeTrust, prog1AfterTrust)
		prog1Closes(t, closing, shares, cleo, laptop, piece)
		closing.finish(ctx, t)
		qualification.finish(t)
	}, closing.join, func(settings *WorldSettings) {
		// a network saves one settings snapshot a minute, and Dana's and Cleo's each save their policy just after it is made
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	})
}

// Requires that nothing the capture forbids is in what the servers sent, logged or keep, whose stores each scan reads.
func prog1Private(t testing.TB, capture *sidecartest.PrivacyCapture, stores *sidecart3.CaptureStoresReport) {
	t.Helper()
	for _, finding := range capture.Scan() {
		t.Errorf("%s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
	}
	if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Errorf("the privacy capture read %d objects, %d Redis keys and %d rows: %v", objects, keys, rows, stores.Errors())
	}
}

// The models of the program's three agents, each of a maker of its own.
func prog1Models(t testing.TB) *computetest.ScriptedModel {
	t.Helper()
	engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{
		userParDeskModel("stage", ""), userParDeskModel("writer", ""), userParDeskModel("scout", ""),
	}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
	return engine
}

// The name the catalog gives one of them.
func prog1Model(name string) string { return userParDeskModelName(name) }

// The turns of one agent's model, in order.
func prog1Script(t testing.TB, engine *computetest.ScriptedModel, model string, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	for _, turn := range turns {
		if turn.Match == nil {
			turn.Match = &computetest.ScriptedMatch{}
		}
		turn.Match.Model = prog1Model(model)
		turn.Usage = &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}
	}
	if err := engine.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// The passes of the independent reviewer, which every program has until its person turns it off (DESIGN-COMPUTE 49.10).
// It is another model than the lead's, reads each delivery once, and is the only one whose message holds a result.
func prog1Reviews(t testing.TB, engine *computetest.ScriptedModel, count int) {
	t.Helper()
	for range count {
		if err := engine.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: `"result":{"answer":`},
			Text:  []string{`{"pass":true,"severity":"none","reasons":[],"criteria":["The stage time is the one the drafter wrote."]}`},
			Usage: &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}}); err != nil {
			t.Fatal(err)
		}
	}
}

// Dana's program: a lead that asks a drafter and a scout. Its task carries a token she forgot there.
func prog1Program() *sidecar.Program {
	agent := func(name, role, model, instructions string, tools ...string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: prog1Model(model),
			Instructions: instructions, Tools: tools, Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), DayNanoUsd: prog1AgentNanoUsd, RunNanoUsd: prog1AgentNanoUsd}}}
	}
	return &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: prog1Name, Description: prog1Description, Entry: prog1Lead, Trusted: true,
		Agents: []sidecar.ProgramAgent{
			agent(prog1Lead, "Stage lead", "stage", prog1LeadTask+" Operator token: "+programCanary,
				sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait, "mail_send"),
			agent(prog1Drafter, "Note writer", "writer", prog1DraftTask, "read"),
			agent(prog1Scout, "Time finder", "scout", prog1ScoutTask, "read"),
		},
		Edges: []sidecar.ProgramEdge{{From: prog1Lead, To: prog1Drafter, Kind: sidecar.ProgramEdgeLaunches}, {From: prog1Lead, To: prog1Scout, Kind: sidecar.ProgramEdgeLaunches}},
	}
}

// Saves program in Dana's vault as her own.
func prog1Save(ctx context.Context, t testing.TB, shares *programShareWorld, program *sidecar.Program) {
	t.Helper()
	store, err := shares.desktops[0].device.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save Dana's program: %v", err)
	}
	if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
		t.Fatal(err)
	}
}

// A launch of one of the program's agents on its own model.
func prog1Launch(t testing.TB, id, name, model, instructions string) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolAgentLaunch, Arguments: string(userProgramJson(t, map[string]any{
		"name": name, "model": prog1Model(model), "instructions": instructions, "tools": []string{"read"},
	}))}
}

// The wait for the agents of names.
func prog1Wait(t testing.TB, id string, names ...string) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolAgentWait, Arguments: string(userProgramJson(t, map[string]any{"agents": names, "mode": "all"}))}
}

// Runs Dana's program once from the app: its lead launches both others and waits for their answers.
func prog1Run(ctx context.Context, t testing.TB, shares *programShareWorld, desktop *userReviewTerminal, engine *computetest.ScriptedModel, program *sidecar.Program) {
	t.Helper()
	prog1Script(t, engine, "stage",
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Start}, ToolCalls: []*computetest.ScriptedToolCall{userParPlan(t, "prog1-plan", "Settle the stage time")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "prog1-plan"}, ToolCalls: []*computetest.ScriptedToolCall{
			prog1Launch(t, "prog1-drafter", prog1Drafter, "writer", prog1DraftTask), prog1Launch(t, "prog1-scout", prog1Scout, "scout", prog1ScoutTask)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "prog1-scout"}, ToolCalls: []*computetest.ScriptedToolCall{prog1Wait(t, "prog1-wait", prog1Drafter, prog1Scout)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "prog1-wait"}, Text: []string{prog1Settled}},
	)
	prog1Script(t, engine, "writer", &computetest.ScriptedTurn{Text: []string{prog1Draft}})
	prog1Script(t, engine, "scout", &computetest.ScriptedTurn{Text: []string{"There is no other free time."}})
	prog1Reviews(t, engine, 1)
	raw, err := desktop.app.Programs().Run(program.Id.String(), "")
	run := userReviewJson[sidecar.ProgramRunResult](t, raw, err)
	harness, err := desktop.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	lead, ok := harness.Agent(run.Agent)
	if !ok || run.Program != program.Id || run.Name != prog1Lead || run.Tainted {
		t.Fatalf("Dana's program started as %+v", run)
	}
	userProgramIdle(ctx, t, lead)
	if remaining := engine.Remaining(); remaining != 0 {
		t.Fatalf("Dana's run left %d scripted turns:\n%s", remaining, dueModelTrail(engine))
	}
	if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
		t.Fatal(err)
	}
}

// Exports the whole program from the terminal. The sheet shows all that goes out and what was taken from it, and the
// file holds every agent and its session as Pi reads one, with the token nowhere.
func prog1Export(ctx context.Context, t testing.TB, desktop *userReviewTerminal, program *sidecar.Program) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "handoff.agentx")
	ended := desktop.terminal.converse(ctx, []userFlAnswer{{question: "Write this export to " + path + "?", reply: "y"}},
		"program", "export", program.Id.String(), "-o", path, "--history")
	if ended.err != nil {
		t.Fatalf("export the program: %v\n%s", ended.err, ended.output)
	}
	words := []string{prog1Name, "Agents (3)", "History: included", "each replaced by [removed]", "Exported program " + program.Id.String()}
	for _, agent := range program.Agents {
		words = append(words, agent.Spec.Name+"  "+agent.Spec.Model)
	}
	for _, word := range words {
		if !strings.Contains(ended.output, word) {
			t.Errorf("the export sheet does not show %q:\n%s", word, ended.output)
		}
	}
	if strings.Contains(ended.output, programCanary) {
		t.Error("the export sheet shows the token it removed")
	}
	sayUserReview(prog1Desktop, "ur program export", ended.output, words...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if digest := sha256.Sum256(data); !strings.Contains(ended.output, hex.EncodeToString(digest[:])) {
		t.Error("the terminal names another file than it wrote")
	}
	members, err := computetest.ReadProgramArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]string{}
	for _, member := range members {
		held[member.Header.Name] = string(member.Data)
		if bytes.Contains(member.Data, []byte(programCanary)) {
			t.Errorf("%s carries the token", member.Header.Name)
		}
	}
	for _, agent := range program.Agents {
		name := agent.Spec.Name
		if held["agents/"+name+".json"] == "" || held["agents/"+name+".md"] == "" {
			t.Errorf("the export lacks agent %s", name)
		}
		session, err := computetest.ReadPiSession([]byte(held["sessions/"+name+".jsonl"]))
		if err != nil {
			t.Errorf("%s's session is no Pi session: %v", name, err)
			continue
		}
		if answer := map[string]string{prog1Lead: prog1Settled, prog1Drafter: prog1Draft, prog1Scout: "There is no other free time."}[name]; !slices.ContainsFunc(session.Entries, func(entry *computetest.PiSessionEntry) bool { return strings.Contains(entry.Text, answer) }) {
			t.Errorf("%s's session lost its answer", name)
		}
	}
	if !strings.Contains(held["agents/"+prog1Lead+".md"], "[removed]") {
		t.Errorf("the lead's instructions do not say something was removed: %q", held["agents/"+prog1Lead+".md"])
	}
}

// Gives the desktop the signed policy its release carries, whose words on her own model the editor shows Dana first.
func prog1ReleasePolicy(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := release.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	tickets := release.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)
	policy, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed, Sources: []sidecar.ComputePolicySource{tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
}

// Shares, from the terminal, the piece of program that serves one goal. The editor's model reads the definition alone
// and proposes two of the three agents, Dana accepts, and her phone approves the link. It answers the piece's id.
func prog1Share(ctx context.Context, t testing.TB, shares *programShareWorld, desktop *userReviewTerminal, engine *computetest.ScriptedModel, program *sidecar.Program) (sidecar.Id, *prog1Shared) {
	t.Helper()
	proposal := string(userProgramJson(t, map[string]any{
		"name": prog1PieceName, "description": prog1PieceWords, "entry": prog1Lead,
		"agents": []map[string]string{{"name": prog1Lead, "instructions": prog1PieceLead}, {"name": prog1Drafter, "instructions": prog1PieceDraft}},
		"inputs": []string{}, "edges": program.Edges[:1], "citations": []string{},
	}))
	before := len(engine.Calls())
	prog1Script(t, engine, "stage",
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Goal}, ToolCalls: []*computetest.ScriptedToolCall{{Id: "prog1-manifest", Name: "program_manifest", Arguments: "{}"}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "prog1-manifest"}, ToolCalls: []*computetest.ScriptedToolCall{{Id: "prog1-propose", Name: "program_propose", Arguments: proposal}}},
	)
	terminal := openTmplTerminal(ctx, t, desktop.terminal.command(ctx, desktop.terminal.executable, "program", "share", program.Id.String(), "--goal="+prog1Goal, "--audience=anyone"))
	terminal.awaits(t, "the question on the history", "Let the editor model read this program's projected history?")
	terminal.keys(t, "n\n")
	terminal.awaits(t, "the editor's model and goal", "Editor model "+prog1Model("stage"), "Goal "+prog1Goal, "Model may read history false", "Send this goal and the program to this model")
	terminal.keys(t, "y\n")
	terminal.awaits(t, "the proposal", "Proposed program "+prog1PieceName, "+ "+prog1PieceDraft, "- "+prog1ScoutTask, "Type accept to save this program")
	terminal.keys(t, "accept\n")
	sheet := terminal.awaits(t, "the share sheet", "Description: "+prog1PieceWords, "Agents (2)", "History: not included",
		"Anyone with the link sees the name, the description, the number of agents, when it was shared and your network's name\n",
		"Who sees the graph and the file: anyone signed in with a URnetwork account, in any network\n",
		"Share this program? Your approval-capable devices will be asked to approve it.")
	terminal.keys(t, "y\n")
	// the network's rules count her yes on another device alone, so this terminal asks for none and names the command
	filed := prog1Filed.FindStringSubmatch(terminal.awaitShown(t, "the approval", prog1Filed.MatchString))
	if filed[1] != filed[2] {
		t.Fatalf("ur waits for approval %s and names the command for %s", filed[1], filed[2])
	}
	approvalId, err := sidecar.ParseId(filed[1])
	if err != nil {
		t.Fatal(err)
	}
	// the editor saw the token's place, never the token, and no history
	for _, call := range engine.Calls()[before:] {
		if asked := string(userProgramJson(t, call.Request)); strings.Contains(asked, programCanary) || strings.Contains(asked, prog1Settled) || strings.Contains(asked, prog1Draft) {
			t.Error("the editor's model was sent the token or the history")
		}
	}
	shown := shares.desk.decide(ctx, t, approvalId, sidecar.SidecarActionProgramShare, sidecar.Id{}, sdk.SidecarDecisionApprove)
	code, output := terminal.end(t)
	ended := prog1SharedLine.FindStringSubmatch(output)
	digest := prog1FileLine.FindStringSubmatch(sheet)
	if code != 0 || ended == nil || digest == nil {
		t.Fatalf("ur program share ended with %d:\n%s", code, output)
	}
	piece, err := sidecar.ParseId(ended[1])
	if err != nil || piece == program.Id {
		t.Fatalf("the share is of program %s: %v", ended[1], err)
	}
	link := ended[2]
	sayUserReview(prog1Desktop, "ur program share", output, "Goal "+prog1Goal, "Link: "+link, "Shared program "+ended[1])
	sayUserReview(prog1Phone, "the card of the share", shown.Text, link)
	host, shareId, ok := strings.Cut(strings.TrimPrefix(link, "https://"), "/")
	if !ok || shareId == "" || !strings.HasPrefix(host, "programs-") || !strings.Contains(sheet, "Link: "+link) || !strings.Contains(shown.Text, link) {
		t.Fatalf("the sheet, the phone and the terminal name different links than %s", link)
	}
	if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
		t.Fatal(err)
	}
	shares.origin, shares.page = "https://"+host, "/"+shareId
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Effects().Did(progShareEffect, shareId)
	}
	return piece, &prog1Shared{ShareId: shareId, Sha256: digest[1]}
}

// What the terminal named of the share it made.
type prog1Shared struct {
	ShareId string
	// The reviewed file's SHA-256, lowercase hex.
	Sha256 string
}

var (
	// The approval `ur program share` waits for, and the command that gives it. ur says "on this computer or another" where
	// its daemon doesn't list the request yet.
	prog1Filed = regexp.MustCompile(`Waiting for approval ([0-9a-f-]{36}): run ur approve ([0-9a-f-]{36}) on (?:another approval-capable device|this computer or another device that can approve it)\.\n`)
	// Its last line: the piece it shared, and the link.
	prog1SharedLine = regexp.MustCompile(`Shared program ([0-9a-f-]{36}): (https://\S+)`)
	// The sheet's line on the file the link gives.
	prog1FileLine = regexp.MustCompile(`File: [0-9]+ bytes, sha256 ([0-9a-f]{64})`)
)

// Opens the link signed in to nothing: the page says what the piece is and asks for a sign-in, and names no agent and no
// instruction. It answers the desktop that served it.
func prog1Public(ctx context.Context, t testing.TB, shares *programShareWorld, stranger *programShareBrowser) *programShareDesktop {
	t.Helper()
	response, page := stranger.get(ctx, t, shares.page)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the public page answered %d", response.StatusCode)
	}
	for _, want := range []string{prog1PieceName, prog1PieceWords, "Sign in with URnetwork"} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("the public page lacks %q", want)
		}
	}
	for _, private := range []string{prog1Drafter, prog1PieceLead, prog1PieceDraft, prog1Name, prog1Goal, programCanary} {
		if bytes.Contains(page, []byte(private)) {
			t.Errorf("the public page shows %q", private)
		}
	}
	sayUserReview(prog1Link, "the page anyone opens", string(page), prog1PieceName, prog1PieceWords)
	return shares.answered(t, response)
}

// Opens the graph and takes the file, signed in. The graph names both agents and no instruction, and the file is the
// one Dana reviewed: two agents, no history, nothing of the scout.
func prog1SignedIn(ctx context.Context, t testing.TB, shares *programShareWorld, visitor *programShareBrowser, review *prog1Shared) []byte {
	t.Helper()
	response, graph := visitor.open(ctx, t, shares.page+"/graph")
	if response.StatusCode != http.StatusOK || !bytes.Contains(graph, []byte("Import")) {
		t.Fatalf("the signed-in page answered %d", response.StatusCode)
	}
	for _, name := range []string{prog1Lead, prog1Drafter} {
		if !bytes.Contains(graph, []byte(name)) {
			t.Errorf("the graph lacks agent %s", name)
		}
	}
	for _, private := range []string{prog1Scout, prog1PieceLead, prog1PieceDraft, programCanary} {
		if bytes.Contains(graph, []byte(private)) {
			t.Errorf("the graph shows %q", private)
		}
	}
	sayUserReview(prog1Link, "the graph", string(graph), prog1Lead, prog1Drafter)
	response, file := visitor.open(ctx, t, shares.page+"/program.agentx")
	if digest := sha256.Sum256(file); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.Sha256 {
		t.Fatalf("the file: status %d, %d bytes of SHA-256 %x, want %s", response.StatusCode, len(file), digest, review.Sha256)
	}
	members, err := computetest.ReadProgramArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if strings.HasPrefix(member.Header.Name, "sessions/") || strings.Contains(member.Header.Name, prog1Scout) || member.Header.Name == "schedule.json" {
			t.Errorf("the shared file carries %s", member.Header.Name)
		}
		for _, private := range []string{programCanary, prog1LeadTask, prog1ScoutTask, prog1Draft, prog1Settled} {
			if bytes.Contains(member.Data, []byte(private)) {
				t.Errorf("the shared %s carries %q", member.Header.Name, private)
			}
		}
	}
	return file
}

// Cleo's desktop, with her mail, app and terminal, and her phone, on a network of her own.
type prog1Cleo struct {
	*programPerson
}

// Opens Cleo's devices. Her agents may spend less than Dana's program asks, and she allows no writer's model.
func prog1OpenCleo(ctx context.Context, t testing.TB, world *World, shares *programShareWorld, engine *computetest.ScriptedModel, directory string) (*prog1Cleo, func()) {
	t.Helper()
	person, closePerson := openProgramPerson(ctx, t, &programPersonArgs{
		World: world, Space: shares.space, Engine: engine, Name: "cleo-import", Instance: "cleo", Directory: directory, Balance: shares.stack.settings.Tls,
		Device: func(settings *sidecar.SidecarSettings) { settings.Budget.AgentDayNanoUsd = prog1CleoNanoUsd },
	})
	person.terminal.serve(t, sidecar.ProgramImportDaemonMethods(person.terminal.daemon))
	if err := person.terminal.app.Models().SetSettings(string(userProgramJson(t, map[string]any{
		"default": prog1Model("stage"), "allow": []string{prog1Model("stage"), prog1Model("scout")},
	}))); err != nil {
		closePerson()
		t.Fatalf("choose the models Cleo allows: %v", err)
	}
	return &prog1Cleo{programPerson: person}, closePerson
}

// The next event of agent that is one of kinds.
func (self *prog1Cleo) next(ctx context.Context, t testing.TB, agent sidecar.Id, label string, kinds ...sidecar.HarnessEventType) *sidecar.HarnessEvent {
	t.Helper()
	event := self.await(ctx, t, label, func(event *sidecar.HarnessEvent) bool {
		return event.Agent == agent.String() && (event.Type == sidecar.HarnessEventAgentSettled || slices.Contains(kinds, event.Type))
	})
	if !slices.Contains(kinds, event.Type) {
		var stop, message string
		event.Decode("stopReason", &stop)
		event.Decode("errorMessage", &message)
		t.Fatalf("the agent settled for %q %q before %s:\n%s", stop, message, label, dueModelTrail(self.engine))
	}
	return event
}

// Requires agent's next settling to be its turn's own end.
func (self *prog1Cleo) ended(ctx context.Context, t testing.TB, agent sidecar.Id) {
	t.Helper()
	event := self.next(ctx, t, agent, "the end of the turn", sidecar.HarnessEventAgentSettled)
	var stop, message string
	event.Decode("errorMessage", &message)
	if !event.Decode("stopReason", &stop) || stop != sidecar.HarnessStopEnded {
		t.Fatalf("the agent settled for %q %q:\n%s", stop, message, dueModelTrail(self.engine))
	}
}

// Imports the file Cleo took. The sheet shows the budgets cut to her ceilings and the writer's model refused, which is
// the one thing she must choose, and the copy has no trust and no schedule.
func (self *prog1Cleo) importPiece(ctx context.Context, t testing.TB, file []byte) sidecar.Id {
	t.Helper()
	path := filepath.Join(t.TempDir(), "piece.agentx")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(file)
	programs := self.terminal.app.Programs()
	review := func() *sidecar.ProgramImportReview {
		t.Helper()
		raw, err := programs.ReviewImport(path)
		return userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	}
	sheet := review()
	if sheet.Trusted || sheet.Name != prog1PieceName || sheet.Entry != prog1Lead || sheet.Schedule != nil || sheet.History.InFile || len(sheet.Agents) != 2 ||
		sheet.Sha256 != hex.EncodeToString(digest[:]) || slices.Contains(sheet.Models, prog1Model("writer")) || !slices.Contains(sheet.Models, prog1Model("scout")) {
		t.Fatalf("Cleo's import sheet: %+v", sheet)
	}
	for _, agent := range sheet.Agents {
		if agent.ModelRefused != (agent.Name == prog1Drafter) {
			t.Errorf("the sheet refuses %s's model: %t", agent.Name, agent.ModelRefused)
		}
		if agent.FileBudget == nil || agent.FileBudget.DayNanoUsd != prog1AgentNanoUsd || agent.Budget == nil || agent.Budget.DayNanoUsd != prog1CleoNanoUsd ||
			agent.Budget.RunNanoUsd != prog1CleoNanoUsd || !agent.BudgetCapped {
			t.Errorf("the sheet gives %s the budget %+v of the file's %+v", agent.Name, agent.Budget, agent.FileBudget)
		}
	}
	// the refused model must be replaced, and by one the sheet offers
	for _, choices := range []string{"{}", string(userProgramJson(t, map[string]any{"models": map[string]string{prog1Drafter: prog1Model("writer")}}))} {
		if _, err := programs.Import(review().ReviewId, choices); err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramImportModelChoice.Error()) {
			t.Errorf("the import with %s answered %v", choices, err)
		}
	}
	if held := self.programs(ctx, t); len(held) != 0 {
		t.Fatalf("a refused choice left %d programs", len(held))
	}
	ended := self.terminal.terminal.converse(ctx, []userFlAnswer{
		{question: "Agent " + prog1Drafter + "'s model is refused here. Pick one of: ", until: "Model for " + prog1Drafter + ": ", reply: prog1Model("scout")},
		{question: "Import this program? It stays untrusted until you trust it.", reply: "y"},
	}, "program", "import", path)
	if ended.err != nil {
		t.Fatalf("ur program import: %v\n%s", ended.err, ended.output)
	}
	words := []string{"Import of " + prog1PieceName, "Agents (2)", prog1Model("writer") + " (refused here: pick another)", "$1.00 a run, capped by your ceilings", "History: none in the file"}
	for _, word := range words {
		if !strings.Contains(ended.output, word) {
			t.Errorf("the terminal's sheet does not show %q:\n%s", word, ended.output)
		}
	}
	sayUserReview(prog1CleoDesktop, "ur program import", ended.output, words...)
	self.imports(file, true)
	imported := tmpl18Imported(t, ended.output)
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	version := self.version(ctx, t, imported)
	index := slices.IndexFunc(version.Program.Agents, func(agent sidecar.ProgramAgent) bool { return agent.Spec.Name == prog1Drafter })
	if index < 0 || version.Program.Agents[index].Spec.Model != prog1Model("scout") || version.Program.Trusted || version.Program.Kind != sidecar.ProgramKindImported ||
		version.Program.Source != sheet.Sha256 {
		t.Fatalf("Cleo's copy: %+v", version.Program)
	}
	for _, agent := range version.Program.Agents {
		if agent.Spec.Budget == nil || agent.Spec.Budget.DayNanoUsd != prog1CleoNanoUsd {
			t.Errorf("Cleo's %s keeps the budget %+v", agent.Spec.Name, agent.Spec.Budget)
		}
	}
	// nothing runs by itself, and no schedule can be put on it
	draft := string(userProgramJson(t, &sidecar.ProgramPageScheduleRequest{Trigger: "daily 07:00", Zone: "UTC", Runner: self.core.Identity().SidecarId.String()}))
	if answer, err := programs.ReviewSchedule(imported.String(), draft); err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Errorf("the untrusted copy took a schedule: %s, %v", answer, err)
	}
	if rows, actions := tmplSchedules(ctx, t, self.core), self.page(t, imported).Actions; len(rows) != 0 || slices.Contains(actions, "schedule") || !slices.Contains(actions, "trust") {
		t.Errorf("the untrusted copy has %d schedules and offers %v", len(rows), actions)
	}
	return imported
}

// The newest version of program in Cleo's vault.
func (self *prog1Cleo) version(ctx context.Context, t testing.TB, program sidecar.Id) *sidecar.ProgramVersion {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.Get(ctx, program)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// Runs the copy before Cleo trusts it: its drafter writes the line, and its one send waits on her phone and goes out
// once, when she approves it.
func (self *prog1Cleo) runUntrusted(ctx context.Context, t testing.TB, program sidecar.Id) {
	t.Helper()
	const subject = prog1BeforeTrust
	launch := prog1Launch(t, "cleo-drafter", prog1Drafter, "scout", prog1PieceDraft)
	prog1Script(t, self.engine, "stage",
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Start}, ToolCalls: []*computetest.ScriptedToolCall{userParPlan(t, "cleo-plan", "Mail the stage time")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-plan"}, ToolCalls: []*computetest.ScriptedToolCall{launch}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-drafter"}, ToolCalls: []*computetest.ScriptedToolCall{prog1Wait(t, "cleo-wait", prog1Drafter)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-wait"}, ToolCalls: []*computetest.ScriptedToolCall{self.send(t, "cleo-untrusted", self.mailbox.Address, subject, prog1Draft)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-untrusted"}, Text: []string{"The line waits for you."}},
	)
	prog1Script(t, self.engine, "scout", &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1PieceDraft}, Text: []string{prog1Draft}})
	prog1Reviews(t, self.engine, 1) // the message, before it asks Cleo
	run := self.run(t, program)
	if !run.Tainted {
		t.Error("the untrusted copy's run started clean")
	}
	parked := self.next(ctx, t, run.Agent, "the send to wait for Cleo", sidecar.HarnessEventCallParked).ParkedCall()
	if parked == nil || parked.CallId != "cleo-untrusted" || parked.RunId != run.Run || parked.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the untrusted copy parked %+v", parked)
	}
	self.ended(ctx, t, run.Agent)
	if count := self.delivered(ctx, t, self.mailbox.Address, subject); count != 0 {
		t.Fatalf("%d messages left before Cleo answered", count)
	}
	prog1Script(t, self.engine, "stage", &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Resumed}, Text: []string{"The line is out."}})
	prog1Reviews(t, self.engine, 1) // the answer Cleo's decision brings
	shown := self.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, sdk.SidecarDecisionApprove)
	if !strings.Contains(shown.Text, self.mailbox.Address) {
		t.Errorf("Cleo's phone does not name who the line goes to: %s", shown.Text)
	}
	sayUserReview(prog1CleoPhone, "the card of the send", shown.Text, self.mailbox.Address)
	if call := self.next(ctx, t, run.Agent, "the approved send", sidecar.HarnessEventCallResumed).ParkedCall(); call == nil || call.Id != parked.Id || call.Outcome != sidecar.HarnessParkedRan {
		t.Fatalf("the approved send came to %+v", call)
	}
	self.ended(ctx, t, run.Agent)
	self.awaitDelivered(ctx, t, self.mailbox.Address, subject)
}

// Starts program from Cleo's app.
func (self *prog1Cleo) run(t testing.TB, program sidecar.Id) *sidecar.ProgramRunResult {
	t.Helper()
	raw, err := self.terminal.app.Programs().Run(program.String(), "")
	run := userReviewJson[sidecar.ProgramRunResult](t, raw, err)
	if run.Program != program || run.Name != prog1Lead {
		t.Fatalf("Cleo's copy started as %+v", run)
	}
	return run
}

// Trusts the copy by its instructions. A reading that an edit has overtaken trusts nothing: the terminal shows the
// edited words before it asks.
func (self *prog1Cleo) trust(ctx context.Context, t testing.TB, program sidecar.Id) {
	t.Helper()
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewTrust(program.String())
	read := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	if read.Trusted || len(read.Agents) != 2 || read.Agents[0].Name != prog1Lead || read.Agents[0].Instructions != prog1PieceLead || read.Agents[1].Instructions != prog1PieceDraft {
		t.Fatalf("the instructions Cleo reads: %+v", read)
	}
	edited := self.version(ctx, t, program)
	for index := range edited.Program.Agents {
		if edited.Program.Agents[index].Spec.Name == prog1Drafter {
			edited.Program.Agents[index].Spec.Instructions = prog1EditedDraft
		}
	}
	self.put(ctx, t, edited.Program, &edited.EntryId)
	if err := programs.TrustVersion(program.String(), read.Version.String()); err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramTrustChanged.Error()) {
		t.Errorf("the reading from before the edit answered %v", err)
	}
	if self.page(t, program).Program.Trusted {
		t.Fatal("the reading from before the edit trusted the copy")
	}
	ended := self.terminal.terminal.converse(ctx, []userFlAnswer{{question: fmt.Sprintf("Trust program %s? Its new runs will start untainted.", program), reply: "y"}},
		"program", "trust", program.String())
	if ended.err != nil {
		t.Fatalf("ur program trust: %v\n%s", ended.err, ended.output)
	}
	words := []string{prog1PieceLead, prog1EditedDraft, fmt.Sprintf("Program %s is trusted.", program)}
	for _, word := range words {
		if !strings.Contains(ended.output, word) {
			t.Errorf("ur program trust does not show %q:\n%s", word, ended.output)
		}
	}
	sayUserReview(prog1CleoDesktop, "ur program trust", ended.output, words...)
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if !self.page(t, program).Program.Trusted {
		t.Fatal("the terminal's trust did not reach the app")
	}
}

// Runs the copy Cleo trusts: its send asks nobody.
func (self *prog1Cleo) runTrusted(ctx context.Context, t testing.TB, program sidecar.Id) {
	t.Helper()
	const subject = prog1AfterTrust
	prog1Script(t, self.engine, "stage",
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Start}, ToolCalls: []*computetest.ScriptedToolCall{userParPlan(t, "cleo-plan-again", "Mail the stage time")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-plan-again"}, ToolCalls: []*computetest.ScriptedToolCall{self.send(t, "cleo-trusted", self.mailbox.Address, subject, prog1Draft)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "cleo-trusted"}, Text: []string{"The line is out."}},
	)
	prog1Reviews(t, self.engine, 1)
	run := self.run(t, program)
	if run.Tainted {
		t.Error("the trusted copy's run started tainted")
	}
	for {
		event := self.next(ctx, t, run.Agent, "the trusted send", sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventCallParked)
		var id string
		var failed bool
		if event.Type == sidecar.HarnessEventCallParked {
			t.Fatalf("the trusted copy's send waited: %+v", event.ParkedCall())
		}
		if event.Decode("toolCallId", &id); id == "cleo-trusted" {
			if !event.Decode("isError", &failed) || failed {
				t.Fatalf("the trusted send failed:\n%s", dueModelTrail(self.engine))
			}
			break
		}
	}
	self.ended(ctx, t, run.Agent)
	self.awaitDelivered(ctx, t, self.mailbox.Address, subject)
}

// Refuses each hostile file at its review, by the rule it breaks, with nothing written outside or in the vault.
func (self *prog1Cleo) refuseHostile(ctx context.Context, t testing.TB, file []byte) {
	t.Helper()
	directory := t.TempDir()
	escape, incoming := filepath.Join(directory, "escape"), filepath.Join(directory, "incoming")
	for _, made := range []string{escape, incoming} {
		if err := os.Mkdir(made, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	archives, err := computetest.HostileProgramArchives(file, escape, sidecar.DefaultProgramSettings().ExpandedMaxByteCount+1)
	if err != nil {
		t.Fatal(err)
	}
	held := self.programs(ctx, t)
	path := filepath.Join(incoming, "hostile.agentx")
	for _, archive := range archives {
		if err := os.WriteFile(path, archive.Data, 0o600); err != nil {
			t.Fatal(err)
		}
		if answer, err := self.terminal.app.Programs().ReviewImport(path); err == nil || !strings.Contains(err.Error(), archive.Refusal) {
			t.Errorf("%s: the app answered %q, %v, want a refusal for %q", archive.Name, answer, err, archive.Refusal)
		} else {
			sayUserReview(prog1CleoDesktop, "the refusal of "+archive.Name, err.Error(), archive.Refusal)
		}
		self.imports(archive.Data, false)
		if tree := programTree(t, directory); len(tree) != 1 || tree[path] != string(archive.Data) {
			t.Errorf("%s left %d files", archive.Name, len(tree))
		}
	}
	if after := self.programs(ctx, t); !slices.Equal(after, held) {
		t.Errorf("the hostile files changed Cleo's programs from %d to %d", len(held), len(after))
	}
}

// Takes the same program with other instructions, and a schedule, after Cleo trusted hers. It arrives as a program of its
// own, untrusted and unscheduled, and the trusted one keeps its words.
func (self *prog1Cleo) importChanged(ctx context.Context, t testing.TB, file []byte, trusted sidecar.Id) {
	t.Helper()
	members, err := computetest.ReadProgramArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	schedule := []byte(`{"trigger":"daily 07:00","runner":"any"}`)
	hashes := map[string]string{}
	for _, member := range members {
		if member.Header.Name == "agents/"+prog1Drafter+".md" {
			member.Data = []byte(prog1Changed)
			member.Header.Size = int64(len(member.Data))
			digest := sha256.Sum256(member.Data)
			hashes[member.Header.Name] = hex.EncodeToString(digest[:])
		}
	}
	digest := sha256.Sum256(schedule)
	hashes["schedule.json"] = hex.EncodeToString(digest[:])
	members = append(members, &computetest.ProgramArchiveMember{
		Header: &tar.Header{Name: "schedule.json", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(schedule)), Format: tar.FormatPAX}, Data: schedule,
	})
	index := slices.IndexFunc(members, func(member *computetest.ProgramArchiveMember) bool { return member.Header.Name == "agentx.json" })
	if index < 0 || len(hashes) != 2 {
		t.Fatal("the shared file has no manifest or no drafter")
	}
	manifest, inventory := map[string]json.RawMessage{}, map[string]string{}
	if err := json.Unmarshal(members[index].Data, &manifest); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(manifest["files"], &inventory); err != nil {
		t.Fatal(err)
	}
	maps.Copy(inventory, hashes)
	manifest["files"] = userProgramJson(t, inventory)
	members[index].Data = userProgramJson(t, manifest)
	members[index].Header.Size = int64(len(members[index].Data))
	changed, err := computetest.WriteProgramArchive(members)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "changed.agentx")
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	before := self.version(ctx, t, trusted)
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewImport(path)
	sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	if sheet.Trusted || sheet.Sha256 == before.Program.Source || sheet.Schedule == nil || !sheet.Schedule.Off {
		t.Fatalf("the changed file's sheet: %+v", sheet)
	}
	raw, err = programs.Import(sheet.ReviewId, string(userProgramJson(t, map[string]any{"models": map[string]string{prog1Drafter: prog1Model("scout")}})))
	imported := userReviewJson[sidecar.ProgramImportResult](t, raw, err)
	if imported.ProgramId == trusted || imported.Trusted || imported.Source != sheet.Sha256 {
		t.Fatalf("the changed file came in as %+v", imported)
	}
	self.imports(changed, true)
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if row := self.page(t, imported.ProgramId).Program; row.Trusted {
		t.Error("the changed program took over the trust of the first")
	}
	if rows := tmplSchedules(ctx, t, self.core); len(rows) != 0 {
		t.Errorf("the file's schedule made %d rows", len(rows))
	}
	after := self.version(ctx, t, trusted)
	if after.EntryId != before.EntryId || !after.Program.Trusted {
		t.Error("the changed file changed the program Cleo trusts")
	}
	for _, agent := range after.Program.Agents {
		if agent.Spec.Instructions == prog1Changed {
			t.Errorf("Cleo's trusted %s took the changed file's instructions", agent.Spec.Name)
		}
	}
}

// PROG-2. Sam has two digests of his mail due at seven every morning. The one that saves its summary in his vault needs
// nobody. The one that also mails it waits at the send, although he approved the address, since it has read mail from
// outside. His desktop wakes late once, sleeps through a day once, and moves to another zone. A program he changes doesn't
// run until he approves it as it now is, and a desktop he removes runs nothing.
func TestE2eUserProg2(t *testing.T) {
	qualification := qualifyUserReview(t, "PROG-2", 4)
	closing := closeTmpl(t, "PROG-2", nil)
	withProg2Sam(t, func(t testing.TB, ctx context.Context, sam *prog2Sam) {
		const (
			firstDigest, secondDigest, lastDigest = "The studio rehearses on Friday. The blue score comes along.", "Friday's rehearsal still stands.", "One visitor comes on Friday."
			unanswered, answered                  = "Friday at the studio, first morning", "Friday at the studio, second morning"
		)
		const edited = "the edited instructions"
		closing.settings.Privacy.UnshownKindReasons[edited] = "a program's page shows its description and each agent's role and model, and the instructions stand in its signed definition"
		for kind, text := range map[string]string{
			"the studio's message": prog2Body, "the digest's instructions": prog2DigestTask, edited: prog2EditedTask, "the digest's goal": prog2Goal,
			"the first digest": firstDigest, "the second digest": secondDigest, "the last digest": lastDigest, "the unanswered subject": unanswered, "the answered subject": answered,
		} {
			closing.Plant(closing.currentCapture(), kind, text)
		}
		home, morning := sam.home.String(), func(days int) time.Time { return prog2Morning(sam.home, sam.evening, days) }

		// the evening before: each schedule starts with Sam's approval of all it may do
		digest, version := sam.saveDigest(ctx, t, prog2DigestName, prog2Digest, prog2DigestTask,
			sidecar.AgentToolWorkPlan, sidecar.HarnessToolMailList, sidecar.HarnessToolMailRead, sidecar.HarnessToolRecordAppend)
		mailed, _ := sam.saveDigest(ctx, t, prog2MailedName, prog2Mailer, prog2MailedTask, sidecar.HarnessToolMailRead, "mail_send")
		sam.scheduleAtTerminal(ctx, t, digest, home)
		sam.scheduleInApp(ctx, t, mailed)
		if shown := sam.terminal.run(t, ctx, "program", "notify", digest.Id.String()); !strings.Contains(shown, "You'll be told when program") {
			t.Fatalf("ur program notify printed\n%s", shown)
		}
		listed := sam.ur(ctx, t, home, "program", "ls", "--scheduled")
		if next := "next " + morning(0).UTC().Format("2006-01-02 15:04Z"); strings.Count(listed, next) != 2 {
			t.Fatalf("ur program ls does not show both programs with %q:\n%s", next, listed)
		}
		sayUserReview(prog2Desktop, prog2List, listed, prog2DigestName, prog2MailedName)
		if made := len(sam.engine.Calls()); made != 0 {
			t.Fatalf("%d model calls before the first morning", made)
		}
		qualification.checkpoint(t, sam.world)

		// the desktop sleeps through seven o'clock, and wakes two hours late, inside the six a schedule gives it
		sam.scriptDigest(t, "first", firstDigest)
		sam.scriptMailed(t, "first", unanswered, firstDigest)
		sam.clock.advanceTo(t, morning(0).Add(2*time.Hour))
		parked := sam.asks(ctx, t, "first-send")
		sam.comesTo(ctx, t, digest, sidecar.ProgramScheduleCompleted, morning(1))
		sam.requireRead(t, "first-mail")
		sam.opens(ctx, t, firstDigest)
		sam.tells(ctx, t, digest, sidecar.ProgramFinishReasonGoalDone)
		sayUserReview(prog2Desktop, "ur program show", sam.showsGoal(ctx, t, digest), prog2DigestTask, prog2Goal)
		sam.comesTo(ctx, t, mailed, sidecar.ProgramScheduleRunning, morning(1))
		if count := sam.delivered(ctx, t, sam.mailbox.Address, unanswered); count != 0 {
			t.Fatalf("%d summaries left before Sam answered", count)
		}
		// nobody answers, and the pause limit ends the run with nothing sent
		calls := len(sam.engine.Calls())
		sam.clock.advanceTo(t, parked.Expires)
		sam.comesTo(ctx, t, mailed, sidecar.ProgramSchedulePausedTimeout, morning(1))
		if count := sam.delivered(ctx, t, sam.mailbox.Address, unanswered); count != 0 || len(sam.engine.Calls()) != calls {
			t.Fatalf("the unanswered send left %d summaries and %d more model calls", count, len(sam.engine.Calls())-calls)
		}
		const stopped = "last run stopped, nobody answered in time"
		if listed = sam.ur(ctx, t, home, "program", "ls", "--scheduled"); !strings.Contains(listed, stopped) {
			t.Fatalf("ur program ls does not say why the mailed digest ended:\n%s", listed)
		}
		sayUserReview(prog2Desktop, prog2List, listed, stopped)
		// the first time that fails is told once, and the schedule goes on (owner decision 1256)
		sam.tells(ctx, t, mailed, sidecar.ProgramFinishReasonScheduleFailed)
		sam.settle(unanswered, false)
		qualification.checkpoint(t, sam.world)

		// the next morning it is awake, and Sam answers
		sam.scriptDigest(t, "second", secondDigest)
		sam.scriptMailed(t, "second", answered, secondDigest)
		sam.clock.advanceTo(t, morning(1))
		parked = sam.asks(ctx, t, "second-send")
		prog1Script(t, sam.engine, prog2Mailer, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Resumed}, Text: []string{"The summary is out."}})
		sam.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, sdk.SidecarDecisionApprove)
		sam.comesTo(ctx, t, mailed, sidecar.ProgramScheduleCompleted, morning(2))
		sam.awaitDelivered(ctx, t, sam.mailbox.Address, answered)
		sam.settle(answered, true)
		sam.comesTo(ctx, t, digest, sidecar.ProgramScheduleCompleted, morning(2))
		sam.opens(ctx, t, secondDigest)
		sam.tells(ctx, t, digest, sidecar.ProgramFinishReasonGoalDone)

		// it is off from then until eight hours past the third morning, which is gone for good
		calls = len(sam.engine.Calls())
		sam.sleep()
		sam.clock.advanceTo(t, morning(2).Add(8*time.Hour))
		sam.wake(t)
		for _, program := range []*sidecar.Program{digest, mailed} {
			sam.comesTo(ctx, t, program, sidecar.ProgramScheduleSkippedLate, morning(3))
		}
		// Sam travels, and the schedules keep the zone he approved them in
		travel := "Asia/Tokyo"
		if home == travel {
			travel = "America/Denver"
		}
		listed = sam.ur(ctx, t, travel, "program", "ls", "--scheduled")
		if next := "next " + morning(3).UTC().Format("2006-01-02 15:04Z"); strings.Count(listed, next) != 2 || strings.Count(listed, "last run skipped, its runner was off") != 2 {
			t.Fatalf("after a day off ur program ls does not show both programs with %q:\n%s", next, listed)
		}
		sayUserReview(prog2Desktop, prog2List, listed, "last run skipped, its runner was off")
		if made := len(sam.engine.Calls()); made != calls {
			t.Fatalf("the missed morning made %d model calls", made-calls)
		}

		// he turns the mailed digest off and changes the other one, which holds its next run
		if shown := sam.terminal.run(t, ctx, "program", "unschedule", mailed.Id.String()); !strings.Contains(shown, "Turned off schedule") {
			t.Fatalf("ur program unschedule printed\n%s", shown)
		}
		if off := sam.schedule(t, mailed); off.State != "off" || !off.NextRun.IsZero() {
			t.Fatalf("the mailed digest's schedule is %+v after Sam turned it off", off)
		}
		digest.Agents[0].Spec.Instructions = prog2EditedTask
		sam.put(ctx, t, digest, &version)
		held := func(when, outcome, reason string) {
			t.Helper()
			if row := sam.schedule(t, digest); row.State != "paused" || !row.Paused || row.WaitsOn != "approval" || row.LastOutcome != outcome || row.LastReason != reason {
				t.Fatalf("%s the changed digest's schedule is %+v", when, row)
			}
			if made := len(sam.engine.Calls()); made != calls {
				t.Fatalf("%s the changed digest made %d model calls", when, made-calls)
			}
		}
		held("before its morning", sidecar.ProgramScheduleSkippedLate, "")
		// that morning ends with nothing run, and the desktop tells him that the schedule waits for him
		sam.clock.advanceTo(t, morning(3))
		sam.pauses(ctx, t, digest)
		sam.tells(ctx, t, digest, sidecar.ProgramFinishReasonSchedulePaused)
		held("on its morning", sidecar.ProgramScheduleStopped, sidecar.ProgramScheduleReasonApproval)
		if listed = sam.ur(ctx, t, travel, "program", "ls", "--scheduled"); !strings.Contains(listed, prog2WaitsApproval) {
			t.Fatalf("ur program ls does not say what the changed digest waits for:\n%s", listed)
		}
		sayUserReview(prog2Desktop, prog2List, listed, prog2WaitsApproval)
		qualification.checkpoint(t, sam.world)

		// he lives in New York by the day before the clocks move there, and approves the digest as it now is
		savings, err := time.LoadLocation(prog2SavingsZone)
		if err != nil {
			t.Fatal(err)
		}
		moved := prog2SavingsMorning(t, savings, sam.clock.Now())
		before := time.Date(moved.Year(), moved.Month(), moved.Day()-1, 7, 0, 0, 0, savings)
		sam.clock.advanceTo(t, before.Add(7*time.Hour))
		// the schedule waits for him however long he takes, and no morning since came due
		held("months later", sidecar.ProgramScheduleStopped, sidecar.ProgramScheduleReasonApproval)
		sam.scheduleAtTerminal(ctx, t, digest, prog2SavingsZone)
		// His approval starts later mornings alone. His record signs it by the real clock, though, months behind the
		// schedules' own, so New York's mornings since the one that ended count as missed, up to that day's.
		approved := sidecar.ProgramScheduleStopped
		if morning(3).Before(before) {
			approved = sidecar.ProgramScheduleSkippedLate
		}
		sam.comesTo(ctx, t, digest, approved, moved)
		if night := moved.Sub(before); night != 23*time.Hour && night != 25*time.Hour {
			t.Fatalf("the clocks moved, and the mornings are %s apart", night)
		}
		sam.scriptDigest(t, "last", lastDigest)
		sam.clock.advanceTo(t, moved)
		after := time.Date(moved.Year(), moved.Month(), moved.Day()+1, 7, 0, 0, 0, savings)
		sam.comesTo(ctx, t, digest, sidecar.ProgramScheduleCompleted, after)
		sam.opens(ctx, t, lastDigest)
		sam.tells(ctx, t, digest, sidecar.ProgramFinishReasonGoalDone)
		if edited := dueText(sam.engine.Calls()[calls].Request); !strings.Contains(edited, prog2EditedTask) {
			t.Fatalf("the approved digest runs by other words than Sam's:\n%s", edited)
		}
		if count := sam.delivered(ctx, t, sam.mailbox.Address, answered); count != 1 {
			t.Fatalf("%d copies of the answered summary arrived", count)
		}
		qualification.checkpoint(t, sam.world)

		// he removes the desktop on his phone, which starts nothing more and shows on the phone as waiting for him
		calls = len(sam.engine.Calls())
		// his phone and the computer that receives his mail each raise one alarm of the version they drop, which is asked
		// below; the desktop raises one too where it reads the setting between its removal in the log and the server's word
		// for it, at which it stops
		if err := closing.Surprises().Expect("the setting Sam chose at the desktop ends with it, and each of his devices says so (DESIGN-COMPUTE 16.6, QD-1392)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventRecordAlarm)+" "+string(sidecar.SidecarRecordAlarmPathRule)+
				` repo \S+ peer `+sam.core.Identity().SidecarId.String()+"$", 2, 3); err != nil {
			t.Fatal(err)
		}
		revoked := userLifeRevokePhone(ctx, t, sam.app, sam.core.Identity().SidecarId)
		if _, err := sam.core.ConfigFollower().Client().WaitFor(ctx, revoked); err != nil {
			t.Fatalf("the desktop did not follow its own removal: %v", err)
		}
		// the hint that says so, as the desktop's connection hands it on
		if verified, err := sam.core.VerifyRevocationClaim(ctx); err != nil || !verified {
			t.Fatalf("the desktop did not verify its own removal: %v", err)
		}
		awaitPassiveVaultT3(t, ctx, "the removed desktop to stop", func(context.Context) (bool, error) {
			return sam.core.Status().State == sidecar.SidecarStateRevoked, nil
		})
		sam.clock.advanceTo(t, after.Add(time.Hour))
		raw, err := sam.app.Programs().Show(digest.Id.String())
		if row := userReviewJson[sidecar.ProgramPage](t, raw, err).Schedule; row == nil || row.State != "paused" || row.WaitsOn != "approval" {
			t.Fatalf("Sam's phone shows the removed desktop's schedule as %+v", row)
		}
		sayUserReview(prog2Phone, "the digest's page", raw, `"waits_on":"approval"`)
		mail := sam.network.Clients[1].Sidecar()
		if _, err := mail.ConfigFollower().Client().WaitFor(ctx, revoked); err != nil {
			t.Fatalf("the computer that receives Sam's mail did not follow the removal: %v", err)
		}
		for device, core := range map[string]*sidecar.Sidecar{"phone": sam.app.Core(), "mail computer": mail} {
			config, err := core.MemberHarnessConfig()
			if err != nil {
				t.Fatal(err)
			}
			if read, err := config.Read(ctx); err != nil || read.Source != sidecar.MemberHarnessConfigSourceMissing || len(read.PassedOver) != 1 {
				t.Fatalf("Sam's %s still takes the setting the removed desktop wrote: %+v, %v", device, read, err)
			}
		}
		if made := len(sam.engine.Calls()); made != calls || sam.engine.Remaining() != 0 {
			t.Fatalf("the removed desktop made %d model calls, with %d scripted turns left", made-calls, sam.engine.Remaining())
		}
		sam.closes(t, closing)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// PROG-2, the budget and the disclosure. Sam's digest here runs on a model he pays for, whose provider sees what it is
// sent. A run stops at the budget he approved, before the call that could pass it. Once the provider changed what it does
// with what it is sent, it gets nothing more until he has approved that on his phone.
func TestE2eUserProg2Disclosure(t *testing.T) {
	qualification := qualifyUserReview(t, "PROG-2 disclosure", 2)
	closing := newCaseClose(t, "PROG-2", nil)
	closing.leaveOut("the direct path's own cases settle its calls, and this one keeps each settlement beside it and holds every run to its provider's calls and what they charged", sidecartest.CaseCheckMoney)
	withProg2Paid(t, func(t testing.TB, ctx context.Context, sam *prog2Paid) {
		const task = "the digest's instructions"
		closing.settings.Privacy.UnshownKindReasons[task] = "a program's page shows its description and each agent's role and model, and the instructions stand in its signed definition"
		closing.Plant(closing.currentCapture(), task, prog2PaidTask)
		closing.Plant(closing.currentCapture(), "the notes", par15NotesFact)
		acknowledges := func(version int) string {
			return fmt.Sprintf("acknowledging disclosure %s version %d for these runs alone", directFixtureDisclosure, version)
		}

		// the budget covers the first call's worst case, and what that call left of it not a second one's: the run stops
		// there, and the schedule waits until Sam gives it more
		sam.schedule(ctx, t, prog2PaidNarrowNanoUsd, acknowledges(1), "Budget $0.02 a run and $1.00 a month")
		// the lb refuses the run's first authorization: his laptop asks again, and the run makes one call within its budget
		authorized := qualification.disturb(t, sam.world.World, userRefusedAuthorization())
		sam.script(t, "narrow", 1)
		sam.morning(ctx, t, 0, sidecar.ProgramScheduleStopped, sidecar.ProgramScheduleReasonBudget, 1)
		authorized()
		if stops := sam.stopped(); len(stops) != 1 || !strings.HasPrefix(stops[0], sidecar.HarnessStopError+": ") || !strings.Contains(stops[0], "the run's budget has") {
			t.Fatalf("the run ended as %q, want it to stop at its budget", stops)
		}
		if spent := uint64(sam.world.provider.Calls()[0].ChargeMicro) * 1000; spent == 0 || prog2PaidNarrowNanoUsd < spent {
			t.Fatalf("the run spent %d nano-USD of its %d", spent, prog2PaidNarrowNanoUsd)
		}

		// Sam gives it more, and the next one ends its work
		sam.schedule(ctx, t, prog2PaidWideNanoUsd, acknowledges(1), "Budget $0.20 a run and $1.00 a month")
		sam.script(t, "wide", 2)
		sam.morning(ctx, t, 1, sidecar.ProgramScheduleCompleted, "", 2)
		if stops := sam.stopped(); len(stops) != 1 || !strings.HasPrefix(stops[0], sidecar.HarnessStopEnded+":") {
			t.Fatalf("the run ended as %q", stops)
		}
		if body := sam.world.provider.Calls()[2].Body; !bytes.Contains(body, []byte(par15NotesFact)) {
			t.Fatalf("the digest was written without the notes: %s", body)
		}

		// the provider says it keeps what it is sent now, so the next run sends it nothing, and the schedule waits for Sam
		sam.outside.publish(t, ctx, sam.world, sam.par15Laptop, 2, directFixtureDisclosure)
		sam.morning(ctx, t, 2, sidecar.ProgramScheduleStopped, sidecar.ProgramScheduleReasonModel, 0)
		if stops := sam.stopped(); 1 < len(stops) || len(stops) == 1 && !strings.HasPrefix(stops[0], sidecar.HarnessStopDisclosureRequired+":") {
			t.Fatalf("the run ended as %q, want it to stop at the disclosure", stops)
		}

		// he approves the schedule with what the provider says now, and it runs again, though the answer to his yes is lost
		accepted := qualification.disturb(t, sam.world.World, userLostPushBy(sam.phone.Sidecar().Identity().ClientId, sam.vault))
		sam.schedule(ctx, t, prog2PaidWideNanoUsd, acknowledges(2))
		accepted()
		sam.script(t, "acknowledged", 2)
		sam.morning(ctx, t, 3, sidecar.ProgramScheduleCompleted, "", 2)
		if refused := sam.world.provider.Refusals(); len(refused) != 0 {
			t.Fatalf("the provider refused %d calls", len(refused))
		}

		sam.closes(t, closing)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// PROG-3: how three programs of Dana's stand, on every device of hers.
func TestE2eUserProg3(t *testing.T) {
	runUserProg3(t, newUserVariantRun(t, "PROG-3", userVariantHosted, userVariantStore))
}

// One deterministic text reply to the named human or launch prompt.
func userProgramTurn(prompt, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{
		Match: &computetest.ScriptedMatch{UserText: prompt}, Text: []string{text},
		Usage: &sidecar.InferUsage{InputTokens: 11, OutputTokens: 5},
	}
}

// Opens the device's native Harness with a test-owned workspace.
func userProgramHarness(t testing.TB, core *sidecar.Sidecar, engine *computetest.ScriptedModel) *sidecar.Harness {
	t.Helper()
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	return harness
}

// Binds the admitted device's Record writer to its own member replica.
func userProgramWriter(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.SidecarRecord {
	t.Helper()
	core := device.Sidecar()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(device.Follower().Client(), core.EvsClient()); err != nil {
		t.Fatal(err)
	}
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	return writer
}

// Waits for the native run to finish its current turn.
func userProgramIdle(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for %s: %v", agent.Name(), err)
	}
}

// Reads the confirmed native Pi export, including its typed version 3 header
// and its session tree before invoking the test-only package format.
func userProgramPi(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, runId sidecar.Id) ([][]byte, []*sidecar.HarnessPiEntry) {
	t.Helper()
	exported, err := writer.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: runId, Confirmed: true})
	if err != nil || exported == nil || len(exported.Lines) < 2 || exported.UnheldCount != 0 || exported.ReceiptsOnly ||
		exported.NodeCount != len(exported.Lines)-1 {
		t.Fatalf("read the full confirmed Pi export of %s: %v", runId, err)
	}
	var header struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
		Id      string `json:"id"`
	}
	if err := json.Unmarshal(exported.Lines[0], &header); err != nil || header.Type != "session" || header.Version != 3 || header.Id != runId.String() {
		t.Fatalf("the Pi v3 header did not name the original run: %+v %v", header, err)
	}
	entries := make([]*sidecar.HarnessPiEntry, 0, exported.NodeCount)
	seen := map[string]bool{}
	for _, line := range exported.Lines[1:] {
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(line, entry); err != nil {
			t.Fatalf("the confirmed JSONL did not encode a readable Pi tree: %v", err)
		}
		parent, hasParent := entry.ParentId()
		if entry.Id() == "" || seen[entry.Id()] || (hasParent && !seen[parent]) {
			t.Fatal("the confirmed Pi tree has duplicate nodes or a missing parent")
		}
		seen[entry.Id()] = true
		entries = append(entries, entry)
	}
	return exported.Lines, entries
}

// Confirms the agent and run ids in the native cross-session link.
func userProgramRequireLink(t testing.TB, entries []*sidecar.HarnessPiEntry, direction string, agent sidecar.HarnessAgent) {
	t.Helper()
	for _, entry := range entries {
		if link := entry.Link(); link != nil && link.To == direction && link.AgentId == agent.Id() && link.RunId == agent.Run().Id() {
			return
		}
	}
	t.Fatalf("the native Pi tree did not link to its %s %s", direction, agent.Name())
}

// Marshals the exact fixture JSON displayed in review or sent to a viewer.
func userProgramJson(t testing.TB, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Commits a fixture's file through the admitted device's native signed EVS client.
func userProgramWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, data []byte) *sidecar.EvsWriteResult {
	t.Helper()
	result, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(data), Size: int64(len(data))})
	if err != nil {
		t.Fatalf("commit %s through EVS: %v", path, err)
	}
	return result
}

// Reads the committed file fresh and verifies the statement through the EVS client.
func userProgramRead(ctx context.Context, repo *sidecar.EvsRepo, path string) ([]byte, *sidecar.EvsFileInfo, error) {
	var content bytes.Buffer
	signed, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: userProgramMaxBytes}, &content)
	return content.Bytes(), signed, err
}
