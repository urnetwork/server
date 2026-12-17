package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The plans of transfer_escrow's writers and readers on a day's leaf, and the
// indexes they read (server.TransferEscrowBalanceContractIndex).
//
// Main, 2026-12-16: every escrow insert and every settle wrote the full
// (balance_id, contract_id) index, 11 to 16 GB a day, and no settle was a HOT
// update; the day's leaf of that index was scanned 215 times against 1.3
// billion primary key and 2.3 billion partial index scans. The readers by
// balance read unsettled escrows, which the partial unsettled indexes hold;
// the one that counted every escrow of a balance (balance move-redeemed) was
// the last that needed the full index.

// A synthetic day of escrows on the current day's leaf: escrowBalances
// balances with escrowsPerBalance escrows each, Redis-reserved as Main's are,
// one in thirty unsettled. Fewer rows than an ANALYZE samples, so the leaf's
// statistics are the same on every run.
const (
	escrowIndexTestBalances          = 40
	escrowIndexTestEscrowsPerBalance = 500
	escrowIndexTestUnsettledEvery    = 30
)

func escrowIndexTestBalanceId(i int) server.Id {
	return server.RequireParseId(fmt.Sprintf("e5c00000-0000-4000-8000-%012x", i))
}

// One plan's reads of the leaf: each index it reads, as its parent index on
// transfer_escrow; the indexes it reads in full, its condition not bounding the
// index's first column (a skip scan or a whole-index scan); and whether it
// scans the leaf's heap in full.
type escrowLeafReads struct {
	indexes   []string
	unbounded []string
	seqScan   bool
}

func explainEscrowLeafReads(t testing.TB, ctx context.Context, conn server.PgConn, leaf string, leafParents map[string]string, leadingColumns map[string]string, sql string, args ...any) (reads escrowLeafReads) {
	t.Helper()
	var raw []byte
	server.Raise(conn.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sql, args...).Scan(&raw))
	var plans []map[string]any
	server.Raise(json.Unmarshal(raw, &plans))
	var inspect func(node map[string]any)
	inspect = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		index, _ := node["Index Name"].(string)
		if index != "" {
			if parent, ok := leafParents[index]; ok {
				if !slices.Contains(reads.indexes, parent) {
					reads.indexes = append(reads.indexes, parent)
				}
				condition, _ := node["Index Cond"].(string)
				if !strings.Contains(condition, leadingColumns[parent]) && !slices.Contains(reads.unbounded, parent) {
					reads.unbounded = append(reads.unbounded, parent)
				}
			}
		} else if relation == leaf && node["Node Type"] == "Seq Scan" {
			reads.seqScan = true
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
	slices.Sort(reads.indexes)
	return
}

// Every index of transfer_escrow is read by an insert, settle or reconcile
// plan, and the reconcile reads plan on the partial unsettled indexes; every
// other reader by balance plans on a partial unsettled index (and the primary
// key for the escrows of the contracts it finds), never on a scan of the
// day's leaf. Main also has transfer_escrow_unsettled_legacy_balance_contract,
// which no migration creates (CONTRACT-PARTITION.md "Rehearsals"); the
// reconcile reads that match its predicate plan on it there.
//
// The test database is cut over from the current day, and the day's escrow
// leaf holds a synthetic day of Redis-reserved escrows, analyzed. The full
// index is dropped the way an operator drops it on Main
// (server.DropTransferEscrowBalanceContractIndex, bringyourctl db
// drop-escrow-balance-index). Before the fix the full index stood, read by no
// insert, settle or reconcile plan, and the balance move's use count needed
// it: without it that count read the whole leaf.
func TestTransferEscrowIndexesAllUsed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if !server.IsContractPartitioned(ctx) {
			server.Testing_PartitionContracts(ctx)
		}
		now := server.NowUtc()
		leaf := server.ContractPartitionName("transfer_escrow", server.ContractPartitionDayStart(now))

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// Main's planner costs (by-us-fmt-5-edge-2 postgresql.conf)
		server.RaisePgResult(conn.Exec(ctx, `SET random_page_cost = 1.1`))
		server.RaisePgResult(conn.Exec(ctx, `SET effective_cache_size = '768GB'`))

		// the day's escrows, each a contract minted this day (a millisecond
		// apart, from the day's first one) on one of the balances
		dayStartMs := server.ContractPartitionDayStart(now).UnixMilli()
		server.RaisePgResult(conn.Exec(ctx, `
			INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count, settled, settle_time, payout_byte_count, redis_reserved)
			SELECT
				(lpad(to_hex($1::bigint + i), 12, '0') || lpad(to_hex(i), 20, '0'))::uuid,
				('e5c00000-0000-4000-8000-' || lpad(to_hex(i % $2), 12, '0'))::uuid,
				1048576,
				i % $3 <> 0,
				CASE WHEN i % $3 <> 0 THEN now() AT TIME ZONE 'UTC' END,
				CASE WHEN i % $3 <> 0 THEN 0 END,
				true
			FROM generate_series(0, $4::bigint - 1) AS i
		`, dayStartMs, escrowIndexTestBalances, escrowIndexTestUnsettledEvery, escrowIndexTestBalances*escrowIndexTestEscrowsPerBalance))
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE public.`+leaf))

		// a migrated database has no full index (the index diet's record of
		// the operator's drop, server.IndexDietEscrowBalanceIndexDrop); build
		// it as Main had it, then drop it the way the operator did on Main
		var exists bool
		server.Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.'||$1) IS NOT NULL`, server.TransferEscrowBalanceContractIndex).Scan(&exists))
		if exists {
			t.Fatalf("%s exists after every migration", server.TransferEscrowBalanceContractIndex)
		}
		server.RaisePgResult(conn.Exec(ctx, `CREATE INDEX `+server.TransferEscrowBalanceContractIndex+` ON transfer_escrow (balance_id, contract_id)`))

		dropSettings := server.DefaultContractParentIndexDropSettings()
		dropSettings.RetryInterval = 0
		dropSettings.LockWait = 2 * time.Second
		report, err := server.DropTransferEscrowBalanceContractIndex(ctx, false, dropSettings, t.Logf)
		server.Raise(err)
		if !report.Existed || !report.Dropped || !report.Partitioned {
			t.Fatalf("the drop found existed %t, partitioned %t, dropped %t", report.Existed, report.Partitioned, report.Dropped)
		}

		// the parent index of each leaf index, and every index of the table
		leafParents := map[string]string{}
		indexes := []string{}
		result, err := conn.Query(ctx, `
			SELECT parent_class.relname::text, coalesce(leaf_class.relname::text, '')
			FROM pg_index parent_index
			INNER JOIN pg_class parent_class ON parent_class.oid = parent_index.indexrelid
			LEFT JOIN pg_inherits inheritance ON inheritance.inhparent = parent_index.indexrelid
			LEFT JOIN pg_class leaf_class ON leaf_class.oid = inheritance.inhrelid
			WHERE parent_index.indrelid = 'public.transfer_escrow'::regclass
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var parent, leafIndex string
				server.Raise(result.Scan(&parent, &leafIndex))
				if !slices.Contains(indexes, parent) {
					indexes = append(indexes, parent)
				}
				if leafIndex != "" {
					leafParents[leafIndex] = parent
				}
			}
		})
		slices.Sort(indexes)
		leadingColumns := map[string]string{}
		result, err = conn.Query(ctx, `
			SELECT index_class.relname::text, first_column.attname::text
			FROM pg_index parent_index
			INNER JOIN pg_class index_class ON index_class.oid = parent_index.indexrelid
			INNER JOIN pg_attribute first_column ON first_column.attrelid = parent_index.indrelid AND first_column.attnum = parent_index.indkey[0]
			WHERE parent_index.indrelid = 'public.transfer_escrow'::regclass
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var index, column string
				server.Raise(result.Scan(&index, &column))
				leadingColumns[index] = column
			}
		})

		balanceId := escrowIndexTestBalanceId(7)
		otherBalanceId := escrowIndexTestBalanceId(8)
		// the escrow the insert minted seventh, on balance 7
		contractHex := fmt.Sprintf("%012x%020x", dayStartMs+7, 7)
		contractId := server.RequireParseId(fmt.Sprintf("%s-%s-%s-%s-%s", contractHex[0:8], contractHex[8:12], contractHex[12:16], contractHex[16:20], contractHex[20:32]))
		balanceIds := []server.Id{balanceId, otherBalanceId}

		type escrowPlan struct {
			name      string
			reconcile bool
			sql       string
			args      []any
		}
		// the statements that write a day's escrows and settle them, and the
		// net escrow reconcile's reads
		written := []escrowPlan{
			{
				name: "insert (CreateContract)",
				sql:  `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count) VALUES ($1, $2, $3)`,
				args: []any{server.NewId(), balanceId, 1024},
			},
			{
				name: "insert (Redis admission)",
				sql:  `INSERT INTO transfer_escrow(contract_id,balance_id,balance_byte_count,redis_reserved) VALUES($1,$2,$3,true)`,
				args: []any{server.NewId(), balanceId, 1024},
			},
			{
				// subscription_settlement_model.go, the contract's settlement
				name: "settle (contract settlement)",
				sql: `
					UPDATE transfer_escrow AS escrow
					SET settled = true, settle_time = $2, payout_byte_count = payout.byte_count
					FROM unnest($3::uuid[], $4::bigint[]) AS payout(balance_id, byte_count)
					WHERE escrow.contract_id = $1 AND escrow.balance_id = payout.balance_id
				`,
				args: []any{contractId, now, []server.Id{balanceId}, []int64{0}},
			},
			{
				// subscription_transfer_debit.go, the debit journal's repair
				name: "settle (debit journal)",
				sql: `UPDATE transfer_escrow AS escrow
					SET settled=true,settle_time=COALESCE(escrow.settle_time,clock_timestamp() AT TIME ZONE 'UTC'),payout_byte_count=entry.amount
					FROM unnest($2::uuid[],$3::bigint[]) AS entry(contract_id,amount)
					WHERE escrow.balance_id=$1 AND escrow.contract_id=entry.contract_id AND escrow.redis_reserved AND NOT escrow.settled`,
				args: []any{balanceId, []server.Id{contractId}, []int64{0}},
			},
			{
				name:      "reconcile reservation page",
				reconcile: true,
				sql:       netEscrowReservationPageSQL,
				args:      []any{balanceIds},
			},
			{
				name:      "reconcile candidate counts",
				reconcile: true,
				sql:       netEscrowReconcileCandidateSQL,
				args:      []any{balanceIds, 100},
			},
			{
				name:      "reconcile open balance witness",
				reconcile: true,
				sql:       `SELECT ` + netEscrowOpenBalanceWitnessSQL + ` FROM transfer_balance WHERE balance_id = $1`,
				args:      []any{balanceId},
			},
		}
		// every other reader of transfer_escrow by balance
		readers := []escrowPlan{
			{
				name: "balance move-redeemed use",
				sql:  redeemedBalanceMoveUseSql,
				args: []any{balanceId},
			},
			{
				name: "contract deadline owner candidates",
				sql:  contractDeadlineOwnerCandidatesSql,
				args: []any{balanceIds, contractId},
			},
			{
				name: "prober shard unsettled escrow",
				sql:  proberShardHasUnsettledEscrowSql,
				args: []any{server.NewId()},
			},
			{
				// subscription_balance_retention.go
				name: "balance retention",
				sql: `SELECT balance.balance_id FROM transfer_balance AS balance WHERE balance.balance_id=ANY($1)
					AND NOT EXISTS (SELECT 1 FROM transfer_escrow WHERE balance_id=balance.balance_id AND NOT settled OFFSET 0)`,
				args: []any{balanceIds},
			},
			{
				// contract_legacy_settlement.go, the discovery page
				name: "legacy settlement discovery",
				sql: `SELECT balance_id, contract_id FROM transfer_escrow
					WHERE settled = false AND (balance_id, contract_id) > ($1, $2) AND contract_id < $3
					ORDER BY balance_id, contract_id LIMIT $4`,
				args: []any{balanceId, contractId, server.RequireParseId("ffffffff-ffff-ffff-ffff-ffffffffffff"), 1000},
			},
		}
		partial := []string{"transfer_escrow_unsettled_balance_contract", "transfer_escrow_unsettled_legacy_balance_contract"}

		used := []string{}
		var problems []string
		for _, plan := range written {
			reads := explainEscrowLeafReads(t, ctx, conn, leaf, leafParents, leadingColumns, plan.sql, plan.args...)
			t.Logf("%s reads %s (in full: %s; seq scan %t)", plan.name, strings.Join(reads.indexes, ", "), strings.Join(reads.unbounded, ", "), reads.seqScan)
			for _, index := range reads.indexes {
				if !slices.Contains(used, index) {
					used = append(used, index)
				}
			}
			for _, index := range reads.unbounded {
				problems = append(problems, fmt.Sprintf("%s reads all of %s on %s", plan.name, index, leaf))
			}
			if plan.reconcile {
				if reads.seqScan || len(reads.indexes) == 0 {
					problems = append(problems, fmt.Sprintf("%s reads %s by no partial unsettled index (seq scan %t)", plan.name, leaf, reads.seqScan))
				}
				for _, index := range reads.indexes {
					if !slices.Contains(partial, index) {
						problems = append(problems, fmt.Sprintf("%s reads %s, not a partial unsettled index", plan.name, index))
					}
				}
			}
		}
		for _, index := range indexes {
			if !slices.Contains(used, index) {
				problems = append(problems, fmt.Sprintf("%s is read by no insert, settle or reconcile plan", index))
			}
		}
		for _, plan := range readers {
			reads := explainEscrowLeafReads(t, ctx, conn, leaf, leafParents, leadingColumns, plan.sql, plan.args...)
			t.Logf("%s reads %s (in full: %s; seq scan %t)", plan.name, strings.Join(reads.indexes, ", "), strings.Join(reads.unbounded, ", "), reads.seqScan)
			if reads.seqScan || len(reads.indexes) == 0 {
				problems = append(problems, fmt.Sprintf("%s reads %s by no index (seq scan %t)", plan.name, leaf, reads.seqScan))
			}
			for _, index := range reads.unbounded {
				problems = append(problems, fmt.Sprintf("%s reads all of %s on %s", plan.name, index, leaf))
			}
			for _, index := range reads.indexes {
				// a reader by balance may read the escrows of the contracts
				// it found by their primary key
				if !slices.Contains(partial, index) && index != "transfer_escrow_pkey" {
					problems = append(problems, fmt.Sprintf("%s reads %s, neither a partial unsettled index nor the primary key", plan.name, index))
				}
			}
		}
		if 0 < len(problems) {
			t.Fatalf("transfer_escrow indexes %s:\n%s", strings.Join(indexes, ", "), strings.Join(problems, "\n"))
		}

		// a second drop finds nothing to drop
		report, err = server.DropTransferEscrowBalanceContractIndex(ctx, false, dropSettings, t.Logf)
		server.Raise(err)
		if report.Existed || report.Dropped {
			t.Fatalf("a second drop found existed %t, dropped %t", report.Existed, report.Dropped)
		}
	})
}
