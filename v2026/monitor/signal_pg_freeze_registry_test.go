// §2.2b pg-freeze is registered again, reading the continuous watcher's write
// heartbeat (pg_freeze_heartbeat.go). These controls reach the public registry
// and the run loop's binding, never a stub of either.
package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The signal the registry makes.
func pgFreezeSignalForTest(t testing.TB) Signal {
	t.Helper()
	for _, signal := range NewSignals() {
		if signal.Key() == "pg-freeze" {
			return signal
		}
	}
	t.Fatal("pg-freeze is not registered")
	return nil
}

// The registered signal bound, as the run loop binds it, to a heartbeat that
// is not running: the caller writes its state.
func pgFreezeBoundForTest(t testing.TB, settings SignalSettings) (Signal, *pgFreezeHeartbeat) {
	t.Helper()
	monitor := NewWithSignals(settings, pgFreezeSignalForTest(t))
	monitor.openPgFreezeHeartbeat = func(context.Context) (pgFreezeHeartbeatSession, error) {
		return nil, errors.New("synthetic heartbeat has no session")
	}
	signals, heartbeat := monitor.preparePgFreezeHeartbeat(monitor.Signals())
	if heartbeat == nil || len(signals) != 1 {
		t.Fatal("the run loop did not bind pg-freeze to a write heartbeat")
	}
	return signals[0], heartbeat
}

// A heartbeat that answered every write since before the window, with the
// given freezes.
func pgFreezeCoveredForTest(heartbeat *pgFreezeHeartbeat, now time.Time, freezes ...pgFreezeHeartbeatFreeze) {
	heartbeat.stateLock.Lock()
	defer heartbeat.stateLock.Unlock()
	heartbeat.running = true
	heartbeat.coveredSince = now.Add(-16 * time.Minute)
	heartbeat.lastEnd = now.Add(-50 * time.Millisecond)
	heartbeat.inflightSince = time.Time{}
	heartbeat.freezes = freezes
	heartbeat.breaks = nil
}

// Runs the bound signal at now.
func pgFreezeRunBoundForTest(t testing.TB, signal Signal, settings SignalSettings, now time.Time) Alerts {
	t.Helper()
	settings.Now = func() time.Time { return now }
	alerts, err := signal.Run(context.Background(), settings)
	if err != nil {
		t.Fatalf("pg-freeze run failed: %v", err)
	}
	pgFreezeRequirePrivate(t, alerts)
	return alerts
}

// The registry runs pg-freeze at its 15-minute cadence again, a focused run can
// name it, and the run loop binds it to a heartbeat whose three-second freeze
// is WARN1 in a complete window.
func TestPgFreezeRegistryRunsTheWriteHeartbeat(t *testing.T) {
	signal := pgFreezeSignalForTest(t)
	if signal.Number() != "2.2b" || signal.ID() != "pg/freeze" || signal.Cadence() != 15*time.Minute {
		t.Fatalf("pg-freeze is %s %s every %s, want 2.2b pg/freeze every 15m", signal.Number(), signal.ID(), signal.Cadence())
	}
	if _, disabled := disabledSignalOf("pg-freeze"); disabled {
		t.Fatal("pg-freeze is still disabled")
	}
	for _, identifier := range []string{"pg-freeze", "2.2b", "pg/freeze"} {
		selected, err := IncludeSignals(NewSignals(), identifier)
		if err != nil || len(selected) != 1 || selected[0].Key() != "pg-freeze" {
			t.Fatalf("a focused run naming %q did not select pg-freeze: %v", identifier, err)
		}
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	settings := syntheticSettings(&syntheticSource{})
	bound, heartbeat := pgFreezeBoundForTest(t, settings)
	if bound.Number() != "2.2b" || bound.Key() != "pg-freeze" || bound.ID() != "pg/freeze" || bound.Cadence() != 15*time.Minute || !isStandingSignal(bound) {
		t.Fatal("binding the heartbeat changed the signal's identity or scheduling")
	}
	pgFreezeCoveredForTest(heartbeat, now, pgFreezeHeartbeatFreeze{ended: now.Add(-time.Minute), length: 3 * time.Second})
	alerts := pgFreezeRunBoundForTest(t, bound, settings, now)
	alert := requireAlertClass(t, alerts, "pg-freeze-clusters")
	if alert.Severity != SeverityWarn || alert.Sustain != 1 {
		t.Fatalf("a three-second freeze is %s sustain %d, want WARN sustain 1", alert.Severity, alert.Sustain)
	}
	if requireAlertClassCount(alerts, "pg-freeze-unobservable") != 0 {
		t.Fatal("a complete heartbeat window was reported unobservable")
	}
}

// The public text of every pg-freeze alert is fixed words and numbers: no
// session, SQL, row, host address or id.
func pgFreezeRequirePrivate(t testing.TB, alerts Alerts) {
	t.Helper()
	observed := regexp.MustCompile(`^(reason=[a-z-]+(,[a-z-]+)*|window_s=[0-9]+ freeze_threshold_s=[0-9.]+ freezes=[0-9]+ repeat_length_s=[0-9.]+ repeated=[0-9]+ unfinished=[0-9]+ max_length_s=[0-9.]+)$`)
	uuid := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	for _, alert := range alerts {
		if alert.SignalID != "pg/freeze" {
			continue
		}
		if !observed.MatchString(alert.Observed) {
			t.Fatalf("pg-freeze observed text is not fixed: %q", alert.Observed)
		}
		encoded, err := json.Marshal(alert)
		if err != nil {
			t.Fatal("cannot encode a pg-freeze alert")
		}
		for _, text := range []string{string(encoded), alert.Markdown(), alert.Identity()} {
			if uuid.MatchString(text) || strings.Contains(text, "@") || strings.Contains(text, "monitor_heartbeat_start") {
				t.Fatal("a pg-freeze alert exposed an id, an address or its SQL")
			}
		}
	}
}
