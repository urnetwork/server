// The flush's oldest pending age read does not walk the shard's older applied
// rows on every page.
package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// A statement exactly as the flush sent it.
type transferDebitAgeWalkStatement struct {
	sql  string
	args []any
}

// Records the flush's reads of a shard's oldest pending row: the read from a
// bound takes the state as its second argument, and the read from the start
// of the index, before the bound, named it.
type transferDebitAgeWalkCapture struct {
	stateLock sync.Mutex
	reads     []transferDebitAgeWalkStatement
}

func (self *transferDebitAgeWalkCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM transfer_debit_journal WHERE shard=$1 AND applied=false") ||
		(strings.Contains(data.SQL, "FROM transfer_debit_journal WHERE shard=$1 AND applied=$2") && 2 <= len(data.Args) && data.Args[1] == any(false)) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.reads = append(self.reads, transferDebitAgeWalkStatement{sql: data.SQL, args: append([]any(nil), data.Args...)})
	}
	return ctx
}

func (self *transferDebitAgeWalkCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// A plan node of EXPLAIN (ANALYZE, FORMAT JSON).
type transferDebitAgeWalkPlanNode struct {
	NodeType string                         `json:"Node Type"`
	Relation string                         `json:"Relation Name"`
	Rows     float64                        `json:"Actual Rows"`
	Loops    float64                        `json:"Actual Loops"`
	Removed  float64                        `json:"Rows Removed by Filter"`
	Plans    []transferDebitAgeWalkPlanNode `json:"Plans"`
}

// On Main (2026-11-26) the age reads cost 23k to 38k buffer hits a call: each
// read of a shard's oldest pending row walked the (shard, create_time) index
// of every journal leaf from the shard's oldest entry, stepping over the
// applied rows and dead entries before the oldest pending row, on every flush
// page. Here, on the daily partitions, one shard holds 2,000 applied rows an
// hour old and one pending row. Two flush pages read the ages; the second
// page's pending read, replayed under EXPLAIN ANALYZE, must examine at most a
// few journal rows, and both ages stay those of the shard's oldest rows. The
// rows belong to a grant that no longer exists, so each page's flush fails on
// it and leaves them. Before the change every read walked all 2,000 applied
// rows.
func TestTransferDebitOldestAgeReadSkipsOlderAppliedRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		server.Testing_PartitionTransferDebitJournal(ctx, server.TestingTransferDebitJournalCutoverDay(server.NowUtc()))
		balanceId := server.NewId()
		shard := transferDebitShard(balanceId)
		appliedContractIds := make([]server.Id, 2000)
		for index := range appliedContractIds {
			appliedContractIds[index] = server.NewId()
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal (contract_id,balance_id,debit_byte_count,shard,applied,create_time)
				SELECT applied.contract_id,$2,10,$3,true,(clock_timestamp() AT TIME ZONE 'UTC') - interval '1 hour' - applied.n * interval '1 millisecond'
				FROM unnest($1::uuid[]) WITH ORDINALITY AS applied(contract_id,n)`, appliedContractIds, balanceId, shard))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal (contract_id,balance_id,debit_byte_count,shard) VALUES ($1,$2,10,$3)`,
				server.NewId(), balanceId, shard))
		})

		capture := &transferDebitAgeWalkCapture{}
		label := strconv.Itoa(shard)
		ages := [][2]float64{}
		func() {
			scope, err := server.NewTestPgQueryScope(ctx, capture)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := scope.Close(); err != nil {
					t.Error(err)
				}
			}()
			for range 2 {
				if _, err := FlushTransferDebits(ctx, shard, nil, 64); err != nil {
					t.Fatal("the flush page failed", err)
				}
				ages = append(ages, [2]float64{
					testutil.ToFloat64(transferDebitOldestAge.WithLabelValues(label, "pending")),
					testutil.ToFloat64(transferDebitOldestAge.WithLabelValues(label, "redis_release")),
				})
			}
		}()
		// the pending row is seconds old, the oldest applied row over an hour
		for page, age := range ages {
			if age[0] < 0 || 600 < age[0] || age[1] < 3600 || 7200 < age[1] {
				t.Fatalf("page %d read pending age %.3f s and applied age %.3f s, want the fresh pending row and the hour-old applied rows", page, age[0], age[1])
			}
		}
		// the remaining rows are the fixture's
		var applied, pending int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE applied), count(*) FILTER (WHERE NOT applied) FROM transfer_debit_journal WHERE balance_id=$1`, balanceId).Scan(&applied, &pending))
		})
		if applied != 2000 || pending != 1 {
			t.Fatalf("the flush changed the fixture: %d applied and %d pending rows", applied, pending)
		}

		if len(capture.reads) != 2 {
			t.Fatalf("captured %d pending age reads, want one a page", len(capture.reads))
		}
		read := capture.reads[1]
		var raw []byte
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+read.sql, read.args...).Scan(&raw))
		})
		var plans []struct{ Plan transferDebitAgeWalkPlanNode }
		server.Raise(json.Unmarshal(raw, &plans))
		var examined float64
		scans := []string{}
		var visit func(node transferDebitAgeWalkPlanNode)
		visit = func(node transferDebitAgeWalkPlanNode) {
			if strings.HasPrefix(node.Relation, "transfer_debit_journal") {
				if rows := node.Loops * (node.Rows + node.Removed); 0 < rows {
					examined += rows
					scans = append(scans, fmt.Sprintf("%s %s %.0f", node.NodeType, node.Relation, rows))
				}
			}
			for _, child := range node.Plans {
				visit(child)
			}
		}
		for _, plan := range plans {
			visit(plan.Plan)
		}
		if 10 < examined {
			t.Fatalf("the second page's pending age read examined %.0f journal rows (%v), want the pending row and at most a few more", examined, scans)
		}
	})
}
