//go:build sidecar_pending

// PAY-7 exercises both stores through the private T3 fixture. The real
// isolated payer uses synthetic keys and two in-memory Base sources.
package computet3

import (
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Losing an acknowledgment must neither resume signing nor authorize
// the primary to report successful delivery. A restart retries the same stop.
func TestPayChainStopReachesSearchSigner(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ctx := t3.ctx
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		defer func() { world.signer.Close() }()
		// an engine that makes an address for each search is paid once a facilitator is recorded
		if err := world.signer.AddFacilitator(ctx, sidecar.WebSearchAddress(computetest.NewFakeEvmKey("pay-seven", "facilitator").Address())); err != nil {
			t.Fatal(err)
		}
		world.settle()
		primary := computeservice.NewComputeChainStop(t3.db)
		state, err := primary.Status(ctx)
		if err != nil || state == nil || state.Revision != 0 || world.signer.Stopped() {
			t.Fatalf("initial state: %+v, %v", state, err)
		}
		payee := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("pay-seven", "payee").Address())
		if _, signed := world.sign("served", "served", payee); signed == nil {
			t.Fatal("the initial search payment was refused")
		}
		stop, err := primary.Set(ctx, "operator-one", "private search signer alarm")
		if err != nil || stop == nil || stop.Revision != state.Revision+1 {
			t.Fatalf("stop: %+v, %v", stop, err)
		}
		reply, err := world.signer.OperatorStop(ctx, stop.Revision)
		if err != nil || reply == nil || reply.Revision == nil || reply.GetRevision() != stop.Revision || !world.signer.Stopped() {
			t.Fatalf("apply the primary revision: %+v, %v", reply, err)
		}
		refuse := func() {
			t.Helper()
			for _, ticket := range []string{"served", "fresh"} {
				answer, signed := world.sign(ticket, ticket, payee)
				if signed != nil || answer == nil || answer.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED || len(answer.GetSealedAuthorization()) != 0 {
					t.Fatalf("received an authorization on %s after the stop", ticket)
				}
			}
			if rows := t3.queryInt("SELECT count(*) FROM search_signer_nonce"); rows != 1 {
				t.Fatalf("stopped payer holds %d nonces, want the original one", rows)
			}
		}
		refuse()
		// Drop the first reply. Both processes must recover from the stores.
		world.signer.Close()
		world.start()
		primary = computeservice.NewComputeChainStop(t3.db)
		pending, err := primary.Status(ctx)
		if err != nil || pending == nil || pending.IncidentId != stop.IncidentId || pending.SignerRevision == stop.Revision {
			t.Fatalf("missing reply was counted: %+v, %v", pending, err)
		}
		if !world.signer.Stopped() || t3.queryInt("SELECT revision FROM search_signer_operator_stop") != stop.Revision {
			t.Fatal("signer lost its stop across restart")
		}
		stale, err := world.signer.OperatorStop(ctx, state.Revision)
		if err != nil || stale == nil || stale.Revision == nil || stale.GetRevision() != stop.Revision || !world.signer.Stopped() {
			t.Fatalf("the earlier decision displaced the stop: %+v, %v", stale, err)
		}
		refuse()
		if err := primary.Acknowledge(ctx, stop.Revision+1); err == nil {
			t.Fatal("future reply acknowledged a current stop")
		}
		retry, err := world.signer.OperatorStop(ctx, stop.Revision)
		if err != nil || retry == nil || retry.Revision == nil || retry.GetRevision() != stop.Revision || retry.GetAutomaticStop() {
			t.Fatalf("the retry did not carry the exact stop: %+v, %v", retry, err)
		}
		if err := primary.Acknowledge(ctx, retry.GetRevision()); err != nil {
			t.Fatal(err)
		}
		acked, err := primary.Status(ctx)
		if err != nil || acked == nil || acked.SignerRevision != stop.Revision || acked.Revision != stop.Revision || acked.IncidentId != stop.IncidentId {
			t.Fatalf("unexpected acknowledgment: %+v, %v", acked, err)
		}
		refuse()
	})
}
