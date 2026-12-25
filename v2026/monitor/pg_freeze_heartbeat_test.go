// The pg-freeze write heartbeat (pg_freeze_heartbeat.go): its settings, the
// sampler over scripted sessions, the stdio transport over local commands, the
// watcher's wiring, and the real session against the test database.
package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/urnetwork/server/v2026"
)

// Synthetic ids that a database or transport error could carry. None may
// reach the heartbeat's diagnostics.
const (
	pgFreezeHeartbeatTestUuid    = "00000000-0000-4000-8000-000000000001"
	pgFreezeHeartbeatTestEmail   = "person@example.com"
	pgFreezeHeartbeatTestAddress = "192.0.2.1"
)

// One scripted write: it returns the server's elapsed time or an error.
type pgFreezeHeartbeatTestStep func(ctx context.Context) (time.Duration, error)

func pgFreezeHeartbeatAnswer(elapsed time.Duration) pgFreezeHeartbeatTestStep {
	return func(context.Context) (time.Duration, error) { return elapsed, nil }
}

// Sessions whose writes follow one script across reconnects; past its end,
// every write answers at once.
type pgFreezeHeartbeatTestSessions struct {
	lock    sync.Mutex
	steps   []pgFreezeHeartbeatTestStep
	openErr error
	opens   int
	closes  int
	beats   int
	// a session closed twice
	doubleCloses int
}

func (self *pgFreezeHeartbeatTestSessions) open(ctx context.Context) (pgFreezeHeartbeatSession, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.opens += 1
	if self.openErr != nil {
		return nil, self.openErr
	}
	return &pgFreezeHeartbeatTestSession{sessions: self}, nil
}

func (self *pgFreezeHeartbeatTestSessions) counts() (opens, closes, beats int) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.opens, self.closes, self.beats
}

type pgFreezeHeartbeatTestSession struct {
	sessions *pgFreezeHeartbeatTestSessions
	closed   bool
}

func (self *pgFreezeHeartbeatTestSession) beat(ctx context.Context) (time.Duration, error) {
	self.sessions.lock.Lock()
	self.sessions.beats += 1
	var step pgFreezeHeartbeatTestStep
	if len(self.sessions.steps) != 0 {
		step = self.sessions.steps[0]
		self.sessions.steps = self.sessions.steps[1:]
	}
	self.sessions.lock.Unlock()
	if step == nil {
		return 0, nil
	}
	return step(ctx)
}

func (self *pgFreezeHeartbeatTestSession) close() {
	self.sessions.lock.Lock()
	defer self.sessions.lock.Unlock()
	if self.closed {
		self.sessions.doubleCloses += 1
	}
	self.closed = true
	self.sessions.closes += 1
}

// A clock that moves only when told.
type pgFreezeHeartbeatTestClock struct {
	lock sync.Mutex
	time time.Time
}

func (self *pgFreezeHeartbeatTestClock) now() time.Time {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.time
}

func (self *pgFreezeHeartbeatTestClock) advance(d time.Duration) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.time = self.time.Add(d)
}

// The heartbeat's diagnostics, written from its goroutine.
type pgFreezeHeartbeatTestLog struct {
	lock   sync.Mutex
	buffer bytes.Buffer
}

func (self *pgFreezeHeartbeatTestLog) Write(b []byte) (int, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.buffer.Write(b)
}

func (self *pgFreezeHeartbeatTestLog) lines() []string {
	self.lock.Lock()
	defer self.lock.Unlock()
	text := strings.TrimSuffix(self.buffer.String(), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// Fast enough for scripted sessions: a 1 ms interval, a 20 ms threshold and
// write timeout, and a 40 ms response timeout.
func pgFreezeHeartbeatFastSettings() PgFreezeHeartbeatSettings {
	settings := DefaultPgFreezeHeartbeatSettings()
	settings.WriteInterval = time.Millisecond
	settings.FreezeThreshold = 20 * time.Millisecond
	settings.WriteTimeout = 20 * time.Millisecond
	settings.ResponseTimeout = 40 * time.Millisecond
	settings.ReconnectInterval = 5 * time.Millisecond
	return settings
}

// Runs the heartbeat until the returned stop, which waits for run to return.
func pgFreezeHeartbeatStartForTest(t testing.TB, heartbeat *pgFreezeHeartbeat) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		heartbeat.run(ctx)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("the heartbeat did not stop within 10s")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// Waits until condition holds for the heartbeat's state.
func pgFreezeHeartbeatWaitForTest(t testing.TB, heartbeat *pgFreezeHeartbeat, timeout time.Duration, condition func(pgFreezeHeartbeatSnapshot) bool) pgFreezeHeartbeatSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		snapshot := heartbeat.snapshot()
		if condition(snapshot) {
			return snapshot
		}
		if time.Now().After(deadline) {
			t.Fatalf("the heartbeat did not reach the expected state within %s: beats=%d freezes=%d breaks=%d", timeout, snapshot.beats, len(snapshot.freezes), len(snapshot.breaks))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func pgFreezeHeartbeatBreakReasons(snapshot pgFreezeHeartbeatSnapshot) []string {
	reasons := []string{}
	for _, heartbeatBreak := range snapshot.breaks {
		reasons = append(reasons, heartbeatBreak.reason)
	}
	return reasons
}

// Every diagnostic line is fixed words and at most a SQLSTATE.
func pgFreezeHeartbeatRequirePrivateLines(t testing.TB, lines []string) {
	t.Helper()
	pattern := regexp.MustCompile(`^\[monitor\]pg-freeze heartbeat-[a-z-]+( sqlstate=[0-9A-Z]{5})?$`)
	for _, line := range lines {
		if !pattern.MatchString(line) {
			t.Errorf("heartbeat diagnostic is not a fixed line: %q", line)
		}
		for _, private := range []string{pgFreezeHeartbeatTestUuid, pgFreezeHeartbeatTestEmail, pgFreezeHeartbeatTestAddress} {
			if strings.Contains(line, private) {
				t.Errorf("heartbeat diagnostic carries an id or address: %q", line)
			}
		}
	}
}

// The defaults are §2.2b's, a zero value takes them, and every inconsistent
// value is refused by the heartbeat and by the monitor's settings.
func TestPgFreezeHeartbeatSettingsDefaultsAndValidation(t *testing.T) {
	defaults := DefaultPgFreezeHeartbeatSettings()
	if defaults.WriteInterval != 100*time.Millisecond || defaults.FreezeThreshold != time.Second || defaults.WriteTimeout != 10*time.Second ||
		defaults.Window != 15*time.Minute || defaults.AlertLength != 3*time.Second || defaults.RepeatLength != 2*time.Second || defaults.RepeatCount != 2 {
		t.Fatalf("heartbeat defaults changed: %+v", defaults)
	}
	if err := defaults.validate(); err != nil {
		t.Fatalf("heartbeat defaults are invalid: %v", err)
	}
	if (PgFreezeHeartbeatSettings{}).withDefaults() != defaults {
		t.Fatal("zero heartbeat settings do not take the defaults")
	}
	if (SignalSettings{}).withDefaults().PostgreSQL.FreezeHeartbeat != defaults || DefaultPostgreSQLSettings().FreezeHeartbeat != defaults {
		t.Fatal("the monitor settings do not carry the heartbeat defaults")
	}
	if err := syntheticSettings(&syntheticSource{}).withDefaults().validate(); err != nil {
		t.Fatalf("default monitor settings are invalid: %v", err)
	}
	for name, edit := range map[string]func(*PgFreezeHeartbeatSettings){
		"negative interval":             func(s *PgFreezeHeartbeatSettings) { s.WriteInterval = -time.Millisecond },
		"threshold at the interval":     func(s *PgFreezeHeartbeatSettings) { s.FreezeThreshold = s.WriteInterval },
		"write timeout under threshold": func(s *PgFreezeHeartbeatSettings) { s.WriteTimeout = s.FreezeThreshold - time.Millisecond },
		"response timeout at write":     func(s *PgFreezeHeartbeatSettings) { s.ResponseTimeout = s.WriteTimeout },
		"retention under window":        func(s *PgFreezeHeartbeatSettings) { s.Retention = s.Window - time.Second },
		"fractional keepalive":          func(s *PgFreezeHeartbeatSettings) { s.SshAliveInterval = 1500 * time.Millisecond },
		"fractional write timeout":      func(s *PgFreezeHeartbeatSettings) { s.WriteTimeout = 10*time.Second + time.Microsecond },
		"negative repeat count":         func(s *PgFreezeHeartbeatSettings) { s.RepeatCount = -1 },
		"negative keepalive count":      func(s *PgFreezeHeartbeatSettings) { s.SshAliveCountMax = -1 },
	} {
		heartbeatSettings := DefaultPgFreezeHeartbeatSettings()
		edit(&heartbeatSettings)
		if heartbeatSettings.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
		settings := syntheticSettings(&syntheticSource{})
		settings.PostgreSQL.FreezeHeartbeat = heartbeatSettings
		if err := settings.withDefaults().validate(); err == nil || !strings.Contains(err.Error(), "pg-freeze heartbeat") {
			t.Errorf("%s: the monitor settings accepted it: %v", name, err)
		}
	}
}

// Only writes that took the threshold or longer, by the server's clock, are
// freezes; answered writes keep one session.
func TestPgFreezeHeartbeatKeepsWritesAtOrPastTheThreshold(t *testing.T) {
	settings := pgFreezeHeartbeatFastSettings()
	sessions := &pgFreezeHeartbeatTestSessions{steps: []pgFreezeHeartbeatTestStep{
		pgFreezeHeartbeatAnswer(10 * time.Millisecond),
		pgFreezeHeartbeatAnswer(20 * time.Millisecond),
		pgFreezeHeartbeatAnswer(20*time.Millisecond - time.Microsecond),
		pgFreezeHeartbeatAnswer(30 * time.Millisecond),
	}}
	log := &pgFreezeHeartbeatTestLog{}
	heartbeat := newPgFreezeHeartbeat(settings, sessions.open, nil, log)
	stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
	snapshot := pgFreezeHeartbeatWaitForTest(t, heartbeat, 10*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return 6 <= snapshot.beats })
	stop()
	lengths := []time.Duration{}
	for _, freeze := range snapshot.freezes {
		if freeze.unfinished {
			t.Error("an answered write was recorded as unfinished")
		}
		lengths = append(lengths, freeze.length)
	}
	if fmt.Sprint(lengths) != fmt.Sprint([]time.Duration{20 * time.Millisecond, 30 * time.Millisecond}) {
		t.Fatalf("freezes = %v, want 20ms and 30ms", lengths)
	}
	for _, reason := range pgFreezeHeartbeatBreakReasons(snapshot) {
		// a starved test host can pause the sampler; nothing else breaks
		if reason != pgFreezeHeartbeatReasonPaused {
			t.Errorf("answered writes broke the heartbeat: %s", reason)
		}
	}
	if opens, closes, _ := sessions.counts(); opens != 1 || closes != 1 || sessions.doubleCloses != 0 {
		t.Fatalf("answered writes used %d sessions and closed %d", opens, closes)
	}
	if heartbeat.snapshot().running || len(log.lines()) != 0 {
		t.Fatalf("a stopped healthy heartbeat is running or logged: %v", log.lines())
	}
}

// A write the server canceled, or one with no answer, waited on the database:
// a freeze of at least its time. Every failure closes its session, and the
// diagnostics carry the reason and SQLSTATE only.
func TestPgFreezeHeartbeatCountsUnfinishedWritesAndClassifiesFailures(t *testing.T) {
	settings := pgFreezeHeartbeatFastSettings()
	clock := &pgFreezeHeartbeatTestClock{time: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	private := fmt.Sprintf("key (%s)=(%s) from %s", pgFreezeHeartbeatTestUuid, pgFreezeHeartbeatTestEmail, pgFreezeHeartbeatTestAddress)
	sessions := &pgFreezeHeartbeatTestSessions{steps: []pgFreezeHeartbeatTestStep{
		pgFreezeHeartbeatAnswer(0),
		// canceled at the statement timeout after 25 ms
		func(context.Context) (time.Duration, error) {
			clock.advance(25 * time.Millisecond)
			return 0, &pgconn.PgError{Severity: "ERROR", Code: "57014", Message: "canceling statement due to statement timeout", Detail: private}
		},
		// no answer within the response timeout, 45 ms on the monitor's clock
		func(ctx context.Context) (time.Duration, error) {
			clock.advance(45 * time.Millisecond)
			<-ctx.Done()
			return 0, ctx.Err()
		},
		func(context.Context) (time.Duration, error) {
			return 0, &pgconn.PgError{Severity: "FATAL", Code: "53300", Message: "too many connections for role " + private}
		},
		func(context.Context) (time.Duration, error) {
			return 0, errors.New("read tcp " + private + ": connection reset by peer")
		},
		// canceled under the threshold: a break, not a freeze
		func(context.Context) (time.Duration, error) {
			clock.advance(5 * time.Millisecond)
			return 0, &pgconn.PgError{Severity: "ERROR", Code: "57014", Message: "canceling statement due to user request"}
		},
	}}
	log := &pgFreezeHeartbeatTestLog{}
	heartbeat := newPgFreezeHeartbeat(settings, sessions.open, clock.now, log)
	stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
	snapshot := pgFreezeHeartbeatWaitForTest(t, heartbeat, 10*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool {
		return len(snapshot.breaks) == 5 && 3 <= snapshot.beats
	})
	stop()
	if reasons := strings.Join(pgFreezeHeartbeatBreakReasons(snapshot), ","); reasons != "heartbeat-write-canceled,heartbeat-write-lost,heartbeat-write-failed,heartbeat-write-failed,heartbeat-write-canceled" {
		t.Fatalf("breaks = %s", reasons)
	}
	if len(snapshot.freezes) != 2 || snapshot.freezes[0] != (pgFreezeHeartbeatFreeze{ended: snapshot.freezes[0].ended, length: 25 * time.Millisecond, unfinished: true}) ||
		snapshot.freezes[1] != (pgFreezeHeartbeatFreeze{ended: snapshot.freezes[1].ended, length: 45 * time.Millisecond, unfinished: true}) {
		t.Fatalf("freezes = %+v, want unfinished freezes of 25ms and 45ms", snapshot.freezes)
	}
	if snapshot.coveredSince.IsZero() {
		t.Fatal("the heartbeat did not resume a run of answered writes")
	}
	if opens, closes, _ := sessions.counts(); opens != 6 || closes != 6 || sessions.doubleCloses != 0 {
		t.Fatalf("five failed writes used %d sessions and closed %d, want a new session after each and all closed", opens, closes)
	}
	lines := log.lines()
	want := []string{
		"[monitor]pg-freeze heartbeat-write-canceled sqlstate=57014",
		"[monitor]pg-freeze heartbeat-write-lost",
		"[monitor]pg-freeze heartbeat-write-failed sqlstate=53300",
		"[monitor]pg-freeze heartbeat-write-failed",
		"[monitor]pg-freeze heartbeat-write-canceled sqlstate=57014",
		"[monitor]pg-freeze heartbeat-writing",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("diagnostics =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	pgFreezeHeartbeatRequirePrivateLines(t, lines)
}

// A gap between writes longer than one interval and the threshold went
// unobserved, so it breaks the run of answered writes.
func TestPgFreezeHeartbeatMarksAPausedSampler(t *testing.T) {
	clock := &pgFreezeHeartbeatTestClock{time: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	heartbeat := newPgFreezeHeartbeat(DefaultPgFreezeHeartbeatSettings(), nil, clock.now, nil)
	heartbeat.setRunning(true)
	heartbeat.answered(heartbeat.begin(), time.Millisecond)
	covered := heartbeat.snapshot().coveredSince
	clock.advance(1100 * time.Millisecond)
	heartbeat.answered(heartbeat.begin(), time.Millisecond)
	if snapshot := heartbeat.snapshot(); len(snapshot.breaks) != 0 || snapshot.coveredSince != covered {
		t.Fatal("a gap of one interval and the threshold broke the heartbeat")
	}
	clock.advance(1100*time.Millisecond + time.Nanosecond)
	start := heartbeat.begin()
	heartbeat.answered(start, time.Millisecond)
	snapshot := heartbeat.snapshot()
	if len(snapshot.breaks) != 1 || snapshot.breaks[0] != (pgFreezeHeartbeatBreak{at: start, reason: pgFreezeHeartbeatReasonPaused}) || snapshot.coveredSince != start || snapshot.beats != 3 {
		t.Fatalf("a paused sampler left breaks %+v covered since %s", snapshot.breaks, snapshot.coveredSince)
	}
}

// A database that cannot be reached is tried once per reconnect interval,
// each attempt bounded by the connect timeout, and logged once.
func TestPgFreezeHeartbeatRetriesAnUnavailableSessionAtItsInterval(t *testing.T) {
	settings := pgFreezeHeartbeatFastSettings()
	settings.ReconnectInterval = 50 * time.Millisecond
	var lock sync.Mutex
	opens := 0
	unbounded := 0
	open := func(ctx context.Context) (pgFreezeHeartbeatSession, error) {
		lock.Lock()
		defer lock.Unlock()
		opens += 1
		if deadline, ok := ctx.Deadline(); !ok || settings.ConnectTimeout < time.Until(deadline) {
			unbounded += 1
		}
		return nil, errors.New("ssh: connect to host " + pgFreezeHeartbeatTestAddress + " as " + pgFreezeHeartbeatTestEmail + ": connection refused")
	}
	log := &pgFreezeHeartbeatTestLog{}
	started := time.Now()
	heartbeat := newPgFreezeHeartbeat(settings, open, nil, log)
	stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
	pgFreezeHeartbeatWaitForTest(t, heartbeat, 10*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return 3 <= len(snapshot.breaks) })
	stop()
	elapsed := time.Since(started)
	lock.Lock()
	defer lock.Unlock()
	if limit := int(elapsed/settings.ReconnectInterval) + 1; limit < opens || unbounded != 0 {
		t.Fatalf("%d attempts in %s (%d without the connect bound): more than one per reconnect interval", opens, elapsed, unbounded)
	}
	snapshot := heartbeat.snapshot()
	for _, reason := range pgFreezeHeartbeatBreakReasons(snapshot) {
		if reason != pgFreezeHeartbeatReasonUnavailable {
			t.Fatalf("an unreachable database broke the heartbeat for %s", reason)
		}
	}
	if lines := log.lines(); len(lines) != 1 || lines[0] != "[monitor]pg-freeze heartbeat-session-unavailable" || snapshot.beats != 0 {
		t.Fatalf("an unreachable database logged %v", lines)
	}
}

// Stopping cancels the write in flight, closes the session once and writes
// nothing more, whether it comes during a write or during a reconnect wait.
func TestPgFreezeHeartbeatStopsWithoutWriting(t *testing.T) {
	settings := pgFreezeHeartbeatFastSettings()
	settings.ResponseTimeout = time.Minute
	inflight := make(chan struct{})
	sessions := &pgFreezeHeartbeatTestSessions{steps: []pgFreezeHeartbeatTestStep{
		pgFreezeHeartbeatAnswer(0),
		func(ctx context.Context) (time.Duration, error) {
			close(inflight)
			<-ctx.Done()
			return 0, ctx.Err()
		},
	}}
	log := &pgFreezeHeartbeatTestLog{}
	heartbeat := newPgFreezeHeartbeat(settings, sessions.open, nil, log)
	stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
	select {
	case <-inflight:
	case <-time.After(10 * time.Second):
		t.Fatal("the heartbeat did not write")
	}
	stopping := time.Now()
	stop()
	if waited := time.Since(stopping); 5*time.Second < waited {
		t.Fatalf("stopping during a write took %s", waited)
	}
	if opens, closes, beats := sessions.counts(); opens != 1 || closes != 1 || beats != 2 || sessions.doubleCloses != 0 {
		t.Fatalf("stopping during a write: %d sessions, %d closed, %d writes", opens, closes, beats)
	}
	snapshot := heartbeat.snapshot()
	if snapshot.running || !snapshot.inflightSince.IsZero() || len(snapshot.breaks) != 0 || len(log.lines()) != 0 {
		t.Fatalf("stopping was recorded as a fault: breaks %v, diagnostics %v", pgFreezeHeartbeatBreakReasons(snapshot), log.lines())
	}

	// during a reconnect wait
	settings.ReconnectInterval = time.Hour
	unavailable := &pgFreezeHeartbeatTestSessions{openErr: errors.New("synthetic unavailable")}
	heartbeat = newPgFreezeHeartbeat(settings, unavailable.open, nil, nil)
	stop = pgFreezeHeartbeatStartForTest(t, heartbeat)
	pgFreezeHeartbeatWaitForTest(t, heartbeat, 10*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return len(snapshot.breaks) == 1 })
	stopping = time.Now()
	stop()
	if waited := time.Since(stopping); 5*time.Second < waited {
		t.Fatalf("stopping during a reconnect wait took %s", waited)
	}
	if opens, _, beats := unavailable.counts(); opens != 1 || beats != 0 {
		t.Fatalf("stopping during a reconnect wait: %d attempts, %d writes", opens, beats)
	}
}

// The watcher starts the heartbeat beside its signals and returns only after
// the heartbeat has stopped and closed its session.
func TestPgFreezeHeartbeatRunsAndStopsWithTheWatcher(t *testing.T) {
	settings := syntheticSettings(&syntheticSource{})
	settings.PostgreSQL.FreezeHeartbeat = pgFreezeHeartbeatFastSettings()
	sessions := &pgFreezeHeartbeatTestSessions{}
	monitor := NewWithSignals(settings, pgFreezeSignalForTest(t))
	monitor.openPgFreezeHeartbeat = sessions.open
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() {
		done <- monitor.runLoopWithOptions(ctx, RunLoopOptions{},
			func(context.Context, Signal, Alerts) error { return nil },
			func(time.Duration) runLoopTicker { return &manualRunLoopTicker{c: ticks} })
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, _, beats := sessions.counts(); 3 <= beats {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the watcher did not start the heartbeat")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher did not stop")
	}
	opens, closes, beats := sessions.counts()
	time.Sleep(20 * time.Millisecond)
	if _, _, later := sessions.counts(); opens != 1 || closes != 1 || later != beats {
		t.Fatalf("after the watcher stopped: %d sessions, %d closed, writes %d then %d", opens, closes, beats, later)
	}
}

// The stdio transport carries bytes both ways, honors read deadlines, and
// ends its command when closed.
func TestPgFreezeHeartbeatStdioConnCarriesBytesAndHonorsDeadlines(t *testing.T) {
	conn, err := startPgFreezeHeartbeatStdioConn(exec.Command("cat"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	echo := func(text string) {
		t.Helper()
		if _, err := conn.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		buffer := make([]byte, len(text))
		if _, err := io.ReadFull(conn, buffer); err != nil || string(buffer) != text {
			t.Fatalf("read %q, %v; want %q", buffer, err, text)
		}
	}
	echo("ping\n")
	conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	started := time.Now()
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) || 5*time.Second < time.Since(started) {
		t.Fatalf("a read past its deadline returned %v after %s", err, time.Since(started))
	}
	conn.SetReadDeadline(time.Time{})
	echo("pong\n")
	conn.Close()
	select {
	case <-conn.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the connection did not end its command")
	}
	if conn.Close() != nil {
		t.Fatal("a second close failed")
	}
}

// A command that outlives its input is killed after the grace.
func TestPgFreezeHeartbeatStdioConnKillsACommandThatOutlivesItsInput(t *testing.T) {
	conn, err := startPgFreezeHeartbeatStdioConn(exec.Command("sleep", "30"), 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	conn.Close()
	if waited := time.Since(started); 5*time.Second < waited {
		t.Fatalf("closing took %s", waited)
	}
	select {
	case <-conn.exited:
	default:
		t.Fatal("the command outlived its connection")
	}
}

// The test database's direct resource, as the maintenance pool resolves it.
func pgFreezeHeartbeatTestDbResource(t testing.TB) (authority, user, password, database string) {
	t.Helper()
	resource := server.Vault.RequireSimpleResource(server.DefaultPgVaultResourceName)
	if maintenance, err := server.Vault.SimpleResource(server.MaintenancePgVaultResourceName); err == nil {
		resource = maintenance
	}
	pg := resource.Parse()
	value := func(key string) string {
		if v, ok := pg[key]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	return value("authority"), value("user"), value("password"), value("db")
}

// A connection to the test database through the guarded local dial.
func pgFreezeHeartbeatTestDbConfig(t testing.TB) *pgx.ConnConfig {
	t.Helper()
	authority, user, password, database := pgFreezeHeartbeatTestDbResource(t)
	host, portText, err := net.SplitHostPort(authority)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig("sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	config.Host = host
	config.Port = uint16(port)
	config.User = user
	config.Password = password
	config.Database = database
	config.Fallbacks = nil
	server.ConfigureLocalPgDial(config)
	return config
}

// Heartbeat sessions on the test database.
func pgFreezeHeartbeatTestDbOpen(t testing.TB, settings PgFreezeHeartbeatSettings) pgFreezeHeartbeatOpen {
	t.Helper()
	config := pgFreezeHeartbeatTestDbConfig(t)
	return func(ctx context.Context) (pgFreezeHeartbeatSession, error) {
		return openPgFreezeHeartbeatPgSession(ctx, config.Copy(), settings)
	}
}

// Another session on the test database. The caller closes it before the test
// environment drops the database, which refuses while a session remains.
func pgFreezeHeartbeatTestDbConn(t testing.TB) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), pgFreezeHeartbeatTestDbConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// Holds the heartbeat row until the heartbeat's write has waited on it for
// wait, and returns how long that write had been in flight when the lock was
// released: an upper bound on its wait.
func pgFreezeHeartbeatBlockForTest(t testing.TB, locker *pgx.Conn, heartbeat *pgFreezeHeartbeat, wait time.Duration) time.Duration {
	t.Helper()
	ctx := t.Context()
	tx, err := locker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT beat_count FROM monitor_heartbeat WHERE heartbeat_slot = 0 FOR UPDATE`); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	locked := time.Now()
	deadline := locked.Add(30 * time.Second)
	var since time.Time
	for {
		snapshot := heartbeat.snapshot()
		if !snapshot.inflightSince.IsZero() && wait <= time.Since(pgFreezeHeartbeatLater(snapshot.inflightSince, locked)) {
			since = snapshot.inflightSince
			break
		}
		if time.Now().After(deadline) {
			tx.Rollback(ctx)
			t.Fatal("no heartbeat write waited on the held row")
		}
		time.Sleep(time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return time.Since(since)
}

func pgFreezeHeartbeatLater(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// On the test database: a write blocked for half a second is not a freeze, and
// one blocked for a second and a half is one freeze of that length; the
// heartbeat's table holds one row, slot 0.
func TestPgFreezeHeartbeatDetectsAWriteBlockedForASecondOrMore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultPgFreezeHeartbeatSettings()
		log := &pgFreezeHeartbeatTestLog{}
		heartbeat := newPgFreezeHeartbeat(settings, pgFreezeHeartbeatTestDbOpen(t, settings), nil, log)
		stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
		defer stop()
		pgFreezeHeartbeatWaitForTest(t, heartbeat, 30*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return 3 <= snapshot.beats })
		locker := pgFreezeHeartbeatTestDbConn(t)
		defer locker.Close(context.Background())

		for attempt := 1; ; attempt += 1 {
			before := heartbeat.snapshot()
			inflight := pgFreezeHeartbeatBlockForTest(t, locker, heartbeat, 500*time.Millisecond)
			after := pgFreezeHeartbeatWaitForTest(t, heartbeat, 30*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return before.beats+3 <= snapshot.beats })
			// the server's measure cannot exceed the time the write was in flight
			if inflight < 900*time.Millisecond {
				if len(after.freezes) != len(before.freezes) {
					t.Fatalf("a write blocked for half a second (in flight %s) was a freeze of %s", inflight, after.freezes[len(after.freezes)-1].length)
				}
				break
			}
			if attempt == 3 {
				t.Fatalf("the test host held each half-second block for %s or more; cannot judge", inflight)
			}
		}

		before := heartbeat.snapshot()
		inflight := pgFreezeHeartbeatBlockForTest(t, locker, heartbeat, 1500*time.Millisecond)
		after := pgFreezeHeartbeatWaitForTest(t, heartbeat, 30*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return before.beats+3 <= snapshot.beats })
		if len(after.freezes) != len(before.freezes)+1 {
			t.Fatalf("a write blocked for a second and a half left %d new freezes, want 1", len(after.freezes)-len(before.freezes))
		}
		freeze := after.freezes[len(after.freezes)-1]
		if freeze.unfinished || freeze.length < 1400*time.Millisecond || inflight+250*time.Millisecond < freeze.length {
			t.Fatalf("a write blocked for 1.5s (in flight %s) measured %s, unfinished=%t", inflight, freeze.length, freeze.unfinished)
		}
		observation := observePgFreezeHeartbeat(after, time.Now(), settings)
		if observation.freezes != 1 || observation.maxLength != freeze.length || observation.warns(settings) {
			t.Fatalf("the window holds %d freezes, longest %s, warns=%t; want the one 1.5s freeze, below §2.2b's warning", observation.freezes, observation.maxLength, observation.warns(settings))
		}

		var rows, slots int64
		if err := locker.QueryRow(t.Context(), `SELECT count(*), coalesce(sum(heartbeat_slot), 0) FROM monitor_heartbeat`).Scan(&rows, &slots); err != nil || rows != 1 || slots != 0 {
			t.Fatalf("monitor_heartbeat holds %d rows, slots summing to %d (%v); want one row, slot 0", rows, slots, err)
		}
		stop()
		if lines := log.lines(); len(lines) != 0 {
			t.Fatalf("a healthy heartbeat logged %v", lines)
		}
	})
}

// On the test database: stopping during a blocked write returns promptly,
// leaves no heartbeat session, and writes nothing more than that write.
func TestPgFreezeHeartbeatStopsCleanly(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultPgFreezeHeartbeatSettings()
		heartbeat := newPgFreezeHeartbeat(settings, pgFreezeHeartbeatTestDbOpen(t, settings), nil, nil)
		stop := pgFreezeHeartbeatStartForTest(t, heartbeat)
		defer stop()
		pgFreezeHeartbeatWaitForTest(t, heartbeat, 30*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool { return 3 <= snapshot.beats })
		locker := pgFreezeHeartbeatTestDbConn(t)
		defer locker.Close(context.Background())
		sessions := func() int64 {
			var count int64
			if err := locker.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`, pgFreezeHeartbeatApplicationName).Scan(&count); err != nil {
				t.Fatal(err)
			}
			return count
		}
		beatCount := func() int64 {
			var count int64
			if err := locker.QueryRow(ctx, `SELECT beat_count FROM monitor_heartbeat WHERE heartbeat_slot = 0`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			return count
		}
		if count := sessions(); count != 1 {
			t.Fatalf("the heartbeat holds %d sessions, want 1", count)
		}

		tx, err := locker.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(ctx, `SELECT beat_count FROM monitor_heartbeat WHERE heartbeat_slot = 0 FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		pgFreezeHeartbeatWaitForTest(t, heartbeat, 30*time.Second, func(snapshot pgFreezeHeartbeatSnapshot) bool {
			return !snapshot.inflightSince.IsZero() && 200*time.Millisecond <= time.Since(snapshot.inflightSince)
		})
		answered := heartbeat.snapshot().beats
		stopping := time.Now()
		stop()
		if waited := time.Since(stopping); 5*time.Second < waited {
			t.Fatalf("stopping during a blocked write took %s", waited)
		}
		if heartbeat.snapshot().running {
			t.Fatal("the heartbeat still runs after stopping")
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		deadline := time.Now().Add(15 * time.Second)
		for sessions() != 0 {
			if time.Now().After(deadline) {
				t.Fatal("a heartbeat session outlived the stop")
			}
			time.Sleep(50 * time.Millisecond)
		}
		settled := beatCount()
		time.Sleep(500 * time.Millisecond)
		if final := beatCount(); final != settled || int64(answered)+1 < final {
			t.Fatalf("after stopping with %d answered writes, the row counted %d then %d", answered, settled, final)
		}
	})
}

// The environment variable that turns this test binary into a stdio relay to
// a local address, standing in for `ssh -W`.
const pgFreezeHeartbeatStdioRelayEnv = "URNETWORK_MONITOR_TEST_STDIO_RELAY_ADDRESS"

// Not a test: the relay process TestPgFreezeHeartbeatWritesThroughAStdioCommand
// starts.
func TestPgFreezeHeartbeatStdioRelayProcess(t *testing.T) {
	address := os.Getenv(pgFreezeHeartbeatStdioRelayEnv)
	if address == "" {
		return
	}
	conn, err := net.Dial("tcp", address)
	if err != nil {
		os.Exit(2)
	}
	go func() {
		io.Copy(conn, os.Stdin)
		conn.(*net.TCPConn).CloseWrite()
	}()
	io.Copy(os.Stdout, conn)
	os.Exit(0)
}

// A loopback listener this test owns that forwards each connection to the
// test database through the guarded dial.
func pgFreezeHeartbeatTestProxy(t testing.TB, upstream string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				database, err := server.Testing_DialTestEnv(ctx, "postgres", "tcp", upstream)
				if err != nil {
					return
				}
				defer database.Close()
				done := make(chan struct{}, 2)
				go func() { io.Copy(database, client); done <- struct{}{} }()
				go func() { io.Copy(client, database); done <- struct{}{} }()
				<-done
			}()
		}
	}()
	return listener.Addr().String()
}

// On the test database: the production session config writes through a
// command's standard input and output, as through `ssh -W`, and a write
// blocked there ends with its context.
func TestPgFreezeHeartbeatWritesThroughAStdioCommand(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		authority, user, password, database := pgFreezeHeartbeatTestDbResource(t)
		_, portText, err := net.SplitHostPort(authority)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatal(err)
		}
		relay := pgFreezeHeartbeatTestProxy(t, authority)
		settings := DefaultPgFreezeHeartbeatSettings()
		config, err := pgFreezeHeartbeatStdioConfig(func() *exec.Cmd {
			command := exec.Command(os.Args[0], "-test.run=^TestPgFreezeHeartbeatStdioRelayProcess$")
			command.Env = append(os.Environ(), pgFreezeHeartbeatStdioRelayEnv+"="+relay)
			return command
		}, port, user, password, database, settings)
		if err != nil {
			t.Fatal(err)
		}
		session, err := openPgFreezeHeartbeatPgSession(ctx, config, settings)
		if err != nil {
			t.Fatalf("no session through the stdio command: %v", err)
		}
		defer session.close()
		if elapsed, err := session.beat(ctx); err != nil || elapsed < 0 || settings.FreezeThreshold <= elapsed {
			t.Fatalf("a write through the stdio command took %s: %v", elapsed, err)
		}

		locker := pgFreezeHeartbeatTestDbConn(t)
		defer locker.Close(context.Background())
		tx, err := locker.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(ctx, `SELECT beat_count FROM monitor_heartbeat WHERE heartbeat_slot = 0 FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		beatCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		started := time.Now()
		if _, err := session.beat(beatCtx); err == nil || 5*time.Second < time.Since(started) {
			t.Fatalf("a blocked write through the stdio command returned %v after %s", err, time.Since(started))
		}
	})
}

// A PostgreSQL stand-in on a loopback listener this test owns: it admits any
// login, answers no query, and counts logins and cancel requests. onLogin runs
// while a login is in progress.
type pgFreezeHeartbeatTestBackend struct {
	address string
	onLogin func()

	lock    sync.Mutex
	logins  int
	cancels int
	conns   []net.Conn
}

func newPgFreezeHeartbeatTestBackend(t testing.TB, onLogin func()) *pgFreezeHeartbeatTestBackend {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := &pgFreezeHeartbeatTestBackend{address: listener.Addr().String(), onLogin: onLogin}
	var wait sync.WaitGroup
	t.Cleanup(func() {
		listener.Close()
		backend.lock.Lock()
		for _, conn := range backend.conns {
			conn.Close()
		}
		backend.lock.Unlock()
		wait.Wait()
	})
	wait.Add(1)
	go func() {
		defer wait.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			backend.lock.Lock()
			backend.conns = append(backend.conns, conn)
			backend.lock.Unlock()
			wait.Add(1)
			go func() {
				defer wait.Done()
				backend.serve(conn)
			}()
		}
	}()
	return backend
}

func (self *pgFreezeHeartbeatTestBackend) serve(conn net.Conn) {
	defer conn.Close()
	protocol := pgproto3.NewBackend(conn, conn)
	message, err := protocol.ReceiveStartupMessage()
	if err != nil {
		return
	}
	switch message.(type) {
	case *pgproto3.CancelRequest:
		self.lock.Lock()
		self.cancels += 1
		self.lock.Unlock()
		return
	case *pgproto3.StartupMessage:
	default:
		return
	}
	self.lock.Lock()
	self.logins += 1
	self.lock.Unlock()
	if self.onLogin != nil {
		self.onLogin()
	}
	protocol.Send(&pgproto3.AuthenticationOk{})
	protocol.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	protocol.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if protocol.Flush() != nil {
		return
	}
	for {
		message, err := protocol.Receive()
		if err != nil {
			return
		}
		if _, ok := message.(*pgproto3.Terminate); ok {
			return
		}
	}
}

func (self *pgFreezeHeartbeatTestBackend) counts() (logins, cancels int) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.logins, self.cancels
}

// Puts a fake ssh first on PATH: it records each run and relays its standard
// input and output to address, as `ssh -W` relays to PostgreSQL. Returns the
// number of runs so far.
func pgFreezeHeartbeatTestFakeSsh(t *testing.T, address string) func() int {
	t.Helper()
	directory := t.TempDir()
	runs := filepath.Join(directory, "runs")
	script := "#!/bin/sh\necho run >> \"$URNETWORK_MONITOR_TEST_SSH_RUNS\"\nexec \"$URNETWORK_MONITOR_TEST_BINARY\" -test.run='^TestPgFreezeHeartbeatStdioRelayProcess$'\n"
	if err := os.WriteFile(filepath.Join(directory, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("URNETWORK_MONITOR_TEST_SSH_RUNS", runs)
	t.Setenv("URNETWORK_MONITOR_TEST_BINARY", os.Args[0])
	t.Setenv(pgFreezeHeartbeatStdioRelayEnv, address)
	return func() int {
		data, err := os.ReadFile(runs)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
}

// The production opener, over the fake ssh, for a pg-primary at a synthetic
// address, with the monitor's shared per-host ssh slots.
func pgFreezeHeartbeatTestSshOpen(t *testing.T, admission sshAdmissionBackend) (pgFreezeHeartbeatOpen, *monitorConfig, string) {
	t.Helper()
	const address = "192.0.2.10"
	settings := syntheticSettings(&syntheticSource{})
	settings.Hosts[0].LANAddress = address
	settings.Hosts[0].OverlayAddress = address
	settings.sharedSshAdmission = admission
	monitor := New(settings)
	cfg := configFromSignalSettings(monitor.settings)
	if cfg.remoteCommands == nil {
		t.Fatal("the monitor has no shared per-host ssh slots")
	}
	return newPgFreezeHeartbeatSshOpen(cfg, nil, monitor.settings.PostgreSQL.FreezeHeartbeat), cfg, address
}

// A write with no answer ends its session without a second ssh: pgx sends a
// cancel request over a new connection when an interrupted write closes it,
// and the heartbeat's dial refuses every connection after the session's first.
func TestPgFreezeHeartbeatUnansweredWriteMakesNoSecondDial(t *testing.T) {
	backend := newPgFreezeHeartbeatTestBackend(t, nil)
	runs := pgFreezeHeartbeatTestFakeSsh(t, backend.address)
	open, _, _ := pgFreezeHeartbeatTestSshOpen(t, nil)
	openCtx, cancelOpen := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelOpen()
	session, err := open(openCtx)
	if err != nil {
		t.Fatalf("no session through the fake ssh: %v", err)
	}
	defer session.close()
	beatCtx, cancelBeat := context.WithTimeout(t.Context(), 200*time.Millisecond)
	_, err = session.beat(beatCtx)
	cancelBeat()
	if err == nil {
		t.Fatal("a write with no answer succeeded")
	}
	select {
	case <-session.(*pgFreezeHeartbeatPgSession).conn.PgConn().CleanupDone():
	case <-time.After(30 * time.Second):
		t.Fatal("the interrupted session did not finish closing")
	}
	logins, cancels := backend.counts()
	if count := runs(); count != 1 || logins != 1 || cancels != 0 {
		t.Fatalf("a write with no answer ran ssh %d times (logins %d, cancel requests %d); want one ssh and no cancel request", count, logins, cancels)
	}
}

// Opening a session holds one of the monitor's per-host ssh slots for the
// pg-primary while it connects: with every slot taken it starts no ssh, and
// once connected it gives its slot back.
func TestPgFreezeHeartbeatHoldsAHostSlotWhileConnecting(t *testing.T) {
	var lock sync.Mutex
	heldAtLogin := -1
	var slots chan struct{}
	backend := newPgFreezeHeartbeatTestBackend(t, func() {
		lock.Lock()
		defer lock.Unlock()
		heldAtLogin = len(slots)
	})
	runs := pgFreezeHeartbeatTestFakeSsh(t, backend.address)
	open, cfg, address := pgFreezeHeartbeatTestSshOpen(t, nil)
	lock.Lock()
	slots = cfg.remoteCommands.hostSlots(address)
	lock.Unlock()
	releases := []func(){}
	for range cap(slots) {
		release, err := cfg.remoteCommands.acquire(t.Context(), address)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	busyCtx, cancelBusy := context.WithTimeout(t.Context(), 300*time.Millisecond)
	session, err := open(busyCtx)
	cancelBusy()
	if err == nil {
		session.close()
	}
	if count := runs(); err == nil || count != 0 {
		t.Fatalf("with every ssh slot for the primary taken, opening ran ssh %d times (%v)", count, err)
	}

	releases[0]()
	openCtx, cancelOpen := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelOpen()
	session, err = open(openCtx)
	if err != nil {
		t.Fatalf("no session with a free slot: %v", err)
	}
	defer session.close()
	lock.Lock()
	held := heldAtLogin
	lock.Unlock()
	if count := runs(); count != 1 || held != cap(slots) || len(slots) != cap(slots)-1 {
		t.Fatalf("connecting ran ssh %d times, held %d of %d slots at login and %d after; want one run, every slot held while connecting, and its slot back after", count, held, cap(slots), len(slots))
	}
}

// The shared ssh admission the watcher and the diagnostic split (ssh_admission.go),
// here with grants the test hands out.
type pgFreezeHeartbeatTestAdmission struct {
	grants chan struct{}

	lock  sync.Mutex
	held  int
	hosts []string
}

func (self *pgFreezeHeartbeatTestAdmission) acquire(ctx context.Context, host string) (func() error, error) {
	select {
	case <-self.grants:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	self.lock.Lock()
	self.held += 1
	self.hosts = append(self.hosts, host)
	self.lock.Unlock()
	var once sync.Once
	return func() error {
		once.Do(func() {
			self.lock.Lock()
			self.held -= 1
			self.lock.Unlock()
			self.grants <- struct{}{}
		})
		return nil
	}, nil
}

func (self *pgFreezeHeartbeatTestAdmission) state() (int, []string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.held, slices.Clone(self.hosts)
}

// Opening a session goes through the shared ssh admission, as every monitor
// ssh does: while it is full no ssh starts, and a grant is held only while
// connecting.
func TestPgFreezeHeartbeatWaitsForTheSharedSshAdmission(t *testing.T) {
	admission := &pgFreezeHeartbeatTestAdmission{grants: make(chan struct{}, 1)}
	var lock sync.Mutex
	heldAtLogin := -1
	backend := newPgFreezeHeartbeatTestBackend(t, func() {
		held, _ := admission.state()
		lock.Lock()
		defer lock.Unlock()
		heldAtLogin = held
	})
	runs := pgFreezeHeartbeatTestFakeSsh(t, backend.address)
	open, _, _ := pgFreezeHeartbeatTestSshOpen(t, admission)

	fullCtx, cancelFull := context.WithTimeout(t.Context(), 300*time.Millisecond)
	session, err := open(fullCtx)
	cancelFull()
	if err == nil {
		session.close()
	}
	if count := runs(); err == nil || count != 0 {
		t.Fatalf("with the shared ssh admission full, opening ran ssh %d times (%v)", count, err)
	}

	admission.grants <- struct{}{}
	openCtx, cancelOpen := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelOpen()
	session, err = open(openCtx)
	if err != nil {
		t.Fatalf("no session with an admission grant: %v", err)
	}
	defer session.close()
	held, hosts := admission.state()
	lock.Lock()
	atLogin := heldAtLogin
	lock.Unlock()
	if count := runs(); count != 1 || atLogin != 1 || held != 0 || len(hosts) != 1 || hosts[0] != "pg-1" {
		t.Fatalf("connecting ran ssh %d times, held %d grants at login and %d after, for hosts %v; want one run, one grant for pg-1 while connecting, none after", count, atLogin, held, hosts)
	}
}
