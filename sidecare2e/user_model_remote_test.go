//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-3 puts the shipped terminal and Harness on an enrolled device and
// the ordinary direct-inference fixture's private provider and stores.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userDirectPrompt      = "Dana's private remote-model question about the fixture observatory."
	userDirectStopPrompt  = "Start the fixture answer I will stop."
	userDirectRetryPrompt = "Continue with the private fixture observatory's hours."
	userDirectExposure    = "Engy receives your prompt and the exit's address. Its workers can read the prompt and response."
	userDirectPrivacy     = "The URnetwork broker receives authorization and usage metadata. It cannot read your prompt or response."
)

// Dana can read and decline the direct provider's terms before authorizing
// anything, then consent, chat, stop and retry from the user-facing surfaces.
// Her device settles each call as the app does, across a broker that goes away
// while the retry's hold stands.
func TestE2eUserModel3(t *testing.T) {
	stock := readUserModel3StockRun(t)
	if stock != nil {
		requireUserSdkFixture(t)
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newUserModelClose(t, "MODEL-3", userModelReconcile, userModelSaved)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		initialBrokerRuns := world.Block(worldBlockComputeLedger).RunCount()
		caller := world.addCallers(ctx, "dana-remote-model", 1)[0]
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		running := caller.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		keeper := caller.settleOnDevice(t, ctx, world)
		publishUserDirectDisclosure(t, ctx, world, caller, 2)
		cli := newUserGatewayCli(t, ctx, executable, running, caller.Router)
		if output, err := cli.command(ctx, cli.executable, "models", "--provider=engy").CombinedOutput(); err != nil ||
			!bytes.Contains(output, []byte(directFixtureModel)) {
			t.Fatalf("Dana's remote model list: %q, %v", output, err)
		} else {
			closing.ran("laptop", "models --provider=engy", output)
		}
		view := userDirectDisclosureView(t, ctx, running, 2, 0)
		fullText := strings.TrimSpace(view.TerminalText())
		infer := []string{"infer", "--model=" + directFixtureModel, userDirectPrompt}
		checkUnsent := func() {
			t.Helper()
			userDirectDisclosureView(t, ctx, running, 2, 0)
			requireUserDirectCalls(t, world, 0)
			world.heldDirect(ctx, caller, 0)
		}
		if _, err := answerUserCliPrompt(t, cli.command(ctx, cli.executable, infer...), fullText,
			`Type "I understand"`, sidecar.HarnessUiDisclosureDecline, checkUnsent); err == nil {
			t.Fatal("Not now returned a successful inference")
		}
		checkUnsent()
		type providerObservation struct {
			peer      string
			sawPrompt bool
		}
		observations := make(chan providerObservation, 1)
		acceptedTurn := directFixtureTurn()
		acceptedTurn.OnAccept = func(peer string, body []byte) {
			observations <- providerObservation{peer: peer, sawPrompt: bytes.Contains(body, []byte(userDirectPrompt))}
		}
		world.provider.Script(acceptedTurn)
		output, err := answerUserCliPrompt(t, cli.command(ctx, cli.executable, infer...), fullText,
			`Type "I understand"`, sidecar.HarnessDisclosureAcknowledgment, checkUnsent)
		if err != nil || strings.TrimSpace(string(output)) != directFixtureAnswer {
			t.Fatalf("Dana's answer after acknowledging the full text: %q, %v", output, err)
		}
		select {
		case observation := <-observations:
			if address := caller.egress.localAddr.Load(); address == nil || observation.peer != *address || !observation.sawPrompt {
				t.Fatalf("Engy did not observe the prompt from the fixture exit: %+v", observation)
			}
		default:
			t.Fatal("Engy did not observe the accepted request")
		}
		userDirectDisclosureView(t, ctx, running, 2, 2)
		first := world.keptDirectCall(caller, 1)
		requireUserDirectSettled(t, ctx, world, caller, keeper, first)
		world.checkDirectPrivacy(userDirectPrompt, first)
		if stock.at(userModel3Accepted) {
			stock.checkConsent(ctx, t, world, running, 2, 1)
		}

		harness, agent := newUserDirectHarness(t, ctx, running, caller.Router, record.Writer())
		closing.hearAgent(t, "laptop", agent)
		closing.plant(userModelAsked, userDirectStopPrompt, userDirectRetryPrompt)
		closing.plant(userModelTold, directFixtureAnswer)
		defer harness.Close()
		detachPerson := harness.UiBroker().AttachPerson(agent.Run().Id())
		defer detachPerson()
		events := make(chan *sidecar.HarnessEvent, 256)
		defer agent.Subscribe(func(event *sidecar.HarnessEvent) { events <- event })()
		if err := agent.SetModel(directFixtureModel); err != nil {
			t.Fatalf("switch from the other remote model: %v", err)
		}
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		stoppedTurn := directFixtureTurn()
		stoppedTurn.Stall = stall
		world.provider.Script(stoppedTurn)
		promptUserDirectHarness(t, ctx, agent, userDirectStopPrompt)
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the visible partial answer: %v", ctx.Err())
		}
		world.heldDirect(ctx, caller, directFixtureHold)
		agent.Abort()
		requireUserDirectStop(t, awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled), sidecar.HarnessStopAborted)
		stopped := world.keptDirectCall(caller, 2)
		world.awaitProviderEnd(ctx, stopped.Nonce)
		if provider := world.provider.Calls()[1]; provider.State != computetest.FakeInferenceCallClosed || provider.ChargeMicro != 0 {
			t.Fatalf("the provider did not observe the stop: %+v", provider)
		}
		requireUserDirectUnbilled(t, ctx, world, caller, keeper, stopped, directFixtureCharge)

		droppedTurn := directFixtureTurn()
		droppedTurn.Deltas = append(droppedTurn.Deltas, "This part is dropped.")
		droppedTurn.CutAfterDeltas = 1
		retryStall := computetest.NewScriptedStall(1)
		defer retryStall.Release()
		retryTurn := directFixtureTurn()
		retryTurn.Stall = retryStall
		world.provider.Script(droppedTurn, retryTurn)
		promptUserDirectHarness(t, ctx, agent, userDirectRetryPrompt)
		choice := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
		if choice == nil || choice.Method != sidecar.HarnessUiSelect || !slices.Contains(choice.Options, sidecar.HarnessFailureRetry) {
			t.Fatalf("the dropped answer did not offer retry: %+v", choice)
		}
		dropped := world.keptDirectCall(caller, 3)
		world.awaitProviderEnd(ctx, dropped.Nonce)
		if provider := world.provider.Calls()[2]; provider.State != computetest.FakeInferenceCallCut || provider.ChargeMicro != 0 {
			t.Fatalf("the scripted drop did not end before usage: %+v", provider)
		}
		requireUserDirectUnbilled(t, ctx, world, caller, keeper, dropped, directFixtureCharge)
		retry := sidecar.HarnessFailureRetry
		if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: choice.Id, Value: &retry}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-retryStall.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the retry's partial answer: %v", ctx.Err())
		}
		world.heldDirect(ctx, caller, directFixtureHold)

		// The broker goes away while the hold stands. The answer comes from the provider, so it still ends, and Dana's
		// device keeps the call until a broker takes its settlement.
		generation := world.Block(worldBlockComputeLedger).RunCount()
		if err := world.Stop(worldBlockComputeLedger); err != nil {
			t.Fatalf("stop the broker: %v", err)
		}
		retryStall.Release()
		requireUserDirectStop(t, awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled), sidecar.HarnessStopEnded)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		completedRetry := world.keptDirectCall(caller, 4)
		if completedRetry.OpKey == dropped.OpKey || completedRetry.RequestId == dropped.RequestId || len(completedRetry.Receipt) == 0 {
			t.Fatal("the person's retry did not end with one new signed receipt")
		}
		if kept := keeper.Kept(); !slices.Equal(kept, []sidecar.Id{completedRetry.OpKey}) {
			t.Fatalf("with no broker to settle with, the device kept %d calls, want the retry alone", len(kept))
		}
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start the broker: %v", err)
		}
		world.awaitBroker(ctx)
		if world.Block(worldBlockComputeLedger).RunCount() != generation+1 {
			t.Fatal("the broker did not restart between the hold and the settlement")
		}
		requireUserDirectSettled(t, ctx, world, caller, keeper, completedRetry)
		world.checkDirectPrivacy(userDirectRetryPrompt, completedRetry)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-2*directFixtureCharge || balance.HeldNanoUsd != 0 {
			t.Fatalf("the first answer and completed retry did not charge once each: %+v, %v", balance, err)
		}
		if stock.at(userModel3RetrySettled) {
			stock.checkConsent(ctx, t, world, running, 2, 4)
		}

		publishUserDirectDisclosure(t, ctx, world, caller, 3)
		newView := userDirectDisclosureView(t, ctx, running, 3, 2)
		if err := agent.SetModel("engy-" + directFixtureOther + "-off"); err != nil {
			t.Fatalf("select the other model after the disclosure changed: %v", err)
		}
		promptUserDirectHarness(t, ctx, agent, "Continue the same conversation with the new model.")
		dialog := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest)
		if request := dialog.UiRequest(); request == nil || request.Method != sidecar.HarnessUiDisclosure ||
			request.DisclosureId != directFixtureDisclosure || request.DisclosureVersion != 3 {
			t.Fatalf("model switch in the same run showed the wrong dialog: %+v", request)
		}
		var screen bytes.Buffer
		renderer := sidecar.NewHarnessTerminalRenderer(&sidecar.HarnessTerminalRendererArgs{
			Out: &screen, Disclosures: caller.Disclosures.HarnessTexts("en"),
		})
		renderer.Render(ctx, dialog)
		if shown := strings.ReplaceAll(screen.String(), "\n  ", "\n"); !strings.Contains(shown, strings.TrimSpace(newView.TerminalText())) {
			t.Fatalf("the continuation did not render the revised disclosure: %q", shown)
		} else {
			closing.Screens().Showed("laptop", "the provider's text", shown)
		}
		requireUserDirectCalls(t, world, 4)
		answer := renderer.Answer(ctx, sidecar.HarnessUiDisclosureDecline, nil)
		if answer == nil || answer.Response == nil {
			t.Fatal("the renderer did not deliver Dana's Not now")
		}
		if err := harness.UiBroker().Respond(answer.Response); err != nil {
			t.Fatal(err)
		}
		refused := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
		if refused == nil || refused.Method != sidecar.HarnessUiSelect || !strings.Contains(refused.Title, string(sidecar.InferErrorDisclosureRequired)) {
			t.Fatalf("the continuation did not show the disclosure refusal: %+v", refused)
		}
		if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: refused.Id, Cancelled: true}); err != nil {
			t.Fatal(err)
		}
		awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
		userDirectDisclosureView(t, ctx, running, 3, 2)
		detachPerson()
		child, err := harness.Launch(ctx, agent.Id(), &sidecar.HarnessLaunchSpec{
			Name: "dana-child", Model: directFixtureModel, Instructions: "Continue Dana's private question.",
		})
		var launchRefusal *sidecar.HarnessLaunchError
		if child != nil || !errors.As(err, &launchRefusal) || launchRefusal.Code != sidecar.HarnessLaunchDisclosureRequired ||
			launchRefusal.DisclosureId != directFixtureDisclosure || launchRefusal.DisclosureVersion != 3 {
			t.Fatalf("the child did not stop at the revised disclosure: %v", err)
		}
		requireUserDirectCalls(t, world, 4)
		world.heldDirect(ctx, caller, 0)
		if stock.at(userModel3RevisedDecline) {
			stock.checkConsent(ctx, t, world, running, 3, 4)
		}
		if stock != nil {
			stock.finish(t, world, initialBrokerRuns)
		}
		requireUserModelRuns(ctx, t, running, agent.Run().Id())
		closing.Screens().Says("laptop", userModelTerminalView, directFixtureModel)
		closing.Screens().Says("laptop", "the provider's text", userDirectExposure, userDirectPrivacy)
		closing.Screens().Says("laptop", userModelChatView, directFixtureAnswer)
		closing.Screens().SaysError("laptop", userModelChatView, string(sidecar.InferErrorDisclosureRequired), sidecar.HarnessFailureRetry)
		closing.finish(ctx, t)
	})
}

const (
	userModel3Accepted       = "after the accepted terminal answer"
	userModel3RetrySettled   = "after retry settlement across the broker restart"
	userModel3RevisedDecline = "after declining the revised warning and refusing the child"
)

type userModel3StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	checked    bool
	faults     int
	completed  bool
}

func readUserModel3StockRun(t testing.TB) *userModel3StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MODEL-3 requires the default stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{userModel3Accepted, userModel3RetrySettled, userModel3RevisedDecline}
	return &userModel3StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

func (stock *userModel3StockRun) at(checkpoint string) bool {
	return stock != nil && stock.checkpoint == checkpoint
}

// Read the consent that the person actually wrote through the terminal, using
// the enrolled device's ordinary member-vault authorization and EVS client.
func (stock *userModel3StockRun) checkConsent(ctx context.Context, t testing.TB, world *directComputeWorld,
	running *sidecar.Sidecar, policyVersion uint32, providerCalls int) {
	t.Helper()
	const acknowledgedVersion = 2
	evs := world.Block(WorldBlockEvs)
	client := running.EvsClient()
	if stock.checked || evs == nil || evs.RunCount() != 1 || client == nil {
		t.Fatal("MODEL-3 needs one selected consent read on the original private EVS run")
	}
	requireUserDirectCalls(t, world, providerCalls)
	store, err := running.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	readConfig := func() *sidecar.MemberHarnessConfigRead {
		t.Helper()
		config, err := store.Read(ctx)
		if err != nil || config == nil || config.Source != sidecar.MemberHarnessConfigSourceFile || config.Gap != "" ||
			config.VaultId == (sidecar.Id{}) || config.Version == 0 || config.WriterSidecarId != running.Identity().SidecarId {
			t.Fatalf("the enrolled device could not read its signed consent file: %v", err)
		}
		stored, ok := config.Key("compute", "disclosures", directFixtureDisclosure)
		var version uint32
		if err := json.Unmarshal(stored, &version); !ok || err != nil || version != acknowledgedVersion {
			t.Fatalf("the signed member config did not contain the original version %d consent: %v", acknowledgedVersion, err)
		}
		return config
	}
	config := readConfig()
	repo := client.Repo(config.VaultId)
	args := &sidecar.EvsReadArgs{Path: sidecar.MemberHarnessConfigPath, Version: config.Version, Fresh: true}
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, args, &body)
		return info, body.Bytes(), err
	}
	before, beforeBytes, err := readVersion()
	if err != nil || before == nil || before.Path != args.Path || before.Version != config.Version || before.CommitVersion == 0 ||
		before.RefId == (sidecar.Id{}) || before.PushId == (sidecar.Id{}) || before.SignerSidecarId != config.WriterSidecarId ||
		!bytes.Equal(beforeBytes, config.Bytes()) {
		t.Fatalf("the fresh read did not verify the original signed consent at %s: %v", stock.checkpoint, err)
	}
	if !stock.chaos {
		stock.checked = true
		t.Logf("MODEL-3 enrolled device verified its signed consent %s", stock.checkpoint)
		return
	}

	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS block: %v", err)
	}
	info, body, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the enrolled device did not observe a retryable EVS 503 with zero consent bytes: %v", err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the private EVS block did not stay stopped through the consent read")
	}
	t.Logf("MODEL-3 enrolled device observed a retryable EVS 503 with zero consent bytes %s", stock.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private EVS block on its existing stores: %v", err)
	}
	if evs.RunCount() != 2 {
		t.Fatal("the private EVS block did not start exactly once")
	}
	after, afterBytes, err := readVersion()
	if err != nil || after == nil || after.Path != before.Path || after.RefId != before.RefId || after.Version != before.Version ||
		after.CommitVersion != before.CommitVersion || after.PushId != before.PushId || after.SignerSidecarId != before.SignerSidecarId ||
		after.GitOid != before.GitOid || !bytes.Equal(afterBytes, beforeBytes) {
		t.Fatalf("the fresh read did not recover the same signed consent at %s: %v", stock.checkpoint, err)
	}
	recovered := readConfig()
	if recovered.VaultId != config.VaultId || recovered.Version != config.Version || !bytes.Equal(recovered.Bytes(), beforeBytes) {
		t.Fatalf("the member config reader did not recover the original signed consent at %s", stock.checkpoint)
	}
	userDirectDisclosureView(t, ctx, running, policyVersion, acknowledgedVersion)
	requireUserDirectCalls(t, world, providerCalls)
	stock.checked = true
	stock.faults++
	t.Logf("MODEL-3 enrolled device recovered the same signed consent %s", stock.checkpoint)
}

func (stock *userModel3StockRun) finish(t testing.TB, world *directComputeWorld, initialBrokerRuns int) {
	t.Helper()
	wantFaults := 0
	if stock.chaos {
		wantFaults = 1
	}
	if !stock.checked || stock.faults != wantFaults || world.Block(WorldBlockEvs).RunCount() != 1+wantFaults ||
		world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(worldBlockComputeLedger).RunCount() != initialBrokerRuns+1 {
		t.Fatalf("MODEL-3 selected read completed=%t, verified EVS outages=%d, wanted %d and only the ordinary broker restart", stock.checked, stock.faults, wantFaults)
	}
	stock.completed = true
}

func (stock *userModel3StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !stock.completed {
		t.Fatal("MODEL-3 did not complete the scheduled direct inference journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-3","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, stock.chaos, stock.faults)
}

// Publishes the disclosure and its freshness tickets under the fixture release
// key. Both the app's registry and the router read the device's verified copy.
func publishUserDirectDisclosure(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller, version uint32) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(uint64(version))
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	disclosure := policy.Disclosure(directFixtureDisclosure)
	disclosure.Version, disclosure.GraceDays = version, 0
	disclosure.Locales[0].Summary = "Engy runs this model outside a TEE."
	if version == 3 {
		disclosure.Locales[0].Summary = "Updated warning: Engy runs this model outside a TEE."
	}
	disclosure.Locales[0].Exposed = []string{userDirectExposure}
	disclosure.Locales[0].Private = []string{userDirectPrivacy}
	if world.extension.policy != nil {
		world.extension.policy(policy)
	}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	if err := caller.policyDevice.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
}

// Reads the disclosure, coverage and acknowledgment from the device's app surface.
func userDirectDisclosureView(t testing.TB, ctx context.Context, running *sidecar.Sidecar, version uint32, acknowledged uint32) *sidecar.ComputeDisclosureView {
	t.Helper()
	list, err := running.ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == directFixtureDisclosure {
			if view.Version != version || view.Acknowledged != acknowledged || view.Covered != (version == acknowledged) ||
				!slices.Equal(view.Exposed, []string{userDirectExposure}) || !slices.Equal(view.Private, []string{userDirectPrivacy}) {
				t.Fatalf("Dana's disclosure and coverage: %+v", view)
			}
			return view
		}
	}
	t.Fatal("the app did not show Engy's disclosure")
	return nil
}

// The synthetic skill fits the inline journal. The run, journal, acknowledgment
// broker and model selection use the Harness's regular interfaces.
func newUserDirectHarness(t testing.TB, ctx context.Context, running *sidecar.Sidecar, router sidecar.InferRouter, writer sidecar.RecordWriter) (*sidecar.Harness, sidecar.HarnessAgent) {
	t.Helper()
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	acks, err := running.ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: writer, Runs: runs, Version: sidecar.Version, Catalog: router.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings: settings, Router: router, Journal: sources.Journal, Observer: sources.Observer,
		Runs: runs, Acks: acks, WorkspaceParent: t.TempDir(),
		Skill: computeTeeFixtureSkill{}, Tools: map[string]*sidecar.HarnessToolSpec{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(harness.Close)
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-remote", Model: "engy-" + directFixtureOther + "-off"})
	if err != nil {
		t.Fatal(err)
	}
	return harness, agent
}

func promptUserDirectHarness(t testing.TB, ctx context.Context, agent sidecar.HarnessAgent, prompt string) {
	t.Helper()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
}

func awaitUserDirectEvent(t testing.TB, ctx context.Context, events <-chan *sidecar.HarnessEvent, kind sidecar.HarnessEventType) *sidecar.HarnessEvent {
	t.Helper()
	for {
		select {
		case event := <-events:
			if event.Type == kind {
				return event
			}
		case <-ctx.Done():
			t.Fatalf("wait for Harness event %s: %v", kind, ctx.Err())
		}
	}
}

// Every provider call has one authorization and one signature, and there are count of them. The broker's own lookups of
// a call that ended early are signed too and buy nothing. An authorization refused for its nonce, after a case moved the
// clock, authorized nothing: the device asks once more with the time the refusal carries.
func requireUserDirectCalls(t testing.TB, world *directComputeWorld, count int) {
	t.Helper()
	refused := world.refusedAuthorizations()
	for _, answer := range refused {
		if !strings.Contains(answer, `"reason":"nonce"`) {
			t.Fatalf("the broker refused an authorization: %s", answer)
		}
	}
	authorized, signed := int(world.authorizeCount.Load())-len(refused), int(world.signer.sign.Load()-world.signer.lookup.Load())
	if len(world.provider.Calls()) != count || authorized != count || signed != count {
		t.Fatalf("paid egress counts before the person's acknowledgment: %d provider calls, %d authorizations, %d signatures, want %d each",
			len(world.provider.Calls()), authorized, signed, count)
	}
}

// Retires a call no lookup answered at its day's end through the ledger alone,
// for a case that runs neither the device's keeper nor compute_direct_settle.
func retireUserDirectCall(t testing.TB, ctx context.Context, world *directComputeWorld, call *sidecar.InferDirectCall) {
	t.Helper()
	expiry := time.Unix(0, call.Nonce).Add(24 * time.Hour)
	if err := world.retireUnanswered(ctx, call, expiry.Add(-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	if hold, err := world.flightHash(ctx, call.Nonce); err != nil || !bytes.Equal(hold, call.BodySha256) {
		t.Fatalf("the unanswered operation was retired before expiry: %v", err)
	}
	if err := world.retireUnanswered(ctx, call, expiry); err != nil {
		t.Fatal(err)
	}
}

// How the person's turn ended.
func requireUserDirectStop(t testing.TB, settled *sidecar.HarnessEvent, reason string) {
	t.Helper()
	var outcome struct{ StopReason string }
	if encoded, err := settled.Json(); err != nil || json.Unmarshal(encoded, &outcome) != nil || outcome.StopReason != reason {
		t.Fatalf("the turn's terminal event is not %s: %s", reason, encoded)
	}
}

// A call that ended early cost nothing at the provider, whose lookup says so.
// The device's keeper brings it to the broker, which gives the hold back and
// charges nothing: chargedNanoUsd is all Dana has paid.
func requireUserDirectUnbilled(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller,
	keeper *sidecar.InferDirectSettlementKeeper, call *sidecar.InferDirectCall, chargedNanoUsd int64) {
	t.Helper()
	// Asked while the provider still served it, the broker names a minute to wait.
	world.clock.Advance(world.settings.Broker.DirectSettleRetryAfter)
	if err := keeper.AwaitKept(ctx, 0); err != nil {
		t.Fatalf("the device did not settle the call that ended early: %v", err)
	}
	world.bookNetworks(ctx, caller.device.Sidecar().Identity().NetworkId)
	client := world.client(caller.device)
	charges, err := client.Charges(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range charges.Charges {
		if row.Charge.ChargeId == call.OpKey && row.Charge.AmountNanoUsd != 0 {
			t.Fatalf("a call that ended early was charged: %+v", row.Charge)
		}
	}
	if balance, err := client.Balance(ctx); err != nil || balance.BalanceNanoUsd != directFixtureFunding-chargedNanoUsd || balance.HeldNanoUsd != 0 {
		t.Fatalf("the balance after a call that ended early: %+v, %v, want %d charged and nothing held", balance, err, chargedNanoUsd)
	}
}

// The call held the declared model's worst case, and the device's own
// settlement charged what the provider used. The same settlement delivered
// again charges nothing.
func requireUserDirectSettled(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller,
	keeper *sidecar.InferDirectSettlementKeeper, call *sidecar.InferDirectCall) {
	t.Helper()
	if hold, ok := world.ledger.hold(call.OpKey); !ok || hold.HoldNanoUsd != directFixtureHold {
		t.Fatalf("the declared model's worst case was not held: %+v", hold)
	}
	if err := keeper.AwaitKept(ctx, 0); err != nil {
		t.Fatalf("the device did not settle the answered call: %v", err)
	}
	world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
	before, err := world.client(caller.device).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	route := &userOverrunBroker{client: caller.Broker, maxByteCount: caller.device.Settings.Infer.DirectSettleAnswerMaxByteCount}
	again, err := route.Settle(ctx, &protocol.InferSettleRequest{
		Model: call.Name, CatalogVersion: call.CatalogVersion, RequestId: call.RequestId.Bytes(), OpKey: call.OpKey.Bytes(), Nonce: call.Nonce,
		BodySha256: call.BodySha256, SettlementTag: call.SettlementTag, SettlementEpoch: call.SettlementEpoch, Receipt: call.Receipt,
	})
	if err != nil || again.GetState() != protocol.InferSettleState_INFER_SETTLE_STATE_SETTLED {
		t.Fatalf("the broker answered the same settlement again with %v, %v", again.GetState(), err)
	}
	world.book(ctx, caller.device.Sidecar().Identity().NetworkId, 0)
	if after, err := world.client(caller.device).Balance(ctx); err != nil || after.BalanceNanoUsd != before.BalanceNanoUsd || after.HeldNanoUsd != 0 {
		t.Fatalf("the same settlement delivered again moved the balance from %+v to %+v: %v", before, after, err)
	}
}

func checkUserDirectCharge(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller, call *sidecar.InferDirectCall) {
	t.Helper()
	if hold, ok := world.ledger.hold(call.OpKey); !ok || hold.HoldNanoUsd != directFixtureHold {
		t.Fatalf("the declared model's worst case was not held: %+v", hold)
	}
	first, repeat := world.settleReceipt(ctx, call), world.settleReceipt(ctx, call)
	if first.State != computeledger.ComputeSettleSettled || repeat.State != computeledger.ComputeSettleRepeat ||
		first.Outcome.Units.InputTokens != 70 || first.Outcome.Units.OutputTokens != 20 {
		t.Fatalf("settlement and replay: %+v, %+v", first, repeat)
	}
	world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
}
