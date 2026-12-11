package model

// A deleted account's sign-up acquisition (network_acquisition) goes with it:
// the deletion cleanup's first run removes the row, and another network's row
// stays. Every value is synthetic.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The network's acquisition rows.
func networkAcquisitionDeletionTestCount(t testing.TB, ctx context.Context, networkId server.Id) int64 {
	t.Helper()
	var count int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_acquisition WHERE network_id = $1`, networkId).Scan(&count))
	})
	return count
}

func TestDeletedNetworkCleanupRemovesTheSignupAcquisition(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-acq-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-acq-live-"+server.NewId().String()[24:])
		for _, networkId := range []server.Id{fixture.NetworkId, live.NetworkId} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_acquisition (network_id, channel, utm_source, landing_path, create_time)
						VALUES ($1, 'web', 'newsletter', '/', $2)
					`,
					networkId,
					server.NowUtc(),
				))
			})
		}

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		if count := networkAcquisitionDeletionTestCount(t, ctx, fixture.NetworkId); count != 0 {
			t.Fatalf("the deleted network keeps %d acquisition rows", count)
		}
		if count := networkAcquisitionDeletionTestCount(t, ctx, live.NetworkId); count != 1 {
			t.Fatalf("the live network has %d acquisition rows, want its 1", count)
		}
	})
}
