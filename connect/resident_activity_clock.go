// The coarse clock residents and forwards mark their activity with. An
// activity time serves only idle checks of minutes, but every message of the
// process sets one, so a mark reads this clock instead of the wall clock and
// writes only when the time it finds differs from the one it would store.
package connect

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server/internal/timersweep"
)

// The wall clock as the process's timer sweep last read it. A mark is behind
// its activity by a sweep tick at most, or by as much longer as a late tick
// took; idle checks add the longest such lag (idleRemaining), so an owner is
// never retired before its full allowance. Marks read the wall clock itself
// before the first tick and after the clock ends.
//
// Safe for concurrent use. A nil clock is the wall clock: an exchange a test
// builds without newExchange has none.
type activityClock struct {
	// the unix nanoseconds of the last tick, 0 while the clock does not run
	nanos atomic.Int64
	// the most a mark can be behind its activity: a sweep tick, or the longest
	// the clock has stood still since the process started
	lagNanos atomic.Int64
	// closed when the clock has ended
	done chan struct{}

	// when nanos was last set, zero before the first tick. The clock's own
	// goroutine alone uses it.
	tickTime time.Time
}

// Runs until ctx ends.
func newActivityClock(ctx context.Context, sweep *timersweep.Sweep) *activityClock {
	clock := &activityClock{
		done: make(chan struct{}),
	}
	clock.lagNanos.Store(int64(sweep.Tick()))
	go func() {
		defer close(clock.done)
		clock.run(ctx, sweep)
	}()
	return clock
}

func (self *activityClock) run(ctx context.Context, sweep *timersweep.Sweep) {
	ticker := sweep.NewTicker(sweep.Tick())
	defer ticker.Stop()
	// marks go back to the wall clock rather than stay at the last tick
	defer self.stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			self.tick()
		}
	}
}

func (self *activityClock) tick() {
	now := time.Now()
	self.set(now.UnixNano())
	self.tickTime = now
}

func (self *activityClock) stop() {
	self.set(0)
	self.tickTime = time.Time{}
}

// Activity up to the store can carry the time before it, so the lag is taken
// after the store, on the monotonic clock: a step of the wall clock is no lag.
func (self *activityClock) set(nanos int64) {
	self.nanos.Store(nanos)
	if self.tickTime.IsZero() {
		return
	}
	if lagNanos := int64(time.Since(self.tickTime)); self.lagNanos.Load() < lagNanos {
		self.lagNanos.Store(lagNanos)
	}
}

// Marks an owner active now and reports whether that wrote the time. Within a
// tick only the first of its messages does, so the cores that carry the others
// keep the line shared.
func (self *activityClock) mark(lastActivityNanos *atomic.Int64) bool {
	nanos := int64(0)
	if self != nil {
		nanos = self.nanos.Load()
	}
	if nanos == 0 {
		nanos = time.Now().UnixNano()
	}
	if lastActivityNanos.Load() == nanos {
		return false
	}
	lastActivityNanos.Store(nanos)
	return true
}

// How long an owner last marked at lastActivityNanos may still stay idle, not
// positive once it has been idle for all of allowance. The mark's lag counts
// in the owner's favor.
func (self *activityClock) idleRemaining(lastActivityNanos int64, allowance time.Duration) time.Duration {
	if self != nil {
		allowance += time.Duration(self.lagNanos.Load())
	}
	return allowance - time.Since(time.Unix(0, lastActivityNanos))
}
