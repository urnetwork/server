package model

// The statements that read or write one contract by its id
// (contract_id_day_bound.go), on partitioned contract tables:
//   - each plans, and locks, only the partitions of its contract's day, in the
//     generic plan PostgreSQL caches for a prepared statement as in a custom
//     plan;
//   - the same statement without its day bounds, as it ran before, locks the
//     other days' partitions in a generic plan: the root cause of the
//     2026-12-01 incident (CONTRACT-DAY-BOUNDS-REVIEW.md).
// And an opt-in benchmark of a contract lifecycle transaction's database CPU
// and relation locks at 2, 11 and 18 partitions a table.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The ids a contract statement's arguments name.
type contractIdDayFixture struct {
	contractId    server.Id
	sourceId      server.Id
	destinationId server.Id
	reportId      server.Id
	balanceId     server.Id
}

// One statement by a contract's id as its caller runs it: its template and its
// arguments.
type contractIdDayStatement struct {
	name     string
	template string
	args     func(fixture contractIdDayFixture) []any
}

// Every statement bound to its contract's day, with the arguments its caller
// passes.
func contractIdDayStatements() []contractIdDayStatement {
	contract := func(fixture contractIdDayFixture) []any { return []any{fixture.contractId} }
	return append([]contractIdDayStatement{
		{"close report order lock", lockContractForCloseReportOrderSql, contract},
		{"close report order prior report", contractCloseReportOrderPriorSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, ContractPartySource, f.reportId}
		}},
		{"close report increment", applyLockedContractCloseReportSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, ContractPartySource, ByteCount(1024), server.NowUtc(), true, false, f.reportId, ContractPartySource, ContractPartyDestination,
				contractCheckpointAfterSenderFinal, contractSenderFinalAfterCheckpoint, contractSenderZeroFinalUnreported, true}
		}},
		{"close report pending", contractCloseReportPendingSql, contract},
		{"close report admission lock", admitContractCloseReportLockSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, f.sourceId, f.reportId}
		}},
		{"close report admission legacy increment", admitContractCloseReportLegacySql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, f.reportId, f.sourceId, ContractPartySource, ContractPartyDestination}
		}},
		{"settle completion lock", settleContractCompletionLockSql, contract},
		{"settle has escrow", settleContractHasEscrowSql, contract},
		{"settle outcome lock", settleContractOutcomeLockSql, contract},
		{"settle escrow contract lock", settleEscrowContractLockSql, contract},
		{"settle escrow mode", settleEscrowModeSql, contract},
		{"settle escrow balance ids", settleEscrowBalanceIdsSql, contract},
		{"settle escrow legacy balance lock", settleEscrowLegacyBalanceLockSql, contract},
		{"claim outcome", claimContractOutcomeSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, ContractOutcomeSettled, contractIdDayFixtureUsage}
		}},
		{"claim retired outcome", claimRetiredContractOutcomeSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, ContractOutcomeSettled, contractIdDayFixtureUsage, server.NowUtc()}
		}},
		{"admission published", redisAdmissionPublishedSql, contract},
		{"companion unexpired", companionContractUnexpiredSql, contract},
		{"companion unexpired at", companionContractUnexpiredAtSql, contract},
		{"settlement reservation rows", settlementReservationRowsSQL, contract},
		{"settlement metadata contract lock", settlementMetadataContractLockSql, contract},
		{"settlement rows lock", contractSettlementRowsLockSql, contract},
		{"settlement closes", contractSettlementClosesSql, contract},
		{"reservation recovery state", redisReservationRecoveryStateSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, f.balanceId, ByteCount(512)}
		}},
		{"contract extender insert", contractExtenderInsertSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, f.sourceId, f.destinationId, ContractPartySource, ContractPartyDestination}
		}},
		{"contract extender insert of given endpoints", contractExtenderGivenInsertSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, []server.Id{server.NewId()}, []ContractParty{ContractPartySource}, []server.Id{f.sourceId}, ContractPartySource}
		}},
	}, contractIdDayLastStatements()...)
}

// The statements of the expiry, the settlement's escrows and participants and
// the debit flush, the last on these paths to take their day.
func contractIdDayLastStatements() []contractIdDayStatement {
	contract := func(fixture contractIdDayFixture) []any { return []any{fixture.contractId} }
	return []contractIdDayStatement{
		{"contract deadline", contractExpirationTimeSql, contract},
		{"force close deadline and grants", forceCloseRowDeadlineOwnerSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, deadlineEscrowRowLimit + 1}
		}},
		{"force close owner batch", forceCloseDeadlineOwnerSql, func(f contractIdDayFixture) []any {
			return []any{[]server.Id{f.contractId}}
		}},
		{"expiry header", contractExpiryHeaderSql, contract},
		{"expiry header lock", contractExpiryHeaderLockSql, contract},
		{"expiry reports", contractExpiryClosesSql, contract},
		{"expiry proof", contractExpiryRetainProofSql, func(f contractIdDayFixture) []any {
			return []any{f.contractId, contractIdDayFixtureUsage}
		}},
		{"participants' contract", contractParticipantOwnerSql, contract},
		{"participants of the stream", contractParticipantStreamSql, contract},
		{"participants by extender", contractParticipantExtenderSql, contract},
		{"settlement escrows", settlementEscrowReadSql, contract},
		{"settlement escrows in draw order", settlementEscrowDrawOrderReadSql, contract},
		{"relayed contract", relayedContractSql, contract},
		{"relayed contract bytes", relayedContractBoundSql, contract},
		{"relayed contract reports", relayedContractReportsSql, contract},
		{"relayed contract published", relayedContractPublishedSql, contract},
		{"debit flush escrows", transferDebitSettleEscrowsSql, func(f contractIdDayFixture) []any {
			return []any{f.balanceId, []server.Id{f.contractId}, []ByteCount{77}}
		}},
	}
}

// A settled outcome's provider usage: the usage guard refuses a settlement
// without one (db_contract_usage_guard.go).
var contractIdDayFixtureUsage = map[string]any{"source_byte_count": 0, "destination_byte_count": 0}

// The columns the statements bound.
var contractIdDayBoundColumns = []string{
	"contract_id",
	"transfer_contract.contract_id",
	"transfer_escrow.contract_id",
	"c.contract_id",
	"e.contract_id",
	"j.contract_id",
	"escrow.contract_id",
}

// The statement as it ran before its days: each bound is true.
func unboundedContractIdDayStatement(t testing.TB, template string) string {
	t.Helper()
	statement := template
	for _, column := range contractIdDayBoundColumns {
		statement = strings.ReplaceAll(statement, contractIdDaysBoundSql(column), "true")
	}
	if statement == template {
		t.Fatalf("the statement has no bound: %s", statement)
	}
	for _, placeholder := range []string{contractDaysLowerSql, contractDaysUpperSql, contractDaysLowerArraySql, contractDaysUpperArraySql} {
		if strings.Contains(statement, placeholder) {
			t.Fatalf("the statement keeps a placeholder: %s", statement)
		}
	}
	return statement
}

// A contract minted now, in the current day's partitions, with an escrow, and
// the fixture's other ids.
func insertContractIdDayFixture(t testing.TB, ctx context.Context) contractIdDayFixture {
	t.Helper()
	now := server.NowUtc()
	fixture := contractIdDayFixture{
		contractId:    contractIdMintedAt(now),
		sourceId:      server.NewId(),
		destinationId: server.NewId(),
		reportId:      server.NewId(),
		balanceId:     server.NewId(),
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO transfer_contract (
				contract_id, source_network_id, source_id, destination_network_id, destination_id,
				transfer_byte_count, payer_network_id, create_time, expiration_time
			)
			VALUES ($1, $2, $3, $4, $5, 4096, $6, $7, $8)
		`, fixture.contractId, server.NewId(), fixture.sourceId, server.NewId(), fixture.destinationId, server.NewId(), now, now.Add(time.Hour)))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count) VALUES ($1, $2, 4096)`,
			fixture.contractId, fixture.balanceId))
	})
	return fixture
}

// The relations the backend holds locks on: each with the table it belongs
// to, itself or an index's.
func contractIdDayHeldRelations(t testing.TB, ctx context.Context, tx server.PgTx) (relations [][2]string) {
	t.Helper()
	held, err := tx.Query(ctx, `
		SELECT relation.relname, owner.relname
		FROM pg_locks
		JOIN pg_class relation ON relation.oid = pg_locks.relation
		LEFT JOIN pg_index ON pg_index.indexrelid = relation.oid
		JOIN pg_class owner ON owner.oid = COALESCE(pg_index.indrelid, relation.oid)
		WHERE pg_locks.pid = pg_backend_pid() AND pg_locks.locktype = 'relation'
	`)
	server.WithPgResult(held, err, func() {
		for held.Next() {
			var relation, owner string
			server.Raise(held.Scan(&relation, &owner))
			relations = append(relations, [2]string{relation, owner})
		}
	})
	return
}

// The contract tables a statement names.
var contractIdDayStatementTablePattern = regexp.MustCompile(`\b(transfer_contract|transfer_escrow|contract_close|contract_close_report|contract_extender|transfer_escrow_sweep|transfer_debit_journal)\b`)

// Runs the statement in its own transaction under the plan cache mode, then
// reads the relations it locked outside the days, a contract partition or an
// index of one, and every relation lock it holds; and rolls back. outside are
// those of the contract tables the statement names; triggered are those of
// the other contract tables, which a trigger of a table it writes locked
// (CONTRACT-DAY-BOUNDS-REVIEW.md: transfer_contract's escrow revision trigger).
func contractIdDayStatementLocks(
	t testing.TB,
	ctx context.Context,
	conn server.PgConn,
	ranges map[string]contractPartitionRange,
	days contractDays,
	mode string,
	sql string,
	args []any,
) (outside []string, locks int) {
	outside, _, locks = contractIdDayStatementLocksByTable(t, ctx, conn, ranges, days, mode, sql, args)
	return
}

func contractIdDayStatementLocksByTable(
	t testing.TB,
	ctx context.Context,
	conn server.PgConn,
	ranges map[string]contractPartitionRange,
	days contractDays,
	mode string,
	sql string,
	args []any,
) (outside []string, triggered []string, locks int) {
	t.Helper()
	tx, err := conn.Begin(ctx)
	server.Raise(err)
	defer tx.Rollback(context.WithoutCancel(ctx))
	server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode))
	result, err := tx.Query(ctx, sql, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
		}
	})
	named := map[string]bool{}
	for _, table := range contractIdDayStatementTablePattern.FindAllString(sql, -1) {
		named[table] = true
	}
	for _, relation := range contractIdDayHeldRelations(t, ctx, tx) {
		locks += 1
		if partition, ok := ranges[relation[1]]; ok && !partition.overlaps(days) {
			if named[partition.table] {
				outside = append(outside, relation[0])
			} else {
				triggered = append(triggered, relation[0])
			}
		}
	}
	return
}

// The contract partitions a statement plans outside the days, in a plan of the
// mode.
func contractIdDayStatementPlannedOutside(
	t testing.TB,
	ctx context.Context,
	conn server.PgConn,
	ranges map[string]contractPartitionRange,
	days contractDays,
	mode string,
	sql string,
	args []any,
) (outside []string) {
	t.Helper()
	tx, err := conn.Begin(ctx)
	server.Raise(err)
	defer tx.Rollback(context.WithoutCancel(ctx))
	server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode))
	var raw []byte
	server.Raise(tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sql, args...).Scan(&raw))
	relations, _ := contractPlanRelations(t, raw)
	for _, relation := range relations {
		if partition, ok := ranges[relation]; ok && !partition.overlaps(days) && !slices.Contains(outside, relation) {
			outside = append(outside, relation)
		}
	}
	return
}

// Days after the cutover, with the partitions of six days before the current
// one and three after it, each statement by a contract's id plans and locks
// only its contract's day's partitions, in the generic plan PostgreSQL caches
// and in a custom plan. The same statement without its bounds, as it ran
// before, locks other days' partitions in the generic plan: the root cause,
// shown against each statement's own text.
func TestContractIdStatementsPlanAndLockOnlyTheirDay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		server.Testing_PartitionContractsFrom(ctx, server.ContractPartitionDayStart(server.NowUtc()).AddDate(0, 0, -6))
		ranges := contractPartitionRanges(t, ctx)
		fixture := insertContractIdDayFixture(t, ctx)
		days := contractDaysOfIds(fixture.contractId)
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		for _, statement := range contractIdDayStatements() {
			args := statement.args(fixture)
			rendered := renderContractIdDays(statement.template, fixture.contractId)
			for _, mode := range []string{"force_generic_plan", "force_custom_plan"} {
				if planned := contractIdDayStatementPlannedOutside(t, ctx, conn, ranges, days, mode, rendered, args); len(planned) != 0 {
					t.Fatalf("%s (%s) plans %v outside its contract's day", statement.name, mode, planned)
				}
				if locked, _ := contractIdDayStatementLocks(t, ctx, conn, ranges, days, mode, rendered, args); len(locked) != 0 {
					t.Fatalf("%s (%s) locks %v outside its contract's day", statement.name, mode, locked)
				}
			}
			_, triggered, locks := contractIdDayStatementLocksByTable(t, ctx, conn, ranges, days, "force_generic_plan", rendered, args)
			if len(triggered) != 0 {
				t.Logf("%s: a trigger of a table it writes locks %d relations of other contract tables outside its day", statement.name, len(triggered))
			}
			unboundedLocked, unboundedLocks := contractIdDayStatementLocks(t, ctx, conn, ranges, days, "force_generic_plan", unboundedContractIdDayStatement(t, statement.template), args)
			if len(unboundedLocked) == 0 {
				t.Fatalf("%s without its bounds locks nothing outside its contract's day in a generic plan; the test no longer sees the root cause", statement.name)
			}
			t.Logf("%s: %d relation locks in a generic plan, %d without its bounds (%d outside its day)", statement.name, locks, unboundedLocks, len(unboundedLocked))
		}
	})
}

// The relation locks a statement by a contract's id holds stay the same as
// partitions are added: the contract's day's alone, at 5, 11 and 18 partitions
// a table, while without its bounds a statement holds every partition.
func TestContractIdStatementLocksDoNotGrowWithPartitions(t *testing.T) {
	for _, pastDays := range []int{0, 6, 13} {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			if server.IsContractPartitioned(ctx) {
				t.Skip("cuts the test database over itself")
			}
			server.Testing_PartitionContractsFrom(ctx, server.ContractPartitionDayStart(server.NowUtc()).AddDate(0, 0, -pastDays))
			ranges := contractPartitionRanges(t, ctx)
			fixture := insertContractIdDayFixture(t, ctx)
			days := contractDaysOfIds(fixture.contractId)
			conn := acquireContractLifecycleTestConnection(t, ctx)
			defer conn.Release()
			statement := contractIdDayStatements()[0]
			partitions := 0
			for _, partition := range ranges {
				if partition.table == "transfer_contract" {
					partitions += 1
				}
			}
			// the distinct transfer_contract partitions the statement locks,
			// itself or by an index
			lockedPartitions := func(sql string) (locked []string, locks int) {
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(context.WithoutCancel(ctx))
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`))
				result, err := tx.Query(ctx, sql, statement.args(fixture)...)
				server.WithPgResult(result, err, func() {
					for result.Next() {
					}
				})
				for _, relation := range contractIdDayHeldRelations(t, ctx, tx) {
					locks += 1
					if partition, ok := ranges[relation[1]]; ok && partition.table == "transfer_contract" && !slices.Contains(locked, relation[1]) {
						locked = append(locked, relation[1])
					}
				}
				return
			}
			locked, locks := lockedPartitions(renderContractIdDays(statement.template, fixture.contractId))
			unboundedLocked, unboundedLocks := lockedPartitions(unboundedContractIdDayStatement(t, statement.template))
			if len(locked) != 1 || !ranges[locked[0]].overlaps(days) {
				t.Fatalf("%d partitions a table: %s locks the partitions %v", partitions, statement.name, locked)
			}
			if len(unboundedLocked) != partitions {
				t.Fatalf("%d partitions a table: without its bounds %s locks %d of them; the test no longer sees the root cause", partitions, statement.name, len(unboundedLocked))
			}
			t.Logf("%d partitions a table: %s locks 1 of them (%d relation locks), and all %d without its bounds (%d relation locks)", partitions, statement.name, locks, len(unboundedLocked), unboundedLocks)
		})
	}
}

// The backend's CPU time, from the local test database container's
// /proc/<pid>/schedstat, in nanoseconds. ok is false where the container
// cannot be read.
func contractIdDayBackendCpu(pid int32) (ns int64, ok bool) {
	container := os.Getenv("URNETWORK_CONTRACT_DAY_BENCH_CONTAINER")
	if container == "" {
		container = "urnetwork-local-pg"
	}
	out, err := exec.Command("docker", "exec", container, "cat", fmt.Sprintf("/proc/%d/schedstat", pid)).Output()
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, false
	}
	ns, err = strconv.ParseInt(fields[0], 10, 64)
	return ns, err == nil
}

// A contract lifecycle transaction of statements by the contract's id: the
// admission check, the close report's lock and reads, the settlement's locks
// and reads, the outcome claim and the escrow's reservation read; rolled back.
// With countLocks, returns the relation locks it held at its end, all and the
// contract partitions' with their indexes; a timed transaction leaves the
// pg_locks read out, since its cost grows with the locks held.
func runContractIdDayLifecycle(
	t testing.TB,
	ctx context.Context,
	conn server.PgConn,
	ranges map[string]contractPartitionRange,
	mode string,
	bounded bool,
	fixture contractIdDayFixture,
	countLocks bool,
) (locks int, partitionLocks int) {
	tx, err := conn.Begin(ctx)
	server.Raise(err)
	defer tx.Rollback(context.WithoutCancel(ctx))
	if mode != "" {
		server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode))
	}
	names := map[string]bool{
		"admission published":             true,
		"close report admission lock":     true,
		"close report order prior report": true,
		"settle completion lock":          true,
		"settle has escrow":               true,
		"settle escrow mode":              true,
		"settle escrow balance ids":       true,
		"settlement rows lock":            true,
		"settlement closes":               true,
		"settlement reservation rows":     true,
		"claim outcome":                   true,
	}
	for _, statement := range contractIdDayStatements() {
		if !names[statement.name] {
			continue
		}
		sql := renderContractIdDays(statement.template, fixture.contractId)
		if !bounded {
			sql = unboundedContractIdDayStatement(t, statement.template)
		}
		result, err := tx.Query(ctx, sql, statement.args(fixture)...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
			}
		})
	}
	if !countLocks {
		return
	}
	for _, relation := range contractIdDayHeldRelations(t, ctx, tx) {
		locks += 1
		if _, ok := ranges[relation[1]]; ok {
			partitionLocks += 1
		}
	}
	return
}

// Opt-in (URNETWORK_CONTRACT_DAY_BENCH=1): the database CPU and the relation
// locks of a contract lifecycle transaction, with and without the contract day
// bounds, at 2, 11 and 18 partitions a table, under PostgreSQL's default plan
// cache mode, with generic plans forced and with custom plans forced. Each
// layout runs the two variants
// interleaved, ABAB, for several rounds, so load on the machine falls on both
// alike; the CPU is the backend's own, from schedstat, not wall time.
func TestContractIdDayLifecycleBenchmark(t *testing.T) {
	if os.Getenv("URNETWORK_CONTRACT_DAY_BENCH") == "" {
		t.Skip("set URNETWORK_CONTRACT_DAY_BENCH=1 to run the contract day benchmark")
	}
	rounds := 4
	if value, err := strconv.Atoi(os.Getenv("URNETWORK_CONTRACT_DAY_BENCH_ROUNDS")); err == nil && 0 < value {
		rounds = value
	}
	transactions := 200
	if value, err := strconv.Atoi(os.Getenv("URNETWORK_CONTRACT_DAY_BENCH_TRANSACTIONS")); err == nil && 0 < value {
		transactions = value
	}
	type layout struct {
		name     string
		pastDays int
		// drop the days ahead, for the two partitions of a table at a cutover
		dropAhead bool
	}
	for _, layout := range []layout{{"2 partitions", 0, true}, {"11 partitions", 6, false}, {"18 partitions", 13, false}} {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			if server.IsContractPartitioned(ctx) {
				t.Skip("cuts the test database over itself")
			}
			today := server.ContractPartitionDayStart(server.NowUtc())
			server.Testing_PartitionContractsFrom(ctx, today.AddDate(0, 0, -layout.pastDays))
			if layout.dropAhead {
				server.Db(ctx, func(conn server.PgConn) {
					for _, table := range server.ContractPartitionTables {
						for i := 1; i <= server.ContractPartitionAheadDays; i += 1 {
							leaf := server.ContractPartitionName(table, today.AddDate(0, 0, i))
							server.RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s DETACH PARTITION %s`, table, leaf)))
							server.RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`DROP TABLE %s`, leaf)))
						}
					}
				})
			}
			ranges := contractPartitionRanges(t, ctx)
			partitions := 0
			for _, partition := range ranges {
				if partition.table == "transfer_contract" {
					partitions += 1
				}
			}
			fixture := insertContractIdDayFixture(t, ctx)
			conn := acquireContractLifecycleTestConnection(t, ctx)
			defer conn.Release()
			var pid int32
			server.Raise(conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			if _, ok := contractIdDayBackendCpu(pid); !ok {
				t.Skip("the backend's schedstat cannot be read from the local test database container")
			}
			// the default plan cache mode, generic plans forced (the worst case
			// before), and custom plans forced (the alternative to the bounds,
			// which plans every execution)
			for _, mode := range []string{"", "force_generic_plan", "force_custom_plan"} {
				modeName := mode
				if modeName == "" {
					modeName = "auto"
				}
				cpu := map[bool][]float64{}
				wall := map[bool][]float64{}
				locks := map[bool]int{}
				partitionLocks := map[bool]int{}
				// warm both variants' prepared statements past the plan cache's
				// five custom plans
				for i := 0; i < 10; i += 1 {
					runContractIdDayLifecycle(t, ctx, conn, ranges, mode, false, fixture, false)
					runContractIdDayLifecycle(t, ctx, conn, ranges, mode, true, fixture, false)
				}
				for _, bounded := range []bool{false, true} {
					locks[bounded], partitionLocks[bounded] = runContractIdDayLifecycle(t, ctx, conn, ranges, mode, bounded, fixture, true)
				}
				for round := 0; round < rounds; round += 1 {
					for _, bounded := range []bool{false, true, false, true} {
						before, _ := contractIdDayBackendCpu(pid)
						start := time.Now()
						for i := 0; i < transactions; i += 1 {
							runContractIdDayLifecycle(t, ctx, conn, ranges, mode, bounded, fixture, false)
						}
						elapsed := time.Since(start)
						after, _ := contractIdDayBackendCpu(pid)
						cpu[bounded] = append(cpu[bounded], float64(after-before)/float64(transactions)/1000)
						wall[bounded] = append(wall[bounded], float64(elapsed.Microseconds())/float64(transactions))
					}
				}
				median := func(values []float64) float64 {
					sorted := slices.Clone(values)
					sort.Float64s(sorted)
					return sorted[len(sorted)/2]
				}
				for _, bounded := range []bool{false, true} {
					variant := "unbounded (before)"
					if bounded {
						variant = "day bounded (after)"
					}
					t.Logf("BENCH %s | plan %s | %s | backend CPU %.0f µs/tx (rounds %v) | wall %.0f µs/tx | relation locks %d, contract partitions+indexes %d",
						layout.name+fmt.Sprintf(" (%d transfer_contract)", partitions), modeName, variant, median(cpu[bounded]), roundedMicros(cpu[bounded]), median(wall[bounded]), locks[bounded], partitionLocks[bounded])
				}
			}
		})
	}
}

// Values rounded to whole microseconds, for the benchmark's log.
func roundedMicros(values []float64) []int {
	rounded := make([]int, len(values))
	for i, value := range values {
		rounded[i] = int(value + 0.5)
	}
	return rounded
}
