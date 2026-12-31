package model

// transfer_contract's escrow revision trigger with its escrow read bounded by
// the ids of the contracts it reads escrow for (server
// db_net_escrow_revision_bounds.go), on partitioned contract tables:
//   - an outcome claim and a contract insert lock no transfer_escrow partition
//     outside the contract's day; the Redis body it replaces locks every one
//     (the root cause, incident 2026-12-01);
//   - over open, closed, settled, zero and Redis-reserved escrow, on two days,
//     every operation advances exactly the revisions the Redis body advances;
// and an opt-in benchmark of the forms the bound could take.

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The trigger function under a body and a configuration.
func escrowRevisionFunctionSql(body string, config string) string {
	set := ""
	if config != "" {
		name, value, _ := strings.Cut(config, "=")
		set = "SET " + name + " = " + value + "\n"
	}
	return `CREATE OR REPLACE FUNCTION transfer_contract_escrow_revision()
RETURNS trigger LANGUAGE plpgsql
` + set + `AS $contract$` + body + `$contract$`
}

// The bounded body with each escrow read run by EXECUTE with its bounds as
// literals, instead of the function's custom plans: a form the benchmark
// compares.
func escrowRevisionDynamicBody(t testing.TB) string {
	t.Helper()
	body := server.NetEscrowContractsBoundedRevisionFunctionBodySql
	for _, replacement := range [][3]string{
		{"contract_id >= lower_contract_id AND contract_id <= upper_contract_id", "contract_id >= %L::uuid AND contract_id <= %L::uuid", "3"},
		{"PERFORM advance_net_escrow_revision(ARRAY(", "EXECUTE format($q$SELECT advance_net_escrow_revision(ARRAY(", "3"},
		{"\n\t\t));", "\n\t\t))$q$, lower_contract_id, upper_contract_id);", "3"},
	} {
		count, _ := strconv.Atoi(replacement[2])
		if found := strings.Count(body, replacement[0]); found != count {
			t.Fatalf("the bounded body has %d of %q, not %d", found, replacement[0], count)
		}
		body = strings.ReplaceAll(body, replacement[0], replacement[1])
	}
	return body
}

// A contract minted at the time, open unless closed, with no escrow.
func insertEscrowRevisionContract(t testing.TB, ctx context.Context, tx server.PgTx, contractId server.Id, closed bool) {
	t.Helper()
	now := server.NowUtc()
	var outcome *string
	var closeTime *time.Time
	if closed {
		canceled := "canceled"
		outcome = &canceled
		closeTime = &now
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO transfer_contract (
			contract_id, source_network_id, source_id, destination_network_id, destination_id,
			transfer_byte_count, payer_network_id, create_time, expiration_time, outcome, close_time
		)
		VALUES ($1, $2, $3, $4, $5, 4096, $6, $7, $8, $9, $10)
	`, contractId, server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId(), now, now.Add(time.Hour), outcome, closeTime))
}

// The transfer_escrow partitions the transaction holds locks on, itself or by
// an index, outside the days.
func escrowPartitionsLockedOutside(t testing.TB, ctx context.Context, tx server.PgTx, ranges map[string]contractPartitionRange, days contractDays) (locked []string) {
	t.Helper()
	for _, relation := range contractIdDayHeldRelations(t, ctx, tx) {
		if partition, ok := ranges[relation[1]]; ok && partition.table == "transfer_escrow" && !partition.overlaps(days) && !slices.Contains(locked, relation[1]) {
			locked = append(locked, relation[1])
		}
	}
	return
}

// With 11 partitions a table, a contract insert and an outcome claim lock no
// transfer_escrow partition outside the contract's day under the bounded body
// the migrations install. Under the Redis body it replaces they lock every
// other day's: the root cause, shown with the same statements.
func TestEscrowRevisionTriggerLocksOnlyTheContractsDay(t *testing.T) {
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
		var installed string
		var config []string
		server.Raise(conn.QueryRow(ctx, `SELECT prosrc, COALESCE(proconfig, '{}') FROM pg_proc WHERE oid = 'transfer_contract_escrow_revision()'::regprocedure`).Scan(&installed, &config))
		if installed != server.NetEscrowContractsBoundedRevisionFunctionBodySql || !slices.Equal(config, []string{server.NetEscrowContractsBoundedRevisionFunctionConfig}) {
			t.Fatalf("the migrations did not install the bounded body (config %v)", config)
		}
		operations := map[string]func(tx server.PgTx){
			"outcome claim": func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = now() WHERE contract_id = $1 AND outcome IS NULL`, fixture.contractId))
			},
			"contract insert": func(tx server.PgTx) {
				contractId := contractIdMintedAt(server.NowUtc())
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count) VALUES ($1, $2, 1024)`, contractId, server.NewId()))
				insertEscrowRevisionContract(t, ctx, tx, contractId, false)
			},
		}
		names := []string{"contract insert", "outcome claim"}
		run := func(name string) (locked []string) {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(context.WithoutCancel(ctx))
			operations[name](tx)
			return escrowPartitionsLockedOutside(t, ctx, tx, ranges, days)
		}
		for _, name := range names {
			if locked := run(name); len(locked) != 0 {
				t.Fatalf("%s under the bounded body locks %v outside the contract's day", name, locked)
			}
		}
		server.RaisePgResult(conn.Exec(ctx, escrowRevisionFunctionSql(server.NetEscrowContractsRedisRevisionFunctionBodySql, "")))
		defer conn.Exec(context.WithoutCancel(ctx), escrowRevisionFunctionSql(server.NetEscrowContractsBoundedRevisionFunctionBodySql, server.NetEscrowContractsBoundedRevisionFunctionConfig))
		for _, name := range names {
			locked := run(name)
			if len(locked) < 10 {
				t.Fatalf("%s under the Redis body locks %v outside the contract's day; the test no longer sees the root cause", name, locked)
			}
			t.Logf("%s: the bounded body locks no escrow partition outside its day; the Redis body locks %d", name, len(locked))
		}
	})
}

// The revisions an operation advanced: balance id to revision.
func escrowRevisionsAfter(t testing.TB, ctx context.Context, tx server.PgTx, balanceIds []server.Id) map[server.Id]int64 {
	t.Helper()
	revisions := map[server.Id]int64{}
	result, err := tx.Query(ctx, `SELECT balance_id, revision FROM transfer_balance_net_escrow_revision WHERE balance_id = ANY($1)`, balanceIds)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			var revision int64
			server.Raise(result.Scan(&balanceId, &revision))
			revisions[balanceId] = revision
		}
	})
	return revisions
}

// Over a fixture of contracts on two days, with open and closed contracts and
// unsettled, settled, zero and Redis-reserved escrow, each operation the
// trigger sees advances exactly the revisions under the bounded body that it
// advances under the Redis body: inserts, deletes, closes and reopens, single
// and several contracts a statement, and an update that changes no outcome.
func TestEscrowRevisionTriggerBoundsAdvanceTheSameRevisions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		today := server.ContractPartitionDayStart(server.NowUtc())
		server.Testing_PartitionContractsFrom(ctx, today.AddDate(0, 0, -6))
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		// the contracts: open and closed, today's and two days ago's
		type escrowKind struct {
			name          string
			settled       bool
			byteCount     int64
			redisReserved bool
		}
		kinds := []escrowKind{
			{"unsettled", false, 1024, false},
			{"settled", true, 1024, false},
			{"zero", false, 0, false},
			{"redis", false, 1024, true},
		}
		type contractFixture struct {
			contractId server.Id
			closed     bool
			balanceIds []server.Id
		}
		var contracts []contractFixture
		var balanceIds []server.Id
		for _, mintedAt := range []time.Time{server.NowUtc().Add(-time.Minute), today.AddDate(0, 0, -2).Add(13 * time.Hour)} {
			for _, closed := range []bool{false, true} {
				fixture := contractFixture{contractId: contractIdMintedAt(mintedAt), closed: closed}
				for range kinds {
					fixture.balanceIds = append(fixture.balanceIds, server.NewId())
				}
				balanceIds = append(balanceIds, fixture.balanceIds...)
				contracts = append(contracts, fixture)
				mintedAt = mintedAt.Add(time.Millisecond)
			}
		}
		insertEscrows := func(tx server.PgTx, fixture contractFixture) {
			for i, kind := range kinds {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count, settled, redis_reserved) VALUES ($1, $2, $3, $4, $5)`,
					fixture.contractId, fixture.balanceIds[i], kind.byteCount, kind.settled, kind.redisReserved))
			}
		}
		ids := func(selected []contractFixture) []server.Id {
			out := []server.Id{}
			for _, fixture := range selected {
				out = append(out, fixture.contractId)
			}
			return out
		}
		open := []contractFixture{contracts[0], contracts[2]}
		closed := []contractFixture{contracts[1], contracts[3]}
		// each operation starts from the fixture inserted in its own
		// transaction, then writes in one statement
		operations := []struct {
			name  string
			setup func(tx server.PgTx)
			write func(tx server.PgTx)
		}{
			{"insert two days' contracts", func(tx server.PgTx) {
				for _, fixture := range contracts {
					insertEscrows(tx, fixture)
				}
			}, func(tx server.PgTx) {
				for _, fixture := range contracts {
					insertEscrowRevisionContract(t, ctx, tx, fixture.contractId, fixture.closed)
				}
			}},
			{"close two days' open contracts", nil, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = now() WHERE contract_id = ANY($1)`, ids(open)))
			}},
			{"close one contract", nil, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = now() WHERE contract_id = $1`, open[0].contractId))
			}},
			// the usage guard refuses a reopen, so no release reopens a
			// contract; the trigger's branch still handles one, and the guard
			// steps aside in this transaction alone to show both bodies agree
			{"reopen two days' closed contracts", nil, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_guard`))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = NULL, close_time = NULL WHERE contract_id = ANY($1)`, ids(closed)))
			}},
			{"update no outcome", nil, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET transfer_byte_count = transfer_byte_count + 1 WHERE contract_id = ANY($1)`, ids(contracts)))
			}},
			{"delete every contract", nil, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_contract WHERE contract_id = ANY($1)`, ids(contracts)))
			}},
		}
		advanced := func(body string, config string, operation int) map[server.Id]int64 {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(context.WithoutCancel(ctx))
			server.RaisePgResult(tx.Exec(ctx, escrowRevisionFunctionSql(body, config)))
			if operations[operation].setup != nil {
				operations[operation].setup(tx)
			} else {
				for _, fixture := range contracts {
					insertEscrows(tx, fixture)
					insertEscrowRevisionContract(t, ctx, tx, fixture.contractId, fixture.closed)
				}
			}
			before := escrowRevisionsAfter(t, ctx, tx, balanceIds)
			operations[operation].write(tx)
			after := escrowRevisionsAfter(t, ctx, tx, balanceIds)
			delta := map[server.Id]int64{}
			for _, balanceId := range balanceIds {
				if d := after[balanceId] - before[balanceId]; d != 0 {
					delta[balanceId] = d
				}
			}
			return delta
		}
		for i, operation := range operations {
			redis := advanced(server.NetEscrowContractsRedisRevisionFunctionBodySql, "", i)
			bounded := advanced(server.NetEscrowContractsBoundedRevisionFunctionBodySql, server.NetEscrowContractsBoundedRevisionFunctionConfig, i)
			if fmt.Sprint(sortedRevisionDeltas(redis)) != fmt.Sprint(sortedRevisionDeltas(bounded)) {
				t.Fatalf("%s: the bounded body advances %v, the Redis body %v", operation.name, sortedRevisionDeltas(bounded), sortedRevisionDeltas(redis))
			}
			t.Logf("%s: both bodies advance %d revisions", operation.name, len(bounded))
		}
	})
}

// Revision deltas in balance id order, for comparison.
func sortedRevisionDeltas(deltas map[server.Id]int64) []string {
	out := []string{}
	for balanceId, delta := range deltas {
		out = append(out, fmt.Sprintf("%s:%d", balanceId, delta))
	}
	sort.Strings(out)
	return out
}

// Opt-in (URNETWORK_ESCROW_TRIGGER_BENCH=1): the backend CPU of an outcome
// claim and its rollback, and the escrow partitions it locks outside its day,
// under the Redis body and the bounded body's forms (custom plans by the
// function's configuration, the default plan cache mode, EXECUTE with literal
// bounds), at 11 and 18 partitions a table, interleaved ABCD rounds.
func TestEscrowRevisionTriggerBoundsBenchmark(t *testing.T) {
	if os.Getenv("URNETWORK_ESCROW_TRIGGER_BENCH") == "" {
		t.Skip("set URNETWORK_ESCROW_TRIGGER_BENCH=1 to run the escrow revision trigger benchmark")
	}
	rounds, transactions := 4, 300
	if value, err := strconv.Atoi(os.Getenv("URNETWORK_ESCROW_TRIGGER_BENCH_ROUNDS")); err == nil && 0 < value {
		rounds = value
	}
	if value, err := strconv.Atoi(os.Getenv("URNETWORK_ESCROW_TRIGGER_BENCH_TRANSACTIONS")); err == nil && 0 < value {
		transactions = value
	}
	for _, pastDays := range []int{6, 13} {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			if server.IsContractPartitioned(ctx) {
				t.Skip("cuts the test database over itself")
			}
			server.Testing_PartitionContractsFrom(ctx, server.ContractPartitionDayStart(server.NowUtc()).AddDate(0, 0, -pastDays))
			ranges := contractPartitionRanges(t, ctx)
			partitions := 0
			for _, partition := range ranges {
				if partition.table == "transfer_escrow" {
					partitions += 1
				}
			}
			fixture := insertContractIdDayFixture(t, ctx)
			days := contractDaysOfIds(fixture.contractId)
			conn := acquireContractLifecycleTestConnection(t, ctx)
			defer conn.Release()
			var pid int32
			server.Raise(conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			if _, ok := contractIdDayBackendCpu(pid); !ok {
				t.Skip("the backend's schedstat cannot be read from the local test database container")
			}
			forms := []struct {
				name   string
				body   string
				config string
			}{
				{"redis body (before)", server.NetEscrowContractsRedisRevisionFunctionBodySql, ""},
				{"bounded, custom plans by config", server.NetEscrowContractsBoundedRevisionFunctionBodySql, server.NetEscrowContractsBoundedRevisionFunctionConfig},
				{"bounded, default plan cache mode", server.NetEscrowContractsBoundedRevisionFunctionBodySql, ""},
				{"bounded, EXECUTE with literals", escrowRevisionDynamicBody(t), ""},
			}
			claim := func(lock bool) (locked int) {
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(context.WithoutCancel(ctx))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = now() WHERE contract_id = $1 AND outcome IS NULL`, fixture.contractId))
				if lock {
					locked = len(escrowPartitionsLockedOutside(t, ctx, tx, ranges, days))
				}
				return
			}
			cpu := map[int][]float64{}
			locked := map[int]int{}
			for round := 0; round < rounds; round += 1 {
				for i, form := range forms {
					server.RaisePgResult(conn.Exec(ctx, escrowRevisionFunctionSql(form.body, form.config)))
					for w := 0; w < 10; w += 1 {
						claim(false)
					}
					locked[i] = claim(true)
					before, _ := contractIdDayBackendCpu(pid)
					for n := 0; n < transactions; n += 1 {
						claim(false)
					}
					after, _ := contractIdDayBackendCpu(pid)
					cpu[i] = append(cpu[i], float64(after-before)/float64(transactions)/1000)
				}
			}
			for i, form := range forms {
				values := slices.Clone(cpu[i])
				sort.Float64s(values)
				t.Logf("BENCH %d escrow partitions | %s | backend CPU %.0f µs per claim and rollback (rounds %v) | escrow partitions locked outside the day %d",
					partitions, form.name, values[len(values)/2], roundedMicros(cpu[i]), locked[i])
			}
			server.RaisePgResult(conn.Exec(ctx, escrowRevisionFunctionSql(server.NetEscrowContractsBoundedRevisionFunctionBodySql, server.NetEscrowContractsBoundedRevisionFunctionConfig)))
		})
	}
}
