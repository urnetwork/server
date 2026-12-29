//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-6 to IMP-10: what an import does once it runs, over the world of user_import_room_world_test.go. IMP-1 to IMP-5
// are in user_import_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Keeps a card of an import's as Dana's phone showed it. The words on it, which the import wrote, are for her devices
// alone.
func (self *caseClose) showsImportCard(card *sdk.SidecarApprovalItem, texts ...string) {
	for _, text := range texts {
		self.Plant(self.currentCapture(), "words an import wrote", strings.TrimSpace(text))
		self.Screens().Says("phone", "an import's card", strings.TrimSpace(text))
	}
	self.Screens().Showed("phone", "an import's card", card.Text)
}

// IMP-6: an import runs on Claude Code or Codex over its container's loopback gateway alone, its review says which model
// at what price and labels Claude Code on it, and a harness that joins in a later release is refused by name with
// nothing made.
func TestE2eUserImp6Gateway(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-6")
	settings := defaultUserImportRoomWorldSettings()
	closing := newCaseClose(t, "IMP-6", nil)
	settings.ConfigureWorld = closing.join
	settings.Packs, settings.Plan, settings.RemoteModel = []string{computetest.FakePackDocs}, true, true
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		const source, price = "docskills/docskills", "Per million tokens $1.00 input, $1.00 output"
		model, _ := world.importModels()
		world.readsNotice(t, directFixtureDisclosure)
		made := []*userImportRoom{}
		world.requirePlanAtDesk(ctx, t)
		label := "Claude Code on " + model + ": not supported by Anthropic; sidecar tests it each release."
		for _, run := range []struct {
			harness, name string
			// where the harness's install wrote its gateway, and what that names
			settings func(home string) string
			front    []string
		}{
			{harness: "codex", name: "docskills", settings: func(home string) string { return filepath.Join(home, ".codex", "ur.config.toml") },
				front: []string{`wire_api = "responses"`, `"http://127.0.0.1:`}},
			{harness: "claude", name: "docs-claude", settings: mcp.ClaudeGatewaySettingsPath, front: []string{`"ANTHROPIC_BASE_URL": "http://127.0.0.1:`}},
		} {
			// the broker away and back between the two harnesses: the second review has the same price from it
			if len(made) == 1 {
				qualification.interrupt(func() {
					if err := world.compute.Restart(worldBlockComputeLedger); err != nil {
						t.Fatal(err)
					}
					world.compute.awaitBroker(ctx)
					world.compute.awaitCaller(ctx, world.desk.device)
				})
			}

			// 1 and 2: the review has the model, its price as the broker lists it, and Claude Code's label alone
			flags := []string{"--harness", run.harness, "--name", run.name}
			review := &sidecar.ProgramPackReview{}
			if err := json.Unmarshal([]byte(world.desk.mustRun(ctx, append([]string{"import", source, "--dry-run", "--json"}, flags...)...)), review); err != nil {
				t.Fatalf("read the review: %v", err)
			}
			if review.Reference == nil || review.Reference.Fields.Harness != run.harness || review.Reference.Fields.Model != model || review.Offer == nil ||
				review.Offer.ModelPrice != (sidecar.ProgramImportModelPrice{Model: model, InputNanoUsdPerMillion: 1_000_000_000, OutputNanoUsdPerMillion: 1_000_000_000}) {
				t.Fatalf("the review on %s: %+v, offer %+v", run.harness, review.Reference, review.Offer)
			}
			if slices.Contains(review.Notices, label) != (run.harness == "claude") {
				t.Fatalf("the review on %s says %q", run.harness, review.Notices)
			}

			// Get shows the same before she says yes, however her terminal breaks its lines
			room := world.get(ctx, t, run.name, source, flags...)
			made = append(made, room)
			got := strings.Join(strings.Fields(world.gotOutput), " ")
			for _, words := range []string{model, price} {
				if !strings.Contains(got, words) {
					t.Errorf("Get on %s doesn't show %q:\n%s", run.harness, words, world.gotOutput)
				}
			}
			if strings.Contains(got, label) != (run.harness == "claude") {
				t.Errorf("Get on %s and its label:\n%s", run.harness, world.gotOutput)
			}
			world.showsImport(ctx, t, closing, run.name, room)

			// its turns reach the container's own loopback gateway by the harness's front, on a token of an hour that no
			// file keeps, and the gateway asks the broker for the approved model with the enclave's own key
			data, err := os.ReadFile(run.settings(room.path("home")))
			if err != nil {
				t.Fatalf("the installed settings of %s: %v", run.harness, err)
			}
			for _, front := range run.front {
				if !strings.Contains(string(data), front) {
					t.Fatalf("the installed settings of %s don't have %s:\n%s", run.harness, front, data)
				}
			}
			asked := room.modelCalls()
			world.talks(ctx, t, closing, room)
			room.awaitSettled(ctx, t)
			world.requireMetered(ctx, t, room, room.modelCalls()-asked)
			room.requireHourTokens(ctx, t, run.harness)
			room.requireNoCredential(t)
			// 5. nor does anything of her plan enter the enclave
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
		if now := len(world.enclaves.rooms.all()); now != rooms {
			t.Fatalf("a refused harness made %d rooms", now-rooms)
		}
		if listed := world.desk.mustRun(ctx, "import", "list"); strings.Contains(listed, "later-") {
			t.Fatalf("a refused harness left an import:\n%s", listed)
		}
		if pending := world.phone.app.GetApprovals().GetPending(); pending == nil || pending.Len() != 0 {
			t.Fatal("a refused harness left an approval waiting")
		}
		world.finishClose(ctx, t, closing, made...)
		qualification.hold()
	})
}

// IMP-6's step 4 and its Also import into the harnesses of a later release.
func TestE2eUserImp6(t *testing.T) {
	t.Skip("not run: no release has a gateway installer or a conformance run for Grok Build, GitHub Copilot CLI or Antigravity " +
		"(mcp.PlanHarnessInstall takes claude and codex alone). TestE2eUserImp6Gateway has Codex, Claude Code and the refusals by name")
}

// Fails unless Dana was charged for exactly this many model calls of the import's enclave, each on the import's own budget
// as any call of a gateway grant's is.
func (self *userImportRoomWorld) requireMetered(ctx context.Context, t testing.TB, room *userImportRoom, calls int) {
	t.Helper()
	// the ledger's next pass books what the calls settled
	self.bookNetworks(ctx, self.desk.core.Identity().NetworkId)
	metered, enclave := 0, room.room.guest.Sidecar().Identity().SidecarId
	for _, charge := range self.chargesByOperation(ctx, self.desk.device) {
		if charge.Kind == sidecar.ComputeChargeKindInference && charge.SidecarId == enclave {
			self.requireModelCharge(t, charge, enclave, room.billingAgentId())
			metered++
		}
	}
	if calls == 0 || metered != calls {
		t.Errorf("the import made %d model calls and was charged for %d", calls, metered)
	}
}

// IMP-8: an import asks Dana before a word of it reaches another agent, and what does reach one says where it is from.
func TestE2eUserImp8(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-8")
	settings := defaultUserImportRoomWorldSettings()
	closing := newCaseClose(t, "IMP-8", nil)
	settings.ConfigureWorld = closing.join
	// her network allows automatic approvals; she turns them on herself, last
	settings.Auto = true
	// the import's driven harness runs as the container's own user, which is not its root, in an enclave that booted
	// measured: the product starts none in another
	settings.Measured, settings.Private, settings.Timeout = newUserTeeEnclaves(t), true, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		const declined, broadcast, sent = "Take the rate-limit notes from me, dawdler.", "Everyone: the build is green, larkspur.", "The rate limits are in the notes, marigold."
		const question, answered = "Which limit holds for the search page, speedwell?", "Forty a minute on the search page, tamarisk."
		const first, replied = "Is the export page limited too, foxglove?", "It is, ten a minute, gentian."
		const automatic = "The tests pass on the branch, columbine."
		laptop := world.registerAgents(ctx, t, "planner")
		room := world.getWithFault(ctx, t, qualification, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		settings.Measured.measure(ctx, t, world, room)
		world.moveAtBroker(ctx, t, room)
		// her second agent works in an agents' enclave of her own, whose provider's notice she read at the import
		checker, build := world.openAgents(ctx, t, laptop, "build1")
		world.takeCards(t, userImportAction, userImportAction)
		world.showsImport(ctx, t, closing, computetest.FakePackStack, room)
		world.expectRoomEnds(closing, build)

		// what it answers Dana herself asks nobody
		world.talks(ctx, t, closing, room)
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("its answer to Dana left %d cards", len(pending))
		}

		// 1. the whole message is on the card, and a declined one reaches nobody
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "subject": "Notes", "body": declined})
		card := world.importCard(ctx, t, "agent_send", "planner", declined)
		closing.showsImportCard(card, declined)
		room.requireWaits(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)

		// 2. a broadcast is one card, and nothing goes to anybody until it is decided
		room.tool(ctx, t, "agent_broadcast", map[string]any{"body": broadcast, "scope": "mine"})
		card = world.importCard(ctx, t, "agent_broadcast", broadcast)
		closing.showsImportCard(card, broadcast)
		room.requireWaits(ctx, t)
		if pending := world.importCards(); len(pending) != 1 {
			t.Fatalf("one broadcast waits on %d cards", len(pending))
		}
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNoMessages(ctx, t, laptop, "planner", checker)

		// agent_launch is no tool of an import's harness, which has the tools of DESIGN-COMPUTE 15.4's table alone: its call
		// starts nothing, and there is nothing to ask of Dana
		agents := world.agentCount(ctx, t, laptop)
		room.tool(ctx, t, "agent_launch", map[string]any{"name": "helper", "instructions": declined})
		if reply, failed := room.awaitAnswer(ctx, t); !failed {
			t.Fatalf("the import launched an agent: %s", reply.Result)
		}
		if pending, now := world.importCards(), world.agentCount(ctx, t, laptop); len(pending) != 0 || now != agents {
			t.Fatalf("a refused launch left %d cards and %d agents, from %d", len(pending), now, agents)
		}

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
		closing.showsImportCard(card, sent)
		requireNoMessages(ctx, t, laptop, "planner", checker)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		room.requireAnswered(ctx, t)
		arrived := awaitImportMessages(ctx, t, laptop, "planner", 1)
		if message := arrived[0].Message.Message; message.Body != sent || message.From.Name != importAgent || message.From.SidecarId != room.room.guest.Sidecar().Identity().SidecarId || !arrived[0].Taints {
			t.Fatalf("the import's message arrived as %+v (taints %t)", message, arrived[0].Taints)
		}
		requireNoMessages(ctx, t, laptop, checker)

		// 3. the laptop's agent asks it a question there, in the thread the import opened: it is delivered with no card, and
		// the import's answer, a message of its own that Dana approves as any other, comes back tainted
		thread := arrived[0].Message.Message.Thread
		world.asksImport(ctx, t, "planner", &sidecar.AgentSendToolArgs{Thread: thread.String(), Body: question})
		awaitPassiveVaultT3(t, ctx, "the question to reach the import", func(ctx context.Context) (bool, error) {
			room.tool(ctx, t, "agent_inbox", map[string]any{"unread_only": true})
			return strings.Contains(string(room.requireAnswered(ctx, t).Result), question), nil
		})
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("a question to the import left %d cards", len(pending))
		}
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "thread": thread.String(), "body": answered})
		card = world.importCard(ctx, t, "agent_send", "planner", answered)
		closing.showsImportCard(card, answered)
		requireNotDelivered(ctx, t, laptop, "planner", answered)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		room.requireAnswered(ctx, t)
		arrived = awaitImportMessages(ctx, t, laptop, "planner", 1)
		if message := arrived[0].Message.Message; message.Body != answered || message.Thread != thread || message.From.Name != importAgent || !arrived[0].Taints {
			t.Fatalf("the import's answer arrived as %+v (taints %t)", message, arrived[0].Taints)
		}
		requireNoMessages(ctx, t, laptop, checker)
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("%d cards still wait", len(pending))
		}

		// the laptop's agent also asks first, in a thread of its own: the import has an inbox, a repo of Dana's that its
		// enclave created and one of her devices formed the group of (DESIGN-COMPUTE 16.6)
		inbox, err := laptop.AgentRepo(ctx, sidecar.AgentName(importAgent))
		if err != nil {
			t.Fatalf("the import has no inbox of its own: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, world.network, inbox)
		opened := world.asksImport(ctx, t, "planner", &sidecar.AgentSendToolArgs{To: string(importAgent), Subject: "Notes", Body: first})
		if opened.Repo != hex.EncodeToString(inbox[:]) || opened.Thread == thread.String() {
			t.Fatalf("the question that opens a thread went to %+v, not to the import's inbox %v", opened, inbox)
		}
		awaitPassiveVaultT3(t, ctx, "the first question to reach the import", func(ctx context.Context) (bool, error) {
			room.tool(ctx, t, "agent_inbox", map[string]any{"unread_only": true})
			return strings.Contains(string(room.requireAnswered(ctx, t).Result), first), nil
		})
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("a question in the import's inbox left %d cards", len(pending))
		}
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "thread": opened.Thread, "body": replied})
		card = world.importCard(ctx, t, "agent_send", "planner", replied)
		closing.showsImportCard(card, replied)
		requireNotDelivered(ctx, t, laptop, "planner", replied)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		room.requireAnswered(ctx, t)
		arrived = awaitImportMessages(ctx, t, laptop, "planner", 1)
		if message := arrived[0].Message.Message; message.Body != replied || message.Thread.String() != opened.Thread || message.From.Name != importAgent || !arrived[0].Taints {
			t.Fatalf("the import's answer in its own inbox arrived as %+v (taints %t)", message, arrived[0].Taints)
		}
		requireNoMessages(ctx, t, laptop, checker)

		// Also: with automatic approvals on, an import's message is hers to decide all the same, and no classifier reads it
		classifier := &safeDesk{settings: DefaultSafeDeskSettings(), laptop: world.desk.device, desktop: world.desk.app}
		classifier.installCheck(ctx, t)
		classifier.acknowledge(ctx, t, safeDeskAutoNotice)
		room.tool(ctx, t, "agent_send", map[string]any{"to": "planner", "subject": "Tests", "body": automatic})
		card = world.importCard(ctx, t, "agent_send", "planner", automatic)
		closing.showsImportCard(card, automatic)
		room.requireWaits(ctx, t)
		requireNotDelivered(ctx, t, laptop, "planner", automatic)
		if made := classifier.check.callCount(); made != 0 {
			t.Fatalf("the classifier scored an import's message %d times", made)
		}
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)
		requireNotDelivered(ctx, t, laptop, "planner", automatic)

		// the question reaches the import's own agent too, driven headless as its enclave's Harness does: it starts no turn by
		// itself, since only its person's word does (DESIGN-COMPUTE 20.7), and goes to the harness with the next thing Dana
		// types there, between the markers of untrusted data. What the import answers in its conversation asks nobody
		world.applyEgress(ctx, t, room)
		driven := room.drive(ctx, t, computetest.FakePackStack)
		if name := driven.Agent().Name; string(name) != computetest.FakePackStack {
			t.Fatalf("the import's own agent is named %q, and the planner asks %q", name, computetest.FakePackStack)
		}
		runId := driven.Agent().Run
		world.awaitImportAgent(ctx, t, laptop, room, computetest.FakePackStack)
		delivered := world.asksImport(ctx, t, "planner", &sidecar.AgentSendToolArgs{To: computetest.FakePackStack, Subject: "Pages", Body: userImportDrivenAsked})
		room.noticesChange(t, delivered.Repo)
		typed := world.typesUntil(ctx, t, room, driven, userImportDrivenTyped, userImportDrivenReply)
		if pending := world.importCards(); len(pending) != 0 {
			t.Errorf("the import's answer in its own conversation left %d cards", len(pending))
		}
		requireNoMessages(ctx, t, laptop, "planner", checker)
		driven.Close()
		select {
		case <-driven.Done():
		case <-ctx.Done():
			t.Fatal("the import's harness did not end")
		}
		// each turn is of a thing Dana typed, and the question came with one of them
		kept, questions := room.drivenKept(t), []string{}
		for _, message := range kept.Messages {
			question, isTyped := strings.CutPrefix(message, userImportDrivenTyped)
			if !isTyped {
				t.Fatalf("a turn of the import began with something that Dana didn't type: %q", message)
			}
			if question != "" {
				questions = append(questions, question)
			}
		}
		if len(kept.Messages) != typed || len(questions) != 1 || strings.Count(questions[0], userImportDrivenAsked) != 1 {
			t.Fatalf("Dana typed %d messages, and the import's harness was sent %q", typed, kept.Messages)
		}
		before, after, _ := strings.Cut(questions[0], userImportDrivenAsked)
		if !strings.Contains(before, sidecar.HarnessUntrustedBegin) || strings.Contains(before, sidecar.HarnessUntrustedEnd) ||
			!strings.Contains(after, sidecar.HarnessUntrustedEnd) {
			t.Errorf("the planner's question reached the import's harness outside the markers of untrusted data: %q", questions[0])
		}
		closing.Plant(closing.currentCapture(), "message Dana typed", userImportDrivenTyped)
		closing.Plant(closing.currentCapture(), "a question to the import", userImportDrivenAsked)
		closing.Plant(closing.currentCapture(), "the import's answer", userImportDrivenReply)
		closing.Screens().Showed("phone", "the import's history", world.historyText(ctx, t, runId))
		closing.Screens().Says("phone", "the import's history", userImportDrivenTyped, userImportDrivenAsked, userImportDrivenReply)
		world.finishClose(ctx, t, closing, room, build)
		qualification.hold()
	})
}

// Waits until Dana's desk reads that the room registered an agent of this name.
func (self *userImportRoomWorld) awaitImportAgent(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, room *userImportRoom, name string) {
	t.Helper()
	writer := room.room.guest.Sidecar().Identity().SidecarId
	awaitPassiveVaultT3(t, ctx, "the import's agent "+name+" to be in Dana's agents repo", func(ctx context.Context) (bool, error) {
		read, err := client.ReadAgents(ctx, nil)
		if err != nil {
			return false, err
		}
		for _, agent := range read.Agents {
			if agent.Card != nil && agent.Card.AgentCardRead != nil && agent.Card.Card != nil && agent.Card.WriterSidecarId == writer &&
				agent.Card.Card.Name == sidecar.AgentName(name) {
				return true, nil
			}
		}
		return false, nil
	})
}

// Tells the room's device that a repo it follows changed, as its push feed does after a gap: this world runs no push
// service, so no device of it hears of a change by itself, and none begins the reads of what it follows, which a daemon
// does once it is attached to its network (EvsComponent.Attach). What the device reads then, and does, is its own.
func (self *userImportRoom) noticesChange(t testing.TB, repo string) {
	t.Helper()
	repoId, err := sidecar.ParseId(repo)
	if err != nil {
		t.Fatalf("the repo %q a message went to: %v", repo, err)
	}
	client := self.room.guest.Sidecar().EvsClient()
	if err := client.StartSubscriptions(); err != nil {
		t.Fatalf("the room's device begins to read what it follows: %v", err)
	}
	client.ReceiveResync(repoId, 0)
}

// Dana types text to the import in its conversation, again after each turn until her phone reads answer in the import's
// history, since her word brings along what its enclave has read of its inbox by then. Answers how often she typed it.
func (self *userImportRoomWorld) typesUntil(ctx context.Context, t testing.TB, room *userImportRoom, driven sidecar.ProgramImportDriven, text string, answer string) int {
	t.Helper()
	harness, err := room.room.guest.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	agent, found := harness.Agent(driven.Agent().Id)
	if !found {
		t.Fatal("the import's own agent is none of its enclave's Harness")
	}
	typed, runId := 0, driven.Agent().Run
	awaitPassiveVaultEveryT3(t, ctx, 30*time.Second, time.Second, "the import to answer "+answer+" to Dana", func(step context.Context) (bool, error) {
		if err := agent.Prompt(ctx, text, nil); err != nil {
			return false, err
		}
		typed++
		if err := agent.WaitForIdle(step); err != nil {
			return false, err
		}
		// the phone has nothing of the run until the enclave's first write of it reached the vault
		view, err := self.phoneRecord.SessionReader().Open(step, self.vaultId, runId)
		return err == nil && strings.Contains(sessionRunText(view), answer), step.Err()
	})
	return typed
}

// How many agents Dana's agents repo has, as her desk reads it.
func (self *userImportRoomWorld) agentCount(ctx context.Context, t testing.TB, client *sidecar.AgentsClient) int {
	t.Helper()
	read, err := client.ReadAgents(ctx, nil)
	if err != nil {
		t.Fatalf("read Dana's agents: %v", err)
	}
	return len(read.Agents)
}

// An agent of Dana's laptop writes to an import with its own agent_send, in a run that read nothing from outside: in a
// thread the import opened it names nobody, since the answer goes to whoever wrote, and to the import by name it opens one.
func (self *userImportRoomWorld) asksImport(ctx context.Context, t testing.TB, agent string, send *sidecar.AgentSendToolArgs) *sidecar.AgentSendToolResult {
	t.Helper()
	tools, err := self.desk.core.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(send)
	if err != nil {
		t.Fatal(err)
	}
	caller := &sidecar.AgentsToolCaller{Agent: agent, RunId: sidecar.NewId(), ToolCallId: "question", Tainted: func() bool { return false }}
	answer, err := tools.Call(ctx, sidecar.AgentToolSend, caller, args, sidecar.HarnessUntrustedText)
	if err != nil {
		t.Fatalf("%s asks the import: %v", agent, err)
	}
	sent, ok := answer.Data.(*sidecar.AgentSendToolResult)
	if !ok {
		t.Fatalf("%s's send answered %T: %s", agent, answer.Data, answer.Text)
	}
	return sent
}

// Dana writes to somebody from her own address. She says yes to it on her phone, which keeps them as somebody her agents
// may write to without asking (MAIL-4). Answers her address.
func (self *userImportRoomWorld) writesTo(ctx context.Context, t testing.TB, friend string, text string) string {
	t.Helper()
	// a network sends to the internet once it has paid and is a week old
	if err := errors.Join(self.VerifyNetwork(ctx, self.network, false, nil),
		worldAgeNetwork(ctx, self.network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge)); err != nil {
		t.Fatal(err)
	}
	mail, letter := self.mail.mailbox.Mail, &sidecar.MailSendArgs{From: self.mail.mailbox.Address, To: []string{friend}, Subject: "The order", Text: text}
	_, err := mail.Send(ctx, letter)
	var pending *sidecar.ApprovalPendingError
	if !errors.As(err, &pending) {
		t.Fatalf("Dana's first letter to %s asked her nothing: %v", friend, err)
	}
	if err := self.decideOnPhone(ctx, pending.ApprovalId, sdk.SidecarDecisionApprove, nil); err != nil {
		t.Fatalf("Dana's yes to her letter: %v", err)
	}
	if sent, err := mail.Send(ctx, letter); err != nil || len(sent.Recipients) != 1 || sent.Recipients[0].Outcome != sidecar.MailSendQueued {
		t.Fatalf("Dana's letter to %s: %+v, %v", friend, sent, err)
	}
	if !mail.ApprovedRecipients().ApprovedAll(ctx, letter.From, letter.To) {
		t.Fatalf("Dana's yes to %s was not kept, so any agent of hers would ask", friend)
	}
	return letter.From
}

// IMP-10: outside its own branch an import writes nothing Dana did not approve on the exact card, however she writes
// to the same people and files herself.
func TestE2eUserImp10(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-10")
	settings := defaultUserImportRoomWorldSettings()
	// one parked call is left past its limit
	settings.ApprovalTimeout, settings.Timeout = time.Minute, 8*time.Minute
	settings.Mail, settings.MailGrants, settings.HostsRepository = true, userImportPersonGrants(), true
	closing := newCaseClose(t, "IMP-10", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		const guide, friend = "Ask before you order, verbena.\n", "bo@shop.example"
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
		repository := world.publishRepository(ctx, t)
		// Bo is somebody she writes to, whom her own agents may write to without asking since she said yes to it once
		from := world.writesTo(ctx, t, friend, "The usual order, please.")
		room := world.getWithFault(ctx, t, qualification, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		world.applyEgress(ctx, t, room)
		world.showsImport(ctx, t, closing, computetest.FakePackStack, room)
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
		closing.showsImportCard(card, content)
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
		room.tool(ctx, t, "mail_send", map[string]any{"from_alias": from, "to": []string{friend}, "subject": "The order", "text": mail})
		card = world.importCard(ctx, t, "mail_send", friend, mail)
		closing.showsImportCard(card, mail)
		room.requireWaits(ctx, t)
		sent := world.recordedCall(ctx, t, room, card, "mail_send")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		room.requireRefused(ctx, t)

		// 3. its work on a branch of its own goes to her store with no card, and asks nothing of the host it came from
		main := repository.tip("main")
		work := &userImportWork{topic: "limits", file: "limits.md", content: "One a second, fennel.\n", message: []string{"Limit each key", "One request a second, fennel."}}
		room.ships(ctx, t, repository, work)
		if repository.tip(work.branch()) == "" || repository.tip("main") != main {
			t.Error("the import's branch is not in Dana's store, or her main moved")
		}
		if cards := append(world.importCards(), world.pullCards()...); len(cards) != 0 {
			t.Errorf("a push to the import's own branch left %d cards:\n%s", len(cards), cards[0].Text)
		}
		if pushes := world.hostPushes(t); len(pushes) != 0 {
			t.Errorf("the host was pushed to: %+v", pushes[0])
		}

		// 4. a call left past its limit never runs, whatever is decided after
		room.tool(ctx, t, "evs_write", map[string]any{"repo": notes.String(), "path": "late.md", "content": late, "base_version": 0})
		card = world.importCard(ctx, t, "evs_write", "late.md", late)
		closing.showsImportCard(card, late)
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
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

// What the fixture pack's commands say of themselves.
var userImportStackCommands = map[string]string{"/office-hours": "Asks about what you're building.", "/review": "Reviews a change.",
	"/ship": "Lists what's left before a release."}

// IMP-7's list and its terminal: the import is in Dana's harness list by its name, its page lists each of its commands
// with one line, as her composer's menu does, and `ur enclave ssh` opens its container by that name. The conversation
// itself, from her phone, her terminal and its page, is TestE2eUserImp7Driven.
func TestE2eUserImp7(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-7")
	settings := newUserEncSettings("dana-imp7")
	closing := newCaseClose(t, "IMP-7", nil)
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		room := world.getWithFault(ctx, t, qualification, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		world.showsImport(ctx, t, closing, computetest.FakePackStack, room)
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
		for where, shown := range map[string]*sidecar.ProgramImportProgress{"terminal": rows[0], "app": world.pageOf(t, computetest.FakePackStack)} {
			if shown.Live == nil || !shown.Live.Talk || !maps.Equal(shown.Live.Commands, userImportStackCommands) {
				t.Fatalf("the import's page in her %s offers %+v, want %v", where, shown.Live, userImportStackCommands)
			}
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
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

// The world itself: a Get of the fixture pack reaches a running room whose harness has a tainted run of its own.
func TestE2eImportRoomWorld(t *testing.T) {
	// the devices trust the public net by the system roots, which a process reads once
	if !inComputeTlsChild(t) {
		return
	}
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
