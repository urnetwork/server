// §2.2b's policy over the write heartbeat's windows, from synthetic heartbeat
// state: the thresholds, the inclusive cutoff, an unclosed freeze, partial
// coverage beside a positive, and recovery only after complete quiet windows,
// as the duration-log reader kept them.
package monitor

import (
	"testing"
	"time"
)

// One freeze of 3 s, or two of 2 s, warns; a nanosecond less does not, and one
// freeze of 2 s alone does not.
func TestPgFreezeThresholds(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	freeze := func(length time.Duration, minutesAgo int) pgFreezeHeartbeatFreeze {
		return pgFreezeHeartbeatFreeze{ended: now.Add(-time.Duration(minutesAgo) * time.Minute), length: length}
	}
	for _, test := range []struct {
		name    string
		freezes []pgFreezeHeartbeatFreeze
		warns   bool
	}{
		{"one of 3s", []pgFreezeHeartbeatFreeze{freeze(3*time.Second, 1)}, true},
		{"one just under 3s", []pgFreezeHeartbeatFreeze{freeze(3*time.Second-time.Nanosecond, 1)}, false},
		{"two of 2s", []pgFreezeHeartbeatFreeze{freeze(2*time.Second, 2), freeze(2*time.Second, 1)}, true},
		{"two just under 2s", []pgFreezeHeartbeatFreeze{freeze(2*time.Second-time.Nanosecond, 2), freeze(2*time.Second-time.Nanosecond, 1)}, false},
		{"one of 2s", []pgFreezeHeartbeatFreeze{freeze(2*time.Second, 1)}, false},
		{"many short", []pgFreezeHeartbeatFreeze{freeze(time.Second, 5), freeze(time.Second, 4), freeze(1500*time.Millisecond, 3), freeze(1999*time.Millisecond, 1)}, false},
	} {
		pgFreezeCoveredForTest(heartbeat, now, test.freezes...)
		alerts := pgFreezeRunBoundForTest(t, signal, settings, now)
		if warns := requireAlertClassCount(alerts, "pg-freeze-clusters") == 1; warns != test.warns {
			t.Errorf("%s: warns = %t, want %t", test.name, warns, test.warns)
		}
		if requireAlertClassCount(alerts, "pg-freeze-unobservable") != 0 {
			t.Errorf("%s: a complete window was reported unobservable", test.name)
		}
	}
}

// A freeze is dated by its release, and the cutoff is inclusive.
func TestPgFreezeWindowBoundary(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-15 * time.Minute), length: 3 * time.Second})
	if requireAlertClassCount(pgFreezeRunBoundForTest(t, signal, settings, now), "pg-freeze-clusters") != 1 {
		t.Fatal("a freeze released exactly at the cutoff left the window")
	}
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-15*time.Minute - time.Microsecond), length: 3 * time.Second})
	if requireAlertClassCount(pgFreezeRunBoundForTest(t, signal, settings, now), "pg-freeze-clusters") != 0 {
		t.Fatal("a freeze released before the cutoff entered the window")
	}
}

// A write still waiting past the threshold is a freeze whose length is not yet
// known: the window is unknown, with no positive and no recovery, until it is
// answered.
func TestPgFreezeUnclosedWriteStaysUnknown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now)
	heartbeat.inflightSince = now.Add(-time.Second)
	alerts := pgFreezeRunBoundForTest(t, signal, settings, now)
	unknown := requireAlertClass(t, alerts, "pg-freeze-unobservable")
	if unknown.Observed != "reason=unclosed-window-freeze" || !unknown.unobservable || unknown.Sustain != 2 {
		t.Fatalf("an unclosed freeze is %q sustain %d, want an unobservable unclosed-window-freeze at sustain 2", unknown.Observed, unknown.Sustain)
	}
	if requireAlertClassCount(alerts, "pg-freeze-clusters") != 0 {
		t.Fatal("an unclosed freeze supplied a positive")
	}
	// a write in flight for less than the threshold is an ordinary write
	heartbeat.inflightSince = now.Add(-time.Second + time.Nanosecond)
	if alerts := pgFreezeRunBoundForTest(t, signal, settings, now); len(alerts) != 0 {
		t.Fatalf("a write in flight under the threshold made the window incomplete: %v", alerts)
	}
}

// Coverage that begins inside the window, or breaks in it, holds the window
// unknown while a freeze the heartbeat did observe still warns beside it.
func TestPgFreezePartialCoverageKeepsIndependentPositive(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-time.Minute), length: 3 * time.Second})
	heartbeat.coveredSince = now.Add(-5 * time.Minute)
	heartbeat.breaks = []pgFreezeHeartbeatBreak{
		{at: now.Add(-20 * time.Minute), reason: pgFreezeHeartbeatReasonFailed},
		{at: now.Add(-6 * time.Minute), reason: pgFreezeHeartbeatReasonCanceled},
	}
	alerts := pgFreezeRunBoundForTest(t, signal, settings, now)
	if unknown := requireAlertClass(t, alerts, "pg-freeze-unobservable"); unknown.Observed != "reason=heartbeat-write-canceled,window-start-uncovered" {
		t.Fatalf("partial window reasons = %q", unknown.Observed)
	}
	if requireAlertClass(t, alerts, "pg-freeze-clusters").Severity != SeverityWarn {
		t.Fatal("partial coverage discarded an observed freeze")
	}
}

// A heartbeat that stopped, or stopped answering without a write in flight,
// cannot vouch for its window.
func TestPgFreezeStoppedOrStalledHeartbeatIsUnknown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now)
	heartbeat.running = false
	if unknown := requireAlertClass(t, pgFreezeRunBoundForTest(t, signal, settings, now), "pg-freeze-unobservable"); unknown.Observed != "reason=heartbeat-stopped" {
		t.Fatalf("stopped heartbeat reasons = %q", unknown.Observed)
	}
	pgFreezeCoveredForTest(heartbeat, now)
	heartbeat.lastEnd = now.Add(-1100*time.Millisecond - time.Nanosecond)
	if unknown := requireAlertClass(t, pgFreezeRunBoundForTest(t, signal, settings, now), "pg-freeze-unobservable"); unknown.Observed != "reason=heartbeat-stalled" {
		t.Fatalf("stalled heartbeat reasons = %q", unknown.Observed)
	}
	heartbeat.lastEnd = now.Add(-1100 * time.Millisecond)
	if alerts := pgFreezeRunBoundForTest(t, signal, settings, now); len(alerts) != 0 {
		t.Fatalf("a heartbeat within one write interval and threshold was called stalled: %v", alerts)
	}
}

// Outside the continuous watcher there is no heartbeat, and the signal says so;
// an absent or ambiguous primary is unknown before anything else.
func TestPgFreezeWithoutHeartbeatIsUnknown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	settings.Now = func() time.Time { return now }
	if signals, heartbeat := New(settings).preparePgFreezeHeartbeat([]Signal{pgFreezeSignalForTest(t)}); heartbeat != nil || len(signals) != 1 {
		t.Fatal("a monitor whose source stands in for remote reads started a heartbeat")
	}
	alerts := pgFreezeRunBoundForTest(t, pgFreezeSignalForTest(t), settings, now)
	if unknown := requireAlertClass(t, alerts, "pg-freeze-unobservable"); unknown.Observed != "reason=heartbeat-runs-only-in-the-continuous-watcher" || unknown.Target != "pg-1" {
		t.Fatalf("a one-shot run is %q on %q", unknown.Observed, unknown.Target)
	}
	settings.Hosts = append(settings.Hosts, HostSettings{Name: "pg-2", Roles: []string{"pg-primary"}})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-time.Minute), length: 3 * time.Second})
	alerts = pgFreezeRunBoundForTest(t, signal, settings, now)
	if unknown := requireAlertClass(t, alerts, "pg-freeze-unobservable"); unknown.Observed != "reason=primary-inventory-unavailable-or-ambiguous" || len(alerts) != 1 {
		t.Fatalf("an ambiguous primary is %v", alerts)
	}
}

// A complete quiet window publishes nothing: both classes are healthy.
func TestPgFreezeCompleteQuietWindow(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-20 * time.Minute), length: 10 * time.Second})
	if alerts := pgFreezeRunBoundForTest(t, signal, settings, now); len(alerts) != 0 {
		t.Fatalf("a complete quiet window raised %v", alerts)
	}
}

// A raised freeze survives partial windows and a single complete quiet window,
// and clears after two; a watcher's first, partly uncovered window raises
// nothing alone.
func TestPgFreezeNotifierRequiresCompleteQuietWindow(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	signal, heartbeat := pgFreezeBoundForTest(t, settings)
	gate := newCadenceAlertGate()
	notifier := &SlackAlertNotifier{settings: SlackAlertNotifierSettings{ClearAfterCompleteRuns: 2}, keyIncidents: map[string]*slackIncident{}, signalKeyCompleteRuns: map[string]int{}}
	observe := func(now time.Time) []slackTransition {
		alerts := pgFreezeRunBoundForTest(t, signal, settings, now)
		ready, held := gate.split(signal, alerts)
		return notifier.observeWithLock(now, signal.Key(), SignalExecution{Alerts: ready, HeldAlerts: held})
	}
	// the first window after a start: coverage began inside it
	pgFreezeCoveredForTest(heartbeat, now)
	heartbeat.coveredSince = now.Add(-10 * time.Minute)
	if transitions := observe(now); len(transitions) != 0 {
		t.Fatalf("a watcher's first partial window raised %v", transitions)
	}
	for run := 0; run < 5; run++ {
		now = now.Add(15 * time.Minute)
		switch run {
		case 0:
			pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-time.Minute), length: 3 * time.Second})
		case 1, 2:
			pgFreezeCoveredForTest(heartbeat, now)
			heartbeat.breaks = []pgFreezeHeartbeatBreak{{at: now.Add(-time.Minute), reason: pgFreezeHeartbeatReasonLost}}
		default:
			pgFreezeCoveredForTest(heartbeat, now)
		}
		matches := []slackTransition{}
		for _, transition := range observe(now) {
			if transition.alert.Class == "pg-freeze-clusters" {
				matches = append(matches, transition)
			}
		}
		if run == 0 {
			if len(matches) != 1 || matches[0].kind != slackRaised {
				t.Fatal("a three-second freeze was not raised")
			}
		} else if run < 4 {
			if len(matches) != 0 {
				t.Fatal("a partial or single quiet window cleared the freeze incident")
			}
		} else if len(matches) != 1 || matches[0].kind != slackCleared {
			t.Fatal("two complete quiet windows did not recover")
		}
	}
}
