//go:build sidecar_pending

// Exercise the paged device list over current, moved and revoked identities.
package model

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/server"
)

// A child contributes its current sidecar id only to its own listed parent.
// Exclude other networks, stale generations, inactive clients and revoked peers.
func TestNetworkClientSidecarsOnTheListedDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		user := testProFeaturesNetwork(t, ctx, "pairedmenu")
		networkId := user.ByJwt.NetworkId
		deviceId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), deviceId, "desk", "")
		bind := func(record *SidecarBindingRecord, child bool) {
			if child {
				Testing_CreateDevice(ctx, networkId, server.NewId(), record.ClientId, "sidecar", "")
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET source_client_id = $1 WHERE client_id = $2", deviceId, record.ClientId))
				})
			}
			if outcome, _ := BindSidecarIdentity(ctx, record, server.NowUtc()); outcome != SidecarBindAppended {
				t.Fatalf("binding failed: %s", outcome)
			}
		}
		direct := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		direct.ClientId = deviceId
		bind(direct, false)
		child := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		bind(child, true)
		moved := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		bind(moved, true)
		bind(testSidecarBindingRecord(t, networkId, moved.SidecarId, moved.IdentityPublicKey, 2), false)
		revoked := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		bind(revoked, true)
		if !SetSidecarIdentityRevoked(ctx, revoked.SidecarId, server.NowUtc()) {
			t.Fatal("revoke failed")
		}
		bind(testSidecarBindingRecord(t, server.NewId(), server.NewId(), testSidecarKey(t), 1), true)
		inactive := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		bind(inactive, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET active = false WHERE client_id = $1", inactive.ClientId))
		})
		result, err := ListNetworkClients(&ListNetworkClientsArgs{Limit: "1"}, user)
		if err != nil || len(result.Clients) != 1 || result.NextCursor != nil || result.Clients[0].ClientId != deviceId {
			t.Fatalf("devices changed: %+v %v", result, err)
		}
		got := result.Clients[0].SidecarIds
		if len(got) != 2 || !slices.Contains(got, direct.SidecarId) || !slices.Contains(got, child.SidecarId) {
			t.Fatalf("wrong bindings: %v", got)
		}
		hidden, err := ListNetworkClients(&ListNetworkClientsArgs{ClientId: child.ClientId.String()}, user)
		if err != nil || len(hidden.Clients) != 0 {
			t.Fatalf("a child became directly visible: %+v %v", hidden, err)
		}

		// The lookahead client that supplies a cursor is never part of this
		// page's bindings, regardless of how the client ids sort.
		other := testSidecarBindingRecord(t, networkId, server.NewId(), testSidecarKey(t), 1)
		Testing_CreateDevice(ctx, networkId, server.NewId(), other.ClientId, "tablet", "")
		bind(other, false)
		expected := map[server.Id][]server.Id{deviceId: got, other.ClientId: {other.SidecarId}}
		cursor := ""
		for page := range 2 {
			result, err = ListNetworkClients(&ListNetworkClientsArgs{Limit: "1", Cursor: cursor}, user)
			if err != nil || len(result.Clients) != 1 || (result.NextCursor != nil) != (page == 0) {
				t.Fatalf("page %d changed: %+v %v", page, result, err)
			}
			row := result.Clients[0]
			want, ok := expected[row.ClientId]
			if !ok || !slices.Equal(row.SidecarIds, want) {
				t.Fatalf("page %d: got %v, want %v", page, row.SidecarIds, want)
			}
			delete(expected, row.ClientId)
			if result.NextCursor != nil {
				cursor = *result.NextCursor
			}
		}
	})
}
