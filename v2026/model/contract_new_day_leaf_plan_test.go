package model

// The hot reads of unexpired contracts on a new day's contract leaf before its
// first ANALYZE (Main, 2026-11-28 to 2026-11-30, from 00:00 UTC for 4 to 13
// minutes).
//
// From 23:30 UTC each read's statement names the next day's partitions too
// (unexpiredContractDaysAt). The next day's transfer_contract leaf reads never
// analyzed (reltuples -1, ClearEmptyLeafStatistics) until its first ANALYZE, a
// minute or more into its day (AnalyzeOpenLeaves). With no statistics
// PostgreSQL estimates a two-sided range at 0.5% of a table, the same as an
// equality, and with the day bounds written as plain comparisons the floor and
// the upper day bound were such a range on contract_id. The removed client's
// read binds one endpoint, and the plans made for it over the new day's first
// minutes added that range on the leaf's primary key to its endpoint index (a
// BitmapAnd). Every contract the new day had made was in the range, so each
// execution read all of their primary key entries, in each arm, until the
// leaf's first ANALYZE, while the leaf grew by about 1,500 contracts a second.
// The new leaves' primary keys returned 31 to 126 billion entries on those
// days, and Main's rows returned climbed from 2-7 to about 200 million a
// second.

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

const (
	// the closing day's contracts: fewer than an ANALYZE samples (30,000), so
	// the day's statistics are the same on every run
	newDayLeafClosingDayContracts = 20000
	// the new day's first minute, a contract a millisecond
	newDayLeafNewContracts = 60000
	// the most rows a read may examine in the new day's leaf: the client's own
	// contracts there and a margin, far below the leaf's
	newDayLeafExaminedLimit = 64
)

// Writes count contracts minted one every step from start, each into the
// partition of its id: one in openEvery open, the rest canceled. Their
// endpoints and payers cycle through id families of their own, apart from every
// id a read names.
func insertNewDayLeafContracts(ctx context.Context, conn server.PgConn, start time.Time, step time.Duration, count int, openEvery int) {
	server.RaisePgResult(conn.Exec(ctx, `
		INSERT INTO transfer_contract (
			contract_id, source_network_id, source_id, destination_network_id, destination_id,
			payer_network_id, transfer_byte_count, create_time, expiration_time, close_time, outcome
		)
		SELECT
			(lpad(to_hex(minted.ms), 12, '0') || lpad(to_hex(i), 20, '0'))::uuid,
			('a1000000-0000-4000-8000-' || lpad(to_hex(i % 4000), 12, '0'))::uuid,
			('b1000000-0000-4000-8000-' || lpad(to_hex(i % 4000), 12, '0'))::uuid,
			('c1000000-0000-4000-8000-' || lpad(to_hex(i % 900), 12, '0'))::uuid,
			('d1000000-0000-4000-8000-' || lpad(to_hex(i % 900), 12, '0'))::uuid,
			('a1000000-0000-4000-8000-' || lpad(to_hex(i % 4000), 12, '0'))::uuid,
			1024,
			to_timestamp(minted.ms / 1000.0) AT TIME ZONE 'UTC',
			to_timestamp(minted.ms / 1000.0 + 3600) AT TIME ZONE 'UTC',
			CASE WHEN i % $3 = 0 THEN NULL ELSE to_timestamp(minted.ms / 1000.0 + 60) AT TIME ZONE 'UTC' END,
			CASE WHEN i % $3 = 0 THEN NULL ELSE 'canceled' END
		FROM generate_series(0, $4::bigint - 1) AS i
		CROSS JOIN LATERAL (SELECT $1::bigint + i * $2::bigint AS ms) AS minted
	`, start.UnixMilli(), step.Milliseconds(), openEvery, count))
}

// The rows this transaction has read from the leaf so far: by sequential scans
// of it, and as entries of its indexes.
func newDayLeafRowsRead(t testing.TB, ctx context.Context, tx server.PgTx, leaf string) (read int64) {
	t.Helper()
	server.Raise(tx.QueryRow(ctx, `
		SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(relation.oid)), 0)::bigint
		FROM pg_class relation
		WHERE relation.oid = to_regclass($1) OR relation.oid IN (
			SELECT indexrelid FROM pg_index WHERE indrelid = to_regclass($1)
		)
	`, "public."+leaf).Scan(&read))
	return
}

// The statement with its day bounds as the plain comparisons the hot reads
// were written with before 2026-12-01, rendered as they ran.
func plainContractDaysStatement(t testing.TB, template string) string {
	t.Helper()
	statement := template
	bound := false
	for _, column := range unexpiredContractIdBoundColumns {
		if strings.Contains(statement, unexpiredContractIdBoundSql(column)) {
			bound = true
			statement = strings.ReplaceAll(statement, unexpiredContractIdBoundSql(column), fmt.Sprintf(
				`%[1]s >= %[2]s AND %[1]s >= %[3]s AND %[1]s < %[4]s`,
				column,
				unexpiredContractIdFloorSql,
				contractDaysLowerSql,
				contractDaysUpperSql,
			))
		}
	}
	if !bound {
		t.Fatalf("the statement has no bound: %s", statement)
	}
	return statement
}

// The scans of the leaf in the statement's generic plan, for a failure's
// message. EXPLAIN (GENERIC_PLAN) takes the statement's parameters unbound, so
// it goes as a simple query, which pgx would otherwise fill in.
func newDayLeafGenericScans(t testing.TB, ctx context.Context, conn server.PgConn, sql string, leaf string) (scans []string) {
	t.Helper()
	results, err := conn.Conn().PgConn().Exec(ctx, `EXPLAIN (GENERIC_PLAN, FORMAT JSON) `+sql).ReadAll()
	server.Raise(err)
	if len(results) != 1 || len(results[0].Rows) != 1 {
		t.Fatalf("EXPLAIN (GENERIC_PLAN) returned %d results", len(results))
	}
	var plans []map[string]any
	server.Raise(json.Unmarshal(results[0].Rows[0][0], &plans))
	var inspect func(node map[string]any)
	inspect = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		index, _ := node["Index Name"].(string)
		if relation == leaf || strings.HasPrefix(index, leaf+"_") {
			scans = append(scans, strings.TrimSpace(fmt.Sprintf("%v %s", node["Node Type"], index)))
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
	return
}

// The scans of the leaf in a plan made for the removed client's read with its
// client and limit written in, and the rows each examined, for the log.
func newDayLeafRemovedClientScans(t testing.TB, ctx context.Context, conn server.PgConn, sql string, clientId server.Id, leaf string) (scans []string) {
	t.Helper()
	statement := strings.NewReplacer(
		"$1", contractIdLiteralSql(clientId),
		"$2", fmt.Sprint(clientRemovedOpenContractLimit),
	).Replace(sql)
	var raw []byte
	server.Raise(conn.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+statement).Scan(&raw))
	var plans []map[string]any
	server.Raise(json.Unmarshal(raw, &plans))
	var inspect func(node map[string]any)
	inspect = func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		index, _ := node["Index Name"].(string)
		if relation == leaf || strings.HasPrefix(index, leaf+"_") {
			examined := 0.0
			for _, key := range []string{"Actual Rows", "Rows Removed by Filter", "Rows Removed by Index Recheck"} {
				if value, ok := node[key].(float64); ok {
					examined += value
				}
			}
			scans = append(scans, strings.TrimSpace(fmt.Sprintf("%v %s (%.0f rows examined)", node["Node Type"], index, examined)))
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
	return
}

// Every hot read of unexpired contracts reads a new day's leaf only through
// the endpoints it names, from the day's first contracts to the leaf's first
// ANALYZE: in the plan PostgreSQL chooses for a connection that ran it before
// midnight (auto), in the generic plan it caches then, and in a plan made
// afresh over the day's first minute. The removed client's read returns the
// client's open contracts of both days.
//
// The test database is cut over from the current day. Its next day's leaf
// stands as the maintenance tasks leave it before midnight, empty and never
// analyzed, with its autovacuum off so that no ANALYZE ends that state
// mid-test, and each read is prepared as it runs at 23:50 UTC, naming both
// days. The removed client's read with its day bounds as plain comparisons, as
// it ran before, examines every one of the new day's contracts in a plan made
// over the day's first minute: the root cause, which the test proves against
// the read's own statement.
func TestUnexpiredContractReadsReadANewDaysUnanalyzedLeafByTheirEndpoints(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		now := server.NowUtc()
		today := server.ContractPartitionDayStart(now)
		tomorrow := server.ContractPartitionGranularity.NextRangeStart(today)
		server.Testing_PartitionContractsFrom(ctx, today)
		todayLeaf := server.ContractPartitionName("transfer_contract", today)
		newDayLeaf := server.ContractPartitionName("transfer_contract", tomorrow)

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// Main's planner costs (by-us-fmt-5-edge-2 postgresql.conf)
		server.RaisePgResult(conn.Exec(ctx, `SET random_page_cost = 1.1`))
		server.RaisePgResult(conn.Exec(ctx, `SET effective_cache_size = '768GB'`))
		server.RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE public.%s SET (autovacuum_enabled = off)`, newDayLeaf)))

		// the closing day, analyzed
		insertNewDayLeafContracts(ctx, conn, today, 4*time.Second, newDayLeafClosingDayContracts, 20)
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE public.`+todayLeaf))

		// the removed client's open contracts, as the source and as the
		// destination: two of the closing day inside the floor now, and one of
		// the new day's first second once the day starts
		ids := newUnexpiredContractReadIds()
		clientContracts := []string{}
		insertClientContracts := func(minted time.Time) {
			for _, asSource := range []bool{true, false} {
				contractId := contractIdMintedAt(minted)
				sourceId, destinationId := ids.sourceId, server.NewId()
				if !asSource {
					sourceId, destinationId = server.NewId(), ids.sourceId
				}
				server.RaisePgResult(conn.Exec(ctx, `
					INSERT INTO transfer_contract (
						contract_id, source_network_id, source_id, destination_network_id, destination_id,
						payer_network_id, transfer_byte_count, create_time, expiration_time
					)
					VALUES ($1, $2, $3, $4, $5, $2, 1024, $6, $7)
				`, contractId, server.NewId(), sourceId, server.NewId(), destinationId, server.MinTime(minted, now), minted.Add(time.Hour)))
				clientContracts = append(clientContracts, contractId.String())
			}
		}
		insertClientContracts(server.MaxTime(now.Add(-20*time.Minute), today.Add(time.Second)))
		insertClientContracts(server.MaxTime(now.Add(-5*time.Minute), today.Add(2*time.Second)))

		// the next day's leaf as it stands before midnight: empty, never
		// analyzed
		leafState := func() (relpages int64, reltuples float64) {
			server.Raise(conn.QueryRow(ctx, `SELECT relpages::bigint, reltuples::float8 FROM pg_class WHERE oid = to_regclass($1)`, "public."+newDayLeaf).Scan(&relpages, &reltuples))
			return
		}
		var leafBytes int64
		server.Raise(conn.QueryRow(ctx, `SELECT pg_relation_size(to_regclass($1))`, "public."+newDayLeaf).Scan(&leafBytes))
		if relpages, reltuples := leafState(); leafBytes != 0 || relpages != 0 || 0 <= reltuples {
			t.Fatalf("%s holds %d bytes, relpages %d, reltuples %.0f, not as the next day's leaf stands before midnight", newDayLeaf, leafBytes, relpages, reltuples)
		}

		// each read as it runs at 23:50 UTC, naming both days; and, last, the
		// removed client's read with its day bounds as plain comparisons, as it
		// ran on 2026-11-28 to 2026-11-30
		days := unexpiredContractDaysAt(tomorrow.Add(-10 * time.Minute))
		reads := unexpiredContractReads(t, ids)
		hotReadCount := len(reads)
		reads = append(reads, unexpiredContractRead{
			name:     "removed client open contracts with plain day bounds",
			template: plainContractDaysStatement(t, removedClientOpenContractsSql),
			args:     []any{ids.sourceId, clientRemovedOpenContractLimit},
		})
		// each statement prepared once for each plan cache mode, and run as a
		// connection runs it after 23:30: five custom plans, then PostgreSQL's
		// choice (auto), or the mode's
		modes := []string{"auto", "force_generic_plan", "force_custom_plan"}
		names := map[string][]string{}
		for _, mode := range modes {
			for i, read := range reads {
				name := fmt.Sprintf("new_day_%s_%d", mode, i)
				_, err := conn.Conn().Prepare(ctx, name, days.render(read.template))
				server.Raise(err)
				names[mode] = append(names[mode], name)
			}
		}
		run := func(mode string, times int) (examined []int64, rows [][]string) {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(context.WithoutCancel(ctx))
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode))
			for i, read := range reads {
				var readExamined int64
				readRows := []string{}
				for range times {
					before := newDayLeafRowsRead(t, ctx, tx, newDayLeaf)
					readRows = []string{}
					result, err := tx.Query(ctx, names[mode][i], read.args...)
					server.WithPgResult(result, err, func() {
						for result.Next() {
							values, err := result.Values()
							server.Raise(err)
							if id, ok := values[0].([16]byte); ok {
								readRows = append(readRows, server.Id(id).String())
							}
						}
					})
					readExamined = newDayLeafRowsRead(t, ctx, tx, newDayLeaf) - before
				}
				slices.Sort(readRows)
				rows = append(rows, readRows)
				examined = append(examined, readExamined)
			}
			return
		}
		for _, mode := range modes {
			run(mode, 6)
		}

		// the new day's first minute, the client's contracts in its first second
		insertClientContracts(tomorrow.Add(500 * time.Millisecond))
		slices.Sort(clientContracts)
		insertNewDayLeafContracts(ctx, conn, tomorrow, time.Millisecond, newDayLeafNewContracts, 1)
		if _, reltuples := leafState(); 0 <= reltuples {
			t.Fatalf("%s was analyzed mid-test (reltuples %.0f)", newDayLeaf, reltuples)
		}
		var newDayContracts int64
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM public.`+newDayLeaf).Scan(&newDayContracts))

		witnessed := map[string]int64{}
		for _, mode := range modes {
			examined, rows := run(mode, 1)
			for i, read := range reads {
				removedClientRead := read.template == removedClientOpenContractsSql || hotReadCount <= i
				if removedClientRead && !slices.Equal(rows[i], clientContracts) {
					t.Fatalf("%s (%s) returned %v, want the client's open contracts %v", read.name, mode, rows[i], clientContracts)
				}
				t.Logf("%s (%s): %d rows of the new day's leaf examined, %d returned; generic plan scans %v",
					read.name, mode, examined[i], len(rows[i]),
					newDayLeafGenericScans(t, ctx, conn, days.render(read.template), newDayLeaf))
				if removedClientRead {
					t.Logf("%s: a fresh plan scans %v", read.name,
						newDayLeafRemovedClientScans(t, ctx, conn, days.render(read.template), ids.sourceId, newDayLeaf))
				}
				if hotReadCount <= i {
					witnessed[mode] = examined[i]
					continue
				}
				if newDayLeafExaminedLimit < examined[i] {
					t.Fatalf(
						"%s (%s) examined %d rows of %s, whose new day holds %d contracts; its generic plan scans the leaf by %v",
						read.name, mode, examined[i], newDayLeaf, newDayContracts,
						newDayLeafGenericScans(t, ctx, conn, days.render(read.template), newDayLeaf),
					)
				}
			}
		}
		// the root cause, against the read's own statement: with plain day
		// bounds, a plan made over the new day's first minute reads every one of
		// its contracts
		if witnessed["force_custom_plan"] < newDayContracts {
			t.Fatalf("with plain day bounds the removed client's read examined %v rows of %s, whose new day holds %d contracts; the test no longer sees the root cause", witnessed, newDayLeaf, newDayContracts)
		}
	})
}
