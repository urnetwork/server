package server

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The access mode a transaction begins with: READ ONLY on a marked context
// whatever was asked, and the caller's own otherwise.
func TestPgReadOnlyIntentAccessMode(t *testing.T) {
	ctx := context.Background()
	marked := WithPgReadOnlyIntent(ctx)
	for _, requested := range []pgx.TxAccessMode{pgx.ReadWrite, pgx.ReadOnly, ""} {
		if got := pgTxAccessModeFor(marked, requested); got != pgx.ReadOnly {
			t.Fatalf("marked, %q requested: %q", requested, got)
		}
		if got := pgTxAccessModeFor(ctx, requested); got != requested {
			t.Fatalf("ordinary, %q requested: %q", requested, got)
		}
	}
	var none context.Context
	if PgReadOnlyIntent(none) {
		t.Fatal("a nil context reports read only")
	}
}
