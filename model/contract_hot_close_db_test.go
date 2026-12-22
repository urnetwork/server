package model

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The side tables of a HOT contract close (docs/HOT-CONTRACT-CLOSE.md, phase
// 1). Each test runs in its own throwaway database, partitioned as Main is,
// plays the operator's step (the triggers and the state row), and forgets the
// process switch's state at its end, so no other test reads a state its own
// database does not have.

// The transfer_contract indexes that read a column a close sets: the ones the
// side tables replace (also listed by the design evidence of
// TestContractCloseIsHotOnceNoIndexReadsACloseColumn).
var contractHotCloseReplacedIndexes = []string{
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

// A database partitioned from yesterday, with the operator's triggers and
// state row. The state is not complete: close_set_from is ahead, and the open
// set has no complete time.
func contractHotCloseTestDatabase(t testing.TB, ctx context.Context) {
	t.Helper()
	if !server.IsContractPartitioned(ctx) {
		server.Testing_PartitionContractsFrom(ctx, server.NowUtc().Add(-24*time.Hour))
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, server.ContractHotCloseOperatorSql))
	})
	contractHotCloseReads.forget()
	t.Cleanup(contractHotCloseReads.forget)
}

// Marks both side tables complete for every read, as the fill and the
// operator do once their conditions hold.
func contractHotCloseTestComplete(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `
			UPDATE contract_hot_close_state SET
				close_set_from = now() AT TIME ZONE 'UTC' - interval '400 days',
				close_set_complete_time = now() AT TIME ZONE 'UTC' - interval '1 second',
				open_set_complete_time = now() AT TIME ZONE 'UTC' - interval '1 second'
			WHERE singleton
		`))
	})
	contractHotCloseReads.forget()
}

// Drops the seven replaced indexes that the open and the unstamped set
// replace, which can go before the close set is complete.
func contractHotCloseTestDropOpenSideIndexes(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		dropped := 0
		for _, index := range contractHotCloseReplacedIndexes {
			switch index {
			case "transfer_contract_closed_usage", "transfer_contract_destination_id_close_time", "transfer_contract_audit_closed_null_day":
			default:
				server.RaisePgResult(conn.Exec(ctx, `DROP INDEX `+index))
				dropped += 1
			}
		}
		if dropped != 7 {
			t.Fatalf("dropped %d open side indexes, want 7", dropped)
		}
		server.RaisePgResult(conn.Exec(ctx, `DROP INDEX IF EXISTS transfer_contract_open_source_id`))
	})
}

func contractHotCloseTestDropReplacedIndexes(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		for _, index := range contractHotCloseReplacedIndexes {
			server.RaisePgResult(conn.Exec(ctx, `DROP INDEX `+index))
		}
		server.RaisePgResult(conn.Exec(ctx, `DROP INDEX IF EXISTS transfer_contract_open_source_id`))
	})
}

// Every row of a read as text, in the read's order.
func contractHotCloseTestRows(t testing.TB, ctx context.Context, sql string, args ...any) []string {
	t.Helper()
	rows := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				values, err := result.Values()
				server.Raise(err)
				parts := []string{}
				for _, value := range values {
					switch v := value.(type) {
					case time.Time:
						parts = append(parts, v.UTC().Format(time.RFC3339Nano))
					case [16]byte:
						parts = append(parts, server.Id(v).String())
					default:
						parts = append(parts, fmt.Sprintf("%v", v))
					}
				}
				rows = append(rows, strings.Join(parts, "|"))
			}
		})
	})
	return rows
}

// The fixture's ids.
type contractHotCloseFixture struct {
	now                   time.Time
	payerA, payerB        server.Id
	sourceA, sourceB      server.Id
	destinationA          server.Id
	destinationB          server.Id
	openDue               server.Id
	openFresh             server.Id
	openLegacyDue         server.Id
	openNoPayer           server.Id
	disputed              server.Id
	disputeReopened       server.Id
	settled               server.Id
	resolvedAfterDispute  server.Id
	claimed               server.Id
	deleted               server.Id
	canceledWithoutClose  server.Id
	unlinkedDestination   server.Id
	allContractIds        []server.Id
	destinationClientList []string
}

func contractHotCloseTestInsert(ctx context.Context, conn server.PgConn, contractId server.Id, source server.Id, destination server.Id, payer *server.Id, createTime time.Time, expirationTime *time.Time, byteCount int64) {
	server.RaisePgResult(conn.Exec(ctx, `
		INSERT INTO transfer_contract (
			contract_id, source_network_id, source_id, destination_network_id, destination_id,
			payer_network_id, transfer_byte_count, create_time, expiration_time
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`, contractId, server.NewId(), source, server.NewId(), destination, payer, byteCount, createTime.UTC(), expirationTime))
}

func contractHotCloseTestReport(ctx context.Context, conn server.PgConn, contractId server.Id, party string, byteCount int64, closeTime time.Time) {
	server.RaisePgResult(conn.Exec(ctx, `
		INSERT INTO contract_close (contract_id, party, used_transfer_byte_count, close_time, checkpoint)
		VALUES ($1, $2, $3, $4, false)
	`, contractId, party, byteCount, closeTime.UTC()))
}

// Contracts in every state the side tables distinguish, each moved there by
// the statement shape a writer uses: creation, a dispute, the outcome claim,
// a dispute resolved with an outcome, a dispute settled back to open, the
// reaper's delete, an outcome without a close time, and an origin unlink of a
// final contract.
func contractHotCloseTestFixture(t testing.TB, ctx context.Context) *contractHotCloseFixture {
	t.Helper()
	now := server.NowUtc().Truncate(time.Millisecond)
	f := &contractHotCloseFixture{
		now:          now,
		payerA:       server.NewId(),
		payerB:       server.NewId(),
		sourceA:      server.NewId(),
		sourceB:      server.NewId(),
		destinationA: server.NewId(),
		destinationB: server.NewId(),
	}
	at := func(offset time.Duration) time.Time { return now.Add(offset) }
	ptr := func(value time.Time) *time.Time { return &value }
	mint := func(offset time.Duration) server.Id {
		id := contractIdMintedAt(at(offset))
		f.allContractIds = append(f.allContractIds, id)
		return id
	}
	f.openDue = mint(-90 * time.Minute)
	f.openFresh = mint(-10 * time.Minute)
	f.openLegacyDue = mint(-70 * time.Minute)
	f.openNoPayer = mint(-80 * time.Minute)
	f.disputed = mint(-40 * time.Minute)
	f.disputeReopened = mint(-50 * time.Minute)
	f.settled = mint(-60 * time.Minute)
	f.resolvedAfterDispute = mint(-55 * time.Minute)
	f.claimed = mint(-30 * time.Minute)
	f.deleted = mint(-65 * time.Minute)
	f.canceledWithoutClose = mint(-75 * time.Minute)
	f.unlinkedDestination = mint(-45 * time.Minute)

	server.Db(ctx, func(conn server.PgConn) {
		contractHotCloseTestInsert(ctx, conn, f.openDue, f.sourceA, f.destinationA, &f.payerA, at(-90*time.Minute), ptr(at(-30*time.Minute)), 100)
		contractHotCloseTestInsert(ctx, conn, f.openFresh, f.sourceA, f.destinationA, &f.payerA, at(-10*time.Minute), ptr(at(50*time.Minute)), 200)
		contractHotCloseTestInsert(ctx, conn, f.openLegacyDue, f.sourceB, f.destinationB, &f.payerB, at(-70*time.Minute), nil, 300)
		contractHotCloseTestInsert(ctx, conn, f.openNoPayer, f.sourceB, f.destinationA, nil, at(-80*time.Minute), ptr(at(-20*time.Minute)), 400)
		contractHotCloseTestInsert(ctx, conn, f.disputed, f.sourceA, f.destinationB, &f.payerA, at(-40*time.Minute), ptr(at(20*time.Minute)), 500)
		contractHotCloseTestInsert(ctx, conn, f.disputeReopened, f.sourceB, f.destinationA, &f.payerB, at(-50*time.Minute), ptr(at(10*time.Minute)), 600)
		contractHotCloseTestInsert(ctx, conn, f.settled, f.sourceA, f.destinationA, &f.payerA, at(-60*time.Minute), ptr(at(0)), 700)
		contractHotCloseTestInsert(ctx, conn, f.resolvedAfterDispute, f.sourceB, f.destinationB, &f.payerB, at(-55*time.Minute), ptr(at(5*time.Minute)), 800)
		contractHotCloseTestInsert(ctx, conn, f.claimed, f.sourceA, f.destinationB, &f.payerA, at(-30*time.Minute), ptr(at(30*time.Minute)), 900)
		contractHotCloseTestInsert(ctx, conn, f.deleted, f.sourceB, f.destinationA, &f.payerB, at(-65*time.Minute), ptr(at(-5*time.Minute)), 1000)
		contractHotCloseTestInsert(ctx, conn, f.canceledWithoutClose, f.sourceA, f.destinationB, &f.payerA, at(-75*time.Minute), ptr(at(-15*time.Minute)), 1100)
		contractHotCloseTestInsert(ctx, conn, f.unlinkedDestination, f.sourceA, f.destinationA, &f.payerA, at(-45*time.Minute), ptr(at(15*time.Minute)), 1200)

		// a dispute stamps a close time and leaves the outcome NULL
		// (setContractDisputeInTx)
		for _, contractId := range []server.Id{f.disputed, f.disputeReopened, f.resolvedAfterDispute} {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET dispute = $2, close_time = $3 WHERE contract_id = $1 AND outcome IS NULL`,
				contractId, true, at(-20*time.Minute)))
		}
		// a dispute settled back to open, its close time kept
		// (settleLegacyContractWithoutEscrowInTx)
		server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET dispute=false,close_time=$2 WHERE contract_id=$1`,
			f.disputeReopened, at(-15*time.Minute)))
		// the outcome claims re-stamp the close time (claimContractOutcomeSql)
		for _, contractId := range []server.Id{f.settled, f.resolvedAfterDispute, f.claimed, f.deleted, f.unlinkedDestination} {
			outcome := ContractOutcomeSettled
			if contractId == f.resolvedAfterDispute {
				outcome = ContractOutcomeDisputeResolvedToSource
			}
			server.RaisePgResult(conn.Exec(ctx, `
				UPDATE transfer_contract
				SET outcome = $2, close_time = clock_timestamp() AT TIME ZONE 'UTC', provider_usage = $3, dispute = false
				WHERE contract_id = $1 AND outcome IS NULL
			`, contractId, outcome, contractIdDayFixtureUsage))
		}
		// an outcome with no close time, which only historical rows carry
		server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled' WHERE contract_id = $1`, f.canceledWithoutClose))
		// the reaper deletes a final contract
		server.RaisePgResult(conn.Exec(ctx, `DELETE FROM transfer_contract WHERE contract_id = $1`, f.deleted))
		// an origin unlink rewrites a final contract's endpoints
		server.RaisePgResult(conn.Exec(ctx, `
			UPDATE transfer_contract
			SET destination_network_id = '00000000-0000-0000-0000-000000000000'::uuid, destination_id = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE contract_id = $1
		`, f.unlinkedDestination))

		// the destination's reports, which the rollups and provider stats sum
		for index, contractId := range []server.Id{f.settled, f.resolvedAfterDispute, f.claimed, f.disputed, f.unlinkedDestination} {
			contractHotCloseTestReport(ctx, conn, contractId, ContractPartyDestination, int64(1000*(index+1)), at(-5*time.Minute))
		}
		contractHotCloseTestReport(ctx, conn, f.openDue, ContractPartySource, 10, at(-50*time.Minute))
	})
	f.destinationClientList = providerStatsIdStrings([]server.Id{f.destinationA, f.destinationB})
	return f
}

// The side tables equal their projections of transfer_contract.
func contractHotCloseTestMirrors(t testing.TB, ctx context.Context) {
	t.Helper()
	for _, mirror := range []struct {
		name   string
		source string
		side   string
	}{
		{
			name: "open set",
			source: `SELECT contract_id, source_id, destination_id, payer_network_id, create_time, expiration_time, dispute, transfer_byte_count, companion_contract_id, priority
				FROM transfer_contract WHERE outcome IS NULL ORDER BY contract_id`,
			side: `SELECT contract_id, source_id, destination_id, payer_network_id, create_time, expiration_time, dispute, transfer_byte_count, companion_contract_id, priority
				FROM contract_open_set ORDER BY contract_id`,
		},
		{
			name:   "close set",
			source: `SELECT close_time, contract_id, destination_id, outcome FROM transfer_contract WHERE close_time IS NOT NULL ORDER BY contract_id`,
			side:   `SELECT close_time, contract_id, destination_id, outcome FROM contract_close_set ORDER BY contract_id`,
		},
		{
			name:   "unstamped set",
			source: `SELECT contract_id, outcome FROM transfer_contract WHERE outcome IS NOT NULL AND close_time IS NULL ORDER BY contract_id`,
			side:   `SELECT contract_id, outcome FROM contract_close_unstamped ORDER BY contract_id`,
		},
	} {
		source := contractHotCloseTestRows(t, ctx, mirror.source)
		side := contractHotCloseTestRows(t, ctx, mirror.side)
		if !slices.Equal(source, side) {
			t.Fatalf("the %s differs from transfer_contract:\n source %v\n side   %v", mirror.name, source, side)
		}
	}
}

// Every write path a contract takes keeps the side tables equal to their
// projections of transfer_contract: creation, a dispute, a dispute settled
// back to open, the outcome claim, a resolution after a dispute, an outcome
// without a close time, the reaper's delete and an origin unlink. An update of
// no side column changes nothing, and a repeated capture writes nothing.
func TestContractHotCloseSideTablesMirrorEveryWritePath(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotCloseTestFixture(t, ctx)
		contractHotCloseTestMirrors(t, ctx)

		counts := func() []string {
			return contractHotCloseTestRows(t, ctx, `SELECT
				(SELECT count(*) FROM contract_open_set),
				(SELECT count(*) FROM contract_close_set),
				(SELECT count(*) FROM contract_close_unstamped)`)
		}
		// open: due, fresh, legacy due, no payer, disputed, reopened; closed
		// (with a close time): disputed, reopened, settled, resolved,
		// claimed, unlinked; unstamped: canceled
		if got := counts(); !slices.Equal(got, []string{"6|6|1"}) {
			t.Fatalf("side table counts %v; want 6 open, 6 closed, 1 unstamped", got)
		}

		// updates of columns the side tables do not hold
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET usage_unverified=true,provider_usage=$2 WHERE contract_id=$1 AND outcome IS NULL`,
				f.openDue, contractIdDayFixtureUsage))
			server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET reap_time = now() AT TIME ZONE 'UTC' WHERE contract_id = $1`, f.settled))
			server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET stream_id = $2 WHERE contract_id = $1`, f.openFresh, server.NewId()))
		})
		contractHotCloseTestMirrors(t, ctx)

		// the open contracts close, one with the retired claim's columns
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `
				UPDATE transfer_contract
				SET outcome = $2, close_time = clock_timestamp() AT TIME ZONE 'UTC', provider_usage = $3, dispute = false,
					usage_unverified = true, expiration_time = LEAST(COALESCE(expiration_time, $4), $4)
				WHERE contract_id = $1 AND outcome IS NULL
			`, f.openDue, ContractOutcomeSettled, contractIdDayFixtureUsage, f.now))
			server.RaisePgResult(conn.Exec(ctx, `
				UPDATE transfer_contract SET outcome = $2, close_time = $3, usage_unverified = true, provider_usage = $4
				WHERE contract_id = $1 AND outcome IS NULL AND dispute = false
			`, f.openLegacyDue, ContractOutcomeSettled, f.now, contractIdDayFixtureUsage))
		})
		contractHotCloseTestMirrors(t, ctx)
		if got := counts(); !slices.Equal(got, []string{"4|8|1"}) {
			t.Fatalf("side table counts after two closes %v; want 4 open, 8 closed, 1 unstamped", got)
		}
	})
}

// With the side tables' triggers attached and every replaced index dropped,
// a contract's close is one HOT update, and the side tables follow it: the
// triggers block nothing.
func TestContractCloseIsHotWithTheSideTablesInPlaceOfTheCloseColumnIndexes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		leaf := server.ContractPartitionName("transfer_contract", server.ContractPartitionDayStart(server.NowUtc()))

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		contractId := server.NewId()
		payer := server.NewId()
		contractHotCloseTestInsert(ctx, conn, contractId, server.NewId(), server.NewId(), &payer, server.NowUtc(), nil, 1048576)

		tx, err := conn.Begin(ctx)
		server.Raise(err)
		defer tx.Rollback(ctx)
		server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(claimContractOutcomeSql, contractId), contractId, ContractOutcomeSettled, contractIdDayFixtureUsage))
		var updated, hot int64
		server.Raise(tx.QueryRow(ctx, `
			SELECT pg_stat_get_xact_tuples_updated(to_regclass($1)), pg_stat_get_xact_tuples_hot_updated(to_regclass($1))
		`, "public."+leaf).Scan(&updated, &hot))
		if updated != 1 || hot != 1 {
			t.Fatalf("with the side tables the close made %d updates, %d of them HOT; want 1 HOT update", updated, hot)
		}
		var open, closed int64
		server.Raise(tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM contract_open_set WHERE contract_id = $1),
				(SELECT count(*) FROM contract_close_set WHERE contract_id = $1 AND outcome = $2)
		`, contractId, ContractOutcomeSettled).Scan(&open, &closed))
		if open != 0 || closed != 1 {
			t.Fatalf("after the close the open set holds %d rows and the close set %d of the contract; want 0 and 1", open, closed)
		}
	})
}

// A reader's previous and side statements, with their arguments.
type contractHotCloseTestReader struct {
	name   string
	legacy string
	side   string
	args   []any
	// the least rows the fixture gives the read, so an empty read never
	// passes as equal
	minRows int
	// the last column is the statement's own clock, which differs from read
	// to read
	clockLast bool
	// the statement asks for no order (a GROUP BY the caller reads into a
	// map, or a page of any due contracts, here all of them), so its rows
	// compare as a set
	unordered bool
}

// The reader's rows, without the statement's own clock.
func (self contractHotCloseTestReader) rows(t testing.TB, ctx context.Context, sql string) []string {
	rows := contractHotCloseTestRows(t, ctx, sql, self.args...)
	if self.clockLast {
		for i, row := range rows {
			rows[i] = row[:strings.LastIndex(row, "|")]
		}
	}
	if self.unordered {
		slices.Sort(rows)
	}
	return rows
}

func contractHotCloseTestReaders(f *contractHotCloseFixture) []contractHotCloseTestReader {
	zeroTime := time.Time{}
	allIds := server.Id{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	hourStart := f.now.Add(-2 * time.Hour).Truncate(time.Hour)
	hourEnd := f.now.Add(2 * time.Hour)
	readers := []contractHotCloseTestReader{
		{name: "force-close open page", legacy: forceCloseOpenContractPageSql, side: forceCloseOpenContractPageSideSql,
			args: []any{ContractPartySource, ContractPartyDestination, f.now.Add(-30 * time.Minute), 100, zeroTime, server.Id{}, f.now}, minRows: 5},
		{name: "force-close open page, a short page", legacy: forceCloseOpenContractPageSql, side: forceCloseOpenContractPageSideSql,
			args: []any{ContractPartySource, ContractPartyDestination, f.now.Add(-30 * time.Minute), 2, zeroTime, server.Id{}, f.now}, minRows: 2},
		{name: "force-close open page, after a cursor", legacy: forceCloseOpenContractPageSql, side: forceCloseOpenContractPageSideSql,
			args: []any{ContractPartySource, ContractPartyDestination, f.now.Add(-30 * time.Minute), 100, f.now.Add(-75 * time.Minute), server.Id{}, f.now.Add(-20 * time.Minute)}, minRows: 2},
		{name: "force-close disputed page", legacy: forceCloseDisputedContractPageSql, side: forceCloseDisputedContractPageSideSql,
			args: []any{f.now.Add(-30 * time.Minute), 100, zeroTime, server.Id{}, f.now}, minRows: 1},
		{name: "open contract statistics", legacy: openContractStatsSql, side: openContractStatsSideSql,
			args: []any{int64(1001)}, minRows: 1, clockLast: true},
		{name: "the payer's open bytes", legacy: openTransferByteCountSql, side: openTransferByteCountSideSql,
			args: []any{f.payerA}, minRows: 1},
		{name: "another payer's open bytes", legacy: openTransferByteCountSql, side: openTransferByteCountSideSql,
			args: []any{f.payerB}, minRows: 1},
		{name: "the payer's due contracts", legacy: payerDueContractsSql, side: payerDueContractsSideSql,
			args: []any{f.payerA, f.now, f.now.Add(-DefaultContractExpiration), 100}, minRows: 1, unordered: true},
		{name: "a legacy payer's due contracts", legacy: payerDueContractsSql, side: payerDueContractsSideSql,
			args: []any{f.payerB, f.now, f.now.Add(-DefaultContractExpiration), 100}, minRows: 1, unordered: true},
		{name: "degradation close count", legacy: contractDegradationCloseCountSql, side: contractDegradationCloseCountSideSql,
			args: []any{f.now.Add(-ContractDegradationWindow), f.now.Add(time.Minute)}, minRows: 1},
		{name: "provider list transfer bytes", legacy: providerStatsTransferBytesSQL, side: providerStatsTransferBytesSideSql,
			args: []any{f.destinationClientList, f.now.Add(-24 * time.Hour)}, minRows: 2, unordered: true},
		{name: "network overview transfer bytes", legacy: providerStatsOverviewTransferBytesSQL, side: providerStatsOverviewTransferBytesSideSql,
			args: []any{f.destinationClientList, f.now.Add(-24 * time.Hour)}, minRows: 1, unordered: true},
		{name: "unlinked destination's transfer bytes", legacy: providerStatsClientTransferBytesSql, side: providerStatsClientTransferBytesSideSql,
			args: []any{server.Id{}, f.now.Add(-24 * time.Hour)}, minRows: 1, unordered: true},
	}
	for index, destination := range []server.Id{f.destinationA, f.destinationB} {
		readers = append(readers,
			contractHotCloseTestReader{name: fmt.Sprintf("provider %d's transfer bytes", index), legacy: providerStatsClientTransferBytesSql, side: providerStatsClientTransferBytesSideSql,
				args: []any{destination, f.now.Add(-24 * time.Hour)}, minRows: 1, unordered: true},
			contractHotCloseTestReader{name: fmt.Sprintf("provider %d's served clients", index), legacy: providerStatsClientDetailsSql, side: providerStatsClientDetailsSideSql,
				args: []any{destination, f.now.Add(-24 * time.Hour)}, minRows: 1, unordered: true},
		)
	}
	for _, order := range []string{"ASC", "DESC"} {
		readers = append(readers,
			contractHotCloseTestReader{name: "deadline scan " + order, legacy: openContractDeadlinesSql(order), side: openContractDeadlinesSideSql(order),
				args: []any{server.Id{}, allIds, 100}, minRows: 6},
			contractHotCloseTestReader{name: "deadline scan, a short page " + order, legacy: openContractDeadlinesSql(order), side: openContractDeadlinesSideSql(order),
				args: []any{server.Id{}, allIds, 2}, minRows: 2},
		)
	}
	for _, resume := range []bool{false, true} {
		readers = append(readers, contractHotCloseTestReader{name: fmt.Sprintf("provider transfer rollup chunk, resume %t", resume),
			legacy: providerTransferRollupChunkSql(resume), side: providerTransferRollupChunkSideSql(resume),
			args: []any{hourStart, server.Id{}, hourEnd, ContractPartyDestination}, minRows: 6})
		for _, terminalOnly := range []bool{false, true} {
			readers = append(readers, contractHotCloseTestReader{name: fmt.Sprintf("close byte sum chunk, terminal only %t, resume %t", terminalOnly, resume),
				legacy: transferCloseByteChunkSql("audit_transfer_rollup", terminalOnly, resume), side: transferCloseByteChunkSideSql("audit_transfer_rollup", terminalOnly, resume),
				args: []any{hourStart, server.Id{}, hourEnd, ContractPartyDestination}, minRows: 1})
		}
	}
	return readers
}

// Each reader the side tables serve returns the same rows, in the same order,
// from its side statement as from its previous one, on the same fixture: with
// the replaced indexes in place, and again with them dropped, where the side
// statement still reads the same rows and the previous one reads them more
// slowly.
func TestContractHotCloseReadersMatchTheirPreviousStatements(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotCloseTestFixture(t, ctx)
		readers := contractHotCloseTestReaders(f)

		previous := map[string][]string{}
		for _, reader := range readers {
			if _, ok := previous[reader.name]; ok {
				t.Fatalf("two readers are named %s", reader.name)
			}
			legacy := reader.rows(t, ctx, reader.legacy)
			if len(legacy) < reader.minRows {
				t.Fatalf("%s: the previous statement read %d rows, want at least %d: %v", reader.name, len(legacy), reader.minRows, legacy)
			}
			side := reader.rows(t, ctx, reader.side)
			if !slices.Equal(legacy, side) {
				t.Fatalf("%s: the side statement differs\n previous %v\n side     %v", reader.name, legacy, side)
			}
			previous[reader.name] = legacy
		}

		contractHotCloseTestDropReplacedIndexes(t, ctx)
		for _, reader := range readers {
			side := reader.rows(t, ctx, reader.side)
			if !slices.Equal(previous[reader.name], side) {
				t.Fatalf("%s: without the replaced indexes the side statement differs\n previous %v\n side     %v", reader.name, previous[reader.name], side)
			}
			legacy := reader.rows(t, ctx, reader.legacy)
			if !slices.Equal(previous[reader.name], legacy) {
				t.Fatalf("%s: without the replaced indexes the previous statement differs\n before %v\n after  %v", reader.name, previous[reader.name], legacy)
			}
		}
	})
}

// The readers' functions read the same answers through the side tables once
// the state row is complete as through their previous statements before: the
// force-close pages' statements, the deadline scan, the open statistics on a
// replica's snapshot, the payer's open bytes and due contracts, the
// degradation count, the provider transfer rollup and the close byte sums.
func TestContractHotCloseReaderFunctionsAnswerAlikeOnEitherPath(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotCloseTestFixture(t, ctx)
		allIds := server.Id{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

		type answers struct {
			openPage, disputedPage string
			deadlines              []OpenContractDeadline
			stats                  OpenContractStatsSnapshot
			openBytesA, openBytesB ByteCount
			dueA, dueB             []ContractDeadline
			degradationCloses      int64
			byteSum                TransferCloseByteSum
			terminalByteSum        TransferCloseByteSum
		}
		read := func() answers {
			var a answers
			a.openPage, a.disputedPage = forceCloseContractPageStatements(ctx)
			var err error
			a.deadlines, err = ReadOpenContractDeadlines(ctx, server.Id{}, allIds, 100, false)
			server.Raise(err)
			a.stats, err = ReadOpenContractStats(ctx)
			server.Raise(err)
			a.stats.ObservedAt = time.Time{}
			a.openBytesA = GetOpenTransferByteCount(ctx, f.payerA)
			a.openBytesB = GetOpenTransferByteCount(ctx, f.payerB)
			a.dueA, err = ReadPayerDueContracts(ctx, f.payerA, f.now, 100)
			server.Raise(err)
			a.dueB, err = ReadPayerDueContracts(ctx, f.payerB, f.now, 100)
			server.Raise(err)
			_, a.degradationCloses, err = MeasureContractDegradation(ctx, f.now.Add(time.Minute))
			server.Raise(err)
			a.byteSum = TransferCloseByteSum{Start: f.now.Add(-2 * time.Hour), End: f.now.Add(2 * time.Hour)}
			a.byteSum.advance(ctx, "audit_transfer_rollup", 10)
			a.terminalByteSum = TransferCloseByteSum{Start: f.now.Add(-2 * time.Hour), End: f.now.Add(2 * time.Hour), TerminalOnly: true}
			a.terminalByteSum.advance(ctx, "audit_transfer_rollup", 10)
			return a
		}

		legacy := read()
		if legacy.openPage != forceCloseOpenContractPageSql || legacy.disputedPage != forceCloseDisputedContractPageSql {
			t.Fatal("before the state row is complete the force-close pages use the open set")
		}
		if len(legacy.deadlines) != 6 || legacy.openBytesA == 0 || legacy.openBytesB == 0 || len(legacy.dueA) == 0 || len(legacy.dueB) == 0 ||
			legacy.degradationCloses == 0 || legacy.byteSum.ContractCount == 0 || legacy.terminalByteSum.ContractCount == 0 {
			t.Fatalf("the fixture gives the previous statements too little to compare: %+v", legacy)
		}

		contractHotCloseTestComplete(t, ctx)
		side := read()
		if side.openPage != forceCloseOpenContractPageSideSql || side.disputedPage != forceCloseDisputedContractPageSideSql {
			t.Fatal("with the state row complete the force-close pages keep their previous statements")
		}
		side.openPage, side.disputedPage = legacy.openPage, legacy.disputedPage
		if !reflect.DeepEqual(legacy, side) {
			t.Fatalf("the readers answer differently through the side tables\n previous %+v\n side     %+v", legacy, side)
		}

		contractHotCloseTestDropReplacedIndexes(t, ctx)
		dropped := read()
		dropped.openPage, dropped.disputedPage = legacy.openPage, legacy.disputedPage
		if !reflect.DeepEqual(legacy, dropped) {
			t.Fatalf("without the replaced indexes the readers answer differently\n previous %+v\n side     %+v", legacy, dropped)
		}
	})
}

// The switch keeps every reader on its previous statement until the state
// row says otherwise: no state table row, a close set read that starts before
// close_set_from, and an open set without a complete time all read the
// previous statements; a read from close_set_from on, and every read once the
// close set is complete, read the close set.
func TestContractHotCloseSwitchWaitsForTheStateRow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseReads.forget()
		t.Cleanup(contractHotCloseReads.forget)
		now := server.NowUtc()
		if contractHotCloseReads.openSetReady(ctx) || contractHotCloseReads.closeSetCovers(ctx, now) {
			t.Fatal("without the state row a reader uses a side table")
		}

		contractHotCloseTestDatabase(t, ctx)
		var closeSetFrom time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT close_set_from FROM contract_hot_close_state`).Scan(&closeSetFrom))
		})
		if contractHotCloseReads.openSetReady(ctx) {
			t.Fatal("before the fill completes the open set the open readers use it")
		}
		if contractHotCloseReads.closeSetCovers(ctx, closeSetFrom.Add(-time.Second)) {
			t.Fatal("a read of closes before close_set_from uses the close set")
		}
		if !contractHotCloseReads.closeSetCovers(ctx, closeSetFrom) {
			t.Fatal("a read of closes from close_set_from on keeps its previous statement")
		}

		contractHotCloseTestComplete(t, ctx)
		if !contractHotCloseReads.openSetReady(ctx) || !contractHotCloseReads.closeSetCovers(ctx, now.Add(-300*24*time.Hour)) {
			t.Fatal("with the state row complete a reader keeps its previous statement")
		}

		// the rollback's first step: every reader returns to its previous
		// statement at the next state read
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, server.ContractHotCloseRollbackStateSql))
		})
		contractHotCloseReads.forget()
		if contractHotCloseReads.openSetReady(ctx) || contractHotCloseReads.closeSetCovers(ctx, now) {
			t.Fatal("after the rollback's state delete a reader uses a side table")
		}
	})
}
