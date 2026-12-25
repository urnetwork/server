package api

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026/router"
)

// Returns ctx whose keyed requests run onPending once a copy finds its key
// held by another copy, before it waits, and wait for the holder up to a
// minute: a bound, not a timing, since the holder is released when the copy
// waits (route_idempotency_db_test.go).
func idempotencyTestHold(ctx context.Context, onPending func()) context.Context {
	settings := router.DefaultIdempotencySettings()
	settings.PendingWaitTimeout = time.Minute
	return router.Testing_WithIdempotencySettings(ctx, settings, onPending)
}
