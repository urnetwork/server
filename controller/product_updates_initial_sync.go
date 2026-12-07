package controller

// The initial product-updates sync's run settings, the pass state a run hands
// to the next, and the clock it reads. The run itself is SyncInitialProductUpdates.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// ProductUpdatesInitialSyncSettings bound one run of the initial product-updates
// sync. The task that runs it has two minutes (task.DefaultMaxTime). Brevo's
// contacts API allows 10 requests a second and 36,000 an hour on the account's
// plan, shared with every other contacts call (the per-user syncs, the
// campaigns' contact upserts).
type ProductUpdatesInitialSyncSettings struct {
	// users read from the database at a time, in user id order. The pass's
	// cursor moves past a batch once every user in it was handled. Non-positive
	// reads one user at a time.
	BatchSize int
	// users synced at once within a batch. Brevo answers a call in about half a
	// second, so a few concurrent users keep CallsPerSecond busy. Non-positive
	// syncs one user at a time.
	Concurrency int
	// the run starts no Brevo call after this long, and returns with its pass
	// state for the next run. Below the task's two minutes, with room for the
	// calls in flight and their records.
	RunBudget time.Duration
	// the most Brevo calls the run starts a second, spaced evenly across its
	// users. 6 leaves 4 a second and 14,400 an hour of the account's limit to
	// every other contacts call. Non-positive does not pace (tests).
	CallsPerSecond float64
	// the longest Retry-After the run waits out before it calls again. A longer
	// one, or one that would end past RunBudget, ends the run, and the next run
	// starts after it.
	MaxRetryAfterWait time.Duration
	// the wait after a 429 that names none (no Retry-After, no
	// x-sib-ratelimit-reset)
	DefaultRetryAfter time.Duration
	// the longest wait a 429 can ask for; a longer one is cut to this, so a
	// malformed header cannot park the sync for a day
	MaxRetryAfter time.Duration
	// the next run's delay while the pass has users left
	BacklogRunDelay time.Duration
	// the next run's delay once the pass reached the last pending user; the
	// next run looks for users who signed up since
	IdleRunDelay time.Duration
	// a pass that reached its end and began this long ago starts over from the
	// first user id, which retries the users it failed and picks up older users
	// who opted in since. Non-positive starts over at every end.
	PassRestartInterval time.Duration
	// the bound on writing a user's markers after Brevo accepted its adds; it
	// runs after the run's own context ends, so an accepted add is recorded
	MarkerWriteTimeout time.Duration
}

func DefaultProductUpdatesInitialSyncSettings() *ProductUpdatesInitialSyncSettings {
	return &ProductUpdatesInitialSyncSettings{
		BatchSize:           25,
		Concurrency:         4,
		RunBudget:           90 * time.Second,
		CallsPerSecond:      6,
		MaxRetryAfterWait:   15 * time.Second,
		DefaultRetryAfter:   10 * time.Second,
		MaxRetryAfter:       10 * time.Minute,
		BacklogRunDelay:     5 * time.Second,
		IdleRunDelay:        5 * time.Minute,
		PassRestartInterval: time.Hour,
		MarkerWriteTimeout:  10 * time.Second,
	}
}

// ProductUpdatesInitialSyncPass is where a pass over the pending users stands
// between runs. The task carries it from one run to the next in its args. The
// zero value starts a pass.
type ProductUpdatesInitialSyncPass struct {
	// the last user the pass handled; nil before the first
	AfterUserId *server.Id `json:"after_user_id,omitempty"`
	// when the pass started from the first user id; zero before it did
	StartTime time.Time `json:"start_time,omitempty"`
}

// ProductUpdatesInitialSyncRun is what one run did, and what the next does.
type ProductUpdatesInitialSyncRun struct {
	// the pass state the next run continues from
	Pass ProductUpdatesInitialSyncPass
	// the run reached the last pending user of the pass
	PassDone bool
	// users whose every pending add Brevo accepted
	Synced int
	// users with an add Brevo refused; the next pass tries them again
	Failed int
	// users read who had nothing left to add when the run got to them: opted
	// out, suppressed or synced since the batch was read
	Skipped int
	// Brevo calls the run made
	Calls int
	// the wait a 429 asked for, when it ended the run; zero otherwise
	RetryAfter time.Duration
	// when the next run starts, from the end of this one
	NextRunDelay time.Duration
	// the bounded errors of the refused adds, joined; nil without any
	Err error
}

// productUpdatesSyncClock is the time a run reads and waits on: the wall clock
// in production, a fixture's in tests.
type productUpdatesSyncClock interface {
	Now() time.Time
	// Sleep waits d, or until ctx ends with its error.
	Sleep(ctx context.Context, d time.Duration) error
}

// productUpdatesWallClock is the production productUpdatesSyncClock.
type productUpdatesWallClock struct{}

func (self productUpdatesWallClock) Now() time.Time {
	return time.Now()
}

func (self productUpdatesWallClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// syncInitialProductUpdatesRun is one run of the initial sync from pass.
func syncInitialProductUpdatesRun(
	ctx context.Context,
	pass ProductUpdatesInitialSyncPass,
	settings *ProductUpdatesInitialSyncSettings,
	clock productUpdatesSyncClock,
) (*ProductUpdatesInitialSyncRun, error) {
	err := SyncInitialProductUpdates(ctx)
	return &ProductUpdatesInitialSyncRun{
		Pass:     pass,
		PassDone: true,
	}, err
}
