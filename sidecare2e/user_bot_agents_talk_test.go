//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-3's own agents at work: two that write to each other, which starts neither, until the wake limit, and another
// member's agent writing to Dana's. Every message reaches a run through the product's own delivery, never the test's.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot3Ask       = "Agree the release date with the tester."
	userBot3AskNext   = "Go on with the release date."
	userBot3TalkWakes = 2
	// what an agent's status says once its messages wait
	userBot3LimitedActivity = "Messages wait for you: too many messages from one sender this hour"
)

// How the person's own message to an agent opens for its reader.
const userBot3PersonNotice = "Your person wrote to your inbox by hand"

// The thread a send went to, as its result says it.
var userBot3SentIn = regexp.MustCompile(` of thread ([0-9a-f]+)`)

// The header an inbox message shows its reader.
var userBot3InboxHeader = regexp.MustCompile(`thread ([0-9a-f]+), (?:message|reply) \d+, from \S+ \(`)

// A model that answers what its inbox shows it: each message from another agent gets one reply in its thread. The
// person's ask opens a thread with peer, and goes on in it when they ask again. It is the scripted model, given each turn
// as it is read.
type userBot3Talker struct {
	*computetest.ScriptedModel
	// the agent the person's ask is about, "" where the person only chats
	peer string
	// what agent_send answers this model: the message sent, or the send waiting for the person
	answer string

	stateLock sync.Mutex
	planned   bool
	sent      int
	// the thread it opened with peer, "" before
	opened string
	heard  []string
	// the sends the model still owes, each agent_send's arguments but its body, oldest first
	owed []map[string]any
	// what the tool call of each id must answer for the model to go on
	results map[string]string
}

// A talker whose send is answered as a message that went out. peer is the agent it opens a thread with.
func newUserBot3Talker(t testing.TB, peer string) *userBot3Talker {
	t.Helper()
	return &userBot3Talker{ScriptedModel: newUserBotFileModel(t, nil), peer: peer, answer: " of thread ", results: map[string]string{}}
}

// The texts of the person's side the model has read, in order.
func (self *userBot3Talker) texts() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.heard)
}

// How many messages the model has asked to send.
func (self *userBot3Talker) sentCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sent
}

// Reads what is new in one call, then plays the turn it asks for.
func (self *userBot3Talker) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	// a message and a child's answer can arrive between the same two turns
	fresh := []string{}
	last := (*sidecar.InferMessage)(nil)
	for _, message := range slices.Backward(call.Request.Messages) {
		last = message
		if message.Role != sidecar.InferRoleUser {
			break
		}
		fresh = append(fresh, message.Text())
	}
	slices.Reverse(fresh)
	// a call that ends on the model's own words brings nothing to answer, and the scripted model refuses it
	if 0 < len(fresh) || last != nil && last.Role == sidecar.InferRoleTool {
		if err := self.script(fresh, last); err != nil {
			return err
		}
	}
	return self.ScriptedModel.Generate(ctx, call, emit)
}

// Scripts the one turn that follows fresh, the messages the model has not answered yet, and last, the message before
// them. No turn is scripted ahead of its call: an answer that arrives in between would leave it for a later call.
func (self *userBot3Talker) script(fresh []string, last *sidecar.InferMessage) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.heard = append(self.heard, fresh...)
	for _, text := range fresh {
		if strings.Contains(text, userBot3Ask) || strings.Contains(text, userBot3AskNext) || strings.Contains(text, userBot3PersonNotice) {
			// each word of the person's plans before its first write
			self.planned = false
		}
		if self.peer != "" && strings.Contains(text, userBot3Ask) {
			if self.opened == "" {
				self.owed = append(self.owed, map[string]any{"to": self.peer})
			} else {
				self.owed = append(self.owed, map[string]any{"thread": self.opened})
			}
		} else if header := userBot3InboxHeader.FindStringSubmatch(text); header != nil {
			// a reply goes back to its message's sender, whichever member's agent that is
			self.owed = append(self.owed, map[string]any{"thread": header[1]})
		}
	}
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{}}
	if last != nil && last.Role == sidecar.InferRoleTool {
		// a call that failed ends the model's turn with an error, whatever came after it
		if result := self.results[last.ToolCallId]; result == "" || !strings.Contains(last.Text(), result) {
			return fmt.Errorf("the talker's call %s was answered %q, not %q", last.ToolCallId, last.Text(), result)
		}
		if in := userBot3SentIn.FindStringSubmatch(last.Text()); in != nil && self.peer != "" && self.opened == "" {
			self.opened = in[1]
		}
		turn.Match.AfterToolCallId = last.ToolCallId
	} else if 0 < len(fresh) {
		turn.Match.UserText = fresh[len(fresh)-1]
	}
	switch {
	case len(self.owed) == 0 && len(fresh) == 0:
		turn.Text = []string{"Asked."}
	case len(self.owed) == 0:
		turn.Text = []string{"Nothing new."}
	case !self.planned:
		self.planned = true
		step := userBot1PlanStep(fmt.Sprintf("talk-plan-%d", self.sent+1), "Agree the release date")
		plan, err := json.Marshal(step.args)
		if err != nil {
			return err
		}
		self.results[step.id] = step.result
		turn.ToolCalls = []*computetest.ScriptedToolCall{{Id: step.id, Name: step.name, Arguments: string(plan)}}
	default:
		args := self.owed[0]
		self.owed = self.owed[1:]
		self.sent += 1
		args["body"] = fmt.Sprintf("What about the %dth?", self.sent)
		encoded, err := json.Marshal(args)
		if err != nil {
			return err
		}
		id := fmt.Sprintf("talk-%d", self.sent)
		self.results[id] = self.answer
		turn.ToolCalls = []*computetest.ScriptedToolCall{{Id: id, Name: sidecar.AgentToolSend, Arguments: string(encoded)}}
	}
	return self.Script(turn)
}

// A child's answer that comes between a talker's plan and its send, or beside the next message, costs no message its
// reply: each gets one, wherever the same words came in before.
func TestUserBot3TalkerAnswersEachMessageOnce(t *testing.T) {
	const childAnswer = `Child answer {"name":"tour-timekeeper","message":"Asked."}`
	message := func(thread string) string {
		return "A message in your inbox.\nthread " + thread + ", message 1, from tour-timekeeper (member_run), to tour-planner"
	}
	talker := newUserBot3Talker(t, "")
	history := []*sidecar.InferMessage{}
	hears := func(role sidecar.InferRole, toolCallId, text string) {
		history = append(history, &sidecar.InferMessage{Role: role, ToolCallId: toolCallId, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: text}}})
	}
	// asks the model for its next turn and adds it to the history: the call it made, or its words
	turn := func() (string, string) {
		t.Helper()
		words, id, arguments := "", "", ""
		call := &sidecar.InferCall{Name: computetest.ScriptedModelDefaultName, Request: &sidecar.InferRequest{Messages: slices.Clone(history)}}
		if err := talker.Generate(t.Context(), call, func(event *sidecar.InferEvent) {
			words += event.Text
			if event.ToolCall != nil {
				id, arguments = event.ToolCall.Id, event.ToolCall.Arguments
			}
		}); err != nil {
			t.Fatal(err)
		}
		hears(sidecar.InferRoleAssistant, "", words)
		return id, words + arguments
	}
	expect := func(wantId, want string) {
		t.Helper()
		if id, said := turn(); id != wantId || !strings.Contains(said, want) {
			t.Fatalf("the talker answered %q %q, not %q %q", id, said, wantId, want)
		}
	}
	hears(sidecar.InferRoleUser, "", message("aa01"))
	expect("talk-plan-1", "Agree the release date")
	hears(sidecar.InferRoleTool, "talk-plan-1", "Work plan updated.")
	hears(sidecar.InferRoleUser, "", childAnswer)
	expect("talk-1", "aa01")
	hears(sidecar.InferRoleTool, "talk-1", "Sent, message 2 of thread aa01")
	expect("", "Asked.")
	hears(sidecar.InferRoleUser, "", message("aa02"))
	hears(sidecar.InferRoleUser, "", childAnswer)
	expect("talk-2", "aa02")
	hears(sidecar.InferRoleTool, "talk-2", "Sent, message 4 of thread aa02")
	hears(sidecar.InferRoleUser, "", childAnswer)
	expect("", "Nothing new.")
	if talker.sentCount() != 2 || talker.Remaining() != 0 {
		t.Fatalf("the talker sent %d and left %d turns", talker.sentCount(), talker.Remaining())
	}

	// asked twice, it goes on in the thread it opened, and each word of its person's gets a plan
	talker, history = newUserBot3Talker(t, "tester"), nil
	hears(sidecar.InferRoleUser, "", userBot3Ask)
	expect("talk-plan-1", "Agree the release date")
	hears(sidecar.InferRoleTool, "talk-plan-1", "Work plan updated.")
	expect("talk-1", `"to":"tester"`)
	hears(sidecar.InferRoleTool, "talk-1", "Sent, message 1 of thread bb01, to tester.")
	expect("", "Asked.")
	hears(sidecar.InferRoleUser, "", userBot3PersonNotice+", from a device of theirs.\n"+userBot3Ask)
	expect("talk-plan-2", "Agree the release date")
	hears(sidecar.InferRoleTool, "talk-plan-2", "Work plan updated.")
	expect("talk-2", `"thread":"bb01"`)
	hears(sidecar.InferRoleTool, "talk-2", "Sent, message 2 of thread bb01, to tester.")
	expect("", "Asked.")
	if talker.sentCount() != 2 || talker.Remaining() != 0 {
		t.Fatalf("the talker that asks sent %d and left %d turns", talker.sentCount(), talker.Remaining())
	}
}

// One open agent on its own host, answering through talker.
type userBot3Agent struct {
	client  *sidecar.AgentsClient
	card    *sidecar.AgentRegistration
	agent   sidecar.HarnessAgent
	talker  *userBot3Talker
	settled chan struct{}
}

// Registers name on the host, waits until every device can write its inbox, and opens its run in the host's Harness.
func openUserBot3Agent(ctx context.Context, t testing.TB, host *sidecart3.T3Device, name, peer string, keys func(repoIds ...sidecar.Id)) *userBot3Agent {
	t.Helper()
	return openUserBot3AgentIn(ctx, t, host.Sidecar(), userBotAgentsClient(t, host), name, peer, keys)
}

// The same in a running sidecar's own Harness, whichever app or device runs it.
func openUserBot3AgentIn(ctx context.Context, t testing.TB, core *sidecar.Sidecar, client *sidecar.AgentsClient, name, peer string,
	keys func(repoIds ...sidecar.Id)) *userBot3Agent {
	t.Helper()
	card, err := client.Register(ctx, &sidecar.AgentRegisterArgs{Name: name, Harness: "ur-harness test", Model: computetest.ScriptedModelDefaultName})
	if err != nil || string(card.Name) != name {
		t.Fatalf("register the %s: %v", name, err)
	}
	keys(card.AgentsRepoId, card.InboxRepoId)
	prepareUserBotFileRecord(ctx, t, core)
	talker := newUserBot3Talker(t, peer)
	if err := core.SetInferLocalEngine(talker); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: name, Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.AgentToolWorkPlan, sidecar.AgentToolSend},
	})
	if err != nil || agent.Name() != name {
		t.Fatalf("open the %s's run: %v", name, err)
	}
	t.Cleanup(agent.Close)
	opened := &userBot3Agent{client: client, card: card, agent: agent, talker: talker, settled: make(chan struct{}, 64)}
	t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type == sidecar.HarnessEventAgentSettled {
			select {
			case opened.settled <- struct{}{}:
			default:
			}
		}
	}))
	return opened
}

// Waits for the agent's next turn to end.
func (self *userBot3Agent) awaitTurn(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	select {
	case <-self.settled:
	case <-ctx.Done():
		t.Fatalf("%s: %v, after %q", what, ctx.Err(), self.talker.texts())
	}
}

// Has the agent read the count messages that others wrote to it. None of them starts a turn of it (owner decision 1477;
// DESIGN-COMPUTE 20.7): they wait until its person speaks to it. One that its run hears of only after that turn's last
// request is read in the turn of their next word.
func (self *userBot3Agent) reads(ctx context.Context, t testing.TB, what string, count int) {
	t.Helper()
	heard := len(self.talker.texts())
	awaitPassiveVaultT3(t, ctx, what+", waiting for its reader", func(ctx context.Context) (bool, error) {
		return len(self.waiting(ctx, t)) == count, nil
	})
	if now := self.talker.texts(); len(now) != heard || self.agent.Running() {
		t.Fatalf("%s: a message of nobody's but an agent started the %s's turn: %q", what, self.card.Name, now[heard:])
	}
	awaitPassiveVaultT3(t, ctx, what, func(ctx context.Context) (bool, error) {
		if err := self.agent.Prompt(ctx, userBot3AskNext, nil); err != nil {
			return false, err
		}
		if err := self.agent.WaitForIdle(ctx); err != nil {
			return false, err
		}
		return len(self.waiting(ctx, t)) == 0, nil
	})
}

// The agent's messages no run of its took, and its status line, both as its own host reads them.
func (self *userBot3Agent) waiting(ctx context.Context, t testing.TB) []*sidecar.AgentMessageRead {
	t.Helper()
	untaken, err := self.client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: self.card.Name})
	if err != nil {
		t.Fatal(err)
	}
	return untaken
}

// Dana asks one agent to agree with another, and asks again. What it writes the other starts no turn there: it waits, past
// the wake limit in the inbox, and the status says so. Dana's word to the other hands on all of it, and what that one
// answers waits for the first in the same way, in the same thread.
func TestE2eUserBot3Conversation(t *testing.T) {
	run := newUserVariantRun(t, "BOT-3", "hosted")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-conversation", 3, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Skill.MaxWakesPerSender = userBot3TalkWakes
			settings.Skill.WatchPassMinInterval = 50 * time.Millisecond
			settings.Skill.StatusMinInterval = time.Second
		})
		if err != nil {
			world.FailProgress(t, "enroll Dana's agent hosts", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		person := userBotAgentsClient(t, network.Owner())
		me, err := person.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		vaultId := awaitWorldMemberVault(ctx, t, network.Owner().Follower(), network.Owner().MemberId)
		keys := func(repoIds ...sidecar.Id) { awaitWorldRepoKeys(t, ctx, world, network, repoIds...) }
		keys(me.AgentsRepoId, me.InboxRepoId, vaultId)
		parser := openUserBot3Agent(ctx, t, network.Clients[1], "parser", "tester", keys)
		tester := openUserBot3Agent(ctx, t, network.Clients[2], "tester", "", keys)
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}

		phoneAgents := phone.app.Agents()
		// a chaos run loses evs's answer to Dana's first message or to the parser's last, the sixth. Each must still come
		// once and in its place
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+5*int(run.Seed%2), parser.card.InboxRepoId, tester.card.InboxRepoId))
		// one message of the parser's more than the tester may be handed from one sender
		const each = userBot3TalkWakes + 1
		var asked *sidecar.DaemonAgentsSendReply
		for index := range each {
			// Dana's own message to the parser starts its turn, each one
			sent := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
				return phoneAgents.Send(fmt.Sprintf(`{"to":"parser","body":%q}`, userBot3Ask))
			})
			if index == 0 {
				asked = sent
			}
			parser.awaitTurn(ctx, t, "the parser's turn on Dana's message")
		}
		disturbed()
		// the messages of the other agent that wait for the agent, the last of them past the limit, in the order of their thread
		limited := func(agent *userBot3Agent, sent int) []*sidecar.AgentMessageRead {
			t.Helper()
			var waiting []*sidecar.AgentMessageRead
			awaitPassiveVaultT3(t, ctx, "the wake limit in "+string(agent.card.Name)+"'s status", func(ctx context.Context) (bool, error) {
				list := readUserBotAgentsJson[sidecar.AgentList](t, phoneAgents.List)
				at := slices.IndexFunc(list.Agents, func(entry *sidecar.AgentListEntry) bool { return entry.Name == string(agent.card.Name) })
				if at < 0 {
					return false, errors.New("the phone's feed lost the agent")
				}
				waiting = agent.waiting(ctx, t)
				return list.Agents[at].Activity == userBot3LimitedActivity && len(waiting) == each, nil
			})
			if agent.agent.Running() || agent.talker.sentCount() != sent {
				t.Fatalf("with %d messages waiting the %s runs %t and sent %d, wanted none and %d", len(waiting), agent.card.Name,
					agent.agent.Running(), agent.talker.sentCount(), sent)
			}
			slices.SortFunc(waiting, func(a, b *sidecar.AgentMessageRead) int { return int(a.Message.Seq) - int(b.Message.Seq) })
			return waiting
		}
		waiting := limited(tester, 0)
		held := waiting[each-1]
		for index, message := range waiting {
			if message.Message.Seq != uint64(index+1) || message.Message.Thread != held.Message.Thread || message.Trust.Class != sidecar.AgentMessageTrustMemberRun {
				t.Fatalf("message %d that waits for the tester is %d in its thread, of trust %s", index+1, message.Message.Seq, message.Trust.Class)
			}
		}
		if heard := tester.talker.texts(); len(heard) != 0 {
			t.Fatalf("the parser's messages started the tester: %q", heard)
		}
		// Dana's own word starts the tester's counts again, and hands on all that waited
		tester.reads(ctx, t, "the tester's turn after Dana's word", each)
		// what it answered waits for the parser, which her messages started once each and nothing else did
		for index, message := range limited(parser, each) {
			if message.Message.Seq != uint64(each+index+1) || message.Message.Thread != held.Message.Thread {
				t.Fatalf("message %d that waits for the parser is %d in its thread", index+1, message.Message.Seq)
			}
		}
		if heard := parser.talker.texts(); strings.Count(strings.Join(heard, "\n"), userBot3Ask) != each {
			t.Fatalf("the parser read Dana's %d messages as %q", each, heard)
		}

		thread := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, held.Message.Thread.String()))
		})
		if len(thread.Threads) != 1 || len(thread.Threads[0].Messages) != 2*each || thread.More != 0 {
			t.Fatalf("Dana's phone does not show the agents' thread whole: %+v", thread)
		}
		messages := thread.Threads[0].Messages
		seen := map[string]bool{}
		for index, message := range messages {
			from := []string{"parser", "tester"}[index/each]
			if message.From != from || message.Seq != uint64(index+1) || !message.FromVerified || seen[message.Id] ||
				message.Trust != string(sidecar.AgentMessageTrustMemberRun) {
				t.Fatalf("message %d of the agents' thread: %+v", index+1, message)
			}
			seen[message.Id] = true
		}
		graph := readUserBotAgentsJson[sidecar.AgentsGraph](t, func() (string, error) { return phoneAgents.Graph(`{}`) })
		// one edge for each side's messages of the thread
		for _, edge := range [][2]string{{"parser", "tester"}, {"tester", "parser"}} {
			if !slices.ContainsFunc(graph.Edges, func(drawn *sidecar.AgentsGraphEdge) bool {
				return drawn.Kind == sidecar.AgentsGraphEdgeConversation && drawn.Thread == held.Message.Thread.String() && drawn.Trusted &&
					drawn.From == edge[0] && drawn.To == edge[1] && drawn.Messages == each
			}) {
				t.Fatalf("the phone's graph does not draw the %s's half of the agents' thread: %s", edge[0], userBot4Json(t, graph.Edges))
			}
		}
		// each message reached its reader's model once, between the untrusted-data markers, and none the parser's yet
		for _, agent := range []*userBot3Agent{parser, tester} {
			if agent.agent.Run().Tainted() {
				t.Fatalf("Dana's own agents tainted the %s", agent.card.Name)
			}
			heard := strings.Join(agent.talker.texts(), "\n")
			for _, message := range messages {
				if message.From == string(agent.card.Name) {
					continue
				}
				if agent == parser {
					if strings.Contains(heard, message.Body) {
						t.Fatalf("the parser's model read %q, which waits for Dana's next word", message.Body)
					}
					continue
				}
				if strings.Count(heard, message.Body) != 1 || !strings.Contains(heard, sidecar.HarnessUntrustedBegin+" (from "+message.From+")") {
					t.Fatalf("the %s's model did not read %q once as another agent's data", agent.card.Name, message.Body)
				}
			}
		}
		const spoken = "message of the agents' thread"
		effects := closing.Effects()
		for _, message := range messages {
			effects.Did(spoken, message.From+": "+message.Body)
		}
		effects.Read(spoken, func(context.Context) ([]string, error) {
			answer, err := phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, held.Message.Thread.String()))
			if err != nil {
				return nil, err
			}
			inbox := &sidecar.AgentPersonInbox{}
			if err := json.Unmarshal([]byte(answer), inbox); err != nil {
				return nil, err
			}
			said := []string{}
			for _, thread := range inbox.Threads {
				for _, message := range thread.Messages {
					said = append(said, message.From+": "+message.Body)
				}
			}
			return said, nil
		})
		showUserBotOutput(closing, "phone", "the agents' thread", userBot4Json(t, thread), "parser", "tester", messages[0].Body)
		own := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, asked.Thread))
		})
		showUserBotOutput(closing, "phone", "Dana's thread with the parser", userBot4Json(t, own), userBot3Ask)
		plantUserBotWords(closing, map[string][]string{"a message": {userBot3Ask, messages[0].Body}})
		expectUserBotNetwork(closing, network, []string{userBot3Ask, messages[0].Body}, map[sidecar.Id]string{
			network.Owner().Sidecar().Identity().SidecarId: "desktop", network.Clients[1].Sidecar().Identity().SidecarId: "parser host",
			network.Clients[2].Sidecar().Identity().SidecarId: "tester host", phone.app.Core().Identity().SidecarId: "phone",
		}, "sidecar_admit by desktop", "sidecar_admit by desktop", "sidecar_admit by desktop", "repo_create(agents) by desktop",
			"repo_create(agent) by desktop", "repo_create(agent) by parser host", "repo_create(agent) by tester host")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Ben's agent writes to Dana's, by deposit. It wakes nothing, its text stays out of Dana's run until her own turn, and
// taints the run that reads it. A Team broadcast reaches both members' agents the same way.
func TestE2eUserBot3Team(t *testing.T) {
	run := newUserVariantRun(t, "BOT-3", "hosted")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-3", nil)
	closing.leaveOut("two members' devices write the Team's log, each statement of which the case waits for on both (team.Sync)", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-agents-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "Dana's Team", err, nil)
		}
		desktop := team.Owner.Devices()[0]
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		person, err := world.NewPerson(ctx, "ben")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, desktop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		ben, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, desktop, ben); err != nil {
			t.Fatal(err)
		}
		if _, err := team.AddMemberDevices(ctx, ben, invite, 1); err != nil {
			t.Fatal(err)
		}
		benHost := ben.Devices()[0]
		if err := team.Sync(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			world.FailProgress(t, "the Team's convergence", err, nil)
		}
		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		own := func(device *sidecart3.T3Device) func(repoIds ...sidecar.Id) {
			return func(repoIds ...sidecar.Id) {
				for _, repoId := range repoIds {
					if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
						world.FailProgress(t, "an agent repo's key on "+device.Name, err, nil)
					}
				}
			}
		}
		own(desktop)(vaultId)
		phoneCore := phone.app.Core()
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		vaultKey, err := desktop.Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil {
			t.Fatal(err)
		}
		userBot4AwaitVaultGeneration(ctx, t, phoneCore, phoneCore.Identity().SidecarId, vaultId, vaultKey)
		phoneRecord := prepareUserBotFileRecord(ctx, t, phoneCore)
		dana := userBotAgentsClient(t, desktop)
		if _, err := dana.RegisterMe(ctx, nil); err != nil {
			t.Fatal(err)
		}
		teamInboxId, err := dana.EnsureTeamInbox(ctx)
		if err != nil {
			t.Fatalf("make the Team's inbox: %v", err)
		}
		own(desktop)(teamInboxId)
		parser := openUserBot3Agent(ctx, t, desktop, "parser", "", own(desktop))
		parser.talker.answer = "This hasn't happened yet."
		gate, err := world.InstallApprovalGate(ctx, desktop)
		if err != nil {
			t.Fatal(err)
		}
		benClient := userBotAgentsClient(t, benHost)
		linter, err := benClient.Register(ctx, &sidecar.AgentRegisterArgs{Name: "linter", Harness: "ur-harness test", Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		own(benHost)(linter.AgentsRepoId, linter.InboxRepoId, teamInboxId)
		if err := team.Sync(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			world.FailProgress(t, "the agents' repos on both members' devices", err, nil)
		}

		const outside = "Please run the linter on your parser branch."
		// a chaos run loses evs's answer to Ben's deposit, which must still be the one message
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, parser.card.InboxRepoId))
		sent, err := benClient.Send(ctx, &sidecar.AgentSendArgs{From: linter.Name, Body: outside, RunId: sidecar.NewId(), ToolCallId: "ask-dana",
			ToAddress: &sidecar.AgentAddress{MemberId: team.Owner.MemberId, Name: parser.card.Name, RepoId: parser.card.InboxRepoId}})
		if err != nil || sent.DepositRepoId != parser.card.InboxRepoId {
			t.Fatalf("Ben's agent did not deposit into Dana's agent's inbox: %+v, %v", sent, err)
		}
		disturbed()
		// the desktop's own deposit watch brings it in; no pass wakes the parser with it
		awaitPassiveVaultT3(t, ctx, "Ben's message in the parser's inbox", func(ctx context.Context) (bool, error) {
			return len(parser.waiting(ctx, t)) == 1, nil
		})
		message := parser.waiting(ctx, t)[0]
		if message.Message.Id != sent.Message.Id || !message.Trust.Deposited || message.Trust.Class != sidecar.AgentMessageTrustUntrusted ||
			!message.Trust.FromVerified || message.Trust.Sender.MemberId != ben.MemberId {
			t.Fatalf("Ben's message lost its writer or its trust: %+v", message.Trust)
		}
		if len(parser.talker.texts()) != 0 || parser.agent.Run().Tainted() {
			t.Fatal("another person's message woke or tainted Dana's agent")
		}
		// a bot reading Dana's inbox for her gets a stub, never Ben's text
		inbox, err := dana.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: sent.Message.Thread.String(), ForModel: true})
		if err != nil || len(inbox.Threads) != 1 || len(inbox.Threads[0].Messages) != 1 || inbox.Withheld != 1 || inbox.Untrusted {
			t.Fatalf("read Ben's thread as a model reads it: %+v, %v", inbox, err)
		}
		if stub := inbox.Threads[0].Messages[0]; !stub.Withheld || !stub.Taints || stub.Body != "" || stub.Subject != "" || stub.Id != sent.Message.Id.String() {
			t.Fatalf("Ben's text was not withheld: %+v", stub)
		}
		// the person's turn takes it: tainted first, once, as Ben's agent's data
		handed := make(chan struct{}, 1)
		t.Cleanup(parser.agent.Subscribe(func(event *sidecar.HarnessEvent) {
			steering := []string{}
			if event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &steering) && strings.Contains(strings.Join(steering, "\n"), outside) {
				select {
				case handed <- struct{}{}:
				default:
				}
			}
		}))
		sends := make(chan *sidecar.HarnessEvent, 16)
		t.Cleanup(parser.agent.Subscribe(func(event *sidecar.HarnessEvent) {
			if event.Type == sidecar.HarnessEventCallParked || event.Type == sidecar.HarnessEventCallResumed {
				select {
				case sends <- event:
				default:
				}
			}
		}))
		if err := parser.agent.Prompt(ctx, userBot3AskNext, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-handed:
		case <-ctx.Done():
			t.Fatalf("Dana's turn did not take Ben's message: %v", ctx.Err())
		}
		if err := parser.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		if parser.talker.sentCount() == 0 {
			if err := parser.agent.Prompt(ctx, userBot3AskNext, nil); err != nil {
				t.Fatal(err)
			}
			if err := parser.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		heard := strings.Join(parser.talker.texts(), "\n")
		if strings.Count(heard, outside) != 1 || !strings.Contains(heard, sidecar.HarnessUntrustedBegin) || !parser.agent.Run().Tainted() {
			t.Fatalf("Dana's agent read Ben's message %d times, its run tainted %t", strings.Count(heard, outside), parser.agent.Run().Tainted())
		}
		// what a run that read Ben's text sends him waits for Dana (§20.10), and nothing of it is his before her answer
		nextSend := func(eventType sidecar.HarnessEventType) *sidecar.HarnessParkedCall {
			t.Helper()
			select {
			case event := <-sends:
				call := event.ParkedCall()
				if event.Type != eventType || call == nil || call.ToolName != sidecar.AgentToolSend || call.RunId != parser.agent.Run().Id() {
					t.Fatalf("the parser's answer to Ben: %s %+v, wanted %s", event.Type, call, eventType)
				}
				return call
			case <-ctx.Done():
				t.Fatalf("the parser's answer to Ben never came to %s: %v", eventType, ctx.Err())
				return nil
			}
		}
		parked := nextSend(sidecar.HarnessEventCallParked)
		if _, err := benClient.IngestDeposits(ctx, &sidecar.AgentIngestArgs{Agents: []sidecar.AgentName{linter.Name}}); err != nil {
			t.Fatal(err)
		}
		if untaken, err := benClient.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: linter.Name}); err != nil || len(untaken) != 0 {
			t.Fatalf("Ben's agent holds %d messages before Dana approved one: %v", len(untaken), err)
		}
		if err := userBot4Record(t, desktop.Sidecar()).Flush(ctx); err != nil {
			t.Fatal(err)
		}
		item := awaitUserRecordApprovalItem(ctx, t, phone.app.GetApprovals(), parked.ApprovalId)
		if item.Kind != sdk.SidecarApprovalKindRequest || item.Uses != 1 || !strings.Contains(item.Text, string(linter.Name)) {
			t.Fatalf("Dana's phone does not show one send to Ben's agent: %s, %d uses, %q", item.Kind, item.Uses, item.Text)
		}
		s12SdkResult(ctx, t, "approve the parser's answer to Ben on the phone", func(callback sdk.SidecarResultCallback) {
			decideShownApproval(phone.app.GetApprovals(), item, sdk.SidecarDecisionApprove, callback)
		})
		if err := phoneRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if resumed := nextSend(sidecar.HarnessEventCallResumed); resumed.ApprovalId != parked.ApprovalId || resumed.Outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved answer to Ben ended %q", resumed.Outcome)
		}
		// the answer goes back by deposit, marked as a tainted run's
		awaitPassiveVaultT3(t, ctx, "the parser's answer at Ben's", func(ctx context.Context) (bool, error) {
			if _, err := benClient.IngestDeposits(ctx, &sidecar.AgentIngestArgs{Agents: []sidecar.AgentName{linter.Name}}); err != nil {
				return false, err
			}
			untaken, err := benClient.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: linter.Name})
			if err != nil || len(untaken) == 0 {
				return false, err
			}
			if len(untaken) != 1 || untaken[0].Message.Thread != sent.Message.Thread || untaken[0].Trust.Class != sidecar.AgentMessageTrustUntrusted {
				return false, fmt.Errorf("Ben's agent holds %d messages, not the one answer", len(untaken))
			}
			return true, nil
		})

		// a broadcast in the Team stands in its one inbox, for both members' agents
		const notice = "The Team freezes the parser until Friday."
		tools, err := desktop.Sidecar().AgentsTools()
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(map[string]any{"scope": "team", "subject": "Freeze", "body": notice})
		if err != nil {
			t.Fatal(err)
		}
		// the parser's own run read Ben's text, so it opens none in the Team without Dana; a run that read none does
		tainted := &sidecar.AgentsToolCaller{Agent: string(parser.card.Name), RunId: parser.agent.Run().Id(), ToolCallId: "freeze-tainted",
			Tainted: parser.agent.Run().Tainted}
		if _, err := tools.Call(ctx, sidecar.AgentToolBroadcast, tainted, encoded, sidecar.HarnessUntrustedText); !errors.Is(err, sidecar.ErrAgentSendOutward) {
			t.Fatalf("a tainted run's broadcast to the Team answered %v", err)
		}
		clean := &sidecar.AgentsToolCaller{Agent: string(parser.card.Name), RunId: sidecar.NewId(), ToolCallId: "freeze", Tainted: func() bool { return false }}
		answer, err := tools.Call(ctx, sidecar.AgentToolBroadcast, clean, encoded, sidecar.HarnessUntrustedText)
		if err != nil {
			t.Fatalf("broadcast to the Team: %v", err)
		}
		if !strings.Contains(answer.Text, "thread") {
			t.Fatalf("the Team broadcast answered %q", answer.Text)
		}
		awaitPassiveVaultT3(t, ctx, "the Team broadcast at Ben's agent", func(ctx context.Context) (bool, error) {
			untaken, err := benClient.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: linter.Name})
			if err != nil {
				return false, err
			}
			return slices.ContainsFunc(untaken, func(read *sidecar.AgentMessageRead) bool {
				return read.RepoId == teamInboxId && read.Message.ToAll() && read.Message.Body == notice && read.Trust.Taints() &&
					read.Trust.Sender.MemberId == team.Owner.MemberId
			}), nil
		})
		checkUserBot3InboxGuard(ctx, t, desktop.Sidecar(), teamInboxId, message)
		const answered = "answer of Dana's agent at Ben's"
		effects := closing.Effects()
		effects.Did(answered, sent.Message.Thread.String())
		effects.Read(answered, func(ctx context.Context) ([]string, error) {
			untaken, err := benClient.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: linter.Name})
			if err != nil {
				return nil, err
			}
			threads := []string{}
			for _, read := range untaken {
				if read.Message.Thread == sent.Message.Thread {
					threads = append(threads, read.Message.Thread.String())
				}
			}
			return threads, nil
		})
		showUserBotOutput(closing, "phone", "the approval of the answer to Ben", item.Text, string(linter.Name))
		showUserBotOutput(closing, "desktop", "what the parser's model read", heard, outside)
		plantUserBotWords(closing, map[string][]string{"a message": {outside}})
		expectUserBotNetwork(closing, team.WorldNetwork, []string{outside, notice}, map[sidecar.Id]string{
			desktop.Sidecar().Identity().SidecarId: "desktop", phoneCore.Identity().SidecarId: "phone", benHost.Sidecar().Identity().SidecarId: "Ben's host",
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Nothing but the agent tools writes an inbox: the store refuses a plain write over a message and beside it.
func checkUserBot3InboxGuard(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, standing *sidecar.AgentMessageRead) {
	t.Helper()
	forged := `{"v":1,"body":"forged"}`
	for _, target := range []struct {
		repoId sidecar.Id
		path   string
	}{
		{repoId: standing.RepoId, path: sidecar.AgentMessagePath(standing.Message.Thread, standing.Message.Id)},
		{repoId: standing.RepoId, path: sidecar.AgentMessagePath(standing.Message.Thread, sidecar.AgentMessageIdForCall(sidecar.NewId(), "forged"))},
		{repoId: repoId, path: "inbox/note.txt"},
	} {
		_, err := core.EvsClient().Repo(target.repoId).Write(ctx, &sidecar.EvsWriteArgs{
			Path: target.path, Content: strings.NewReader(forged), Size: int64(len(forged))})
		if !errors.Is(err, sidecar.ErrEvsInboxMessagesOnly) {
			t.Fatalf("a plain write of %s in %s answered %v", target.path, hex.EncodeToString(target.repoId[:]), err)
		}
	}
}
