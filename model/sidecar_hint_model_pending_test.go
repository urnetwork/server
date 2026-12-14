//go:build sidecar_pending

package model

// POST /sidecar/hint's targets on MG1's tables (D-PROTO-24; sidecar_identity, sidecar_identity_binding and
// network_client): each named sidecar's newest binding's client while its identity is active and the caller's
// network's and that client is one of the network's active clients. Another network's sidecar, a revoked one, one
// whose newest client was removed, one whose client is another network's and one api never bound are absent alike.
// The model does not verify signatures, so the bindings carry synthetic bytes (sidecar_identity_model_test.go).

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// Binds a new generation of sidecarId under identityKey to a new client of clientNetworkId, and answers that client.
func testSidecarHintBind(t testing.TB, ctx context.Context, networkId server.Id, clientNetworkId server.Id, sidecarId server.Id, identityKey []byte, generation int64) server.Id {
	t.Helper()
	record := testSidecarBindingRecord(t, networkId, sidecarId, identityKey, generation)
	Testing_CreateDevice(ctx, clientNetworkId, server.NewId(), record.ClientId, "synthetic", "synthetic")
	if outcome, _ := BindSidecarIdentity(ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
		t.Fatalf("generation %d: %s", generation, outcome)
	}
	return record.ClientId
}

func TestSidecarHintTargetsAreTheNetworksOwnActiveClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, otherNetworkId := server.NewId(), server.NewId()

		own := server.NewId()
		ownClientId := testSidecarHintBind(t, ctx, networkId, networkId, own, testSidecarKey(t), 1)

		// a sidecar that bound again: its newest generation's client
		moved := server.NewId()
		movedKey := testSidecarKey(t)
		testSidecarHintBind(t, ctx, networkId, networkId, moved, movedKey, 1)
		movedClientId := testSidecarHintBind(t, ctx, networkId, networkId, moved, movedKey, 2)

		// one whose newest client was removed, while its older one is still active
		removed := server.NewId()
		removedKey := testSidecarKey(t)
		testSidecarHintBind(t, ctx, networkId, networkId, removed, removedKey, 1)
		removedClientId := testSidecarHintBind(t, ctx, networkId, networkId, removed, removedKey, 2)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, removedClientId))
		})

		other := server.NewId()
		testSidecarHintBind(t, ctx, otherNetworkId, otherNetworkId, other, testSidecarKey(t), 1)

		revoked := server.NewId()
		testSidecarHintBind(t, ctx, networkId, networkId, revoked, testSidecarKey(t), 1)
		if !SetSidecarIdentityRevoked(ctx, revoked, server.NowUtc()) {
			t.Fatal("not revoked")
		}

		// an identity of this network whose client is another network's: no client of the caller's network
		stray := server.NewId()
		testSidecarHintBind(t, ctx, networkId, otherNetworkId, stray, testSidecarKey(t), 1)

		unknown := server.NewId()

		clientIds, err := GetSidecarHintTargetClients(ctx, networkId, []server.Id{own, moved, removed, other, revoked, stray, unknown, own})
		if err != nil {
			t.Fatal(err)
		}
		if len(clientIds) != 2 || clientIds[own] != ownClientId || clientIds[moved] != movedClientId {
			t.Fatalf("targets %v, want the network's own sidecar and the moved one's newest client", clientIds)
		}
		// the other network asks: its own sidecar alone, and nothing of this network's
		clientIds, err = GetSidecarHintTargetClients(ctx, otherNetworkId, []server.Id{own, moved, other, stray})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := clientIds[other]; len(clientIds) != 1 || !ok {
			t.Fatalf("the other network's targets %v", clientIds)
		}
		if empty, err := GetSidecarHintTargetClients(ctx, networkId, nil); err != nil || len(empty) != 0 {
			t.Errorf("no ids: %v %v", empty, err)
		}
	})
}
