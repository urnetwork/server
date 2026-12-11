// The pg-freeze write heartbeat (SIGNALS.md §2.2b). The continuous watcher
// rewrites one row of monitor_heartbeat every WriteInterval on its own
// PostgreSQL session, reached over the monitor's ssh to the pg-primary and a
// stdio forward to PostgreSQL on that host, never through PgBouncer, and keeps
// the writes that took FreezeThreshold or longer. A whole-database freeze
// holds every commit, this one's too, so the time its write takes measures the
// freeze; the row has no other writer, so a slow write is not a queue behind
// one relation's lock.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
)

// The tunables of the pg-freeze write heartbeat and of the probe that reads
// it. A zero field takes its default (DefaultPgFreezeHeartbeatSettings); a
// negative one is refused.
type PgFreezeHeartbeatSettings struct {
	// How often the sampler writes. A freeze shorter than this can fall
	// between two writes, and each write is one commit: 10 a second at the
	// default, about 2 KB/s of WAL.
	WriteInterval time.Duration
	// A write that takes this long or longer is a freeze: the one-second
	// floor of the duration log the heartbeat replaces.
	FreezeThreshold time.Duration
	// The session's statement_timeout and idle_in_transaction_session_timeout.
	// The server cancels a write that waits this long, so a frozen database
	// holds at most one of the sampler's writes, and the canceled write counts
	// as a freeze of at least this long. At least FreezeThreshold, so that a
	// freeze is measured before it is canceled.
	WriteTimeout time.Duration
	// How long the sampler waits for a write's answer. A commit already
	// waiting on its WAL flush cannot be canceled, so a storage freeze holds
	// the write past WriteTimeout until the flush completes, and the write
	// then measures it. A write with no answer by this time is abandoned with
	// its session and counts as a freeze of at least this long. A path that
	// dies ends the session sooner, through the ssh keepalive, as a failed
	// write. Longer than WriteTimeout.
	ResponseTimeout time.Duration
	// How long the sampler waits to open a new session after one fails or
	// cannot be opened, so that a database that refuses or drops sessions sees
	// at most one attempt per interval and abandoned sessions cannot pile up.
	ReconnectInterval time.Duration
	// How long opening a session may take, ssh and authentication included.
	ConnectTimeout time.Duration
	// How long closing a session may take before its transport is killed.
	CloseTimeout time.Duration
	// ssh's ServerAliveInterval (whole seconds) and ServerAliveCountMax on the
	// forward: a path that stops answering ends the session within their
	// product, so a dead network is a failed write, not a write that waits
	// out ResponseTimeout.
	SshAliveInterval time.Duration
	SshAliveCountMax int
	// The probe's cadence and the window it reads.
	Window time.Duration
	// How long the sampler keeps freezes and breaks. At least Window, so that
	// a check that runs late still sees its whole window.
	Retention time.Duration
	// One freeze this long in a window warns.
	AlertLength time.Duration
	// RepeatCount freezes of RepeatLength or longer in a window warn.
	RepeatLength time.Duration
	RepeatCount  int
}

// The policy is §2.2b's: a 1 s floor, 15-minute windows, and a warning for one
// freeze of 3 s or two of 2 s. A new value on every call.
func DefaultPgFreezeHeartbeatSettings() PgFreezeHeartbeatSettings {
	return PgFreezeHeartbeatSettings{
		WriteInterval:     100 * time.Millisecond,
		FreezeThreshold:   time.Second,
		WriteTimeout:      10 * time.Second,
		ResponseTimeout:   60 * time.Second,
		ReconnectInterval: 5 * time.Second,
		ConnectTimeout:    10 * time.Second,
		CloseTimeout:      5 * time.Second,
		SshAliveInterval:  5 * time.Second,
		SshAliveCountMax:  3,
		Window:            15 * time.Minute,
		Retention:         30 * time.Minute,
		AlertLength:       3 * time.Second,
		RepeatLength:      2 * time.Second,
		RepeatCount:       2,
	}
}

func (self PgFreezeHeartbeatSettings) withDefaults() PgFreezeHeartbeatSettings {
	defaults := DefaultPgFreezeHeartbeatSettings()
	for _, field := range []struct {
		value        *time.Duration
		defaultValue time.Duration
	}{
		{&self.WriteInterval, defaults.WriteInterval},
		{&self.FreezeThreshold, defaults.FreezeThreshold},
		{&self.WriteTimeout, defaults.WriteTimeout},
		{&self.ResponseTimeout, defaults.ResponseTimeout},
		{&self.ReconnectInterval, defaults.ReconnectInterval},
		{&self.ConnectTimeout, defaults.ConnectTimeout},
		{&self.CloseTimeout, defaults.CloseTimeout},
		{&self.SshAliveInterval, defaults.SshAliveInterval},
		{&self.Window, defaults.Window},
		{&self.Retention, defaults.Retention},
		{&self.AlertLength, defaults.AlertLength},
		{&self.RepeatLength, defaults.RepeatLength},
	} {
		if *field.value == 0 {
			*field.value = field.defaultValue
		}
	}
	if self.SshAliveCountMax == 0 {
		self.SshAliveCountMax = defaults.SshAliveCountMax
	}
	if self.RepeatCount == 0 {
		self.RepeatCount = defaults.RepeatCount
	}
	return self
}

func (self PgFreezeHeartbeatSettings) validate() error {
	for _, value := range []time.Duration{
		self.WriteInterval, self.FreezeThreshold, self.WriteTimeout, self.ResponseTimeout,
		self.ReconnectInterval, self.ConnectTimeout, self.CloseTimeout, self.SshAliveInterval,
		self.Window, self.Retention, self.AlertLength, self.RepeatLength,
	} {
		if value <= 0 {
			return fmt.Errorf("monitor: pg-freeze heartbeat durations must be positive")
		}
	}
	if self.SshAliveCountMax <= 0 || self.RepeatCount <= 0 {
		return fmt.Errorf("monitor: pg-freeze heartbeat counts must be positive")
	}
	if self.FreezeThreshold <= self.WriteInterval {
		return fmt.Errorf("monitor: pg-freeze heartbeat freeze threshold must exceed its write interval")
	}
	if self.WriteTimeout < self.FreezeThreshold || self.ResponseTimeout <= self.WriteTimeout {
		return fmt.Errorf("monitor: pg-freeze heartbeat timeouts must order freeze threshold <= write timeout < response timeout")
	}
	if self.Retention < self.Window {
		return fmt.Errorf("monitor: pg-freeze heartbeat retention must cover its window")
	}
	if self.SshAliveInterval%time.Second != 0 {
		return fmt.Errorf("monitor: pg-freeze heartbeat ssh alive interval must be whole seconds")
	}
	if _, err := pgStatementTimeoutMillis(self.WriteTimeout); err != nil {
		return fmt.Errorf("monitor: pg-freeze heartbeat write timeout: %w", err)
	}
	return nil
}

// Why the heartbeat's run of answered writes broke. Fixed words: these are
// the only text the heartbeat logs or publishes.
const (
	// no session could be opened
	pgFreezeHeartbeatReasonUnavailable = "heartbeat-session-unavailable"
	// the database or the transport failed a write
	pgFreezeHeartbeatReasonFailed = "heartbeat-write-failed"
	// the server canceled a write at WriteTimeout
	pgFreezeHeartbeatReasonCanceled = "heartbeat-write-canceled"
	// a write had no answer within ResponseTimeout
	pgFreezeHeartbeatReasonLost = "heartbeat-write-lost"
	// the heartbeat writes again after a break (diagnostics only)
	pgFreezeHeartbeatReasonWriting = "heartbeat-writing"
	// the sampler itself did not write for longer than a freeze (a suspended
	// process or a starved scheduler), so the time between went unobserved
	pgFreezeHeartbeatReasonPaused = "heartbeat-paused"
)

// One write that took FreezeThreshold or longer.
type pgFreezeHeartbeatFreeze struct {
	// when its answer arrived, on the monitor's clock: the release
	ended time.Time
	// how long it took: on the server, from the start of its transaction to
	// the end of its commit; for an unfinished write, on the monitor, from
	// sending it to its end
	length time.Duration
	// it did not finish: the server canceled it at WriteTimeout, or the
	// sampler abandoned it at ResponseTimeout, so length is a lower bound
	unfinished bool
}

// When the heartbeat's run of answered writes broke, and why.
type pgFreezeHeartbeatBreak struct {
	at     time.Time
	reason string
}

// One open heartbeat session: a single PostgreSQL connection.
type pgFreezeHeartbeatSession interface {
	// Writes the heartbeat row once and commits, and returns how long the
	// write and its commit took on the server.
	beat(ctx context.Context) (time.Duration, error)
	close()
}

type pgFreezeHeartbeatOpen func(ctx context.Context) (pgFreezeHeartbeatSession, error)

// The sampler. run writes until its context ends; snapshot reads what it saw.
type pgFreezeHeartbeat struct {
	settings    PgFreezeHeartbeatSettings
	open        pgFreezeHeartbeatOpen
	now         func() time.Time
	diagnostics io.Writer

	stateLock sync.Mutex
	running   bool
	// the start of the current unbroken run of answered writes; zero when
	// there is none
	coveredSince time.Time
	// the end of the last answered write of the current run
	lastEnd time.Time
	// the start of the write in flight; zero when none is
	inflightSince time.Time
	// answered writes since the sampler started
	beats   int64
	freezes []pgFreezeHeartbeatFreeze
	breaks  []pgFreezeHeartbeatBreak
	// the last reason written to diagnostics, so that a lasting fault is
	// logged once rather than at every reconnect
	logged string
}

func newPgFreezeHeartbeat(settings PgFreezeHeartbeatSettings, open pgFreezeHeartbeatOpen, now func() time.Time, diagnostics io.Writer) *pgFreezeHeartbeat {
	if now == nil {
		now = time.Now
	}
	if diagnostics == nil {
		diagnostics = io.Discard
	}
	return &pgFreezeHeartbeat{settings: settings.withDefaults(), open: open, now: now, diagnostics: diagnostics}
}

// What the sampler has seen.
type pgFreezeHeartbeatSnapshot struct {
	running       bool
	coveredSince  time.Time
	lastEnd       time.Time
	inflightSince time.Time
	beats         int64
	freezes       []pgFreezeHeartbeatFreeze
	breaks        []pgFreezeHeartbeatBreak
}

func (self *pgFreezeHeartbeat) snapshot() pgFreezeHeartbeatSnapshot {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return pgFreezeHeartbeatSnapshot{
		running:       self.running,
		coveredSince:  self.coveredSince,
		lastEnd:       self.lastEnd,
		inflightSince: self.inflightSince,
		beats:         self.beats,
		freezes:       slices.Clone(self.freezes),
		breaks:        slices.Clone(self.breaks),
	}
}

// Writes until ctx ends, and writes nothing once it has: a write in flight is
// canceled with it, and the session is closed before run returns. Settings
// that fail validation start nothing, and the probe reports the heartbeat
// stopped.
func (self *pgFreezeHeartbeat) run(ctx context.Context) {
	if self.settings.validate() != nil {
		self.log(pgFreezeHeartbeatReasonUnavailable, "")
		return
	}
	self.setRunning(true)
	defer self.setRunning(false)
	ticker := time.NewTicker(self.settings.WriteInterval)
	defer ticker.Stop()
	var session pgFreezeHeartbeatSession
	defer func() {
		if session != nil {
			session.close()
		}
	}()
	for {
		if session == nil {
			openCtx, cancel := context.WithTimeout(ctx, self.settings.ConnectTimeout)
			opened, err := self.open(openCtx)
			cancel()
			if err == nil && ctx.Err() != nil {
				opened.close()
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				self.broke(pgFreezeHeartbeatReasonUnavailable, "")
				if !pgFreezeHeartbeatWait(ctx, self.settings.ReconnectInterval) {
					return
				}
				continue
			}
			session = opened
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// a tick and the end can arrive together; the end wins
		if ctx.Err() != nil {
			return
		}
		start := self.begin()
		beatCtx, cancel := context.WithTimeout(ctx, self.settings.ResponseTimeout)
		elapsed, err := session.beat(beatCtx)
		lost := errors.Is(beatCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			self.answered(start, elapsed)
			continue
		}
		if ctx.Err() != nil {
			// stopping, not a fault of the database
			self.endInflight()
			return
		}
		// a write the server canceled at its timeout, or one with no answer
		// while its path stayed up, waited on the database
		sqlState := pgFreezeHeartbeatSqlState(err)
		switch {
		case lost:
			self.failed(start, pgFreezeHeartbeatReasonLost, "", true)
		case sqlState == "57014" || sqlState == "55P03":
			self.failed(start, pgFreezeHeartbeatReasonCanceled, sqlState, true)
		default:
			self.failed(start, pgFreezeHeartbeatReasonFailed, sqlState, false)
		}
		// an error can leave the session in an aborted transaction, so the
		// next write gets a new one
		session.close()
		session = nil
		if !pgFreezeHeartbeatWait(ctx, self.settings.ReconnectInterval) {
			return
		}
	}
}

func (self *pgFreezeHeartbeat) setRunning(running bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.running = running
	if !running {
		self.coveredSince = time.Time{}
		self.lastEnd = time.Time{}
		self.inflightSince = time.Time{}
	}
}

func (self *pgFreezeHeartbeat) begin() time.Time {
	start := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.inflightSince = start
	return start
}

func (self *pgFreezeHeartbeat) endInflight() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.inflightSince = time.Time{}
}

// A write that started at start was answered, and took elapsed on the server.
func (self *pgFreezeHeartbeat) answered(start time.Time, elapsed time.Duration) {
	end := self.now()
	recovered := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.inflightSince = time.Time{}
		if !self.lastEnd.IsZero() && self.settings.WriteInterval+self.settings.FreezeThreshold < start.Sub(self.lastEnd) {
			self.addBreak(start, pgFreezeHeartbeatReasonPaused)
		}
		if self.coveredSince.IsZero() {
			self.coveredSince = start
			recovered = self.logged != ""
			self.logged = ""
		}
		self.lastEnd = end
		self.beats += 1
		if self.settings.FreezeThreshold <= elapsed {
			self.freezes = append(self.freezes, pgFreezeHeartbeatFreeze{ended: end, length: elapsed})
		}
		self.prune(end)
	}()
	if recovered {
		fmt.Fprintf(self.diagnostics, "[monitor]pg-freeze %s\n", pgFreezeHeartbeatReasonWriting)
	}
}

// A write that started at start failed for reason. An unfinished write is also
// a freeze, of at least the time until it ended.
func (self *pgFreezeHeartbeat) failed(start time.Time, reason string, sqlState string, unfinished bool) {
	end := self.now()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.inflightSince = time.Time{}
		if unfinished && self.settings.FreezeThreshold <= end.Sub(start) {
			self.freezes = append(self.freezes, pgFreezeHeartbeatFreeze{ended: end, length: end.Sub(start), unfinished: true})
		}
		self.addBreak(end, reason)
		self.prune(end)
	}()
	self.log(reason, sqlState)
}

// The run of writes broke for reason without a write in flight.
func (self *pgFreezeHeartbeat) broke(reason string, sqlState string) {
	at := self.now()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.addBreak(at, reason)
		self.prune(at)
	}()
	self.log(reason, sqlState)
}

// Call with stateLock held.
func (self *pgFreezeHeartbeat) addBreak(at time.Time, reason string) {
	self.breaks = append(self.breaks, pgFreezeHeartbeatBreak{at: at, reason: reason})
	self.coveredSince = time.Time{}
	self.lastEnd = time.Time{}
}

// Drops what is older than Retention. Call with stateLock held.
func (self *pgFreezeHeartbeat) prune(now time.Time) {
	cutoff := now.Add(-self.settings.Retention)
	if i := sort.Search(len(self.freezes), func(i int) bool { return !self.freezes[i].ended.Before(cutoff) }); 0 < i {
		self.freezes = slices.Clone(self.freezes[i:])
	}
	if i := sort.Search(len(self.breaks), func(i int) bool { return !self.breaks[i].at.Before(cutoff) }); 0 < i {
		self.breaks = slices.Clone(self.breaks[i:])
	}
}

// Writes reason, and the SQLSTATE of a failed write, once until the heartbeat
// writes again. Only fixed words and a five-character code: no error text,
// which can carry names and values.
func (self *pgFreezeHeartbeat) log(reason string, sqlState string) {
	line := reason
	if sqlState != "" {
		line += " sqlstate=" + sqlState
	}
	self.stateLock.Lock()
	repeated := self.logged == line
	self.logged = line
	self.stateLock.Unlock()
	if !repeated {
		fmt.Fprintf(self.diagnostics, "[monitor]pg-freeze %s\n", line)
	}
}

var pgFreezeHeartbeatSqlStatePattern = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// The SQLSTATE of a PostgreSQL error, or "".
func pgFreezeHeartbeatSqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgFreezeHeartbeatSqlStatePattern.MatchString(pgErr.Code) {
		return pgErr.Code
	}
	return ""
}

// Waits for wait, or false when ctx ends first.
func pgFreezeHeartbeatWait(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// The window a probe reads, as the heartbeat saw it at now.
type pgFreezeHeartbeatObservation struct {
	// freezes that ended in the window
	freezes int
	// of them, the ones of RepeatLength or longer
	repeated int
	// of them, the unfinished ones, whose lengths are lower bounds
	unfinished int
	maxLength  time.Duration
	// why the window is not completely observed, sorted; empty when it is
	reasons []string
}

// Reduces a snapshot to the window that ends at now, by §2.2b's rules. A
// freeze is dated by its release, and the cutoff is inclusive. A write that is
// still waiting past the threshold is an unclosed freeze, whose length is not
// yet known, so it holds the window unknown rather than counting. The window
// is complete only when the run of answered writes began at or before its
// start and nothing broke it.
func observePgFreezeHeartbeat(snapshot pgFreezeHeartbeatSnapshot, now time.Time, settings PgFreezeHeartbeatSettings) pgFreezeHeartbeatObservation {
	observation := pgFreezeHeartbeatObservation{}
	cutoff := now.Add(-settings.Window)
	reasons := map[string]bool{}
	if !snapshot.running {
		reasons["heartbeat-stopped"] = true
	}
	if snapshot.coveredSince.IsZero() || snapshot.coveredSince.After(cutoff) {
		reasons["window-start-uncovered"] = true
	}
	if !snapshot.inflightSince.IsZero() {
		if settings.FreezeThreshold <= now.Sub(snapshot.inflightSince) {
			reasons["unclosed-window-freeze"] = true
		}
	} else if !snapshot.lastEnd.IsZero() && settings.WriteInterval+settings.FreezeThreshold < now.Sub(snapshot.lastEnd) {
		reasons["heartbeat-stalled"] = true
	}
	for _, heartbeatBreak := range snapshot.breaks {
		if !heartbeatBreak.at.Before(cutoff) && !heartbeatBreak.at.After(now) {
			reasons[heartbeatBreak.reason] = true
		}
	}
	for _, freeze := range snapshot.freezes {
		if freeze.ended.Before(cutoff) || freeze.ended.After(now) {
			continue
		}
		observation.freezes += 1
		if settings.RepeatLength <= freeze.length {
			observation.repeated += 1
		}
		if freeze.unfinished {
			observation.unfinished += 1
		}
		observation.maxLength = max(observation.maxLength, freeze.length)
	}
	for reason := range reasons {
		observation.reasons = append(observation.reasons, reason)
	}
	sort.Strings(observation.reasons)
	return observation
}

// One freeze of AlertLength, or RepeatCount of RepeatLength.
func (self pgFreezeHeartbeatObservation) warns(settings PgFreezeHeartbeatSettings) bool {
	return settings.AlertLength <= self.maxLength || settings.RepeatCount <= self.repeated
}

// The application name the heartbeat's session shows in pg_stat_activity.
const pgFreezeHeartbeatApplicationName = "urnetwork-monitor-heartbeat"

// One write and its commit, sent as one simple-protocol message so that the
// server runs it without waiting on the network, and the time from the start
// of the transaction to the end of the commit, measured by the server. The
// row is slot 0, the time and a count: no id.
const pgFreezeHeartbeatBeatSql = `BEGIN;
SELECT set_config('urnetwork.monitor_heartbeat_start', ((extract(epoch FROM clock_timestamp()) * 1000000)::bigint)::text, false);
INSERT INTO monitor_heartbeat (heartbeat_slot, beat_time, beat_count)
VALUES (0, now() AT TIME ZONE 'utc', 1)
ON CONFLICT (heartbeat_slot) DO UPDATE
SET beat_time = EXCLUDED.beat_time, beat_count = monitor_heartbeat.beat_count + 1;
COMMIT;
SELECT (extract(epoch FROM clock_timestamp()) * 1000000)::bigint - current_setting('urnetwork.monitor_heartbeat_start')::bigint;`

// A heartbeat session on one pgx connection.
type pgFreezeHeartbeatPgSession struct {
	conn         *pgx.Conn
	closeTimeout time.Duration
}

// Opens config's connection with the heartbeat's session limits. config must
// come from pgx.ParseConfig; it is changed.
func openPgFreezeHeartbeatPgSession(ctx context.Context, config *pgx.ConnConfig, settings PgFreezeHeartbeatSettings) (pgFreezeHeartbeatSession, error) {
	writeMillis, err := pgStatementTimeoutMillis(settings.WriteTimeout)
	if err != nil {
		return nil, err
	}
	config.RuntimeParams = map[string]string{
		"application_name":                    pgFreezeHeartbeatApplicationName,
		"statement_timeout":                   strconv.FormatInt(writeMillis, 10),
		"idle_in_transaction_session_timeout": strconv.FormatInt(writeMillis, 10),
	}
	// A write whose context ends is interrupted by a deadline on the
	// connection, never by a cancel request; the statement timeout ends it on
	// the server.
	config.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.DeadlineContextWatcherHandler{Conn: conn.Conn()}
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	return &pgFreezeHeartbeatPgSession{conn: conn, closeTimeout: settings.CloseTimeout}, nil
}

func (self *pgFreezeHeartbeatPgSession) beat(ctx context.Context) (time.Duration, error) {
	results, err := self.conn.PgConn().Exec(ctx, pgFreezeHeartbeatBeatSql).ReadAll()
	if err != nil {
		return 0, err
	}
	if len(results) == 0 {
		return 0, errors.New("pg-freeze heartbeat: no result")
	}
	last := results[len(results)-1]
	if last.Err != nil {
		return 0, last.Err
	}
	if len(last.Rows) != 1 || len(last.Rows[0]) != 1 {
		return 0, errors.New("pg-freeze heartbeat: unexpected result shape")
	}
	micros, err := strconv.ParseInt(string(last.Rows[0][0]), 10, 64)
	if err != nil || micros < 0 {
		return 0, errors.New("pg-freeze heartbeat: unexpected elapsed time")
	}
	return time.Duration(micros) * time.Microsecond, nil
}

func (self *pgFreezeHeartbeatPgSession) close() {
	ctx, cancel := context.WithTimeout(context.Background(), self.closeTimeout)
	defer cancel()
	self.conn.Close(ctx)
}

// A connection carried on a command's standard input and output, as
// `ssh -W localhost:5432 host` carries one: the command is the transport, and
// closing the connection ends it.
type pgFreezeHeartbeatStdioConn struct {
	cmd       *exec.Cmd
	reader    *os.File
	writer    *os.File
	exited    chan struct{}
	exitGrace time.Duration
	closeOnce sync.Once
}

// Starts cmd with its standard input and output as the connection, and its
// standard error discarded: the command's messages are not the heartbeat's to
// log.
func startPgFreezeHeartbeatStdioConn(cmd *exec.Cmd, exitGrace time.Duration) (*pgFreezeHeartbeatStdioConn, error) {
	childStdin, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	reader, childStdout, err := os.Pipe()
	if err != nil {
		childStdin.Close()
		writer.Close()
		return nil, err
	}
	cmd.Stdin = childStdin
	cmd.Stdout = childStdout
	cmd.Stderr = nil
	err = cmd.Start()
	// the child holds its own copies
	childStdin.Close()
	childStdout.Close()
	if err != nil {
		writer.Close()
		reader.Close()
		return nil, err
	}
	conn := &pgFreezeHeartbeatStdioConn{cmd: cmd, reader: reader, writer: writer, exited: make(chan struct{}), exitGrace: exitGrace}
	go func() {
		defer close(conn.exited)
		conn.cmd.Wait()
	}()
	return conn, nil
}

func (self *pgFreezeHeartbeatStdioConn) Read(b []byte) (int, error)  { return self.reader.Read(b) }
func (self *pgFreezeHeartbeatStdioConn) Write(b []byte) (int, error) { return self.writer.Write(b) }

// Ends the command: its input closes, and it is killed if it has not exited
// within exitGrace.
func (self *pgFreezeHeartbeatStdioConn) Close() error {
	self.closeOnce.Do(func() {
		self.writer.Close()
		self.reader.Close()
		timer := time.NewTimer(self.exitGrace)
		defer timer.Stop()
		select {
		case <-self.exited:
		case <-timer.C:
			self.cmd.Process.Kill()
			<-self.exited
		}
	})
	return nil
}

func (self *pgFreezeHeartbeatStdioConn) LocalAddr() net.Addr  { return pgFreezeHeartbeatStdioAddr{} }
func (self *pgFreezeHeartbeatStdioConn) RemoteAddr() net.Addr { return pgFreezeHeartbeatStdioAddr{} }

func (self *pgFreezeHeartbeatStdioConn) SetDeadline(t time.Time) error {
	return errors.Join(self.reader.SetReadDeadline(t), self.writer.SetWriteDeadline(t))
}

func (self *pgFreezeHeartbeatStdioConn) SetReadDeadline(t time.Time) error {
	return self.reader.SetReadDeadline(t)
}

func (self *pgFreezeHeartbeatStdioConn) SetWriteDeadline(t time.Time) error {
	return self.writer.SetWriteDeadline(t)
}

type pgFreezeHeartbeatStdioAddr struct{}

func (pgFreezeHeartbeatStdioAddr) Network() string { return "stdio" }
func (pgFreezeHeartbeatStdioAddr) String() string  { return "stdio" }

// A pgx configuration that reaches PostgreSQL through the connection command
// makes: no lookup, no TLS (the command is the secure channel), and none of
// the PG* environment's other hosts or parameters.
func pgFreezeHeartbeatStdioConfig(command func() *exec.Cmd, port int, user, password, database string, settings PgFreezeHeartbeatSettings) (*pgx.ConnConfig, error) {
	if port <= 0 || 65535 < port {
		return nil, errors.New("pg-freeze heartbeat: invalid PostgreSQL port")
	}
	config, err := pgx.ParseConfig("sslmode=disable")
	if err != nil {
		return nil, err
	}
	config.Host = "localhost"
	config.Port = uint16(port)
	config.User = user
	config.Password = password
	config.Database = database
	config.ConnectTimeout = settings.ConnectTimeout
	config.TLSConfig = nil
	config.Fallbacks = nil
	config.ValidateConnect = nil
	config.AfterConnect = nil
	config.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		return []string{host}, nil
	}
	// One transport per session. pgx dials again only to send a cancel request
	// when an interrupted write closes the session; the statement timeout
	// already ends that write on the server, and a second `ssh -W` would not
	// wait for the monitor's per-host ssh slots.
	var dialed atomic.Bool
	config.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !dialed.CompareAndSwap(false, true) {
			return nil, errors.New("pg-freeze heartbeat: the session already has its transport")
		}
		return startPgFreezeHeartbeatStdioConn(command(), settings.CloseTimeout)
	}
	return config, nil
}

// Opens heartbeat sessions on the single enabled pg-primary: ssh to it as
// every other monitor read does, and its stdio forward to PostgreSQL's own
// port on that host, with the monitor's pg.yml credentials. An absent,
// ambiguous or excluded primary opens nothing.
func newPgFreezeHeartbeatSshOpen(cfg *monitorConfig, excludedHosts []string, settings PgFreezeHeartbeatSettings) pgFreezeHeartbeatOpen {
	limiter := cfg.remoteCommands
	if limiter == nil {
		limiter = newHostCommandLimiter(maxConcurrentRemoteCommandsPerHost)
	}
	return func(ctx context.Context) (pgFreezeHeartbeatSession, error) {
		primaries := cfg.hostsWithRole("pg-primary")
		if len(primaries) != 1 {
			return nil, errors.New("pg-freeze heartbeat: no single pg-primary")
		}
		primary := primaries[0]
		if slices.Contains(excludedHosts, primary.name) {
			return nil, errors.New("pg-freeze heartbeat: the pg-primary is excluded")
		}
		addr := primary.addr(cfg.addressMode)
		if addr == "" {
			return nil, errors.New("pg-freeze heartbeat: the pg-primary has no address")
		}
		sshUser := cfg.activeSshUser()
		if strings.TrimSpace(primary.sshUser) != "" {
			sshUser = primary.sshUser
		}
		keyPaths := cfg.sshKeyPaths
		if 0 < len(primary.sshKeyPaths) {
			keyPaths = primary.sshKeyPaths
		}
		connectTimeout := cfg.sshConnectTimeout
		if connectTimeout <= 0 {
			connectTimeout = settings.ConnectTimeout
		}
		args := sshOptionArgs(connectTimeout, keyPaths)
		args = append(args,
			"-o", fmt.Sprintf("ServerAliveInterval=%d", int(settings.SshAliveInterval/time.Second)),
			"-o", fmt.Sprintf("ServerAliveCountMax=%d", settings.SshAliveCountMax),
			"-o", "ExitOnForwardFailure=yes",
			"-W", fmt.Sprintf("localhost:%d", cfg.pgPort),
			fmt.Sprintf("%s@%s", sshUser, addr),
		)
		config, err := pgFreezeHeartbeatStdioConfig(func() *exec.Cmd {
			return exec.Command("ssh", args...)
		}, cfg.pgPort, cfg.pgUser, cfg.pgPassword, cfg.pgDb, settings)
		if err != nil {
			return nil, err
		}
		// Connecting is an ssh handshake like every monitor command, so it waits
		// for one of the monitor's per-host ssh slots (conn.go) and gives it
		// back once the session is open: the open session's forward runs no
		// command.
		release, err := limiter.acquire(ctx, addr)
		if err != nil {
			return nil, err
		}
		defer release()
		// and the shared admission the watcher and the diagnostic split
		// (ssh_admission.go), taken and given back as the runner does
		var releaseShared func() error
		if cfg.sharedSshAdmission != nil {
			releaseShared, err = cfg.sharedSshAdmission.acquire(ctx, primary.name)
			if err != nil {
				return nil, &sshAdmissionUnavailableError{err: err, phase: sshAdmissionFailureAcquire}
			}
		}
		session, err := openPgFreezeHeartbeatPgSession(ctx, config, settings)
		if releaseShared != nil {
			if releaseErr := releaseShared(); releaseErr != nil {
				if session != nil {
					session.close()
				}
				return nil, errors.Join(err, &sshAdmissionUnavailableError{err: releaseErr, phase: sshAdmissionFailureRelease})
			}
		}
		return session, err
	}
}

// Binds a registered pg-freeze signal to a new write heartbeat for one run
// loop, and returns the heartbeat for the loop to run and stop. A monitor whose
// Source stands in for every remote observation runs no heartbeat unless a
// test gives it sessions (openPgFreezeHeartbeat); its signal then reports that
// the heartbeat is stopped.
func (self *Monitor) preparePgFreezeHeartbeat(signals []Signal) ([]Signal, *pgFreezeHeartbeat) {
	for i, signal := range signals {
		adapter, ok := signal.(*signalAdapter)
		if !ok {
			continue
		}
		if _, ok := adapter.probe.(pgFreezeProbe); !ok {
			continue
		}
		open := self.openPgFreezeHeartbeat
		if open == nil {
			if self.settings.Source != nil {
				return signals, nil
			}
			open = newPgFreezeHeartbeatSshOpen(configFromSignalSettings(self.settings), self.settings.ExcludedHosts, self.settings.PostgreSQL.FreezeHeartbeat)
		}
		heartbeat := newPgFreezeHeartbeat(self.settings.PostgreSQL.FreezeHeartbeat, open, self.settings.Now, os.Stderr)
		bound := slices.Clone(signals)
		bound[i] = &signalAdapter{
			number: adapter.number,
			key:    adapter.key,
			name:   adapter.name,
			probe:  pgFreezeProbe{heartbeat: heartbeat},
			accept: adapter.accept,
		}
		return bound, heartbeat
	}
	return signals, nil
}
