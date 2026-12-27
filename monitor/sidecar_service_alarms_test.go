package monitor

// SIGNALS.md §31.2's sidecar-service-alarm over the log tail: one line of an engine's or a job's alarm warns by itself,
// each kind apart, its alert naming the engine and the kind and nothing the line names. Every name is synthetic.

import (
	"slices"
	"strings"
	"testing"
)

// The alerts one window of service's log raises.
func sidecarServiceAlarmTestAlerts(t *testing.T, service string, lines ...string) []Alert {
	t.Helper()
	source := &syntheticSource{localFn: func(_ string, args ...string) (string, error) {
		if 1 < len(args) && args[0] == "ls" {
			return "repo names synthetic-" + service, nil
		}
		return strings.Join(lines, "\n") + "\n", nil
	}}
	alerts, err := NewLogErrorsSignal().Run(t.Context(), syntheticSettings(source))
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

func TestSidecarServiceAlarmWarnsFromItsFirstLine(t *testing.T) {
	const class = "sidecar-service-alarm"
	if kind, found := alertClassKinds[class]; !found || kind != incidentAlertClass {
		t.Fatalf("%s is classified %v, %t", class, kind, found)
	}
	envelope := func(service string, severity string, file string) string {
		return "[synthetic-private.example][" + service + "][g2][cid:abcdef123456][" + severity + "][2026-12-25T07:30:32.451126Z][" + file + "]"
	}
	const said = "repo 0123456789abcdef: place/ holds no placement"
	for _, c := range []struct {
		service string
		line    string
		frame   string
	}{
		{service: "evs", line: envelope("evs", "E", "place.go:474") + "[evs] alarm place_invalid: " + said, frame: "evs/place_invalid"},
		{service: "gkm", line: envelope("gkm", "E", "service.go:283") + "[gkm] alarm delegation_key_conflict: a forwarding Delegation's key object holds other bytes", frame: "gkm/delegation_key_conflict"},
		{service: "taskworker", line: "E1225 07:30:32.451126    8440 evs_budget_loop.go:143] [evs] alarm evacuate_stuck: 4 minute directories wait", frame: "evs/evacuate_stuck"},
		// a kind followed by a word, and an error that reads as a transport's
		{service: "evs", line: envelope("evs", "E", "read_streams.go:149") + "[evs] alarm read streams: repo 0123456789abcdef ref 01: i/o timeout", frame: "evs/read"},
	} {
		alerts := sidecarServiceAlarmTestAlerts(t, c.service, c.line)
		alert := requireAlertClass(t, alerts, class)
		if len(alerts) != 1 || alert.Severity != SeverityWarn || alert.Sustain != 1 || alert.Target != c.service || alert.Frame != c.frame {
			t.Errorf("%s: %+v", c.frame, alerts)
		}
		requireAlertOmits(t, alert, "synthetic-private.example", "abcdef123456", "0123456789abcdef")
	}

	// each kind is a fault of its own, and its repeats are one
	invalid := envelope("evs", "E", "place.go:474") + "[evs] alarm place_invalid: " + said
	alerts := sidecarServiceAlarmTestAlerts(t, "evs", invalid, strings.Replace(invalid, "0123456789abcdef", "fedcba9876543210", 1),
		envelope("evs", "E", "push_commit.go:426")+"[evs] alarm slot_mismatch: repo 01: a new slot of this statement's holds other bytes")
	frames := []string{}
	for _, alert := range alerts {
		if alert.Class == class {
			frames = append(frames, alert.Frame)
		}
	}
	slices.Sort(frames)
	if !slices.Equal(frames, []string{"evs/place_invalid", "evs/slot_mismatch"}) {
		t.Errorf("two kinds raised %q", frames)
	}

	// a quoted alarm, a warning, another service's line and a line without a kind are none
	for service, line := range map[string]string{
		"evs":        envelope("evs", "E", "place.go:474") + "a client sent [evs] alarm place_invalid: x",
		"gkm":        envelope("gkm", "W", "service.go:283") + "[gkm] alarm store_fault: x",
		"api":        envelope("api", "E", "place.go:474") + "[evs] alarm place_invalid: x",
		"taskworker": envelope("taskworker", "E", "evs_budget_loop.go:143") + "[evs] alarm : x",
	} {
		for _, alert := range sidecarServiceAlarmTestAlerts(t, service, line) {
			if alert.Class == class {
				t.Errorf("%s: %q raised %+v", service, line, alert)
			}
		}
	}
}

// The rota is not paged for one: §19.8 pages the classes its table lists.
func TestSidecarServiceAlarmPagesNobody(t *testing.T) {
	harness := newPagerHarness()
	notifier := NewPagerAlertNotifier(harness.settings())
	defer closePager(t, notifier)
	alerts := sidecarServiceAlarmTestAlerts(t, "evs", "E1225 07:30:32.451126    8440 place.go:474] [evs] alarm place_invalid: x")
	requireAlertClass(t, alerts, "sidecar-service-alarm")
	notifier.Handle(NewLogErrorsSignal(), SignalExecution{Alerts: alerts})
	flushPager(t, notifier)
	if attempts := harness.sink.Attempts(); len(attempts) != 0 {
		t.Errorf("a warning paged the rota: %+v", attempts)
	}
}
