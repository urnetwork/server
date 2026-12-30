//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-15: no plan and no price before Burner or Bot was used, and what the first screens suggest instead.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/session"
)

const (
	tier15RemotePrompt = "Plan a quiet week of choir practice."
	tier15LocalPrompt  = "Which song should the choir open with?"
	tier15LocalAnswer  = "Open with the slow round."
)

// The phone's bundled engine: it opens only the verified model file and answers Sam's one question.
type tier15Engine struct {
	*userLocalModelHost
}

// Answers Sam's one question. Anything else is an error.
func (self *tier15Engine) Generate(handle int64, request string, listener sdk.SidecarLocalInferenceListener) error {
	if handle != 1 || self.calls.Add(1) != 1 || !strings.Contains(request, tier15LocalPrompt) {
		return errors.New("the engine was asked something other than Sam's one question")
	}
	for _, event := range []*sidecar.InferEvent{
		{Kind: sidecar.InferEventText, Text: tier15LocalAnswer},
		{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 24, OutputTokens: 8}},
		{Kind: sidecar.InferEventEnd},
	} {
		encoded, err := json.Marshal(event)
		if err != nil {
			return err
		}
		listener.OnEvent(string(encoded))
	}
	return nil
}

// What the first screens show for what Sam did so far: the cards, in order, and the answer as the app got it.
func tier15Suggestions(t testing.TB, app *tierApp, done string) ([]string, string, string) {
	t.Helper()
	word, err := app.Compute().Suggestions(done)
	shown := struct {
		Suggestions []struct {
			Id     string `json:"id"`
			Action string `json:"action"`
		} `json:"suggestions"`
	}{}
	if err != nil || json.Unmarshal([]byte(word), &shown) != nil {
		t.Fatalf("the first suggestions after %s: %s, %v", done, word, err)
	}
	cards, action := []string{}, ""
	for _, card := range shown.Suggestions {
		cards = append(cards, card.Id)
		if card.Action != "" {
			action = card.Action
		}
	}
	return cards, action, word
}

const tier15Subject = "Your personal inbox receipt"

// Sam meets no plan and no price until he has used Burner or Bot: onboarding shows none, a refused remote model during
// it opens none, and the first suggestions are Burner, then Bot on this device, then compute.
func TestE2eUserTier15(t *testing.T) {
	run := readTierRun(t, "TIER-15")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "TIER-15", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		shared, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
			configureComputeLedgerWorld(settings, "")
			closing.join(settings)
		})
		ledger := attachComputeLedgerWorld(t, shared)
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := shared.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		mirror := newUserModelMirror(ctx, t, shared)
		world := newDirectComputeWorld(t, ctx, ledger)

		mailbox := openUserMailInbox(ctx, t, shared, "sam-tier-15", tier15Subject, "A delivery to Sam's regular address.")
		networkId := sidecar.Id(mailbox.Network.NetworkId)
		world.ledger.allowNetwork(networkId)
		root := session.NewByJwt(mailbox.Network.NetworkId, mailbox.Network.OwnerUserId, "sam", false, false).Testing_Sign()
		person := newUserHumanAuthenticator(t)
		phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, person, phone.settings,
				func(settings *sidecar.SidecarSettings) { world.configureDirectDevice("", settings) })
			if err != nil {
				t.Fatalf("open Sam's app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, mailbox.Reader, phone.app)
		vaultId, err := createWorldMemberVault(ctx, mailbox.Network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, shared, mailbox.Network, vaultId)
		core := phone.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, mailbox.Reader.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("Sam's phone follows his vault: %v", err)
		}
		requireUserMailShopConsent(t, core, mailbox)
		awaitUserMailShopSdkMail(t, ctx, core)
		ledger.awaitApiProjection(ctx, mailbox.Reader)
		world.awaitCaller(ctx, mailbox.Reader)
		app := &tierApp{Sidecar: phone.app, t: t}

		// (1) onboarding: Sam asks Bot something on a remote model, which his empty balance can't pay
		needed := make(chan string, 16)
		defer app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventComputeNeeded) {
				needed <- event.Outcome
			}
		})).Close()
		if cards, _, word := tier15Suggestions(t, app, `{"onboarding":true}`); len(cards) != 0 {
			t.Fatalf("onboarding shows the suggestions %s", word)
		}
		refuseTier15RemoteModel(ctx, t, world, core)
		select {
		case action := <-needed:
			if action != sidecar.ComputeActionModel {
				t.Fatalf("the refusal raised compute_needed for %q", action)
			}
		case <-ctx.Done():
			t.Fatalf("the refusal raised no compute_needed: %v", ctx.Err())
		}
		requireOnboardingOpensNone := func() {
			t.Helper()
			for _, action := range []string{sidecar.ComputeActionModel, sidecar.ComputeActionEnclave, sidecar.ComputeActionSearch, sidecar.ComputeActionStorage} {
				upsell := app.upsell(&sidecar.ComputeAction{Action: action, Reason: sidecar.InferQuotaReasonBalance, Onboarding: true})
				if *upsell != (sidecar.ComputeUpsell{}) {
					t.Fatalf("%s during onboarding opened %+v", action, upsell)
				}
			}
		}
		requireOnboardingOpensNone()
		if balance := app.balance(); balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 || len(world.provider.Calls()) != 0 {
			t.Fatalf("the refused call left %+v and reached the provider %d times", balance, len(world.provider.Calls()))
		}

		// (2) the first suggestions: Burner, then Bot, and no price. Sam sets up Burner.
		cards, action, word := tier15Suggestions(t, app, "")
		if !slices.Equal(cards, []string{sdk.SidecarSuggestionBurner, sdk.SidecarSuggestionBot}) || action != "" {
			t.Fatalf("the first suggestions are %s, want Burner then Bot", word)
		}
		run.checkpointBroker(ctx, world, 0, 2, mailbox.Reader)
		// Burner's first run: his address, on his device, which he approves on it with his face or fingerprint
		awaitOneMemberVault(ctx, t, mailbox.Reader.Follower().Client(), mailbox.Reader.MemberId)
		(&userHumanWorld{phone: phone, owner: mailbox.Reader, person: person}).registerPresence(ctx, t)
		enrolledAsks := person.askedCount()
		makeTier15Address(ctx, t, phone.app, "sam-choir")
		if person.askedCount() <= enrolledAsks {
			t.Fatal("Sam's address was approved without asking for his face or fingerprint")
		}

		// the third takes their place, and opens the plan sheet with Compute Mini chosen
		world.endFixturePlan(ctx, networkId)
		// with no plan at all, only onboarding keeps the sheet that opens below shut
		requireOnboardingOpensNone()
		requireCompute := func(done string) {
			t.Helper()
			cards, action, word := tier15Suggestions(t, app, done)
			if !slices.Equal(cards, []string{sdk.SidecarSuggestionCompute}) || action != sidecar.ComputeActionEnclave {
				t.Fatalf("after %s the suggestions are %s, want compute alone", done, word)
			}
			upsell := app.upsell(&sidecar.ComputeAction{Action: action, Reason: sidecar.InferQuotaReasonBalance})
			if upsell.Sheet != "tiers" || upsell.Plan != "mini" {
				t.Fatalf("the third suggestion opened %+v, want the plan sheet with Compute Mini chosen", upsell)
			}
		}
		requireCompute(`{"burner_used":true}`)
		run.checkpointBroker(ctx, world, 1, 2, mailbox.Reader)

		// (3) Sam tries Bot on the local model, free on the phone
		answerTier15LocalModel(ctx, t, app, mirror)
		requireCompute(`{"bot_used":true}`)
		requireCompute(`{"burner_used":true,"bot_used":true}`)
		if cards, _, word := tier15Suggestions(t, app, `{"burner_used":true,"bot_used":true,"compute_dismissed":true}`); len(cards) != 0 {
			t.Fatalf("a dismissed suggestion came back: %s", word)
		}
		if balance := app.balance(); balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the local model cost %+v or sent %d requests", balance, mirror.inferenceRequests.Load())
		}

		// Sam bought nothing and nothing was charged. His phone holds its one message, and what he asked Bot stayed there.
		network := mailbox.Network
		books := closing.computeLedger(network.T3Network)
		books.MovesNothing("credits "+network.Name, network.Name)
		books.MovesNothing("inference "+network.Name, network.Name)
		closing.plantPayWords(tier15LocalPrompt, tier15LocalAnswer)
		closing.inboxMessages(core.Mail, tier15Subject)
		closing.Screens().Showed("phone", "suggestions", word)
		closing.Screens().Says("phone", "suggestions", sdk.SidecarSuggestionBurner, sdk.SidecarSuggestionBot)
		closing.tierAppSays("phone", "compute balance", phone.app.Compute().Balance, `"balance_nano_usd":0`)
		deviceNames := payDeviceNames(network.T3Network)
		deviceNames[core.Identity().SidecarId] = "phone"
		closing.expect(&caseNetwork{
			// the mail edge's stream reaches the laptop that receives for him
			network: network.T3Network, client: core.ConfigFollower().Client(), deviceNames: deviceNames, reached: true,
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(len(tier15Subject)), sidecar.QuotaMeterEvs: 1},
			// his laptop admitted the phone, whose app may have filed his vault before it did; then he enrolled his face or
			// fingerprint, and Bot answered him on the phone
			statements: slices.Concat(userRecoveryMailStatements, []string{"sidecar_admit by laptop"},
				lostVaultStatements(ctx, t, mailbox.Reader.Follower().Client(), mailbox.Reader.MemberId, deviceNames),
				[]string{"key_register by phone", "repo_create(agents) by phone", "repo_create(agent) by phone"}),
		})
		closing.finish(ctx, t)
		run.completed = true
	})
	run.report(t)
}

// Burner's first run on the phone: Sam names his address and approves it once the app lists the request.
func makeTier15Address(ctx context.Context, t testing.TB, app *sdk.Sidecar, localPart string) {
	t.Helper()
	approvals := make(userStart1Approvals, 1)
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	app.GetMail().CreateAddressOnApproval(localPart, approvals, callback)
	select {
	case approvalId := <-approvals:
		var asked *sdk.SidecarApprovalItem
		userRecoveryWait(ctx, t, "the app's request for Sam's address", func() (bool, error) {
			items := app.GetApprovals().GetPending()
			if items == nil {
				return false, errors.New("the app could not read what waits for Sam")
			}
			for i := range items.Len() {
				if item := items.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId {
					asked = item
					return true, nil
				}
			}
			// the app leaves out requests it can't read, so say why there is none
			approver, err := app.Core().ApprovalApprover()
			if err == nil {
				_, err = approver.ForHost(sidecar.ApprovalHostAppLocal).Pending(ctx)
			}
			return false, err
		})
		if !strings.Contains(asked.Text, localPart) {
			t.Fatalf("Sam is asked to approve %q, which does not name his address", asked.Text)
		}
		userVariantResult(ctx, t, "approve the address", func(callback sdk.SidecarResultCallback) {
			userDecideShown(app.GetApprovals(), asked, sdk.SidecarDecisionApprove, callback)
		})
	case answer := <-results:
		t.Fatalf("the address was answered before Sam approved it: %v %+v", answer.Error, answer.Result)
	case <-ctx.Done():
		t.Fatalf("wait for the address's request: %v", ctx.Err())
	}
	select {
	case answer := <-results:
		if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || !strings.HasPrefix(answer.Result.Value, localPart+"@") {
			t.Fatalf("make Sam's address: %v %+v", answer.Error, answer.Result)
		}
		userRecoveryWait(ctx, t, "Sam's address in the app", func() (bool, error) { return userStart1HoldsAddress(app, answer.Result.Value), nil })
	case <-ctx.Done():
		t.Fatalf("make Sam's address: %v", ctx.Err())
	}
}

// Bot's agent on the phone asks the remote model, and its person sees the balance's refusal.
func refuseTier15RemoteModel(ctx context.Context, t testing.TB, world *directComputeWorld, core *sidecar.Sidecar) {
	t.Helper()
	policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: world.policy, Sources: []sidecar.ComputePolicySource{world.tickets},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	keeps := &directFixtureEvents{}
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: world.apiClient(),
		Egress:        &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()},
		ProviderRoots: world.provider.RootCAs(), Settlement: keeps, Reporter: keeps, Marks: directFixtureMarks{device: core},
	})
	if err != nil {
		t.Fatal(err)
	}
	disclosure, err := infer.Disclosures.Disclosure(directFixtureDisclosure)
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: directFixtureDisclosure, Version: disclosure.Version(), Origin: sidecar.SidecarActConfirmed,
	}); err != nil {
		t.Fatalf("Sam reads the model's disclosure: %v", err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	harness, agent := newUserDirectHarness(t, ctx, core, infer.Router, record.Writer())
	defer harness.UiBroker().AttachPerson(agent.Run().Id())()
	events := make(chan *sidecar.HarnessEvent, 256)
	defer agent.Subscribe(func(event *sidecar.HarnessEvent) { events <- event })()
	promptUserDirectHarness(t, ctx, agent, tier15RemotePrompt)
	refused := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
	if refused == nil || !strings.Contains(refused.Title, string(sidecar.InferErrorInsufficientQuota)) {
		t.Fatalf("Bot did not show the balance's refusal: %+v", refused)
	}
	if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: refused.Id, Cancelled: true}); err != nil {
		t.Fatal(err)
	}
	awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
}

// Sam downloads the model his phone recommends and Bot answers on it.
func answerTier15LocalModel(ctx context.Context, t testing.TB, app *tierApp, mirror *userModelMirror) {
	t.Helper()
	engine := &tier15Engine{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}}
	app.SetLocalInferenceHost(engine)
	userModelRecommendation(t, app.Sidecar, sidecar.InferPullFileAbsent, mirror.index.ByteCount())
	chunks := mirror.index.ChunkCount()
	if done := userModelPull(t, ctx, app.Models(), mirror.attempt(chunks), chunks, false); done.State != sidecar.InferPullDone {
		t.Fatalf("the local model's download ended %+v", done)
	}
	harness, err := app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := harness.NewAgent(fmt.Sprintf(`{"name":"sam-bot","model":%q}`, userLocalModel))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := harness.Close(agentId); err != nil {
			t.Errorf("close Bot: %v", err)
		}
	}()
	events := make(chan string, 128)
	defer harness.AddListener(userModelHarnessListener(func(event string) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	})).Close()
	if err := harness.Prompt(agentId, tier15LocalPrompt); err != nil {
		t.Fatal(err)
	}
	awaitUserModelTurn(ctx, t, events, tier15LocalAnswer, engine.userLocalModelHost, false)
	if engine.loads.Load() != 1 || engine.calls.Load() != 1 {
		t.Fatalf("the phone's engine took %d loads and %d calls, want one each", engine.loads.Load(), engine.calls.Load())
	}
}
