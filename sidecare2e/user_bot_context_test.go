//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-4 moves a native Harness conversation between an enrolled desktop and
// SDK phone. A third device verifies the signed record independently.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	bot4DeskPart       = "scripted-desk"
	bot4PhonePart      = "scripted-train"
	bot4DeskModel      = "local-" + bot4DeskPart + "-off"
	bot4PhoneModel     = "local-" + bot4PhonePart + "-off"
	bot4Phrase         = "the lantern rehearsal"
	bot4FirstPrompt    = "Review the timing for " + bot4Phrase + "."
	bot4FirstAnswer    = "Reserve the small rehearsal room."
	bot4SecondPrompt   = "Review the later evening booking."
	bot4SecondAnswer   = "The later booking starts after supper."
	bot4ContinuePrompt = "Finish planning the rehearsal on the train."
	bot4ContinueReply  = "The rehearsal plan is ready."
	bot4ForkPrompt     = "What would the earlier rehearsal plan have used?"
	bot4ForkReply      = "The small room was the earlier choice."
	bot4Summarize      = "Summarize the conversation above"
	bot4ManualSummary  = "The train plan keeps the small room."
	bot4AutoSummary    = "The long rehearsal log was reviewed."
	bot4ManualPrompt   = "Answer with the remaining rehearsal decision."
	bot4LongTail       = "What decision follows from the long log?"
	bot4LongTailReply  = "Keep the stage booking."
	bot4LongNext       = "Does the lighting plan change with it?"
	bot4LongNextReply  = "The lighting plan stays as it was."
	// the most prompts Dana sends before the prepared summary takes the older turns' place
	bot4LongNextCount = 8
	bot4CrashPrompt   = "Keep the rehearsal time in this conversation."
	bot4CrashAnswer   = "The room opens before lunch."
	bot4ReopenPrompt  = "Remind me when the room opens."
	bot4CrashChildEnv = "UR_SIDECAR_BOT4_CRASH_CHILD_PID"
	bot4CrashExitCode = 86
)

// Uses two actual Harnesses and three independent signing identities. The
// interruption leaves one native phone run open so a new process can reopen it.
func TestE2eUserBot4(t *testing.T) {
	requireUserSdkFixture(t)
	if os.Getenv(bot4CrashChildEnv) == strconv.Itoa(os.Getppid()) {
		runUserBot4CrashChild(t)
		return
	}
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant == userVariantStore || variant == userVariantIsland {
		runUserBot4Variant(t, newUserVariantRun(t, "BOT-4", userVariantStore, userVariantIsland))
		return
	}
	qualification := userBot4QualificationFor(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		longPrompt := strings.Repeat("Rehearsal participants checked the stage plan. ", 2200)
		desktopModel := newUserBot4Model(t, false,
			userBot4Turn(bot4DeskModel, bot4FirstPrompt, bot4FirstAnswer),
			userBot4Turn(bot4DeskModel, bot4SecondPrompt, bot4SecondAnswer),
			userBot4Turn(bot4DeskModel, bot4ForkPrompt, bot4ForkReply),
			userBot4Turn(bot4DeskModel, "Rehearsal participants", "I read the long rehearsal log."),
			userBot4Turn(bot4DeskModel, bot4Summarize, bot4AutoSummary),
			userBot4Turn(bot4DeskModel, bot4LongTail, bot4LongTailReply),
		)
		sidecar.UseInferReleaseManifestForTest(t, desktopModel.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana-context-history", 2, func(_ string, settings *sidecar.SidecarSettings) {
			// Native settings require a positive retry count. The script still requires one attempt per turn.
			settings.Harness.RetryCount = 1
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted vault storage: %v", err)
		}
		desktop, witness := network.Owner(), network.Clients[1]
		desktopCore, witnessCore := desktop.Sidecar(), witness.Sidecar()
		desktopId, witnessId := desktopCore.Identity().SidecarId, witnessCore.Identity().SidecarId
		if desktopId == witnessId {
			t.Fatal("the independent vault reader shares the desktop's identity")
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		desktopRecord := userBot4Record(t, desktopCore)
		if err := desktopRecord.BindMemberReplica(desktop.Follower().Client(), desktopCore.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := desktopRecord.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		witnessRecord := userBot4Record(t, witnessCore)
		if err := witnessRecord.BindMemberReplica(witness.Follower().Client(), witnessCore.EvsClient()); err != nil {
			t.Fatal(err)
		}
		desktopHarness := userBot4Harness(t, desktopCore, desktopModel)
		source, err := desktopHarness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-at-desk", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		showUserBotAgent(t, closing, "desktop", "the conversation", source, bot4FirstPrompt, bot4SecondAnswer)
		if err := source.Run().Mark(ctx, sidecar.HarnessMarkPrivate); err != nil {
			t.Fatal(err)
		}
		if err := source.PromptAs(ctx, sidecar.HarnessUnknownOrigin("rehearsal note forwarded from outside"), bot4FirstPrompt, nil); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, source)
		userBot4Prompt(ctx, t, source, bot4SecondPrompt)
		userBot4ModelCalls(t, "desktop source", desktopModel, 2)
		userBot4Flush(ctx, t, desktopRecord)
		sourceRunId := source.Run().Id()
		sourceView, sourceCalls := userBot4Rebuild(ctx, t, witnessRecord, vaultId, sourceRunId, desktopId, bot4DeskModel, 2)
		userBot4CallContains(t, sourceCalls[0], []string{bot4FirstPrompt, sidecar.HarnessUntrustedBegin}, []string{bot4SecondPrompt})
		earlierId := userBot4AnswerNode(t, sourceView, bot4FirstAnswer)
		tipId := userBot4AnswerNode(t, sourceView, bot4SecondAnswer)
		sourceVaultKey, err := desktop.Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil || sourceVaultKey == nil {
			t.Fatalf("read the desktop vault generation after writing the source run: %v", err)
		}

		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		mobileTurn := userBot4Turn(bot4PhoneModel, bot4ContinuePrompt, bot4ContinueReply)
		mobileTurn.Stall = stall
		mobileModel := newUserBot4Model(t, true,
			userBot4Turn(bot4PhoneModel, "Start a separate train session.", "This is the other session."),
			mobileTurn,
			userBot4Turn(bot4PhoneModel, bot4Summarize, bot4ManualSummary),
			userBot4Turn(bot4PhoneModel, bot4ManualPrompt, "The room remains reserved."),
		)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		phoneCore := phone.app.Core()
		phoneId := phoneCore.Identity().SidecarId
		if phoneId == desktopId || phoneId == witnessId {
			t.Fatal("the phone did not enroll with a fresh signing identity")
		}
		phoneRecord := userBot4Record(t, phoneCore)
		if unavailable, err := phoneRecord.SessionReader().Open(ctx, vaultId, sourceRunId); unavailable != nil || !errors.Is(err, sidecar.ErrRecordNotReader) {
			t.Fatalf("the phone read the vault before the person's device approval: %v", err)
		}
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		userBot4AwaitVaultGeneration(ctx, t, phoneCore, phoneId, vaultId, sourceVaultKey)
		if err := phoneRecord.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the phone's own vault stream after its generation is held: %v", err)
		}
		phoneHarness := userBot4Harness(t, phoneCore, mobileModel)
		phoneView := userBot4PhoneView(t, phone.app)
		showUserBotView(t, closing, "phone", "the bot's run", phoneView, bot4ContinueReply, bot4ManualSummary, "The room remains reserved.")
		otherAgentText, err := phoneView.NewAgent(userBot4Json(t, map[string]string{"name": "dana-train-notes", "model": bot4PhoneModel}))
		if err != nil {
			t.Fatal(err)
		}
		other := userBot4Agent(t, phoneHarness, otherAgentText)
		defer other.Close()
		if err := phoneView.Prompt(otherAgentText, "Start a separate train session."); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, other)
		userBot4ModelCalls(t, "separate phone session", mobileModel, 1)
		userBot4Flush(ctx, t, phoneRecord)

		qualification.checkVaultAt(ctx, t, world, bot4BeforeContinue, phoneView, phoneRecord, sourceView, sourceCalls, bot4SecondAnswer)
		spec := sidecar.SessionContinueSpec{RunId: sourceRunId, Name: "dana-train-rehearsal", Model: bot4PhoneModel}
		userBot4HeldByDesktop(ctx, t, phoneView, &spec, desktopId)
		// Dana closes the conversation at her desk, and the phone sees it free
		source.Close()
		var preview *sidecar.SessionContinuePlan
		awaitPassiveVaultT3(t, ctx, "the desktop's release of its conversation", func(context.Context) (bool, error) {
			preview = userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) {
				return phoneView.ContinuePlan(userBot4Json(t, &spec))
			})
			return !preview.Live, nil
		})
		if preview.RunId != sourceRunId || preview.NodeId != tipId || preview.WriterSidecarId != desktopId ||
			preview.Model != bot4PhoneModel || preview.PreviousModel != bot4DeskModel || preview.PreviousModelHere ||
			!preview.Private || !preview.Tainted || preview.FlaggedCount == 0 || preview.Cut || preview.Live || preview.LiveUnknown != "" {
			t.Fatalf("the phone's continuation preview did not keep the signed source and show its model change: %+v", preview)
		}
		continuedRunText, err := phoneView.Continue(userBot4Json(t, &spec))
		if err != nil {
			t.Fatalf("continue the desktop run on the phone: %v", err)
		}
		continuedRunId, err := sidecar.ParseId(continuedRunText)
		if err != nil || continuedRunId == (sidecar.Id{}) || continuedRunId == sourceRunId {
			t.Fatal("the phone did not return a distinct continuation run ID")
		}
		type agentState struct {
			Agent   string
			Run     string
			Running bool
		}
		agents := userBot4Decode[[]agentState](t, phoneView.Agents)
		var continuedAgentText string
		for _, agent := range *agents {
			if agent.Run == continuedRunId.String() {
				if continuedAgentText != "" {
					t.Fatal("the phone listed more than one agent for the continued run")
				}
				continuedAgentText = agent.Agent
			}
		}
		if continuedAgentText == "" {
			t.Fatal("the phone did not list an agent for the continued run")
		}
		phoneAgent := userBot4Agent(t, phoneHarness, continuedAgentText)
		defer phoneAgent.Close()
		if phoneAgent.Run().Id() != continuedRunId {
			t.Fatal("the listed phone agent belongs to another run")
		}
		userBot4Inherited(t, phoneCore, phoneAgent)
		if err := phoneView.SetModel(continuedAgentText, bot4DeskModel); !errors.Is(err, sidecar.ErrInferModelUnavailable) {
			t.Fatalf("the phone accepted the desktop-only model: %v", err)
		}
		if err := phoneView.Prompt(continuedAgentText, bot4ContinuePrompt); err != nil {
			t.Fatal(err)
		}
		modelWait, stopModelWait := context.WithTimeout(ctx, 30*time.Second)
		defer stopModelWait()
		select {
		case <-stall.Reached():
		case <-modelWait.Done():
			userBot4ModelCalls(t, "phone continuation", mobileModel, 2)
			t.Fatalf("wait for the continued phone inference: %v", modelWait.Err())
		}
		stopModelWait()
		secondView := userBot4PhoneView(t, phone.app)
		agents = userBot4Decode[[]agentState](t, secondView.Agents)
		if !slices.ContainsFunc(*agents, func(agent agentState) bool {
			return agent.Agent == continuedAgentText && agent.Run == continuedRunId.String() && agent.Running
		}) || !slices.ContainsFunc(*agents, func(agent agentState) bool {
			return agent.Agent == otherAgentText && agent.Run == other.Run().Id().String() && !agent.Running
		}) {
			t.Fatal("a second SDK view lost the active continuation or the separately finished session")
		}
		stall.Release()
		userBot4Idle(ctx, t, phoneAgent)
		userBot4ModelCalls(t, "phone continuation", mobileModel, 2)
		userBot4Flush(ctx, t, phoneRecord)

		phoneRun, phoneCalls := userBot4Rebuild(ctx, t, witnessRecord, vaultId, continuedRunId, phoneId, bot4PhoneModel, 1)
		userBot4Parent(t, phoneRun, sourceRunId, tipId)
		userBot4CallContains(t, phoneCalls[0], []string{bot4FirstPrompt, bot4SecondAnswer, bot4ContinuePrompt}, nil)
		if !slices.ContainsFunc(phoneCalls[0].Path, func(node *sidecar.SessionRebuiltNode) bool { return node.RunId == sourceRunId }) {
			t.Fatal("the phone's reconstructed call did not cross its signed desktop parent")
		}
		sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return secondView.Runs("{}") })
		if !slices.ContainsFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool {
			return run.RunId == continuedRunId && run.Open && run.WriterSidecarId == phoneId &&
				run.ContinuesRunId != nil && *run.ContinuesRunId == sourceRunId
		}) || !slices.ContainsFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool {
			return run.RunId == sourceRunId && !run.Open && run.WriterSidecarId == desktopId
		}) {
			t.Fatal("the run list lost the continuation's open state or its original signing device")
		}
		t.Log("the phone continued the signed desktop tip on its available model with inherited taint and a private mark")

		desktopContinue, err := desktopCore.SessionContinue()
		if err != nil {
			t.Fatal(err)
		}
		fork, err := desktopContinue.Continue(ctx, &sidecar.SessionContinueSpec{RunId: sourceRunId,
			Act: sidecar.SessionContinueActFork, At: hex.EncodeToString(earlierId[:]), Name: "dana-earlier-desk"})
		if err != nil || fork == nil || fork.Plan == nil || fork.Plan.NodeId != earlierId || fork.NewRunId == sourceRunId {
			t.Fatalf("fork the verified earlier desktop node: %v", err)
		}
		forkAgent := userBot4Agent(t, desktopHarness, fork.AgentId.String())
		defer forkAgent.Close()
		showUserBotAgent(t, closing, "desktop", "the fork", forkAgent, bot4ForkPrompt, bot4ForkReply)
		userBot4Inherited(t, desktopCore, forkAgent)
		userBot4Prompt(ctx, t, forkAgent, bot4ForkPrompt)
		userBot4ModelCalls(t, "desktop fork", desktopModel, 3)
		userBot4Flush(ctx, t, desktopRecord)
		forkRun, forkCalls := userBot4Rebuild(ctx, t, witnessRecord, vaultId, fork.NewRunId, desktopId, bot4DeskModel, 1)
		userBot4Parent(t, forkRun, sourceRunId, earlierId)
		userBot4CallContains(t, forkCalls[0], []string{bot4FirstAnswer, bot4ForkPrompt}, []string{bot4SecondPrompt, bot4SecondAnswer})
		qualification.checkVaultAt(ctx, t, world, bot4AfterFork, phoneView, phoneRecord, forkRun, forkCalls, bot4ForkReply)

		userBot4Search(ctx, t, secondView, phoneRecord, phoneCore.Identity().NetworkId, desktop.MemberId, vaultId, sourceRunId, bot4Phrase)

		if err := secondView.Compact(continuedAgentText, "Keep Dana's rehearsal decision."); err != nil {
			t.Fatalf("compact the phone run from the SDK: %v", err)
		}
		if err := phoneView.Prompt(continuedAgentText, bot4ManualPrompt); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, phoneAgent)
		mobileCalls := userBot4ModelCalls(t, "manual compaction", mobileModel, 4)
		userBot4Flush(ctx, t, phoneRecord)
		manualRun, manualCalls := userBot4Rebuild(ctx, t, witnessRecord, vaultId, continuedRunId, phoneId, bot4PhoneModel, 2)
		userBot4Compaction(t, manualRun, false, bot4ManualSummary)
		// the summary takes the place of the model's turns and keeps the person's words (DESIGN-COMPUTE §33.9, Q-INTENT-6)
		userBot4CallContains(t, manualCalls[len(manualCalls)-1], []string{bot4ManualSummary, bot4ContinuePrompt, bot4ManualPrompt},
			[]string{bot4FirstAnswer, bot4SecondAnswer, bot4ContinueReply})
		if mobileModel.Remaining() != 0 || !strings.Contains(userBot4LastModelMessage(mobileCalls[2]).Text(), "Keep Dana's rehearsal decision.") {
			t.Fatal("manual compaction did not take its own local model call with the person's instruction")
		}

		longRun, err := desktopHarness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-long-rehearsal", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer longRun.Close()
		showUserBotAgent(t, closing, "desktop", "the long conversation", longRun, bot4AutoSummary)
		compacted := make(chan *sidecar.HarnessEvent, 1)
		remove := longRun.Subscribe(func(event *sidecar.HarnessEvent) {
			if event.Type == sidecar.HarnessEventCompactionEnd {
				select {
				case compacted <- event:
				default:
				}
			}
		})
		defer remove()
		userBot4Prompt(ctx, t, longRun, longPrompt)
		userBot4Prompt(ctx, t, longRun, bot4LongTail)
		// The summary is prepared beside a turn and takes the older turns' place at the first turn that starts once it is
		// ready (DESIGN-COMPUTE §34.10). A turn that starts before then keeps its whole context, so Dana goes on asking.
		var event *sidecar.HarnessEvent
		nextCount := 0
		for event == nil && nextCount < bot4LongNextCount {
			nextCount += 1
			if err := desktopModel.Script(userBot4Turn(bot4DeskModel, bot4LongNext, bot4LongNextReply)); err != nil {
				t.Fatal(err)
			}
			userBot4Prompt(ctx, t, longRun, bot4LongNext)
			select {
			case event = <-compacted:
			default:
			}
		}
		if event == nil {
			t.Fatalf("the long run did not compact by itself in %d prompts past its window's threshold", nextCount)
		}
		var reason string
		if !event.Decode("reason", &reason) || reason != sidecar.HarnessCompactionThreshold || event.Field("result") == nil {
			t.Fatalf("the long run compacted for %q with %s, wanted the context window threshold and a summary: %s", reason,
				event.Field("result"), event.Field("errorMessage"))
		}
		userBot4Flush(ctx, t, desktopRecord)
		longRunId := longRun.Run().Id()
		longView, longCalls := userBot4Rebuild(ctx, t, witnessRecord, vaultId, longRunId, desktopId, bot4DeskModel, 2)
		userBot4Compaction(t, longView, true, bot4AutoSummary)
		userBot4CallContains(t, longCalls[0], []string{longPrompt}, nil)
		userBot4CallContains(t, longCalls[len(longCalls)-1], []string{bot4AutoSummary, bot4LongTail, bot4LongNext},
			[]string{longPrompt[:2*sidecar.DefaultHarnessSettings().PersonExcerptCharCount]})
		// the long log, the tail beside its summary in either order, and what Dana asked until the summary took its place
		summaryCount, desktopCalls := 0, desktopModel.Calls()
		for i, call := range desktopCalls {
			last := userBot4LastModelMessage(call)
			if call.Err != nil || last == nil {
				t.Fatalf("the desktop's model attempt %d failed: %v", i+1, call.Err)
			}
			if strings.Contains(last.Text(), bot4Summarize) {
				summaryCount += 1
			}
		}
		if desktopModel.Remaining() != 0 || summaryCount != 1 || len(desktopCalls) != 6+nextCount {
			t.Fatalf("threshold compaction did not take its own local model call: %d summaries in %d calls, %d prompts after the tail, %d turns left",
				summaryCount, len(desktopCalls), nextCount, desktopModel.Remaining())
		}
		qualification.checkVaultAt(ctx, t, world, bot4BeforeExport, phoneView, phoneRecord, longView, longCalls, bot4LongNextReply)
		userBot4Export(ctx, t, witnessRecord, desktopRecord.Reader(), desktopId, witnessId, longView, longPrompt)
		t.Log("an independent device verified the old and compacted request hashes and exported the full history")

		phoneAgent.Close()
		other.Close()
		userBot4Crash(ctx, t, phone, phoneId, witnessRecord, vaultId)
		showUserBotOutput(closing, "phone", "the sessions", userBot4Json(t, sizes), sourceRunId.String(), continuedRunId.String())
		plantUserBotWords(closing, map[string][]string{
			"a prompt": {bot4FirstPrompt, bot4ContinuePrompt, bot4ForkPrompt}, "an answer": {bot4SecondAnswer, bot4ContinueReply, bot4ForkReply},
			"a summary": {bot4ManualSummary, bot4AutoSummary},
		})
		const written = "answer in the signed runs"
		effects := closing.Effects()
		// two turns, two and the summary Dana asked for between them, and one
		for run, count := range map[sidecar.Id]int{sourceRunId: 2, continuedRunId: 3, fork.NewRunId: 1} {
			for index := range count {
				effects.Did(written, fmt.Sprintf("%s %d", run, index+1))
			}
		}
		effects.Read(written, func(ctx context.Context) ([]string, error) {
			runs := []string{}
			for _, run := range []sidecar.Id{sourceRunId, continuedRunId, fork.NewRunId} {
				view, err := witnessRecord.SessionReader().Open(ctx, vaultId, run)
				if err != nil {
					return nil, err
				}
				for index := range view.Calls {
					runs = append(runs, fmt.Sprintf("%s %d", run, index+1))
				}
			}
			return runs, nil
		})
		// an inbox for each conversation's agent: the desk's, the phone's two, the fork's, the long one's and the interrupted one's
		expectUserBotNetwork(closing, network, []string{longPrompt, bot4ContinuePrompt, bot4ForkPrompt, bot4ManualSummary, bot4AutoSummary},
			map[sidecar.Id]string{desktopId: "desktop", witnessId: "witness", phoneId: "phone"},
			"sidecar_admit by desktop", "repo_create(vault) by desktop", "repo_create(agents) by desktop", "repo_create(agent) by desktop",
			"sidecar_admit by desktop", "repo_create(agent) by phone", "repo_create(agent) by phone", "repo_create(agent) by desktop",
			"repo_create(agent) by desktop", "repo_create(agent) by phone")
		closing.finish(ctx, t)
		qualification.finish(t, world)
	})
}

// While the desktop has the conversation open, the phone's list names it as the one using it, the preview reads live and
// a continue is refused, so two harnesses never write one run.
func userBot4HeldByDesktop(ctx context.Context, t testing.TB, phone *sdk.SidecarHarness, spec *sidecar.SessionContinueSpec, desktopId sidecar.Id) {
	t.Helper()
	want := []string{"device:" + desktopId.String()}
	awaitPassiveVaultT3(t, ctx, "the desktop's claim in the phone's session list", func(context.Context) (bool, error) {
		sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return phone.Runs("{}") })
		at := slices.IndexFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool { return run.RunId == spec.RunId })
		if at < 0 {
			return false, errors.New("the phone's list lost the desktop's conversation")
		}
		run := sizes.Runs[at]
		if run.Open {
			return false, errors.New("the phone shows the desktop's conversation as its own open one")
		}
		return run.ClaimKnown && slices.Equal(run.ClaimedBy, want), nil
	})
	held := userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) { return phone.ContinuePlan(userBot4Json(t, spec)) })
	if !held.Live {
		t.Fatalf("the phone's preview does not show the desktop's open conversation as live: %+v", held)
	}
	if runId, err := phone.Continue(userBot4Json(t, spec)); runId != "" || !errors.Is(err, sidecar.ErrSessionContinueLive) {
		t.Fatalf("the phone continued a conversation the desktop has open: %q, %v", runId, err)
	}
}

const (
	bot4BeforeContinue = "desktop tip before continuation"
	bot4AfterFork      = "desktop fork before session listing"
	bot4BeforeExport   = "compacted desktop run before export"
)

// A scheduled hosted run of BOT-4: its mode, and the checkpoint its seed chose.
type userBot4Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	faults     int
	read       bool
	completed  bool
}

// The schedule the environment names, nil where it names none.
func userBot4QualificationFor(t testing.TB) *userBot4Qualification {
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
		t.Fatal("BOT-4 scheduling requires the hosted stack variant, explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{bot4BeforeContinue, bot4AfterFork, bot4BeforeExport}
	return &userBot4Qualification{
		seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1",
	}
}

// Checks a read on the enrolled phone against the witness's already verified run.
// The SDK preview opens fresh signed history without starting a new run or any model work.
func (qualification *userBot4Qualification) checkVaultAt(ctx context.Context, t testing.TB, world *World, checkpoint string,
	phone *sdk.SidecarHarness, record *sidecar.SidecarRecord, witnessed *sidecar.SessionRunView,
	witnessedCalls []*sidecar.SessionRebuilt, answer string,
) {
	t.Helper()
	if qualification == nil || checkpoint != qualification.checkpoint {
		return
	}
	evs := world.Block(WorldBlockEvs)
	if qualification.read || evs == nil || evs.RunCount() != 1 {
		t.Fatal("BOT-4 needs one selected read from the original private EVS run")
	}
	anchorId := userBot4AnswerNode(t, witnessed, answer)
	anchor, ok := witnessed.Node(anchorId)
	if !ok {
		t.Fatal("the witness did not hold the selected signed anchor")
	}
	spec := userBot4Json(t, &sidecar.SessionContinueSpec{
		RunId: witnessed.RunId, Act: sidecar.SessionContinueActFork, At: anchorId.String(), Model: bot4PhoneModel,
	})
	readPlan := func() (string, error) { return phone.ContinuePlan(spec) }
	checkSignedRead := func() {
		t.Helper()
		plan := userBot4Decode[sidecar.SessionContinuePlan](t, readPlan)
		if plan.RunId != witnessed.RunId || plan.Act != sidecar.SessionContinueActFork ||
			plan.NodeId != anchorId || plan.EntryId != anchor.EntryId || plan.WriterSidecarId != anchor.WriterSidecarId ||
			plan.Model != bot4PhoneModel || plan.PreviousModel != bot4DeskModel || plan.PreviousModelHere || plan.Cut {
			t.Fatalf("the enrolled phone did not preview the selected signed history at %s: %+v", checkpoint, plan)
		}
		view, calls := userBot4Rebuild(ctx, t, record, witnessed.LogId, witnessed.RunId, anchor.WriterSidecarId,
			bot4DeskModel, len(witnessedCalls))
		if len(calls) != len(witnessedCalls) {
			t.Fatalf("the enrolled phone read %d calls at %s, the witness verified %d", len(calls), checkpoint, len(witnessedCalls))
		}
		for i, call := range calls {
			if view.Calls[i].EntryId != witnessed.Calls[i].EntryId || call.RequestSha256 != witnessedCalls[i].RequestSha256 {
				t.Fatalf("the enrolled phone read a different signed call %d at %s", i+1, checkpoint)
			}
		}
	}
	checkSignedRead()
	if qualification.chaos {
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the private EVS block: %v", err)
		}
		plan, err := readPlan()
		var refusal *sidecar.RecordStreamRefusal
		if plan != "" || !errors.As(err, &refusal) || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE || refusal.Recorded {
			t.Fatalf("the enrolled phone did not see an empty preview with EVS unavailable at %s: %v", checkpoint, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("the private EVS block changed during the unavailable preview")
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the private EVS block on its existing stores: %v", err)
		}
		if evs.RunCount() != 2 {
			t.Fatal("the private EVS block did not start exactly one new run")
		}
		checkSignedRead()
		qualification.faults++
		t.Logf("BOT-4 %s saw EVS unavailable and recovered the same signed anchor and model calls", checkpoint)
	} else {
		t.Logf("BOT-4 %s verified the signed anchor and model calls", checkpoint)
	}
	qualification.read = true
}

// Ends the journey: the chosen read happened, and only its outage started evs again.
func (qualification *userBot4Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	if qualification == nil {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !qualification.read || qualification.faults != wantFaults ||
		evs == nil || evs.RunCount() != 1+wantFaults || gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("BOT-4 selected read completed=%t, verified EVS outages=%d, wanted %d and the original GKM run",
			qualification.read, qualification.faults, wantFaults)
	}
	qualification.completed = true
}

// Prints the line the runner takes as proof, after the fixture is cleaned up.
func (qualification *userBot4Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !qualification.completed {
		t.Fatal("BOT-4 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"BOT-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		qualification.seed, qualification.chaos, qualification.faults)
}

// The phone can request its own record stream only after the existing vault's late delivery has been checked.
func userBot4AwaitVaultGeneration(ctx context.Context, t testing.TB, phone *sidecar.Sidecar, phoneId, vaultId sidecar.Id, expected *sidecar.EvsRepoKey) {
	t.Helper()
	evs := phone.EvsClient()
	if evs == nil {
		t.Fatal("the admitted phone did not expose its verified EVS client")
	}
	repo := evs.Repo(vaultId)
	refName := sidecar.RecordStreamRefName(phoneId)
	generation := expected.Generation()
	settings := defaultWorldKeysSettings()
	waitCtx, cancel := context.WithTimeout(ctx, settings.GenerationTimeout)
	defer cancel()
	tick := time.NewTicker(settings.GenerationPollInterval)
	defer tick.Stop()
	for {
		// The verified client asks for the real wrap while deriving this writer's stream ref.
		_, err := repo.RefIdOf(waitCtx, refName)
		switch {
		case err == nil:
			if held := phone.GkmHeldKey(vaultId, generation); held != nil {
				if held.GroupId() != expected.GroupId() || !bytes.Equal(held.Commitment(), expected.Commitment()) {
					t.Fatalf("the phone's vault generation %d disagrees with the desktop's verified commitment", generation)
				}
				t.Logf("the phone opened the desktop vault's verified generation %d after approval", generation)
				return
			}
		case !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing):
			t.Fatalf("open the admitted phone's vault stream ref: %v", err)
		}
		select {
		case <-tick.C:
		case <-waitCtx.Done():
			t.Fatalf("wait for the desktop vault generation %d on the phone: %v (last ref lookup: %v)", generation, waitCtx.Err(), err)
		}
	}
}

// Supplies an available desktop model and a smaller model which also fits the phone.
func newUserBot4Model(t testing.TB, mobile bool, turns ...*computetest.ScriptedTurn) *computetest.ScriptedModel {
	t.Helper()
	return newUserBot4WindowModel(t, mobile, 0, turns...)
}

// The same with the phone's model holding window tokens; 0 keeps the scripted model's own.
func newUserBot4WindowModel(t testing.TB, mobile bool, window int64, turns ...*computetest.ScriptedTurn) *computetest.ScriptedModel {
	t.Helper()
	desktop, phone := computetest.ScriptedManifestModel(bot4DeskPart), computetest.ScriptedManifestModel(bot4PhonePart)
	desktop.MinMemoryByteCount = 8 * 1024 * 1024 * 1024
	if 0 < window {
		phone.ContextWindow = window
	}
	args := &computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{desktop, phone}, Turns: turns}
	if mobile {
		args.Device = &sidecar.InferDeviceCapabilities{
			Platform: "ios/arm64", Class: sidecar.InferDeviceClassPhone, MemoryByteCount: 4 * 1024 * 1024 * 1024,
		}
	}
	model, err := computetest.NewScriptedModel(args)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// Uses the native inference router with a deterministic local stream.
func userBot4Turn(model, prompt, reply string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: prompt},
		Text: []string{reply}, Usage: &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5}}
}

// Checks each local attempt so a retry cannot hide a failed or mismatched scripted turn.
func userBot4ModelCalls(t testing.TB, phase string, model *computetest.ScriptedModel, want int) []*computetest.ScriptedCall {
	t.Helper()
	return userBot4ModelCallsEnding(t, phase, model, make([]error, want)...)
}

// The same where the script itself ends some of the attempts: each ends as its place in ends says, nil for one that was
// answered whole.
func userBot4ModelCallsEnding(t testing.TB, phase string, model *computetest.ScriptedModel, ends ...error) []*computetest.ScriptedCall {
	t.Helper()
	calls := model.Calls()
	if len(calls) != len(ends) {
		t.Errorf("%s made %d model attempts, wanted %d, with %d scripted turns remaining", phase, len(calls), len(ends), model.Remaining())
	}
	for i, call := range calls {
		var end error
		if i < len(ends) {
			end = ends[i]
		}
		last := userBot4LastModelMessage(call)
		if !errors.Is(call.Err, end) || i != call.Turn || last == nil {
			var role sidecar.InferRole
			text := ""
			if last != nil {
				role, text = last.Role, last.Text()
			}
			t.Errorf("%s model attempt %d matched turn %d, last role %q, error %v, wanted %v, last message: %.2000s", phase, i+1, call.Turn, role, call.Err, end, text)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	return calls
}

// Reads an attempted call's last message for the phase's context assertion.
func userBot4LastModelMessage(call *computetest.ScriptedCall) *sidecar.InferMessage {
	if call.Request == nil || len(call.Request.Messages) == 0 {
		return nil
	}
	return call.Request.Messages[len(call.Request.Messages)-1]
}

// Opens the installed Harness on this device and binds the local engine.
func userBot4Harness(t testing.TB, core *sidecar.Sidecar, model *computetest.ScriptedModel) *sidecar.Harness {
	t.Helper()
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type == sidecar.HarnessEventAutoRetryStart {
			var attempt int
			event.Decode("attempt", &attempt)
			t.Errorf("native agent %s retried an inference, retry %d", event.Agent, attempt)
		}
	}))
	return harness
}

// Opens the app's normal mobile view of its native Harness.
func userBot4PhoneView(t testing.TB, app *sdk.Sidecar) *sdk.SidecarHarness {
	t.Helper()
	return userBot4PhoneViewIn(t, app, t.TempDir())
}

// The same view of an app that keeps its agents' files in directory, as a phone's does in its cache.
func userBot4PhoneViewIn(t testing.TB, app *sdk.Sidecar, directory string) *sdk.SidecarHarness {
	t.Helper()
	view, err := app.NewHarness(userBot4Json(t, map[string]any{"workspace_directory": directory, "mobile": true}))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// Looks up the native agent named by the SDK after opening a run.
func userBot4Agent(t testing.TB, harness *sidecar.Harness, text string) sidecar.HarnessAgent {
	t.Helper()
	id, err := sidecar.ParseId(text)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := harness.Agent(id)
	if !ok {
		t.Fatal("the SDK's agent did not open in the native Harness")
	}
	return agent
}

// Reads the device's own signed record projection.
func userBot4Record(t testing.TB, core *sidecar.Sidecar) *sidecar.SidecarRecord {
	t.Helper()
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Waits until the signed journaling triggered by the turn has finished.
func userBot4Idle(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for %s: %v", agent.Name(), err)
	}
}

// Starts and finishes one person's prompt on a native agent.
func userBot4Prompt(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, text string) {
	t.Helper()
	if err := agent.Prompt(ctx, text, nil); err != nil {
		t.Fatalf("prompt %s: %v", agent.Name(), err)
	}
	userBot4Idle(ctx, t, agent)
}

// Makes the final signed writes visible to the independent replica.
func userBot4Flush(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord) {
	t.Helper()
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("publish the session evidence to EVS: %v", err)
	}
}

// The independent reader prepares its own writer before one confirmed export.
// The desktop reads the disclosure from the vault after the export returns.
func userBot4Export(ctx context.Context, t testing.TB, witness *sidecar.SidecarRecord, desktop *sidecar.RecordReader,
	desktopId, witnessId sidecar.Id, run *sidecar.SessionRunView, original string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The session is already readable. Its export still needs a live writer
	// for the new disclosure, behind any earlier drafts on this device.
	if err := witness.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the witness's vault stream for the export disclosure: %v", err)
	}
	if err := flushCaseRecord(ctx, witness); err != nil {
		t.Fatalf("publish the witness's pending records before export: %v", err)
	}
	exported, err := witness.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: run.RunId, Confirmed: true})
	if err != nil || exported == nil {
		t.Fatalf("land the confirmed Pi export: %v", err)
	}
	if exported.ReceiptsOnly || exported.NodeCount != len(run.Nodes) || len(exported.Lines) != exported.NodeCount+1 ||
		exported.UnheldCount != 0 || exported.PrunedPartCount != 0 {
		t.Fatalf("the Pi export held %d of %d session nodes, %d lines, %d unheld, %d missing parts, receipts only %t",
			exported.NodeCount, len(run.Nodes), len(exported.Lines), exported.UnheldCount, exported.PrunedPartCount, exported.ReceiptsOnly)
	}
	var header struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
		Id      string `json:"id"`
	}
	if err := json.Unmarshal(exported.Lines[0], &header); err != nil || header.Type != "session" ||
		header.Version != sidecar.HarnessPiSessionVersion || header.Id != run.RunId.String() {
		t.Fatal("the Pi header did not name the exported run")
	}
	if exported.PiiCount != 0 {
		t.Fatalf("the synthetic history required %d unexpected PII replacements", exported.PiiCount)
	}
	// The long run has one writer, so its signed sequence gives the expected
	// order. Restore each entry with the parts the witness already verified.
	nodes := slices.Clone(run.Nodes)
	slices.SortFunc(nodes, func(a, b *sidecar.SessionReadNode) int { return cmp.Compare(a.Seq, b.Seq) })
	for i, node := range nodes {
		if node.WriterSidecarId != desktopId || node.State != sidecar.RecordEntryLive || node.Body == nil || node.Invalid != nil ||
			(i > 0 && node.Seq <= nodes[i-1].Seq) {
			t.Fatalf("signed history node %d is not a verified entry of the desktop sequence", i+1)
		}
		item := node
		if sameAs := node.Body.GetSameAs(); len(sameAs) != 0 {
			nodeId, err := sidecar.IdFromBytes(sameAs)
			if err != nil {
				t.Fatalf("signed history node %d has an invalid item reference", i+1)
			}
			var ok bool
			item, ok = run.Node(nodeId)
			if !ok || item.Body == nil || item.Invalid != nil || item.Seq >= node.Seq {
				t.Fatalf("signed history node %d does not reference a verified earlier item", i+1)
			}
		}
		restored, err := sidecar.SessionItemRestore(item.Body.GetItem(), item.Body.GetParts(), item.PartBytes)
		if err != nil || !bytes.Equal(exported.Lines[i+1], bytes.TrimSpace(restored)) {
			t.Fatalf("Pi entry %d differs from the restored signed history", i+1)
		}
	}
	text := bytes.Join(exported.Lines[1:], []byte("\n"))
	if !bytes.Contains(text, []byte(original)) || !bytes.Contains(text, []byte(bot4AutoSummary)) {
		t.Fatal("the Pi export did not retain the original pre-compaction input and the summary")
	}
	if err := desktop.Sync(ctx, run.LogId); err != nil {
		t.Fatalf("read the confirmed export disclosure on the desktop: %v", err)
	}
	disclosures, _ := desktop.EntriesOfKinds(run.LogId, 0, sidecar.RecordKindDisclosure)
	count := 0
	for _, entry := range disclosures {
		header := entry.Header.Header
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || !bytes.Equal(header.GetWriterSidecarId(), witnessId.Bytes()) {
			continue
		}
		body := &protocol.DisclosureBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("read the witness's signed disclosure: %v", err)
		}
		if body.GetAct() == sidecar.RecordDisclosureActExport && body.GetFormat() == uint32(sidecar.RecordExportFormatPi) &&
			body.GetBodies() && bytes.Equal(body.GetRunId(), run.RunId.Bytes()) && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceApprover {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the desktop verified %d signed Pi export disclosures for the run, want one", count)
	}
}

// Checks the new run's saved trust and handling marks.
func userBot4Inherited(t testing.TB, core *sidecar.Sidecar, agent sidecar.HarnessAgent) {
	t.Helper()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	file, err := runs.Get(agent.Run().Id())
	if err != nil || !file.Tainted || !slices.Contains(file.TaintReasons, sidecar.RunTaintInherited) || !slices.Contains(file.Marks, "private") {
		t.Fatalf("the continuation did not persist its inherited taint and private mark: %v", err)
	}
}

// Opens every call and verifies its signed, exact context hash through the product renderer.
func userBot4Rebuild(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId, writerId sidecar.Id,
	model string, wantCalls int) (*sidecar.SessionRunView, []*sidecar.SessionRebuilt) {
	t.Helper()
	reader := record.SessionReader()
	view, err := reader.Open(ctx, vaultId, runId)
	if err != nil {
		t.Fatalf("open the signed run: %v", err)
	}
	if len(view.Calls) < wantCalls {
		t.Fatalf("the signed run has %d model calls, wanted at least %d", len(view.Calls), wantCalls)
	}
	rebuiltCalls := make([]*sidecar.SessionRebuilt, 0, len(view.Calls))
	for i, call := range view.Calls {
		entry, ok := record.Reader().Entry(vaultId, call.EntryId)
		if !ok || len(entry.SignedBytes) == 0 || entry.State != sidecar.RecordEntryLive || call.WriterSidecarId != writerId ||
			call.Body == nil || call.Body.GetModel() != model || call.Body.GetRoute() != sidecar.RecordModelCallRouteLocal {
			t.Fatalf("call %d has no verified local model receipt from its device", i+1)
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call,
			// as ur harness show reads it: a conversation may go on from the last checked entry of one that nobody
			// checked to its end
			OtherRun: func(ctx context.Context, parentId sidecar.Id) (*sidecar.SessionRunView, error) {
				return reader.OpenChecked(ctx, vaultId, parentId)
			}})
		if err != nil {
			t.Fatalf("rebuild call %d: %v", i+1, err)
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil ||
			!bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
			why := []string{rebuilt.Why}
			for _, node := range rebuilt.Path {
				if node.Check != sidecar.SessionCheckVerified {
					why = append(why, node.NodeId.String()+": "+node.Why)
				}
			}
			for _, node := range view.Nodes {
				for _, part := range node.Body.GetParts() {
					if part.GetOmitted() {
						why = append(why, fmt.Sprintf("a node of type %d omits %s, %d bytes", node.Body.GetType(), part.GetPointer(), part.GetSize()))
					}
				}
			}
			t.Fatalf("call %d by %s rebuilt as %s, exact=%t, fault=%q, over %d nodes: %q", i+1, rebuilt.Renderer, rebuilt.Check, rebuilt.Exact,
				rebuilt.Fault, len(rebuilt.Path), why)
		}
		rebuiltCalls = append(rebuiltCalls, rebuilt)
	}
	return view, rebuiltCalls
}

// Checks actual rendered conversation text and omissions after a fork or compaction.
func userBot4CallContains(t testing.TB, call *sidecar.SessionRebuilt, wanted, omitted []string) {
	t.Helper()
	text := strings.Builder{}
	for _, message := range call.Request.Messages {
		text.WriteString(message.Text())
		text.WriteByte('\n')
	}
	for _, message := range wanted {
		if !strings.Contains(text.String(), message) {
			t.Fatalf("the signed request lost %.200q", message)
		}
	}
	for _, message := range omitted {
		if strings.Contains(text.String(), message) {
			t.Fatalf("the signed request included %.200q, which is outside the selected conversation context", message)
		}
	}
}

// The app's session search finds the one conversation phrase was said in, and names each run whose text this device has
// not read. Once it reads them the search covers them too.
func userBot4Search(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, record *sidecar.SidecarRecord,
	networkId, memberId, vaultId, wantId sidecar.Id, phrase string) {
	t.Helper()
	search := func() *sidecar.SessionSearchIncomplete {
		t.Helper()
		var found *sidecar.SessionSearchResult
		// a search during a sync answers at once that the history is unavailable, and the phone may still be taking in what
		// the desktop just wrote
		awaitPassiveVaultT3(t, ctx, "the phone to finish reading the vault", func(context.Context) (bool, error) {
			found = userBot4Decode[sidecar.SessionSearchResult](t, func() (string, error) {
				return view.SearchRunsForMember(networkId.String(), memberId.String(), userBot4Json(t, map[string]string{"query": phrase}))
			})
			return found.Incomplete == nil || !found.Incomplete.HistoryUnavailable || found.Incomplete.StoppedEarly, nil
		})
		runIds := []sidecar.Id{}
		for _, run := range found.Runs {
			runIds = append(runIds, run.RunId)
		}
		missed := found.Incomplete
		if missed == nil {
			missed = &sidecar.SessionSearchIncomplete{}
		}
		if !slices.Equal(runIds, []sidecar.Id{wantId}) || missed.StoppedEarly || missed.HistoryUnavailable ||
			slices.Contains(missed.NotSearched, wantId) {
			t.Fatalf("the phrase found runs %v, wanted the one conversation %s: %+v", runIds, wantId, missed)
		}
		return missed
	}
	// opening a run syncs the vault too, so it can bring in a run another device just wrote, whose text the phone has yet to
	// read: the next search names that one instead. A run once opened is held whole, and no search may leave it out again
	openedIds := map[sidecar.Id]bool{}
	for missed := search(); len(missed.NotSearched) != 0; missed = search() {
		for _, unreadId := range missed.NotSearched {
			if openedIds[unreadId] {
				t.Fatalf("the search still leaves out the run %s, which the device has read: %+v", unreadId, missed)
			}
			if _, err := record.SessionReader().Open(ctx, vaultId, unreadId); err != nil {
				t.Fatalf("read the run %s the search named: %v", unreadId, err)
			}
			openedIds[unreadId] = true
		}
	}
}

// Uses the exact verified assistant node as a continue or fork anchor.
func userBot4AnswerNode(t testing.TB, view *sidecar.SessionRunView, text string) sidecar.Id {
	t.Helper()
	for _, node := range view.Nodes {
		if node.Invalid != nil || node.Body == nil || node.State != sidecar.RecordEntryLive {
			continue
		}
		entry := &sidecar.HarnessPiEntry{}
		if json.Unmarshal(node.Body.GetItem(), entry) != nil {
			continue
		}
		if answer := entry.Message(); answer != nil && answer.Role() == sidecar.HarnessPiRoleAssistant && answer.Text() == text {
			if id, ok := node.NodeId(); ok {
				return id
			}
		}
	}
	t.Fatal("the signed conversation omitted the requested assistant node")
	return sidecar.Id{}
}

// The branch has one cross-run edge pointing at the selected signed node.
func userBot4Parent(t testing.TB, view *sidecar.SessionRunView, parentRunId, parentNodeId sidecar.Id) {
	t.Helper()
	edges := 0
	for _, node := range view.Nodes {
		if len(node.Body.GetParentRunId()) != 0 {
			if node.Invalid != nil || !bytes.Equal(node.Body.GetParentRunId(), parentRunId[:]) ||
				!bytes.Equal(node.Body.GetParentNodeId(), parentNodeId[:]) {
				t.Fatal("the new run linked to a different source")
			}
			edges++
		}
	}
	if edges != 1 {
		t.Fatalf("the new run has %d cross-run edges", edges)
	}
}

// The signed node that keeps a compaction's summary, the older nodes staying readable. A run's own compaction appends
// it as a message on a branch of the record, and one on a context taken over from another run writes Pi's compaction
// entry, since no branch hangs from another run's nodes.
func userBot4Compaction(t testing.TB, view *sidecar.SessionRunView, branched bool, summary string) {
	t.Helper()
	nodeType, mark := sidecar.SessionNodeCompaction, `"type":"compaction"`
	if branched {
		nodeType, mark = sidecar.SessionNodeCustomMessage, `"customType":"ur-harness-compaction-summary"`
	}
	kept := []string{}
	for _, node := range view.Nodes {
		if node.Invalid != nil || node.State != sidecar.RecordEntryLive {
			continue
		}
		item := node.Body.GetItem()
		if !bytes.Contains(item, []byte(summary)) {
			continue
		}
		if node.Body.GetType() == uint32(nodeType) && bytes.Contains(item, []byte(mark)) {
			return
		}
		kept = append(kept, fmt.Sprintf("type %d: %.300s", node.Body.GetType(), item))
	}
	t.Fatalf("the verified record has no signed %s node with the model's summary, which these hold: %q", mark, kept)
}

// Translates an ordinary SDK request to its JSON form.
func userBot4Json(t testing.TB, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Decodes the public phone view's actual response.
func userBot4Decode[T any](t testing.TB, call func() (string, error)) *T {
	t.Helper()
	raw, err := call()
	if err != nil {
		t.Fatal(err)
	}
	out := new(T)
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The child moves only the fixture's platform keystore and app directory.
// Enrollment, the open-run registry and session nodes remain production data.
type userBot4CrashInput struct {
	ApiUrl      string
	PlatformUrl string
	StateDir    string
	KeyValues   map[string]string
	ReceiptPath string
	// where the app keeps its agents' files
	WorkspaceDir string
	VaultId      sidecar.Id
	PhoneId      sidecar.Id
}

// The abrupt exit receipt names the committed run and preserves platform keys
// a fresh SDK instance may have updated while opening its existing state.
type userBot4CrashReceipt struct {
	RunId     sidecar.Id
	AgentId   sidecar.Id
	KeyValues map[string]string
}

// Stops the fixture app between two turns, then waits for the native open-run
// loader on the restarted app to restore the same agent and run.
func userBot4Crash(ctx context.Context, t testing.TB, phone *userSdkPhone, phoneId sidecar.Id, witness *sidecar.SidecarRecord, vaultId sidecar.Id) {
	t.Helper()
	if err := phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the app before reopening it in the interruption fixture: %v", err)
	}
	phone.app = nil
	input := userBot4CrashInput{
		ApiUrl: phone.space.GetConfiguredApiUrl(), PlatformUrl: phone.space.GetConfiguredPlatformUrl(),
		StateDir: phone.settings.StateDir, KeyValues: userBot4PlatformKeys(phone.keyStore),
		ReceiptPath: filepath.Join(t.TempDir(), "restart-receipt.json"), WorkspaceDir: t.TempDir(), VaultId: vaultId, PhoneId: phoneId,
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	command := exec.CommandContext(childCtx, executable, "-test.run=^TestE2eUserBot4$", "-test.timeout=55s")
	command.Env = append(os.Environ(), bot4CrashChildEnv+"="+strconv.Itoa(os.Getpid()))
	command.Stdin = strings.NewReader(userBot4Json(t, &input))
	output, err := command.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != bot4CrashExitCode {
		t.Fatalf("the fixture app did not reach its abrupt exit after the committed turn: %v\n%s", err, output)
	}
	data, err := os.ReadFile(input.ReceiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var receipt userBot4CrashReceipt
	if err := json.Unmarshal(data, &receipt); err != nil || receipt.AgentId == (sidecar.Id{}) || receipt.RunId == (sidecar.Id{}) || len(receipt.KeyValues) == 0 {
		t.Fatal("the interruption receipt did not name the saved native run")
	}
	if err := os.Remove(input.ReceiptPath); err != nil {
		t.Fatal(err)
	}
	_, before := userBot4Rebuild(ctx, t, witness, vaultId, receipt.RunId, phoneId, bot4PhoneModel, 1)
	userBot4CallContains(t, before[0], []string{bot4CrashPrompt}, nil)
	// the killed app could not remove its agent's folder, which is in the phone's own state and holds nothing of Dana's
	left, err := userOneWorkspace(filepath.Join(input.StateDir, "workspaces"))
	if err != nil {
		t.Fatalf("the killed app's folders: %v", err)
	}
	if entries, err := os.ReadDir(left); err != nil || len(entries) != 0 {
		t.Fatalf("the killed app's agent left %v in its folder: %v", entries, err)
	}

	phone.keyStore = &s12SdkKeyStore{values: receipt.KeyValues}
	phone.app = openUserSdkApp(t, phone)
	userBot4AwaitReopened(ctx, t, phone.app, phoneId)
	reopenedCore := phone.app.Core()
	record := userBot4Record(t, reopenedCore)
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	engine := newUserBot4Model(t, true, userBot4Turn(bot4PhoneModel, bot4ReopenPrompt, "It opens before lunch."))
	harness := userBot4Harness(t, reopenedCore, engine)
	view := userBot4PhoneViewIn(t, phone.app, input.WorkspaceDir)
	// the killed app could not release its session, so its claim stands for the rest of its term before the app that
	// follows takes the run up
	wait, stop := context.WithTimeout(ctx, sidecar.DefaultHarnessSettings().SessionClaimDuration+35*time.Second)
	defer stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	var agent sidecar.HarnessAgent
	for {
		if reopened, ok := harness.Agent(receipt.AgentId); ok {
			agent = reopened
			break
		}
		select {
		case <-poll.C:
		case <-wait.Done():
			t.Fatalf("the Harness did not reopen its saved agent after the fixture stop: %v", wait.Err())
		}
	}
	defer agent.Close()
	if agent.Run().Id() != receipt.RunId || agent.Name() != "dana-interrupted" {
		t.Fatal("the reopened agent changed its original run or name")
	}
	runs, err := reopenedCore.Runs()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := runs.Get(receipt.RunId)
	if err != nil || !slices.Contains(saved.Gaps, sidecar.RecordCoverageGapDowntime) ||
		!saved.Tainted || !slices.Contains(saved.Marks, "private") {
		t.Fatalf("the reopened run lost its downtime, taint or private mark: %v", err)
	}
	if err := view.Prompt(receipt.AgentId.String(), bot4ReopenPrompt); err != nil {
		t.Fatal(err)
	}
	userBot4Idle(ctx, t, agent)
	userBot4ModelCalls(t, "reopened phone session", engine, 1)
	userBot4Flush(ctx, t, record)
	_, after := userBot4Rebuild(ctx, t, witness, vaultId, receipt.RunId, phoneId, bot4PhoneModel, 2)
	if len(before) != 1 || len(after) != 2 || before[0].RequestSha256 != after[0].RequestSha256 || engine.Remaining() != 0 {
		t.Fatal("reopening did not retain the original call hash and append exactly one call")
	}
	userBot4CallContains(t, after[1], []string{bot4CrashPrompt, bot4CrashAnswer, bot4ReopenPrompt}, nil)
	t.Log("after an abrupt app exit, the restarted phone kept both signed contexts, the original run, and its downtime mark")
}

// Runs an already enrolled SDK process in the parent's loopback namespace, then
// exits before a graceful close could remove its open-run registry entry.
func runUserBot4CrashChild(t *testing.T) {
	var input userBot4CrashInput
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		t.Fatal("the interruption fixture could not read the local app state")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	sdk.SetExtenderNetworkClientEnabled(false)
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(ctx, input.ApiUrl, input.PlatformUrl, dial)
	defer space.Close()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = input.StateDir
	settings.Components.Add(sdk.SidecarComponentEvs)
	keys := &s12SdkKeyStore{values: input.KeyValues}
	phone := &userSdkPhone{space: space, settings: settings, keyStore: keys}
	model := newUserBot4Model(t, true, userBot4Turn(bot4PhoneModel, bot4CrashPrompt, bot4CrashAnswer))
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	app := openUserSdkApp(t, phone)
	defer app.Close()
	userBot4AwaitReopened(ctx, t, app, input.PhoneId)
	core := app.Core()
	record := userBot4Record(t, core)
	if vaultId, err := record.SessionReader().VaultId(); err != nil || vaultId != input.VaultId {
		t.Fatalf("the interruption fixture did not reopen the enrolled vault: %v", err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	harness := userBot4Harness(t, core, model)
	view := userBot4PhoneViewIn(t, app, input.WorkspaceDir)
	agentId, err := view.NewAgent(userBot4Json(t, map[string]string{"name": "dana-interrupted", "model": bot4PhoneModel}))
	if err != nil {
		t.Fatal(err)
	}
	agent := userBot4Agent(t, harness, agentId)
	if err := agent.Run().Mark(ctx, sidecar.HarnessMarkPrivate); err != nil {
		t.Fatal(err)
	}
	if err := agent.PromptAs(ctx, sidecar.HarnessUnknownOrigin("outside rehearsal note"), bot4CrashPrompt, nil); err != nil {
		t.Fatal(err)
	}
	userBot4Idle(ctx, t, agent)
	userBot4ModelCalls(t, "interrupted phone session", model, 1)
	userBot4Flush(ctx, t, record)
	if model.Remaining() != 0 {
		t.Fatal("the interrupted process had no committed model turn")
	}
	receipt := userBot4CrashReceipt{RunId: agent.Run().Id(), AgentId: agent.Id(), KeyValues: userBot4PlatformKeys(keys)}
	file, err := os.OpenFile(input.ReceiptPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal("create the interruption receipt in the private fixture directory")
	}
	writeErr := json.NewEncoder(file).Encode(&receipt)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatal("write and close the interruption receipt")
	}
	os.Exit(bot4CrashExitCode)
}

// The app must be online with its existing identity before using its native Harness.
func userBot4AwaitReopened(ctx context.Context, t testing.TB, app *sdk.Sidecar, phoneId sidecar.Id) {
	t.Helper()
	userBot4AwaitReopenedAs(ctx, t, app, phoneId, sidecar.SidecarStateOnline)
}

// The app is up with its existing identity and signed authority, in the state
// its network lets it reach.
func userBot4AwaitReopenedAs(ctx context.Context, t testing.TB, app *sdk.Sidecar, phoneId sidecar.Id, state sidecar.SidecarState) {
	t.Helper()
	s12SdkResult(ctx, t, "unlock the reopened phone", func(callback sdk.SidecarResultCallback) { app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, app, state, "")
	core := app.Core()
	if identity := core.Identity(); identity == nil || identity.SidecarId != phoneId {
		t.Fatal("the restarted app did not retain the enrolled phone identity")
	}
	if follower := core.ConfigFollower(); follower == nil {
		t.Fatal("the restarted phone has no verified config follower")
	} else if _, err := follower.WaitStanding(ctx); err != nil {
		t.Fatalf("wait for the restarted phone's signed authority: %v", err)
	}
}

// Clones the test platform's key storage for the app's private process handoff.
func userBot4PlatformKeys(store *s12SdkKeyStore) map[string]string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return maps.Clone(store.values)
}
