// The early access programs' waitlist, members and pause (mmm SIDECAR-BETA.md
// §3 and §6, its HANDOFF.md §4.1 and §5; the tables are server's
// early_access_schema.go). The Burner and Bot beta is the program "sidecar".
//
// One row per network and program: waitlisted, with the time it asked, or
// admitted, with when and how (the daily job in request order or by its random
// draw, or by hand). An admitted row is the beta flag: account state, not
// device state. Asking again while on the list keeps the place. Leaving
// deletes the row, waitlisted or admitted, with no tombstone, so asking again
// joins at the end. The row goes with its network (deletedNetworkTables).
//
// The place in line (SB-3) is real. The position is 1 plus the waitlisted rows
// ahead in the daily job's first-come order, (request_time, network_id), a
// range count on the waitlist's index at each read. The number waiting is the
// program's waitlisted rows, kept per program for
// EarlyAccessSettings.WaitingCacheTtl. Neither is rounded, padded or estimated
// (G3), and a kept count is read again whenever it is below the place it is
// shown with, so a place never reads as past the end of the line. A place only
// goes down: a new request's time is after every waiting request's, taken under
// a per-program lock, so whatever the api hosts' clocks say it joins behind
// everyone on the list, and rows ahead only leave (admitted, left or deleted).
//
// The pause is a database switch per program with a reason key (capacity,
// fixing or review), never free text, so the waiting line stays approved copy.
// Readers see it through a cache kept for EarlyAccessSettings.PauseCacheTtl,
// like the onboarding experiments' pause (onboarding_results_model.go), so a
// pause reaches every process within a minute without a config publish. The
// daily job reads it in its own transaction (GetEarlyAccessPauseInTx).
//
// The routes refuse guests using bound sign-in methods. Nothing here stores or reads an
// address, an email, a device or a platform (§6). The caches are safe for
// concurrent use and hold no state lock across a database read.
package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

// A row's states.
const (
	EarlyAccessStateWaitlisted = "waitlisted"
	EarlyAccessStateAdmitted   = "admitted"
)

// How an admitted row got in: the daily job's request order, its random draw,
// or by hand (review accounts, staff, testers; Q8).
const (
	EarlyAccessAdmitPathDailyFifo   = "daily_fifo"
	EarlyAccessAdmitPathDailyRandom = "daily_random"
	EarlyAccessAdmitPathManual      = "manual"
)

// Why admission is paused: the approved, translated reason keys (spec §3).
const (
	EarlyAccessPauseReasonCapacity = "capacity"
	EarlyAccessPauseReasonFixing   = "fixing"
	EarlyAccessPauseReasonReview   = "review"
)

var (
	// the program key is not a lower-case identifier within
	// EarlyAccessSettings.ProgramMaxLength
	ErrEarlyAccessProgramKey = errors.New("early access: the program key is not valid")
	// early_access.yml sets no such program, sets it wrongly, or sets it off
	ErrEarlyAccessProgramClosed = errors.New("early access: the program is not open")
	ErrEarlyAccessPauseReason   = errors.New("early access: the pause reason is none of capacity, fixing and review")
	ErrEarlyAccessAdmitPath     = errors.New("early access: the admit path is none of daily_fifo, daily_random and manual")
	// a daily path admits only a network on the list
	ErrEarlyAccessNotWaitlisted = errors.New("early access: the network is not on the program's waitlist")
	// Only the daily draw can admit an account from the queue.
	errEarlyAccessWaitlisted = errors.New("early access: manual admission requires a network outside the waitlist")
)

// The waitlist's and the pause's tunables.
type EarlyAccessSettings struct {
	// Logger for config and cache failures. Nil uses the process logger.
	Log connect.Logger
	// The longest program key, in characters. The tables' program columns are
	// varchar(32), so a change is a migration.
	ProgramMaxLength int
	// How long a process keeps a program's pause switch before it reads it
	// again: a pause or resume reaches every process within it (Q7: live
	// within a minute).
	PauseCacheTtl time.Duration
	// How long a process keeps a program's number waiting (HANDOFF.md §5:
	// cached 60 s per program).
	WaitingCacheTtl time.Duration
	// How long one read of either cache may take.
	CacheReadTimeout time.Duration
	// After a failed read with nothing kept, how long the cache answers
	// unknown before it reads again, so a failing database is not read on
	// every request.
	CacheRetryInterval time.Duration
	// The step a new request's time takes past the newest waiting request's
	// when the clock does not pass it: PostgreSQL's timestamp resolution, the
	// least step that still orders after.
	RequestTimeStep time.Duration
	// Q-SB-20 starts this interval at the approved UTC readout.
	// Only the fixed policy default authorizes retirement.
	ReadoutRetention time.Duration
}

// Resolve the process default at construction for an unconfigured owner.
func (self *EarlyAccessSettings) logger() connect.Logger {
	if self.Log != nil {
		return self.Log
	}
	return connect.DefaultLogger()
}

// A new instance on every call.
func DefaultEarlyAccessSettings() *EarlyAccessSettings {
	return &EarlyAccessSettings{
		ProgramMaxLength:   32,
		ReadoutRetention:   60 * 24 * time.Hour,
		PauseCacheTtl:      60 * time.Second,
		WaitingCacheTtl:    60 * time.Second,
		CacheReadTimeout:   5 * time.Second,
		CacheRetryInterval: 5 * time.Second,
		RequestTimeStep:    time.Microsecond,
	}
}

// A network's row in a program.
type NetworkEarlyAccess struct {
	NetworkId server.Id `json:"network_id"`
	Program   string    `json:"program"`
	// waitlisted or admitted
	State string `json:"state"`
	// when the network asked; nil for a network admitted by hand that never
	// asked
	RequestTime *time.Time `json:"request_time,omitempty"`
	// nil while waitlisted
	AdmitTime *time.Time `json:"admit_time,omitempty"`
	// daily_fifo, daily_random or manual; "" while waitlisted
	AdmitPath string `json:"admit_path,omitempty"`
	// the UTC day of the daily run that admitted it; nil while waitlisted and
	// for a hand admission
	AdmitRunDate *time.Time `json:"admit_run_date,omitempty"`
}

// Whether the row is a member: the beta flag.
func (self *NetworkEarlyAccess) Admitted() bool {
	return self != nil && self.State == EarlyAccessStateAdmitted
}

// A program's pause switch.
type EarlyAccessPause struct {
	Program string `json:"program"`
	Paused  bool   `json:"paused"`
	// capacity, fixing or review while paused; "" otherwise
	Reason string `json:"reason,omitempty"`
	// when the switch last changed; zero when it never has
	UpdateTime time.Time `json:"update_time"`
}

// A waiting network's place in line (SB-3): both live counts.
type EarlyAccessPlace struct {
	// 1 plus the waitlisted rows ahead of it in request order
	Position int64 `json:"position"`
	// the program's waitlisted rows, never fewer than Position
	Waiting int64 `json:"waiting"`
}

// Reject keys outside the schema before accessing any shared state.
func checkEarlyAccessProgramKey(program string, settings *EarlyAccessSettings) error {
	if !earlyAccessProgramPattern.MatchString(program) || settings.ProgramMaxLength < len(program) {
		return ErrEarlyAccessProgramKey
	}
	return nil
}

// Decode the nullable admission fields without inventing a request time.
func scanNetworkEarlyAccess(row pgx.Row, networkId server.Id, program string) (*NetworkEarlyAccess, error) {
	access := &NetworkEarlyAccess{
		NetworkId: networkId,
		Program:   program,
	}
	var admitPath *string
	err := row.Scan(&access.State, &access.RequestTime, &access.AdmitTime, &admitPath, &access.AdmitRunDate)
	if err != nil {
		return nil, err
	}
	if admitPath != nil {
		access.AdmitPath = *admitPath
	}
	return access, nil
}

// The network's row in the program, read in the caller's transaction, or nil
// when it has none.
func GetNetworkEarlyAccessInTx(ctx context.Context, tx server.PgTx, networkId server.Id, program string) *NetworkEarlyAccess {
	access, err := scanNetworkEarlyAccess(tx.QueryRow(
		ctx,
		`
			SELECT state, request_time, admit_time, admit_path, admit_run_date
			FROM network_early_access
			WHERE network_id = $1 AND program = $2
		`,
		networkId,
		program,
	), networkId, program)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	return access
}

// The network's row in the program, or nil when it has none.
func GetNetworkEarlyAccess(ctx context.Context, networkId server.Id, program string) (access *NetworkEarlyAccess) {
	server.Tx(ctx, func(tx server.PgTx) {
		access = GetNetworkEarlyAccessInTx(ctx, tx, networkId, program)
	}, server.OptReadOnly())
	return
}

// Puts the network on the program's waitlist at now, and answers its row and
// whether this call put it there. A network already on the list keeps its
// place, and a member stays one: both answer their row as it is.
//
// A program early_access.yml does not open (absent, set wrongly or off) is
// refused with ErrEarlyAccessProgramClosed. The new row's request time is now,
// or just after the program's newest waiting request when the clock does not
// pass it; requests of one program take a transaction lock in turn, so a new
// request always joins behind everyone on the list and no place goes up.
func RequestNetworkEarlyAccess(
	ctx context.Context,
	networkId server.Id,
	program string,
	now time.Time,
) (access *NetworkEarlyAccess, joined bool, returnErr error) {
	settings := DefaultEarlyAccessSettings()
	if err := checkEarlyAccessProgramKey(program, settings); err != nil {
		return nil, false, err
	}
	if programConfig := EarlyAccess().Program(program); programConfig == nil || !programConfig.Open() {
		return nil, false, ErrEarlyAccessProgramClosed
	}
	server.Tx(ctx, func(tx server.PgTx) {
		// one request of the program at a time, until commit: the newest time
		// read below stays the newest while this row joins
		lockEarlyAccessProgramInTx(ctx, tx, program)
		joined = false
		access = GetNetworkEarlyAccessInTx(ctx, tx, networkId, program)
		if access != nil {
			return
		}
		var newestRequestTime *time.Time
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT max(request_time)
				FROM network_early_access
				WHERE program = $1 AND state = 'waitlisted'
			`,
			program,
		).Scan(&newestRequestTime))
		requestTime := now.UTC().Truncate(time.Microsecond)
		if newestRequestTime != nil && !requestTime.After(*newestRequestTime) {
			requestTime = newestRequestTime.Add(settings.RequestTimeStep)
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_early_access (network_id, program, state, request_time)
				VALUES ($1, $2, 'waitlisted', $3)
			`,
			networkId,
			program,
			requestTime,
		))
		access = &NetworkEarlyAccess{
			NetworkId:   networkId,
			Program:     program,
			State:       EarlyAccessStateWaitlisted,
			RequestTime: &requestTime,
		}
		joined = true
	}, server.TxReadCommitted)
	return
}

// Takes the network off the program, waitlisted or admitted: deletes its row,
// with no tombstone, and answers the row it deleted, or nil when there was
// none. Asking again joins at the end. Leaving needs no open program, so a
// network can always leave.
func LeaveNetworkEarlyAccess(ctx context.Context, networkId server.Id, program string) (left *NetworkEarlyAccess) {
	server.Tx(ctx, func(tx server.PgTx) {
		left = nil
		access, err := scanNetworkEarlyAccess(tx.QueryRow(
			ctx,
			`
				DELETE FROM network_early_access
				WHERE network_id = $1 AND program = $2
				RETURNING state, request_time, admit_time, admit_path, admit_run_date
			`,
			networkId,
			program,
		), networkId, program)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		left = access
	})
	return
}

// Admits the network to the program in the caller's transaction, and answers
// its row and whether this call admitted it. A member stays as it is.
//
// The daily draw and the confirmed operator action hold the program lock.
// The draw alone can move a waiting row. A hand admission can only insert a
// new member, without a request time or run date (QD-1994).
func admitNetworkEarlyAccessInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	program string,
	admitPath string,
	runDate time.Time,
	now time.Time,
) (*NetworkEarlyAccess, bool, error) {
	settings := DefaultEarlyAccessSettings()
	if err := checkEarlyAccessProgramKey(program, settings); err != nil {
		return nil, false, err
	}
	switch admitPath {
	case EarlyAccessAdmitPathDailyFifo, EarlyAccessAdmitPathDailyRandom, EarlyAccessAdmitPathManual:
	default:
		return nil, false, ErrEarlyAccessAdmitPath
	}
	admitTime := now.UTC().Truncate(time.Microsecond)
	if admitPath == EarlyAccessAdmitPathManual {
		// a network not on the list joins as a member; a row already there is
		// locked and read below
		inserted := false
		result, err := tx.Query(
			ctx,
			`
				INSERT INTO network_early_access (network_id, program, state, admit_time, admit_path)
				VALUES ($1, $2, 'admitted', $3, 'manual')
				ON CONFLICT (network_id, program) DO NOTHING
				RETURNING network_id
			`,
			networkId,
			program,
			admitTime,
		)
		server.WithPgResult(result, err, func() {
			inserted = result.Next()
		})
		if inserted {
			return &NetworkEarlyAccess{
				NetworkId: networkId,
				Program:   program,
				State:     EarlyAccessStateAdmitted,
				AdmitTime: &admitTime,
				AdmitPath: EarlyAccessAdmitPathManual,
			}, true, nil
		}
	}
	access, err := scanNetworkEarlyAccess(tx.QueryRow(
		ctx,
		`
			SELECT state, request_time, admit_time, admit_path, admit_run_date
			FROM network_early_access
			WHERE network_id = $1 AND program = $2
			FOR UPDATE
		`,
		networkId,
		program,
	), networkId, program)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, ErrEarlyAccessNotWaitlisted
	}
	server.Raise(err)
	if access.State == EarlyAccessStateAdmitted {
		// already a member
		return access, false, nil
	}
	if admitPath == EarlyAccessAdmitPathManual {
		return nil, false, errEarlyAccessWaitlisted
	}
	day := runDate.UTC()
	admitRunDate := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_early_access
			SET state = 'admitted', admit_time = $3, admit_path = $4, admit_run_date = $5
			WHERE network_id = $1 AND program = $2
		`,
		networkId,
		program,
		admitTime,
		admitPath,
		admitRunDate,
	))
	access.State = EarlyAccessStateAdmitted
	access.AdmitTime = &admitTime
	access.AdmitPath = admitPath
	access.AdmitRunDate = &admitRunDate
	return access, true, nil
}

// The network's position in the program's line, live, or 0 when it is not
// waitlisted: 1 plus the waitlisted rows ahead of it in (request_time,
// network_id) order, a range count on the waitlist's index.
func getEarlyAccessPosition(ctx context.Context, networkId server.Id, program string) (position int64) {
	server.Db(ctx, func(conn server.PgConn) {
		err := conn.QueryRow(
			ctx,
			`
				SELECT 1 + (
					SELECT count(*)
					FROM network_early_access ahead
					WHERE
						ahead.program = mine.program AND
						ahead.state = 'waitlisted' AND
						(ahead.request_time, ahead.network_id) < (mine.request_time, mine.network_id)
				)
				FROM network_early_access mine
				WHERE mine.network_id = $1 AND mine.program = $2 AND mine.state = 'waitlisted'
			`,
			networkId,
			program,
		).Scan(&position)
		if errors.Is(err, pgx.ErrNoRows) {
			position = 0
			return
		}
		server.Raise(err)
	})
	return
}

// The program's waitlisted rows, live.
func countEarlyAccessWaiting(ctx context.Context, program string) (waiting int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT count(*)
				FROM network_early_access
				WHERE program = $1 AND state = 'waitlisted'
			`,
			program,
		).Scan(&waiting))
	})
	return
}

// The program's number waiting through the process's cache, and whether it
// could be read. A count is never made up: when no read has succeeded, the
// answer is unknown.
func GetEarlyAccessWaiting(ctx context.Context, program string, now time.Time) (int64, bool) {
	return earlyAccessWaitingCache.get(ctx, program, now)
}

// The network's place in the program's line while it is waitlisted, or nil
// when it is not on the list or the number waiting cannot be read. The
// position is read live. The number waiting comes from the cache unless the
// kept count is below the position, which means it was read before the
// network joined: then both are read again, the count first, so the position
// read after it is never past it (rows only join behind and leave).
func GetEarlyAccessPlace(ctx context.Context, networkId server.Id, program string, now time.Time) *EarlyAccessPlace {
	waiting, waitingOk := earlyAccessWaitingCache.get(ctx, program, now)
	position := getEarlyAccessPosition(ctx, networkId, program)
	if position == 0 {
		return nil
	}
	if !waitingOk || waiting < position {
		waiting, waitingOk = earlyAccessWaitingCache.read(ctx, program, now)
		if !waitingOk {
			return nil
		}
		position = getEarlyAccessPosition(ctx, networkId, program)
		if position == 0 || waiting < position {
			return nil
		}
	}
	return &EarlyAccessPlace{
		Position: position,
		Waiting:  waiting,
	}
}

// The program's pause switch, read in the caller's transaction. A program
// that was never paused answers not paused.
func GetEarlyAccessPauseInTx(ctx context.Context, tx server.PgTx, program string) *EarlyAccessPause {
	pause := &EarlyAccessPause{
		Program: program,
	}
	var reason *string
	err := tx.QueryRow(
		ctx,
		`
			SELECT paused, pause_reason, update_time
			FROM early_access_state
			WHERE program = $1
		`,
		program,
	).Scan(&pause.Paused, &reason, &pause.UpdateTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return pause
	}
	server.Raise(err)
	if reason != nil {
		pause.Reason = *reason
	}
	return pause
}

// Serialize changes to the program's queue and operational switches.
// Writers must use read committed. The lock statement takes a snapshot
// before it waits, so repeatable read could miss its predecessor's commit.
func lockEarlyAccessProgramInTx(ctx context.Context, tx server.PgTx, program string) {
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('early_access_request:' || $1, 0))`, program))
}

// Both automatic and manual admissions consume capacity.
func earlyAccessMembersInTx(ctx context.Context, tx server.PgTx, program string) (members int) {
	server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM network_early_access WHERE program=$1 AND state='admitted'`, program).Scan(&members))
	return
}

// A full program shows capacity until a place opens. It never overwrites a
// deliberate pause or requires an operator to resume after someone leaves.
func readEarlyAccessPause(ctx context.Context, program string) (pause *EarlyAccessPause) {
	server.Tx(ctx, func(tx server.PgTx) {
		pause = GetEarlyAccessPauseInTx(ctx, tx, program)
		config := EarlyAccess().Program(program)
		if !pause.Paused && config != nil && config.Open() && config.MaxMembers <= earlyAccessMembersInTx(ctx, tx, program) {
			pause.Paused = true
			pause.Reason = EarlyAccessPauseReasonCapacity
		}
	}, server.OptReadOnly())
	return
}

// The program's pause switch through the process's cache, and whether it
// could be read; a pause or resume in another process shows within
// EarlyAccessSettings.PauseCacheTtl.
func GetEarlyAccessPause(ctx context.Context, program string, now time.Time) (*EarlyAccessPause, bool) {
	return earlyAccessPauseCache.get(ctx, program, now)
}

// Pauses admission to the program for reason, a key: capacity, fixing or
// review. A pause already set takes the new reason. This process sees it at
// once; others within EarlyAccessSettings.PauseCacheTtl.
func PauseEarlyAccess(ctx context.Context, program string, reason string, now time.Time) error {
	if err := checkEarlyAccessProgramKey(program, DefaultEarlyAccessSettings()); err != nil {
		return err
	}
	switch reason {
	case EarlyAccessPauseReasonCapacity, EarlyAccessPauseReasonFixing, EarlyAccessPauseReasonReview:
	default:
		return ErrEarlyAccessPauseReason
	}
	setEarlyAccessPause(ctx, program, &reason, now)
	return nil
}

// Resumes admission to the program. This process sees it at once; others
// within EarlyAccessSettings.PauseCacheTtl.
func ResumeEarlyAccess(ctx context.Context, program string, now time.Time) error {
	if err := checkEarlyAccessProgramKey(program, DefaultEarlyAccessSettings()); err != nil {
		return err
	}
	setEarlyAccessPause(ctx, program, nil, now)
	return nil
}

// Sets the switch: paused for a reason, or not paused for nil.
func setEarlyAccessPause(ctx context.Context, program string, reason *string, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		lockEarlyAccessProgramInTx(ctx, tx, program)
		setEarlyAccessPauseInTx(ctx, tx, program, reason, now)
	}, server.TxReadCommitted)
	earlyAccessPauseCache.invalidate(program)
}

// The operator confirms the digest while holding the same program lock.
func setEarlyAccessPauseInTx(ctx context.Context, tx server.PgTx, program string, reason *string, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
				INSERT INTO early_access_state (program, paused, pause_reason, update_time)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (program) DO UPDATE
				SET paused = $2, pause_reason = $3, update_time = $4
			`,
		program,
		reason != nil,
		reason,
		now.UTC().Truncate(time.Microsecond),
	))
}

// A value per key read from the database and kept for a time to live. A read
// past it reads again while other callers keep getting the kept value until
// the new one lands. A failed read keeps the old value and reads again after
// the retry interval; with nothing kept it answers unknown until then.
// invalidate makes the next read read again, and a read under way when it is
// called lands nothing. Safe for concurrent use; no state lock is held during
// a read.
type earlyAccessCache[V any] struct {
	log           connect.Logger
	ttl           time.Duration
	readTimeout   time.Duration
	retryInterval time.Duration
	label         string
	readValue     func(ctx context.Context, key string) V

	stateLock sync.Mutex
	entries   map[string]*earlyAccessCacheEntry[V]
}

// Cache state for one program, guarded by its owning cache.
type earlyAccessCacheEntry[V any] struct {
	value V
	kept  bool
	// when the kept value was read, or when the last read failed with
	// nothing kept; zero after invalidate
	readTime   time.Time
	reading    bool
	generation uint64
}

// A cache owns its program entries and uses the caller's read bounds.
func newEarlyAccessCache[V any](
	label string,
	ttl time.Duration,
	settings *EarlyAccessSettings,
	readValue func(ctx context.Context, key string) V,
) *earlyAccessCache[V] {
	return &earlyAccessCache[V]{
		log:           settings.logger(),
		ttl:           ttl,
		readTimeout:   settings.CacheReadTimeout,
		retryInterval: settings.CacheRetryInterval,
		label:         label,
		readValue:     readValue,
		entries:       map[string]*earlyAccessCacheEntry[V]{},
	}
}

// The key's value as of now, and whether there is one.
func (self *earlyAccessCache[V]) get(ctx context.Context, key string, now time.Time) (V, bool) {
	return self.load(ctx, key, now, false)
}

// Force a fresh count if another request joined after the cached count.
func (self *earlyAccessCache[V]) read(ctx context.Context, key string, now time.Time) (V, bool) {
	return self.load(ctx, key, now, true)
}

// Claim a refresh in the same critical section as the expiry decision.
func (self *earlyAccessCache[V]) load(ctx context.Context, key string, now time.Time, force bool) (V, bool) {
	self.stateLock.Lock()
	entry := self.entryWithLock(key)
	ttl := self.ttl
	if !entry.kept {
		ttl = self.retryInterval
	}
	if entry.reading || (!force && !entry.readTime.IsZero() && now.Sub(entry.readTime) < ttl) {
		value, kept := entry.value, entry.kept
		self.stateLock.Unlock()
		return value, kept
	}
	entry.reading = true
	generation := entry.generation
	self.stateLock.Unlock()

	value, err := func() (value V, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.readTimeout)
		defer cancel()
		value = self.readValue(readCtx, key)
		return
	}()

	if err != nil {
		// Publish the failed refresh and release the lock before logging.
		defer self.log.Warningf("[early_access] failed to refresh %s for %s: %v", self.label, key, err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if entry.generation == generation {
		entry.reading = false
	}
	if err != nil {
		if entry.generation == generation {
			if entry.kept {
				// read again after the retry interval, not at once
				entry.readTime = now.Add(self.retryInterval - self.ttl)
			} else {
				entry.readTime = now
			}
		}
		return entry.value, entry.kept
	}
	if entry.generation == generation {
		entry.value = value
		entry.kept = true
		entry.readTime = now
	}
	return value, true
}

// Makes the key's next read read again; a read under way lands nothing.
func (self *earlyAccessCache[V]) invalidate(key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry := self.entryWithLock(key)
	entry.generation += 1
	entry.readTime = time.Time{}
	entry.reading = false
}

// Find or initialize a program under the cache lock.
func (self *earlyAccessCache[V]) entryWithLock(key string) *earlyAccessCacheEntry[V] {
	entry, ok := self.entries[key]
	if !ok {
		entry = &earlyAccessCacheEntry[V]{}
		self.entries[key] = entry
	}
	return entry
}

// The process's caches, one entry per program.
var (
	earlyAccessPauseCache = func() *earlyAccessCache[*EarlyAccessPause] {
		settings := DefaultEarlyAccessSettings()
		return newEarlyAccessCache("pause", settings.PauseCacheTtl, settings, readEarlyAccessPause)
	}()
	earlyAccessWaitingCache = func() *earlyAccessCache[int64] {
		settings := DefaultEarlyAccessSettings()
		return newEarlyAccessCache("number waiting", settings.WaitingCacheTtl, settings, countEarlyAccessWaiting)
	}()
)
