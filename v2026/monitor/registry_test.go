package monitor

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var signalKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
var catalogProbePattern = regexp.MustCompile("(?m)^Probe: `([a-z][a-z0-9]*(?:-[a-z0-9]+)*)`$")

func TestRegisteredSignalsFollowNamedFileConvention(t *testing.T) {
	catalogBytes, err := os.ReadFile("SIGNALS.md")
	if err != nil {
		t.Fatal(err)
	}
	catalog := string(catalogBytes)
	seenNumbers := map[string]bool{}
	seenKeys := map[string]bool{}
	for _, signal := range NewSignals() {
		if seenNumbers[signal.Number()] {
			t.Fatalf("signal number %s registered twice", signal.Number())
		}
		seenNumbers[signal.Number()] = true
		if !signalKeyPattern.MatchString(signal.Key()) {
			t.Fatalf("signal %s has invalid short key %q", signal.Number(), signal.Key())
		}
		if seenKeys[signal.Key()] {
			t.Fatalf("signal key %s registered twice", signal.Key())
		}
		seenKeys[signal.Key()] = true
		if signal.ID() == "" || signal.Name() == "" || signal.Cadence() <= 0 {
			t.Fatalf("incomplete signal registration: number=%q key=%q id=%q name=%q cadence=%s",
				signal.Number(), signal.Key(), signal.ID(), signal.Name(), signal.Cadence())
		}

		stem := "signal_" + strings.ReplaceAll(signal.Key(), "-", "_")
		for _, path := range []string{stem + ".go", stem + "_test.go"} {
			if _, err := os.Stat(path); err != nil {
				t.Errorf("registered SIGNALS.md §%s (%s) must have %s: %v", signal.Number(), signal.Key(), path, err)
			}
		}
		source, err := os.ReadFile(stem + ".go")
		if err == nil && !strings.Contains(string(source), "SIGNALS.md §"+signal.Number()) {
			t.Errorf("%s.go must link back to SIGNALS.md §%s in a comment", stem, signal.Number())
		}

		heading := "### " + signal.Number() + " "
		start := strings.Index(catalog, heading)
		if start < 0 {
			t.Errorf("SIGNALS.md has no heading for registered §%s", signal.Number())
			continue
		}
		section := catalog[start:]
		if next := strings.Index(section[1:], "\n### "); next >= 0 {
			section = section[:next+1]
		}
		if !strings.Contains(section, "Probe: `"+signal.Key()+"`") {
			t.Errorf("SIGNALS.md §%s must declare Probe: `%s`", signal.Number(), signal.Key())
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "signal_") || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		key := strings.TrimSuffix(strings.TrimPrefix(name, "signal_"), ".go")
		key = strings.ReplaceAll(key, "_", "-")
		if _, disabled := disabledSignalOf(key); !seenKeys[key] && !disabled {
			t.Errorf("%s has semantic key %q but is not registered by NewSignals", name, key)
		}
	}
	for _, match := range catalogProbePattern.FindAllStringSubmatch(catalog, -1) {
		if !seenKeys[match[1]] {
			t.Errorf("SIGNALS.md declares Probe: `%s` but NewSignals does not register it", match[1])
		}
	}
}

// A disabled signal is not run, says why when a focused run names it, and its
// catalog section declares no probe but states that it is disabled. §2.4e
// pg-autovacuum-cancel reads PostgreSQL's jsonlog destination, which no
// configuration writes, so it would only ever report itself unobservable.
func TestDisabledSignalsAreNotRunAndSayWhy(t *testing.T) {
	catalogBytes, err := os.ReadFile("SIGNALS.md")
	if err != nil {
		t.Fatal(err)
	}
	catalog := string(catalogBytes)
	signals := NewSignals()
	for _, disabled := range disabledSignals {
		for _, signal := range signals {
			if signal.Key() == disabled.key || signal.Number() == disabled.number || signal.ID() == disabled.id {
				t.Errorf("disabled §%s (%s) is registered", disabled.number, disabled.key)
			}
		}
		for _, identifier := range []string{disabled.key, disabled.number, disabled.id} {
			_, err := IncludeSignals(signals, identifier)
			if err == nil || !strings.Contains(err.Error(), "is disabled: "+disabled.reason) {
				t.Errorf("including %q = %v, want the reason it is disabled", identifier, err)
			}
			if _, err := ExcludeSignals(signals, identifier); err != nil {
				t.Errorf("excluding disabled %q = %v, want it accepted", identifier, err)
			}
		}

		heading := "### " + disabled.number + " "
		start := strings.Index(catalog, heading)
		if start < 0 {
			t.Errorf("SIGNALS.md has no heading for disabled §%s", disabled.number)
			continue
		}
		section := catalog[start:]
		if next := strings.Index(section[1:], "\n### "); next >= 0 {
			section = section[:next+1]
		}
		if catalogProbePattern.MatchString(section) {
			t.Errorf("SIGNALS.md §%s declares a probe, but it is disabled", disabled.number)
		}
		if !strings.Contains(section, "Disabled: `"+disabled.key+"`") {
			t.Errorf("SIGNALS.md §%s does not say Disabled: `%s`", disabled.number, disabled.key)
		}
	}
}

func TestMonitorRunPreservesProbeFailureAsVisibilityAlert(t *testing.T) {
	source := &syntheticSource{postgresFn: func(string) ([]Row, error) {
		return nil, errors.New("synthetic pg unavailable")
	}}
	monitor := NewWithSignals(syntheticSettings(source), NewContractRateSignal())
	alerts, err := monitor.Run(context.Background())
	if err == nil {
		t.Fatal("Run error = nil")
	}
	requireAlertClass(t, alerts, "cannot-observe")
}

func TestVisibilityAlertClassifiesSSHAdmissionResetAtTheHostBoundary(t *testing.T) {
	settings := syntheticSettings(&syntheticSource{})
	alert := visibilityAlert(
		settings,
		NewMigrationsSignal(),
		errors.New("synthetic-edge-a: exit status 255: kex_exchange_identification: read: Connection reset by peer\nConnection reset by 192.0.2.22 port 22"),
	)
	if alert.Class != "ssh-admission-reset" {
		t.Fatalf("class = %q, want ssh-admission-reset", alert.Class)
	}
	if alert.Target != "synthetic-edge-a" {
		t.Fatalf("target = %q, want synthetic-edge-a", alert.Target)
	}
	for name, value := range map[string]string{
		"mechanism": alert.Mechanism,
		"action":    alert.Action,
		"verify":    alert.Verify,
	} {
		if !strings.Contains(value, "MaxStartups") {
			t.Errorf("%s does not preserve the MaxStartups discriminator: %q", name, value)
		}
	}
	if !strings.Contains(alert.Action, "Do not blame PostgreSQL") {
		t.Fatalf("action does not prevent false database attribution: %q", alert.Action)
	}
	if !strings.Contains(alert.Context, "failed_signal=migrations") {
		t.Fatalf("context does not retain the failed probe: %q", alert.Context)
	}
	if !strings.Contains(alert.Observed, "error_class=ssh-admission-reset") {
		t.Fatalf("observed values do not retain the fixed error class: %q", alert.Observed)
	}
	requireAlertOmits(t, alert, "192.0.2.22", "Connection reset by peer")
}

func TestVisibilityAlertKeepsRemoteCommandFailureGeneric(t *testing.T) {
	alert := visibilityAlert(
		syntheticSettings(&syntheticSource{}),
		NewMigrationsSignal(),
		errors.New("synthetic-edge-a: exit status 1: synthetic command failed"),
	)
	if alert.Class != "cannot-observe" {
		t.Fatalf("class = %q, want cannot-observe", alert.Class)
	}
	if !strings.Contains(alert.Markdown(), "error_class=observation-command-failed") {
		t.Fatalf("generic command failure lost its fixed class:\n%s", alert.Markdown())
	}
	requireAlertOmits(t, alert, "synthetic command failed")
}

func TestVisibilityAlertClassifiesHostileCommandFailureWithoutChangingIdentity(t *testing.T) {
	taskID := "01a05700-aaaa-bbbb-cccc-dddddddddddd"
	errorText := "synthetic-edge-a: exit status 1: provider supplied " + taskID +
		" address=192.0.2.45 pointer=0xdeadbeef goroutine synthetic.Stack"
	alert := visibilityAlert(
		syntheticSettings(&syntheticSource{}),
		NewTaskCanariesSignal(),
		errors.New(errorText),
	)
	if !strings.Contains(alert.Markdown(), "error_class=observation-command-failed") {
		t.Fatalf("visibility alert did not retain a fixed class:\n%s", alert.Markdown())
	}
	requireAlertOmits(t, alert, taskID, "192.0.2.45", "0xdeadbeef", "provider supplied", "synthetic.Stack")

	second := visibilityAlert(
		syntheticSettings(&syntheticSource{}),
		NewTaskCanariesSignal(),
		errors.New("synthetic-edge-b: exit status 1: unrelated hostile provider text"),
	)
	if alert.Identity() != second.Identity() {
		t.Fatalf("raw command text changed visibility identity: %q != %q", alert.Identity(), second.Identity())
	}
}

func TestMonitorSignalsReturnsCopy(t *testing.T) {
	monitor := New(SignalSettings{})
	first := monitor.Signals()
	want := len(first)
	first = first[:0]
	if got := len(monitor.Signals()); got != want {
		t.Fatalf("mutating returned slice changed registry: got %d, want %d", got, want)
	}
}

type selectionSignal struct {
	number string
	key    string
	id     string
}

func (s selectionSignal) Number() string         { return s.number }
func (s selectionSignal) Key() string            { return s.key }
func (s selectionSignal) ID() string             { return s.id }
func (s selectionSignal) Name() string           { return s.key }
func (s selectionSignal) Cadence() time.Duration { return time.Minute }
func (s selectionSignal) Run(context.Context, SignalSettings) (Alerts, error) {
	return nil, nil
}

func TestIncludeSignalsSelectsIdentifierFormsInRegistryOrder(t *testing.T) {
	signals := []Signal{
		selectionSignal{number: "1.1", key: "alpha", id: "probe/alpha"},
		selectionSignal{number: "1.2", key: "beta", id: "probe/beta"},
		selectionSignal{number: "1.3", key: "gamma", id: "probe/gamma"},
	}
	selected, err := IncludeSignals(signals, "probe/gamma", "1.1", "beta", "probe/gamma")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 3 || selected[0].Key() != "alpha" || selected[1].Key() != "beta" || selected[2].Key() != "gamma" {
		t.Fatalf("selected keys = %v, want [alpha beta gamma]", signalKeys(selected))
	}
}

func TestIncludeSignalsFailsClosed(t *testing.T) {
	signals := []Signal{
		selectionSignal{number: "1.1", key: "alpha", id: "probe/alpha"},
		selectionSignal{number: "1.2", key: "beta", id: "probe/beta"},
	}
	tests := []struct {
		name        string
		signals     []Signal
		identifiers []string
		wantError   string
	}{
		{name: "empty", signals: signals, wantError: "at least one included signal is required"},
		{name: "unknown", signals: signals, identifiers: []string{"alpha", "missing"}, wantError: `included signal "missing" is not registered`},
		{
			name: "ambiguous",
			signals: []Signal{
				selectionSignal{number: "1.1", key: "shared", id: "probe/alpha"},
				selectionSignal{number: "1.2", key: "beta", id: "shared"},
			},
			identifiers: []string{"shared"},
			wantError:   `included signal "shared" matches multiple registered signals`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selected, err := IncludeSignals(test.signals, test.identifiers...)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("IncludeSignals error = %v, want %q", err, test.wantError)
			}
			if selected != nil {
				t.Fatalf("IncludeSignals returned partial selection %v on error", signalKeys(selected))
			}
		})
	}
}

func TestIncludeSignalsRejectsActualSharedProbeIDs(t *testing.T) {
	for _, identifier := range []string{
		"pg/task-lease-stranded",
		"redis/node-mem",
	} {
		t.Run(identifier, func(t *testing.T) {
			selected, err := IncludeSignals(NewSignals(), identifier)
			if err == nil || !strings.Contains(err.Error(), "matches multiple registered signals") {
				t.Fatalf("IncludeSignals(%q) error = %v, want actual-registry ambiguity", identifier, err)
			}
			if selected != nil {
				t.Fatalf("IncludeSignals(%q) returned partial selection %v", identifier, signalKeys(selected))
			}
		})
	}
}

func signalKeys(signals []Signal) []string {
	keys := make([]string, 0, len(signals))
	for _, signal := range signals {
		keys = append(keys, signal.Key())
	}
	return keys
}

func TestExcludeSignalsExcludesOnlyNamedSignal(t *testing.T) {
	all := NewSignals()
	selected, err := ExcludeSignals(all, "edge-ipv6")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != len(all)-1 {
		t.Fatalf("selected %d signals from %d, want exactly one exclusion", len(selected), len(all))
	}
	for _, signal := range selected {
		if signal.Key() == "edge-ipv6" {
			t.Fatal("edge-ipv6 remained selected")
		}
	}
}

func TestExcludeSignalsRejectsUnknownIdentifier(t *testing.T) {
	if _, err := ExcludeSignals(NewSignals(), "not-a-signal"); err == nil {
		t.Fatal("unknown excluded signal was accepted")
	}
}
