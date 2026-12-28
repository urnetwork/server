package monitor

// SIGNALS.md §35.1. On fixture reads: each class fires while downgrade_grace reads on and the aggregate counts a late
// network, and clears when the count goes to zero or the mode goes back to warn or observe, in which mode Postgres is
// not read at all; a Postgres read that fails or answers a malformed row, or a sidecar.yml loader that fails, is blind.
// On Postgres (TestDowngradeGraceSignalStatementOnFakeClock, where the binary links MG2's network_quota_state, so
// under -tags sidecar_pending): the statement itself, with graces written as the pass writes them and the watcher's
// fake clock moved across each grace's lines, so each class fires at its line and clears when the grace moves on; and
// (TestDowngradeGraceSignalFollowsThePass) the pass itself, model.RunDowngradeGracePass in mode on, writing a lapse's
// and a chosen downgrade's graces on its own fake clock while the watcher reads them on its. The statement's clock is
// the watcher's, never the database's.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A runner that answers pg from a fixture and records the statements it was given; every other transport panics.
type downgradeGraceTestRunner struct {
	probeRunner
	rows       []pgRow
	err        error
	statements []string
}

func (self *downgradeGraceTestRunner) pg(ctx context.Context, sql string) ([]pgRow, error) {
	self.statements = append(self.statements, sql)
	return self.rows, self.err
}

// A runner whose pg runs the statement on the test database and answers each value as text, as psql does.
type downgradeGraceDbRunner struct {
	probeRunner
}

func (self *downgradeGraceDbRunner) pg(ctx context.Context, sql string) (rows []pgRow, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, sql)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				values, err := result.Values()
				server.Raise(err)
				row := pgRow{}
				for _, value := range values {
					if value == nil {
						row = append(row, "")
					} else {
						row = append(row, fmt.Sprint(value))
					}
				}
				rows = append(rows, row)
			}
		})
	})
	return
}

func downgradeGraceTestProbe(mode server.SidecarDowngradeGraceMode, modeErr error) *downgradeGraceProbe {
	probe := newDowngradeGraceProbe()
	probe.readMode = func() (server.SidecarDowngradeGraceMode, error) { return mode, modeErr }
	return probe
}

func downgradeGraceTestCheck(t testing.TB, probe *downgradeGraceProbe, runner probeRunner, now time.Time) []finding {
	t.Helper()
	env := &probeEnv{runner: runner, now: func() time.Time { return now }}
	findings, err := probe.check(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

// The raised classes, in the order the probe gives them.
func downgradeGraceRaised(findings []finding) []string {
	raised := []string{}
	for _, finding := range findings {
		if !finding.healthy {
			raised = append(raised, finding.class)
		}
	}
	return raised
}

func requireDowngradeGraceRaised(t testing.TB, findings []finding, classes ...string) {
	t.Helper()
	if got := strings.Join(downgradeGraceRaised(findings), ","); got != strings.Join(classes, ",") {
		t.Fatalf("raised %q, want %q (%+v)", got, strings.Join(classes, ","), findings)
	}
}

// The raised finding of class.
func downgradeGraceFinding(t testing.TB, findings []finding, class string) finding {
	t.Helper()
	for _, finding := range findings {
		if finding.class == class && !finding.healthy {
			return finding
		}
	}
	t.Fatalf("%s is not raised (%+v)", class, findings)
	return finding{}
}

// Each finding as "class target", a healthy one with " healthy" after it, in the order the probe gives them.
func downgradeGraceIdentities(findings []finding) string {
	identities := []string{}
	for _, finding := range findings {
		identity := finding.class + " " + finding.target
		if finding.healthy {
			identity += " healthy"
		}
		identities = append(identities, identity)
	}
	return strings.Join(identities, "; ")
}

const (
	downgradeGraceTestNetworkA = "00000000-0000-0000-0000-00000000000a"
	downgradeGraceTestNetworkB = "00000000-0000-0000-0000-00000000000b"
	downgradeGraceTestNetworkC = "00000000-0000-0000-0000-00000000000c"
)

// Every identity the probe reports when nothing is late: the mode read, the graces read, and no class holds.
const downgradeGraceTestQuietIdentities = "downgrade-grace-unobservable sidecar.yml healthy; " +
	"downgrade-grace-unobservable network_quota_state healthy; " +
	"downgrade-grace-deletion-late network_quota_state healthy; " +
	"downgrade-grace-warning-late network_quota_state healthy; " +
	"downgrade-grace-kind-unknown network_quota_state healthy"

func TestDowngradeGraceSignalFiresAndClearsWhileOn(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	probe := downgradeGraceTestProbe(server.SidecarDowngradeGraceOn, nil)
	runner := &downgradeGraceTestRunner{rows: []pgRow{{"0", "", "0", "0", "", "0", "0", "", "0", "5"}}}
	findings := downgradeGraceTestCheck(t, probe, runner, now)
	if got := downgradeGraceIdentities(findings); got != downgradeGraceTestQuietIdentities {
		t.Fatalf("findings %s", got)
	}
	if len(runner.statements) != 1 || !strings.Contains(runner.statements[0], "'2026-12-06 12:00:00'::timestamp") {
		t.Fatalf("statement not at the watcher's clock: %q", runner.statements)
	}

	// 2 a day and 2 h past their end, 1 a day and 30 min past its mark, 3 a day and 20 min past their fall
	runner.rows = []pgRow{{"2", downgradeGraceTestNetworkA, "93600", "1", downgradeGraceTestNetworkB, "88200", "3", downgradeGraceTestNetworkC, "87600", "9"}}
	now = now.Add(probe.cadence())
	findings = downgradeGraceTestCheck(t, probe, runner, now)
	requireDowngradeGraceRaised(t, findings, downgradeGraceClassDeletionLate, downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown)
	for class, want := range map[string]struct {
		observed string
		sustain  int
	}{
		downgradeGraceClassDeletionLate: {"2 of 9 graces past grace_end_time + 24h0m0s, the furthest 26h0m0s past its end, e.g. network " + downgradeGraceTestNetworkA, 2},
		downgradeGraceClassWarningLate:  {"1 of 9 graces owe a lead past its mark + 24h0m0s, the furthest 24h30m0s past its mark, e.g. network " + downgradeGraceTestNetworkB, 2},
		downgradeGraceClassKindUnknown:  {"3 of 9 graces with no kind 24h0m0s past the fall, the furthest 24h20m0s past its fall, e.g. network " + downgradeGraceTestNetworkC, 1},
	} {
		finding := downgradeGraceFinding(t, findings, class)
		if finding.probeId != downgradeGraceProbeId || finding.tier != tierWarn || finding.target != downgradeGraceTargetGraces ||
			finding.sustain != want.sustain || finding.observed != want.observed || finding.symptom == "" || finding.action == "" ||
			!strings.Contains(finding.playbook, "§35.1") || finding.isUnobservable() {
			t.Errorf("finding %+v", finding)
		}
	}
	if !strings.Contains(runner.statements[1], "'2026-12-06 12:05:00'::timestamp") {
		t.Fatalf("statement not at the watcher's clock: %q", runner.statements[1])
	}

	// one clears while another stands
	runner.rows = []pgRow{{"0", "", "0", "1", downgradeGraceTestNetworkB, "88500", "0", "", "0", "9"}}
	now = now.Add(probe.cadence())
	requireDowngradeGraceRaised(t, downgradeGraceTestCheck(t, probe, runner, now), downgradeGraceClassWarningLate)

	runner.rows = []pgRow{{"0", "", "0", "0", "", "0", "0", "", "0", "0"}}
	now = now.Add(probe.cadence())
	if got := downgradeGraceIdentities(downgradeGraceTestCheck(t, probe, runner, now)); got != downgradeGraceTestQuietIdentities {
		t.Fatalf("findings %s", got)
	}
}

// observe and warn warn nothing, and clear what on raised, without reading Postgres.
func TestDowngradeGraceSignalQuietUnlessOn(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	late := []pgRow{{"1", downgradeGraceTestNetworkA, "90000", "1", downgradeGraceTestNetworkA, "90000", "1", downgradeGraceTestNetworkA, "90000", "2"}}
	mode := server.SidecarDowngradeGraceOn
	probe := newDowngradeGraceProbe()
	probe.readMode = func() (server.SidecarDowngradeGraceMode, error) { return mode, nil }
	runner := &downgradeGraceTestRunner{rows: late}
	requireDowngradeGraceRaised(t, downgradeGraceTestCheck(t, probe, runner, now), downgradeGraceClassDeletionLate, downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown)
	for _, quiet := range []server.SidecarDowngradeGraceMode{server.SidecarDowngradeGraceWarn, server.SidecarDowngradeGraceObserve, server.SidecarDowngradeGraceMode("")} {
		mode = quiet
		now = now.Add(probe.cadence())
		read := len(runner.statements)
		findings := downgradeGraceTestCheck(t, probe, runner, now)
		if got := downgradeGraceIdentities(findings); got != downgradeGraceTestQuietIdentities || len(runner.statements) != read {
			t.Fatalf("%q: findings %s, statements %d", quiet, got, len(runner.statements)-read)
		}
	}
	// on again raises them again
	mode = server.SidecarDowngradeGraceOn
	requireDowngradeGraceRaised(t, downgradeGraceTestCheck(t, probe, runner, now.Add(probe.cadence())), downgradeGraceClassDeletionLate, downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown)
}

// A read that fails, or answers anything but the aggregate's one row, reports the graces unobservable and no class
// healthy, so it clears nothing; a mode that does not read reports that alone and reads no Postgres.
func TestDowngradeGraceSignalBlind(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	quiet := pgRow{"0", "", "0", "0", "", "0", "0", "", "0", "0"}
	for name, runner := range map[string]*downgradeGraceTestRunner{
		"error":          {err: errors.New("connection refused")},
		"no rows":        {rows: []pgRow{}},
		"columns":        {rows: []pgRow{{"0", "", "0", "0", "", "0", "0"}}},
		"two rows":       {rows: []pgRow{quiet, quiet}},
		"negative":       {rows: []pgRow{{"-1", "", "0", "0", "", "0", "0", "", "0", "0"}}},
		"not a count":    {rows: []pgRow{{"x", "", "0", "0", "", "0", "0", "", "0", "0"}}},
		"no total":       {rows: []pgRow{{"0", "", "0", "0", "", "0", "0", "", "0", ""}}},
		"not seconds":    {rows: []pgRow{{"1", downgradeGraceTestNetworkA, "1.5", "0", "", "0", "0", "", "0", "1"}}},
		"over the total": {rows: []pgRow{{"0", "", "0", "2", downgradeGraceTestNetworkA, "90000", "0", "", "0", "1"}}},
		"no network":     {rows: []pgRow{{"0", "", "0", "0", "", "0", "1", "", "90000", "1"}}},
		"not a network":  {rows: []pgRow{{"1", "a network", "90000", "0", "", "0", "0", "", "0", "1"}}},
		"stray network":  {rows: []pgRow{{"0", downgradeGraceTestNetworkA, "0", "0", "", "0", "0", "", "0", "1"}}},
		"stray seconds":  {rows: []pgRow{{"0", "", "0", "0", "", "90000", "0", "", "0", "1"}}},
	} {
		findings := downgradeGraceTestCheck(t, downgradeGraceTestProbe(server.SidecarDowngradeGraceOn, nil), runner, now)
		if got := downgradeGraceIdentities(findings); got != "downgrade-grace-unobservable sidecar.yml healthy; downgrade-grace-unobservable network_quota_state" || len(runner.statements) != 1 {
			t.Errorf("%s: findings %s, statements %d", name, got, len(runner.statements))
			continue
		}
		if blind := findings[1]; !blind.isUnobservable() || blind.sustain != 1 || blind.tier != tierWarn || blind.symptom == "" || blind.observed == "" {
			t.Errorf("%s: %+v", name, blind)
		}
	}
	runner := &downgradeGraceTestRunner{rows: []pgRow{quiet}}
	findings := downgradeGraceTestCheck(t, downgradeGraceTestProbe(server.SidecarDowngradeGraceObserve, errors.New("loader failed")), runner, now)
	if got := downgradeGraceIdentities(findings); got != "downgrade-grace-unobservable sidecar.yml" || !findings[0].isUnobservable() ||
		findings[0].sustain != 1 || findings[0].observed != "loader failed" || len(runner.statements) != 0 {
		t.Errorf("sidecar.yml: findings %s (%+v), statements %d", got, findings, len(runner.statements))
	}
}

// Every limit reaches the statement from the settings (QD-702), a limit that is none fails each run under on before
// Postgres is read, and a furthest network past any duration still reads.
func TestDowngradeGraceSignalStatementHoldsItsSettings(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 500000000, time.FixedZone("east", 2*60*60))
	settings := DefaultDowngradeGraceMonitorSettings()
	statement, err := downgradeGraceQuery(now, settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"extract(epoch FROM ('2026-12-06 10:00:00.5'::timestamp - q.grace_end_time)) AS past_end",
		"CASE WHEN q.grace_kind = 'chosen' THEN ARRAY[7,1]::int[]",
		"ELSE ARRAY[30,7,1]::int[] END",
		"b.pro = true AND",
		"b.start_time <= '2026-12-06 10:00:00.5'::timestamp AND",
		"'2026-12-06 10:00:00.5'::timestamp < b.end_time",
		") AS paid",
		"WHERE NOT paid",
		"past_end + 7776000 END AS past_fall",
		"86400 <= past_end AS deletion_late",
		"coalesce(86400 <= past_mark, false) AS warning_late",
		"coalesce(86400 <= past_fall, false) AS kind_unknown",
	} {
		if !strings.Contains(statement, part) {
			t.Errorf("default statement lacks %q", part)
		}
	}
	settings.DeletionLate = 2 * time.Hour
	settings.WarningLate = 3 * time.Hour
	settings.KindUnknownAfter = 4 * time.Hour
	settings.LapseGrace = 5 * time.Hour
	settings.LapseLeadDays = []int{60, 2}
	settings.ChosenLeadDays = []int{}
	statement, err = downgradeGraceQuery(now, settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"THEN ARRAY[]::int[]",
		"ELSE ARRAY[60,2]::int[] END",
		"past_end + 18000 END AS past_fall",
		"7200 <= past_end AS deletion_late",
		"coalesce(10800 <= past_mark, false) AS warning_late",
		"coalesce(14400 <= past_fall, false) AS kind_unknown",
	} {
		if !strings.Contains(statement, part) {
			t.Errorf("changed statement lacks %q", part)
		}
	}

	for name, change := range map[string]func(settings *DowngradeGraceMonitorSettings){
		"DeletionLate":     func(settings *DowngradeGraceMonitorSettings) { settings.DeletionLate = -time.Second },
		"WarningLate":      func(settings *DowngradeGraceMonitorSettings) { settings.WarningLate = -time.Second },
		"KindUnknownAfter": func(settings *DowngradeGraceMonitorSettings) { settings.KindUnknownAfter = -time.Second },
		"LapseGrace":       func(settings *DowngradeGraceMonitorSettings) { settings.LapseGrace = -time.Second },
		"LapseLeadDays":    func(settings *DowngradeGraceMonitorSettings) { settings.LapseLeadDays = []int{30, 0} },
		"ChosenLeadDays":   func(settings *DowngradeGraceMonitorSettings) { settings.ChosenLeadDays = []int{-7} },
	} {
		probe := downgradeGraceTestProbe(server.SidecarDowngradeGraceOn, nil)
		change(probe.settings)
		runner := &downgradeGraceTestRunner{rows: []pgRow{{"0", "", "0", "0", "", "0", "0", "", "0", "0"}}}
		env := &probeEnv{runner: runner, now: func() time.Time { return now }}
		if findings, err := probe.check(context.Background(), env); err == nil || len(findings) != 0 || len(runner.statements) != 0 {
			t.Errorf("%s: findings %+v, err %v, statements %d", name, findings, err, len(runner.statements))
		}
	}

	counts, err := parseDowngradeGraceCounts([]pgRow{{"1", downgradeGraceTestNetworkA, "9223372036854775807", "0", "", "0", "0", "", "0", "1"}})
	if err != nil || counts.deletionLate.count != 1 || counts.deletionLate.past <= 0 || counts.graceCount != 1 {
		t.Fatalf("counts %+v, %v", counts, err)
	}
}

// The mode is read through server's loader, as taskworker reads it for the pass: on only where the env's sidecar.yml
// says exactly on, and observe for warn's absence, a mode spelled otherwise, no downgrade_grace block, a file that does
// not parse and no file. Through that loader the probe reads Postgres under on alone.
func TestDowngradeGraceSignalReadsModeAsTaskworkerDoes(t *testing.T) {
	for _, c := range []struct {
		file string
		mode server.SidecarDowngradeGraceMode
	}{
		{file: "sidecar:\n  downgrade_grace: {mode: on}\n", mode: server.SidecarDowngradeGraceOn},
		{file: "sidecar:\n  downgrade_grace: {mode: \"on\"}\n", mode: server.SidecarDowngradeGraceOn},
		{file: "sidecar:\n  downgrade_grace: {mode: warn}\n", mode: server.SidecarDowngradeGraceWarn},
		{file: "sidecar:\n  downgrade_grace: {mode: observe}\n", mode: server.SidecarDowngradeGraceObserve},
		{file: "sidecar:\n  downgrade_grace: {mode: ON}\n", mode: server.SidecarDowngradeGraceObserve},
		{file: "sidecar:\n  downgrade_grace: {}\n", mode: server.SidecarDowngradeGraceObserve},
		{file: "sidecar:\n  evs: {enabled: true}\n", mode: server.SidecarDowngradeGraceObserve},
		{file: "sidecar: [\n", mode: server.SidecarDowngradeGraceObserve},
		{file: "", mode: server.SidecarDowngradeGraceObserve},
	} {
		pop := server.Testing_PushSidecarConfig(c.file)
		mode, err := readSidecarDowngradeGraceMode()
		pop()
		if err != nil || mode != c.mode {
			t.Errorf("%q: mode %q, %v; want %q", c.file, mode, err, c.mode)
		}
	}

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	late := []pgRow{{"1", downgradeGraceTestNetworkA, "90000", "0", "", "0", "0", "", "0", "1"}}
	probe := newDowngradeGraceProbe()
	runner := &downgradeGraceTestRunner{rows: late}
	for _, c := range []struct {
		file   string
		raised []string
		reads  int
	}{
		{file: "sidecar:\n  downgrade_grace: {mode: warn}\n", reads: 0},
		{file: "sidecar:\n  downgrade_grace: {mode: on}\n", raised: []string{downgradeGraceClassDeletionLate}, reads: 1},
		{file: "sidecar:\n  downgrade_grace: {mode: observe}\n", reads: 1},
		{file: "sidecar:\n  push: {enabled: true}\n", reads: 1},
	} {
		pop := server.Testing_PushSidecarConfig(c.file)
		findings := downgradeGraceTestCheck(t, probe, runner, now)
		pop()
		requireDowngradeGraceRaised(t, findings, c.raised...)
		if len(runner.statements) != c.reads {
			t.Fatalf("%q: %d statements, want %d", c.file, len(runner.statements), c.reads)
		}
	}
}

func TestDowngradeGraceSignalRegisteredAndClassified(t *testing.T) {
	found := 0
	for _, signal := range NewSignals() {
		if signal.Key() != "downgrade-grace" {
			continue
		}
		found += 1
		if signal.Number() != "35.1" || signal.ID() != downgradeGraceProbeId || signal.Cadence() != 5*time.Minute {
			t.Fatalf("downgrade-grace registered as §%s %s every %s", signal.Number(), signal.ID(), signal.Cadence())
		}
	}
	if found != 1 {
		t.Fatalf("downgrade-grace is in the signal list %d times", found)
	}
	if probe := newDowngradeGraceProbe(); probe.tier() != tierWarn {
		t.Errorf("tier %s", probe.tier())
	}
	catalogBytes, err := os.ReadFile("SIGNALS.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(catalogBytes), "\n### 35.1 ")
	if !ok {
		t.Fatal("SIGNALS.md has no §35.1")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, class := range []string{downgradeGraceClassDeletionLate, downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown} {
		if kind, ok := alertClassKinds[class]; !ok || kind != incidentAlertClass {
			t.Errorf("%s: %v %v", class, kind, ok)
		}
		if !strings.Contains(section, "- `"+class+"` **WARN**") {
			t.Errorf("SIGNALS.md §35.1 does not list %s as a warn", class)
		}
	}
	if !isVisibilityAlertClass(downgradeGraceClassUnobservable) {
		t.Errorf("%s is not a visibility class", downgradeGraceClassUnobservable)
	}
	if !strings.Contains(section, "- `"+downgradeGraceClassUnobservable+"` (visibility)") {
		t.Errorf("SIGNALS.md §35.1 does not list %s", downgradeGraceClassUnobservable)
	}
	// the watcher's leads, day and lapse are the pass's own
	settings, pass := DefaultDowngradeGraceMonitorSettings(), model.DefaultDowngradeGraceSettings()
	if fmt.Sprint(settings.LapseLeadDays) != fmt.Sprint(pass.LapseLeadDays) || fmt.Sprint(settings.ChosenLeadDays) != fmt.Sprint(pass.ChosenLeadDays) ||
		settings.KindUnknownAfter != pass.KindReadMax || settings.LapseGrace != model.GetNetworkDowngradeGraceSettings().LapseGrace {
		t.Errorf("settings %+v, pass %+v", settings, pass)
	}
}

// The statement against Postgres: graces written as the pass writes them, a lapse through its whole grace, a chosen
// downgrade and one the pass never reaches, with the watcher's fake clock moved across each line.
func TestDowngradeGraceSignalStatementOnFakeClock(t *testing.T) {
	if !server.SidecarMg2Linked() {
		t.Skip("network_quota_state is MG2's, which this binary does not link: run with -tags sidecar_pending")
	}
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		probe := downgradeGraceTestProbe(server.SidecarDowngradeGraceOn, nil)
		settings := probe.settings
		day := 24 * time.Hour
		check := func(now time.Time, classes ...string) []finding {
			t.Helper()
			findings := downgradeGraceTestCheck(t, probe, &downgradeGraceDbRunner{}, now)
			if raised, want := fmt.Sprint(downgradeGraceRaised(findings)), fmt.Sprint(append([]string{}, classes...)); raised != want {
				t.Fatalf("at %s raised %s, want %s (%+v)", now.Format(time.RFC3339), raised, want, findings)
			}
			return findings
		}
		observed := func(findings []finding, class string, want string) {
			t.Helper()
			if finding := downgradeGraceFinding(t, findings, class); finding.observed != want {
				t.Fatalf("%s observed %q, want %q", class, finding.observed, want)
			}
		}
		clearGrace := `UPDATE network_quota_state SET grace_kind = NULL, grace_end_time = NULL, grace_warned_lead_days = NULL, grace_warned_time = NULL WHERE network_id = $1`

		// no grace at all, and a row outside a grace
		fall := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		exec(`INSERT INTO network_quota_state (network_id, stored_byte_count) VALUES ($1, 4096)`, server.NewId())
		check(fall.Add(1000 * day))

		// a lapse: its grace starts with the lapse's end and no kind
		lapseId := server.NewId()
		end := fall.Add(settings.LapseGrace)
		exec(`INSERT INTO network_quota_state (network_id, stored_byte_count, grace_end_time) VALUES ($1, 4096, $2)`, lapseId, end)
		lapse := "e.g. network " + lapseId.String()

		// the kind unset: quiet for the day the pass reads the market, then kind-unknown at one read until the pass sets
		// a lapse
		check(fall)
		check(fall.Add(day - time.Second))
		findings := check(fall.Add(day), downgradeGraceClassKindUnknown)
		observed(findings, downgradeGraceClassKindUnknown, "1 of 1 graces with no kind 24h0m0s past the fall, the furthest 24h0m0s past its fall, "+lapse)
		if finding := downgradeGraceFinding(t, findings, downgradeGraceClassKindUnknown); finding.sustain != 1 {
			t.Fatalf("finding %+v", finding)
		}
		findings = check(fall.Add(day+40*time.Minute), downgradeGraceClassKindUnknown)
		observed(findings, downgradeGraceClassKindUnknown, "1 of 1 graces with no kind 24h0m0s past the fall, the furthest 24h40m0s past its fall, "+lapse)
		exec(`UPDATE network_quota_state SET grace_kind = $2 WHERE network_id = $1`, lapseId, model.NetworkDowngradeGraceKindLapse)
		check(fall.Add(day + 40*time.Minute))

		// the 30-day lead is owed from end - 30 days: late a day past it, cleared once sent
		mark := end.Add(-30 * day)
		check(mark)
		check(mark.Add(day - time.Second))
		findings = check(mark.Add(day), downgradeGraceClassWarningLate)
		observed(findings, downgradeGraceClassWarningLate, "1 of 1 graces owe a lead past its mark + 24h0m0s, the furthest 24h0m0s past its mark, "+lapse)
		if finding := downgradeGraceFinding(t, findings, downgradeGraceClassWarningLate); finding.sustain != 2 {
			t.Fatalf("finding %+v", finding)
		}
		// the pass sends a first warning that late and moves the end to its send time plus its lead
		sent := mark.Add(day + time.Hour)
		end = sent.Add(30 * day)
		exec(`UPDATE network_quota_state SET grace_warned_lead_days = 30, grace_warned_time = $2, grace_end_time = $3 WHERE network_id = $1`, lapseId, sent, end)
		check(sent)
		// then the 7-day lead, from the moved end
		check(end.Add(-6*day - time.Second))
		findings = check(end.Add(-4*day), downgradeGraceClassWarningLate)
		observed(findings, downgradeGraceClassWarningLate, "1 of 1 graces owe a lead past its mark + 24h0m0s, the furthest 72h0m0s past its mark, "+lapse)
		exec(`UPDATE network_quota_state SET grace_warned_lead_days = 7 WHERE network_id = $1`, lapseId)
		check(end.Add(-4 * day))
		// and the 1-day lead, whose day past its mark is the end itself
		check(end.Add(-time.Second))
		check(end, downgradeGraceClassWarningLate)
		exec(`UPDATE network_quota_state SET grace_warned_lead_days = 1 WHERE network_id = $1`, lapseId)
		check(end)

		// the end: quiet for a day, then deletion-late while the grace stands
		check(end.Add(day - time.Second))
		late := end.Add(day + 90*time.Minute)
		findings = check(late, downgradeGraceClassDeletionLate)
		observed(findings, downgradeGraceClassDeletionLate, "1 of 1 graces past grace_end_time + 24h0m0s, the furthest 25h30m0s past its end, "+lapse)
		if finding := downgradeGraceFinding(t, findings, downgradeGraceClassDeletionLate); finding.sustain != 2 {
			t.Fatalf("finding %+v", finding)
		}
		// a payment takes the network out at once, before the pass clears its grace: a pro balance in window at the
		// watcher's clock, and neither one not yet started nor one that ended
		exec(`
			INSERT INTO transfer_balance (balance_id, network_id, start_time, end_time, start_balance_byte_count, net_revenue_nano_cents, balance_byte_count, pro)
			VALUES ($1, $2, $3, $4, 0, 0, 0, true)
		`, server.NewId(), lapseId, late, late.Add(day))
		check(late.Add(-time.Second), downgradeGraceClassDeletionLate)
		check(late)
		check(late.Add(day - time.Second))
		check(late.Add(day), downgradeGraceClassDeletionLate)
		// a balance that is not pro takes no network out
		exec(`
			INSERT INTO transfer_balance (balance_id, network_id, start_time, end_time, start_balance_byte_count, net_revenue_nano_cents, balance_byte_count, pro)
			VALUES ($1, $2, $3, $4, 0, 0, 0, false)
		`, server.NewId(), lapseId, late, late.Add(1000*day))
		check(late.Add(day), downgradeGraceClassDeletionLate)
		// the deletion, or the pass at a payment, clears the grace
		exec(clearGrace, lapseId)
		check(late.Add(day))

		// a chosen downgrade owes 7 and 1 days, never 30
		chosenId := server.NewId()
		chosenEnd := fall.Add(30 * day)
		exec(`INSERT INTO network_quota_state (network_id, grace_kind, grace_end_time) VALUES ($1, $2, $3)`, chosenId, model.NetworkDowngradeGraceKindChosen, chosenEnd)
		check(chosenEnd.Add(-6*day - time.Second))
		check(chosenEnd.Add(-6*day), downgradeGraceClassWarningLate)
		exec(`UPDATE network_quota_state SET grace_warned_lead_days = 7 WHERE network_id = $1`, chosenId)
		check(chosenEnd.Add(-time.Second))
		check(chosenEnd, downgradeGraceClassWarningLate)

		// with a grace the pass never reaches beside it, each class counts its own networks of the two graces: the
		// unreached grace's kind is unset, and reads as a lapse whose 30-day lead is not yet a day late
		stuckId := server.NewId()
		stuckEnd := chosenEnd.Add(settings.LapseGrace - 2*day)
		exec(`INSERT INTO network_quota_state (network_id, grace_end_time) VALUES ($1, $2)`, stuckId, stuckEnd)
		findings = check(chosenEnd.Add(2*day), downgradeGraceClassDeletionLate, downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown)
		observed(findings, downgradeGraceClassDeletionLate, "1 of 2 graces past grace_end_time + 24h0m0s, the furthest 48h0m0s past its end, e.g. network "+chosenId.String())
		observed(findings, downgradeGraceClassWarningLate, "1 of 2 graces owe a lead past its mark + 24h0m0s, the furthest 72h0m0s past its mark, e.g. network "+chosenId.String())
		observed(findings, downgradeGraceClassKindUnknown, "1 of 2 graces with no kind 24h0m0s past the fall, the furthest 96h0m0s past its fall, e.g. network "+stuckId.String())

		// a payment clears a grace whatever it owed
		exec(clearGrace, chosenId)
		check(chosenEnd.Add(2*day), downgradeGraceClassKindUnknown)
		// a grace whose kind stays unset still owes a lapse's warnings: its 30-day lead is late a day past its mark
		stuckMark := stuckEnd.Add(-30 * day)
		check(stuckMark.Add(day-time.Second), downgradeGraceClassKindUnknown)
		findings = check(stuckMark.Add(day), downgradeGraceClassWarningLate, downgradeGraceClassKindUnknown)
		observed(findings, downgradeGraceClassWarningLate, "1 of 1 graces owe a lead past its mark + 24h0m0s, the furthest 24h0m0s past its mark, e.g. network "+stuckId.String())
		exec(clearGrace, stuckId)
		check(stuckMark.Add(day))
	})
}

// The pass and the watcher together: the pass (model.RunDowngradeGracePass, in mode on) writes each grace at its fake
// clock and the watcher reads it at its own, so each class fires on what the pass leaves and clears on what the pass
// then writes, for a lapse whose market never says why and for a chosen downgrade, each a network that keeps a hosted
// log, a network_acl_head row, since the pass takes no other (§19.4). The pass reads the tier and the fall at the real
// clock, so each fall is an hour before real now and both fake clocks move ahead of it. Each person moved the log home
// long before, since no grace runs for a log that is still only here (owner decision 1188). The deletion is refused, as
// taskworker's deps refuse it until storage-grace-delete's job exists, so a grace stands past its end. A payment ends
// the grace in its own transaction, so the watcher clears at once and the pass after it has nothing to clear.
func TestDowngradeGraceSignalFollowsThePass(t *testing.T) {
	if !server.SidecarMg2Linked() {
		t.Skip("network_quota_state is MG2's, which this binary does not link: run with -tags sidecar_pending")
	}
	testEnv := server.DefaultTestEnv()
	testEnv.RerunCount = 0
	testEnv.Run(t, func(t testing.TB) {
		ctx := context.Background()
		day := 24 * time.Hour
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		// each network's own store has proven that it holds everything, without which no grace starts (owner decision 1585)
		defer model.Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) { return time.Time{}, true, nil })()
		addProBalance := func(networkId server.Id, start time.Time, end time.Time) {
			model.AddTransferBalance(ctx, &model.TransferBalance{
				NetworkId:             networkId,
				StartTime:             start,
				EndTime:               end,
				StartBalanceByteCount: model.Tib,
				BalanceByteCount:      model.Tib,
				NetRevenue:            model.UsdToNanoCents(5),
				Pro:                   true,
			})
		}
		// a network with a sign-in address that fell from Pro an hour ago and keeps a hosted log, a network_acl_head
		// row, which is what the pass takes (§19.4), and hosted bytes
		fallenNetwork := func() (server.Id, time.Time) {
			t.Helper()
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("grace%s", networkId), server.NewId())
			realNow := server.NowUtc()
			addProBalance(networkId, realNow.Add(-time.Hour).AddDate(0, -1, 0), realNow.Add(-time.Hour))
			chain := sha256.Sum256(append([]byte("hosted log "), networkId.Bytes()...))
			if advanced, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false); err != nil || !advanced {
				t.Fatalf("the network's hosted log: advanced %t, %v", advanced, err)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, realNow.AddDate(-1, 0, 0))
			})
			if err := model.SetNetworkStoredByteCount(ctx, networkId, 4096); err != nil {
				t.Fatal(err)
			}
			fall, _, fell := model.NetworkDowngradeTime(ctx, networkId)
			if !fell {
				t.Fatal("the network did not fall")
			}
			return networkId, fall
		}

		passSettings := model.DefaultDowngradeGraceSettings()
		reason := model.DowngradeGraceEndReasonUnknown
		deps := &model.DowngradeGraceDeps{
			ReadEndReason: func(ctx context.Context, networkId server.Id) (string, error) {
				return reason, nil
			},
			Mode: func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceOn },
			QueueDelete: func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *model.NetworkDowngradeGrace) error {
				return model.ErrDowngradeGraceDeleteUnavailable
			},
		}
		// one run of the pass at now, which looks at the one network falling: its started, kind, warned, moved, queued
		// and cleared counts
		pass := func(now time.Time, want [6]int) {
			t.Helper()
			result, err := model.RunDowngradeGracePass(ctx, now, nil, passSettings, deps)
			if err != nil {
				t.Fatal(err)
			}
			got := [6]int{result.StartedCount, result.KindCount, result.WarnedCount, result.MovedCount, result.QueuedCount, result.ClearedCount}
			if result.LookedCount != 1 || got != want {
				t.Fatalf("the pass at %s: %+v, want started, kind, warned, moved, queued and cleared %v", now.Format(time.RFC3339), result, want)
			}
		}
		probe := downgradeGraceTestProbe(server.SidecarDowngradeGraceOn, nil)
		check := func(now time.Time, classes ...string) {
			t.Helper()
			findings := downgradeGraceTestCheck(t, probe, &downgradeGraceDbRunner{}, now)
			if raised, want := fmt.Sprint(downgradeGraceRaised(findings)), fmt.Sprint(append([]string{}, classes...)); raised != want {
				t.Fatalf("at %s raised %s, want %s (%+v)", now.Format(time.RFC3339), raised, want, findings)
			}
		}

		// a lapse whose market never says why
		lapseId, fall := fallenNetwork()
		// the pass starts the grace with no kind, and the watcher is quiet through the day the pass asks the market
		pass(server.NowUtc(), [6]int{1, 0, 0, 0, 0, 0})
		check(server.NowUtc())
		check(fall.Add(passSettings.KindReadMax - time.Second))
		// no reason in the day: kind-unknown from the day's end until the pass's next run sets a lapse
		check(fall.Add(passSettings.KindReadMax), downgradeGraceClassKindUnknown)
		check(fall.Add(passSettings.KindReadMax+59*time.Minute), downgradeGraceClassKindUnknown)
		pass(fall.Add(passSettings.KindReadMax+time.Hour), [6]int{0, 1, 0, 0, 0, 0})
		check(fall.Add(passSettings.KindReadMax + time.Hour))

		// the pass does not run across the 30-day mark: warning-late a day past it, until the pass sends the warning
		// late and moves the end to give it its 30 days
		end := fall.Add(probe.settings.LapseGrace)
		mark := end.Add(-30 * day)
		check(mark.Add(day - time.Second))
		check(mark.Add(day), downgradeGraceClassWarningLate)
		sent := mark.Add(day + time.Hour)
		pass(sent, [6]int{0, 0, 1, 1, 0, 0})
		check(sent)
		end = sent.Add(30 * day)
		// the later leads go at their marks, so nothing is late through the end and the day after it
		check(end.Add(-7 * day))
		pass(end.Add(-7*day), [6]int{0, 0, 1, 0, 0, 0})
		pass(end.Add(-day), [6]int{0, 0, 1, 0, 0, 0})
		check(end)
		// at the end nothing queues the deletion, so the grace stands: deletion-late a day past the end
		pass(end.Add(time.Hour), [6]int{0, 0, 0, 0, 0, 0})
		check(end.Add(day - time.Second))
		check(end.Add(day), downgradeGraceClassDeletionLate)
		// the network pays: the payment's own transaction ends the grace (every writer of a Pro balance clears it at its
		// commit, owner decision of 2026-12-08), so the network is out of every row at once
		addProBalance(lapseId, server.NowUtc().Add(-time.Minute), end.Add(400*day))
		if grace, err := model.GetNetworkDowngradeGrace(ctx, lapseId); err != nil || grace != nil {
			t.Fatalf("the grace after the payment: %+v, %v", grace, err)
		}
		check(end.Add(day))
		// the network is on Pro, whose store is its own, and still has the rest of its old
		// storage here: the pass opens the plan-change window,
		// 90 days of its own with the kind known at its start (QD-1933), and clears no grace of the lapse
		pass(end.Add(day), [6]int{1, 1, 0, 0, 0, 0})
		check(end.Add(day))
		check(end.Add(day + passSettings.KindReadMax))
		// no hosted bytes alone end no window, since the list of its devices and repos is still here. A compute plan,
		// whose storage is here, does: the pass ends the window and has nothing left to look at
		if err := model.SetNetworkStoredByteCount(ctx, lapseId, 0); err != nil {
			t.Fatal(err)
		}
		pass(end.Add(36*time.Hour), [6]int{0, 0, 0, 0, 0, 0})
		model.Testing_SetNetworkComputePlan(ctx, lapseId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, server.NowUtc().Add(-time.Minute))
		pass(end.Add(2*day), [6]int{0, 0, 0, 0, 0, 1})
		if result, err := model.RunDowngradeGracePass(ctx, end.Add(3*day), nil, passSettings, deps); err != nil || result.LookedCount != 0 {
			t.Fatalf("the pass after the store moved down: %+v, %v, want no network looked at", result, err)
		}
		check(end.Add(3 * day))

		// a chosen downgrade: the market's reason within the day sets the kind and the fall plus 30 days at the start,
		// so no kind is ever unknown, and the leads owed are 7 and 1 days
		reason = model.DowngradeGraceEndReasonCustomerCancel
		_, fall = fallenNetwork()
		pass(server.NowUtc(), [6]int{1, 1, 0, 1, 0, 0})
		check(fall.Add(passSettings.KindReadMax + time.Hour))
		end = fall.Add(model.DefaultNetworkDowngradeGraceSettings().ChosenGrace)
		mark = end.Add(-7 * day)
		check(mark.Add(day - time.Second))
		check(mark.Add(day), downgradeGraceClassWarningLate)
		// sent late, the first lead moves the end to give it its 7 days
		sent = mark.Add(day + time.Hour)
		pass(sent, [6]int{0, 0, 1, 1, 0, 0})
		check(sent)
		end = sent.Add(7 * day)
		pass(end.Add(-day), [6]int{0, 0, 1, 0, 0, 0})
		check(end)
		pass(end.Add(time.Hour), [6]int{0, 0, 0, 0, 0, 0})
		check(end.Add(day - time.Second))
		check(end.Add(day), downgradeGraceClassDeletionLate)
	})
}
