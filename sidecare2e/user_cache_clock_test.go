//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The clock a CACHE case's Harness waits on, and the case's own hand on it.
package sidecare2e

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// The world's clock with timers that also end once the case moves it past them. directFixtureClock leaves its timers to
// real time, which is right for a call on the wire and wrong for a wait of minutes, so only a Harness takes this one.
type cacheStackClock struct {
	*directFixtureClock
	stateLock sync.Mutex
	timers    map[*cacheStackTimer]bool
	// Closed and replaced each time a timer is set.
	set chan struct{}
	// How many looks at a held head were ever timed.
	renewalCount int
}

// One timer on the case's clock, and what stops the real timer behind it.
type cacheStackTimer struct {
	at       time.Time
	fire     func()
	stopReal func() bool
	// Whether a series that keeps a waiting run's head warm set it.
	renewal bool
}

// The one place in the product that times a renewal. The Harness times much else beside it, a job's progress and a
// claim's life among them, so a time alone does not tell what a timer is for. A test that expects renewals waits for
// this name, and so fails should it move.
const cacheStackRenewalFunction = "(*inferCacheRenewal).run"

// Whether the timer being set is a renewal series' own.
func cacheStackSetsRenewal() bool {
	callers := make([]uintptr, 8)
	frames := runtime.CallersFrames(callers[:runtime.Callers(3, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, cacheStackRenewalFunction) {
			return true
		}
		if !more {
			return false
		}
	}
}

var _ sidecar.ClockAt = (*cacheStackClock)(nil)

func newCacheStackClock(clock *directFixtureClock) *cacheStackClock {
	return &cacheStackClock{directFixtureClock: clock, timers: map[*cacheStackTimer]bool{}, set: make(chan struct{})}
}

// Whether timer was still to come, and is now taken from the clock.
func (self *cacheStackClock) take(timer *cacheStackTimer) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := self.timers[timer]
	delete(self.timers, timer)
	return held
}

// See sidecar.ClockAt.
func (self *cacheStackClock) AfterFuncAt(at time.Time, function func()) (stop func() bool) {
	timer := &cacheStackTimer{at: at, fire: function, renewal: cacheStackSetsRenewal()}
	expire := func() {
		if self.take(timer) {
			function()
		}
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.timers[timer] = true
		if timer.renewal {
			self.renewalCount++
		}
		timer.stopReal = self.RealClock.AfterFunc(max(0, at.Sub(self.Now())), expire)
		close(self.set)
		self.set = make(chan struct{})
	}()
	return func() bool {
		if !self.take(timer) {
			return false
		}
		timer.stopReal()
		return true
	}
}

// See sidecar.ClockAt.
func (self *cacheStackClock) AfterAt(at time.Time) <-chan time.Time {
	reached := make(chan time.Time, 1)
	self.AfterFuncAt(at, func() { reached <- self.Now() })
	return reached
}

// See sidecar.Clock.
func (self *cacheStackClock) AfterFunc(timeout time.Duration, function func()) (stop func() bool) {
	return self.AfterFuncAt(self.Now().Add(timeout), function)
}

// See sidecar.Clock.
func (self *cacheStackClock) After(timeout time.Duration) <-chan time.Time {
	return self.AfterAt(self.Now().Add(timeout))
}

// Moves the clock by duration, then ends each wait it passed, in the order of their times.
func (self *cacheStackClock) Advance(duration time.Duration) {
	self.directFixtureClock.Advance(duration)
	now := self.Now()
	due := func() []*cacheStackTimer {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		due := []*cacheStackTimer{}
		for timer := range self.timers {
			if !timer.at.After(now) {
				due = append(due, timer)
			}
		}
		return due
	}()
	slices.SortFunc(due, func(a, b *cacheStackTimer) int { return a.at.Compare(b.at) })
	for _, timer := range due {
		if self.take(timer) {
			timer.stopReal()
			timer.fire()
		}
	}
}

// Moves the clock on to at, or leaves it where that has passed.
func (self *cacheStackClock) AdvanceTo(at time.Time) {
	if rest := at.Sub(self.Now()); 0 < rest {
		self.Advance(rest)
	}
}

// The times of the waits between from and until, soonest first, and what closes at the next wait set.
func (self *cacheStackClock) between(from time.Time, until time.Time) ([]time.Time, <-chan struct{}) {
	return self.held(from, until, false)
}

// See between, of the renewals' timers alone where renewal.
func (self *cacheStackClock) held(from time.Time, until time.Time, renewal bool) ([]time.Time, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	times := []time.Time{}
	for timer := range self.timers {
		if !timer.at.Before(from) && !timer.at.After(until) && (timer.renewal || !renewal) {
			times = append(times, timer.at)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	return times, self.set
}

// How many times a waiting run's head was ever timed for a renewal, whether or not one then went out.
func (self *cacheStackClock) renewals() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.renewalCount
}

// Waits for a renewal to be timed between from and until, and answers the soonest.
func (self *cacheStackClock) await(t testing.TB, ctx context.Context, from time.Time, until time.Time, what string) time.Time {
	t.Helper()
	for {
		times, set := self.held(from, until, true)
		if 0 < len(times) {
			return times[0]
		}
		select {
		case <-set:
		case <-ctx.Done():
			t.Fatalf("nothing waits for %s, %s to %s from now: %v", what, from.Sub(self.Now()), until.Sub(self.Now()), ctx.Err())
		}
	}
}
