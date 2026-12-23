//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a stop or a pause of SayGM refuses in OVR-4 and OVR-5, on each person's laptop and at the broker, and what goes
// on beside it: engy's models, a TEE model, a search and an enclave.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What no answer about SayGM touches.
type userOvrOthers struct {
	team *userOvrTeam
	// Cleo's agents on the TEE model, on a local model that searches, and on engy's
	sealed, finder, porter sidecar.HarnessAgent
	// Ana's enclave, which is running
	enclaves *payEnclaves
	room     *computeservice.EnclaveRecord
	// what the enclave's first interval holds while it runs
	held int64
	// what they were charged
	costs []userOvrCost
}

// Opens Cleo's agents and starts Ana's enclave, at the start of one of its intervals.
func (self *userOvrTeam) openOthers(ctx context.Context) *userOvrOthers {
	world := self.world
	world.t.Helper()
	grid := world.computeLedgerWorld.settings.EnclaveInterval
	world.advanceTo(world.computeLedgerWorld.clock.Now().UTC().Truncate(grid).Add(grid))
	enclaves := newPayEnclaves(world.computeLedgerWorld, self.ana.caller.device, userPayRoomHourly)
	return &userOvrOthers{
		team: self, sealed: self.cleo.open("sealed", teeWorldModel), finder: self.cleo.open("finder", "local-par-off", sidecar.WebSearchToolName),
		porter: self.cleo.open("porter", userOvrEngyFlash), enclaves: enclaves, room: enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false),
		held: userPayRoomHourly / int64(time.Hour/grid),
	}
}

// Each of them serves once more, and the enclave's time is charged. Gives what they cost together.
func (self *userOvrOthers) goOn(ctx context.Context) int64 {
	world, cleo := self.team.world, self.team.cleo
	t := world.t
	t.Helper()
	self.enclaves.closeFirstSlot(ctx, self.room, userPayRoomSeconds*time.Second)

	const ask, sealed = "Which wick burns longest?", "The braided one."
	const inputTokens, outputTokens = 1_000, 250
	if err := world.tee.chutes.Script(&computetest.FakeTeeTurn{Text: sealed, Usage: &computetest.FakeInferenceUsage{InputTokens: inputTokens, OutputTokens: outputTokens}}); err != nil {
		t.Fatal(err)
	}
	cleo.prompt(self.sealed, ask)
	cleo.answered(ctx, self.sealed, sealed, teeWorldModel)
	world.tee.recoverCharges(ctx)
	prices := world.tee.teeSettings

	const task, found = "Find the lighting hour.", "At a quarter past nine."
	world.local.script(t, task,
		parCalls(parCall(t, "hour", sidecar.WebSearchToolName, map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}})),
		parSays(found))
	world.payer.parallel.Script(userTool1Results())
	cleo.prompt(self.finder, task)
	cleo.answered(ctx, self.finder, found, "local-par-off")
	if told := cleo.told(ctx, self.finder, "hour"); !strings.Contains(told, userTool1Excerpt) {
		t.Errorf("the search told the local model %s", told)
	}
	world.payer.requirePaid(ctx, 1)
	world.payer.settle(ctx, 1)

	const carry, carried = "Pack the crates.", "Nine crates are packed."
	served := len(world.provider.Calls())
	world.provider.Script(userOvrAnswer(carried))
	cleo.prompt(self.porter, carry)
	cleo.answered(ctx, self.porter, carried, userOvrEngyFlash)
	cleo.settled(ctx)
	if calls := len(world.provider.Calls()) - served; calls != 1 {
		t.Errorf("engy served porter's one call %d times", calls)
	}
	userRecoveryWait(ctx, t, "the search's charge", func() (bool, error) {
		balance, err := world.client(self.team.ana.caller.device).Balance(ctx)
		return err == nil && balance.HeldNanoUsd == 0, err
	})
	self.costs = []userOvrCost{
		{kind: computemodel.ComputeChargeKindEnclaveRun, model: payRoomShape, amount: userPayRoomDebit, count: 1},
		{model: userOvrTeeCharged, amount: (inputTokens*prices.InputMicroUsdPerMillion + outputTokens*prices.OutputMicroUsdPerMillion) / 1_000, count: 1},
		{kind: computemodel.ComputeChargeKindWebSearch, amount: userPay7SearchPrice, count: 1}, {model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1},
	}
	spent := int64(0)
	for _, cost := range self.costs {
		spent += cost.amount
	}
	return spent
}

// Names another provider's model for the calls the person's own model can't take.
func (self *userOvrDesk) nameAlternate(model, alternate string) {
	t := self.world.t
	t.Helper()
	settings, err := json.Marshal(map[string]any{"alternates": map[string][]string{model: {alternate}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.app.Models().SetSettings(string(settings)); err != nil {
		t.Fatalf("%s names %s as the alternate for %s: %v", self.name, alternate, model, err)
	}
}

// Engy serves the next call of an agent on SayGM's model, under the person's alternates, and the app says why.
func (self *userOvrDesk) moves(ctx context.Context, agent sidecar.HarnessAgent, prompt, answer, note string) {
	world := self.world
	world.t.Helper()
	asked, served := len(world.saygm.Calls()), len(world.provider.Calls())
	world.provider.Script(userOvrAnswer(answer))
	self.prompt(agent, prompt)
	self.answered(ctx, agent, answer, userOvrEngyFlash)
	self.events.await(ctx, world.t, "the note that engy answered", agent.Id(), 1, parMoved(note))
	self.settled(ctx)
	if saygm, engy := len(world.saygm.Calls())-asked, len(world.provider.Calls())-served; saygm != 0 || engy != 1 {
		world.t.Errorf("%s's moved call reached SayGM %d times and engy %d, want none and one", agent.Name(), saygm, engy)
	}
}

// The next call of an agent whose model names no alternate is refused with words, and its run offers another model.
func (self *userOvrDesk) refused(ctx context.Context, agent sidecar.HarnessAgent, model, prompt, words string) {
	world := self.world
	world.t.Helper()
	signed, asked := world.signer.sign.Load(), len(world.saygm.Calls())
	self.prompt(agent, prompt)
	request := self.failure(ctx, agent, model, sidecar.InferErrorModelRefused, words)
	if !slices.Contains(request.Options, sidecar.HarnessFailureAnotherModel) {
		world.t.Errorf("%s's run offers %q, and no other model", agent.Name(), request.Options)
	}
	self.dismiss(ctx, agent, request)
	if world.signer.sign.Load() != signed || len(world.saygm.Calls()) != asked {
		world.t.Errorf("%s's refused call was signed or sent", agent.Name())
	}
}

// SayGM serves an agent's next call as declared.
func (self *userOvrDesk) serves(ctx context.Context, agent sidecar.HarnessAgent, model, prompt, answer string) {
	self.world.t.Helper()
	self.world.saygm.Script(userOvrAnswer(answer))
	self.prompt(agent, prompt)
	self.answered(ctx, agent, answer, model)
	self.settled(ctx)
}

// The model picker and ur models show each of SayGM's models greyed, in words, and engy's as before.
func (self *userOvrDesk) checkGreyed(ctx context.Context, words string) {
	t := self.world.t
	t.Helper()
	view := readUserBotAgentsJson[sidecar.InferPicker](t, func() (string, error) { return self.app.Models().Picker(string(sidecar.PickerChat), true) })
	for model, disabled := range map[string]string{userOvrSaygmFlash: words, userOvrSaygmR2: words, userOvrEngyFlash: ""} {
		if row := view.Entry(model); row == nil || row.Disabled != disabled {
			t.Errorf("%s's picker shows %s as %+v, want it to say %q", self.name, model, row, disabled)
		}
	}
	greyed, printed := 0, self.checkPrints(ctx, nil, "models", "--all")
	for _, line := range strings.Split(printed, "\n") {
		if !strings.Contains(line, " · "+words) {
			continue
		}
		if greyed++; !strings.Contains(line, "saygm-") {
			t.Errorf("ur models on %s's laptop says %q of another provider's model: %s", self.name, words, line)
		}
	}
	if greyed != len(userOvrModels()) {
		t.Errorf("ur models on %s's laptop says %q of %d models, want SayGM's %d:\n%s", self.name, words, greyed, len(userOvrModels()), printed)
	}
}

// A client changed to skip its own checks asks the broker for a SayGM call, which refuses it with reason and signs
// nothing.
func (self *userOvrWorld) checkBrokerRefuses(ctx context.Context, caller *directComputeCaller, reason string) {
	self.t.Helper()
	catalog := &protocol.InferCatalogAnswer{}
	if err := caller.Broker.Get(ctx, "/v1/catalog", catalog, 0); err != nil {
		self.t.Fatal(err)
	}
	request := self.stoppedInference()
	request.Model, request.CatalogVersion = userOvrSaygmFlash, catalog.GetVersion()
	signed := self.signer.sign.Load()
	answer := &protocol.InferAuthorizeAnswer{}
	err := caller.Broker.Post(ctx, "/v1/infer/authorize", request, answer, 0)
	var refusal *sidecar.ComputeServiceError
	if !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalModelRefused) || refusal.Reason != reason {
		self.t.Errorf("the broker answered a changed client's SayGM call with %v, %v, want %s", answer, err, reason)
	}
	if self.signer.sign.Load() != signed {
		self.t.Error("the broker signed a changed client's SayGM call")
	}
}

// Everyone, the broker included, has the policy as device last saw it.
func (self *userOvrTeam) follow(ctx context.Context, caller *directComputeCaller) {
	t := self.world.t
	t.Helper()
	if err := self.Sync(ctx, caller.device.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	self.world.awaitCaller(ctx, caller.device)
}

// The broker's projection of the signed compute block stops the direct calls of providers alone.
func (self *userOvrTeam) checkStopped(label string, providers ...string) {
	t := self.world.t
	t.Helper()
	snapshot, state := self.world.cache.State(self.networkId)
	if state != sidecar.AclGateLoaded || snapshot == nil {
		t.Fatalf("%s: the broker has no policy of the team: %v", label, state)
	}
	if stopped := snapshot.Acl.Rows().GetComputeRows().GetDirectStopped(); !slices.Equal(stopped, providers) {
		t.Errorf("%s: the policy stops the direct calls of %q, want %q", label, stopped, providers)
	}
}

// Whether the network's projection in Redis pauses SayGM.
func (self *userOvrTeam) projectsPause(ctx context.Context) bool {
	t := self.world.t
	t.Helper()
	redis, err := self.world.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	_, found, err := redis.HashGet(ctx, computemodel.ComputeProjectionKey(self.networkId), "provider_paused:3")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Flushes the network's projection, and has Postgres rebuild it.
func (self *userOvrTeam) loseCache(ctx context.Context) {
	world := self.world
	world.t.Helper()
	if err := world.clearLedgerProjection(ctx, self.WorldNetwork); err != nil {
		world.t.Fatal(err)
	}
	if self.projectsPause(ctx) {
		world.t.Error("the flushed projection still pauses SayGM")
	}
	if rebuilt, err := computeledger.ComputeRebuild(world.env, ctx, world.computeLedgerWorld.settings, self.networkId, world.ledger.budgets); err != nil || !rebuilt {
		world.t.Fatalf("rebuild the team's projection: %t, %v", rebuilt, err)
	}
}

// Brings the schedule to at, a later day. URnetwork's sitting has filed that day's policy tickets, each device fetches
// them, and the broker starts again, since its own hourly reads follow the wall clock.
func (self *userOvrTeam) advanceDay(ctx context.Context, at time.Time) {
	world := self.world
	t := world.t
	t.Helper()
	world.advanceTo(at)
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: world.policy.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Sit(batch)
	world.restartBroker(ctx)
	for _, caller := range []*directComputeCaller{self.ana.caller, self.ana.phone.caller, self.cleo.caller} {
		if err := caller.policyDevice.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("%s reads the day's policy ticket: %v", caller.device.Name, err)
		}
		world.awaitCaller(ctx, caller.device)
	}
	if world.tee != nil {
		world.tee.readAccount(ctx, world.directComputeWorld, world.tee.teeSettings.AccountMicroUsd)
	}
}
