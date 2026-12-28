package providertunnel

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// What a longer limit of a URL turn's DNS phase would have changed.
type UrlDnsLongLimitOutcome string

const (
	// the phase resolved within the limit every turn has
	UrlDnsLongLimitInTime UrlDnsLongLimitOutcome = "in_time"
	// the phase failed at its limit, and its answer came before the longer one
	UrlDnsLongLimitLate UrlDnsLongLimitOutcome = "late"
	// the phase failed at its limit, and no answer came before the longer one
	UrlDnsLongLimitUnanswered UrlDnsLongLimitOutcome = "unanswered"
	// every wave of the phase failed before its limit: no limit changes it
	UrlDnsLongLimitFailedEarly UrlDnsLongLimitOutcome = "failed_early"
	// the request was canceled first, which says nothing of a limit
	UrlDnsLongLimitCanceled UrlDnsLongLimitOutcome = "canceled"
)

// The observation of one DNS phase past its limit.
type UrlDnsLongLimitResult struct {
	Outcome UrlDnsLongLimitOutcome
	// From the phase's start to its answer, for in_time and late.
	Elapsed time.Duration
}

// The time a request must have left past the longer limit for its phase to be
// observed. With less, the wait could end the request at its own deadline and
// change how the turn ends.
const urlDnsLongLimitReserve = 5 * time.Second

// Observes, for one URL turn, whether a DNS phase that fails at its limit
// would have been answered by a longer one. It records and never decides: the
// phase's evidence, its latency and its failure are those of the ordinary
// limit, taken as that limit passes, and an answer after it is only reported.
// The turn's tunnel stays open for the wait, at most Limit less the ordinary
// limit, and only when the phase failed at its limit. Nothing of the turn
// starts later for it: a turn makes one attempt of one load, and a load whose
// first lookup failed has no further leg (egresshealth.checkUrlProbe).
//
// One phase is observed: the first of the turn, which every load needs and
// which carries the tunnel's cold start. Safe for concurrent use.
type UrlDnsLongLimit struct {
	// The longer limit, from the start of the phase. One that is not above
	// the ordinary limit observes nothing.
	Limit time.Duration
	// Called once, from the turn's goroutine, with the observed phase.
	Observe func(UrlDnsLongLimitResult)

	claimed atomic.Bool
}

// Claims the turn's one observation for a phase of ctx with the ordinary limit
// limit, and returns its observer; nil, which observes nothing, when the turn
// has none left or ctx may end before the longer limit and its reserve.
func (self *UrlDnsLongLimit) claim(ctx context.Context, limit time.Duration) *urlDnsLongLimitPhase {
	if self == nil || self.Observe == nil || self.Limit <= limit {
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < self.Limit+urlDnsLongLimitReserve {
		return nil
	}
	if !self.claimed.CompareAndSwap(false, true) {
		return nil
	}
	return &urlDnsLongLimitPhase{owner: self, start: time.Now()}
}

// One observed DNS phase, owned by the resolution that claimed it; nil for a
// phase that is not observed, which every method takes.
type urlDnsLongLimitPhase struct {
	owner *UrlDnsLongLimit
	start time.Time
	// the answer that came after the ordinary limit
	lateAt time.Time
}

// The context the phase's lookups run in: one that outlives limitCtx, the
// phase's ordinary limit, until the longer limit; limitCtx itself for a phase
// that is not observed.
func (self *urlDnsLongLimitPhase) lookupContext(ctx context.Context, limitCtx context.Context) (context.Context, context.CancelFunc) {
	if self == nil {
		return limitCtx, func() {}
	}
	return context.WithDeadline(ctx, self.start.Add(self.owner.Limit))
}

// Runs end as limitCtx's own limit passes, and returns the function that stops
// waiting for it and joins it, which may be called again. A canceled request
// ends as any other.
func (self *urlDnsLongLimitPhase) atLimit(limitCtx context.Context, end func()) func() {
	if self == nil {
		return func() {}
	}
	done := make(chan struct{})
	stop := context.AfterFunc(limitCtx, func() {
		defer close(done)
		if errors.Is(limitCtx.Err(), context.DeadlineExceeded) {
			end()
		}
	})
	return sync.OnceFunc(func() {
		if !stop() {
			<-done
		}
	})
}

// Whether the phase is observed and its ordinary limit has passed: it failed,
// and what its lookups still do is only observed.
func (self *urlDnsLongLimitPhase) late(limitCtx context.Context) bool {
	return self != nil && errors.Is(limitCtx.Err(), context.DeadlineExceeded)
}

// An answer came after the ordinary limit.
func (self *urlDnsLongLimitPhase) answeredLate(at time.Time) {
	self.lateAt = at
}

// Reports the phase as it returns: late whether its ordinary limit passed,
// resolved whether it resolved within it.
func (self *urlDnsLongLimitPhase) finish(ctx context.Context, late bool, resolved bool) {
	if self == nil {
		return
	}
	result := UrlDnsLongLimitResult{Outcome: UrlDnsLongLimitFailedEarly}
	switch {
	case resolved:
		result = UrlDnsLongLimitResult{Outcome: UrlDnsLongLimitInTime, Elapsed: time.Since(self.start)}
	case !self.lateAt.IsZero():
		result = UrlDnsLongLimitResult{Outcome: UrlDnsLongLimitLate, Elapsed: self.lateAt.Sub(self.start)}
	case ctx.Err() != nil:
		result.Outcome = UrlDnsLongLimitCanceled
	case late:
		result.Outcome = UrlDnsLongLimitUnanswered
	}
	self.owner.Observe(result)
}
