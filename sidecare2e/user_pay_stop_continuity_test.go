//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-7 uses an enrolled caller, the private primary and the ordinary
// admission handlers. The local Harness gets a scripted model only.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The same caller retries both authorizations after the broker restarts.
// A local Harness turn must still write the requested checklist.
func TestE2eUserPay7BrokerStop(t *testing.T) {
	qualification := readTierQualification(t, "PAY-7", "default", 1)
	runUserPay7Compute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		caller := world.addCallers(ctx, "pay7-admission", 1)[0]
		world.confirmDirect(ctx, caller)
		client := world.client(caller.device)
		funded, err := client.Balance(ctx)
		if err != nil || funded == nil || funded.BalanceNanoUsd != directFixtureFunding || funded.HeldNanoUsd != 0 {
			t.Fatalf("expected the enrolled buyer's unspent credit: %+v, %v", funded, err)
		}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		stop := computeservice.NewComputeChainStop(db)
		before, err := stop.Status(ctx)
		if err != nil || before == nil || before.Revision%2 != 0 {
			t.Fatalf("expected an open payment gate: %+v, %v", before, err)
		}
		incident, err := stop.Set(ctx, "operator-one", "private authorization stop")
		if err != nil || incident == nil || incident.Revision != before.Revision+1 {
			t.Fatalf("set payment stop: %+v, %v", incident, err)
		}

		inference := world.stoppedInference()
		search := userPayStoppedSearch(t, world)
		world.requireStoppedAuthorizations(ctx, caller, inference, search)
		bindUserPay7Record(t, caller)
		local, closeLocal := openPay3WalletLocalHarness(ctx, t, caller.device.Sidecar(), model)
		defer closeLocal()
		local(funded.State)

		first := world.engine
		if err := world.Stop(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		world.awaitBroker(ctx)
		if world.engine == first {
			t.Fatal("a restarted broker reused its previous engine")
		}
		world.awaitCaller(ctx, caller.device)
		requireUserPayStopped(ctx, t, computeservice.NewComputeChainStop(db), userPayGammaConfig(t), incident)
		world.requireStoppedAuthorizations(ctx, caller, inference, search)
		freshInference := world.stoppedInference()
		freshSearch := userPayStoppedSearch(t, world)
		if bytes.Equal(inference.RequestId, freshInference.RequestId) || bytes.Equal(search.RequestId, freshSearch.RequestId) ||
			inference.Nonce == freshInference.Nonce || bytes.Equal(search.SealedPayee, freshSearch.SealedPayee) {
			t.Fatal("the fresh calls reused their request identity, nonce or sealed payee")
		}
		world.requireStoppedAuthorizations(ctx, caller, freshInference, freshSearch)
		if qualification.chaos {
			world.restartPayBroker(ctx, caller, qualification)
			requireUserPayStopped(ctx, t, computeservice.NewComputeChainStop(db), userPayGammaConfig(t), incident)
			world.requireStoppedAuthorizations(ctx, caller, freshInference, freshSearch)
		}
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.Version != funded.Version || after.BalanceNanoUsd != funded.BalanceNanoUsd ||
			after.AvailableNanoUsd != funded.AvailableNanoUsd || after.HeldNanoUsd != 0 {
			t.Fatalf("a paused authorization or local turn changed the wallet: %+v, %v", after, err)
		}
	})
	qualification.finish(t)
}

// The stop lands while a paid answer streams to Dana's Harness. That answer ends and is charged as it would have been,
// the next one is told that paid models are paused, and her local model and her own plan keep answering. Once two
// operators clear it the paid model answers again.
func TestE2eUserPay7Harness(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-7 Harness")
	qualification := readTierQualification(t, "PAY-7", "default", 1)
	runUserPay7Compute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		caller := world.addCallers(ctx, "dana-paused-model", 1)[0]
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		running := caller.device.Sidecar()
		companies.connect(t, ctx, caller.EnrolledDirectInferTest, running)
		world.confirmDirect(ctx, caller)
		record := bindUserPay7Record(t, caller)
		router, err := running.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		harness, agent := newUserDirectHarness(t, ctx, running, router, record.Writer())
		defer harness.UiBroker().AttachPerson(agent.Run().Id())()
		events := make(chan *sidecar.HarnessEvent, 256)
		defer agent.Subscribe(func(event *sidecar.HarnessEvent) { events <- event })()
		closing := world.World.settings.CaseClose
		closing.settings.Privacy.UnshownKindReasons["prompt"] = "it stays in Dana's own session, which this case does not print"
		ask := func(prompt string) {
			t.Helper()
			closing.Plant(closing.currentCapture(), "prompt", prompt)
			promptUserDirectHarness(t, ctx, agent, prompt)
		}
		requireEnded := func(what string) {
			t.Helper()
			settled := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
			var outcome struct{ StopReason string }
			if encoded, err := settled.Json(); err != nil || json.Unmarshal(encoded, &outcome) != nil || outcome.StopReason != sidecar.HarnessStopEnded {
				t.Fatalf("%s left the terminal event %s", what, encoded)
			}
		}
		requireWallet := func(balance int64) *sidecar.ComputeBalance {
			t.Helper()
			view, err := world.client(caller.device).Balance(ctx)
			if err != nil || view == nil || view.BalanceNanoUsd != balance || view.AvailableNanoUsd != balance || view.HeldNanoUsd != 0 {
				t.Fatalf("Dana's wallet is %+v, want %d and no hold: %v", view, balance, err)
			}
			return view
		}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		stop := computeservice.NewComputeChainStop(db)

		if err := agent.SetModel(directFixtureModel); err != nil {
			t.Fatal(err)
		}
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		streaming := directFixtureTurn()
		streaming.Stall = stall
		world.provider.Script(streaming)
		ask("Start the paid answer the stop will find streaming.")
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the streaming answer: %v", ctx.Err())
		}
		world.heldDirect(ctx, caller, directFixtureHold)
		incident, err := stop.Set(ctx, "operator-one", "private stop during an answer")
		if err != nil || incident == nil || incident.Revision%2 != 1 {
			t.Fatalf("set payment stop: %+v, %v", incident, err)
		}
		world.heldDirect(ctx, caller, directFixtureHold)
		stall.Release()
		requireEnded("the answer the stop found streaming")
		checkUserDirectCharge(t, ctx, world, caller, world.keptDirectCall(caller, 1))
		funded := requireWallet(directFixtureFunding - directFixtureCharge)

		asked := world.authorizeCount.Load()
		signed := world.signer.sign.Load()
		ask("Ask the paid model again while payments are stopped.")
		refused := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventUiRequest).UiRequest()
		if refused == nil || refused.Method != sidecar.HarnessUiSelect || !strings.Contains(refused.Title, string(sidecar.InferErrorPaused)) {
			t.Fatalf("the Harness did not tell Dana that paid models are paused: %+v", refused)
		}
		if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: refused.Id, Cancelled: true}); err != nil {
			t.Fatal(err)
		}
		awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
		if world.authorizeCount.Load() == asked || world.signer.sign.Load() != signed || len(world.provider.Calls()) != 1 {
			t.Fatalf("the paused prompt reached the broker %d times, signed %d times and made %d provider calls",
				world.authorizeCount.Load()-asked, world.signer.sign.Load()-signed, len(world.provider.Calls())-1)
		}
		if paused := requireWallet(funded.BalanceNanoUsd); paused.Version != funded.Version {
			t.Fatalf("the paused prompt moved the wallet from %+v to %+v", funded, paused)
		}

		if err := companies.grok.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Your plan answered."},
			Usage: computetest.FakeInferenceUsage{InputTokens: 40, OutputTokens: 8}}); err != nil {
			t.Fatal(err)
		}
		if err := agent.SetModel("grok-judge-off"); err != nil {
			t.Fatalf("switch to the plan the refusal names: %v", err)
		}
		ask("Ask Dana's own plan instead.")
		requireEnded("the plan's answer under the stop")
		if companies.grok.Remaining() != 0 || userReviewRequests(t, companies.grok) != 1 {
			t.Fatalf("Dana's plan answered %d requests", userReviewRequests(t, companies.grok))
		}
		local, closeLocal := openPay3WalletLocalHarness(ctx, t, running, model)
		defer closeLocal()
		local(funded.State)
		if after := requireWallet(funded.BalanceNanoUsd); after.Version != funded.Version {
			t.Fatalf("the plan and the local model moved the wallet from %+v to %+v", funded, after)
		}
		if qualification.chaos {
			world.restartPayBroker(ctx, caller, qualification)
		}
		requireUserPayStopped(ctx, t, stop, userPayGammaConfig(t), incident)

		clearUserPayIncident(ctx, t, stop, incident)
		if err := agent.SetModel(directFixtureModel); err != nil {
			t.Fatal(err)
		}
		world.provider.Script(directFixtureTurn())
		ask("Ask the paid model once payments are back.")
		requireEnded("the paid answer after the clear")
		checkUserDirectCharge(t, ctx, world, caller, world.keptDirectCall(caller, 2))
		requireWallet(directFixtureFunding - 2*directFixtureCharge)
	})
	qualification.finish(t)
}

// The direct compute world with evs taking versionless files, which a plan's sign-in is kept in, ended in the shared
// close.
func runUserPay7Compute(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	runUserPlanCompute(t, "PAY-7", run)
}

// The same world for another case, whose close names it.
func runUserPlanCompute(t *testing.T, caseId string, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	runUserPlanComputeUnder(t, newTierClose(t, caseId, false), run)
}

// The same world under a close that its case opened, whose first canary is a note of another network.
func runUserPlanComputeUnder(t *testing.T, closing *caseClose, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		closing.join(settings)
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		closing.tierNote(ctx, t, world.addNetwork(ctx, "dana-note", 1, nil))
		run(ctx, newDirectComputeWorld(t, ctx, world))
		closing.finish(ctx, t)
	})
}

// Binds the caller's record to its member's log and vault, where its Harness claims its sessions.
func bindUserPay7Record(t testing.TB, caller *directComputeCaller) *sidecar.SidecarRecord {
	t.Helper()
	running := caller.device.Sidecar()
	record, err := running.Record()
	if err == nil {
		err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
	}
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Construct a fresh sealed payee using only an ephemeral recipient and the
// test chain. The stop must take precedence over trying to obtain a ticket.
func userPayStoppedSearch(t testing.TB, world *directComputeWorld) *protocol.ComputeSearchAuthorizeRequest {
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: world.clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	key, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	payee := computetest.NewFakeEvmKey(t.Name(), "search payee").Address()
	id := sidecar.NewId()
	nonce := sha256.Sum256(id.Bytes())
	binding := &sidecar.WebSearchSealBinding{Engine: sidecar.WebSearchEngineParallel, Amount: 1, Asset: sidecar.WebSearchAddress(base.Usdc()), Network: base.Network()}
	sealed, _, err := sidecar.WebSearchSealPayee(key.PublicKey(), &protocol.SearchPayee{
		PayTo: payee[:], Nonce: nonce[:],
	}, binding, sidecar.DefaultWebSearchSettings())
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.ComputeSearchAuthorizeRequest{
		RequestId: id.Bytes(), Attempt: 1, CatalogVersion: 1, SealedPayee: sealed,
		Amount: binding.Amount, Asset: binding.Asset[:], Network: binding.Network, Engine: binding.Engine,
	}
}

// Capture the nonce together with the request ID and body. A retry uses
// this exact message even when the replacement broker starts later.
func (self *directComputeWorld) stoppedInference() *protocol.InferAuthorizeRequest {
	digest := sha256.Sum256([]byte("{}"))
	return &protocol.InferAuthorizeRequest{
		RequestId: sidecar.NewId().Bytes(), Model: directFixtureModel, CatalogVersion: 1, BodySha256: digest[:],
		MaxInputTokens: 1000, MaxOutputTokens: 500, Nonce: self.clock.Now().UnixNano(),
	}
}

// Require a paused response from each route, with neither credentials nor
// a paid operation. An unavailable signer would return a different code.
func (self *directComputeWorld) requireStoppedAuthorizations(ctx context.Context, caller *directComputeCaller, inference *protocol.InferAuthorizeRequest, search *protocol.ComputeSearchAuthorizeRequest) {
	t := self.t
	t.Helper()
	assertPaused := func(path string, request, reply proto.Message) {
		t.Helper()
		body := proto.Clone(request)
		err := caller.Broker.Post(ctx, path, body, reply, 0)
		if !proto.Equal(body, request) {
			t.Fatalf("the caller changed the stored authorization body on %s", path)
		}
		var refusal *sidecar.ComputeServiceError
		if !errors.As(err, &refusal) || refusal.Route != "POST "+path || refusal.Status != http.StatusServiceUnavailable ||
			refusal.Code != string(computeservice.ComputeRefusalPaused) || refusal.Reason != "" ||
			refusal.RetryAfter != self.settings.PausedRetryAfter || proto.Size(reply) != 0 {
			t.Fatalf("%s did not return a paused refusal without credentials: %v", path, err)
		}
	}
	assertPaused("/v1/infer/authorize", inference, &protocol.InferAuthorizeAnswer{})
	assertPaused("/v1/search/authorize", search, &protocol.ComputeSearchAuthorizeResponse{})
	// a device asks this before a query leaves
	var refusal *sidecar.ComputeServiceError
	if err := caller.Broker.Get(ctx, "/v1/search/admission", nil, 0); !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalPaused) {
		t.Fatalf("the question before a search was answered %v under the stop, want paused", err)
	}
	self.ledger.stateLock.Lock()
	holds := len(self.ledger.holds)
	self.ledger.stateLock.Unlock()
	if holds != 0 || self.signer.sign.Load() != 0 || len(self.provider.Calls()) != 0 {
		t.Fatal("paused direct authorization held, signed or reached the provider")
	}
	self.heldDirect(ctx, caller, 0)
}
