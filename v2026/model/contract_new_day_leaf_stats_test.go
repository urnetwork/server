package model

// The provider stats reads on a new day's contract leaf before its first
// ANALYZE (Main, 2026-12-02 from 00:00 UTC). They bound their contracts by
// close_time or create_time, and the window's contract reads also by a
// contract id floor, but never by a day's upper contract id. On 2026-12-02 the
// new day's leaf primary key returned 545 million entries in the day's first
// minute, before the leaf's first ANALYZE, and these reads ran slow in the same
// minute. The test holds each of them to reading the new day's leaf through
// its endpoint index in every plan cache mode, and never by the leaf's primary
// key. It also runs the removed client's read with plain day bounds, which
// reads the whole primary key in a plan made over the new day's first minute
// (TestUnexpiredContractReadsReadANewDaysUnanalyzedLeafByTheirEndpoints), to
// show that the count sees such a read.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Writes the destination's close report of each closed contract created in
// [start, end), as the destination reports it when the contract closes.
func insertNewDayLeafCloses(ctx context.Context, conn server.PgConn, start time.Time, end time.Time) {
	server.RaisePgResult(conn.Exec(ctx, `
		INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count)
		SELECT contract_id, close_time, 'destination', transfer_byte_count
		FROM transfer_contract
		WHERE $1 <= create_time AND create_time < $2 AND close_time IS NOT NULL
	`, start, end))
}

// The entries this transaction has read from the leaf's primary key so far.
func newDayLeafPrimaryKeyRead(t testing.TB, ctx context.Context, tx server.PgTx, leaf string) (read int64) {
	t.Helper()
	server.Raise(tx.QueryRow(ctx, `
		SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)::bigint
		FROM pg_index
		WHERE indrelid = to_regclass($1) AND indisprimary
	`, "public."+leaf).Scan(&read))
	return
}

// Each provider stats read of a time window reads a new day's leaf only through
// the endpoints it names, from the day's first contracts to the leaf's first
// ANALYZE: in the plan PostgreSQL chooses for a connection that ran it before
// midnight (auto), in the generic plan it caches then, and in a plan made
// afresh over the day's first minute. None reads the leaf's primary key.
//
// The test database is cut over from the current day, and the next day's
// contract leaves stand as the maintenance tasks leave them before midnight,
// empty and never analyzed, with their autovacuum off. The new day's first
// minute then lands a contract a millisecond, two in three of them closed with
// their destination's report. The removed client's read with plain day bounds
// is the witness that the count sees a read of the primary key.
func TestProviderStatsReadsReadANewDaysUnanalyzedLeafByTheirEndpoints(t *testing.T) {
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
		newDayLeaf := server.ContractPartitionName("transfer_contract", tomorrow)

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// Main's planner costs (by-us-fmt-5-edge-2 postgresql.conf)
		server.RaisePgResult(conn.Exec(ctx, `SET random_page_cost = 1.1`))
		server.RaisePgResult(conn.Exec(ctx, `SET effective_cache_size = '768GB'`))
		for _, table := range []string{"transfer_contract", "contract_close"} {
			server.RaisePgResult(conn.Exec(ctx, fmt.Sprintf(
				`ALTER TABLE public.%s SET (autovacuum_enabled = off)`,
				server.ContractPartitionName(table, tomorrow),
			)))
		}

		// the closing day, analyzed: one contract in 20 open, the rest closed
		// with their destination's report
		insertNewDayLeafContracts(ctx, conn, today, 4*time.Second, newDayLeafClosingDayContracts, 20)
		insertNewDayLeafCloses(ctx, conn, today, tomorrow)
		for _, table := range []string{"transfer_contract", "contract_close"} {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE public.`+server.ContractPartitionName(table, today)))
		}

		var reltuples float64
		server.Raise(conn.QueryRow(ctx, `SELECT reltuples::float8 FROM pg_class WHERE oid = to_regclass($1)`, "public."+newDayLeaf).Scan(&reltuples))
		if 0 <= reltuples {
			t.Fatalf("%s reads reltuples %.0f, not as the next day's leaf stands before midnight", newDayLeaf, reltuples)
		}

		// a provider of the contracts' endpoints (insertNewDayLeafContracts),
		// whose contracts of the new day all close, and ten of them for a
		// network's reads, in uuid order
		endpoint := func(family string, n int) string {
			return fmt.Sprintf("%s-0000-4000-8000-%012x", family, n)
		}
		providerId := server.RequireParseId(endpoint("d1000000", 7))
		// a removed client with open contracts in the new day's leaf: a
		// BitmapAnd stops at an empty endpoint bitmap, before the primary key
		removedClientId := server.RequireParseId(endpoint("d1000000", 9))
		providerIds := []server.Id{}
		for n := 7; n < 900; n += 89 {
			providerIds = append(providerIds, server.RequireParseId(endpoint("d1000000", n)))
		}
		providerIdStrs := providerStatsIdStrings(providerIds)
		payerNetworkId := server.RequireParseId(endpoint("a1000000", 7))
		windowStart := tomorrow.Add(-24 * time.Hour)
		createdFrom := providerStatsCreatedFromContractId(windowStart)

		type statsRead struct {
			name    string
			sql     string
			args    []any
			witness bool
		}
		reads := []statsRead{
			{name: "provider transfer bytes per close day", sql: providerStatsClientTransferBytesSql, args: []any{providerId, windowStart}},
			{name: "provider contracts per day", sql: providerStatsClientContractsSql, args: []any{providerId, windowStart}},
			{name: "provider transfer bytes per client and close day", sql: providerStatsClientDetailsSql, args: []any{providerId, windowStart}},
			{name: "providers' transfer bytes (eligible)", sql: providerStatsTransferBytesSQL, args: []any{providerIdStrs, windowStart}},
			{name: "providers' contracts", sql: providerStatsContractsSQL, args: []any{providerIdStrs, windowStart, createdFrom}},
			{name: "network transfer bytes per close day", sql: providerStatsOverviewTransferBytesSQL, args: []any{providerIdStrs, windowStart}},
			{name: "network contracts per day", sql: providerStatsOverviewContractsSQL, args: []any{providerIdStrs, windowStart, createdFrom}},
			{name: "payer open transfer bytes", sql: openTransferByteCountSql, args: []any{payerNetworkId}},
			{
				name:    "removed client open contracts with plain day bounds",
				sql:     unexpiredContractDaysAt(tomorrow.Add(-10 * time.Minute)).render(plainContractDaysStatement(t, removedClientOpenContractsSql)),
				args:    []any{removedClientId, clientRemovedOpenContractLimit},
				witness: true,
			},
		}

		// each statement prepared once for each plan cache mode, and run as a
		// connection runs it before midnight: five custom plans, then
		// PostgreSQL's choice (auto), or the mode's
		modes := []string{"auto", "force_generic_plan", "force_custom_plan"}
		names := map[string][]string{}
		for _, mode := range modes {
			for i, read := range reads {
				name := fmt.Sprintf("new_day_stats_%s_%d", mode, i)
				_, err := conn.Conn().Prepare(ctx, name, read.sql)
				server.Raise(err)
				names[mode] = append(names[mode], name)
			}
		}
		run := func(mode string, times int) (primaryKeyRead []int64, leafRead []int64, rowCounts []int) {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(context.WithoutCancel(ctx))
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode))
			for i, read := range reads {
				var readPrimaryKey, readLeaf int64
				rowCount := 0
				for range times {
					beforePrimaryKey := newDayLeafPrimaryKeyRead(t, ctx, tx, newDayLeaf)
					beforeLeaf := newDayLeafRowsRead(t, ctx, tx, newDayLeaf)
					rowCount = 0
					result, err := tx.Query(ctx, names[mode][i], read.args...)
					server.WithPgResult(result, err, func() {
						for result.Next() {
							rowCount += 1
						}
					})
					readPrimaryKey = newDayLeafPrimaryKeyRead(t, ctx, tx, newDayLeaf) - beforePrimaryKey
					readLeaf = newDayLeafRowsRead(t, ctx, tx, newDayLeaf) - beforeLeaf
				}
				primaryKeyRead = append(primaryKeyRead, readPrimaryKey)
				leafRead = append(leafRead, readLeaf)
				rowCounts = append(rowCounts, rowCount)
			}
			return
		}
		for _, mode := range modes {
			run(mode, 6)
		}

		// the new day's first minute: a contract a millisecond, two in three
		// closed with their destination's report
		insertNewDayLeafContracts(ctx, conn, tomorrow, time.Millisecond, newDayLeafNewContracts, 3)
		insertNewDayLeafCloses(ctx, conn, tomorrow, server.ContractPartitionGranularity.NextRangeStart(tomorrow))
		server.Raise(conn.QueryRow(ctx, `SELECT reltuples::float8 FROM pg_class WHERE oid = to_regclass($1)`, "public."+newDayLeaf).Scan(&reltuples))
		if 0 <= reltuples {
			t.Fatalf("%s was analyzed mid-test (reltuples %.0f)", newDayLeaf, reltuples)
		}
		var newDayContracts int64
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM public.`+newDayLeaf).Scan(&newDayContracts))

		witnessed := map[string]int64{}
		for _, mode := range modes {
			primaryKeyRead, leafRead, rowCounts := run(mode, 1)
			for i, read := range reads {
				t.Logf("%s (%s): %d primary key entries and %d rows and entries in all of the new day's leaf read, %d rows returned; generic plan scans %v",
					read.name, mode, primaryKeyRead[i], leafRead[i], rowCounts[i],
					newDayLeafGenericScans(t, ctx, conn, read.sql, newDayLeaf))
				if read.witness {
					witnessed[mode] = primaryKeyRead[i]
					continue
				}
				if rowCounts[i] == 0 {
					t.Errorf("%s (%s) returned no rows; the provider has contracts in both days", read.name, mode)
				}
				if newDayLeafExaminedLimit < primaryKeyRead[i] {
					t.Errorf(
						"%s (%s) read %d primary key entries of %s, whose new day holds %d contracts; its generic plan scans the leaf by %v",
						read.name, mode, primaryKeyRead[i], newDayLeaf, newDayContracts,
						newDayLeafGenericScans(t, ctx, conn, read.sql, newDayLeaf),
					)
				}
			}
		}
		// the count sees a read of the primary key: with plain day bounds, a
		// plan made over the new day's first minute reads every one of its
		// contracts there
		if witnessed["force_custom_plan"] < newDayContracts {
			t.Fatalf("with plain day bounds the removed client's read read %v primary key entries of %s, whose new day holds %d contracts; the count no longer sees the read", witnessed, newDayLeaf, newDayContracts)
		}
	})
}
