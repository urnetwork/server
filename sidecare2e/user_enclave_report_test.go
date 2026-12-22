//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	enc2Builder      = "build1-checker"
	enc2Reviewer     = "build1-reviewer"
	enc2Prompt       = "Run the build checks and tell me the result."
	enc2Tool         = "fixture_build_checks"
	enc2Report       = "Build checks passed: 2."
	enc2ReportCallId = "report"
)

// A hosted worker representative takes a person's signed request, runs a
// fixed local fixture suite, and reports through the native Harness and EVS.
func TestE2eUserEnc2HostedReport(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := newUserVariantRun(t, "ENC-2", "default")
	closing := newCaseClose(t, "ENC-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-build-report", 2, nil)
		if err != nil {
			t.Fatalf("enroll the desktop and build worker representative: %v", err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage for the build thread: %v", err)
		}
		desktop, worker := network.Owner(), network.Clients[1]
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		person := userBotAgentsClient(t, desktop)
		builder := userBotAgentsClient(t, worker)
		me, err := person.RegisterMe(ctx, nil)
		if err != nil || me == nil {
			t.Fatalf("register Dana's own inbox: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatalf("create Dana's encrypted record vault: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, me.AgentsRepoId, me.InboxRepoId, vaultId)
		model, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		executor := &userEnc2TestExecutor{}
		harness, record := newUserEnc2Harness(ctx, t, worker, model, executor)
		defer harness.Close()
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: enc2Builder, Model: computetest.ScriptedModelDefaultName, Tools: []string{enc2Tool, sidecar.AgentToolSend},
		})
		if err != nil {
			t.Fatalf("start build1's checker: %v", err)
		}
		reviewer, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: enc2Reviewer, Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.AgentToolSend},
		})
		if err != nil {
			t.Fatalf("start build1's idle reviewer: %v", err)
		}
		if agent.Name() != enc2Builder || reviewer.Name() != enc2Reviewer {
			t.Fatalf("the checker and reviewer registered as %q and %q", agent.Name(), reviewer.Name())
		}
		workerId := worker.Sidecar().Identity().SidecarId
		card, err := person.Card(ctx, sidecar.AgentName(agent.Name()))
		if err != nil || card == nil || card.Card == nil || card.Version == 0 || card.WriterSidecarId != workerId ||
			card.Card.Name != enc2Builder || card.Card.SidecarId != workerId || card.Card.AgentId == (sidecar.Id{}) ||
			card.Card.AgentRepo == (sidecar.Id{}) || card.Card.IsRetired() {
			t.Fatalf("Dana's desktop could not verify the checker's agent card: %v", err)
		}
		reviewerCard, err := person.Card(ctx, enc2Reviewer)
		if err != nil || reviewerCard == nil || reviewerCard.Card == nil || reviewerCard.Version == 0 || reviewerCard.WriterSidecarId != workerId ||
			reviewerCard.Card.Name != enc2Reviewer || reviewerCard.Card.SidecarId != workerId || reviewerCard.Card.IsRetired() ||
			reviewerCard.Card.AgentId == (sidecar.Id{}) || reviewerCard.Card.AgentId == card.Card.AgentId ||
			reviewerCard.Card.AgentRepo == (sidecar.Id{}) || reviewerCard.Card.AgentRepo == card.Card.AgentRepo {
			t.Fatalf("Dana's desktop could not verify the reviewer's distinct active card and inbox: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, card.Card.AgentRepo, reviewerCard.Card.AgentRepo)
		reviewerRepo, err := builder.AgentRepo(ctx, enc2Reviewer)
		if err != nil || reviewerRepo != reviewerCard.Card.AgentRepo {
			t.Fatalf("the worker's watch could not resolve the reviewer's verified inbox: %v", err)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the agents' verified authorization state on the phone: %v", err)
		}
		opened, err := person.SendAsPerson(ctx, &sidecar.AgentPersonSendArgs{To: enc2Builder, Subject: "Build checks", Body: enc2Prompt})
		if err != nil || opened == nil || opened.To != enc2Builder || opened.Thread == "" || opened.Id == "" || opened.Seq != 1 {
			t.Fatalf("send Dana's confirmed test request: %v", err)
		}
		arguments, err := json.Marshal(&sidecar.AgentSendToolArgs{Thread: opened.Thread, To: "me", Body: enc2Report})
		if err != nil {
			t.Fatal(err)
		}
		if err := model.Script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: enc2Prompt}, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: "checks", Name: enc2Tool, Arguments: "{}"},
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "checks", ToolResultText: enc2Report}, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: enc2ReportCallId, Name: sidecar.AgentToolSend, Arguments: string(arguments)},
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: enc2ReportCallId}, Text: []string{"I sent Dana the build report."}},
		); err != nil {
			t.Fatal(err)
		}
		limiter := sidecar.NewAgentWakeLimiter(worker.Settings.Skill)
		deliveries, refusals := readUserBotAgentDeliveries(ctx, t, builder, sidecar.AgentName(agent.Name()), limiter)
		if len(refusals) != 0 {
			t.Fatal("the checker's signed request hit a wake limit")
		}
		checkUserBotAgentDelivery(t, deliveries, sidecar.AgentName(agent.Name()), opened.Id, enc2Prompt,
			desktop.Sidecar().Identity().SidecarId, sidecar.AgentMessageTrustPerson)
		if executor.calls.Load() != 0 || len(model.Calls()) != 0 {
			t.Fatal("the build ran before the signed request was handed to the Harness")
		}
		// The fixture hands only the independently verified person's message to
		// the native prompt entry point on the receiving worker.
		if err := agent.Prompt(ctx, deliveries[0].Message.Message.Body, nil); err != nil {
			t.Fatalf("deliver the verified person request to the checker: %v", err)
		}
		userBot4Idle(ctx, t, agent)
		if executor.calls.Load() != 1 || len(model.Calls()) != 3 || model.Remaining() != 0 || agent.Run().Tainted() || reviewer.Running() {
			t.Fatal("the checker did not run the fixed suite and report once while the reviewer stayed idle")
		}
		if again, refused := readUserBotAgentDeliveries(ctx, t, builder, sidecar.AgentName(agent.Name()), limiter); len(again) != 0 || len(refused) != 0 {
			t.Fatalf("the checker replay pass returned %d deliveries and %d wake refusals", len(again), len(refused))
		}
		if other, refused := readUserBotAgentDeliveries(ctx, t, builder, enc2Reviewer, limiter); len(other) != 0 || len(refused) != 0 {
			t.Fatalf("the reviewer inbox pass returned %d deliveries and %d wake refusals", len(other), len(refused))
		}

		userEncRestartVaults(t, world, qualification)
		desktopReport := awaitUserEnc2Report(ctx, t, "desktop", opened, func(step context.Context) (*sidecar.AgentPersonInbox, error) {
			return person.PersonInbox(step, &sidecar.AgentPersonInboxArgs{Thread: opened.Thread})
		})
		phoneReport := awaitUserEnc2Report(ctx, t, "phone", opened, func(step context.Context) (*sidecar.AgentPersonInbox, error) {
			// The synchronous SDK inbox uses the app's lifetime.
			stop := context.AfterFunc(step, phone.app.Close)
			defer stop()
			text, err := phone.app.Agents().Inbox(fmt.Sprintf(`{"thread":%q}`, opened.Thread))
			if err != nil {
				return nil, err
			}
			var inbox sidecar.AgentPersonInbox
			return &inbox, json.Unmarshal([]byte(text), &inbox)
		})
		reportId := sidecar.AgentMessageIdForCall(agent.Run().Id(), enc2ReportCallId).String()
		if desktopReport.Id != reportId || phoneReport.Id != reportId {
			t.Fatal("both devices must verify the report bound to the checker's native run and send tool call")
		}
		userBot4Flush(ctx, t, record)
		witness := userBot4Record(t, desktop.Sidecar())
		if err := witness.BindMemberReplica(desktop.Follower().Client(), desktop.Sidecar().EvsClient()); err != nil {
			t.Fatalf("bind the desktop's independent record reader: %v", err)
		}
		_, calls := userBot4Rebuild(ctx, t, witness, vaultId, agent.Run().Id(), workerId, computetest.ScriptedModelDefaultName, 3)
		if len(calls) != 3 {
			t.Fatalf("the signed build run held %d inference calls, want three", len(calls))
		}
		userBot4CallContains(t, calls[0], []string{enc2Prompt}, nil)
		userBot4CallContains(t, calls[1], []string{enc2Report}, nil)

		// both devices showed the thread's two messages, each once
		for _, device := range []string{"desktop", "phone"} {
			userEncShowed(closing, device, "the build thread", enc2Prompt+"\n"+enc2Report, map[string]string{"request": enc2Prompt, "report": enc2Report})
		}
		closing.Effects().Did("message", opened.Id)
		closing.Effects().Did("message", reportId)
		closing.Effects().Read("message", func(ctx context.Context) ([]string, error) {
			inbox, err := person.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: opened.Thread})
			if err != nil {
				return nil, err
			}
			ids := []string{}
			for _, thread := range inbox.Threads {
				for _, message := range thread.Messages {
					ids = append(ids, message.Id)
				}
			}
			return ids, nil
		})
		closing.leaveOut("the thread is two messages of a few bytes, and the model is the worker's own", sidecartest.CaseCheckMoney)
		closing.leaveOut("the desktop reads the agents' cards and the run's signed entries itself", sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		qualification.Complete()
		t.Log("Dana's desktop and phone verified the same signed build report, and the desktop rebuilt the worker's original context")
	})
}

// Installs the native report tool and the fixed fixture executor on the worker.
func newUserEnc2Harness(ctx context.Context, t testing.TB, worker *sidecart3.T3Device, model *computetest.ScriptedModel,
	executor *userEnc2TestExecutor) (*sidecar.Harness, *sidecar.SidecarRecord) {
	t.Helper()
	core := worker.Sidecar()
	record := userBot4Record(t, core)
	if err := record.BindMemberReplica(worker.Follower().Client(), core.EvsClient()); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	journal, err := core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	agentsTools, err := core.AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	native, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	_, report, ok := native.Tools().Tool(sidecar.AgentToolSend, sidecar.HarnessProfileLocal)
	if !ok {
		t.Fatal("the native Harness did not expose the agent report tool")
	}
	router, err := sidecar.NewInferRouterForTest(&sidecar.InferRouterForTestArgs{Manifest: model.Manifest(), Engine: model})
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Runs: runs, Writer: record.Writer(), Version: sidecar.Version, Catalog: router.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Settings: settings, Journal: sources.Journal, Runs: runs, Observer: sources.Observer, WorkspaceParent: t.TempDir(),
		Skill: sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{
			Client: core.AgentsClient, Tools: agentsTools, Harness: "ur-harness build fixture",
		}),
		Tools: map[string]*sidecar.HarnessToolSpec{
			sidecar.AgentToolSend: report,
			enc2Tool: {Name: enc2Tool, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
				New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return executor, nil }},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sources.Bind(harness)
	return harness, record
}

// Runs two fixed checks over synthetic build-plan JSON.
type userEnc2TestExecutor struct{ calls atomic.Int32 }

func (self *userEnc2TestExecutor) Name() string { return enc2Tool }
func (self *userEnc2TestExecutor) Description() string {
	return "Run the fixed build verification suite."
}
func (self *userEnc2TestExecutor) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false}`)
}
func (self *userEnc2TestExecutor) Mode() string { return sidecar.HarnessToolSequential }
func (self *userEnc2TestExecutor) Tier() string { return sidecar.HarnessToolTierRead }

func (self *userEnc2TestExecutor) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !bytes.Equal(bytes.TrimSpace(args), []byte("{}")) {
		return nil, errors.New("the fixed suite takes no input")
	}
	self.calls.Add(1)
	tests := []struct {
		input string
		steps []string
	}{
		{input: `["compile","verify"]`, steps: []string{"compile", "verify"}},
		{input: `[]`},
	}
	for i, test := range tests {
		var steps []string
		if err := json.Unmarshal([]byte(test.input), &steps); err != nil || !slices.Equal(steps, test.steps) {
			return nil, fmt.Errorf("synthetic build-plan check %d failed", i+1)
		}
	}
	return &sidecar.HarnessToolResult{Text: fmt.Sprintf("Build checks passed: %d.", len(tests)), Trust: sidecar.HarnessToolTrusted}, nil
}

func awaitUserEnc2Report(ctx context.Context, t testing.TB, device string, opened *sidecar.AgentSendToolResult,
	read func(context.Context) (*sidecar.AgentPersonInbox, error)) *sidecar.AgentInboxMessage {
	t.Helper()
	var thread *sidecar.AgentPersonThread
	awaitPassiveVaultT3(t, ctx, "the signed build report on Dana's "+device, func(step context.Context) (bool, error) {
		inbox, err := read(step)
		if errors.Is(err, sidecar.ErrGkmKeyMissing) || errors.Is(err, sidecar.ErrGkmUnavailable) {
			return false, nil
		}
		if err != nil || inbox == nil || len(inbox.Threads) == 0 {
			return false, err
		}
		if len(inbox.Threads) != 1 || inbox.Threads[0] == nil || inbox.More != 0 {
			return false, errors.New("the exact thread query returned extra messages or threads")
		}
		if len(inbox.Threads[0].Messages) < 2 {
			return false, nil
		}
		thread = inbox.Threads[0]
		return true, nil
	})
	if thread.Thread != opened.Thread || thread.Repo != opened.Repo || len(thread.Messages) != 2 {
		t.Fatalf("Dana's %s did not read exactly the request and report in the original thread", device)
	}
	request, report := thread.Messages[0], thread.Messages[1]
	if request == nil || report == nil || request.Id != opened.Id || request.Seq != 1 || request.Body != enc2Prompt || !request.FromVerified ||
		request.Trust != string(sidecar.AgentMessageTrustPerson) || report.Id == "" || report.Id == request.Id ||
		report.Seq != 2 || report.Body != enc2Report || report.From != enc2Builder || report.To != "me" || !report.FromVerified ||
		report.Trust != string(sidecar.AgentMessageTrustMemberRun) {
		t.Fatalf("Dana's %s did not verify the person's request and the checker's exact report", device)
	}
	return report
}
