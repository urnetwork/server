package router

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A server whose vault had no pepper at its first keyed request kept that
// read's failure for the process: every keyed request after it was refused
// 503 on a Postgres route, and ran unrecorded on a Redis one, until a restart,
// though the vault got idempotency.yml. A failed read answers only for
// RetryInterval: before it the keyed requests are still answered as without
// the pepper, and the first keyed request after it reads the pepper and is
// recorded. The test clock moves past RetryInterval; nothing sleeps.
func TestIdempotencyPepperPutInPlaceAfterStartIsReadAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		for _, policy := range idempotencyTestPolicies() {
			store := policy.Store.name()
			retryInterval := idempotencyTestFreshPepper(t)
			// the vault has no pepper at the first keyed request
			popMissing := sync.OnceFunc(server.Vault.PushSimpleResource("idempotency.yml", []byte("other_secret: synthetic-other\n")))
			t.Cleanup(popMissing)
			now := time.Now()
			ctx := Testing_WithIdempotencyNow(t.Context(), func() time.Time {
				return now
			})
			route := newIdempotencyTestRoute(ctx, policy)

			// a key sent twice is answered as without a pepper
			withoutPepper := func(when string) {
				t.Helper()
				runs := route.runs.Load()
				key := server.NewId().String()
				first := route.serve(ctx, "", key, `{"a":1}`)
				repeat := route.serve(ctx, "", key, `{"a":1}`)
				ran := route.runs.Load() - runs
				if policy.Store.runsUnrecorded() {
					if first.Code != http.StatusOK || repeat.Code != http.StatusOK || repeat.Header().Get(IdempotentReplayedHeader) != "" || ran != 2 {
						t.Fatalf("%s %s: a key sent twice was answered %d %q and %d %q, %d runs; want both run unrecorded", store, when, first.Code, first.Body.String(), repeat.Code, repeat.Body.String(), ran)
					}
				} else if first.Code != http.StatusServiceUnavailable || idempotencyTestErrorCode(t, first) != IdempotencyErrorCodeUnavailable || repeat.Code != http.StatusServiceUnavailable || ran != 0 {
					t.Fatalf("%s %s: a key sent twice was answered %d %q and %d %q, %d runs; want both refused 503", store, when, first.Code, first.Body.String(), repeat.Code, repeat.Body.String(), ran)
				}
			}
			withoutPepper("at the first keyed request")

			// the vault gets the pepper, and the failed read answers until
			// RetryInterval has passed
			popMissing()
			now = now.Add(retryInterval / 2)
			withoutPepper("within RetryInterval of the failed read")

			now = now.Add(retryInterval - retryInterval/2)
			runs := route.runs.Load()
			key := server.NewId().String()
			first := route.serve(ctx, "", key, `{"a":2}`)
			repeat := route.serve(ctx, "", key, `{"a":2}`)
			ran := route.runs.Load() - runs
			if first.Code != http.StatusOK || repeat.Code != http.StatusOK || repeat.Header().Get(IdempotentReplayedHeader) != "true" || repeat.Body.String() != first.Body.String() || ran != 1 {
				t.Fatalf("%s after RetryInterval: a key sent twice was answered %d %q and %d %q (replayed %q), %d runs; want the first recorded and the repeat replayed", store, first.Code, first.Body.String(), repeat.Code, repeat.Body.String(), repeat.Header().Get(IdempotentReplayedHeader), ran)
			}
		}
	})
}
