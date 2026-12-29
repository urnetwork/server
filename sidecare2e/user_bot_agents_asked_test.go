//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-3 as Dana has it on her phone: she asks her bot what her agents are doing and has it message one, all of them, and
// read what came back, each through the bot's own agent tools.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot3AskedBot = "helper"

	userBot3AskedSummary   = "The parser retry test has a reproducible failure."
	userBot3AskedUntrusted = "Review the fuzzyguard warning."
	userBot3AskedParser    = "Is the parser retry deterministic now?"
	userBot3AskedLinter    = "Leave the fuzzyguard warning for tomorrow."
	userBot3AskedNotice    = "Everyone pause until the review is done."
	// Dana's word to her bot that asks nothing of it
	userBot3AskedIdle = "Thanks."
	// what the builder's model answers the first two messages it reads
	userBot3AskedReply     = "What about the 1th?"
	userBot3AskedNextReply = "What about the 2th?"
)

// The part of a request that names what was asked of a service, without its ids and its query.
var userBot3RouteId = regexp.MustCompile(`[0-9a-fA-F-]{16,}|[0-9]+`)

// Dana's bot on her phone, and the turns its scripted model still has to take.
type userBot3Asked struct {
	view   *sdk.SidecarHarness
	id     string
	agent  sidecar.HarnessAgent
	model  *computetest.ScriptedModel
	events <-chan string
}

// One thing Dana asks of her bot: its calls in order, each on what the last one answered, and its answer.
func (self *userBot3Asked) ask(ctx context.Context, t testing.TB, prompt, answer string, steps ...userBotFileStep) map[string]string {
	t.Helper()
	turns := []*computetest.ScriptedTurn{}
	match := &computetest.ScriptedMatch{AfterUserText: prompt}
	for _, step := range steps {
		turns = append(turns, &computetest.ScriptedTurn{Match: match,
			ToolCalls: []*computetest.ScriptedToolCall{{Id: step.id, Name: step.name, Arguments: userBot4Json(t, step.args)}}})
		match = &computetest.ScriptedMatch{AfterToolCallId: step.id}
	}
	if err := self.model.Script(append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{answer}})...); err != nil {
		t.Fatal(err)
	}
	if err := self.view.Prompt(self.id, prompt); err != nil {
		t.Fatalf("ask %q on the phone: %v", prompt, err)
	}
	return self.answered(ctx, t, answer, steps...)
}

// The bot's next answer in the app, after each of steps showed its result there. It answers each call's result by its id.
func (self *userBot3Asked) answered(ctx context.Context, t testing.TB, answer string, steps ...userBotFileStep) map[string]string {
	t.Helper()
	callIdResults := map[string]string{}
	for {
		event := &sidecar.HarnessEvent{}
		select {
		case line := <-self.events:
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatalf("read the app's event %s: %v", line, err)
			}
		case <-ctx.Done():
			t.Fatalf("the phone's bot never said %q, after %q: %v", answer, callIdResults, ctx.Err())
		}
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd:
			var id string
			var failed bool
			if !event.Decode("toolCallId", &id) || !event.Decode("isError", &failed) || failed {
				t.Fatalf("the app shows a failed call: %s", event.Field("result"))
			}
			callIdResults[id] = string(event.Field("result"))
		case sidecar.HarnessEventMessageEnd:
			message := event.Message()
			if message == nil || message.Role() != sidecar.HarnessPiRoleAssistant || message.Text() != answer {
				continue
			}
			for _, step := range steps {
				if result, ran := callIdResults[step.id]; !ran || !strings.Contains(result, step.result) {
					t.Fatalf("the app shows %s of %s without %q: %s", step.name, step.id, step.result, result)
				}
			}
			if err := self.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			return callIdResults
		}
	}
}

// What each service of the world was asked so far, by its method and its route.
func userBot3Routes(closing *caseClose) map[string]bool {
	routes := map[string]bool{}
	for _, service := range []string{"api", WorldBlockEvs, WorldBlockGkm} {
		for _, head := range closing.currentCapture().Bodies(sidecartest.PrivacyClassHandler, service+" request head") {
			line, _, _ := strings.Cut(string(head), "\n")
			line, _, _ = strings.Cut(line, "?")
			routes[service+" "+userBot3RouteId.ReplaceAllString(line, "*")] = true
		}
	}
	return routes
}

// Dana asks her bot on the phone. It lists the agents and leaves an untrusted one's words out, messages the one on the
// parser at once, asks her before it messages one it found by untrusted words, tells them all, and reads and closes the
// thread. The answers come back into the threads. No message of an agent's starts a turn (owner decision 1477): the
// builder reads what the bot sent once Dana speaks to it, and the bot the answers in the next turn that Dana's words begin.
func TestE2eUserBot3Asked(t *testing.T) {
	run := newUserVariantRun(t, "BOT-3", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		sidecar.UseInferReleaseManifestForTest(t, newUserBotFileModel(t, nil).Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-asks", 3, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Skill.WatchPassMinInterval = 50 * time.Millisecond
		})
		if err != nil {
			world.FailProgress(t, "enroll Dana's agent hosts", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		desktop, builderHost, linterHost := network.Owner(), network.Clients[1], network.Clients[2]
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		me, err := userBotAgentsClient(t, desktop).RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		vaultId := awaitWorldMemberVault(ctx, t, desktop.Follower(), desktop.MemberId)
		keys := func(repoIds ...sidecar.Id) { awaitWorldRepoKeys(t, ctx, world, network, repoIds...) }
		keys(me.AgentsRepoId, me.InboxRepoId, vaultId)
		dana := &userBot3Asked{model: newUserBotFileModel(t, nil), view: userBot4PhoneView(t, phone.app)}
		builder := openUserBot3Agent(ctx, t, builderHost, "builder", "", keys)
		if err := builder.client.WriteSummary(ctx, &sidecar.AgentSummaryWrite{Name: builder.card.Name, Summary: &sidecar.AgentSummary{
			Source: sidecar.AgentSummarySourceAgent, Text: "## In progress\n- " + userBot3AskedSummary,
		}}); err != nil {
			t.Fatal(err)
		}
		// Dana has the builder read the message the bot sent, whose answer waits for the bot's next turn
		answers := func(heard string) {
			t.Helper()
			builder.reads(ctx, t, "the builder's turn on what the bot sent", 1)
			client, err := phone.app.Core().AgentsClient()
			if err != nil {
				t.Fatal(err)
			}
			awaitPassiveVaultT3(t, ctx, "the builder's answer in the bot's thread", func(ctx context.Context) (bool, error) {
				waiting, err := client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: userBot3AskedBot})
				return slices.ContainsFunc(waiting, func(message *sidecar.AgentMessageRead) bool { return message.Message.Body == heard }), err
			})
			if dana.agent.Running() || dana.model.Saw([]byte(heard)) {
				t.Fatalf("the builder's answer %q started the bot", heard)
			}
		}
		// an external harness's agent, whose words no model of Dana's reads unasked
		linterMcp, closeLinterMcp, err := openAgentsMcp(ctx, linterHost, "linter")
		if err != nil {
			t.Fatalf("open the external harness's MCP session: %v", err)
		}
		defer closeLinterMcp()
		var linter sidecar.AgentRegisterToolResult
		readUserRecordMcp(ctx, t, linterMcp, sidecar.AgentToolRegister, map[string]any{"name": "linter"}, &linter)
		linterRepoId, err := sidecar.ParseId(linter.AgentRepo)
		if err != nil || linter.Name != "linter" {
			t.Fatalf("the external harness registered as %+v: %v", linter, err)
		}
		keys(linterRepoId)
		readUserRecordMcp(ctx, t, linterMcp, sidecar.AgentToolSummary, map[string]any{"text": "## In progress\n- " + userBot3AskedUntrusted}, new(map[string]any))
		core := phone.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		prepareUserBotFileRecord(ctx, t, core)

		if err := core.SetInferLocalEngine(dana.model); err != nil {
			t.Fatal(err)
		}
		showUserBotView(t, closing, "phone", "the bot's run", dana.view, "The builder has a failing parser test.", "Do you mean the linter?")
		if dana.id, err = dana.view.NewAgent(userBot4Json(t, map[string]any{"name": userBot3AskedBot, "model": computetest.ScriptedModelDefaultName,
			"tools": []string{sidecar.AgentToolWorkPlan, sidecar.AgentToolList, sidecar.AgentToolFind, sidecar.AgentToolSend,
				sidecar.AgentToolBroadcast, sidecar.AgentToolInbox, sidecar.AgentToolClose}})); err != nil {
			t.Fatalf("open Dana's bot on the phone: %v", err)
		}
		dana.agent = userBotFileAgent(t, core, dana.id)
		defer dana.agent.Close()
		events, closeEvents := watchUserBotFileEvents(ctx, dana.view)
		defer closeEvents()
		dana.events = events

		// 1. What her agents are doing: names, status and summaries, the external agent's as a stub
		listed := dana.ask(ctx, t, "What are my agents doing?", "The builder has a failing parser test.",
			userBotFileStep{id: "list", name: sidecar.AgentToolList, args: map[string]any{}, result: userBot3AskedSummary})
		if !strings.Contains(listed["list"], "linter") {
			t.Errorf("the bot's list leaves the linter out: %s", listed["list"])
		}

		// 2. "The one on the parser": one clear match on trusted words, messaged at once. A chaos run loses evs's answer to
		// one of the bot's messages, which its agent must still read once.
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, []sidecar.Id{builder.card.InboxRepoId, linterRepoId}[run.Seed%2]))
		sent := dana.ask(ctx, t, "Ask the one on the parser whether its retry is deterministic now.", "I asked the builder.",
			userBotFileStep{id: "find-parser", name: sidecar.AgentToolFind, args: map[string]any{"task": "parser"},
				result: "One clear match, on trusted text: builder."},
			userBot1PlanStep("plan-send", "Ask the builder"),
			userBotFileStep{id: "send-parser", name: sidecar.AgentToolSend,
				args: map[string]any{"to": "builder", "subject": "Parser retry", "body": userBot3AskedParser}, result: "Sent, message 1 of thread "})
		thread := userBot3SentThread(t, sent["send-parser"])
		// the answer goes to the bot that asked, in the same thread
		answers(userBot3AskedReply)

		// 3. A match on another writer's words is shown to Dana, and messaged only once she has said so
		dana.ask(ctx, t, "Tell the one on the fuzzyguard warning to leave it for tomorrow.", "Do you mean the linter?",
			userBotFileStep{id: "find-linter", name: sidecar.AgentToolFind, args: map[string]any{"task": "fuzzyguard"},
				result: "No clear match: show these to your person"})
		if held := userBot3Unread(ctx, t, linterMcp); len(held) != 0 {
			t.Fatalf("the linter was messaged before Dana confirmed it: %+v", held)
		}
		dana.ask(ctx, t, "Yes, the linter.", "I told the linter.",
			userBot1PlanStep("plan-linter", "Tell the linter"),
			userBotFileStep{id: "send-linter", name: sidecar.AgentToolSend,
				args: map[string]any{"to": "linter", "body": userBot3AskedLinter}, result: ", to linter."})
		if held := userBot3Unread(ctx, t, linterMcp); len(held) != 1 || held[0].Body != userBot3AskedLinter || held[0].From != userBot3AskedBot {
			t.Fatalf("the linter reads %+v, wanted the bot's one message", held)
		}

		disturbed()

		// 4. All of them
		told := dana.ask(ctx, t, "Tell them all to pause.", "I told them all.",
			userBot1PlanStep("plan-all", "Tell every agent"),
			userBotFileStep{id: "broadcast", name: sidecar.AgentToolBroadcast,
				args: map[string]any{"subject": "Pause", "body": userBot3AskedNotice}, result: ", to *."})
		answers(userBot3AskedNextReply)
		if held := userBot3Unread(ctx, t, linterMcp); len(held) != 1 || held[0].Body != userBot3AskedNotice ||
			held[0].Thread != userBot3SentThread(t, told["broadcast"]) {
			t.Fatalf("the linter reads %+v, wanted the broadcast once", held)
		}

		// 5. What came back, and the end of the thread
		read := dana.ask(ctx, t, "What did the builder say? Then close that thread.", "It asked what about the first.",
			userBotFileStep{id: "inbox", name: sidecar.AgentToolInbox, args: map[string]any{"thread": thread}, result: userBot3AskedReply},
			userBot1PlanStep("plan-close", "Close the parser's thread"),
			userBotFileStep{id: "close", name: sidecar.AgentToolClose, args: map[string]any{"thread": thread}, result: "Closed thread " + thread})
		if !strings.Contains(read["inbox"], "from builder (") {
			t.Errorf("the bot's inbox does not name who wrote: %s", read["inbox"])
		}
		// both answers came to the bot by themselves too, before a request of a turn that Dana began
		botClient, err := core.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		for {
			waiting, err := botClient.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: userBot3AskedBot})
			if err != nil {
				t.Fatal(err)
			}
			if len(waiting) == 0 {
				break
			}
			dana.ask(ctx, t, userBot3AskedIdle, "Glad to help.")
		}
		if !dana.model.Saw([]byte(userBot3AskedNextReply)) {
			t.Errorf("the bot never read %q", userBot3AskedNextReply)
		}
		if dana.agent.Run().Tainted() || dana.model.Remaining() != 0 {
			t.Fatalf("the bot's run is tainted %t with %d turns unused", dana.agent.Run().Tainted(), dana.model.Remaining())
		}
		if dana.model.Saw([]byte(userBot3AskedUntrusted)) {
			t.Fatal("the external agent's own words reached the bot's model unasked")
		}

		// Dana's app shows the closed thread, and draws it with nothing asked of a server but the repos' own sync
		phoneAgents := phone.app.Agents()
		inbox := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, thread))
		})
		if len(inbox.Threads) != 1 || !inbox.Threads[0].Closed || len(inbox.Threads[0].Messages) < 2 ||
			inbox.Threads[0].Messages[0].Body != userBot3AskedParser || inbox.Threads[0].Messages[1].Body != userBot3AskedReply {
			t.Fatalf("Dana's phone shows the thread as %s", userBot4Json(t, inbox))
		}
		before := userBot3Routes(closing)
		graph := readUserBotAgentsJson[sidecar.AgentsGraph](t, func() (string, error) { return phoneAgents.Graph(`{}`) })
		for route := range userBot3Routes(closing) {
			if !before[route] {
				t.Errorf("drawing the graph asked a service something new: %s", route)
			}
		}
		if len(before) == 0 || !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
			return edge.Kind == sidecar.AgentsGraphEdgeConversation && edge.Thread == thread && edge.From == userBot3AskedBot && edge.To == "builder"
		}) {
			t.Fatalf("the phone's graph does not draw the bot's thread with the builder: %s", userBot4Json(t, graph.Edges))
		}

		const spoken = "message to an agent"
		effects := closing.Effects()
		for _, body := range []string{userBot3AskedParser, userBot3AskedNotice} {
			effects.Did(spoken, "builder: "+body)
		}
		effects.Read(spoken, func(context.Context) ([]string, error) {
			heard := []string{}
			for _, text := range builder.talker.texts() {
				for _, body := range []string{userBot3AskedParser, userBot3AskedNotice, userBot3AskedLinter} {
					if strings.Contains(text, body) {
						heard = append(heard, "builder: "+body)
					}
				}
			}
			return heard, nil
		})
		plantUserBotWords(closing, map[string][]string{
			"a message": {userBot3AskedParser, userBot3AskedNotice, userBot3AskedLinter}, "an agent's summary": {userBot3AskedSummary},
		})
		expectUserBotNetwork(closing, network, []string{userBot3AskedParser, userBot3AskedNotice, userBot3AskedLinter, userBot3AskedSummary}, map[sidecar.Id]string{
			desktop.Sidecar().Identity().SidecarId: "desktop", builderHost.Sidecar().Identity().SidecarId: "builder host",
			linterHost.Sidecar().Identity().SidecarId: "linter host", core.Identity().SidecarId: "phone",
		}, "sidecar_admit by desktop", "sidecar_admit by desktop", "sidecar_admit by desktop", "repo_create(agents) by desktop",
			"repo_create(agent) by desktop", "repo_create(agent) by builder host",
			"repo_create(agent) by linter host", "repo_create(agent) by phone")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The thread a send's result, as the app shows it, says it went to.
func userBot3SentThread(t testing.TB, result string) string {
	t.Helper()
	found := regexp.MustCompile(` of thread ([0-9a-f]+), to `).FindStringSubmatch(result)
	if found == nil {
		t.Fatalf("the send's result names no thread: %s", result)
	}
	if id, err := hex.DecodeString(found[1]); err != nil || len(id) == 0 {
		t.Fatalf("the send went to thread %q", found[1])
	}
	return found[1]
}

// What the external harness's agent has not read yet, which this read takes.
func userBot3Unread(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) []*sidecar.AgentInboxMessage {
	t.Helper()
	unread := &sidecar.AgentInboxResult{}
	readUserRecordMcp(ctx, t, session, sidecar.AgentToolInbox, map[string]any{}, unread)
	return unread.Messages
}
