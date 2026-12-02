//go:build sidecar_pending

package model

// The account deletion cleanup and the sidecar's rows (network_deletion_cleanup_sidecar.go): a client's owner row goes
// with it, and a live preservation hold keeps the rows it covers until it ends.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Writes an owner row for each of the fixture's clients.
func addDeletedNetworkFixtureOwnerRows(t testing.TB, fixture *Testing_DeletedNetworkFixture) {
	t.Helper()
	ctx := t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		for _, clientId := range fixture.ClientIds {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client_owner (client_id, owner_user_id) VALUES ($1, $2)`,
				clientId, fixture.UserId,
			))
		}
	})
}

// A deleted account's clients take their owner rows with them (§7.7): the rows stay while the clients wait for their
// hard delete and go with them, and another network's stay.
func TestDeletedNetworkCleanupRemovesOwnerRowsWithTheirClients(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		addDeletedNetworkFixtureOwnerRows(t, fixture)
		addDeletedNetworkFixtureOwnerRows(t, live)
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture)["network_client_owner"], int64(2))

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		if result.Complete || result.NextClientDueTime == nil {
			t.Fatalf("first run = %+v, want clients waiting for the client delay", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture)["network_client_owner"], int64(2))

		deactivateTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0])
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
		if !result.Complete {
			t.Fatalf("the run after the client delay = %+v, want complete", result)
		}
		connect.AssertEqual(t, result.RowCounts["network_client_owner"], int64(2))
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, live)["network_client_owner"], int64(2))
	})
}

// A live preservation hold keeps what it covers of a deleted network (§21.9): its clients go inactive, its rows no
// hold covers go at once, and its API keys, its auth codes, its clients with what is keyed by them and its devices
// wait past the client delay, a batch of many networks leaving it alone too. Once the hold has ended a run removes
// them all.
func TestDeletedNetworkCleanupWaitsForAHold(t *testing.T) {
	requireLegalHoldTables(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-held-"+server.NewId().String()[24:])
		addDeletedNetworkFixtureOwnerRows(t, fixture)
		holdEndTime := server.NowUtc().AddDate(0, 0, 90)
		testRetentionHold(t, ctx, fixture.NetworkId, server.NowUtc().Add(-time.Hour), holdEndTime)
		rowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		now := server.NowUtc()
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		if result.Complete || result.More || result.NextClientDueTime == nil || !result.NextClientDueTime.Equal(now.Add(settings.HoldCheckInterval)) {
			t.Fatalf("the held network's first run = %+v, want its next look at the hold", result)
		}
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(2))
		connect.AssertEqual(t, result.RowCounts["account_preferences"], int64(1))

		requireHeld := func() {
			t.Helper()
			rows := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
			for _, table := range []string{
				"account_api_key", "auth_code", "auth_code_role",
				"network_client", "network_client_owner", "network_client_connection", "network_client_location",
				"device",
			} {
				if rows[table] != rowsBefore[table] || rows[table] == 0 {
					t.Fatalf("the hold keeps %d %s rows, want the %d there were", rows[table], table, rowsBefore[table])
				}
			}
			connect.AssertEqual(t, rows["network_client_active"], int64(0))
			connect.AssertEqual(t, rows["account_preferences"], int64(0))
			connect.AssertEqual(t, rows["network_referral_code"], int64(0))
		}
		requireHeld()

		// past the client delay, and in a pass over many networks, the hold still keeps them
		deactivateTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0])
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
		if result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("the held network's run past the client delay = %+v, want nothing deleted", result)
		}
		if removed := RemoveDeletedNetworksRows(ctx, []server.Id{fixture.NetworkId}, settings); 0 < len(removed) {
			t.Fatalf("a pass over many networks removed %v of a held network", removed)
		}
		requireHeld()

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, holdEndTime.Add(time.Minute), settings)
		if !result.Complete || result.More {
			t.Fatalf("the run after the hold = %+v, want complete", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})
	})
}

// Each of the sidecar's tables is named once, and none of them is one of main's lists.
func TestDeletedNetworkSidecarTablesAreNamedOnce(t *testing.T) {
	named := map[string]bool{}
	for _, table := range deletedNetworkTables {
		named[table.table] = true
	}
	for _, table := range deletedClientTables {
		named[table] = true
	}
	for table := range deletedNetworkKeptTables {
		named[table] = true
	}
	for _, table := range deletedNetworkSidecarTables {
		if named[table.table] {
			t.Errorf("%s is named twice", table.table)
		}
		named[table.table] = true
		if !table.linked() {
			t.Errorf("%s: a binary with every pending group does not link its group", table.table)
		}
	}
}
