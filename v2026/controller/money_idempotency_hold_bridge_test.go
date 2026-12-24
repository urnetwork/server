package controller_test

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026/router"
)

// Returns ctx whose keyed requests run onPending once a copy finds its key
// held by another copy, before it waits, and wait for the holder up to a
// minute: a bound, not a timing, since the holder is released when the copy
// waits (money_idempotency_route_db_test.go). The money routes' settings
// otherwise.
func moneyIdempotencyTestHold(ctx context.Context, onPending func()) context.Context {
	settings := router.DefaultDurableIdempotencySettings()
	settings.PendingWaitTimeout = time.Minute
	return router.Testing_WithIdempotencySettings(ctx, settings, onPending)
}

// Returns ctx whose keyed requests read the time of their claims a minute
// past the money routes' ClaimTimeout from now: a copy that finds its key
// claimed finds the claim's time ended, as a repeat that arrives after the
// claim's holder ended without an answer finds it.
func moneyIdempotencyTestClaimsEnded(ctx context.Context) context.Context {
	ahead := router.DefaultDurableIdempotencySettings().ClaimTimeout + time.Minute
	return router.Testing_WithIdempotencyNow(ctx, func() time.Time {
		return time.Now().Add(ahead)
	})
}
