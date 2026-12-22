package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// How the phase 2 side statements are planned once the replaced indexes are
// gone (docs/HOT-CONTRACT-CLOSE.md): each finds its contracts by a condition on
// a side table's index and reads them by their primary key alone, as a custom
// and as a generic plan; and the two that read many contracts, an epoch's whole
// window and the zero carry judge, read no more of them than before.

// The indexes that are a primary key, by name.
func contractHotCloseTestPrimaryKeys(t testing.TB, ctx context.Context) map[string]bool {
	t.Helper()
	primaryKeys := map[string]bool{}
	for _, name := range contractHotCloseTestRows(t, ctx, `SELECT indexrelid::regclass::text FROM pg_index WHERE indisprimary`) {
		primaryKeys[name] = true
	}
	return primaryKeys
}

// The table of relation's partition tree, without its leaf's suffix.
func contractHotCloseTestParent(relation string) string {
	for _, table := range []string{"transfer_contract", "contract_open_set", "contract_close_set", "contract_close_unstamped"} {
		if relation == table || strings.HasPrefix(relation, table+"_p2") || relation == table+"_legacy" || relation == table+"_default" {
			return table
		}
	}
	return relation
}

// EXPLAIN of sql with sequential scans priced out, so a plan has one only where
// no index can serve: the custom plan of args, or the generic one.
func contractHotCloseTestPlan(t testing.TB, ctx context.Context, sql string, generic bool, args ...any) ([]indexDietPlanNode, string) {
	t.Helper()
	var raw []byte
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
		if generic {
			// the parameters stay unbound, which only the simple protocol
			// sends
			results, err := tx.Conn().PgConn().Exec(ctx, `EXPLAIN (GENERIC_PLAN, FORMAT JSON) `+sql).ReadAll()
			server.Raise(err)
			raw = results[0].Rows[0][0]
		} else {
			server.Raise(tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sql, args...).Scan(&raw))
		}
	}, server.OptNoRetry())
	var plans []struct {
		Plan indexDietPlanNode `json:"Plan"`
	}
	server.Raise(json.Unmarshal(raw, &plans))
	if len(plans) != 1 {
		t.Fatalf("%d plans for one statement", len(plans))
	}
	return lingerPlanNodes(plans[0].Plan), string(raw)
}

// With the replaced indexes gone, no side statement scans a table, or walks
// an index of transfer_contract other than its primary key by contract id.
func TestContractHotClosePhase2SideStatementsReadContractsByPrimaryKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotClosePhase2TestFixture(t, ctx)
		first := f.pairs[0]
		insertIndexDietClosedContracts(t, ctx, nil, nil, server.NewId(), f.now, 20000)
		insertIndexDietClosedContracts(t, ctx, &first.source, nil, f.payerA, f.now, 5000)
		insertIndexDietClosedContracts(t, ctx, nil, &first.destination, f.payerB, f.now, 5000)
		contractHotCloseTestMirrors(t, ctx)
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		server.MaintenanceDb(ctx, func(conn server.PgConn) {
			for _, table := range []string{"transfer_contract", "contract_open_set", "contract_close_set", "contract_close_unstamped", "contract_origin_linger"} {
				server.RaisePgResult(conn.Exec(ctx, `ANALYZE `+table))
			}
		}, server.OptReadWrite(), server.OptNoRetry())
		primaryKeys := contractHotCloseTestPrimaryKeys(t, ctx)
		planned := map[string]bool{}
		for _, reader := range contractHotClosePhase2TestReaders(f) {
			if planned[reader.side] {
				continue
			}
			planned[reader.side] = true
			// the census asks of each credited contract whether it is still
			// live, as before; over this fixture's few contracts that is a hash
			// of every contract id
			hashesContractIds := strings.Contains(reader.legacy, "FROM transfer_contract live WHERE live.contract_id=usage.contract_id")
			for _, generic := range []bool{false, true} {
				nodes, raw := contractHotCloseTestPlan(t, ctx, reader.side, generic, reader.args...)
				sideReads := 0
				for _, node := range nodes {
					table := contractHotCloseTestParent(node.Relation)
					switch table {
					case "transfer_contract":
						if hashesContractIds && node.Filter == "" && node.IndexCondition == "" && node.RecheckCondition == "" {
							continue
						}
						if node.NodeType != "Index Scan" && node.NodeType != "Index Only Scan" || !primaryKeys[node.Index] || !strings.Contains(node.IndexCondition, "contract_id = ") {
							t.Fatalf("%s (generic %t) reads contracts by %s of %q on %q:\n%s", reader.name, generic, node.NodeType, node.Index, node.IndexCondition, raw)
						}
					case "contract_open_set", "contract_close_set", "contract_close_unstamped":
						sideReads += 1
						if node.NodeType == "Seq Scan" {
							t.Fatalf("%s (generic %t) scans %s:\n%s", reader.name, generic, node.Relation, raw)
						}
					}
				}
				if sideReads == 0 {
					t.Fatalf("%s (generic %t) reads no side table:\n%s", reader.name, generic, raw)
				}
			}
		}
		t.Logf("%d statements planned", len(planned))

		// each lookup of an epoch's contract reads one day's leaf, not one
		// lookup in every leaf
		nodes, raw := stWholeWindowPlanOf(t, ctx, stEpochUsageSideStatements, true, f.now.Add(-2*time.Hour), f.now.Add(time.Minute))
		ids, lookups, leaves := 0.0, 0.0, 0
		for _, node := range nodes {
			switch contractHotCloseTestParent(node.Relation) {
			case "transfer_contract":
				lookups += node.Loops
				leaves += 1
			case "contract_close_set":
				ids += node.Rows * node.Loops
			}
		}
		if ids < 10 || lookups != ids || leaves < 2 {
			t.Fatalf("%.0f contracts took %.0f lookups over %d leaves:\n%s", ids, lookups, leaves, raw)
		}
	})
}

// Whether node reads its leaf's contracts, all or by their creation time, for
// the few that its filter keeps: with no condition at all, or for the open ones,
// which only a dropped index told apart.
func contractHotCloseTestWalksContracts(node indexDietPlanNode) bool {
	if contractHotCloseTestParent(node.Relation) != "transfer_contract" || strings.Contains(node.IndexCondition, "contract_id = ") {
		return false
	}
	return node.IndexCondition == "" && node.RecheckCondition == "" && node.Filter != "" || strings.Contains(node.Filter, "outcome IS NULL")
}

// The leaves with enough contracts to tell a walk: an empty leaf is read by
// whichever index, all alike.
func contractHotCloseTestWalkOf(t testing.TB, ctx context.Context) func(node indexDietPlanNode) bool {
	t.Helper()
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		for _, table := range []string{"transfer_contract", "contract_open_set", "contract_close_set", "contract_close_unstamped"} {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE `+table))
		}
	}, server.OptReadWrite(), server.OptNoRetry())
	filled := map[string]bool{}
	for _, leaf := range contractHotCloseTestRows(t, ctx, `SELECT tableoid::regclass::text FROM transfer_contract GROUP BY tableoid HAVING 1000 < count(*)`) {
		filled[leaf] = true
	}
	return func(node indexDietPlanNode) bool {
		return filled[node.Relation] && contractHotCloseTestWalksContracts(node)
	}
}

// No statement the epoch reads choose for the window walks the contracts.
func requireContractHotCloseEpochReadsWalkNothing(t testing.TB, ctx context.Context, stage string, chosen *stEpochUsageStatements, start time.Time, end time.Time, walks func(node indexDietPlanNode) bool) {
	t.Helper()
	for name, statement := range map[string]struct {
		sql  string
		args []any
	}{
		"usage":               {chosen.usage, []any{start, end}},
		"whole usage":         {chosen.wholeUsage, []any{start, end}},
		"bound":               {chosen.bound, []any{start, end, 1 << 20}},
		"census":              {chosen.originalUsage, []any{start, end}},
		"amended usage":       {chosen.amendedUsage, []any{start, end}},
		"whole amended usage": {chosen.wholeAmendedUsage, []any{start, end}},
	} {
		for _, generic := range []bool{false, true} {
			nodes, raw := contractHotCloseTestPlan(t, ctx, statement.sql, generic, statement.args...)
			for _, node := range nodes {
				if walks(node) {
					t.Fatalf("%s, %s (generic %t) walks the contracts by %s of %q for %q:\n%s", stage, name, generic, node.NodeType, node.Index, node.Filter, raw)
				}
			}
		}
	}
}

// An epoch's window is read through transfer_contract_closed_usage for as long
// as that index is there, however complete the side tables are: from the close
// set each contract costs a lookup, several times the time of a slice, and an
// epoch read again from its start has to fit its commit window. Once the index
// is gone, or invalid as while an undone drop is built again, the window takes
// the close set if it covers it. With neither, the read is refused before it
// reads a contract. In no state does a statement it chooses walk the contracts,
// which the previous one would.
func TestContractHotCloseEpochWindowKeepsItsIndexWhileItIsThere(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotClosePhase2TestFixture(t, ctx)
		insertIndexDietClosedContracts(t, ctx, nil, nil, server.NewId(), f.now, 20000)
		walks := contractHotCloseTestWalkOf(t, ctx)
		start, end := f.now.Add(-12*time.Minute), f.now.Add(-11*time.Minute)

		exec := func(statements ...string) {
			t.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				for _, statement := range statements {
					server.RaisePgResult(conn.Exec(ctx, statement))
				}
			})
			contractHotCloseReads.forget()
		}
		closeReads := func(path string) float64 {
			return testutil.ToFloat64(contractHotCloseReadsCounter.WithLabelValues(contractHotCloseSideClose, path))
		}
		requireChosen := func(stage string, want *stEpochUsageStatements, path string) {
			t.Helper()
			counted := closeReads(path)
			chosen, err := stEpochUsageStatementsFor(ctx, start)
			if err != nil {
				t.Fatalf("%s: %v", stage, err)
			}
			if chosen != want {
				t.Fatalf("%s: the epoch reads chose\n%s", stage, chosen.usage)
			}
			if got := closeReads(path) - counted; got != 1 {
				t.Fatalf("%s: counted %.0f %s reads of the close set, want 1", stage, got, path)
			}
			// the previous statements walk the open contracts' own small index,
			// as they always have
			if chosen != stEpochUsageLegacyStatements {
				requireContractHotCloseEpochReadsWalkNothing(t, ctx, stage, chosen, start, end, walks)
			}
		}
		// a refused read runs nothing on the contracts, and is tried again as a
		// failed one is: it is no refused row, which would fail an epoch at once
		requireRefused := func(stage string) {
			t.Helper()
			observed, statements, closeScope := observePgStatements(t, ctx)
			defer closeScope()
			_, sliceErr := readStEpochAmendedUsageWindow(observed, newStEpochPlainUsage(17), start, end, false)
			_, wholeErr := GetStEpochProviderUsageAtEpoch(observed, 17, start, end)
			for name, err := range map[string]error{"slice": sliceErr, "whole": wholeErr} {
				var refusedRow *stEpochUsageRefusal
				if err == nil || !strings.Contains(err.Error(), "it would read every contract") || errors.As(err, &refusedRow) {
					t.Fatalf("%s: the %s read ends with %v, want a refusal that is tried again", stage, name, err)
				}
			}
			for _, statement := range statements.take() {
				if strings.Contains(statement, "FROM transfer_contract") {
					t.Fatalf("%s: the refused read ran %s", stage, statement)
				}
			}
		}
		const closeSetPartial = `UPDATE contract_hot_close_state SET close_set_from = now() AT TIME ZONE 'UTC', close_set_complete_time = NULL WHERE singleton`

		requireChosen("before the fill", stEpochUsageLegacyStatements, contractHotCloseReadLegacy)
		contractHotCloseTestComplete(t, ctx)
		requireChosen("with both sets complete", stEpochUsageOpenSideStatements, contractHotCloseReadIndex)
		contractHotCloseTestDropOpenSideIndexes(t, ctx)
		requireChosen("without the open side's indexes", stEpochUsageOpenSideStatements, contractHotCloseReadIndex)
		exec(closeSetPartial)
		requireChosen("without the open side's indexes, before the close set is complete", stEpochUsageOpenSideStatements, contractHotCloseReadLegacy)

		// from here on the state row's removal is no rollback any more
		exec(server.ContractHotCloseRollbackStateSql)
		requireRefused("without the open side's indexes and the state row")
		nodes, raw := contractHotCloseTestPlan(t, ctx, stEpochProviderOriginalUsageSql, false, start, end)
		if !slices.ContainsFunc(nodes, walks) {
			t.Fatalf("the previous census walks no contracts without the open side's indexes, so the refusal proves nothing:\n%s", raw)
		}

		exec(`INSERT INTO contract_hot_close_state (capture_time, close_set_from) VALUES (now() AT TIME ZONE 'UTC', now() AT TIME ZONE 'UTC')`)
		contractHotCloseTestComplete(t, ctx)
		for _, index := range []struct {
			name  string
			build []string
		}{
			// the last three go together, and any of them could serve the window
			{name: "dropped", build: []string{
				`DROP INDEX transfer_contract_closed_usage`,
				`DROP INDEX transfer_contract_destination_id_close_time`,
				`DROP INDEX transfer_contract_audit_closed_null_day`,
			}},
			// the first step of building it again: the leaves have no part yet
			{name: "invalid", build: []string{`CREATE INDEX transfer_contract_closed_usage ON ONLY transfer_contract (close_time, contract_id) WHERE outcome IS NOT NULL`}},
		} {
			exec(index.build...)
			contractHotCloseTestComplete(t, ctx)
			requireChosen("with the window's index "+index.name, stEpochUsageSideStatements, contractHotCloseReadSideTable)
			exec(closeSetPartial)
			requireRefused("with the window's index " + index.name + " and a partial close set")
			nodes, raw := contractHotCloseTestPlan(t, ctx, stEpochProviderUsageOpenSideSql, false, start, end)
			if !slices.ContainsFunc(nodes, walks) {
				t.Fatalf("the window walks no contracts with its index %s, so the refusal proves nothing:\n%s", index.name, raw)
			}
		}
	})
}

// Between the drop of the open side's seven indexes and a close set that covers
// the window, no epoch read walks the contracts: their undated probe and open
// arm have moved, and the window still has transfer_contract_closed_usage. The
// previous census, which would be left running if the reads moved in one step,
// walks them.
func TestContractHotCloseEpochReadsNeedNoOpenSideIndex(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotClosePhase2TestFixture(t, ctx)
		insertIndexDietClosedContracts(t, ctx, nil, nil, server.NewId(), f.now, 20000)
		contractHotCloseTestDropOpenSideIndexes(t, ctx)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE contract_hot_close_state SET open_set_complete_time = now() AT TIME ZONE 'UTC' - interval '1 second' WHERE singleton`))
		})
		contractHotCloseReads.forget()
		walks := contractHotCloseTestWalkOf(t, ctx)

		// a minute from before the triggers, a small part of the contracts
		start, end := f.now.Add(-12*time.Minute), f.now.Add(-11*time.Minute)
		chosen, err := stEpochUsageStatementsFor(ctx, start)
		server.Raise(err)
		requireContractHotCloseEpochReadsWalkNothing(t, ctx, "between the drops", chosen, start, end, walks)
		nodes, raw := contractHotCloseTestPlan(t, ctx, stEpochProviderOriginalUsageSql, false, start, end)
		if !slices.ContainsFunc(nodes, walks) {
			t.Fatalf("the previous census walks no contracts without the open side's indexes, so this test proves nothing:\n%s", raw)
		}
	})
}

// A whole window through the close set: its ids from the close set's own key
// in one range, sorted in memory, each contract read once by its primary key,
// and the archive hashed in one batch. Nothing materializes, spills, runs in
// parallel or touches a close report, as in the previous plan
// (TestStEpochUsageWholeWindowPlan).
func TestContractHotCloseEpochUsageWholeWindowPlan(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseReads.forget()
		t.Cleanup(contractHotCloseReads.forget)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, server.ContractHotCloseOperatorSql))
		})
		base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		const hours, perHour = 4, 36000
		snapshot := &contractUsageSnapshot{Version: 1, ByteCount: 11, Providers: []contractProviderUsage{{ClientId: server.NewId(), NetworkId: server.NewId(), ByteCount: 11}}}
		server.Tx(ctx, func(tx server.PgTx) {
			// ids in creation order, as the contracts' ids are
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_contract
					(contract_id,source_id,source_network_id,destination_id,destination_network_id,
					 transfer_byte_count,create_time,outcome,close_time,provider_usage,usage_origin_is_source)
				SELECT (lpad(to_hex(floor(extract(epoch FROM $1::timestamp + n * interval '100 milliseconds') * 1000)::bigint), 12, '0') || substr(md5('plan-'||n), 1, 20))::uuid,
					md5('plan-source-'||n)::uuid,$2,md5('plan-destination-'||n)::uuid,$3,
					1000000,$1::timestamp-interval '1 hour','settled',$1::timestamp+n*interval '100 milliseconds',$4,true
				FROM generate_series(0,$5::int-1) n
			`, base, server.NewId(), server.NewId(), snapshot, hours*perHour))
		})
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `VACUUM ANALYZE transfer_contract`))
			server.RaisePgResult(conn.Exec(ctx, `VACUUM ANALYZE contract_close_set`))
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE st_provider_usage_archive`))
		})
		start, end := base.Add(2*time.Hour), base.Add(3*time.Hour)
		nodes, raw := stWholeWindowPlanOf(t, ctx, stEpochUsageSideStatements, true, start, end)
		contracts, ids, sorted := 0.0, 0.0, 0.0
		for _, node := range nodes {
			switch {
			case node.Relation == "contract_close_report_evidence" || node.Relation == "contract_close_report":
				t.Fatalf("the read touched a close report: %s", raw)
			case node.Type == "Materialize" || node.Type == "Gather" || node.Type == "Gather Merge" || (node.Type == "CTE Scan" && node.Cte != "missing_time"):
				t.Fatalf("the read has a %s node: %s", node.Type, raw)
			case node.TempBlocks > 0:
				t.Fatalf("the read spilled %v temp blocks in %s: %s", node.TempBlocks, node.Type, raw)
			case node.Type == "Hash" && node.HashBatches != 1:
				t.Fatalf("the archive hash ran in %v batches: %s", node.HashBatches, raw)
			case node.Relation == "transfer_contract":
				if node.Type != "Index Scan" || node.Index != "transfer_contract_pkey" || !strings.Contains(node.IndexCond, "contract_id = ") {
					t.Fatalf("the read fetched contracts by %s of %q: %s", node.Type, node.Index, raw)
				}
				contracts += node.Rows * node.Loops
			case contractHotCloseTestParent(node.Relation) == "contract_close_set":
				if !strings.Contains(node.IndexCond, "close_time") {
					t.Fatalf("the read walks %q on %q: %s", node.Index, node.IndexCond, raw)
				}
				ids += node.Rows * node.Loops
			case node.Type == "Bitmap Index Scan":
				if !strings.Contains(node.IndexCond, "close_time") {
					t.Fatalf("the read walks %q on %q: %s", node.Index, node.IndexCond, raw)
				}
			case node.Type == "Sort":
				sorted += node.Rows * node.Loops
			}
		}
		if contracts != perHour || ids != perHour || sorted != perHour {
			t.Fatalf("the read fetched %v contracts of %v ids, %v sorted, want %d of each: %s", contracts, ids, sorted, perHour, raw)
		}
	})
}

// The judge through the close set reads each candidate along the destination
// index, newest close first, and stops: it reads no more closes, and no more
// contracts, than the read limits and the older search's bound, though each
// window holds more (TestZeroCarryEvidencePlansAreCandidateBounded).
func TestContractHotCloseZeroCarryPlansAreCandidateBounded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, server.ContractHotCloseOperatorSql))
		})
		const destinations, perDestination, readLimit, olderSearchLimit, candidates = 500, 60, 40, 10, 20
		server.Tx(ctx, func(tx server.PgTx) {
			// 60 closes of each destination over the last day, and as many
			// again a week old
			for _, age := range []string{"0 days", "7 days"} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO transfer_contract (
						contract_id, source_network_id, source_id, destination_network_id, destination_id,
						transfer_byte_count, create_time, close_time, outcome, provider_usage, usage_origin_is_source
					)
					SELECT overlay(gen_random_uuid()::text PLACING 'f' FROM 1 FOR 1)::uuid, gen_random_uuid(), gen_random_uuid(),
						lpad(to_hex(d), 32, '0')::uuid, lpad(to_hex(d), 32, '0')::uuid,
						1048576, closed - interval '30 seconds', closed, 'settled',
						'{"version":1,"byte_count":0,"providers":[]}'::jsonb, true
					FROM generate_series(1, $2::int) AS d
					CROSS JOIN generate_series(1, $3::int) AS n
					CROSS JOIN LATERAL (SELECT $1::timestamp - $4::text::interval - n * interval '20 minutes' - (d % 7) * interval '1 second' AS closed) AS times
				`, now, destinations, perDestination, age))
			}
			server.RaisePgResult(tx.Exec(ctx, `ANALYZE transfer_contract`))
			server.RaisePgResult(tx.Exec(ctx, `ANALYZE contract_close_set`))
		})
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		clientIds, froms := []string{}, []string{}
		const layout = "2006-01-02 15:04:05.999999"
		for i := range candidates {
			clientIds = append(clientIds, fmt.Sprintf("'00000000-0000-0000-0000-%012x'", i+1))
			froms = append(froms, fmt.Sprintf("'%s'", now.Add(-ProviderZeroCarryWindow).Format(layout)))
		}
		arguments := fmt.Sprintf("ARRAY[%s]::uuid[], ARRAY[%s]::timestamp[], '%s'::timestamp, '%s'::uuid, %d",
			strings.Join(clientIds, ","), strings.Join(froms, ","), now.Format(layout), providerZeroCarryContractIdFloor(now.Add(-ProviderZeroCarryWindow)), readLimit)
		for _, statement := range []struct {
			name       string
			query      string
			parameters string
			arguments  string
			bound      float64
		}{
			{"evidence", providerZeroCarryEvidenceSideSql(), "uuid[], timestamp[], timestamp, uuid, int", arguments, candidates * readLimit},
			{"confirmation", providerZeroCarryConfirmationSideSql(), "uuid[], timestamp[], timestamp, uuid, int, int", fmt.Sprintf("%s, %d", arguments, olderSearchLimit), candidates * (readLimit + olderSearchLimit)},
		} {
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				var raw []byte
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode))
					server.RaisePgResult(tx.Exec(ctx, "PREPARE hot_close_zero_carry_plan("+statement.parameters+") AS "+statement.query))
					// EXPLAIN takes no bind parameters: the arguments are literals
					server.Raise(tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE hot_close_zero_carry_plan("+statement.arguments+")").Scan(&raw))
					server.RaisePgResult(tx.Exec(ctx, "DEALLOCATE hot_close_zero_carry_plan"))
				}, server.OptNoRetry())
				var plans []struct{ Plan zeroCarryPlanNode }
				server.Raise(json.Unmarshal(raw, &plans))
				examined := map[string]float64{}
				var inspect func(node zeroCarryPlanNode)
				inspect = func(node zeroCarryPlanNode) {
					table := contractHotCloseTestParent(node.Relation)
					examined[table] += (node.Rows + node.Removed) * node.Loops
					switch table {
					case "transfer_contract":
						if node.NodeType != "Index Scan" || node.IndexName != "transfer_contract_pkey" {
							t.Errorf("%s %s: contracts read by %s of %q", statement.name, mode, node.NodeType, node.IndexName)
						}
					case "contract_close_set":
						if node.NodeType != "Index Scan" && node.NodeType != "Index Only Scan" {
							t.Errorf("%s %s: the close set read by %s", statement.name, mode, node.NodeType)
						}
					}
					for _, child := range node.Plans {
						inspect(child)
					}
				}
				inspect(plans[0].Plan)
				t.Logf("%s %s: %.0f closes and %.0f contracts examined", statement.name, mode, examined["contract_close_set"], examined["transfer_contract"])
				for _, table := range []string{"contract_close_set", "transfer_contract"} {
					if examined[table] == 0 || statement.bound < examined[table] {
						t.Errorf("%s %s: examined %.0f rows of %s, want at most the candidates' bounds (%.0f): %s", statement.name, mode, examined[table], table, statement.bound, raw)
					}
				}
			}
		}
	})
}
