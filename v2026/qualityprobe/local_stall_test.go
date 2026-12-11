// The local stall rule, driven on an explicit clock: no test waits.
package qualityprobe

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

var localStallTestStart = time.Date(2026, time.December, 6, 16, 42, 0, 0, time.UTC)

// A detector moved only by arm and fire, at the default settings.
func newLocalStallTestDetector() *LocalStallDetector {
	return newLocalStallDetector(DefaultLocalStallSettings(), func() time.Time { return localStallTestStart })
}

// One probe armed at `armedAt` that fires `lateness` after it was due.
func localStallTestProbe(detector *LocalStallDetector, armedAt time.Time, lateness time.Duration) time.Time {
	firedAt := armedAt.Add(detector.settings.ProbeInterval).Add(lateness)
	detector.arm(armedAt)
	detector.fire(firedAt)
	return firedAt
}

// A probe that came back seconds late, as the 2026-12-06 export stalls did, is
// a stall over its late part; a measurement across it was the prober's.
func TestLocalStallDetectorRecordsALateTimer(t *testing.T) {
	detector := newLocalStallTestDetector()
	firedAt := localStallTestProbe(detector, localStallTestStart, 3*time.Second)
	if len(detector.stalls) != 1 || !detector.stalls[0].start.Equal(localStallTestStart.Add(100*time.Millisecond)) || !detector.stalls[0].end.Equal(firedAt) {
		t.Fatalf("stalls = %+v", detector.stalls)
	}
	if !detector.stalledAt(localStallTestStart, firedAt.Add(time.Second), firedAt.Add(time.Second)) {
		t.Fatal("a three second stall inside the span was not judged a stall")
	}
	if detector.stalledAt(firedAt, firedAt.Add(5*time.Second), firedAt.Add(5*time.Second)) {
		t.Fatal("a span that began after the stall ended was judged stalled")
	}
}

// Ordinary scheduler lateness, milliseconds, is no stall, however often.
func TestLocalStallDetectorIgnoresOrdinaryLateness(t *testing.T) {
	detector := newLocalStallTestDetector()
	at := localStallTestStart
	for range 100 {
		at = localStallTestProbe(detector, at, 20*time.Millisecond)
	}
	if len(detector.stalls) != 0 || detector.stalledAt(localStallTestStart, at, at) {
		t.Fatalf("ordinary lateness was recorded or judged a stall: %+v", detector.stalls)
	}
}

// A saturated process makes many shorter waits late. They add up within the
// span, and only the part of each inside it counts.
func TestLocalStallDetectorAddsTheStallsInsideTheSpan(t *testing.T) {
	detector := newLocalStallTestDetector()
	at := localStallTestStart
	for range 4 {
		// 300 ms late each: due at +100 ms, fired at +400 ms
		at = localStallTestProbe(detector, at, 300*time.Millisecond)
	}
	// four stalls of 300 ms over [start, start + 1.6 s]
	if !detector.stalledAt(localStallTestStart, at, at) {
		t.Fatal("1.2 s of stalls inside the span was not judged a stall")
	}
	// from start + 0.8 s only the third and fourth stalls are inside: 0.6 s
	if detector.stalledAt(localStallTestStart.Add(800*time.Millisecond), at, at) {
		t.Fatal("0.6 s of stalls inside the span was judged a stall")
	}
	// a span that holds three whole stalls and part of the first
	if !detector.stalledAt(localStallTestStart.Add(300*time.Millisecond), at, at) {
		t.Fatal("1.0 s of stalls inside the span was not judged a stall")
	}
}

// A measurement's timeout and the detector's timer fire late together, in no
// set order: a probe still pending past its due time is a stall in progress,
// counted up to the moment of the question.
func TestLocalStallDetectorCountsAStallInProgress(t *testing.T) {
	detector := newLocalStallTestDetector()
	detector.arm(localStallTestStart)
	end := localStallTestStart.Add(2 * time.Second)
	if !detector.stalledAt(localStallTestStart, end, end) {
		t.Fatal("a probe 1.9 s overdue was not a stall in progress")
	}
	early := localStallTestStart.Add(150 * time.Millisecond)
	if detector.stalledAt(localStallTestStart, early, early) {
		t.Fatal("a probe 50 ms overdue was judged a stall")
	}
}

// The ring keeps the newest stalls only.
func TestLocalStallDetectorKeepsABoundedRing(t *testing.T) {
	settings := DefaultLocalStallSettings()
	settings.StallCount = 3
	detector := newLocalStallDetector(settings, func() time.Time { return localStallTestStart })
	at := localStallTestStart
	firstEnd := time.Time{}
	for i := range 5 {
		at = localStallTestProbe(detector, at, 2*time.Second)
		if i == 0 {
			firstEnd = at
		}
	}
	if len(detector.stalls) != 3 || !detector.stalls[2].end.Equal(at) {
		t.Fatalf("ring holds %d stalls: %+v", len(detector.stalls), detector.stalls)
	}
	if detector.stalledAt(localStallTestStart, firstEnd, firstEnd) {
		t.Fatal("a stall dropped from the ring was still judged")
	}
}

// The detector's timer runs for its context and stops with Close, which joins
// it; a timer that fires on time records nothing.
func TestLocalStallDetectorStopsWithClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		detector := NewLocalStallDetector(ctx, nil)
		start := time.Now()
		time.Sleep(10 * time.Second)
		if detector.Stalled(start, time.Now()) {
			t.Fatal("a timer that fired on time was judged a stall")
		}
		detector.Close()
		detector.Close()
		var nilDetector *LocalStallDetector
		if nilDetector.Stalled(start, time.Now()) {
			t.Fatal("a nil detector judged a stall")
		}
	})
}
