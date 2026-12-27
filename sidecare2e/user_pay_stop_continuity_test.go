//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-7 uses an enrolled caller, the private primary and the ordinary
// admission handlers. The local Harness gets a scripted model only.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The same caller retries both authorizations after the broker restarts.
// A local Harness turn must still write the requested checklist.
func TestE2eUserPay7BrokerStop(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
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
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.Version != funded.Version || after.BalanceNanoUsd != funded.BalanceNanoUsd ||
			after.AvailableNanoUsd != funded.AvailableNanoUsd || after.HeldNanoUsd != 0 {
			t.Fatalf("a paused authorization or local turn changed the wallet: %+v, %v", after, err)
		}
	})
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
	self.ledger.stateLock.Lock()
	holds := len(self.ledger.holds)
	self.ledger.stateLock.Unlock()
	if holds != 0 || self.signer.sign.Load() != 0 || len(self.provider.Calls()) != 0 {
		t.Fatal("paused direct authorization held, signed or reached the provider")
	}
	self.heldDirect(ctx, caller, 0)
}
