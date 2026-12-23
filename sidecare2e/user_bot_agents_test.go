//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-3's hosted agents use the person's SDK and terminal with signed EVS threads.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The parser replies and files its result. The returning reviewer reads that
// exact run and records its findings. Dana independently reopens both runs.
func TestE2eUserBot3(t *testing.T) {
	requireUserSdkFixture(t)
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserBot3Variant(t, newUserVariantRun(t, "BOT-3", userVariantStore))
		return
	}
	run := readUserBot3Qualification(t)
	if run != nil {
		t.Cleanup(func() { run.report(t) })
	}
	closing := newCaseClose(t, "BOT-3", nil)
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		executable = buildUserGatewayUr(t)
	} else if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	testUserBotAgents(t, executable, true, run, closing)
}

// Dana finds the parser agent, exchanges signed messages on two devices and
// broadcasts while the reviewer is off. Delivery uses the production watch.
func TestE2eUserBot3HostedAgents(t *testing.T) {
	reportUserCase(t, "BOT-3", userVariantHosted)
	requireUserSdkFixture(t)
	// before the case's first folder, which goes before the close looks for what is left
	closing := newCaseClose(t, "BOT-3", nil)
	testUserBotAgents(t, buildUserGatewayUr(t), false, nil, closing)
}

// BOT-3 on hosted. reviewRecords adds the two recorded runs and the review note between them; run is nil outside a schedule.
func testUserBotAgents(t *testing.T, executable string, reviewRecords bool, run *userBot3Qualification, closing *caseClose) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		if reviewRecords {
			model := newUserBotFileModel(t, nil)
			sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		}
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if run != nil {
			run.observe(world)
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-agents", 3, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Skill.MaxWakesPerSender = 2
			settings.Skill.MaxWakesPerHour = 8
		})
		if err != nil {
			world.FailProgress(t, "enroll Dana's agent hosts", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		desktop, builderHost, reviewerHost := network.Owner(), network.Clients[1], network.Clients[2]
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		phoneAgents := phone.app.Agents()
		phoneId := phone.app.Core().Identity().SidecarId
		desktopId := desktop.Sidecar().Identity().SidecarId
		reviewerId := reviewerHost.Sidecar().Identity().SidecarId
		person := userBotAgentsClient(t, desktop)
		builder := userBotAgentsClient(t, builderHost)
		reviewer := userBotAgentsClient(t, reviewerHost)
		me, err := person.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("register Dana's agent directory and inbox: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, me.AgentsRepoId, me.InboxRepoId)
		first, err := builder.Register(ctx, &sidecar.AgentRegisterArgs{
			Name: "builder", Harness: "ur-harness test", Model: computetest.ScriptedModelDefaultName,
		})
		if err != nil || first == nil || first.Name != "builder" || !first.Created {
			t.Fatalf("register the parser agent: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, first.InboxRepoId)
		reviewMcp, closeReviewMcp, err := openAgentsMcp(ctx, reviewerHost, "builder")
		if err != nil {
			t.Fatalf("open the reviewer's MCP session: %v", err)
		}
		closeReviewMcp = sync.OnceFunc(closeReviewMcp)
		defer closeReviewMcp()
		var second sidecar.AgentRegisterToolResult
		readUserRecordMcp(ctx, t, reviewMcp, sidecar.AgentToolRegister, map[string]any{"name": "builder"}, &second)
		secondRepoId, err := sidecar.ParseId(second.AgentRepo)
		if err != nil || second.Name != "builder-2" || secondRepoId == first.InboxRepoId || second.AgentsRepo != hex.EncodeToString(me.AgentsRepoId[:]) {
			t.Fatalf("the duplicate name did not receive a separate inbox: %+v, %v", second, err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, secondRepoId)
		original, err := person.Card(ctx, first.Name)
		if err != nil || original == nil || original.Card == nil || original.Card.AgentId != first.AgentId || original.Card.SidecarId != builderHost.Sidecar().Identity().SidecarId {
			t.Fatalf("the original name lost its signed owner: %v", err)
		}
		if err := builder.WriteStatus(ctx, &sidecar.AgentStatusWrite{Name: first.Name, Status: &sidecar.AgentStatus{
			State: sidecar.AgentStateWorking, Task: "Update the parser", Activity: "Checking its retry path", Updated: time.Now(),
		}}); err != nil {
			t.Fatal(err)
		}
		const parserSummary = "The parser retry test has a reproducible failure."
		if err := builder.WriteSummary(ctx, &sidecar.AgentSummaryWrite{Name: first.Name, Summary: &sidecar.AgentSummary{
			Source: sidecar.AgentSummarySourceAgent, Text: "## In progress\n- " + parserSummary,
		}}); err != nil {
			t.Fatal(err)
		}
		readUserRecordMcp(ctx, t, reviewMcp, sidecar.AgentToolSummary, map[string]any{
			"text": "## In progress\n- Review the fuzzyguard warning.",
		}, new(map[string]any))
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("read the signed agent repo registrations on the phone: %v", err)
		}
		find, err := person.Find(ctx, &sidecar.AgentFindArgs{Task: "parser", ForModel: true})
		if err != nil || find.Clear != string(first.Name) || find.Confirm {
			t.Fatalf("find the parser's trusted match: %+v, %v", find, err)
		}
		find, err = person.Find(ctx, &sidecar.AgentFindArgs{Task: "fuzzyguard", ForModel: true})
		if err != nil || find.Clear != "" || !find.Confirm || len(find.Matches) != 1 || find.Matches[0].Name != second.Name || find.Matches[0].Trusted {
			t.Fatalf("the untrusted summary match did not require confirmation: %+v, %v", find, err)
		}
		listed := readUserBotAgentsJson[sidecar.AgentList](t, phoneAgents.List)
		checkUserBotAgentsList(t, listed, string(first.Name), second.Name, parserSummary)
		showUserBotOutput(closing, "phone", "the agents' feed", userBot4Json(t, listed), string(first.Name), second.Name, "Checking its retry path", parserSummary)
		terminal := newUserBotAgentsCli(ctx, t, executable, desktop.Sidecar(), desktop.Settings.LocalSettings)
		checkUserBotAgentsList(t, readUserBotAgentsJson[sidecar.AgentList](t, func() (string, error) {
			output, err := terminal.command(ctx, executable, "agents", "ls", "--json").Output()
			return string(output), err
		}), string(first.Name), second.Name, parserSummary)

		const request = "Check whether the parser retry is deterministic."
		opened := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
			return phoneAgents.Send(fmt.Sprintf(`{"to":%q,"subject":"Parser retry","body":%q}`, "builder", request))
		})
		if !opened.Person || opened.AgentSendToolResult == nil || opened.To != string(first.Name) || opened.Seq != 1 ||
			opened.Repo != hex.EncodeToString(first.InboxRepoId[:]) {
			t.Fatalf("the person's phone did not open the parser's exact thread: %+v", opened)
		}
		builderLimiter := sidecar.NewAgentWakeLimiter(builderHost.Settings.Skill)
		reviewerLimiter := sidecar.NewAgentWakeLimiter(reviewerHost.Settings.Skill)
		deliveries, _ := readUserBotAgentDeliveries(ctx, t, builder, first.Name, builderLimiter)
		checkUserBotAgentDelivery(t, deliveries, first.Name, opened.Id, request, phoneId, sidecar.AgentMessageTrustPerson)
		if deliveries, _ := readUserBotAgentDeliveries(ctx, t, reviewer, sidecar.AgentName(second.Name), reviewerLimiter); len(deliveries) != 0 {
			t.Fatal("the parser's direct message woke the reviewer")
		}
		if run.selects(userBot3PhoneRequest) {
			run.verifyRecovery(ctx, t, world, builderHost.Sidecar(), userBot3MessageWitness{
				checkpoint: "phone request", reader: "parser host",
				repo: opened.Repo, thread: opened.Thread, id: opened.Id, seq: 1, threadSize: 1,
				to: string(first.Name), body: request, signer: phoneId, trust: sidecar.AgentMessageTrustPerson,
			})
		}

		vaultId := awaitWorldMemberVault(ctx, t, network.Owner().Follower(), network.Owner().MemberId)
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		const report = "The retry condition is now reproducible."
		var replyId string
		var parserRun userBot3RecordedRun
		if reviewRecords {
			const callId = "parser-reply"
			parserRun = runUserBot3RecordedTurn(ctx, t, builderHost.Sidecar(), string(first.Name), vaultId,
				"Tell Dana the parser test result and save it in the record.", "I answered Dana and recorded the parser result.", []userBotFileStep{
					{id: callId, name: sidecar.AgentToolSend, args: map[string]any{"thread": opened.Thread, "to": "me", "body": report},
						result: " 2 of thread " + opened.Thread + ", to me."},
					userBot3NoteStep(report, ""),
				})
			replyId = sidecar.AgentMessageIdForCall(parserRun.runId, callId).String()
		} else {
			native, err := newAgentsHarness(ctx, builderHost, t.TempDir(), opened.Thread, report)
			if err != nil {
				t.Fatalf("open the native parser agent: %v", err)
			}
			defer native.harness.Close()
			reply, err := native.send(ctx)
			if err != nil || reply == nil || reply.Thread != opened.Thread || reply.Repo != opened.Repo || reply.To != "me" || reply.Seq != 2 {
				t.Fatalf("the native parser did not answer Dana's thread: %+v, %v", reply, err)
			}
			replyId = reply.Id
		}
		const next = "Put the retry test in the report."
		terminal.confirm(t, ctx, "Send this message in thread", "agents", "reply", opened.Thread, next, "--to=builder")
		thread := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, opened.Thread))
		})
		showUserBotOutput(closing, "phone", "the parser's thread", userBot4Json(t, thread), request, report, next)
		messages := agentsInboxMessages(t, thread)
		if messages[0].Id != opened.Id || messages[0].Body != request || messages[1].Id != replyId || messages[1].Body != report ||
			messages[1].From != string(first.Name) || messages[1].Trust != string(sidecar.AgentMessageTrustMemberRun) || !messages[1].FromVerified ||
			messages[2].To != string(first.Name) || messages[2].Body != next || messages[2].Trust != string(sidecar.AgentMessageTrustPerson) {
			t.Fatal("the phone did not see the signed parser reply and the confirmed terminal answer in order")
		}
		deliveries, _ = readUserBotAgentDeliveries(ctx, t, builder, first.Name, builderLimiter)
		checkUserBotAgentDelivery(t, deliveries, first.Name, messages[2].Id, next, desktopId, sidecar.AgentMessageTrustPerson)
		if reviewRecords {
			t.Log("the phone verified the parser's native reply and the parser filed its result in the vault")
		}
		if run.selects(userBot3ParserReply) {
			run.verifyRecovery(ctx, t, world, phone.app.Core(), userBot3MessageWitness{
				checkpoint: "parser reply", reader: "phone",
				repo: opened.Repo, thread: opened.Thread, id: replyId, seq: 2, threadSize: 3,
				to: "me", body: report, signer: parserRun.writerId, agent: first.AgentId, trust: sidecar.AgentMessageTrustMemberRun,
			})
		}

		var limitedId string
		for i := range 3 {
			body := fmt.Sprintf("Review follow-up %d", i+1)
			var sent sidecar.AgentSendToolResult
			readUserRecordMcp(ctx, t, reviewMcp, sidecar.AgentToolSend, map[string]any{"to": "builder", "body": body}, &sent)
			deliveries, refusals := readUserBotAgentDeliveries(ctx, t, builder, first.Name, builderLimiter)
			if i < 2 {
				checkUserBotAgentDelivery(t, deliveries, first.Name, sent.Id, body, reviewerId, sidecar.AgentMessageTrustUntrusted)
				if len(refusals) != 0 {
					t.Fatal("the reviewer's wake limit was reached early")
				}
			} else {
				if len(deliveries) != 0 || !slices.Contains(refusals, sidecar.AgentWakeRefusalSender) {
					t.Fatal("the third reviewer follow-up bypassed the per-sender wake limit")
				}
				limitedId = sent.Id
			}
		}
		untaken, err := builder.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: first.Name})
		if err != nil || len(untaken) != 1 || untaken[0].Message.Id.String() != limitedId || !untaken[0].Trust.Taints() {
			t.Fatalf("the wake-limited review did not remain available for the person's turn: %v", err)
		}
		closeReviewMcp()
		previous := reviewerHost.Sidecar()
		if err := previous.CloseAndWait(ctx); err != nil {
			t.Fatalf("power off the reviewer's sidecar generation: %v", err)
		}
		const notice = "Everyone pause parser changes until the review is done."
		broadcast := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
			return phoneAgents.Broadcast(fmt.Sprintf(`{"subject":"Review pause","body":%q}`, notice))
		})
		if !broadcast.Person || broadcast.AgentSendToolResult == nil || broadcast.To != "*" || broadcast.Repo != hex.EncodeToString(me.AgentsRepoId[:]) {
			t.Fatalf("Dana's broadcast did not land in the member's agents repo: %+v", broadcast)
		}
		deliveries, _ = readUserBotAgentDeliveries(ctx, t, builder, first.Name, builderLimiter)
		checkUserBotAgentDelivery(t, deliveries, first.Name, broadcast.Id, notice, phoneId, sidecar.AgentMessageTrustPerson)
		told := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return phoneAgents.Inbox(fmt.Sprintf(`{"thread":%q}`, broadcast.Thread))
		})
		showUserBotOutput(closing, "phone", "the broadcast", userBot4Json(t, told), notice)
		if run.selects(userBot3OfflineBroadcast) {
			run.verifyRecovery(ctx, t, world, builderHost.Sidecar(), userBot3MessageWitness{
				checkpoint: "offline broadcast", reader: "parser host",
				repo: broadcast.Repo, thread: broadcast.Thread, id: broadcast.Id, seq: 1, threadSize: 1,
				to: "*", body: notice, signer: phoneId, trust: sidecar.AgentMessageTrustPerson,
			})
		}
		if err := reviewerHost.Restart(ctx); err != nil {
			t.Fatalf("restart the reviewer with its retained state: %v", err)
		}
		if reviewerHost.Sidecar() == previous || reviewerHost.Sidecar().Identity().SidecarId != reviewerId {
			t.Fatal("the returning reviewer lost its hosted device identity")
		}
		reviewer = userBotAgentsClient(t, reviewerHost)
		deliveries, _ = readUserBotAgentDeliveries(ctx, t, reviewer, sidecar.AgentName(second.Name), reviewerLimiter)
		checkUserBotAgentDelivery(t, deliveries, sidecar.AgentName(second.Name), broadcast.Id, notice, phoneId, sidecar.AgentMessageTrustPerson)
		if err := reviewerHost.Restart(ctx); err != nil {
			t.Fatalf("reopen the reviewer again after its inbox take: %v", err)
		}
		reviewer = userBotAgentsClient(t, reviewerHost)
		deliveries, refusals := readUserBotAgentDeliveries(ctx, t, reviewer, sidecar.AgentName(second.Name), sidecar.NewAgentWakeLimiter(reviewerHost.Settings.Skill))
		if len(deliveries) != 0 || len(refusals) != 0 {
			t.Fatal("the persisted inbox take did not prevent replay after another restart")
		}
		graph := readUserBotAgentsJson[sidecar.AgentsGraph](t, func() (string, error) {
			return phoneAgents.Graph(`{"agent":"builder"}`)
		})
		if graph.Agent == nil || graph.Agent.Name != string(first.Name) || !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
			return edge.Kind == sidecar.AgentsGraphEdgeConversation && edge.Thread == opened.Thread && edge.Repo == opened.Repo &&
				edge.From == string(sidecar.AgentNameMe) && edge.To == string(first.Name) && edge.Messages == 2 && edge.Trusted
		}) || !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
			return edge.Kind == sidecar.AgentsGraphEdgeConversation && edge.Thread == broadcast.Thread && edge.To == "*" && edge.Messages == 1
		}) {
			t.Fatal("the phone graph omitted Dana's conversation and broadcast edges")
		}
		t.Log("verified exact signed routing, duplicate name ownership, bounded wakes and one durable offline delivery")
		if reviewRecords {
			checkUserBot3Review(ctx, t, desktop.Sidecar(), reviewerHost.Sidecar(), second.Name, vaultId, parserRun, report)
			// Dana opens the parser's runs on her phone
			runs := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) {
				return userBot4PhoneView(t, phone.app).Runs(fmt.Sprintf(`{"agent":%q}`, parserRun.agentId.String()))
			})
			if len(runs.Runs) != 1 || runs.Runs[0].RunId != parserRun.runId || runs.Runs[0].WriterSidecarId != parserRun.writerId || runs.Runs[0].Open {
				t.Fatalf("Dana's phone does not list the parser's one run: %+v", runs.Runs)
			}
		}
		const wakes, broadcasts = "take of a message by the parser", "take of the broadcast by the returning reviewer"
		effects := closing.Effects()
		for _, id := range []string{opened.Id, messages[2].Id, broadcast.Id} {
			effects.Did(wakes, id)
		}
		effects.Refused(wakes, limitedId)
		effects.Read(wakes, func(ctx context.Context) ([]string, error) {
			return readUserBotAgentTakes(ctx, builder, first.Name, opened.Id, messages[2].Id, broadcast.Id, limitedId)
		})
		effects.Did(broadcasts, broadcast.Id)
		effects.Read(broadcasts, func(ctx context.Context) ([]string, error) {
			return readUserBotAgentTakes(ctx, reviewer, sidecar.AgentName(second.Name), broadcast.Id)
		})
		plantUserBotWords(closing, map[string][]string{
			"a message": {request, report, next, notice}, "an agent's summary": {parserSummary}, "an agent's name": {second.Name},
		})
		expectUserBotNetwork(closing, network, []string{request, report, next, notice, parserSummary}, map[sidecar.Id]string{
			desktopId: "desktop", builderHost.Sidecar().Identity().SidecarId: "parser host", reviewerId: "reviewer host", phoneId: "phone",
		}, "sidecar_admit by desktop", "sidecar_admit by desktop", "sidecar_admit by desktop", "repo_create(agents) by desktop",
			"repo_create(agent) by desktop", "repo_create(agent) by parser host", "repo_create(agent) by reviewer host")
		closing.finish(ctx, t)
		if run != nil {
			run.finish(t)
		}
	})
}

const (
	userBot3ParserReply = iota
	userBot3OfflineBroadcast
	userBot3PhoneRequest
	userBot3CheckpointCount
)

// A scheduled hosted run of BOT-3: its seed and mode, and the outages it saw.
type userBot3Qualification struct {
	seed        uint64
	chaos       bool
	cuts        int
	storeFaults atomic.Int64
	blockRuns   map[*worldBlock]int
	completed   bool
}

// The schedule the environment names, nil where it names none.
func readUserBot3Qualification(t testing.TB) *userBot3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the BOT-3 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userBot3Qualification{seed: seed, chaos: chaos == "1"}
}

// Whether the run has its outage at checkpoint.
func (run *userBot3Qualification) selects(checkpoint uint64) bool {
	return run != nil && run.chaos && run.seed%userBot3CheckpointCount == checkpoint
}

// Counts from here on the starts of each hosted block and the faults of its store.
func (run *userBot3Qualification) observe(world *World) {
	run.blockRuns = make(map[*worldBlock]int, len(world.blocks))
	for _, block := range world.blocks {
		run.blockRuns[block] = block.RunCount()
	}
	world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
		run.storeFaults.Add(1)
	})
}

// Ends the journey: only evs started again, once for each outage.
func (run *userBot3Qualification) finish(t testing.TB) {
	t.Helper()
	for block, before := range run.blockRuns {
		want := before
		if block.Name() == WorldBlockEvs {
			want += run.cuts
		}
		if got := block.RunCount(); got != want {
			t.Fatalf("BOT-3 hosted %s ran %d times, want %d", block.Name(), got, want)
		}
	}
	run.completed = true
}

// Qualify only after the ordinary journey, its signed review and fixture cleanup.
func (run *userBot3Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if run.chaos {
		wantCuts = 1
	}
	storeFaults := run.storeFaults.Load()
	if !run.completed || run.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("BOT-3 completed=%t, verified %d EVS cuts (want %d), and observed %d store fault plans",
			run.completed, run.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"BOT-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.cuts)
}

// The message an outage must leave as it was, and who reads it again.
type userBot3MessageWitness struct {
	checkpoint, reader string
	repo, thread, id   string
	seq                uint64
	threadSize         int
	to, body           string
	signer, agent      sidecar.Id
	trust              sidecar.AgentMessageTrustClass
}

// The reader reopens the same hosted message and its signed origin through
// its own EVS and agent clients on both sides of the owned block's outage.
func (run *userBot3Qualification) verifyRecovery(ctx context.Context, t testing.TB, world *World,
	reader *sidecar.Sidecar, want userBot3MessageWitness) {
	t.Helper()
	client := reader.EvsClient()
	if client == nil || reader.Identity().SidecarId == want.signer || want.signer == (sidecar.Id{}) {
		t.Fatalf("BOT-3 requires a separate enrolled EVS reader at the %s", want.checkpoint)
	}
	agents, err := reader.AgentsClient()
	if err != nil {
		t.Fatalf("open the %s agent reader: %v", want.reader, err)
	}
	repoId, err := sidecar.ParseId(want.repo)
	if err != nil {
		t.Fatal(err)
	}
	threadId, err := sidecar.ParseAgentThreadId(want.thread)
	if err != nil {
		t.Fatal(err)
	}
	messageId, err := sidecar.ParseAgentMessageId(want.id)
	if err != nil {
		t.Fatal(err)
	}
	repo := client.Repo(repoId)
	path := sidecar.AgentMessagePath(threadId, messageId)
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadHead(window, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
		return info, body.String(), err
	}
	checkSigned := func() (*sidecar.EvsFileInfo, string) {
		t.Helper()
		info, raw, err := read()
		if err != nil || info == nil || raw == "" || info.Path != path || info.Version == 0 ||
			info.CommitVersion == 0 || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != want.signer {
			t.Fatalf("the %s could not read the exact signed EVS message at the %s: %v", want.reader, want.checkpoint, err)
		}
		thread, err := agents.Thread(ctx, repoId, threadId)
		if err != nil || thread == nil || thread.RepoId != repoId || thread.Thread != threadId ||
			thread.Closed || thread.Withheld != 0 || len(thread.Messages) != want.threadSize ||
			thread.HighestSeq != uint64(want.threadSize) {
			t.Fatalf("the %s could not verify the exact signed agent thread at the %s: %v", want.reader, want.checkpoint, err)
		}
		entry := thread.Messages[want.seq-1]
		message := entry.Message
		if message.Thread != threadId || message.Id != messageId || message.Seq != want.seq || message.Body != want.body ||
			message.ToAll() != (want.to == "*") || (message.To != nil && string(message.To.Name) != want.to) ||
			entry.RepoId != repoId || entry.Version != info.Version || entry.PushId != info.PushId ||
			entry.SignerSidecarId != want.signer || len(entry.Rewritten) != 0 ||
			entry.Trust.Class != want.trust || !entry.Trust.FromVerified {
			t.Fatalf("the %s lost the recipient, signed origin or body of the %s", want.reader, want.checkpoint)
		}
		if want.agent != (sidecar.Id{}) && (!entry.Trust.Sender.Verified || entry.Trust.Sender.AgentId == nil ||
			*entry.Trust.Sender.AgentId != want.agent) {
			t.Fatalf("the %s could not verify the parser's signed agent identity", want.reader)
		}
		return info, raw
	}

	before, beforeBytes := checkSigned()
	block := world.Block(WorldBlockEvs)
	starts := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop BOT-3's owned hosted EVS block: %v", err)
	}
	info, body, outageErr := read()
	_, available := block.Status()
	stoppedRuns := block.RunCount()
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart BOT-3's owned hosted EVS block: %v", err)
	}
	refusal, ok := sidecar.EvsErrorOf(outageErr)
	if info != nil || body != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() ||
		available || stoppedRuns != starts || block.RunCount() != starts+1 {
		t.Fatalf("the %s did not see a retryable hosted EVS 503 with zero bytes and exactly one restart at the %s: %v",
			want.reader, want.checkpoint, outageErr)
	}
	after, afterBytes := checkSigned()
	if before.RefId != after.RefId || before.Version != after.Version || before.CommitVersion != after.CommitVersion ||
		before.HeadVersion != after.HeadVersion || before.PushId != after.PushId || before.GitOid != after.GitOid ||
		beforeBytes != afterBytes {
		t.Fatalf("the %s read a different signed revision after the hosted EVS outage at the %s", want.reader, want.checkpoint)
	}
	run.cuts++
	t.Logf("BOT-3 observed hosted EVS 503 with zero bytes at the %s and the %s recovered the same signed message after one restart",
		want.checkpoint, want.reader)
}

// One recorded run of an agent, with what its model was sent and answered.
type userBot3RecordedRun struct {
	runId, agentId, writerId, noteId sidecar.Id
	calls                            []*computetest.ScriptedCall
	answer                           string
}

// The step that saves text as a note, linked to target unless that is empty.
func userBot3NoteStep(text, target string) userBotFileStep {
	args := map[string]any{"kind": "note", "text": text}
	if target != "" {
		args["targets"] = []string{target}
	}
	return userBotFileStep{id: "save-note", name: sidecar.HarnessToolRecordAppend, args: args, result: `"entry_id":`}
}

// Each host uses a separate model through its installed native Harness. The
// last turn has to receive the actual sealed note ID before it can answer.
func runUserBot3RecordedTurn(ctx context.Context, t testing.TB, core *sidecar.Sidecar, name string, vaultId sidecar.Id,
	prompt, answer string, steps []userBotFileStep) userBot3RecordedRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	record := prepareUserBotFileRecord(ctx, t, core)
	steps = append([]userBotFileStep{userBot1PlanStep("plan", prompt)}, steps...)
	model := newUserBotFileModel(t, userBotFileTurns(t, prompt, answer, steps))
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	tools := make([]string, 0, len(steps))
	for _, step := range steps {
		tools = append(tools, step.name)
	}
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName, Tools: tools})
	if err != nil {
		t.Fatalf("open the native %s agent: %v", name, err)
	}
	defer agent.Close()
	if agent.Name() != name {
		t.Fatalf("the native agent received the name %q, wanted %q", agent.Name(), name)
	}
	userBot4Prompt(ctx, t, agent, prompt)
	calls := model.Calls()
	if model.Remaining() != 0 || len(calls) != len(steps)+1 || agent.Run().Tainted() {
		t.Fatalf("%s completed %d model requests with %d unused turns and taint=%t", name, len(calls), model.Remaining(), agent.Run().Tainted())
	}
	var written struct {
		Data struct {
			Entry string `json:"entry_id"`
			Log   string `json:"log"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(userBot3ToolResult(t, calls[len(steps)], "save-note")), &written); err != nil {
		t.Fatalf("%s did not receive a structured record note result: %v", name, err)
	}
	noteId, err := sidecar.ParseId(written.Data.Entry)
	if err != nil || noteId == (sidecar.Id{}) || written.Data.Log != hex.EncodeToString(vaultId[:]) {
		t.Fatalf("%s did not receive a sealed note in Dana's vault: %v", name, err)
	}
	run := userBot3RecordedRun{runId: agent.Run().Id(), agentId: agent.Id(), writerId: core.Identity().SidecarId,
		noteId: noteId, calls: calls, answer: answer}
	agent.Close()
	userBot4Flush(ctx, t, record)
	return run
}

// The result of toolCallId as the model read it, without the turn's meter line.
func userBot3ToolResult(t testing.TB, call *computetest.ScriptedCall, toolCallId string) string {
	t.Helper()
	if call == nil || call.Err != nil || call.Request == nil || len(call.Request.Messages) == 0 {
		t.Fatal("the local model did not receive its tool result")
	}
	last := call.Request.Messages[len(call.Request.Messages)-1]
	if last == nil || last.Role != sidecar.InferRoleTool || last.ToolCallId != toolCallId {
		t.Fatalf("the local model did not receive the result of %s", toolCallId)
	}
	// the turn's meter follows the tool's own result, on a line of its own
	result, meter, found := strings.Cut(last.Text(), "\n[sidecar] turn ")
	if !found || strings.Contains(meter, "\n") {
		t.Fatalf("the result of %s did not end in the turn's meter line: %.2000s", toolCallId, last.Text())
	}
	return result
}

// The reviewer reads one scoped result through the normal record tool. The
// desktop confirms that the result refers to the parser's actual signed note.
func checkUserBot3Review(ctx context.Context, t testing.TB, desktop, reviewer *sidecar.Sidecar, reviewerName string,
	vaultId sidecar.Id, parserRun userBot3RecordedRun, report string) {
	t.Helper()
	const review = "I reviewed the parser retry result and recommend keeping its regression test."
	parserRunHex := hex.EncodeToString(parserRun.runId[:])
	parserNoteHex := hex.EncodeToString(parserRun.noteId[:])
	target := "entry:" + parserNoteHex
	reviewRun := runUserBot3RecordedTurn(ctx, t, reviewer, reviewerName, vaultId,
		"Review the parser's signed result and record your finding.", "I recorded the review beside the parser result.", []userBotFileStep{
			{id: "review-result", name: sidecar.HarnessToolRecordQuery,
				args: map[string]any{"log": "vault", "run": parserRunHex, "kind": "note", "entry": parserNoteHex}, result: report},
			userBot3NoteStep(review, target),
		})
	var queried struct {
		Data struct {
			Rows []struct {
				Entry  string `json:"entry_id"`
				Run    string `json:"run_id"`
				Writer string `json:"writer"`
				Kind   string `json:"kind"`
				Stub   bool   `json:"stub"`
				Body   struct {
					Text string `json:"text"`
				} `json:"body"`
			} `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(userBot3ToolResult(t, reviewRun.calls[2], "review-result")), &queried); err != nil || len(queried.Data.Rows) != 1 {
		t.Fatalf("the reviewer did not receive exactly the parser's result: %v", err)
	}
	row := queried.Data.Rows[0]
	if row.Entry != parserNoteHex || row.Run != parserRunHex || row.Writer != hex.EncodeToString(parserRun.writerId[:]) ||
		row.Kind != "note" || row.Stub || row.Body.Text != report || reviewRun.runId == parserRun.runId || reviewRun.writerId == parserRun.writerId {
		t.Fatal("the reviewer did not receive the full result of the other agent's run")
	}
	record := userBot4Record(t, desktop)
	if err := record.BindMemberReplica(desktop.ConfigFollower().Client(), desktop.EvsClient()); err != nil {
		t.Fatal(err)
	}
	checkUserBot3RecordedRun(ctx, t, record, vaultId, parserRun, report, nil)
	checkUserBot3RecordedRun(ctx, t, record, vaultId, reviewRun, review, []string{target})
	t.Log("Dana's desktop verified both agents' signed runs and the review note linked to the exact parser result")
}

// Rebuilds the run from the signed record and finds its one note there, with its text and its links.
func checkUserBot3RecordedRun(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id,
	run userBot3RecordedRun, text string, targets []string) {
	t.Helper()
	view, rebuilt := userBot4Rebuild(ctx, t, record, vaultId, run.runId, run.writerId, computetest.ScriptedModelDefaultName, len(run.calls))
	if len(rebuilt) != len(run.calls) {
		t.Fatalf("the independent reader reopened %d calls, want %d", len(rebuilt), len(run.calls))
	}
	for i, call := range run.calls {
		if call == nil || call.Err != nil || call.Request == nil || call.Request.RunId == nil || *call.Request.RunId != run.runId ||
			call.Request.AgentId == nil || *call.Request.AgentId != run.agentId {
			t.Fatalf("local model request %d did not belong to the selected agent's run", i+1)
		}
		digest, err := sidecar.SessionRequestSha256Of(call.Request)
		if err != nil || digest != rebuilt[i].RequestSha256 {
			t.Fatalf("signed model request %d did not match the model's actual input: %v", i+1, err)
		}
	}
	userBot4AnswerNode(t, view, run.answer)
	reader := record.Reader()
	if _, err := reader.FetchBodies(ctx, vaultId, func(entry *sidecar.RecordReadEntry) bool { return entry.EntryId == run.noteId }); err != nil {
		t.Fatalf("open the sealed note: %v", err)
	}
	entry, ok := reader.Entry(vaultId, run.noteId)
	if !ok || entry.Kind() != sidecar.RecordKindNote || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 {
		t.Fatal("the note returned to the model was absent from the independent signed record")
	}
	header := entry.Header.Header
	body := &protocol.CoordinationBody{}
	if err := proto.Unmarshal(entry.Body, body); err != nil || !bytes.Equal(header.GetRunId(), run.runId[:]) ||
		!bytes.Equal(header.GetWriterSidecarId(), run.writerId[:]) || header.GetSource() != uint32(sidecar.RecordSourceAgent) ||
		header.GetTainted() || body.GetText() != text || !slices.Equal(body.GetTargets(), targets) {
		t.Fatalf("the signed note lost its host, run, text or record link: %v", err)
	}
	count := 0
	for _, entry := range reader.Entries(vaultId) {
		if entry.Kind() == sidecar.RecordKindNote && bytes.Equal(entry.Header.Header.GetRunId(), run.runId[:]) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the independent reader found %d notes for the run, want one", count)
	}
}

// Decodes the JSON one of the sdk's or the CLI's reads answers.
func readUserBotAgentsJson[T any](t testing.TB, read func() (string, error)) *T {
	t.Helper()
	data, err := read()
	if err != nil {
		t.Fatal(err)
	}
	result := new(T)
	if err := json.Unmarshal([]byte(data), result); err != nil {
		t.Fatalf("decode agents JSON: %v", err)
	}
	return result
}

// Checks the people-facing feed retains both cards and the parser's work.
func checkUserBotAgentsList(t testing.TB, list *sidecar.AgentList, primary, duplicate, summary string) {
	t.Helper()
	if !slices.ContainsFunc(list.Agents, func(entry *sidecar.AgentListEntry) bool {
		return entry.Name == primary && entry.State == string(sidecar.AgentStateWorking) && entry.Task == "Update the parser" && strings.Contains(entry.Summary, summary)
	}) || !slices.ContainsFunc(list.Agents, func(entry *sidecar.AgentListEntry) bool { return entry.Name == duplicate }) {
		t.Fatal("the agents feed lost a named agent or the parser's signed work status")
	}
}

// Opens the daemon's actual agents and harness methods over the CLI's Unix control socket.
func newUserBotAgentsCli(ctx context.Context, t testing.TB, executable string, running *sidecar.Sidecar, local *sidecar.SidecarLocalSettings) *userGatewayCli {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-bot-agents-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "agents-case"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: local,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the agents terminal daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range append(sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{
		UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		},
	}), daemon.HarnessMethods()...) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "UR_INSTANCE=" + instance,
		"PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
}

// Receives the real watch's decision at its model-delivery boundary.
type userBotAgentDeliveryLog struct {
	agent      sidecar.AgentName
	deliveries []*sidecar.AgentDelivery
}

// The one agent has a run open, so a message is delivered into it.
func (self *userBotAgentDeliveryLog) RunOpen(name sidecar.AgentName) bool {
	return name == self.agent
}

// Keeps one delivery.
func (self *userBotAgentDeliveryLog) Deliver(_ context.Context, delivery *sidecar.AgentDelivery) error {
	self.deliveries = append(self.deliveries, delivery)
	return nil
}

// Completes a real EVS watch pass before reading its deliveries and wake refusals.
func readUserBotAgentDeliveries(ctx context.Context, t testing.TB, client *sidecar.AgentsClient,
	agent sidecar.AgentName, limiter *sidecar.AgentWakeLimiter) ([]*sidecar.AgentDelivery, []sidecar.AgentWakeRefusal) {
	t.Helper()
	deliveryLog := &userBotAgentDeliveryLog{agent: agent}
	var refusals []sidecar.AgentWakeRefusal
	passed := make(chan error, 1)
	watch, err := client.Watch(ctx, &sidecar.AgentWatchArgs{
		Agents: []sidecar.AgentName{agent}, Delivery: deliveryLog, Limiter: limiter,
		Limited: func(_ sidecar.AgentName, refusal sidecar.AgentWakeRefusal) { refusals = append(refusals, refusal) },
		Passed: func(err error) {
			select {
			case passed <- err:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("open %s's inbox watch: %v", agent, err)
	}
	select {
	case err = <-passed:
	case <-ctx.Done():
		err = ctx.Err()
	}
	watch.Close()
	if err != nil {
		t.Fatalf("read %s's signed inbox: %v", agent, err)
	}
	return deliveryLog.deliveries, refusals
}

// Those of ids that agent has taken, each as often as it is absent from what its own host still holds untaken.
func readUserBotAgentTakes(ctx context.Context, client *sidecar.AgentsClient, agent sidecar.AgentName, ids ...string) ([]string, error) {
	untaken, err := client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: agent})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		return slices.ContainsFunc(untaken, func(read *sidecar.AgentMessageRead) bool { return read.Message.Id.String() == id })
	}), nil
}

// Verifies the signed source, exact message and wake decision for one recipient.
func checkUserBotAgentDelivery(t testing.TB, deliveries []*sidecar.AgentDelivery, agent sidecar.AgentName,
	messageId, body string, writerId sidecar.Id, trust sidecar.AgentMessageTrustClass) {
	t.Helper()
	if len(deliveries) != 1 {
		t.Fatalf("%s received %d deliveries, expected exactly one", agent, len(deliveries))
	}
	delivery := deliveries[0]
	message := delivery.Message
	if delivery.Agent != agent || !delivery.Wake || message.PushId == (sidecar.Id{}) || message.Version == 0 ||
		message.SignerSidecarId != writerId || message.Message.Id.String() != messageId || message.Message.Body != body ||
		message.Trust.Class != trust || !message.Trust.FromVerified || delivery.Taints != (trust == sidecar.AgentMessageTrustUntrusted) {
		t.Fatalf("%s's signed delivery did not match its exact recipient, signer or trust", agent)
	}
}
