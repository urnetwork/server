package model

import (
	"testing"

	"github.com/urnetwork/server"
)

// Step 2 of the owner's 2026-12-16 "Both steps now" (in-place contract
// closes), its root cause pinned: a contract's close rewrites its
// transfer_contract row as a new version with an entry in every index, never
// a HOT update in place.
//
// Main, 2026-12-16: 6.5M of 138M updates of the day's transfer_contract leaf
// were HOT and 83M moved the row to a new page. The close (claimContractOutcomeSql)
// sets outcome, close_time and provider_usage, and so the stored generated
// open; 10 of the table's 13 indexes read one of those columns, in their keys
// (close_time) or their predicates (outcome, open), and an update of any
// indexed column is never HOT. The close is HOT only once no index of
// transfer_contract reads a column the close sets, with room on the page
// (fillfactor) for the new version.
//
// This test fails until that layout lands; it is not on main.
func TestContractCloseIsAHotUpdate(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if !server.IsContractPartitioned(ctx) {
			server.Testing_PartitionContracts(ctx)
		}
		leaf := server.ContractPartitionName("transfer_contract", server.ContractPartitionDayStart(server.NowUtc()))

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()

		contractId := server.NewId()
		server.RaisePgResult(conn.Exec(ctx, `
			INSERT INTO transfer_contract (
				contract_id, source_network_id, source_id, destination_network_id, destination_id,
				payer_network_id, transfer_byte_count, create_time, expiration_time
			)
			VALUES ($1, $2, $3, $4, $5, $2, 1048576, now() AT TIME ZONE 'UTC', now() AT TIME ZONE 'UTC' + interval '1 hour')
		`, contractId, server.NewId(), server.NewId(), server.NewId(), server.NewId()))

		// the close's own transaction, whose counters count only its writes
		tx, err := conn.Begin(ctx)
		server.Raise(err)
		defer tx.Rollback(ctx)
		server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(claimContractOutcomeSql, contractId), contractId, ContractOutcomeSettled, contractIdDayFixtureUsage))
		var updated, hot int64
		server.Raise(tx.QueryRow(ctx, `
			SELECT pg_stat_get_xact_tuples_updated(to_regclass($1)), pg_stat_get_xact_tuples_hot_updated(to_regclass($1))
		`, "public."+leaf).Scan(&updated, &hot))
		if updated != 1 || hot != 1 {
			t.Fatalf("the close of a contract on %s made %d updates, %d of them HOT; want 1 HOT update", leaf, updated, hot)
		}
	})
}
