package server

// A read-only context inside an ordinary process. A read-only operator process
// (RequirePgReadOnly) makes every session read only; a task that must read
// production data without writing, inside the task worker whose other work
// writes, marks only its own context. The settlement v2 scheduled shadow close
// (controller st_ledger_v2_shadow_schedule.go) runs so: its build writes
// nothing by design, and under the mark every transaction it opens begins READ
// ONLY, so PostgreSQL refuses a write the design missed, and the caches that a
// read-only process leaves alone are left alone.

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type pgReadOnlyIntentKey struct{}

// WithPgReadOnlyIntent marks ctx read only: every `Tx` on it, or on a context
// derived from it, begins READ ONLY, a `Db` callback is never escalated to
// read-write, and PgReadOnlyIntent reports it. Other contexts of the process
// are unchanged.
func WithPgReadOnlyIntent(ctx context.Context) context.Context {
	return context.WithValue(ctx, pgReadOnlyIntentKey{}, true)
}

// PgReadOnlyIntent reports whether work on ctx is read only: the whole process
// is (RequirePgReadOnly), or ctx is marked (WithPgReadOnlyIntent).
func PgReadOnlyIntent(ctx context.Context) bool {
	if pgReadOnly.Load() {
		return true
	}
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(pgReadOnlyIntentKey{}).(bool)
	return marked
}

// The access mode a transaction on ctx begins with: READ ONLY on a read-only
// context, whatever the caller asked, else the caller's.
func pgTxAccessModeFor(ctx context.Context, requested pgx.TxAccessMode) pgx.TxAccessMode {
	if PgReadOnlyIntent(ctx) {
		return pgx.ReadOnly
	}
	return requested
}
