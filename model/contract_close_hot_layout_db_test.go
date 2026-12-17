package model

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Design evidence for step 2 (HOT contract closes), not for main. Each test
// runs in its own throwaway database.

// The transfer_contract indexes that read a column the close sets (outcome,
// close_time, provider_usage, or the stored generated open) in their keys or
// predicates. Any one of them makes the close a non-HOT update.
var contractCloseHotBlockingIndexes = []string{
	"transfer_contract_audit_closed_null_day",
	"transfer_contract_closed_usage",
	"transfer_contract_destination_id_close_time",
	"transfer_contract_dispute_partial_create_time",
	"transfer_contract_open_partial_create_time",
	"transfer_contract_outcome_null",
	"transfer_contract_unresolved_destination_pair_create_time",
	"transfer_contract_unresolved_payer_transfer_byte_count",
	"transfer_contract_unresolved_source_pair_create_time",
	"transfer_contract_usage_missing_time",
}

// Also on a database built by migrations (not on Main, whose operator dropped
// it after OPEN-SOURCE-ID-RETIRE): (open, source_id, destination_id,
// contract_id) reads the generated open.
const contractCloseHotBlockingMigratedIndex = "transfer_contract_open_source_id"

// The target layout: with those indexes gone and nothing else changed (the
// triggers, the generated column and the remaining 3 indexes stay), the same
// close is one HOT update. Nothing else on the table blocks HOT.
func TestContractCloseIsHotOnceNoIndexReadsACloseColumn(t *testing.T) {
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

		for _, index := range contractCloseHotBlockingIndexes {
			server.RaisePgResult(conn.Exec(ctx, `DROP INDEX `+index))
		}
		server.RaisePgResult(conn.Exec(ctx, `DROP INDEX IF EXISTS `+contractCloseHotBlockingMigratedIndex))
		var remaining []string
		result, err := conn.Query(ctx, `
			SELECT indexrelid::regclass::text FROM pg_index
			WHERE indrelid = 'public.transfer_contract'::regclass ORDER BY 1
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				server.Raise(result.Scan(&name))
				remaining = append(remaining, name)
			}
		})
		if len(remaining) != 3 {
			t.Fatalf("remaining transfer_contract indexes %v; want 3", remaining)
		}

		contractId := server.NewId()
		server.RaisePgResult(conn.Exec(ctx, `
			INSERT INTO transfer_contract (
				contract_id, source_network_id, source_id, destination_network_id, destination_id,
				payer_network_id, transfer_byte_count, create_time, expiration_time
			)
			VALUES ($1, $2, $3, $4, $5, $2, 1048576, now() AT TIME ZONE 'UTC', now() AT TIME ZONE 'UTC' + interval '1 hour')
		`, contractId, server.NewId(), server.NewId(), server.NewId(), server.NewId()))

		tx, err := conn.Begin(ctx)
		server.Raise(err)
		defer tx.Rollback(ctx)
		server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(claimContractOutcomeSql, contractId), contractId, ContractOutcomeSettled, contractIdDayFixtureUsage))
		var updated, hot int64
		server.Raise(tx.QueryRow(ctx, `
			SELECT pg_stat_get_xact_tuples_updated(to_regclass($1)), pg_stat_get_xact_tuples_hot_updated(to_regclass($1))
		`, "public."+leaf).Scan(&updated, &hot))
		if updated != 1 || hot != 1 {
			t.Fatalf("without the close-column indexes the close made %d updates, %d of them HOT; want 1 HOT update", updated, hot)
		}
	})
}

// Why the layout cannot reach Main through an online migration: PostgreSQL
// refuses DROP INDEX CONCURRENTLY on a partitioned index, and the plain drop
// takes ACCESS EXCLUSIVE on every partition of transfer_contract in one
// transaction, so every contract read and write queues behind it.
func TestContractCloseIndexDropLocksEveryLeaf(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if !server.IsContractPartitioned(ctx) {
			server.Testing_PartitionContracts(ctx)
		}

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()

		_, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY transfer_contract_outcome_null`)
		if err == nil || !strings.Contains(err.Error(), "partitioned") {
			t.Fatalf("DROP INDEX CONCURRENTLY of a partitioned index: err %v; want a refusal", err)
		}

		var leaves int64
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*) FROM pg_inherits WHERE inhparent = 'public.transfer_contract'::regclass
		`).Scan(&leaves))
		if leaves < 2 {
			t.Fatalf("transfer_contract has %d partitions; want at least 2", leaves)
		}

		tx, err := conn.Begin(ctx)
		server.Raise(err)
		defer tx.Rollback(ctx)
		server.RaisePgResult(tx.Exec(ctx, `DROP INDEX transfer_contract_outcome_null`))
		var locked int64
		server.Raise(tx.QueryRow(ctx, `
			SELECT count(*) FROM pg_locks AS l
			JOIN pg_inherits AS i ON i.inhrelid = l.relation
			WHERE i.inhparent = 'public.transfer_contract'::regclass
				AND l.pid = pg_backend_pid() AND l.mode = 'AccessExclusiveLock' AND l.granted
		`).Scan(&locked))
		if locked != leaves {
			t.Fatalf("the drop holds ACCESS EXCLUSIVE on %d of %d partitions; want all", locked, leaves)
		}
	})
}
