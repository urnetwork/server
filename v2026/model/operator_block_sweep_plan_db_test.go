package model

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Four full contract days, the oldest of which is then emptied down to
// sweepPlanTestLeftContracts contracts, and sweeps of the newest day. Fewer
// contracts a day than an ANALYZE samples, so the statistics are the same on
// every run.
const (
	sweepPlanTestDays          = 4
	sweepPlanTestDayContracts  = 25000
	sweepPlanTestLeftContracts = 2
	sweepPlanTestSweeps        = 150
)

// The operator block sweeps as a plain join of the sweeps and their contracts,
// which leaves it to the planner whether to look up each contract. It shows
// that the test's days are the ones that turn such a plan.
var sweepPlanTestJoinSql = `
	SELECT
		sweep.network_id,
		SUM(sweep.payout_byte_count)::bigint,
		MIN(sweep.sweep_time),
		COUNT(*)
	FROM transfer_escrow_sweep AS sweep
	INNER JOIN transfer_contract AS contract ON
		contract.contract_id = sweep.contract_id
	WHERE
		$1 <= sweep.sweep_time AND
		sweep.sweep_time < $2 AND
		sweep.payment_id IS NULL AND
		` + pointsPaidSweepSql("sweep") + ` AND
		$3 <= contract.close_time AND
		contract.outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')
	GROUP BY sweep.network_id
`

// The same sweeps with each contract looked up in a subquery of its own. It
// shows that the test sees lookups that the parallel workers don't make.
var sweepPlanTestSubquerySql = `
	SELECT
		sweep.network_id,
		SUM(sweep.payout_byte_count)::bigint,
		MIN(sweep.sweep_time),
		COUNT(*)
	FROM transfer_escrow_sweep AS sweep
	CROSS JOIN LATERAL (
		SELECT contract.contract_id
		FROM transfer_contract AS contract
		WHERE
			contract.contract_id = sweep.contract_id AND
			$3 <= contract.close_time AND
			contract.outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')
		OFFSET 0
	) AS settled_contract
	WHERE
		$1 <= sweep.sweep_time AND
		sweep.sweep_time < $2 AND
		sweep.payment_id IS NULL AND
		` + pointsPaidSweepSql("sweep") + `
	GROUP BY sweep.network_id
`

// The contract days of `leaves` that a plan reads in the session's own process
// alone, and whether it starts parallel workers at all.
func sweepPlanTestLeaderDays(t testing.TB, raw []byte, leaves []string) (leader []string, parallel bool) {
	t.Helper()
	var plans []map[string]any
	server.Raise(json.Unmarshal(raw, &plans))
	var inspect func(node map[string]any, gathered bool)
	inspect = func(node map[string]any, gathered bool) {
		if kind, _ := node["Node Type"].(string); kind == "Gather" || kind == "Gather Merge" {
			gathered = true
			parallel = true
		}
		if relation, _ := node["Relation Name"].(string); !gathered && slices.Contains(leaves, relation) && !slices.Contains(leader, relation) {
			leader = append(leader, relation)
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any), gathered)
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any), false)
	slices.Sort(leader)
	return
}

// How often a run of a plan read each contract day of `leaves`, by the session's
// own process and its workers together.
func sweepPlanTestLoops(raw []byte, leaves []string) map[string]int64 {
	var plans []map[string]any
	server.Raise(json.Unmarshal(raw, &plans))
	loops := map[string]int64{}
	var inspect func(node map[string]any)
	inspect = func(node map[string]any) {
		if relation, _ := node["Relation Name"].(string); slices.Contains(leaves, relation) {
			count, _ := node["Actual Loops"].(float64)
			loops[relation] += int64(count)
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
	return loops
}

// The contract days of `leaves` that a plan reads by anything but one contract
// id at a time.
func sweepPlanTestWholeDays(t testing.TB, raw []byte, leaves []string) (whole []string) {
	t.Helper()
	var plans []map[string]any
	server.Raise(json.Unmarshal(raw, &plans))
	found := map[string]bool{}
	var inspect func(node map[string]any)
	inspect = func(node map[string]any) {
		if relation, _ := node["Relation Name"].(string); slices.Contains(leaves, relation) {
			found[relation] = true
			condition, _ := node["Index Cond"].(string)
			if condition == "" {
				condition, _ = node["Recheck Cond"].(string)
			}
			if !strings.Contains(condition, "contract_id = ") && !slices.Contains(whole, relation) {
				whole = append(whole, relation)
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
	if len(found) != len(leaves) {
		t.Fatalf("the plan names %d of %d contract days", len(found), len(leaves))
	}
	slices.Sort(whole)
	return
}

// The operator block sweeps look up each sweep's contract by its id, whatever
// the state of the other contract days.
//
// A lookup reads one day partition, but the planner adds up its price over all
// of them. A day whose contracts are nearly all deleted keeps its index at
// full size until it is compacted, so the planner prices one lookup there at a
// large share of the index. As a plain join the statement then reads every
// contract of every day instead: here the join looks up its contracts while
// the days are full, and reads whole days once the oldest is nearly empty.
//
// And the parallel workers make the lookups. In a subquery of its own a lookup
// is left to the session's own process, one contract after the other.
//
// A lookup reads the one day that holds its contract. A plan names every day in
// any case, so the statement is run here and the reads of each day are counted,
// without workers and with them.
func TestOperatorBlockSweepsLookUpTheirContracts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		today := server.ContractPartitionDayStart(server.NowUtc())
		oldDay := today.AddDate(0, 0, -sweepPlanTestDays)
		newDay := today.AddDate(0, 0, -1)
		server.Testing_PartitionContractsFrom(ctx, oldDay)

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer func() {
			// the pool hands the connection to the next test
			server.RaisePgResult(conn.Exec(ctx, `RESET random_page_cost`))
			server.RaisePgResult(conn.Exec(ctx, `RESET effective_cache_size`))
			server.RaisePgResult(conn.Exec(ctx, `
				RESET enable_partition_pruning;
				RESET parallel_setup_cost;
				RESET parallel_tuple_cost;
				RESET min_parallel_table_scan_size;
				RESET min_parallel_index_scan_size;
				RESET max_parallel_workers_per_gather
			`))
			conn.Release()
		}()
		// production's page cost, and a cache far smaller than the contract
		// days, as production's is
		server.RaisePgResult(conn.Exec(ctx, `SET random_page_cost = 1.1`))
		server.RaisePgResult(conn.Exec(ctx, `SET effective_cache_size = '1MB'`))

		// each day's contracts, a millisecond apart from the day's first
		leaves := []string{}
		for day := oldDay; day.Before(today); day = day.AddDate(0, 0, 1) {
			leaves = append(leaves, server.ContractPartitionName("transfer_contract", day))
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id, destination_network_id, destination_id,
					transfer_byte_count, create_time, close_time, payer_network_id, outcome, provider_usage
				)
				SELECT
					(lpad(to_hex($1::bigint + i), 12, '0') || lpad(to_hex(i), 20, '0'))::uuid,
					gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
					1, $2::timestamp, $2::timestamp + interval '2 minutes', gen_random_uuid(), 'settled',
					'{"version":1,"byte_count":0,"providers":[]}'::jsonb
				FROM generate_series(0, $3::bigint - 1) AS i
			`, day.UnixMilli(), day, sweepPlanTestDayContracts))
		}
		// a sweep of each of the newest day's first contracts, a second apart
		windowStart := newDay.Add(time.Hour)
		windowEnd := windowStart.Add(operatorBlockPointsSweepReadDuration)
		server.RaisePgResult(conn.Exec(ctx, `
			INSERT INTO transfer_escrow_sweep (contract_id, balance_id, network_id, payout_byte_count, payout_net_revenue_nano_cents, sweep_time)
			SELECT
				(lpad(to_hex($1::bigint + i), 12, '0') || lpad(to_hex(i), 20, '0'))::uuid,
				gen_random_uuid(), ('5e620000-0000-4000-8000-' || lpad(to_hex(i % 3), 12, '0'))::uuid,
				1024, 0, $2::timestamp + make_interval(secs => i)
			FROM generate_series(0, $3::bigint - 1) AS i
		`, newDay.UnixMilli(), windowStart, sweepPlanTestSweeps))
		var contractCount, sweptCount int64
		server.Raise(conn.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*) FROM transfer_contract),
				(SELECT COUNT(*) FROM transfer_escrow_sweep AS sweep INNER JOIN transfer_contract AS contract ON contract.contract_id = sweep.contract_id)
		`).Scan(&contractCount, &sweptCount))
		if contractCount != sweepPlanTestDays*sweepPlanTestDayContracts || sweptCount != sweepPlanTestSweeps {
			t.Fatalf("the test holds %d contracts and %d sweeps of them, want %d and %d", contractCount, sweptCount, sweepPlanTestDays*sweepPlanTestDayContracts, sweepPlanTestSweeps)
		}
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE transfer_contract, transfer_escrow_sweep`))

		explain := func(sql string) []string {
			t.Helper()
			var raw []byte
			server.Raise(conn.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sql, windowStart, windowEnd, oldDay).Scan(&raw))
			return sweepPlanTestWholeDays(t, raw, leaves)
		}
		if whole := explain(sweepPlanTestJoinSql); 0 < len(whole) {
			t.Fatalf("with every day full the plain join reads all of %v", whole)
		}

		// the oldest day's contracts are deleted but the first and the last,
		// and its indexes keep their size
		server.RaisePgResult(conn.Exec(ctx, `
			DELETE FROM transfer_contract
			WHERE contract_id > $1 AND contract_id < $2
		`, server.ContractIdFloor(oldDay.Add(time.Millisecond)), server.ContractIdFloor(oldDay.Add((sweepPlanTestDayContracts-1)*time.Millisecond))))
		server.RaisePgResult(conn.Exec(ctx, `VACUUM (ANALYZE, INDEX_CLEANUP on, TRUNCATE false) public.`+leaves[0]))
		var left, indexPages int64
		server.Raise(conn.QueryRow(ctx, `
			SELECT leaf.reltuples::bigint, main_index.relpages::bigint
			FROM pg_class AS leaf
			INNER JOIN pg_index ON pg_index.indrelid = leaf.oid AND pg_index.indisprimary
			INNER JOIN pg_class AS main_index ON main_index.oid = pg_index.indexrelid
			WHERE leaf.oid = $1::text::regclass
		`, "public."+leaves[0]).Scan(&left, &indexPages))
		if left != sweepPlanTestLeftContracts || indexPages < 50 {
			t.Fatalf("the oldest day holds %d contracts and %d index pages, want %d contracts and a full-size index", left, indexPages, sweepPlanTestLeftContracts)
		}
		if whole := explain(sweepPlanTestJoinSql); len(whole) == 0 {
			t.Fatal("the nearly empty day no longer turns the plain join, so this test shows nothing")
		}

		problems := []string{}
		if whole := explain(operatorBlockPointsSweepSql); 0 < len(whole) {
			problems = append(problems, fmt.Sprintf("planned for its values it reads all of %v", whole))
		}
		// as a connection that reuses the statement plans it
		results, err := conn.Conn().PgConn().Exec(ctx, `EXPLAIN (GENERIC_PLAN, FORMAT JSON) `+operatorBlockPointsSweepSql).ReadAll()
		server.Raise(err)
		if whole := sweepPlanTestWholeDays(t, results[0].Rows[0][0], leaves); 0 < len(whole) {
			problems = append(problems, fmt.Sprintf("planned for any values it reads all of %v", whole))
		}

		// the reads of the days when the statement runs: one of the newest day
		// for each sweep, and none of an older day
		newest := server.ContractPartitionName("transfer_contract", newDay)
		runLoops := func(sql string) map[string]int64 {
			t.Helper()
			var raw []byte
			server.Raise(conn.QueryRow(ctx, `EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) `+sql, windowStart, windowEnd, oldDay).Scan(&raw))
			loops := sweepPlanTestLoops(raw, leaves)
			if len(loops) != len(leaves) {
				t.Fatalf("the run names %d of %d contract days", len(loops), len(leaves))
			}
			return loops
		}
		oldLoops := func(loops map[string]int64) (count int64) {
			for relation, relationLoops := range loops {
				if relation != newest {
					count += relationLoops
				}
			}
			return
		}
		requireOneDay := func(workers string) {
			t.Helper()
			if loops := runLoops(operatorBlockPointsSweepSql); 0 < oldLoops(loops) || loops[newest] != sweepPlanTestSweeps {
				problems = append(problems, fmt.Sprintf("%s it reads the contract days %v times for %d sweeps of %s", workers, loops, sweepPlanTestSweeps, newest))
			}
		}
		server.RaisePgResult(conn.Exec(ctx, `SET max_parallel_workers_per_gather = 0`))
		requireOneDay("without workers")
		server.RaisePgResult(conn.Exec(ctx, `SET enable_partition_pruning = off`))
		if loops := runLoops(operatorBlockPointsSweepSql); oldLoops(loops) == 0 {
			t.Fatalf("without pruning a run still reads one day alone, %v, so this test shows nothing", loops)
		}
		server.RaisePgResult(conn.Exec(ctx, `RESET enable_partition_pruning`))

		// workers cost nothing here, as for a window with far more sweeps
		server.RaisePgResult(conn.Exec(ctx, `
			SET parallel_setup_cost = 0;
			SET parallel_tuple_cost = 0;
			SET min_parallel_table_scan_size = 0;
			SET min_parallel_index_scan_size = 0;
			SET max_parallel_workers_per_gather = 4
		`))
		explainLeader := func(sql string) (leader []string, parallel bool) {
			t.Helper()
			var raw []byte
			server.Raise(conn.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sql, windowStart, windowEnd, oldDay).Scan(&raw))
			return sweepPlanTestLeaderDays(t, raw, leaves)
		}
		if leader, parallel := explainLeader(sweepPlanTestSubquerySql); len(leader) != len(leaves) {
			t.Fatalf("the session's own process looks up only %v of a subquery's contracts (parallel %t), so this test shows nothing", leader, parallel)
		}
		if leader, parallel := explainLeader(operatorBlockPointsSweepSql); !parallel || 0 < len(leader) {
			problems = append(problems, fmt.Sprintf("the session's own process alone looks up the contracts of %v (parallel %t)", leader, parallel))
		}
		requireOneDay("with workers")
		if 0 < len(problems) {
			t.Fatalf("the operator block sweeps do not look up their contracts: %s", strings.Join(problems, "; "))
		}

		traffic, err := readOperatorBlockTraffic(ctx, windowStart, windowEnd, oldDay)
		if err != nil {
			t.Fatal(err)
		}
		if traffic.sweepCount != sweepPlanTestSweeps || len(traffic.payees) != 3 {
			t.Fatalf("read %d sweeps of %d networks, want %d of 3", traffic.sweepCount, len(traffic.payees), sweepPlanTestSweeps)
		}
	})
}
