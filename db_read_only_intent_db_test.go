package server

// A read-only context inside an ordinary process (db_read_only_intent.go)
// against PostgreSQL: its transactions begin READ ONLY, so a write in one is
// refused, while the process's other contexts write as before. The settlement
// v2 scheduled shadow close runs on such a context inside the task worker.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Runs a write on ctx and returns PostgreSQL's refusal, or nil.
func pgReadOnlyIntentWrite(ctx context.Context, sql string, options ...any) (refused *pgconn.PgError) {
	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok || !errors.As(err, &refused) {
				panic(r)
			}
		}
	}()
	Tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, sql))
	}, append(options, OptNoRetry())...)
	return nil
}

func pgReadOnlyIntentCount(t testing.TB, ctx context.Context) int {
	t.Helper()
	var count int
	Tx(ctx, func(tx PgTx) {
		Raise(tx.QueryRow(ctx, `SELECT count(*) FROM test_read_only_intent`).Scan(&count))
	})
	return count
}

// The root cause this pins: before the mark existed, a shadow close in the
// task worker could rely only on its own design to write nothing, since the
// process must stay read-write for the task worker's other work. Now a write
// on the marked context is refused by PostgreSQL (25006, read-only
// transaction), whatever access mode the caller asked for, on the context and
// on any derived from it; reads work; and the unmarked context still writes.
func TestPgReadOnlyIntentRefusesWritesInItsTransactions(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS test_read_only_intent (id int PRIMARY KEY)`))
		})
		if refused := pgReadOnlyIntentWrite(ctx, `INSERT INTO test_read_only_intent (id) VALUES (1)`); refused != nil {
			t.Fatalf("an ordinary context's write was refused: %v", refused)
		}
		if PgReadOnlyIntent(ctx) {
			t.Fatal("an ordinary context reports read only")
		}

		readOnly := WithPgReadOnlyIntent(ctx)
		if !PgReadOnlyIntent(readOnly) {
			t.Fatal("the marked context does not report read only")
		}
		derived, cancel := context.WithCancel(readOnly)
		defer cancel()
		for name, writeCtx := range map[string]context.Context{"marked": readOnly, "derived": derived} {
			for _, options := range [][]any{nil, {pgx.ReadWrite}, {pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}}} {
				refused := pgReadOnlyIntentWrite(writeCtx, `INSERT INTO test_read_only_intent (id) VALUES (2)`, options...)
				if refused == nil || refused.Code != "25006" {
					t.Fatalf("%s context with options %v: write refused by %v, want SQLSTATE 25006", name, options, refused)
				}
			}
		}
		if count := pgReadOnlyIntentCount(t, readOnly); count != 1 {
			t.Fatalf("the marked context reads %d rows, want the 1 written", count)
		}
		if refused := pgReadOnlyIntentWrite(ctx, `INSERT INTO test_read_only_intent (id) VALUES (3)`); refused != nil {
			t.Fatalf("after the marked context, an ordinary write was refused: %v", refused)
		}
		if count := pgReadOnlyIntentCount(t, ctx); count != 2 {
			t.Fatalf("%d rows, want 2", count)
		}
	})
}
