// Residents and forwards share a coarse activity clock. Within a sweep
// tick a message only reads the clock and its owner's last mark.
package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server/v2026/internal/timersweep"
)

// One tick shared by all its marks. The start is immutable. The clock sets
// the end under its lock after publishing the next tick, so even the last
// activity that read this tick gets the full idle allowance.
type activityTick struct {
	start time.Time
	end   time.Time
}

// An owner's most recent tick. Only owners still marked in a delayed tick
// retain it and its extra allowance.
type activityTime struct {
	tick  atomic.Pointer[activityTick]
	exact atomic.Int64
}

// Unix nanoseconds at the start of the activity tick, or zero before a mark.
func (self *activityTime) Load() int64 {
	if tick := self.tick.Load(); tick != nil {
		return tick.start.UnixNano()
	}
	return self.exact.Load()
}

// A direct wall clock mark is exact and needs no tick allowance.
func (self *activityTime) Store(nanos int64) {
	self.exact.Store(nanos)
	self.tick.Store(nil)
}

// Safe for concurrent use. A nil clock, a clock before its first tick and
// one after shutdown all use the wall clock directly.
type activityClock struct {
	current   atomic.Pointer[activityTick]
	interval  time.Duration
	done      chan struct{}
	stateLock sync.Mutex
}

// Runs until ctx ends.
func newActivityClock(ctx context.Context, sweep *timersweep.Sweep) *activityClock {
	clock := &activityClock{
		interval: sweep.Tick(),
		done:     make(chan struct{}),
	}
	go func() {
		defer close(clock.done)
		clock.run(ctx, sweep)
	}()
	return clock
}

// Stop publishing coarse times on shutdown, including for surviving owners.
func (self *activityClock) run(ctx context.Context, sweep *timersweep.Sweep) {
	ticker := sweep.NewTicker(sweep.Tick())
	defer ticker.Stop()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.publishWithLock(nil)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			self.tick()
		}
	}
}

// Publish a new shared tick.
func (self *activityClock) tick() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.publishWithLock(&activityTick{start: time.Now()})
}

// Close the old tick only after marks can no longer read it.
func (self *activityClock) publishWithLock(next *activityTick) {
	if previous := self.current.Swap(next); previous != nil {
		previous.end = time.Now()
	}
}

// Reports a write. Read the owner first so an older tick can never
// overwrite a concurrent mark of a newer one.
func (self *activityClock) mark(last *activityTime) bool {
	for {
		previous := last.tick.Load()
		var tick *activityTick
		if self != nil {
			tick = self.current.Load()
		}
		if tick == nil {
			now := time.Now().UnixNano()
			if previous == nil && now == last.exact.Load() {
				return false
			}
			last.exact.Store(now)
			if previous == nil || last.tick.CompareAndSwap(previous, nil) {
				return true
			}
			continue
		}
		if previous == tick {
			return false
		}
		if last.tick.CompareAndSwap(previous, tick) {
			return true
		}
		// A competing mark may itself be old. Refresh both observations.
	}
}

// An idle watcher can wake before the sweep's clock after a stall. Close
// that tick here so later watchers see the same deadline, even if the
// clock goroutine has yet to run.
func (self *activityClock) idleRemaining(last *activityTime, allowance time.Duration) time.Duration {
	if self != nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
	}
	tick := last.tick.Load()
	if tick == nil {
		return allowance - time.Since(time.Unix(0, last.exact.Load()))
	}
	if tick.end.IsZero() {
		if elapsed := time.Since(tick.start); elapsed < self.interval {
			return allowance + self.interval - elapsed
		}
		self.publishWithLock(&activityTick{start: time.Now()})
	}
	return allowance - time.Since(tick.end)
}
