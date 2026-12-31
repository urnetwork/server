//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4 on Community: Dana's history lives on her own devices. On store her desk starts a conversation, her phone
// finishes it and stock ur on her laptop reads and erases it, all over her NAS. On island her phone does it alone, and
// her other device knows nothing of it.
package sidecare2e

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One app of Dana's, its Harness over a scripted local engine.
type userBot4VariantApp struct {
	phone     *userSdkPhone
	model     *computetest.ScriptedModel
	modelName string
	record    *sidecar.SidecarRecord
	harness   *sidecar.Harness
	view      *sdk.SidecarHarness
}

// The app's own sidecar.
func (self *userBot4VariantApp) id() sidecar.Id {
	return self.phone.app.Core().Identity().SidecarId
}

// Takes the running app's record and Harness, once the app holds the keys of the vault and of the Team's logs it writes.
func (self *userBot4VariantApp) open(ctx context.Context, t testing.TB, vaultId sidecar.Id) {
	t.Helper()
	core := self.phone.app.Core()
	if err := s5Wait(ctx, func() error {
		// none before the app's own copy of the network's log holds its admission
		client := core.EvsClient()
		if client == nil {
			return errors.New("the app doesn't know yet that it was let in")
		}
		_, err := client.Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(self.id()))
		return err
	}); err != nil {
		t.Fatalf("wait for the vault's key: %v", err)
	}
	self.record = userBot4Record(t, core)
	// each log has keys of its own, and one may come after the vault's. The app's record looks again by itself and keeps
	// what it has for that log until then, so nothing but a key on its way is waited for
	userRecoveryWait(ctx, t, "the keys of the logs the app writes", func() (bool, error) {
		err := self.record.PrepareDirectWrites(ctx)
		if err != nil && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatal(err)
		}
		return err == nil, err
	})
	self.harness = userBot4Harness(t, core, self.model)
	self.view = userBot4PhoneView(t, self.phone.app)
	storage, err := core.SessionStorage()
	if err != nil {
		t.Fatal(err)
	}
	// until its first look at the size of Dana's own store the device keeps a part past a node, as the list of its tools
	// is, by hash and size alone, and rebuilds no call that holds one exactly (DESIGN-COMPUTE §24.10, D-CTXH-13)
	awaitPassiveVaultT3(t, ctx, "the device's first look at the size of its store", func(ctx context.Context) (bool, error) {
		sizes, err := storage.Sizes(ctx, &sidecar.SessionSizesFilter{})
		if err != nil {
			return false, err
		}
		return sizes.Caps != nil && !sizes.Caps.Capped(), nil
	})
}

// Prompts the agent through the app, and closes it once its turns are in the vault.
func (self *userBot4VariantApp) prompt(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, prompts ...string) {
	t.Helper()
	for _, prompt := range prompts {
		if err := self.view.Prompt(agent.Id().String(), prompt); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, agent)
	}
	userBot4PublishHistory(ctx, t, self.phone.app.Core(), self.record)
}

// Publishes the device's records and waits until the app holds no history back. On Dana's own store a run's bodies stay
// on the device until its first look at the store's size, a moment after it starts (DESIGN-COMPUTE §24.10, D-CTXH-13).
func userBot4PublishHistory(ctx context.Context, t testing.TB, core *sidecar.Sidecar, record *sidecar.SidecarRecord) {
	t.Helper()
	storage, err := core.SessionStorage()
	if err != nil {
		t.Fatal(err)
	}
	var caps *sidecar.SessionCapState
	defer func() {
		if t.Failed() {
			t.Logf("the history's caps were %+v", caps)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the run's history to leave its device", func(ctx context.Context) (bool, error) {
		sizes, err := storage.Sizes(ctx, &sidecar.SessionSizesFilter{})
		if err != nil {
			return false, err
		}
		caps = sizes.Caps
		return caps != nil && !caps.Capped() && caps.HeldBodyCount == 0, flushCaseRecord(ctx, record)
	})
}

// Takes up spec's run in the app, and answers the new run's agent.
func (self *userBot4VariantApp) take(t testing.TB, spec *sidecar.SessionContinueSpec) sidecar.HarnessAgent {
	t.Helper()
	runText, err := self.view.Continue(userBot4Json(t, spec))
	if err != nil {
		t.Fatalf("%s run %s in the app: %v", spec.Act, spec.RunId, err)
	}
	for _, agent := range self.harness.Agents() {
		if agent.Run().Id().String() == runText {
			return agent
		}
	}
	t.Fatalf("the app has no agent for its new run %s", runText)
	return nil
}

// BOT-4 without a hosted store.
type userBot4VariantJourney struct {
	world   *userVariantWorld
	run     *userVariantRun
	vaultId sidecar.Id
	// where a conversation starts and where it is taken up: one device on an island
	desk, phone *userBot4VariantApp
}

// Each call of the run rebuilds to its recorded hash, on the device that did not write it where there are two. With chaos the device that
// holds the history goes away at the seed's checkpoint and comes back: the NAS on store, the phone's own app on island.
func (self *userBot4VariantJourney) check(ctx context.Context, t testing.TB, at uint64, reader, writer *userBot4VariantApp, runId sidecar.Id, calls int) (*sidecar.SessionRunView, []*sidecar.SessionRebuilt) {
	t.Helper()
	view, rebuilt := userBot4Rebuild(ctx, t, reader.record, self.vaultId, runId, writer.id(), writer.modelName, calls)
	if !self.run.Chaos || self.run.Seed%3 != at {
		return view, rebuilt
	}
	if self.world.Nas != nil {
		self.world.Nas.Stop()
		if plan, err := reader.view.ContinuePlan(userBot4Json(t, &sidecar.SessionContinueSpec{RunId: runId, Model: reader.modelName})); err == nil || plan != "" {
			t.Fatalf("the app read the history while the NAS was off: %v", err)
		}
		self.world.Nas.Start(ctx, t)
	} else {
		id := reader.id()
		if err := reader.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		reader.phone.app = openUserSdkApp(t, reader.phone)
		userBot4AwaitReopened(ctx, t, reader.phone.app, id)
		reader.open(ctx, t, self.vaultId)
	}
	if err := s5Wait(ctx, func() error {
		_, err := reader.record.SessionReader().Open(ctx, self.vaultId, runId)
		return err
	}); err != nil {
		t.Fatalf("the history did not come back with its holder: %v", err)
	}
	again, after := userBot4Rebuild(ctx, t, reader.record, self.vaultId, runId, writer.id(), writer.modelName, calls)
	for index, call := range after {
		if len(after) != len(rebuilt) || call.RequestSha256 != rebuilt[index].RequestSha256 {
			t.Fatalf("call %d reads otherwise after its holder came back", index+1)
		}
	}
	self.run.AddFaults(1)
	return again, after
}

// BOT-4 on store, with the history on Dana's NAS, and on island, where one device holds it all.
func runUserBot4Variant(t *testing.T, run *userVariantRun) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		onStore := run.Variant == userVariantStore
		first, firstAnswer := "Review "+privacy.Capture.CanaryText("prompt")+".", privacy.Capture.CanaryText("answer")
		started := []*computetest.ScriptedTurn{}
		startModel := bot4PhoneModel
		if onStore {
			startModel = bot4DeskModel
		}
		started = append(started, userBot4Turn(startModel, first, firstAnswer), userBot4Turn(startModel, bot4SecondPrompt, bot4SecondAnswer))
		taken := []*computetest.ScriptedTurn{userBot4Turn(bot4PhoneModel, bot4ContinuePrompt, bot4ContinueReply),
			userBot4Turn(bot4PhoneModel, bot4Summarize, bot4ManualSummary), userBot4Turn(bot4PhoneModel, bot4ManualPrompt, "The room remains reserved.")}
		forked := userBot4Turn(startModel, bot4ForkPrompt, bot4ForkReply)
		var deskModel, phoneModel *computetest.ScriptedModel
		if onStore {
			deskModel, phoneModel = newUserBot4Model(t, false, append(started, forked)...), newUserBot4Model(t, true, taken...)
		} else {
			phoneModel = newUserBot4Model(t, true, append(append(started, taken...), forked)...)
		}
		sidecar.UseInferReleaseManifestForTest(t, phoneModel.Manifest())
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = true, onStore
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		journey := &userBot4VariantJourney{world: world, run: run,
			phone: &userBot4VariantApp{phone: world.Phone, model: phoneModel, modelName: bot4PhoneModel}}
		journey.desk = journey.phone
		memberId := world.Network.MemberId()
		// before another app of hers opens, which would make one of its own beside it
		journey.vaultId = awaitWorldMemberVault(ctx, t, world.Phone.app.Core().ConfigFollower(), memberId)
		other := world.AddPhone(ctx, t)
		if onStore {
			journey.desk = &userBot4VariantApp{phone: other, model: deskModel, modelName: bot4DeskModel}
		}
		desk, phone := journey.desk, journey.phone
		desk.open(ctx, t, journey.vaultId)
		if desk != phone {
			phone.open(ctx, t, journey.vaultId)
		}
		closing.Screens().Reads("phone", "Dana's conversations", func(context.Context) (string, error) { return phone.view.Runs("{}") })

		agentText, err := desk.view.NewAgent(userBot4Json(t, map[string]string{"name": "dana-starts", "model": desk.modelName}))
		if err != nil {
			t.Fatal(err)
		}
		source := userBot4Agent(t, desk.harness, agentText)
		defer source.Close()
		desk.prompt(ctx, t, source, first, bot4SecondPrompt)
		sourceRunId := source.Run().Id()
		if onStore {
			userBot4HeldByDesktop(ctx, t, phone.view, &sidecar.SessionContinueSpec{RunId: sourceRunId, Model: phone.modelName}, desk.id())
		}
		source.Close()
		sourceView, _ := journey.check(ctx, t, 0, phone, desk, sourceRunId, 2)
		earlierId, tipId := userBot4AnswerNode(t, sourceView, firstAnswer), userBot4AnswerNode(t, sourceView, bot4SecondAnswer)

		spec := &sidecar.SessionContinueSpec{RunId: sourceRunId, Act: sidecar.SessionContinueActContinue, Model: phone.modelName}
		awaitPassiveVaultT3(t, ctx, "the closed conversation to be free", func(context.Context) (bool, error) {
			plan := userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) { return phone.view.ContinuePlan(userBot4Json(t, spec)) })
			return !plan.Live && plan.LiveUnknown == "" && plan.NodeId == tipId, nil
		})
		continued := phone.take(t, spec)
		defer continued.Close()
		phone.prompt(ctx, t, continued, bot4ContinuePrompt)
		if err := phone.view.Compact(continued.Id().String(), "Keep Dana's rehearsal decision."); err != nil {
			t.Fatal(err)
		}
		phone.prompt(ctx, t, continued, bot4ManualPrompt)
		continuedRunId := continued.Run().Id()
		continued.Close()
		continuedView, calls := journey.check(ctx, t, 1, desk, phone, continuedRunId, 2)
		userBot4Parent(t, continuedView, sourceRunId, tipId)
		userBot4Compaction(t, continuedView, false, bot4ManualSummary)
		userBot4CallContains(t, calls[0], []string{first, bot4SecondAnswer, bot4ContinuePrompt}, nil)
		// the summary takes the place of the model's turns and keeps the person's words (DESIGN-COMPUTE §33.9, Q-INTENT-6)
		userBot4CallContains(t, calls[len(calls)-1], []string{bot4ManualSummary, bot4ContinuePrompt, bot4ManualPrompt},
			[]string{firstAnswer, bot4SecondAnswer, bot4ContinueReply})

		fork := desk.take(t, &sidecar.SessionContinueSpec{RunId: sourceRunId, Act: sidecar.SessionContinueActFork, At: earlierId.String(), Model: desk.modelName})
		defer fork.Close()
		desk.prompt(ctx, t, fork, bot4ForkPrompt)
		forkRunId := fork.Run().Id()
		fork.Close()
		forkView, forkCalls := journey.check(ctx, t, 2, phone, desk, forkRunId, 1)
		userBot4Parent(t, forkView, sourceRunId, earlierId)
		userBot4CallContains(t, forkCalls[0], []string{firstAnswer, bot4ForkPrompt}, []string{bot4SecondPrompt, bot4SecondAnswer})

		userBot4Search(ctx, t, phone.view, phone.record, world.NetworkId(), memberId, journey.vaultId, sourceRunId, bot4SecondAnswer)
		if phoneModel.Remaining() != 0 || deskModel != nil && deskModel.Remaining() != 0 {
			t.Fatal("a turn was not taken by its model")
		}
		if onStore {
			userBot4CliActs(ctx, t, world.Laptop.s5NativeUr, phone.record, journey.vaultId, sourceRunId,
				&userBot4CliRun{model: bot4DeskModel, prompts: []string{first, bot4SecondPrompt}, kept: []string{firstAnswer, bot4SecondAnswer}})
		} else if runs, err := userBot4PhoneView(t, other.app).Runs("{}"); strings.Contains(runs, sourceRunId.String()) {
			t.Fatalf("Dana's other device lists a conversation its island never held: %v", err)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's history went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)
		closing.Screens().Says("phone", "Dana's conversations", continuedRunId.String(), forkRunId.String())
		showUserBotOutput(closing, "phone", "the end of the conversation", userBot4Json(t, calls[len(calls)-1].Request.Messages), bot4ContinuePrompt, bot4ManualSummary)
		plantUserBotWords(closing, map[string][]string{"a prompt": {bot4ContinuePrompt}, "a summary": {bot4ManualSummary}})
		phoneCore := phone.phone.app.Core()
		deviceNames := map[sidecar.Id]string{phoneCore.Identity().SidecarId: "phone"}
		// a run that goes on under no name of its own takes the next free one: on the phone alone the fork's is the
		// continued run's again
		statements := []string{"repo_create(agents) by phone", "repo_create(agent) by phone", "repo_create(agent) by phone"}
		if onStore {
			deviceNames[world.Nas.Binding.SidecarId], deviceNames[world.Laptop.Binding.SidecarId], deviceNames[desk.id()] = "nas", "laptop", "desk"
			statements = []string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "sidecar_admit by nas",
				"repo_create(agents) by desk", "repo_create(agent) by desk", "repo_create(agent) by phone", "repo_create(agent) by desk"}
			// an admin of the vault erases there (RECORD.md 8)
			requireVaultAdmins(t, phoneCore.ConfigFollower().Client(), world.Laptop)
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: phoneCore.ConfigFollower().Client(), community: true, deviceNames: deviceNames, statements: statements,
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
