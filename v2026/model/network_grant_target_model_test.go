package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A live network passes. Every other id is refused, and the refusal says what
// the id is: a user's id names the network the user administers, a deleted
// network's id its deletion time, and an id that names nothing only that.
func TestLiveNetworkRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		refusal := func(id server.Id) (refusal string) {
			server.Tx(ctx, func(tx server.PgTx) {
				refusal = LiveNetworkRefusal(ctx, tx, id)
			})
			connect.AssertEqual(t, GetLiveNetworkRefusal(ctx, id), refusal)
			return
		}

		userId := server.NewId()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "live-network-refusal", userId)
		connect.AssertEqual(t, refusal(networkId), "")
		connect.AssertEqual(
			t,
			refusal(userId),
			"no network has id "+userId.String()+": it is the id of a user, the admin of network "+
				networkId.String()+" (live-network-refusal); name the network's id, not its admin's",
		)

		// a user whose network is gone
		orphanUserId := server.NewId()
		orphanNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, orphanNetworkId, "live-network-refusal-orphan", orphanUserId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE network_id = $1`, orphanNetworkId))
		})
		connect.AssertEqual(t, refusal(orphanUserId), "no network has id "+orphanUserId.String()+": it is the id of a user who administers no network")

		// a deleted network, also one whose row an inconsistent deletion left
		deletedId := server.NewId()
		deleteTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		server.Tx(ctx, func(tx server.PgTx) {
			RecordNetworkDeletionInTx(tx, ctx, deletedId, NetworkDeletionSourceAccount, deleteTime)
			RecordNetworkDeletionInTx(tx, ctx, networkId, NetworkDeletionSourceAccount, deleteTime)
		})
		connect.AssertEqual(t, refusal(deletedId), "no network has id "+deletedId.String()+": that network was deleted at 2026-11-20T12:00:00Z")
		connect.AssertEqual(t, refusal(networkId), "no network has id "+networkId.String()+": that network was deleted at 2026-11-20T12:00:00Z")

		unknownId := server.NewId()
		connect.AssertEqual(t, refusal(unknownId), "no network has id "+unknownId.String())
	})
}
