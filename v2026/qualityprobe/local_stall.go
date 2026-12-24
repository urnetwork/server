// A probing process's own stalls: time in which it ran nothing, so whatever a
// measurement in flight timed then was the prober's wait, not the provider's.
//
// On 2026-12-06 the client-score export in a taskworker saturated the
// process's few cores for seconds at a time. The process's timers fired three
// to six seconds late, URL turns already open got their contracts late inside
// their five second DNS phase, and thousands of measured dial_dns failures
// were scored against providers that had done nothing wrong. A provider cannot
// make this process's timers fire late, so a stall is evidence about the
// prober alone: a timed failure measured across one is not measured
// (egresshealth.Options.LocalStall), while a pass, and a failure proven by
// what came back, stand.
//
// The detector arms a plain timer every ProbeInterval and records each wait
// that came back at least MinLateness after its due time as a stall spanning
// the late part, [due, fired]. A measurement asks whether the stalls within
// its own span add up to MinStall, so many shorter waits of a saturated
// process count as one long pause does. A wait still pending past its due
// time is a stall in progress and counts up to the moment of the question:
// the measurement's own timeout and the detector's timer fire late together,
// in no set order. Safe for concurrent use.
package qualityprobe

import (
	"context"
	"sync"
	"time"
)

// Tunables of a LocalStallDetector.
type LocalStallSettings struct {
	// Time between timer probes. A stall is seen within one interval of its
	// end, and every probe is one wakeup of the process.
	ProbeInterval time.Duration
	// How late a probe must fire for its wait to be a stall. An ordinary busy
	// scheduler or a collection pause makes a timer milliseconds late.
	MinLateness time.Duration
	// How much stalled time inside a measurement's span makes it the
	// prober's. A URL phase's budget is three to five seconds, so a second
	// lost to the prober is a fifth of a DNS phase and a third of a TCP
	// connect or TLS handshake. The 2026-12-06 stalls lasted three to six.
	MinStall time.Duration
	// How many recent stalls are kept, the oldest dropped first. A measurement
	// spans seconds, so only the newest matter: each stall holds at least
	// MinLateness and follows a probe interval, so the default ring spans 51 s
	// or more, past any URL attempt.
	StallCount int
}

// The settings the taskworker's URL turns use.
func DefaultLocalStallSettings() *LocalStallSettings {
	return &LocalStallSettings{
		ProbeInterval: 100 * time.Millisecond,
		MinLateness:   100 * time.Millisecond,
		MinStall:      time.Second,
		StallCount:    256,
	}
}

// One late wait of the detector's timer: from when it was due to when it fired.
type localStall struct {
	start time.Time
	end   time.Time
}

// Records the probing process's stalls while its context lives. Close stops it
// and joins its timer goroutine.
type LocalStallDetector struct {
	settings LocalStallSettings
	now      func() time.Time
	cancel   context.CancelFunc
	done     chan struct{}

	stateLock sync.Mutex
	// when the pending probe is due, zero while none is armed
	dueAt time.Time
	// the recent stalls, oldest first, at most settings.StallCount
	stalls []localStall
}

// Starts a detector on the wall clock until ctx ends or Close is called. Nil
// settings use DefaultLocalStallSettings.
func NewLocalStallDetector(ctx context.Context, settings *LocalStallSettings) *LocalStallDetector {
	detector := newLocalStallDetector(settings, time.Now)
	ctx, detector.cancel = context.WithCancel(ctx)
	go detector.run(ctx)
	return detector
}

// A detector with no timer of its own, which only arm and fire move. Tests
// drive it on an explicit clock.
func newLocalStallDetector(settings *LocalStallSettings, now func() time.Time) *LocalStallDetector {
	if settings == nil {
		settings = DefaultLocalStallSettings()
	}
	return &LocalStallDetector{
		settings: *settings,
		now:      now,
		cancel:   func() {},
		done:     make(chan struct{}),
	}
}

// Stops the timer and waits for its goroutine. Safe to call more than once.
func (self *LocalStallDetector) Close() {
	self.cancel()
	<-self.done
}

// Arms a plain timer for each probe. A timer that comes back late is the
// whole signal, so nothing batches or coalesces the waits.
func (self *LocalStallDetector) run(ctx context.Context) {
	defer close(self.done)
	if self.settings.ProbeInterval <= 0 {
		<-ctx.Done()
		return
	}
	self.arm(self.now())
	timer := time.NewTimer(self.settings.ProbeInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		at := self.now()
		self.fire(at)
		self.arm(at)
		timer.Reset(self.settings.ProbeInterval)
	}
}

// A probe was armed at `at`: it is due one interval later.
func (self *LocalStallDetector) arm(at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dueAt = at.Add(self.settings.ProbeInterval)
}

// The pending probe fired at `at`. A wait that came back at least MinLateness
// after it was due is recorded as a stall over its late part.
func (self *LocalStallDetector) fire(at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.dueAt.IsZero() {
		return
	}
	if self.settings.MinLateness <= at.Sub(self.dueAt) {
		self.stalls = append(self.stalls, localStall{start: self.dueAt, end: at})
		if overflow := len(self.stalls) - max(1, self.settings.StallCount); 0 < overflow {
			self.stalls = append(self.stalls[:0], self.stalls[overflow:]...)
		}
	}
	self.dueAt = time.Time{}
}

// Whether the process stalled for at least MinStall in all within [from, to],
// a stall in progress included. Only the part of a stall inside the span
// counts. Safe to call from any goroutine; nil judges no stall.
func (self *LocalStallDetector) Stalled(from time.Time, to time.Time) bool {
	if self == nil {
		return false
	}
	return self.stalledAt(from, to, self.now())
}

// Stalled at an explicit now, which bounds a stall in progress.
func (self *LocalStallDetector) stalledAt(from time.Time, to time.Time, now time.Time) bool {
	if !from.Before(to) || self.settings.MinStall <= 0 {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	stalled := time.Duration(0)
	// adds the part of one stall inside the span
	within := func(start time.Time, end time.Time) {
		if start.Before(from) {
			start = from
		}
		if to.Before(end) {
			end = to
		}
		if start.Before(end) {
			stalled += end.Sub(start)
		}
	}
	for _, stall := range self.stalls {
		within(stall.start, stall.end)
	}
	// the pending probe is overdue: the process has not run it since it was due
	if !self.dueAt.IsZero() && self.settings.MinLateness <= now.Sub(self.dueAt) {
		within(self.dueAt, now)
	}
	return self.settings.MinStall <= stalled
}
