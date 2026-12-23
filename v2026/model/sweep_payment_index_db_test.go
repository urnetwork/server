package model

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The plans of transfer_escrow_sweep's readers by payment, and of its readers
// of unpaid sweeps, on a day's leaf, once the full payment index is replaced
// by the partial index of the paid sweeps (server.TransferEscrowSweepPaymentPaidIndex).
//
// Main, 2026-12-17 (docs/DB-GROWTH-1217.md L7): every sweep of the 11-30,
// 12-07 and 12-16 leaves has a NULL payment id, yet the full (payment_id,
// contract_id) index held an entry for each, about 6 GiB a day. Every reader by
// payment names a payment by a strict condition (=, IN, a join), which proves
// payment_id IS NOT NULL. The readers of unpaid sweeps go by contract id or
// sweep time, and the provider payout stats by network, through the full
// network index.

// A synthetic day of sweeps on the current day's leaf: sweepIndexTestSweeps
// sweeps, three seconds apart from the day's start, over sweepIndexTestNetworks
// provider networks, one in sweepIndexTestPaidEvery paid by one of
// sweepIndexTestPayments payments, the rest unpaid as on Main. Fewer rows than
// an ANALYZE samples, so the leaf's statistics are the same on every run.
const (
	sweepIndexTestSweeps    = 24000
	sweepIndexTestNetworks  = 40
	sweepIndexTestPaidEvery = 50
	sweepIndexTestPayments  = 4
)

func sweepIndexTestNetworkId(i int) server.Id {
	return server.RequireParseId(fmt.Sprintf("5e600000-0000-4000-8000-%012x", i))
}

func sweepIndexTestPaymentId(i int) server.Id {
	return server.RequireParseId(fmt.Sprintf("5e610000-0000-4000-8000-%012x", i))
}

// Every reader of transfer_escrow_sweep by payment plans on the partial index
// of the paid sweeps, its condition bounding the payment id; the reaper's
// anti-join on a contract's paid sweeps reads at most the partial index whole;
// and every reader of unpaid sweeps plans on another index, never a scan of
// the day's leaf. The
// test database is cut over from the current day; the full index, which a
// migrated database no longer has, is built as Main had it and dropped the way
// the operator dropped it on Main (server.DropTransferEscrowSweepPaymentContractIndex,
// bringyourctl db drop-sweep-payment-index) once the partial index is prepared
// on every partition. Without the partial index the readers by payment read
// the full index, and with the full index dropped they read the whole leaf.
func TestSweepPaymentReadersPlanOnThePaidIndex(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if !server.IsContractPartitioned(ctx) {
			server.Testing_PartitionContracts(ctx)
		}
		now := server.NowUtc()
		dayStart := server.ContractPartitionDayStart(now)
		leaf := server.ContractPartitionName("transfer_escrow_sweep", dayStart)

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// Main's planner costs (its postgresql.conf)
		server.RaisePgResult(conn.Exec(ctx, `SET random_page_cost = 1.1`))
		server.RaisePgResult(conn.Exec(ctx, `SET effective_cache_size = '768GB'`))

		// the day's sweeps, each of a contract minted this day, a millisecond
		// apart from the day's first
		dayStartMs := dayStart.UnixMilli()
		server.RaisePgResult(conn.Exec(ctx, `
			INSERT INTO transfer_escrow_sweep (contract_id, balance_id, network_id, payout_byte_count, payout_net_revenue_nano_cents, sweep_time, payment_id)
			SELECT
				(lpad(to_hex($1::bigint + i), 12, '0') || lpad(to_hex(i), 20, '0'))::uuid,
				gen_random_uuid(),
				('5e600000-0000-4000-8000-' || lpad(to_hex(i % $2), 12, '0'))::uuid,
				1 + i % 4096,
				0,
				$3::timestamp + make_interval(secs => 3 * i),
				CASE WHEN i % $4 = 0 THEN ('5e610000-0000-4000-8000-' || lpad(to_hex((i / $4) % $5), 12, '0'))::uuid END
			FROM generate_series(0, $6::bigint - 1) AS i
		`, dayStartMs, sweepIndexTestNetworks, dayStart, sweepIndexTestPaidEvery, sweepIndexTestPayments, sweepIndexTestSweeps))
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE public.`+leaf))

		// a migrated database has no full index (the index diet's record of
		// the operator's drop, server.IndexDietSweepPaymentContractIndexDrop);
		// build it as Main had it, beside the partial one the migration built,
		// then drop it the way the operator did on Main; the drop refuses until
		// the partial one is valid
		var exists bool
		server.Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.'||$1) IS NOT NULL`, server.TransferEscrowSweepPaymentContractIndex).Scan(&exists))
		if exists {
			t.Fatalf("%s exists after every migration", server.TransferEscrowSweepPaymentContractIndex)
		}
		server.RaisePgResult(conn.Exec(ctx, `CREATE INDEX `+server.TransferEscrowSweepPaymentContractIndex+` ON transfer_escrow_sweep (payment_id, contract_id)`))
		report, err := server.PrepareSweepPaymentPaidIndex(ctx, false, server.DefaultSweepPaymentIndexPrepareSettings(), t.Logf)
		server.Raise(err)
		if !report.Valid {
			t.Fatalf("%s is not valid after the prepare", server.TransferEscrowSweepPaymentPaidIndex)
		}
		dropSettings := server.DefaultContractParentIndexDropSettings()
		dropSettings.RetryInterval = 0
		dropSettings.LockWait = 2 * time.Second
		dropReport, err := server.DropTransferEscrowSweepPaymentContractIndex(ctx, false, dropSettings, t.Logf)
		server.Raise(err)
		if !dropReport.Dropped {
			t.Fatalf("the drop of %s found existed %t, dropped %t", server.TransferEscrowSweepPaymentContractIndex, dropReport.Existed, dropReport.Dropped)
		}

		// the parent index of each leaf index, and each index's first column
		leafParents := map[string]string{}
		leadingColumns := map[string]string{}
		result, err := conn.Query(ctx, `
			SELECT parent_class.relname::text, coalesce(leaf_class.relname::text, ''), first_column.attname::text
			FROM pg_index parent_index
			INNER JOIN pg_class parent_class ON parent_class.oid = parent_index.indexrelid
			INNER JOIN pg_attribute first_column ON first_column.attrelid = parent_index.indrelid AND first_column.attnum = parent_index.indkey[0]
			LEFT JOIN pg_inherits inheritance ON inheritance.inhparent = parent_index.indexrelid
			LEFT JOIN pg_class leaf_class ON leaf_class.oid = inheritance.inhrelid
			WHERE parent_index.indrelid = 'public.transfer_escrow_sweep'::regclass
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var parent, leafIndex, column string
				server.Raise(result.Scan(&parent, &leafIndex, &column))
				leadingColumns[parent] = column
				if leafIndex != "" {
					leafParents[leafIndex] = parent
				}
			}
		})

		paymentId := sweepIndexTestPaymentId(1)
		otherPaymentId := sweepIndexTestPaymentId(2)
		networkId := sweepIndexTestNetworkId(7)
		after := server.ContractIdFloor(dayStart.Add(time.Second))
		upper := server.ContractIdFloor(dayStart.Add(time.Minute))
		windowStart := dayStart.Add(time.Hour)
		windowEnd := dayStart.Add(time.Hour + time.Minute)
		contractIds := []server.Id{after, upper}

		type sweepPlan struct {
			name string
			sql  string
			args []any
		}
		// the readers by payment
		paid := []sweepPlan{
			{
				name: "points block rollup",
				sql:  pointsBlockRollupSql,
				args: []any{int64(1000), SubnetBlockGenesis, int64(SubnetBlockDuration / time.Second)},
			},
			{
				name: "completed payment reap backfill",
				sql:  completedReapBackfillBatchSql,
				args: []any{paymentId, 1000},
			},
			// the usage archive review's reads of a payment's tied contracts
			// (usagearchive review_plan.go, review_verify.go, review_export.go
			// and review.go)
			{
				name: "usage archive review chunk",
				sql:  `SELECT contract_id FROM transfer_escrow_sweep WHERE payment_id = '` + paymentId.String() + `'::uuid AND $1::uuid <= contract_id AND contract_id < $2::uuid`,
				args: []any{after, upper},
			},
			{
				name: "usage archive review first contract",
				sql:  `SELECT contract_id::text AS first_contract_id FROM transfer_escrow_sweep WHERE payment_id = $1::uuid ORDER BY contract_id LIMIT 1`,
				args: []any{paymentId},
			},
			{
				name: "usage archive review range",
				sql:  `SELECT DISTINCT contract_id FROM transfer_escrow_sweep WHERE payment_id = $1::uuid AND $2::uuid < contract_id AND contract_id <= $3::uuid ORDER BY contract_id`,
				args: []any{paymentId, after, upper},
			},
			{
				name: "usage archive review batch",
				sql: `SELECT DISTINCT contract_id FROM transfer_escrow_sweep
					WHERE payment_id IN ('` + paymentId.String() + `'::uuid, '` + otherPaymentId.String() + `'::uuid)
					AND '` + after.String() + `'::uuid < contract_id AND contract_id <= '` + upper.String() + `'::uuid`,
			},
		}
		// the readers of a network's sweeps, paid and unpaid, through the
		// full network index or the sweep time index
		network := []sweepPlan{
			{
				name: "points payout weeks",
				sql:  pointsNetworkBlocksSql,
				args: []any{[]int64{1, 2, 3}, SubnetBlockGenesis, int64(SubnetBlockDuration / time.Second)},
			},
			{
				name: "provider payout stats",
				sql:  providerPayoutStatsSql,
				args: []any{networkId, windowStart, windowEnd},
			},
		}
		// the readers of unpaid sweeps
		unpaid := []sweepPlan{
			{
				name: "operator block points",
				sql:  operatorBlockPointsSweepSql,
				args: []any{windowStart, windowEnd, dayStart},
			},
			{
				name: "contract horizon hold",
				sql:  contractHorizonHoldSql,
				args: []any{contractIds, now, []time.Time{windowStart}, []time.Time{windowEnd}},
			},
		}
		// the readers of a contract's paid sweeps by anti-join: the reaper's
		// straggler pass skips a contract a paid sweep's payment still holds
		// (its join on account_payment proves payment_id IS NOT NULL). The
		// partial index holds only the paid sweeps, none on Main's leaves
		// since the payout cutover, so reading it whole to hash them is
		// bounded by the paid sweeps; another index read whole, or the leaf
		// scanned, is not
		heldPaid := []sweepPlan{
			{
				name: "straggler reap time",
				sql:  assignStragglerReapTimeSQL,
				args: []any{now, 1000, upper},
			},
		}

		var problems []string
		// wholeAllowed is an index the plan may read whole on the leaf
		check := func(plan sweepPlan, wholeAllowed string) escrowLeafReads {
			reads := explainEscrowLeafReads(t, ctx, conn, leaf, leafParents, leadingColumns, plan.sql, plan.args...)
			t.Logf("%s reads %s (in full: %s; seq scan %t)", plan.name, strings.Join(reads.indexes, ", "), strings.Join(reads.unbounded, ", "), reads.seqScan)
			if reads.seqScan {
				problems = append(problems, fmt.Sprintf("%s scans all of %s", plan.name, leaf))
			}
			for _, index := range reads.unbounded {
				if index != wholeAllowed {
					problems = append(problems, fmt.Sprintf("%s reads all of %s on %s", plan.name, index, leaf))
				}
			}
			return reads
		}
		for _, plan := range paid {
			reads := check(plan, "")
			if !slices.Contains(reads.indexes, server.TransferEscrowSweepPaymentPaidIndex) {
				problems = append(problems, fmt.Sprintf("%s does not read %s on %s", plan.name, server.TransferEscrowSweepPaymentPaidIndex, leaf))
			}
		}
		for _, plan := range network {
			check(plan, "")
		}
		for _, plan := range heldPaid {
			check(plan, server.TransferEscrowSweepPaymentPaidIndex)
		}
		for _, plan := range unpaid {
			reads := check(plan, "")
			if slices.Contains(reads.indexes, server.TransferEscrowSweepPaymentPaidIndex) {
				problems = append(problems, fmt.Sprintf("%s, a reader of unpaid sweeps, reads %s", plan.name, server.TransferEscrowSweepPaymentPaidIndex))
			}
		}
		if 0 < len(problems) {
			t.Fatalf("transfer_escrow_sweep readers on %s:\n%s", leaf, strings.Join(problems, "\n"))
		}
	})
}
