//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	botHiringLead            = "lead"
	botHiringReader          = "field-reader"
	botHiringDirect          = "direct-reviewer"
	botHiringTee             = "tee-reviewer"
	botHiringNight           = "night-reviewer"
	botHiringModelsList      = "models_list"
	botHiringPageHost        = "site.example"
	botHiringPagePath        = "/bot-two-field-note"
	botHiringPageText        = "The north studio is available on Thursday."
	botHiringReaderAnswer    = "The field note says Thursday."
	botHiringRepeatedAnswer  = "The note still says Thursday."
	botHiringTeeInstructions = "Verify the studio date against the fixture."
	botHiringTeeAnswer       = "The studio date stands."
	botHiringCombinedAnswer  = "The reviewers agree that Thursday is available."
	botHiringAskedAnswer     = "I asked Dana to acknowledge the direct provider."
	botHiringReadyAnswer     = "The direct reviewer is ready."
	botHiringHeardAnswer     = "The field reader found Thursday."
	botHiringAfterCharge     = "after the direct child's charge"
	botHiringAfterCombined   = "after the combined answer"
	// the direct reviewer's window, whose quarter holds a child's one tool and what the strong harness teaches, and whose
	// whole costs less than the reserve
	botHiringDirectWindow = 2400
	// the TEE reviewer's window and longest answer, and what its one call reads and writes there
	botHiringTeeWindow       = 8192
	botHiringTeeOutput       = 512
	botHiringTeeInputTokens  = 1000
	botHiringTeeOutputTokens = 200
	// what a token costs at the TEE seller, read or written
	botHiringTeeTokenNanoUsd = 1000
	// the lead's day and run budgets, which its children's calls spend too: more than the worst case of the TEE reviewer's
	// call, the dearest, after what the direct reviewer's cost
	botHiringBudgetNanoUsd = 4 * directFixtureReserve
	// one local model call of a child, the host's queue before it included
	botHiringTurnTimeout = time.Minute
)

// The lead and three children complete the private assignment. Dana's phone
// independently opens the signed results and the model's combined answer.
func TestE2eUserBot2(t *testing.T) {
	schedule := readUserBotSchedule(t, "BOT-2", []string{"default"}, []string{botHiringAfterCharge, botHiringAfterCombined})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-2", nil)
	closing.leaveOut("the case reads the lead's and each child's signed run on Dana's phone, call by call (checkBotHiringSignedOutcome)", sidecartest.CaseCheckRecord)
	testUserBotHiring(t, true, schedule, closing)
}

// The native lead and its children use the real tool loop, vault, model policy, paid balance and page tool, and the
// device's own attested path to the TEE seller. The sellers and the page's site are fakes. The case books the direct
// seller's receipt itself, where the laptop would send it.
func TestE2eUserBot2HostedHiring(t *testing.T) {
	schedule := readUserBotSchedule(t, "BOT-2", []string{"default"}, []string{botHiringAfterCharge, botHiringAfterCombined})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-2", nil)
	closing.leaveOut("TestE2eUserBot2 reads the same runs back from Dana's signed record", sidecartest.CaseCheckRecord)
	testUserBotHiring(t, false, schedule, closing)
}

// BOT-2's journey. verifyRecord also reads its runs back from the signed record; schedule is nil outside one.
func testUserBotHiring(t *testing.T, verifyRecord bool, schedule *userBotSchedule, closing *caseClose) {
	t.Helper()
	requireUserSdkFixture(t)
	closing.leaveOut("the case settles each paid call to the nano-USD, on the ledger and on Dana's own charge (checkBotHiringCharge, checkBotHiringTeeCharge)", sidecartest.CaseCheckMoney)
	childRead, childRepeat := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer childRead.Release()
	defer childRepeat.Release()
	script := newBotHiringScript(t, childRead, childRepeat)
	sidecar.UseInferReleaseManifestForTest(t, script.Manifest())
	e2eTestEnv().Run(t, func(t testing.TB) {
		public := newUserPublicNet(t, nil)
		public.addSite(botHiringPageHost, netip.MustParseAddr("203.0.113.90"), map[string]*computetest.FakeWebPage{
			botHiringPagePath: userTool2Page(`<!doctype html><html lang="en"><title>Field note</title><p>` + botHiringPageText + `</p></html>`),
		})
		// a device finds its exits through an api it can dial, which the SDK's world has
		hosted, space := newUserSdkWorld(t, public.configureWorld, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") }, closing.join)
		defer hosted.Close()
		defer space.Close()
		ledgerWorld := attachComputeLedgerWorld(t, hosted)
		if err := ledgerWorld.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := ledgerWorld.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		public.start(ctx, ledgerWorld.World)
		defer public.close()
		public.expectWindowEnds(closing, 4)
		teeSettings := defaultTeeComputeWorldSettings()
		teeSettings.ContextWindow, teeSettings.MaxOutput = botHiringTeeWindow, botHiringTeeOutput
		teeSettings.InputMicroUsdPerMillion, teeSettings.OutputMicroUsdPerMillion = botHiringTeeTokenNanoUsd*1000, botHiringTeeTokenNanoUsd*1000
		teeSettings.CatalogModel = func(row *protocol.InferCatalogModel) { row.Tools = true }
		teeSettings.FundingNanoUsd = directFixtureFunding
		// the case saves Dana's policy itself, a floor at a time
		teeSettings.AclPolicy = ""
		teeSettings.Direct = &directComputeExtension{
			provider: func(args *computetest.FakeInferenceProviderArgs) {
				for _, model := range args.Models {
					if model.ModelId == directFixtureModelPart {
						model.ContextWindow = botHiringDirectWindow
					}
				}
			},
			catalog: func(model *protocol.InferCatalogModel) {
				if model.Model == directFixtureModelPart {
					model.ContextWindow = botHiringDirectWindow
				}
			},
		}
		world := newTeeComputeWorld(t, ctx, ledgerWorld, teeSettings)
		t.Cleanup(func() {
			if t.Failed() {
				world.logCalls()
			}
		})
		callers := world.addTeeCallers(ctx, "dana-bot-hiring", 2)
		laptop, phone := callers[0], callers[1]
		running, infer := laptop.device.Sidecar(), laptop.EnrolledDirectInferTest
		if err := errors.Join(infer.InstallOnDevice(), phone.InstallOnDevice(), running.SetInferLocalEngine(script)); err != nil {
			t.Fatalf("install the enrolled local, direct and TEE router: %v", err)
		}
		public.awaitPolicy(ctx, running)

		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(laptop.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		if verifyRecord {
			if err := record.PrepareDirectWrites(ctx); err != nil {
				t.Fatalf("prepare the laptop's signed run stream: %v", err)
			}
		}
		agents, err := running.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		person, err := agents.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("register Dana's agent index: %v", err)
		}
		networks := world.Networks()
		network := networks[len(networks)-1]
		awaitWorldRepoKeys(t, ctx, world.World, network, person.AgentsRepoId)
		turnOffUserBotReview(ctx, t, running)
		harness, trace := newBotHiringHarness(t, running, infer, record)
		defer harness.Close()
		budgetId := sidecar.NewId()
		lead, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: botHiringLead, Model: computetest.ScriptedModelDefaultName,
			Tools:  []string{botHiringModelsList, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentPrompt, sidecar.HarnessToolAgentWait, sidecar.HarnessToolAgentStop},
			Budget: &sidecar.HarnessBudget{Id: budgetId, DayNanoUsd: botHiringBudgetNanoUsd, RunNanoUsd: botHiringBudgetNanoUsd},
		})
		if err != nil {
			t.Fatal(err)
		}
		badges := &botHiringBadges{}
		defer lead.Subscribe(badges.observe)()
		budgetIdentity := running.Identity()
		setFloor := func(floor sidecar.ComputeLabel) {
			t.Helper()
			source := fmt.Sprintf(`{"compute":{"assurance_floor":%q,"providers":["chutes","engy"],"anonymous_eu":true}}`, floor)
			if _, err := world.SaveAclPolicy(ctx, network, laptop.device, source); err != nil {
				t.Fatalf("save Dana's signed network model floor %q: %v", floor, err)
			}
		}
		prompt := func(text string) {
			t.Helper()
			if err := lead.Prompt(ctx, text, nil); err != nil {
				t.Fatal(err)
			}
		}
		idle := func() {
			t.Helper()
			if err := lead.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}

		setFloor(sidecar.ComputeLabelAp)
		prompt("Check the hiring rules.")
		idle()
		trace.requireTool(t, "list-models", false, computetest.ScriptedModelDefaultName, teeWorldModel)
		trace.requireTool(t, "floor-refused", true, sidecar.HarnessLaunchModelRefused, userPolicyFloorText)
		trace.requireTool(t, "budget-refused", true, sidecar.HarnessLaunchBudgetLimit)
		if len(harness.Agents()) != 1 || len(world.provider.Calls()) != 0 {
			t.Fatal("the floor or excess budget started a child")
		}

		setFloor(sidecar.ComputeLabelNone)
		prompt("Try the direct reviewer unattended.")
		idle()
		trace.requireTool(t, "unattended", true, sidecar.HarnessLaunchDisclosureRequired)
		if len(harness.Agents()) != 1 || len(harness.UiBroker().Pending(lead.Run().Id())) != 0 ||
			len(trace.uiEvents) != 0 || world.authorizeCount.Load() != 0 {
			t.Fatal("the unattended launch created a child, displayed a prompt or reached broker admission")
		}

		// a run of Dana's on that model, with nobody there to ask, stops with the disclosure as its reason
		alone, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: botHiringNight, Model: directFixtureModel, Tools: []string{sidecar.HarnessToolAgentWait},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := alone.Prompt(ctx, "Check the studio's opening day tonight.", nil); err != nil {
			t.Fatal(err)
		}
		if err := alone.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		trace.requireStopped(t, alone, sidecar.HarnessStopDisclosureRequired, "disclosure "+directFixtureDisclosure+" version 1")
		if len(harness.UiBroker().Pending(alone.Run().Id())) != 0 || len(trace.uiEvents) != 0 || world.authorizeCount.Load() != 0 {
			t.Fatal("the unattended run asked somebody or reached broker admission")
		}
		alone.Close()

		detach := harness.UiBroker().AttachPerson(lead.Run().Id())
		defer detach()
		prompt("I am here to hire the direct reviewer.")
		// the launch waits for her while the lead goes on (DESIGN-COMPUTE §34.6)
		select {
		case event := <-trace.uiEvents:
			request := event.UiRequest()
			if event.Agent != lead.Id().String() || request == nil || request.Method != sidecar.HarnessUiDisclosure ||
				request.DisclosureId != directFixtureDisclosure || request.DisclosureVersion != 1 {
				t.Fatalf("the unacknowledged launch did not ask in the lead's run: %+v", request)
			}
		case <-ctx.Done():
			t.Fatalf("wait for the launch disclosure: %v", ctx.Err())
		}
		idle()
		trace.requireTool(t, "direct-launch", false, "This hasn't happened yet.", directFixtureDisclosure)
		trace.requireAnswer(t, lead, botHiringAskedAnswer)
		if requests := harness.UiBroker().Pending(lead.Run().Id()); len(requests) != 1 || len(harness.Agents()) != 1 ||
			world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("the direct reviewer started before Dana acknowledged the disclosure")
		}
		acknowledgeBotHiring(ctx, t, phone.device.Sidecar())
		awaitPassiveVaultT3(t, ctx, "the lead to hear that the direct reviewer started", func(context.Context) (bool, error) {
			return trace.answered(lead, botHiringReadyAnswer), nil
		})
		idle()
		detach()
		if ended := trace.resumed("direct-launch"); len(ended) != 1 || ended[0].Outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the acknowledged launch ended %d times, not once as run: %q", len(ended), trace.told(lead, "direct-launch"))
		}
		direct := trace.child(t, harness, lead, botHiringDirect)
		phoneAgents := userBotAgentsClient(t, phone.device)
		card, err := phoneAgents.Card(ctx, sidecar.AgentName(botHiringDirect))
		if err != nil || card == nil || card.Card == nil || card.Card.AgentId == (sidecar.Id{}) || card.Card.AgentId == direct.Id() {
			t.Fatalf("Dana's phone did not verify the direct child's separate registered ID: %v", err)
		}
		billingAgentId := card.Card.AgentId
		world.ledger.setBudget(budgetIdentity.NetworkId, &computemodel.ComputeBudgetLine{
			SubjectId: billingAgentId, Budget: computemodel.ComputeBudgetAgent,
			Period: computemodel.ComputeBudgetPeriodDay, CapNanoUsd: directFixtureReserve,
		})

		world.provider.Script(directFixtureTurn())
		prompt("Dispatch the direct reviewer and the field reader.")
		idle()
		trace.requireTool(t, "direct-wait", false, directFixtureAnswer)
		reader := trace.child(t, harness, lead, botHiringReader)
		awaitBotHiringTurn(ctx, t, childRead, script, trace, "the reader's first turn")
		if reader.Run().Tainted() || lead.Run().Tainted() || len(botHiringPageReads(public)) != 0 {
			t.Fatal("a run was tainted before the reader opened the page")
		}
		childRead.Release()
		// the reader's answer comes to the lead by itself (DESIGN-COMPUTE §34.8)
		awaitPassiveVaultT3(t, ctx, "the reader's answer to reach the lead", func(context.Context) (bool, error) {
			return trace.answered(lead, botHiringHeardAnswer), nil
		})
		idle()
		trace.requireTool(t, "field-fetch", false, botHiringPageText)
		if !reader.Run().Tainted() || !lead.Run().Tainted() || len(botHiringPageReads(public)) != 1 {
			t.Fatal("the page did not taint its reader, or the reader's answer the lead")
		}
		showUserBotOutput(closing, "phone", "the direct reviewer's charge",
			checkBotHiringCharge(t, ctx, world.directComputeWorld, laptop, phone, direct, trace, budgetId, billingAgentId), botHiringDirect)
		// the phone reads the direct child's signed card afresh
		phoneReads := func(ctx context.Context) (string, error) {
			card, err := phoneAgents.Card(ctx, sidecar.AgentName(botHiringDirect))
			if err != nil {
				return "", err
			}
			if _, err := phone.device.Sidecar().EvsClient().Repo(person.AgentsRepoId).List(ctx, &sidecar.EvsReadArgs{Fresh: true}); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s %s", card.Card.AgentId, card.WriterSidecarId), nil
		}
		schedule.at(ctx, t, world.World, botHiringAfterCharge, phoneReads)

		if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: botHiringTeeAnswer,
			Usage: &computetest.FakeInferenceUsage{InputTokens: botHiringTeeInputTokens, OutputTokens: botHiringTeeOutputTokens}}); err != nil {
			t.Fatal(err)
		}
		prompt("Combine the field note with a TEE review.")
		idle()
		trace.requireTool(t, "reader-wait", false, botHiringReaderAnswer)
		trace.requireTool(t, "tee-wait", false, botHiringTeeAnswer)
		tee := trace.child(t, harness, lead, botHiringTee)
		if !lead.Run().Tainted() || !tee.Run().Tainted() || len(world.chutes.Calls()) != 1 || len(world.chutes.PlainRequests()) != 0 {
			t.Fatalf("the reader's answer tainted the lead %t and the new TEE child %t, which made %d calls",
				lead.Run().Tainted(), tee.Run().Tainted(), len(world.chutes.Calls()))
		}
		trace.requireDispatched(t, tee, teeWorldModel, budgetId, botHiringTeeInstructions, true)
		badges.check(ctx, t, tee, map[string]string{
			lead.Id().String(): computetest.ScriptedModelDefaultName, reader.Id().String(): computetest.ScriptedModelDefaultName,
			direct.Id().String(): directFixtureModel, tee.Id().String(): teeWorldModel,
		})
		showUserBotOutput(closing, "phone", "the TEE reviewer's charge", checkBotHiringTeeCharge(ctx, t, world, phone, phoneAgents), botHiringTee)
		trace.requireAnswer(t, lead, botHiringCombinedAnswer)
		checkBotHiringGraph(t, ctx, phoneAgents, budgetIdentity.SidecarId, billingAgentId, direct, reader, tee)
		schedule.at(ctx, t, world.World, botHiringAfterCombined, phoneReads)

		prompt("Stop the TEE reviewer and recheck the note.")
		idle()
		trace.requireTool(t, "tee-stop", false, "stopped")
		awaitBotHiringTurn(ctx, t, childRepeat, script, trace, "the reader's second turn")
		lead.Close()
		if _, ok := harness.Agent(lead.Id()); ok || !reader.Running() {
			t.Fatal("closing the lead should leave the reader's active prompt running")
		}
		childRepeat.Release()
		if err := reader.WaitForIdle(ctx); err != nil {
			t.Fatalf("the reader did not finish after its lead closed: %v", err)
		}
		trace.requireAnswer(t, reader, botHiringRepeatedAnswer)
		if script.Remaining() != 0 || len(world.provider.Calls()) != 1 || len(world.chutes.Calls()) != 1 || len(botHiringPageReads(public)) != 1 {
			t.Fatal("the native loop did not consume the exact model and web scripts")
		}
		if verifyRecord {
			checkBotHiringSignedOutcome(ctx, t, record, phone.device.Sidecar(), budgetIdentity.SidecarId, script, lead, direct, reader, tee, world.chutes)
		}
		closeUserBotHiring(closing, trace, world, public)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// The reads of the field note its site has answered.
func botHiringPageReads(public *userPublicNet) []string {
	paths := []string{}
	for _, request := range public.web.Requests() {
		if request.Path == botHiringPagePath {
			paths = append(paths, request.Path)
		}
	}
	return paths
}

// What the journey leaves for the close: each child launched once and no refused one, the page read once and one paid
// call at each seller.
func closeUserBotHiring(closing *caseClose, trace *botHiringTrace, world *teeComputeWorld, public *userPublicNet) {
	const launch, read, bought = "launch of the lead", "page read", "paid call"
	effects := closing.Effects()
	for _, name := range []string{botHiringDirect, botHiringReader, botHiringTee} {
		effects.Did(launch, name)
	}
	for _, name := range []string{"floor-refused", "budget-refused", "unattended"} {
		effects.Refused(launch, name)
	}
	effects.Read(launch, func(context.Context) ([]string, error) {
		names := []string{}
		for _, event := range trace.snapshot() {
			var name string
			if event.Type == sidecar.HarnessEventAgentSpawned && event.Decode("name", &name) {
				names = append(names, name)
			}
		}
		return names, nil
	})
	effects.Did(read, botHiringPagePath)
	effects.Read(read, func(context.Context) ([]string, error) { return botHiringPageReads(public), nil })
	effects.Did(bought, directFixtureModelPart)
	effects.Did(bought, teeWorldModelPart)
	effects.Read(bought, func(context.Context) ([]string, error) {
		return slices.Concat(slices.Repeat([]string{directFixtureModelPart}, len(world.provider.Calls())),
			slices.Repeat([]string{teeWorldModelPart}, len(world.chutes.Calls()))), nil
	})

	shown := []string{}
	for _, event := range trace.snapshot() {
		if line, err := event.Json(); err == nil {
			shown = append(shown, string(line))
		}
	}
	showUserBotOutput(closing, "laptop", "the lead's run and its children's", strings.Join(shown, "\n"), botHiringCombinedAnswer,
		sidecar.HarnessLaunchDisclosureRequired, sidecar.HarnessLaunchModelRefused, sidecar.HarnessLaunchBudgetLimit)
	plantUserBotWords(closing, map[string][]string{
		"a page's text": {botHiringPageText}, "an answer": {botHiringReaderAnswer, botHiringCombinedAnswer}, "a prompt": {"Combine the field note with a TEE review."},
	})
}

// Dana turns off independent review for her unattended runs, a launched child's among them (DESIGN-COMPUTE §49.10): the
// reviewer's own calls are IREV's to check, and the counts here are the children's.
func turnOffUserBotReview(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	params := &sidecar.HarnessReviewerParams{Model: "none"}
	preview, err := core.HarnessReviewerPreview(ctx, params)
	if err != nil || preview.Choice.On || preview.Summary != "Turn off independent review for unattended runs?" {
		t.Fatalf("Dana's app shows another review switch: %+v, %v", preview, err)
	}
	params.Quote = preview.Quote
	if err := core.SetHarnessReviewer(ctx, params, true); err != nil {
		t.Fatalf("turn off independent review: %v", err)
	}
	if chosen, err := core.HarnessReviewers(ctx); err != nil || chosen.Default.On {
		t.Fatalf("the review switch stayed on: %+v, %v", chosen, err)
	}
}

// One agent_wait of the lead: the child it waited for, and the answer it took.
type botHiringWaitEvidence struct {
	callId  string
	child   sidecar.HarnessAgent
	answer  string
	tainted bool
}

// Opens the four native histories through the separately enrolled phone.
func checkBotHiringSignedOutcome(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, phone *sidecar.Sidecar,
	writerId sidecar.Id, model *computetest.ScriptedModel, lead, direct, reader, tee sidecar.HarnessAgent, seller *computetest.FakeTeeService) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	phoneId := phone.Identity().SidecarId
	auth := sidecar.NewRecordAuthView(phone.ConfigFollower().Client().State())
	memberId, enrolled := auth.Member(phoneId)
	vaultId, hasVault := auth.Vault(memberId)
	if !enrolled || !hasVault || !auth.Reads(vaultId, phoneId) || phoneId == writerId {
		t.Fatal("Dana's independently enrolled phone could not read her signed run vault")
	}
	peer := userBot4Record(t, phone)
	if err := peer.BindMemberReplica(phone.ConfigFollower().Client(), phone.EvsClient()); err != nil {
		t.Fatal(err)
	}
	userBot4Flush(ctx, t, writer)
	open := func(agent sidecar.HarnessAgent) *sidecar.SessionRunView {
		t.Helper()
		view, err := peer.SessionReader().Open(ctx, vaultId, agent.Run().Id())
		if err != nil {
			t.Fatalf("Dana's phone could not open %s's signed run: %v", agent.Name(), err)
		}
		return view
	}
	leadView, directView, readerView, teeView := open(lead), open(direct), open(reader), open(tee)
	combined := checkBotHiringSignedAnswer(t, peer, leadView, lead, writerId,
		computetest.ScriptedModelDefaultName, sidecar.RecordModelCallRouteLocal, botHiringCombinedAnswer, true)
	checkBotHiringSignedAnswer(t, peer, directView, direct, writerId, directFixtureModel,
		sidecar.RecordModelCallRouteDirect, directFixtureAnswer, false)
	first := checkBotHiringSignedAnswer(t, peer, readerView, reader, writerId,
		computetest.ScriptedModelDefaultName, sidecar.RecordModelCallRouteLocal, botHiringReaderAnswer, true)
	repeated := checkBotHiringSignedAnswer(t, peer, readerView, reader, writerId,
		computetest.ScriptedModelDefaultName, sidecar.RecordModelCallRouteLocal, botHiringRepeatedAnswer, true)
	if first.Seq >= combined.Seq || combined.Seq >= repeated.Seq {
		t.Fatal("the signed reader answers did not surround the lead's combined result")
	}
	teeCall := checkBotHiringSignedAnswer(t, peer, teeView, tee, writerId, teeWorldModel,
		sidecar.RecordModelCallRouteTee, botHiringTeeAnswer, true)
	proof := teeCall.Body.GetAttestation()
	if teeCall.Body.GetProvider() != seller.Slug() || proof.GetProvider() != seller.Slug() || proof.GetInstanceId() != seller.Calls()[0].InstanceId ||
		proof.GetScheme() == "" || proof.GetVerifier() == "" || len(proof.GetEvidenceSha256()) != sha256.Size || len(proof.GetKeySha256()) != sha256.Size {
		t.Fatalf("the signed TEE child result does not name the machine that answered and its evidence: %v", proof)
	}

	waits := []botHiringWaitEvidence{
		{callId: "direct-wait", child: direct, answer: directFixtureAnswer},
		{callId: "reader-wait", child: reader, answer: botHiringReaderAnswer, tainted: true},
		{callId: "tee-wait", child: tee, answer: botHiringTeeAnswer, tainted: true},
	}
	var seq uint64
	for _, wait := range waits {
		previous := seq
		seq = checkBotHiringSignedWait(t, peer, leadView, writerId, wait)
		if seq <= previous || seq >= combined.Seq {
			t.Fatal("the signed child results did not precede the lead's combined answer in order")
		}
	}
	rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: leadView, Call: combined})
	if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil {
		t.Fatalf("rebuild the lead's exact signed model request: %v", err)
	}
	matchingCalls := 0
	for _, call := range model.Calls() {
		if call == nil || call.Err != nil || call.Request == nil || call.Request.RunId == nil || *call.Request.RunId != leadView.RunId || len(call.Request.Messages) == 0 {
			continue
		}
		// what the budgeted lead has left may follow the result
		answered := false
		for _, message := range slices.Backward(call.Request.Messages) {
			if message == nil || message.Role == sidecar.InferRoleAssistant {
				break
			}
			answered = answered || message.Role == sidecar.InferRoleTool && message.ToolCallId == "tee-wait"
		}
		if !answered {
			continue
		}
		digest, err := sidecar.SessionRequestSha256Of(call.Request)
		if err != nil || digest != rebuilt.RequestSha256 {
			t.Fatalf("the signed combined request differed from the local model input: %v", err)
		}
		matchingCalls++
	}
	if matchingCalls != 1 {
		t.Fatal("the phone did not identify the exact request that produced the combined answer")
	}
	for _, wait := range waits {
		if !slices.ContainsFunc(rebuilt.Request.Messages, func(message *sidecar.InferMessage) bool {
			return message != nil && message.Role == sidecar.InferRoleTool && message.ToolCallId == wait.callId &&
				strings.Contains(message.Text(), wait.answer) && strings.Contains(message.Text(), sidecar.HarnessUntrustedBegin) == wait.tainted
		}) {
			t.Fatalf("the combined request lost the answer or trust boundary from %s", wait.child.Name())
		}
	}
	t.Log("Dana's phone verified the signed child results, the lead's combined model request and the reader's answer after the lead closed")
}

// A signed model receipt must point to the answer in its own run and carry
// the host, agent, route and taint from the actual dispatch.
func checkBotHiringSignedAnswer(t testing.TB, record *sidecar.SidecarRecord, view *sidecar.SessionRunView, agent sidecar.HarnessAgent,
	writerId sidecar.Id, model, route, answer string, tainted bool) *sidecar.SessionReadCall {
	t.Helper()
	answerId := userBot4AnswerNode(t, view, answer)
	answerNode, found := view.Node(answerId)
	if !found || answerNode.Body == nil {
		t.Fatalf("Dana's phone did not hold %s's signed output node", agent.Name())
	}
	for _, call := range view.Calls {
		if call.Body == nil || !slices.ContainsFunc(call.Body.GetContext().GetOutputNodeIds(), func(id []byte) bool { return bytes.Equal(id, answerId[:]) }) {
			continue
		}
		entry, found := record.Reader().Entry(view.LogId, call.EntryId)
		if !found || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || call.WriterSidecarId != writerId ||
			call.Body.GetModel() != model || call.Body.GetRoute() != route || answerNode.WriterSidecarId != writerId ||
			!bytes.Equal(answerNode.Body.GetParentNodeId(), call.Body.GetContext().GetInputNodeId()) {
			t.Fatalf("the signed model receipt did not bind %s's answer to its original request and route", agent.Name())
		}
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), view.RunId.Bytes()) || !bytes.Equal(header.GetAgentId(), agent.Id().Bytes()) ||
			header.GetSource() != uint32(sidecar.RecordSourceObserved) || header.GetTainted() != tainted {
			t.Fatalf("the signed model receipt lost %s's run, agent or taint", agent.Name())
		}
		return call
	}
	t.Fatalf("Dana's phone read no signed model call for %s's answer", agent.Name())
	return nil
}

// The wait's action ID and commitment name the signed result in the lead's
// history. The result names its actual child and that child's settled answer.
func checkBotHiringSignedWait(t testing.TB, record *sidecar.SidecarRecord, view *sidecar.SessionRunView, writerId sidecar.Id,
	want botHiringWaitEvidence) uint64 {
	t.Helper()
	actionId, err := sidecar.RecordToolActionId(view.RunId, want.callId)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := record.Reader().EntriesOfKinds(view.LogId, 0, sidecar.RecordKindToolCall)
	var seq uint64
	for _, row := range rows {
		header := row.Header.Header
		if !bytes.Equal(header.GetActionId(), actionId[:]) || !bytes.Equal(header.GetRunId(), view.RunId.Bytes()) {
			continue
		}
		body := &protocol.ToolCallBody{}
		refs := header.GetContent()
		if err := proto.Unmarshal(row.Body, body); err != nil || seq != 0 || len(row.SignedBytes) == 0 || row.State != sidecar.RecordEntryLive ||
			!bytes.Equal(header.GetWriterSidecarId(), writerId[:]) || header.GetSource() != uint32(sidecar.RecordSourceObserved) ||
			header.GetTainted() != want.tainted || body.GetToolUseId() != want.callId || body.GetToolName() != sidecar.HarnessToolAgentWait || len(refs) != 1 {
			t.Fatalf("read exactly one signed wait for %s: %v", want.child.Name(), err)
		}
		idx := slices.IndexFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool { return bytes.Equal(node.EntryId[:], refs[0].GetObjectId()) })
		if idx < 0 || !bytes.Equal(refs[0].GetRepoId(), view.LogId.Bytes()) {
			t.Fatal("the signed wait did not link to a result in the lead's vault")
		}
		node := view.Nodes[idx]
		entry, found := record.Reader().Entry(view.LogId, node.EntryId)
		if !found || node.Body == nil || node.WriterSidecarId != writerId || node.Seq >= header.GetSeq() ||
			!bytes.Equal(refs[0].GetCommitment(), entry.Header.Header.GetBodyCommitment()) {
			t.Fatal("the signed wait's link did not match the held result commitment")
		}
		message := userBotFileSignedMessage(t, node)
		var result struct{ Agent, Name, Status, Message string }
		if err := json.Unmarshal(message.Details(), &result); err != nil || message.Role() != sidecar.HarnessPiRoleToolResult || message.IsError() ||
			message.ToolCallId() != want.callId || message.ToolName() != sidecar.HarnessToolAgentWait || result.Status != "settled" ||
			result.Agent != want.child.Id().String() || result.Name != want.child.Name() || result.Message != want.answer {
			t.Fatalf("the signed result did not contain %s's exact answer: %v", want.child.Name(), err)
		}
		seq = header.GetSeq()
	}
	if seq == 0 {
		t.Fatalf("the phone did not open the signed wait for %s", want.child.Name())
	}
	return seq
}

// The local model's side of the whole journey. read and repeat hold a child's call until released.
func newBotHiringScript(t testing.TB, read, repeat *computetest.ScriptedStall) *computetest.ScriptedModel {
	t.Helper()
	turns := []*computetest.ScriptedTurn{}
	// the Harness's own notes may follow a prompt or a result, such as what a budgeted run has left
	query := func(text string) *computetest.ScriptedMatch { return &computetest.ScriptedMatch{AfterUserText: text} }
	after := func(callId string) *computetest.ScriptedMatch {
		return &computetest.ScriptedMatch{AfterToolCallId: callId}
	}
	call := func(match *computetest.ScriptedMatch, id, tool, arguments string) {
		turns = append(turns, &computetest.ScriptedTurn{Match: match,
			ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: tool, Arguments: arguments}}})
	}
	answer := func(match *computetest.ScriptedMatch, text string) {
		turns = append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{text}})
	}
	launch := func(name, model, instructions, tool string) string {
		return fmt.Sprintf(`{"name":%q,"model":%q,"instructions":%q,"tools":[%q]}`, name, model, instructions, tool)
	}
	agent := func(name string) string { return fmt.Sprintf(`{"agent":%q}`, name) }

	call(query("Check the hiring rules."), "list-models", botHiringModelsList, "{}")
	call(after("list-models"), "floor-refused", sidecar.HarnessToolAgentLaunch, launch("floor-refused", directFixtureModel, "", sidecar.HarnessToolAgentWait))
	overBudget := fmt.Sprintf(`{"name":"budget-refused","model":%q,"instructions":"","budget":{"run":1}}`, computetest.ScriptedModelDefaultName)
	call(after("floor-refused"), "budget-refused", sidecar.HarnessToolAgentLaunch, overBudget)
	answer(after("budget-refused"), "Those requests were refused.")
	call(query("Try the direct reviewer unattended."), "unattended", sidecar.HarnessToolAgentLaunch, launch("unattended", directFixtureModel, "", sidecar.HarnessToolAgentWait))
	answer(after("unattended"), "I need Dana to acknowledge that provider.")
	call(query("I am here to hire the direct reviewer."), "direct-launch", sidecar.HarnessToolAgentLaunch, launch(botHiringDirect, directFixtureModel, "", sidecar.HarnessToolAgentWait))
	answer(after("direct-launch"), botHiringAskedAnswer)
	answer(query("Your call direct-launch ("+sidecar.HarnessToolAgentLaunch), botHiringReadyAnswer)

	call(query("Dispatch the direct reviewer and the field reader."), "direct-prompt", sidecar.HarnessToolAgentPrompt,
		fmt.Sprintf(`{"agent":%q,"text":"Check the studio's opening day."}`, botHiringDirect))
	call(after("direct-prompt"), "direct-wait", sidecar.HarnessToolAgentWait, agent(botHiringDirect))
	call(after("direct-wait"), "reader-launch", sidecar.HarnessToolAgentLaunch,
		launch(botHiringReader, computetest.ScriptedModelDefaultName, "Read the field note.", sidecar.WebFetchToolName))
	answer(after("reader-launch"), "The field reader is working.")
	turns = append(turns, &computetest.ScriptedTurn{Match: query("Read the field note."), Stall: read,
		ToolCalls: []*computetest.ScriptedToolCall{{Id: "field-fetch", Name: sidecar.WebFetchToolName,
			Arguments: fmt.Sprintf(`{"url":"https://%s%s"}`, botHiringPageHost, botHiringPagePath)}}})
	answer(after("field-fetch"), botHiringReaderAnswer)
	answer(query("Child answer"), botHiringHeardAnswer)

	call(query("Combine the field note with a TEE review."), "reader-wait", sidecar.HarnessToolAgentWait, agent(botHiringReader))
	call(after("reader-wait"), "tee-launch", sidecar.HarnessToolAgentLaunch, launch(botHiringTee, teeWorldModel, botHiringTeeInstructions, sidecar.HarnessToolAgentWait))
	call(after("tee-launch"), "tee-wait", sidecar.HarnessToolAgentWait, agent(botHiringTee))
	answer(after("tee-wait"), botHiringCombinedAnswer)
	call(query("Stop the TEE reviewer and recheck the note."), "tee-stop", sidecar.HarnessToolAgentStop, agent(botHiringTee))
	call(after("tee-stop"), "reader-prompt", sidecar.HarnessToolAgentPrompt,
		fmt.Sprintf(`{"agent":%q,"text":"Recheck the field note."}`, botHiringReader))
	answer(after("reader-prompt"), "The field reader is checking again.")
	turns = append(turns, &computetest.ScriptedTurn{Match: query("Recheck the field note."), Text: []string{botHiringRepeatedAnswer}, Stall: repeat})
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// Lists the TEE provider in the catalog and serves it from the private fixture.
func installBotHiringTee(t testing.TB, ctx context.Context, world *directComputeWorld) *userModelTeePath {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	providerId := computeservice.ComputeProviderIdChutes
	gate, _ := computeservice.ComputeProviderGateOf(providerId)
	providers := computeservice.NewComputeProviderStore(db, world.settings.Providers)
	if _, err := providers.RecordGate(ctx, providerId, &computeservice.ComputeProviderGateResult{
		Gate: gate, Passed: true, By: "private fixture operator", Evidence: "scripted local provider",
	}, world.clock.Now()); err != nil {
		t.Fatalf("record the private TEE fixture's catalog gate: %v", err)
	}
	publishUserPolicyTeeListing(t, ctx, world)
	return newUserModelTeePath(t, ctx, world.clock)
}

// Keeps the real signed Agents registration and uses a short system message
// to fit the private direct provider's advertised context window.
type botHiringSkill struct{ *sidecar.AgentsHarnessSkill }

// The short system message.
func (self botHiringSkill) Text(_ sidecar.HarnessProfile) (string, error) {
	return "Assign the review tasks and give Dana the combined result.", nil
}

// Dana opens the direct provider's text on her phone and accepts the version it shows her, as the app's AckDisclosure does.
func acknowledgeBotHiring(ctx context.Context, t testing.TB, phone *sidecar.Sidecar) {
	t.Helper()
	list, err := phone.ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatalf("open the disclosures on Dana's phone: %v", err)
	}
	for _, shown := range list.Disclosures {
		if shown.Id != directFixtureDisclosure {
			continue
		}
		if shown.Acknowledged != 0 || len(shown.Exposed) == 0 {
			t.Fatalf("the provider's text before Dana accepted it: %+v", shown)
		}
		if err := phone.AckComputeDisclosureShown(ctx, sidecar.ComputeDisclosureShown{
			Id: shown.Id, Version: shown.Version, Revision: shown.Revision, Locale: shown.Locale,
		}, sidecar.SidecarActConfirmed); err != nil {
			t.Fatalf("accept the provider's disclosure on Dana's phone: %v", err)
		}
		return
	}
	t.Fatalf("Dana's phone shows no text for %s", directFixtureDisclosure)
}

// A Harness on running with the device's own tools and its remote models, and the trace of its calls.
func newBotHiringHarness(t testing.TB, running *sidecar.Sidecar, infer *sidecar.EnrolledDirectInferTest,
	record *sidecar.SidecarRecord) (*sidecar.Harness, *botHiringTrace) {
	t.Helper()
	native, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]*sidecar.HarnessToolSpec{}
	for _, name := range []string{botHiringModelsList, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentPrompt, sidecar.HarnessToolAgentWait,
		sidecar.HarnessToolAgentStop, sidecar.WebFetchToolName} {
		_, spec, ok := native.Tools().Tool(name, sidecar.HarnessProfileLocal)
		if !ok {
			t.Fatalf("the native Harness does not offer %s", name)
		}
		tools[name] = spec
	}
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: record.Writer(), Runs: runs, Version: sidecar.Version, Catalog: infer.Router.Catalog,
	})
	trace := &botHiringTrace{InferRouter: infer.Router, uiEvents: make(chan *sidecar.HarnessEvent, 16)}
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: trace, Settings: settings, Runs: runs, Journal: sources.Journal, WorkspaceParent: t.TempDir(),
		Skill: botHiringSkill{AgentsHarnessSkill: sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{
			Client: running.AgentsClient, Harness: "bot-two-fixture",
		})},
		Acks: infer.Acks, Tools: tools, Network: running.HarnessNetworkForTest(),
		RunBudgets: running.HarnessRunBudgetsForTest(),
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			trace.observe(event)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sources.Bind(harness)
	return harness, trace
}

// The badges the lead's listener shows, its own and its children's.
type botHiringBadges struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
}

// Keeps each attestation event.
func (self *botHiringBadges) observe(event *sidecar.HarnessEvent) {
	if event.Type != sidecar.HarnessEventAttestation {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
}

// Every badge names its own agent's model. The TEE child's carries its verified evidence, and any other its label
// alone (DESIGN-COMPUTE §7.6).
func (self *botHiringBadges) check(ctx context.Context, t testing.TB, tee sidecar.HarnessAgent, models map[string]string) {
	t.Helper()
	snapshot := func() []*sidecar.HarnessEvent {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.events)
	}
	awaitPassiveVaultT3(t, ctx, "the TEE child's badge in the lead's listener", func(context.Context) (bool, error) {
		return slices.ContainsFunc(snapshot(), func(event *sidecar.HarnessEvent) bool { return event.Agent == tee.Id().String() }), nil
	})
	for _, event := range snapshot() {
		var model, label string
		if !event.Decode("model", &model) || !event.Decode("label", &label) || label == "" || model != models[event.Agent] ||
			(event.Agent == tee.Id().String()) != (event.Field("result") != nil) {
			t.Errorf("the lead's listener shows agent %s, whose model is %q, a badge of model %q, label %q, evidence %s",
				event.Agent, models[event.Agent], model, label, event.Field("result"))
		}
	}
}

// Watches the Harness: its events, and every call it hands to the router, which it passes on unchanged.
type botHiringTrace struct {
	sidecar.InferRouter
	uiEvents chan *sidecar.HarnessEvent

	stateLock  sync.Mutex
	events     []*sidecar.HarnessEvent
	dispatches []botHiringDispatch
}

// One call as the router was given it.
type botHiringDispatch struct {
	model, prompt            string
	agentId, runId, budgetId sidecar.Id
}

// Notes the call and passes it on.
func (self *botHiringTrace) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if request.AgentId != nil && request.RunId != nil && request.Budget != nil {
		call := botHiringDispatch{model: request.Model, agentId: *request.AgentId, runId: *request.RunId, budgetId: request.Budget.Id}
		// all the model reads since it last spoke, but the run's own instructions: the Harness's notes may follow a prompt
		for i := len(request.Messages) - 1; 0 < i && request.Messages[i].Role != sidecar.InferRoleAssistant; i -= 1 {
			call.prompt = request.Messages[i].Text() + "\n" + call.prompt
		}
		self.stateLock.Lock()
		self.dispatches = append(self.dispatches, call)
		self.stateLock.Unlock()
	}
	return self.InferRouter.Infer(ctx, request)
}

// Keeps the events the journey checks, and hands a question for the person to the test.
func (self *botHiringTrace) observe(event *sidecar.HarnessEvent) {
	switch event.Type {
	case sidecar.HarnessEventUiRequest:
		select {
		case self.uiEvents <- event:
		default:
		}
	case sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventAgentSpawned, sidecar.HarnessEventMessageEnd, sidecar.HarnessEventCallResumed,
		sidecar.HarnessEventAgentSettled:
		self.stateLock.Lock()
		self.events = append(self.events, event)
		self.stateLock.Unlock()
	}
}

// The events so far.
func (self *botHiringTrace) snapshot() []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.events)
}

// The tool call id ended, failed or not as asked, with each text in its result.
func (self *botHiringTrace) requireTool(t testing.TB, id string, failed bool, text ...string) {
	t.Helper()
	for _, event := range self.snapshot() {
		var callId string
		if !event.Decode("toolCallId", &callId) || callId != id {
			continue
		}
		var isError bool
		result := string(event.Field("result"))
		if !event.Decode("isError", &isError) || isError != failed {
			t.Fatalf("tool %s failed=%t, want %t: %s", id, isError, failed, result)
		}
		for _, value := range text {
			if !strings.Contains(result, value) {
				t.Fatalf("tool %s produced %s, want %q; the runs' errors: %q", id, result, value, self.failures())
			}
		}
		return
	}
	t.Fatalf("the Harness emitted no completed tool call %q", id)
}

// agent's run stopped once, for reason, and its message says text.
func (self *botHiringTrace) requireStopped(t testing.TB, agent sidecar.HarnessAgent, reason, text string) {
	t.Helper()
	stops := []string{}
	for _, event := range self.snapshot() {
		if event.Type == sidecar.HarnessEventAgentSettled && event.Agent == agent.Id().String() {
			var stopped, said string
			event.Decode("stopReason", &stopped)
			event.Decode("errorMessage", &said)
			stops = append(stops, stopped+": "+said)
		}
	}
	if len(stops) != 1 || !strings.HasPrefix(stops[0], reason+": ") || !strings.Contains(stops[0], text) {
		t.Fatalf("%s stopped as %q, want once as %s with %q", agent.Name(), stops, reason, text)
	}
}

// What each failed model turn and each run that ended in an error said, by agent.
func (self *botHiringTrace) failures() []string {
	failures := []string{}
	for _, event := range self.snapshot() {
		var said string
		switch event.Type {
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil {
				said = string(message.Field("errorMessage"))
			}
		case sidecar.HarnessEventAgentSettled:
			said = string(event.Field("errorMessage"))
		}
		if said != "" {
			failures = append(failures, event.Agent+": "+said)
		}
	}
	return failures
}

// Waits until a child's model call reaches stall, and otherwise names each run's error and the last thing said in each
// call the script had no turn for.
func awaitBotHiringTurn(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, script *computetest.ScriptedModel,
	trace *botHiringTrace, label string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, botHiringTurnTimeout)
	defer cancel()
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		refused := []string{}
		for _, call := range script.Calls() {
			if call.Err != nil && call.Request != nil && len(call.Request.Messages) != 0 {
				last := call.Request.Messages[len(call.Request.Messages)-1]
				refused = append(refused, fmt.Sprintf("%v after %s %.300q", call.Err, last.Role, last.Text()))
			}
		}
		t.Fatalf("wait for %s: %v; the runs' errors: %q; the calls refused: %q", label, ctx.Err(), trace.failures(), refused)
	}
}

// The agent the lead launched as name.
func (self *botHiringTrace) child(t testing.TB, harness *sidecar.Harness, lead sidecar.HarnessAgent, name string) sidecar.HarnessAgent {
	t.Helper()
	for _, event := range self.snapshot() {
		var shownName, nameId, runId string
		if event.Type != sidecar.HarnessEventAgentSpawned || event.Agent != lead.Id().String() ||
			!event.Decode("name", &shownName) || shownName != name ||
			!event.Decode("child", &nameId) || !event.Decode("run", &runId) {
			continue
		}
		id, err := sidecar.ParseId(nameId)
		if err != nil {
			t.Fatal(err)
		}
		child, ok := harness.Agent(id)
		if !ok || child.Name() != name || child.Run().Id().String() != runId || child.Run().Id() == lead.Run().Id() {
			t.Fatalf("the lead's spawned event did not name the live child %q and its distinct run", name)
		}
		return child
	}
	t.Fatalf("the lead emitted no spawned event for %q", name)
	return nil
}

// Whether agent has given text as its answer.
func (self *botHiringTrace) answered(agent sidecar.HarnessAgent, text string) bool {
	return slices.ContainsFunc(self.snapshot(), func(event *sidecar.HarnessEvent) bool {
		if event.Type != sidecar.HarnessEventMessageEnd || event.Agent != agent.Id().String() {
			return false
		}
		message := event.Message()
		return message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == text
	})
}

// The agent has said text.
func (self *botHiringTrace) requireAnswer(t testing.TB, agent sidecar.HarnessAgent, text string) {
	t.Helper()
	if !self.answered(agent, text) {
		t.Fatalf("%s did not emit its answer %q", agent.Name(), text)
	}
}

// What the Harness told agent about its parked call id.
func (self *botHiringTrace) told(agent sidecar.HarnessAgent, id string) []string {
	told := []string{}
	for _, event := range self.snapshot() {
		if event.Type != sidecar.HarnessEventMessageEnd || event.Agent != agent.Id().String() {
			continue
		}
		if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleUser && strings.Contains(message.Text(), "Your call "+id) {
			told = append(told, message.Text())
		}
	}
	return told
}

// How the parked call id was decided, each time it was.
func (self *botHiringTrace) resumed(id string) []*sidecar.HarnessParkedCall {
	ended := []*sidecar.HarnessParkedCall{}
	for _, event := range self.snapshot() {
		if call := event.ParkedCall(); event.Type == sidecar.HarnessEventCallResumed && call != nil && call.CallId == id {
			ended = append(ended, call)
		}
	}
	return ended
}

// One call of child's went out under its own run and the lead's budget, its prompt fenced where the lead was tainted.
func (self *botHiringTrace) requireDispatched(t testing.TB, child sidecar.HarnessAgent, model string, budgetId sidecar.Id, prompt string, tainted bool) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	calls := []string{}
	for _, call := range self.dispatches {
		if call.agentId != child.Id() {
			continue
		}
		if call.runId == child.Run().Id() && call.model == model && call.budgetId == budgetId &&
			strings.Contains(call.prompt, prompt) && strings.Contains(call.prompt, sidecar.HarnessUntrustedBegin) == tainted {
			return
		}
		calls = append(calls, fmt.Sprintf("model %s, its own run %t, the lead's budget %t, after %.600q", call.model,
			call.runId == child.Run().Id(), call.budgetId == budgetId, call.prompt))
	}
	t.Fatalf("no call of %s carried its own run, %s, the lead's budget and %q, fenced %t: %q", child.Name(), model, prompt, tainted, calls)
}

// The direct child's call is charged once, to the lead's budget and the child's own card, on both of Dana's devices.
func checkBotHiringCharge(t testing.TB, ctx context.Context, world *directComputeWorld, laptop, phone *directComputeCaller,
	child sidecar.HarnessAgent, trace *botHiringTrace, budgetId sidecar.Id, billingAgentId sidecar.Id) string {
	t.Helper()
	trace.requireDispatched(t, child, directFixtureModel, budgetId, "Check the studio's opening day.", false)
	call := world.keptDirectCall(laptop, 1)
	hold, ok := world.ledger.hold(call.OpKey)
	if !ok || hold.AgentId == nil || *hold.AgentId != billingAgentId || hold.HoldNanoUsd <= 0 || hold.HoldNanoUsd > directFixtureReserve {
		t.Fatalf("the direct hold did not name the child under the configured cap: %+v", hold)
	}
	if settled := world.settleReceipt(ctx, call); settled.State != computeledger.ComputeSettleSettled {
		t.Fatalf("book the direct child's signed receipt: %+v", settled)
	}
	world.checkDirectSettlement(ctx, laptop, call, directFixtureCharge, 0, 1)
	charges, err := world.client(phone.device).Charges(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, charge := range charges.Charges {
		if charge.Charge.ChargeId == call.OpKey && charge.Charge.AgentId != nil && *charge.Charge.AgentId == billingAgentId {
			if charge.Names == nil || charge.Names.Agent == nil || charge.Names.Agent.Text != botHiringDirect ||
				charge.Names.Agent.Trust != sidecar.ComputeNamePlain {
				t.Fatalf("Dana's phone did not label the bought inference with the verified card: %+v", charge.Names)
			}
			return userBot4Json(t, charge)
		}
	}
	t.Fatal("the member's durable charge did not name the direct child")
	return ""
}

// The TEE reviewer's one call costs its tokens at the signed price, and Dana's phone names the reviewer as its buyer.
// Answers the charge as the phone reads it.
func checkBotHiringTeeCharge(ctx context.Context, t testing.TB, world *teeComputeWorld, phone *directComputeCaller, agents *sidecar.AgentsClient) string {
	t.Helper()
	card, err := agents.Card(ctx, sidecar.AgentName(botHiringTee))
	if err != nil {
		t.Fatalf("read the TEE reviewer's card on Dana's phone: %v", err)
	}
	const cost = (botHiringTeeInputTokens + botHiringTeeOutputTokens) * botHiringTeeTokenNanoUsd
	shown := []string{}
	booked := 0
	awaitPassiveVaultT3(t, ctx, "the TEE reviewer's charge on Dana's phone", func(ctx context.Context) (bool, error) {
		// the laptop settled the call; the ledger's booking pass, which this world leaves to the case, charges it
		booked += world.bookNetworks(ctx, phone.device.Sidecar().Identity().NetworkId)
		charges, err := world.client(phone.device).Charges(ctx, "")
		if err != nil {
			return false, err
		}
		shown = shown[:0]
		for _, charge := range charges.Charges {
			if charge.Charge.AgentId == nil || *charge.Charge.AgentId != card.Card.AgentId {
				continue
			}
			if charge.Charge.AmountNanoUsd != cost || charge.Charge.AbsorbedNanoUsd != 0 || charge.Names == nil || charge.Names.Agent == nil ||
				charge.Names.Agent.Text != botHiringTee {
				t.Fatalf("the TEE reviewer's charge is %+v, named %+v, want %d nano-USD", charge.Charge, charge.Names, cost)
			}
			shown = append(shown, userBot4Json(t, charge))
		}
		return 0 < len(shown), nil
	})
	if len(shown) != 1 || booked != 1 {
		t.Fatalf("the TEE reviewer's one call has %d charges, of %d the ledger booked", len(shown), booked)
	}
	return shown[0]
}

// Dana's phone draws each of the lead's launches, from the child's own card, which her laptop signed. An edge is trusted
// as all the child's entry is, its status too (IC-12), so a tainted child's need not be.
func checkBotHiringGraph(t testing.TB, ctx context.Context, phone *sidecar.AgentsClient, hostId sidecar.Id, chargedChildId sidecar.Id,
	children ...sidecar.HarnessAgent) {
	t.Helper()
	launches := map[string]bool{}
	awaitPassiveVaultT3(t, ctx, "the lead's launches on Dana's phone", func(ctx context.Context) (bool, error) {
		graph, err := phone.Graph(ctx, &sidecar.AgentsGraphArgs{Agent: botHiringLead})
		if err != nil {
			return false, err
		}
		clear(launches)
		for _, edge := range graph.Edges {
			if edge.Kind == sidecar.AgentsGraphEdgeLaunch && edge.From == botHiringLead {
				launches[edge.To] = edge.Trusted
			}
		}
		return len(children) <= len(launches), nil
	})
	if len(launches) != len(children) {
		t.Errorf("the phone's graph draws the lead's launches %v, of %d", launches, len(children))
	}
	for _, child := range children {
		trusted, drawn := launches[child.Name()]
		if !drawn || !trusted && !child.Run().Tainted() {
			t.Errorf("the phone's graph draws the launch of %s %t, trusted %t, its run tainted %t", child.Name(), drawn, trusted, child.Run().Tainted())
		}
		card, err := phone.Card(ctx, sidecar.AgentName(child.Name()))
		if err != nil {
			t.Fatalf("read %s's card on Dana's phone: %v", child.Name(), err)
		}
		if card.Card.AgentId == (sidecar.Id{}) || card.Card.Parent != sidecar.AgentName(botHiringLead) ||
			card.Card.SidecarId != hostId || card.WriterSidecarId != hostId {
			t.Errorf("%s's signed card names another launch: %+v, written by %s", child.Name(), card.Card, card.WriterSidecarId)
		}
		if child.Name() == botHiringDirect && card.Card.AgentId != chargedChildId {
			t.Errorf("the billed agent %s is not the signed card's %s", chargedChildId, card.Card.AgentId)
		}
	}
}
