//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-3 on Community, over Dana's own NAS: the parser runs in her desk app's Harness, an external harness works through
// stock ur on her laptop, and she asks, answers and broadcasts from her phone and the laptop's terminal.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An external harness's session with the laptop's stock `ur mcp`, until close or the test's end.
func openUserBot3LaptopMcp(ctx context.Context, t testing.TB, native *s5NativeUr) (*mcpclient.ClientSession, func()) {
	t.Helper()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "bot3-harness", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: native.command(ctx, "mcp")}, nil)
	if err != nil {
		t.Fatalf("open the laptop's ur mcp: %v", err)
	}
	return session, func() { session.Close() }
}

// Waits until the laptop's own `ur agents ls` lists name. The key of Dana's agents repo reaches each of her devices by
// itself, and an agent there registers with it.
func awaitUserBot3LaptopAgents(ctx context.Context, t testing.TB, laptop *userVariantNative, name string) {
	t.Helper()
	refused := ""
	if err := s5Wait(ctx, func() error {
		output, err := laptop.run(ctx, "agents", "ls", "--json")
		if err != nil {
			if refused == "" {
				refused = err.Error()
				t.Logf("the laptop's agents at first: %s", refused)
			}
			return err
		}
		list := readUserBotAgentsJson[sidecar.AgentList](t, func() (string, error) { return output, nil })
		if !slices.ContainsFunc(list.Agents, func(agent *sidecar.AgentListEntry) bool { return agent.Name == name }) {
			return fmt.Errorf("the laptop does not list %s yet", name)
		}
		return nil
	}); err != nil {
		t.Fatalf("ur agents ls on the laptop: %v", err)
	}
}

// Registers the laptop's external harness as an agent. False where the laptop's daemon refuses it: DESIGN-COMPUTE §20.5
// has an agent's sidecar make the agent's repo as it registers, and a daemon files that RepoCreate for a person's
// confirmed command alone (DESIGN §16.6's list for MCP does not have it).
func registerUserBot3Laptop(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, name string, result *sidecar.AgentRegisterToolResult) bool {
	t.Helper()
	args := map[string]any{"name": name}
	if _, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.AgentToolRegister, Arguments: args}); err != nil &&
		strings.Contains(err.Error(), "your member's agents cannot be reached from this network now") {
		return false
	}
	// an agent of the name answers as it stands
	readUserRecordMcp(ctx, t, session, sidecar.AgentToolRegister, args, result)
	return true
}

// BOT-3 against a store of Dana's own.
type userBot3VariantJourney struct {
	world *userVariantWorld
	run   *userVariantRun
}

// With chaos the NAS goes away at the seed's checkpoint. The thread reads the same once it is back, on the phone.
func (self *userBot3VariantJourney) checkpoint(ctx context.Context, t testing.TB, at uint64, thread string) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%userBot3CheckpointCount != at {
		return
	}
	agents := self.world.Phone.app.Agents()
	args := fmt.Sprintf(`{"thread":%q}`, thread)
	before := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) { return agents.Inbox(args) })
	self.world.Nas.Stop()
	if answer, err := agents.Send(`{"to":"builder","body":"Sent while the NAS is off."}`); err == nil {
		t.Fatalf("a message landed with no store to hold it: %s", answer)
	}
	self.world.Nas.Start(ctx, t)
	var after *sidecar.AgentPersonInbox
	if err := s5Wait(ctx, func() error {
		answer, err := agents.Inbox(args)
		if err != nil {
			return err
		}
		after = readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) { return answer, nil })
		if len(after.Threads) != 1 {
			return errors.New("the thread is not back")
		}
		return nil
	}); err != nil {
		t.Fatalf("read the thread after the NAS came back: %v", err)
	}
	if len(before.Threads) != 1 || len(before.Threads[0].Messages) != len(after.Threads[0].Messages) {
		t.Fatalf("the thread held %+v and holds %+v", before.Threads, after.Threads)
	}
	for index, message := range after.Threads[0].Messages {
		if held := before.Threads[0].Messages[index]; message.Id != held.Id || message.Body != held.Body || message.Seq != held.Seq {
			t.Fatalf("message %d changed while the NAS was off", index+1)
		}
	}
	self.run.AddFaults(1)
}

// BOT-3 on store: the parser runs in Dana's desktop app, the other agent is an external harness over the stock ur of her
// laptop, and the threads and cards are kept on her NAS.
func runUserBot3Variant(t *testing.T, run *userVariantRun) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		request, notice := "Is the parser retry "+privacy.Capture.CanaryText("request")+" deterministic?", "Pause the parser for "+privacy.Capture.CanaryText("notice")+"."
		sidecar.UseInferReleaseManifestForTest(t, newUserBotFileModel(t, nil).Manifest())
		world := newUserVariantWorld(t, DefaultUserVariantSettings(run.Variant))
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		journey := &userBot3VariantJourney{world: world, run: run}
		desk := world.AddPhone(ctx, t).app.Core()
		phone := world.Phone.app.Core()
		phoneAgents := world.Phone.app.Agents()
		keys := func(repoIds ...sidecar.Id) {
			t.Helper()
			for _, core := range []*sidecar.Sidecar{desk, phone} {
				for _, repoId := range repoIds {
					if err := s5Wait(ctx, func() error {
						_, err := core.EvsClient().Repo(repoId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
						return err
					}); err != nil {
						t.Fatalf("wait for the key of repo %s: %v", repoId, err)
					}
				}
			}
		}
		memberId := world.Network.MemberId()
		vault, err := desk.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
		})
		if err != nil {
			t.Fatalf("make Dana's vault: %v", err)
		}
		client, err := desk.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		me, err := client.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("make Dana's agents repo: %v", err)
		}
		keys(vault.RepoId(), me.AgentsRepoId, me.InboxRepoId)
		parser := openUserBot3AgentIn(ctx, t, desk, client, "builder", "", keys)
		if err := client.WriteStatus(ctx, &sidecar.AgentStatusWrite{Name: parser.card.Name, Status: &sidecar.AgentStatus{
			State: sidecar.AgentStateWorking, Task: "Update the parser", Activity: "Checking its retry path", Updated: time.Now(),
		}}); err != nil {
			t.Fatal(err)
		}
		const summary = "The parser retry test has a reproducible failure."
		if err := client.WriteSummary(ctx, &sidecar.AgentSummaryWrite{Name: parser.card.Name, Summary: &sidecar.AgentSummary{
			Source: sidecar.AgentSummarySourceAgent, Text: "## In progress\n- " + summary,
		}}); err != nil {
			t.Fatal(err)
		}

		// the external harness asks for the name the parser has
		laptop := world.Laptop
		awaitUserBot3LaptopAgents(ctx, t, laptop, string(parser.card.Name))
		session, closeSession := openUserBot3LaptopMcp(ctx, t, laptop.s5NativeUr)
		var reviewer sidecar.AgentRegisterToolResult
		registered := registerUserBot3Laptop(ctx, t, session, "builder", &reviewer)
		if registered {
			reviewerRepoId, err := sidecar.ParseId(reviewer.AgentRepo)
			if err != nil || reviewer.Name != "builder-2" || reviewerRepoId == parser.card.InboxRepoId || reviewer.AgentsRepo != hex.EncodeToString(me.AgentsRepoId[:]) {
				t.Fatalf("the second agent of one name: %+v, %v", reviewer, err)
			}
			keys(reviewerRepoId)
			readUserRecordMcp(ctx, t, session, sidecar.AgentToolSummary, map[string]any{"text": "## In progress\n- Review the retry warning."}, new(map[string]any))
		} else {
			// it took the next name and stopped at its repo: its card stands without one
			reviewer.Name = "builder-2"
			cards, err := phone.AgentsClient()
			if err != nil {
				t.Fatal(err)
			}
			if err := s5Wait(ctx, func() error {
				view, err := cards.Card(ctx, sidecar.AgentName(reviewer.Name))
				if err != nil {
					return err
				}
				if view.Card.SidecarId != laptop.Binding.SidecarId || view.Card.AgentRepo != (sidecar.Id{}) {
					return fmt.Errorf("the refused agent's card: %+v", view.Card)
				}
				return nil
			}); err != nil {
				t.Fatalf("the laptop's registration was refused before it reached the agent's repo: %v", err)
			}
		}

		// Dana's feed on the phone and in the terminal
		feed := func(what string, read func() (string, error)) {
			t.Helper()
			if err := s5Wait(ctx, func() error {
				answer, err := read()
				if err != nil {
					return err
				}
				if !strings.Contains(answer, reviewer.Name) || !strings.Contains(answer, summary) {
					return errors.New("the feed does not hold both agents yet")
				}
				checkUserBotAgentsList(t, readUserBotAgentsJson[sidecar.AgentList](t, func() (string, error) { return answer, nil }),
					string(parser.card.Name), reviewer.Name, summary)
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		closing.Screens().Reads("phone", "the agents' feed", func(context.Context) (string, error) { return phoneAgents.List() })
		closing.Screens().Says("phone", "the agents' feed", string(parser.card.Name), reviewer.Name, summary)
		feed("the phone's feed", phoneAgents.List)
		feed("ur agents ls", func() (string, error) { return laptop.run(ctx, "agents", "ls", "--json") })

		// her word wakes the parser, whose answer lands in the thread; her next one goes from the terminal
		opened := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
			return phoneAgents.Send(fmt.Sprintf(`{"to":"builder","subject":"Parser retry","body":%q}`, request))
		})
		if !opened.Person || opened.AgentSendToolResult == nil || opened.To != "builder" || opened.Seq != 1 || opened.Repo != hex.EncodeToString(parser.card.InboxRepoId[:]) {
			t.Fatalf("the phone did not open the parser's thread: %+v", opened)
		}
		parser.awaitTurn(ctx, t, "the parser's answer to Dana")
		journey.checkpoint(ctx, t, userBot3PhoneRequest, opened.Thread)
		if err := s5Wait(ctx, func() error {
			output, err := laptop.run(ctx, "agents", "inbox", "--thread="+opened.Thread, "--json")
			if err != nil {
				return err
			}
			inbox := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) { return output, nil })
			if len(inbox.Threads) != 1 || len(inbox.Threads[0].Messages) != 2 {
				return errors.New("the laptop does not hold the parser's answer yet")
			}
			return nil
		}); err != nil {
			t.Fatalf("ur agents inbox: %v", err)
		}
		const next = "Put the retry test in the report."
		terminal := laptop.Terminal(ctx, t, "agents", "reply", opened.Thread, next, "--to=builder")
		terminal.Await("Send this message in thread")
		terminal.Answer("y")
		terminal.Finish()
		parser.awaitTurn(ctx, t, "the parser's answer to Dana's second word")
		thread := &sidecar.AgentPersonInbox{}
		if err := s5Wait(ctx, func() error {
			thread = readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
				return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, opened.Thread))
			})
			if len(thread.Threads) != 1 || len(thread.Threads[0].Messages) != 4 {
				return fmt.Errorf("the phone's thread: %+v", thread.Threads)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		messages := thread.Threads[0].Messages
		for index, message := range messages {
			fromPerson := index%2 == 0
			want := sidecar.AgentMessageTrustMemberRun
			if fromPerson {
				want = sidecar.AgentMessageTrustPerson
			}
			if message.Seq != uint64(index+1) || !message.FromVerified || message.Trust != string(want) || !fromPerson && message.From != "builder" {
				t.Fatalf("message %d of Dana's thread: %+v", index+1, message)
			}
		}
		if messages[0].Id != opened.Id || messages[0].Body != request || messages[2].Body != next || messages[2].To != "builder" {
			t.Fatal("the phone's thread lost what Dana wrote on either device")
		}
		heard := strings.Join(parser.talker.texts(), "\n")
		if strings.Count(heard, request) != 1 || strings.Count(heard, next) != 1 || parser.talker.sentCount() != 2 {
			t.Fatalf("the parser's model did not read each of Dana's words once: %q", parser.talker.texts())
		}
		if registered {
			var unread sidecar.AgentInboxResult
			readUserRecordMcp(ctx, t, session, sidecar.AgentToolInbox, map[string]any{}, &unread)
			if len(unread.Messages) != 0 {
				t.Fatalf("the parser's messages reached the other agent: %+v", unread.Messages)
			}
		}
		journey.checkpoint(ctx, t, userBot3ParserReply, opened.Thread)

		userBot4PublishHistory(ctx, t, desk, userBot4Record(t, desk))
		checkUserBot3VariantReview(ctx, t, session, laptop, phone, vault.RepoId(), parser)

		// the laptop is off as Dana tells them all, and hears it once when it is back
		closeSession()
		laptop.Stop()
		broadcast := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
			return phoneAgents.Broadcast(fmt.Sprintf(`{"subject":"Review pause","body":%q}`, notice))
		})
		if !broadcast.Person || broadcast.AgentSendToolResult == nil || broadcast.To != "*" || broadcast.Repo != hex.EncodeToString(me.AgentsRepoId[:]) {
			t.Fatalf("Dana's broadcast: %+v", broadcast)
		}
		parser.awaitTurn(ctx, t, "the parser's turn on the broadcast")
		journey.checkpoint(ctx, t, userBot3OfflineBroadcast, broadcast.Thread)
		laptop.Start(ctx, t)
		awaitUserBot3LaptopAgents(ctx, t, laptop, reviewer.Name)
		take := func() []*sidecar.AgentInboxMessage {
			t.Helper()
			session, closeSession := openUserBot3LaptopMcp(ctx, t, laptop.s5NativeUr)
			defer closeSession()
			var back sidecar.AgentRegisterToolResult
			readUserRecordMcp(ctx, t, session, sidecar.AgentToolRegister, map[string]any{"name": reviewer.Name}, &back)
			if back != reviewer {
				t.Fatalf("the laptop came back as %+v, it was %+v", back, reviewer)
			}
			var inbox sidecar.AgentInboxResult
			readUserRecordMcp(ctx, t, session, sidecar.AgentToolInbox, map[string]any{}, &inbox)
			return inbox.Messages
		}
		if registered {
			var taken []*sidecar.AgentInboxMessage
			if err := s5Wait(ctx, func() error {
				if taken = append(taken, take()...); len(taken) == 0 {
					return errors.New("the returning agent has no message yet")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if taken = append(taken, take()...); len(taken) != 1 || taken[0].Id != broadcast.Id || taken[0].Body != notice ||
				taken[0].Trust != string(sidecar.AgentMessageTrustPerson) || !taken[0].FromVerified {
				t.Fatalf("the returning agent took %+v, wanted the broadcast once", taken)
			}
		}

		graph := readUserBotAgentsJson[sidecar.AgentsGraph](t, func() (string, error) { return phoneAgents.Graph(`{"agent":"builder"}`) })
		if !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
			// her own half of the thread
			return edge.Kind == sidecar.AgentsGraphEdgeConversation && edge.Thread == opened.Thread && edge.Trusted &&
				edge.From == string(sidecar.AgentNameMe) && edge.To == "builder" && edge.Messages == len(messages)/2
		}) || !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
			return edge.Kind == sidecar.AgentsGraphEdgeConversation && edge.Thread == broadcast.Thread && edge.To == "*"
		}) {
			t.Fatalf("the phone's graph does not draw Dana's thread and her broadcast: %s", userBot4Json(t, graph.Edges))
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's messages went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)
		showUserBotOutput(closing, "phone", "Dana's thread with the parser", userBot4Json(t, thread), request, next)
		plantUserBotWords(closing, map[string][]string{"a message": {request, next, notice}, "an agent's summary": {summary}})
		statements := []string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create(vault) by desk", "repo_create(agents) by desk", "repo_create(agent) by desk", "repo_create(agent) by desk"}
		if registered {
			statements = append(statements, "repo_create(agent) by laptop")
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.ConfigFollower().Client(), community: true, statements: statements,
			deviceNames: map[sidecar.Id]string{
				world.Nas.Binding.SidecarId: "nas", laptop.Binding.SidecarId: "laptop", phone.Identity().SidecarId: "phone", desk.Identity().SidecarId: "desk",
			},
		})
		closing.finish(ctx, t)
		if !registered {
			// refused again by a daemon that has long had every key and the store: nothing it was waiting for
			session, closeSession := openUserBot3LaptopMcp(ctx, t, laptop.s5NativeUr)
			defer closeSession()
			if registerUserBot3Laptop(ctx, t, session, "builder", &reviewer) {
				t.Fatalf("the laptop's agent registered at last as %+v, so the first refusal was no missing right", reviewer)
			}
			t.Skip("requires a stock ur daemon that may file the RepoCreate of an agent's own repo when agent_register asks " +
				"(DESIGN-COMPUTE §20.5, against DESIGN §16.6's list for MCP): the external harness's inbox, summary and offline broadcast")
		}
		run.Complete()
	})
}

// Dana opens the parser's run on her phone. The laptop's agent reads the same run over MCP and notes what it found
// beside it, signed by the laptop, and the phone reads the note from the vault.
func checkUserBot3VariantReview(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, laptop *userVariantNative,
	phone *sidecar.Sidecar, vaultId sidecar.Id, parser *userBot3Agent) {
	t.Helper()
	run := parser.agent.Run()
	record := prepareUserBotFileRecord(ctx, t, phone)
	view, _ := userBot4Rebuild(ctx, t, record, vaultId, run.Id(), parser.card.Card.SidecarId, computetest.ScriptedModelDefaultName, 1)
	if len(view.Calls) == 0 {
		t.Fatal("the phone does not open the parser's run")
	}
	target := sidecar.EvsKeyId(view.Calls[0].EntryId)
	if err := s5Wait(ctx, func() error {
		output, err := laptop.run(ctx, "harness", "runs")
		if err != nil {
			return err
		}
		if userBot4CliRunLine(t, output, run.Id()) == "" {
			return errors.New("the laptop's list does not hold the parser's run")
		}
		return nil
	}); err != nil {
		t.Fatalf("ur harness runs on the laptop: %v", err)
	}
	var found struct {
		Rows []struct {
			EntryId string `json:"entry_id"`
			RunId   string `json:"run_id"`
			Kind    string
			Stub    bool
		}
	}
	if err := s5Wait(ctx, func() error {
		readUserRecordMcp(ctx, t, session, sidecar.HarnessToolRecordQuery, map[string]any{"log": "vault", "entry": target}, &found)
		if len(found.Rows) == 0 {
			return errors.New("the laptop does not hold the parser's run yet")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(found.Rows) != 1 || found.Rows[0].EntryId != target || found.Rows[0].RunId != sidecar.EvsKeyId(run.Id()) || found.Rows[0].Stub {
		t.Fatalf("the laptop's agent did not read the parser's call: %+v", found.Rows)
	}
	const review = "The retry test repeats, keep it."
	var noted userRecordRecallReply
	readUserRecordMcp(ctx, t, session, sidecar.HarnessToolRecordAppend, map[string]any{"kind": "note", "text": review, "targets": []string{"entry:" + target}}, &noted)
	noteId, err := sidecar.ParseId(noted.EntryId)
	if err != nil || noted.Log != sidecar.EvsKeyId(vaultId) {
		t.Fatalf("the laptop's note is not in Dana's vault: %+v, %v", noted, err)
	}
	reader := record.Reader()
	var entry *sidecar.RecordReadEntry
	if err := s5Wait(ctx, func() error {
		if _, err := record.SessionReader().Open(ctx, vaultId, run.Id()); err != nil {
			return err
		}
		if _, err := reader.FetchBodies(ctx, vaultId, func(entry *sidecar.RecordReadEntry) bool { return entry.EntryId == noteId }); err != nil {
			return err
		}
		held, ok := reader.Entry(vaultId, noteId)
		if !ok || len(held.Body) == 0 {
			return errors.New("the phone does not hold the note yet")
		}
		entry = held
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	body := &protocol.CoordinationBody{}
	writerId := laptop.Binding.SidecarId
	if err := proto.Unmarshal(entry.Body, body); err != nil || entry.Kind() != sidecar.RecordKindNote || body.GetText() != review ||
		!slices.Equal(body.GetTargets(), []string{"entry:" + target}) || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId[:]) {
		t.Fatalf("the note reads otherwise on the phone: %v", err)
	}
}
