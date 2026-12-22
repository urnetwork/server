//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-6 to IMP-10: what an import does once it runs, over the world of user_import_room_world_test.go. IMP-1 to IMP-5
// are in user_import_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Ends a case whose steps above passed and that has more the product cannot do yet.
func endUserImportPart(t *testing.T, caseId string, missing string) {
	t.Helper()
	if !t.Failed() && !t.Skipped() {
		t.Skip(caseId + " is not complete: " + missing + ". What this test checks passed above.")
	}
}

// IMP-6: an import runs on Claude Code or Codex over its container's loopback gateway alone, its review says which model
// at what price and labels Claude Code on it, and a harness that joins in a later release is refused by name with
// nothing made.
func TestE2eUserImp6(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs, settings.Plan = []string{computetest.FakePackDocs}, true
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const source = "docskills/docskills"
		world.requirePlanAtDesk(ctx, t)
		label := "Claude Code on " + userPolicyTee + ": not supported by Anthropic; sidecar tests it each release."
		for _, run := range []struct{ harness, name, profile string }{
			{harness: "codex", name: "docskills", profile: "home/.codex/ur.config.toml"},
			{harness: "claude", name: "docs-claude", profile: "home/.claude/settings.json"},
		} {
			// 1 and 2: the review has the model, its price as the broker lists it, and Claude Code's label alone
			flags := []string{"--harness", run.harness, "--name", run.name}
			review := &sidecar.ProgramPackReview{}
			if err := json.Unmarshal([]byte(world.desk.mustRun(ctx, append([]string{"import", source, "--dry-run", "--json"}, flags...)...)), review); err != nil {
				t.Fatalf("read the review: %v", err)
			}
			if review.Reference == nil || review.Reference.Fields.Harness != run.harness || review.Reference.Fields.Model != userPolicyTee || review.Offer == nil ||
				review.Offer.ModelPrice != (sidecar.ProgramImportModelPrice{Model: userPolicyTee, InputNanoUsdPerMillion: 2_125_000_000, OutputNanoUsdPerMillion: 2_621_093_750}) {
				t.Fatalf("the review on %s: %+v, offer %+v", run.harness, review.Reference, review.Offer)
			}
			if slices.Contains(review.Notices, label) != (run.harness == "claude") {
				t.Fatalf("the review on %s says %q", run.harness, review.Notices)
			}

			// its turns reach the container's own loopback gateway, whose token no file keeps
			room := world.get(ctx, t, run.name, source, flags...)
			asked := room.model.count()
			reply, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "Outline this repository."})
			if err != nil {
				t.Fatal(err)
			}
			if reply.ModelStatus != http.StatusOK || room.model.count() == asked {
				t.Fatalf("the turn on %s did not reach the room's gateway: %+v", run.harness, reply)
			}
			if data, err := os.ReadFile(room.path(run.profile)); err != nil || run.harness == "codex" && !strings.Contains(string(data), "http://127.0.0.1:") {
				t.Fatalf("the installed settings of %s: %v\n%s", run.harness, err, data)
			}
			// 5. nor does anything of her plan enter the enclave
			room.requireNoCredential(t)
			room.requireNoPlan(ctx, t)
		}

		// 3. a harness that joins later is refused by name, with the alternate, and nothing is made
		rooms := len(world.enclaves.rooms.all())
		// 5. an import takes no model of her plan, though her desk does
		if output, errorOutput, err := world.desk.run(ctx, "import", source, "--dry-run", "--harness", "codex", "--model", cache21DeskPlanLow); err == nil ||
			!strings.Contains(errorOutput, sidecar.ErrProgramImportChanged.Error()) {
			t.Fatalf("an import's review on a plan's model: %v\n%s%s", err, output, errorOutput)
		}
		for harness, says := range map[string]string{
			"grok": "Not yet: Grok Build runs imports from the first release after its conformance run passes. Codex runs this one", "copilot": "Not yet: GitHub Copilot CLI runs imports from the first release after its conformance run passes. Codex runs this one",
			"gemini": "Not yet: waits for the gateway to serve Gemini CLI. Codex runs this one",
		} {
			output, errorOutput, err := world.desk.run(ctx, "import", source, "--harness", harness, "--name", "later-"+harness)
			if err == nil || !strings.Contains(output+errorOutput, says) {
				t.Fatalf("ur import --harness %s: %v\n%s%s", harness, err, output, errorOutput)
			}
		}
		if made := len(world.enclaves.rooms.all()); made != rooms {
			t.Fatalf("a refused harness made %d rooms", made-rooms)
		}
		if listed := world.desk.mustRun(ctx, "import", "list"); strings.Contains(listed, "later-") {
			t.Fatalf("a refused harness left an import:\n%s", listed)
		}
		if pending := world.phone.app.GetApprovals().GetPending(); pending == nil || pending.Len() != 0 {
			t.Fatal("a refused harness left an approval waiting")
		}
	})
	endUserImportPart(t, "IMP-6", "no release has a gateway installer or a conformance run for Grok Build, GitHub Copilot CLI or Antigravity "+
		"(mcp.PlanHarnessInstall takes claude and codex alone), so step 4 and the Also have nothing to run; and the broker refuses an agents' "+
		"enclave its model calls (computeservice/engine.go), so the turns here ran on the room host's local model in place of the approved one")
}

// IMP-8: an import asks Dana before a word of it reaches another agent, and what does reach one says where it is from.
func TestE2eUserImp8(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	// her network allows automatic approvals; she turns them on herself, last
	settings.Auto = true
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const declined, broadcast, sent = "Take the rate-limit notes from me, dawdler.", "Everyone: the build is green, larkspur.", "The rate limits are in the notes, marigold."
		const automatic = "The tests pass on the branch, columbine."
		laptop := world.registerAgents(ctx, t, "planner")
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		// her second agent works in an agents' enclave of her own, whose provider's notice she read at the import
		checker := world.openAgents(ctx, t, laptop, "build1")

		// 1. the whole message is on the card, and a declined one reaches nobody
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "subject": "Notes", "body": declined})
		card := world.importCard(ctx, t, "agent_send", "planner", declined)
		room.requireWaits(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)

		// 2. a broadcast is one card, and nothing goes to anybody until it is decided
		room.tool(ctx, t, "agent_broadcast", map[string]any{"body": broadcast, "scope": "mine"})
		card = world.importCard(ctx, t, "agent_broadcast", broadcast)
		room.requireWaits(ctx, t)
		if pending := world.importCards(); len(pending) != 1 {
			t.Fatalf("one broadcast waits on %d cards", len(pending))
		}
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)

		// an agent has its card, and so the name it writes under, from its first call of the agents' tools
		room.tool(ctx, t, "agent_inbox", map[string]any{"unread_only": true})
		room.requireAnswered(ctx, t)
		importAgent := world.importAgent(ctx, t, laptop, room)
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("reading its inbox left %d cards", len(pending))
		}

		// 4. an approved one arrives once, from the import and tainted
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "subject": "Notes", "body": sent})
		card = world.importCard(ctx, t, "agent_send", "planner", sent)
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		room.requireAnswered(ctx, t)
		arrived := awaitImportMessages(ctx, t, laptop, "planner", 1)
		if message := arrived[0].Message.Message; message.Body != sent || message.From.Name != importAgent || message.From.SidecarId != room.room.guest.Sidecar().Identity().SidecarId || !arrived[0].Taints {
			t.Fatalf("the import's message arrived as %+v (taints %t)", message, arrived[0].Taints)
		}
		requireNoMessages(ctx, t, laptop, checker)
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("%d cards still wait", len(pending))
		}

		// Also: with automatic approvals on, an import's message is hers to decide all the same, and no classifier reads it
		classifier := &safeDesk{settings: DefaultSafeDeskSettings(), laptop: world.desk.device, desktop: world.desk.app}
		classifier.installCheck(ctx, t)
		classifier.acknowledge(ctx, t, safeDeskAutoNotice)
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "subject": "Tests", "body": automatic})
		card = world.importCard(ctx, t, "agent_send", "planner", automatic)
		room.requireWaits(ctx, t)
		requireNotDelivered(ctx, t, laptop, "planner", automatic)
		if made := classifier.check.callCount(); made != 0 {
			t.Fatalf("the classifier scored an import's message %d times", made)
		}
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNotDelivered(ctx, t, laptop, "planner", automatic)
	})
	endUserImportPart(t, "IMP-8", "an agent in an enclave has no inbox, since the network's log refuses its agent repo until evs_member is built "+
		"(AclState.checkRepoCreate, CACL-M14-01), and the enclave's Harness has no driver for an import's Claude Code or Codex (DESIGN-COMPUTE 43.11), "+
		"so the laptop agent's question cannot reach the import nor its answer come back (step 3), and agent_launch, a tool of the Harness alone, is not among an import's tools (step 2)")
}

// IMP-10: outside its own branch an import writes nothing Dana did not approve on the exact card, however she writes
// to the same people and files herself.
func TestE2eUserImp10(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	// one parked call is left past its limit
	settings.ApprovalTimeout, settings.Timeout = 90*time.Second, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const guide = "Ask before you order, verbena.\n"
		const content, late, mail = "Rate limits: 100 a minute, saffron.\n", "Rate limits: none at all, bramble.\n", "The order is in, and thank you, juniper."
		notes, err := world.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create the notes repo: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, world.network, notes)
		evs, err := world.desk.device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := evs.Repo(notes).Write(ctx, &sidecar.EvsWriteArgs{Path: "guide.md", Content: strings.NewReader(guide), Size: int64(len(guide))}); err != nil {
			t.Fatalf("write Dana's guide: %v", err)
		}
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		world.applyEgress(ctx, t, room)
		standing := func(path string) string {
			t.Helper()
			var content bytes.Buffer
			_, err := evs.Repo(notes).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
			if errors.Is(err, sidecar.ErrEvsPathAbsent) {
				return ""
			}
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			return content.String()
		}

		// 1. the card shows the path and the content, and the file stands only once she approves
		write := map[string]any{"repo": notes.String(), "path": "limits.md", "content": content, "base_version": 0}
		room.tool(ctx, t, "evs_write", write)
		card := world.importCard(ctx, t, "evs_write", "limits.md", content)
		room.requireWaits(ctx, t)
		if standing("limits.md") != "" {
			t.Fatal("the file was written before Dana decided")
		}
		written := world.recordedCall(ctx, t, room, card, "evs_write")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		room.requireAnswered(ctx, t)
		if standing("limits.md") != content {
			t.Fatal("the approved write is not the one that stands")
		}
		// a read needs nobody, and what it answers is marked untrusted, in a tainted run
		room.tool(ctx, t, "evs_read", map[string]any{"repo": notes.String(), "path": "guide.md"})
		if reply, failed := room.awaitAnswer(ctx, t); failed || !strings.Contains(string(reply.Result), "verbena") || !strings.Contains(string(reply.Result), "untrusted") {
			t.Errorf("the import's read answered %s%s\n%s", reply.Refusal, reply.Result, world.logged(room, "[harness]"))
		}
		if pending := world.importCards(); len(pending) != 0 {
			t.Errorf("a read left %d cards", len(pending))
		}
		if runs, err := room.room.guest.Sidecar().Runs(); err != nil || !runs.Tainted(room.runId) {
			t.Errorf("the import read a file in a run that is not tainted (%v)", err)
		}

		// 2. mail waits all the same, whoever it is to, and the import is told
		room.tool(ctx, t, "mail_send", map[string]any{"from_alias": "dana@mail.example", "to": []string{"bo@shop.example"}, "subject": "The order", "text": mail})
		card = world.importCard(ctx, t, "mail_send", "bo@shop.example", mail)
		room.requireWaits(ctx, t)
		sent := world.recordedCall(ctx, t, room, card, "mail_send")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)

		// 4. a call left past its limit never runs, whatever is decided after
		room.tool(ctx, t, "evs_write", map[string]any{"repo": notes.String(), "path": "late.md", "content": late, "base_version": 0})
		card = world.importCard(ctx, t, "evs_write", "late.md", late)
		left := world.recordedCall(ctx, t, room, card, "evs_write")
		room.requireRefused(ctx, t)
		if err := world.decideLate(ctx, card, sdk.SidecarDecisionApprove); err == nil {
			t.Fatal("the phone took an approval of a call past its limit")
		}

		// Also: her record keeps each of the three with what became of it
		world.requireRecorded(ctx, t, written, sidecar.ApprovalStatusSpent)
		world.requireRecorded(ctx, t, sent, sidecar.ApprovalStatusDenied)
		world.requireRecorded(ctx, t, left, sidecar.ApprovalStatusExpired)
		if standing("late.md") != "" {
			t.Fatal("a call nobody decided in time wrote its file")
		}
	})
	endUserImportPart(t, "IMP-10", "programImportRepository, which reads whether a branch is protected and whose it is, has no implementation, "+
		"so a push to the import's own branch is held too, and the container's git worker (sidecar/git_container_linux.go) is in the image's build alone, "+
		"so step 3 cannot run; and the shipped enclave daemon applies no network settings but none "+
		"(cli/cmd_enclave_daemon.go), so this test applied the import's for it, without which every read of a file is refused")
}

// IMP-7's first step and its terminal: the import is in Dana's harness list by its name, its page lists each of its
// commands with one line, as her composer's menu does, and `ur enclave ssh` opens its container by that name.
func TestE2eUserImp7(t *testing.T) {
	settings := newUserEncSettings("dana-imp7")
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		var listed struct {
			Harnesses []struct {
				Name string `json:"name"`
				Kind string `json:"kind"`
			} `json:"harnesses"`
		}
		app := world.phone.app
		text, err := app.RemoteHarnesses().List()
		if err == nil {
			err = json.Unmarshal([]byte(text), &listed)
		}
		if err != nil {
			t.Fatalf("list Dana's harnesses: %v", err)
		}
		named := 0
		for _, harness := range listed.Harnesses {
			if harness.Name == computetest.FakePackStack && harness.Kind == "enclave" {
				named++
			}
		}
		if named != 1 {
			t.Fatalf("Dana's harness list has the import %d times:\n%s", named, text)
		}

		rows := []*sidecar.ProgramImportProgress{}
		if err := json.Unmarshal([]byte(world.desk.mustRun(ctx, "import", "show", computetest.FakePackStack, "--json")), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("read the import's page: %d rows, %v", len(rows), err)
		}
		shown := rows[0]
		want := map[string]string{"/office-hours": "Asks about what you're building.", "/review": "Reviews a change.", "/ship": "Lists what's left before a release."}
		if shown.Live == nil || !shown.Live.Talk || !maps.Equal(shown.Live.Commands, want) {
			t.Fatalf("the import's page offers %+v, want %v", shown.Live, want)
		}

		// Also: a terminal in its container opens by the import's name, which is not its enclave's own. The desk's SSH takes
		// evidence the fixture's rooms cannot give, so the room first moves to a measured machine, as in ENC-1.
		desk := world.desk.core
		store, err := desk.EnclaveSettingsStore()
		if err != nil {
			t.Fatal(err)
		}
		if read, err := store.Read(ctx, room.at().EnclaveId); err != nil || read.File == nil || read.File.Name == computetest.FakePackStack {
			t.Fatalf("the import's enclave has a name of its own: %+v, %v", read, err)
		}
		settings.Measured.measure(ctx, t, world, room)
		world.readsNotice(t, par15RoomDisclosure)
		par15RegisterSsh(t, ctx, desk)
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.Identity().SidecarId, enclave: room.room.guest.Sidecar().Identity().SidecarId}
		desk.UseEnclaveSshDialForTest(t, relay.dial)
		prompt := "$ "
		if os.Getuid() == 0 {
			prompt = "# "
		}
		ended := world.desk.cli.converseSized(ctx, &pty.Winsize{Rows: 40, Cols: 100}, []userFlAnswer{{question: "Connect as agent to", reply: "y"},
			{until: prompt, reply: "echo tansy-$((40+2)) >tansy; cat tansy"}, {until: prompt, reply: "exit"}}, "enclave", "ssh", computetest.FakePackStack)
		if ended.err != nil || !strings.Contains(ended.output, "tansy-42") {
			t.Fatalf("ur enclave ssh %s: %v, relayed %s\n%s", computetest.FakePackStack, ended.err, relay.told(), ended.output)
		}
		// a session starts at the container's root
		if text, err := os.ReadFile(room.path("tansy")); err != nil || strings.TrimSpace(string(text)) != "tansy-42" {
			t.Errorf("Dana's terminal worked outside the import's container: %q, %v", text, err)
		}
	})
	endUserImportPart(t, "IMP-7", "the enclave's Harness has no driver for an import's Claude Code or Codex (DESIGN-COMPUTE 43.11: claude -p with "+
		"stream-json and a permission-prompt tool, or Codex's app-server), so no turn of the import streams, asks or waits for a permission in Dana's apps, "+
		"and Talk has no agent named after the import to open")
}

// IMP-9 needs the import's repository, which the product only has as an interface.
func TestE2eUserImp9(t *testing.T) {
	t.Skip("IMP-9 cannot run: programImportRepository (sidecar/program_import_runtime.go), which reads an import's branch and its protection, stages it, " +
		"and pushes it to its host with the person's connection, has no implementation, and nothing else opens an import's pull request")
}

// The world itself: a Get of the fixture pack reaches a running room whose harness has a tainted run of its own.
func TestE2eUserImportRoomWorld(t *testing.T) {
	runUserImportRoomWorld(t, defaultUserImportRoomWorldSettings(), func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		reply, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "What can you do here?"})
		if err != nil {
			t.Fatal(err)
		}
		if reply.ModelStatus != 200 || reply.Answer == "" || room.model.count() == 0 {
			t.Fatalf("the import's turn got no answer from its room's model: %+v", reply)
		}
		runs, err := room.room.guest.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if room.runId == (sidecar.Id{}) || !runs.Tainted(room.runId) {
			t.Fatal("the import's run is not tainted")
		}
	})
}
