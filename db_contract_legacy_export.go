// The export-and-drop of the contract tables' legacy partition: the fallback
// that returns the legacy's disk at once when the contract horizon reaper does
// not empty it in time (owner decision 2026-12-03, as insurance; nothing runs
// without the owner's go). `bringyourctl db contract-legacy-export <step>`.
//
// # What it does
//
// The reaper deletes a contract with its dependent rows, and the capture
// trigger copies a credit-bearing one's usage into st_provider_usage_archive in
// the same statement. This does the same for the whole legacy partition at
// once: it archives what the trigger would archive, keeps what the reaper would
// keep (and what the owner's parameters keep), and drops the rest with the
// leaves that hold it.
//
// # Why the capture is staged, not written to the archive
//
// The archive must not hold a contract that is still live:
//   - every SN epoch read that overlaps the contract's close time refuses the
//     whole epoch ("has both live and archived usage", model/st_provider_usage.go);
//   - the capture trigger's INSERT has no ON CONFLICT, so every delete of that
//     contract fails with a unique violation: the reaper stops;
//   - the archive is append-only (its guard refuses DELETE), so a capture
//     written there could not be undone.
//
// So the rows are captured into staged leaves outside the archive's tree,
// which nothing reads. The swap attaches them as their weeks' leaves in the
// transaction that detaches the legacy: every read sees a contract live before
// it and archived after it, never both and never neither, whether or not its
// epoch is recorded. Undoing the capture is dropping the staged leaves.
//
// A week's leaf may already hold rows (the reaper's captures, or the prober
// retention's). The staged leaf takes those rows too, and replaces the leaf. A
// log trigger on the leaf records each row added since, so none is missed.
//
// # The steps, each resumable, each undone by undo until the first drop
//
//	prepare  the work schema, the staged leaves, the log triggers, the bound
//	         checks that let the swap attach without a scan, and the first
//	         keep selection, before the first row is captured
//	capture  id-range batches of the legacy's credit-bearing contracts into
//	         the staged leaves; then the leaves' own rows; then the log
//	keep     the keep selection again, the small legacy leaves with the kept
//	         contracts' rows in all six tables, and their removal from the
//	         staged leaves
//	check    every batch committed, the staged rows and their digests equal to
//	         what was captured, and the swap's attaches rehearsed
//	swap     one transaction: the six legacy leaves out, the kept ones in, the
//	         weeks' leaves out, the staged ones in, after a last comparison
//	         under the locks; a trigger freezes the detached leaves
//	verify   after the swap, over the detached, frozen leaves: every row
//	         counted, every captured row's digest compared
//	drop     one detached table, by name, with the owner's go and the verified
//	         row count typed
//	finish   the tool's triggers, checks and schemas removed, after the drops
//	undo     from any step before the first drop; after a swap the first undo
//	         takes the swap back and a second removes the rest. A run captured
//	         by the tool of before 2026-12-22 that verify refuses, with more
//	         rows in the archive than the legacy held: undo twice, then run
//	         again with this one
//
// # What stays, and why nothing is lost
//
// The keep set (keepRules) is selected before the first capture and again before
// the swap. A contract outside the first selection was terminal before the
// capture began, and a terminal contract's outcome, close time and usage never
// change (the contract usage guard), so the capture reads it whole. Anything
// that becomes due to be kept since is in the second selection, which the swap
// repeats under its locks and refuses on any difference. The first selection
// only counts what a rule keeps until a set time (an operator block's points),
// and the contracts below the first week, which no batch captures and the
// reaper may yet delete: each may be gone by the second, and the rest are kept
// then. The kept rows are compared with their copies under those locks,
// so no write between the copy and the swap is lost.
//
// The swap writes no row. It waits until every snapshot that predates its last
// copy has ended, so no transaction misses a copied row after it.
//
// # Locks and bounds
//
// Every statement is bounded by StatementTimeout (at most 60 s). A batch is one
// short read committed transaction. Nothing queues behind a vacuum or a
// transaction older than the admission's age (db_contract_partition_admission.go):
// a step that would waits and tries again, or reports why. The swap's and the
// undo's ACCESS EXCLUSIVE locks are a bounded blip as the C1 swap's: a wait of
// at most SwapLockTimeout, and at most SwapWorkTimeout under the locks (a
// transaction_timeout), together under PgLockTimeout, so no application
// statement that queues behind them fails. They run from the database's own
// network (MaxRoundTrip): their checks are statements of their own.
//
// The work relations live in two schemas of their own. The maintenance task's
// REINDEX rotation and the registry see the public schema only, so neither
// touches a staged or a detached leaf.
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// the state, the staged leaves and the kept leaves until the swap
	contractLegacyExportSchema = "contract_legacy_export"
	// the detached leaves after it
	contractLegacyExportOldSchema = "contract_legacy_export_old"
	// on each week's leaf, and after the swap on its replacement: every row
	// added to the archive there
	contractLegacyExportLogTrigger = "contract_legacy_export_log"
	// the checks that prove a bound to ATTACH without a scan
	contractLegacyExportBound = "contract_legacy_export_bound"
	// on each detached leaf: refuses every write, so what verify read is what a
	// drop removes or an undo attaches
	contractLegacyExportFrozenTrigger = "contract_legacy_export_frozen"
)

// A step that returns space or writes none of note, as newBytes of a gate.
const contractLegacyExportWritesNone = int64(-1)

// Serializes the steps: a session lock, so a killed run releases it.
const contractLegacyExportLockKey = 0x75726c6567657870

// What the operator and the host around the run attest. The tool reads what it
// can from the database; these are outside it.
type ContractLegacyExportGates struct {
	// when they were read
	At time.Time
	// free bytes on the database host's data filesystem
	FreeBytes int64
	// the deploy lock this run holds, as its owner line
	DeployLock string
	// how long the SN25 validator stays idle
	ValidatorIdle time.Duration
	// the owner's go for the drop: the words, when, and who relayed them
	OwnerGo string
}

// Settings. Zero policies (Policy, SN) refuse rather than default.
type ContractLegacyExportSettings struct {
	// The first archive week captured, a Monday 00:00 UTC. Every contract of
	// the legacy minted before it is kept, so few may be left there.
	FromWeek time.Time
	// The most contracts kept.
	MaxKeepContracts int64
	// The reaper's horizon and close settle time. A contract minted or closed
	// within them is kept unless DropWithinHorizon.
	Horizon         time.Duration
	CloseSettleTime time.Duration
	// Owner decision F4: contracts inside the horizon go too. MinCloseAge still
	// holds.
	DropWithinHorizon bool
	// Never drop a contract that closed less than this long ago, whatever else.
	MinCloseAge time.Duration
	// Owner decision F3. The first epoch the extender amendment covers, as the
	// SN25 owner signs it off; zero takes every epoch not recorded as covered.
	// An amended epoch reads its contracts' live rows, so a contract that
	// closed inside one that is not recorded, less SnMargin, is kept.
	SnAmendedFromEpoch int64
	SnMargin           time.Duration
	// The reaper's payment and block rules at the selection's time
	// (model.ContractLegacyExportPolicyAt).
	Policy *ContractLegacyExportPolicy

	// A capture or merge batch: its rows, adapted to its duration.
	BatchRows           int64
	MinBatchRows        int64
	TargetBatchDuration time.Duration
	MaxRowsPerSecond    float64
	// Rows of the archive log applied per statement.
	LogRows int64
	// Kept contracts copied per statement.
	KeepBatchContracts int64
	// The id window a verify statement reads, by mint time.
	VerifyWindow    time.Duration
	MinVerifyWindow time.Duration
	// Bounds every statement, and every lock wait outside the swap.
	StatementTimeout time.Duration
	LockTimeout      time.Duration
	// Admission of every exclusive request.
	LockSettings  ContractPartitionLockSettings
	LockAttempts  int
	LockRetryWait time.Duration
	// The swap's and the undo's locks: the wait for them, the most they are held
	// (the whole of it, not each statement), and the most that the checks under
	// them may take when rehearsed outside.
	SwapLockTimeout time.Duration
	SwapWorkTimeout time.Duration
	MaxLockedCheck  time.Duration
	SwapAttempts    int
	SwapRetryWait   time.Duration
	SnapshotWait    time.Duration
	// The most a round trip to the database may take for the swap and its undo.
	MaxRoundTrip time.Duration
	// The swap waits for this long without a row archived into the captured
	// weeks: whatever deletes contracts (the reaper, the prober retention) must
	// rest, since the swap copies nothing under its locks.
	QuietTime        time.Duration
	CancelRoutine    bool
	DropWorkTimeout  time.Duration
	MaxKeepDiffRows  int64
	MaxOfficialBytes int64

	// Free space kept after the capture, and what one archived row takes.
	FloorBytes  int64
	BytesPerRow int64
	// Gates. The validator must be idle for MinValidatorIdle when an exclusive
	// step starts, and for MinValidatorLeft at each attempt at its locks.
	GatesMaxAge      time.Duration
	MinValidatorIdle time.Duration
	MinValidatorLeft time.Duration
	// A leaf at or over XidAgeMax (or MxidAgeMax) is left to its vacuum: the
	// swap waits for it, and no vacuum of it is cancelled.
	XidAgeMax         int64
	MxidAgeMax        int64
	DbXidAgeMax       int64
	MaxTransactionAge time.Duration
	// how often the capture reads what else runs on the database
	ActivityInterval time.Duration

	// Stops a capture between batches; zero runs to the end.
	MaxDuration time.Duration
	// Prints the statements and runs none.
	DryRun bool
	Logf   func(string, ...any)

	// Tests only.
	Hooks *ContractLegacyExportHooks
}

// What the contract horizon reaper keeps by at one time: its payment and block
// rules.
type ContractLegacyExportPolicy struct {
	Now time.Time
	// a sweep's completed payment discharges it once it completed before this
	PaymentDischargeTime time.Time
	// the operator blocks whose points can still be awarded, [start, end)
	BlockPointsWindowStarts []time.Time
	BlockPointsWindowEnds   []time.Time
}

// Tests only: called at named points of a step. A panic there stands for a
// killed process.
type ContractLegacyExportHooks struct {
	// after a batch, keep table or window committed
	Committed func(step string, count int)
	// inside a transaction, before its commit
	BeforeCommit func(ctx context.Context, tx PgTx, step string)
	// under the swap's or the undo's locks, before the checks
	UnderLock func(ctx context.Context, tx PgTx, step string)
	// before each attempt at the swap's or the undo's locks
	BeforeLock func(ctx context.Context, step string, attempt int)
	// after a drop's transaction committed: an error stands for the commit's
	// answer lost past its bound (PgCommitTimeout) after the server committed
	AfterCommit func(ctx context.Context, step string) error
	// the clock the gates and the closed windows read
	Now func() time.Time
}

const gibibyte = int64(1) << 30

func DefaultContractLegacyExportSettings() *ContractLegacyExportSettings {
	return &ContractLegacyExportSettings{
		MaxKeepContracts: 20_000,
		Horizon:          18 * 24 * time.Hour,
		// model.DefaultContractHorizonSettings' CloseSettleTime
		CloseSettleTime: 2 * time.Hour,
		// past the prober's eight generations, the audit rollup's three days and
		// the payments' seven
		MinCloseAge: 8 * 24 * time.Hour,
		SnMargin:    providerUsageArchiveSnFloorMargin,

		BatchRows:           250_000,
		MinBatchRows:        1_000,
		TargetBatchDuration: 8 * time.Second,
		MaxRowsPerSecond:    30_000,
		LogRows:             20_000,
		KeepBatchContracts:  2_000,
		VerifyWindow:        15 * time.Minute,
		MinVerifyWindow:     time.Second,
		StatementTimeout:    60 * time.Second,
		LockTimeout:         contractStepLockTimeout,
		LockSettings:        ContractPartitionLockSettings{MaxTransactionAge: contractStepMaxTransactionAge},
		LockAttempts:        contractStepAttempts,
		LockRetryWait:       contractStepRetryInterval,

		// as the C1 swap's bounds, with room for the checks under the locks: the
		// wait and the work together stay under PgLockTimeout
		SwapLockTimeout:  1200 * time.Millisecond,
		SwapWorkTimeout:  700 * time.Millisecond,
		MaxLockedCheck:   350 * time.Millisecond,
		SwapAttempts:     2 * contractSwapAttempts,
		SwapRetryWait:    contractSwapRetryInterval,
		SnapshotWait:     30 * time.Minute,
		MaxRoundTrip:     2 * time.Millisecond,
		QuietTime:        10 * time.Second,
		DropWorkTimeout:  10 * time.Second,
		MaxKeepDiffRows:  20_000,
		MaxOfficialBytes: 30 * gibibyte,

		FloorBytes: 1000 * gibibyte,
		// st_provider_usage_archive_w20261102 on 2026-11-29: 87.43M rows in 32
		// GiB with its indexes
		BytesPerRow:      393,
		GatesMaxAge:      10 * time.Minute,
		MinValidatorIdle: 15 * time.Minute,
		MinValidatorLeft: 2 * time.Minute,
		// the rebuild rounds' 400M (owner 2026-11-29) raised to 600M for the
		// swap (owner 2026-12-08): the six leaves' freeze cycles rarely leave
		// all of them under 400M at once, and 600M still leaves 200M
		// transaction ids before an autovacuum_freeze_max_age of 800M starts
		// its anti-wraparound pass, for verify and the drops of the detached
		// leaves
		XidAgeMax:         600_000_000,
		MxidAgeMax:        200_000_000,
		DbXidAgeMax:       1_000_000_000,
		MaxTransactionAge: 10 * time.Minute,
		ActivityInterval:  5 * time.Second,
	}
}

const contractLegacyExportMaxStatementTimeout = 60 * time.Second

// The least MinCloseAge and SnMargin an operator may set.
const (
	contractLegacyExportMinCloseAgeFloor = 7 * 24 * time.Hour
	contractLegacyExportMinSnMargin      = 24 * time.Hour
)

// Refuses settings outside the tool's bounds.
func (self *ContractLegacyExportSettings) Validate() error {
	var problems []string
	refuse := func(refused bool, format string, args ...any) {
		if refused {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	refuse(self.FromWeek.IsZero() || !PartitionGranularityWeekly.RangeStart(self.FromWeek).Equal(self.FromWeek), "the first captured week %s is not a Monday 00:00 UTC", self.FromWeek)
	refuse(self.MaxKeepContracts < 1 || 200_000 < self.MaxKeepContracts, "the keep bound %d is outside 1 to 200,000", self.MaxKeepContracts)
	refuse(self.Horizon < ContractDayRetentionFloor, "the horizon %s is below the reaper's floor %s", self.Horizon, ContractDayRetentionFloor)
	refuse(self.CloseSettleTime < 0, "the close settle time %s is negative", self.CloseSettleTime)
	refuse(self.MinCloseAge < contractLegacyExportMinCloseAgeFloor, "the least close age %s is below %s", self.MinCloseAge, contractLegacyExportMinCloseAgeFloor)
	refuse(self.SnMargin < contractLegacyExportMinSnMargin, "the SN margin %s is below %s", self.SnMargin, contractLegacyExportMinSnMargin)
	refuse(self.SnAmendedFromEpoch < 0, "the amended epoch %d is negative", self.SnAmendedFromEpoch)
	refuse(self.StatementTimeout <= 0 || contractLegacyExportMaxStatementTimeout < self.StatementTimeout, "the statement bound %s is outside (0, %s]", self.StatementTimeout, contractLegacyExportMaxStatementTimeout)
	refuse(self.LockTimeout <= 0 || time.Second < self.LockTimeout, "the lock wait %s is outside (0, 1s]", self.LockTimeout)
	refuse(self.SwapLockTimeout <= 0 || PgLockTimeout <= self.SwapLockTimeout+self.MaxLockedCheck, "the swap's lock wait %s with its checks %s reaches the application's %s bound", self.SwapLockTimeout, self.MaxLockedCheck, PgLockTimeout)
	refuse(self.SwapWorkTimeout <= self.MaxLockedCheck || 5*time.Second < self.SwapWorkTimeout, "the swap's work bound %s is outside (%s, 5s]", self.SwapWorkTimeout, self.MaxLockedCheck)
	refuse(self.MaxLockedCheck <= 0 || self.MaxRoundTrip <= 0, "the bounds of the checks under the locks (%s) and of a round trip (%s) must be positive", self.MaxLockedCheck, self.MaxRoundTrip)
	refuse(self.MinBatchRows < 1 || self.BatchRows < self.MinBatchRows, "the batch sizes %d and %d are out of order", self.MinBatchRows, self.BatchRows)
	refuse(!(0 < self.MaxRowsPerSecond), "the rate %g is not positive", self.MaxRowsPerSecond)
	refuse(self.MinVerifyWindow <= 0 || self.VerifyWindow < self.MinVerifyWindow, "the verify windows %s and %s are out of order", self.MinVerifyWindow, self.VerifyWindow)
	refuse(self.LockSettings.MaxTransactionAge <= 0 || self.LockAttempts < 1 || self.SwapAttempts < 1, "the admission's transaction age and attempts must be positive")
	refuse(self.FloorBytes < 500*gibibyte, "the free space floor %d is below 500 GiB", self.FloorBytes)
	refuse(self.BytesPerRow < 1 || self.LogRows < 1 || self.KeepBatchContracts < 1 || self.MaxKeepDiffRows < 1, "a size is not positive")
	if 0 < len(problems) {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func (self *ContractLegacyExportSettings) logf(format string, args ...any) {
	if self.Logf != nil {
		self.Logf(format, args...)
	}
}

func (self *ContractLegacyExportSettings) nowUtc() time.Time {
	if self.Hooks != nil && self.Hooks.Now != nil {
		return self.Hooks.Now()
	}
	return NowUtc()
}

func (self *ContractLegacyExportSettings) committed(step string, count int) {
	if self.Hooks != nil && self.Hooks.Committed != nil {
		self.Hooks.Committed(step, count)
	}
}

func (self *ContractLegacyExportSettings) beforeCommit(ctx context.Context, tx PgTx, step string) {
	if self.Hooks != nil && self.Hooks.BeforeCommit != nil {
		self.Hooks.BeforeCommit(ctx, tx, step)
	}
}

// Refused: a check that must hold before a step, with the reason. Nothing
// changed.
type ContractLegacyExportRefusal struct {
	Step     string
	Problems []string
}

func (self *ContractLegacyExportRefusal) Error() string {
	return fmt.Sprintf("%s refused: %s", self.Step, strings.Join(self.Problems, "; "))
}

func contractLegacyExportRefused(step string, problems ...string) error {
	if len(problems) == 0 {
		return nil
	}
	return &ContractLegacyExportRefusal{Step: step, Problems: problems}
}

// The UTC windows in which no exclusive step of the export starts, as the
// rebuild rounds and the legacy compaction keep them: the weekly payout, the
// nightly deploy and the day leaves' midnight. "" when none holds at now.
func contractLegacyExportClosedWindow(now time.Time) string {
	now = now.UTC()
	minute := now.Hour()*60 + now.Minute()
	switch weekday := now.Weekday(); {
	case weekday == time.Saturday && 22*60 <= minute, weekday == time.Sunday && minute < 16*60:
		return "the weekly payout (Saturday 22:00Z to Sunday 16:00Z)"
	case 18*60 <= minute && minute < 19*60+30:
		return "the nightly deploy (18:00Z to 19:30Z)"
	case 23*60+45 <= minute, minute < 20:
		return "the day leaves' midnight (23:45Z to 00:20Z)"
	default:
		return ""
	}
}

// Why the attested gates do not admit a live step now. exclusive steps take
// ACCESS EXCLUSIVE on a live table or drop one. newBytes is what the step still
// writes before it ends, and contractLegacyExportWritesNone for a step that
// returns space or writes none of note: the floor is asked of neither, since a
// full disk is what the drop, the undo and the swap are for.
func (self *ContractLegacyExportSettings) gateProblems(gates *ContractLegacyExportGates, exclusive bool, newBytes int64) (problems []string) {
	now := self.nowUtc()
	if gates == nil || gates.At.IsZero() {
		return []string{"the host's gates (free space, deploy lock, validator) were not attested"}
	}
	if age := now.Sub(gates.At); self.GatesMaxAge < age || age < -time.Minute {
		problems = append(problems, fmt.Sprintf("the host's gates were read %s ago, past %s", age.Round(time.Second), self.GatesMaxAge))
	}
	if strings.TrimSpace(gates.DeployLock) == "" {
		problems = append(problems, "this run holds no deploy lock")
	}
	if newBytes < 0 {
		// no floor
	} else if gates.FreeBytes <= 0 {
		problems = append(problems, "the free space is unknown")
	} else if gates.FreeBytes-newBytes < self.FloorBytes {
		problems = append(problems, fmt.Sprintf(
			"%d GiB free less %d GiB still to write is under the %d GiB floor",
			gates.FreeBytes/gibibyte, newBytes/gibibyte, self.FloorBytes/gibibyte,
		))
	}
	if exclusive {
		if gates.ValidatorIdle < self.MinValidatorIdle {
			problems = append(problems, fmt.Sprintf("the validator is idle for %s, under %s", gates.ValidatorIdle, self.MinValidatorIdle))
		}
		if window := contractLegacyExportClosedWindow(now); window != "" {
			problems = append(problems, "inside "+window)
		}
	}
	return
}

// Why an attempt at an exclusive step's locks no longer goes: it may come an
// hour after the gates were attested.
func (self *ContractLegacyExportSettings) attemptProblems(gates *ContractLegacyExportGates) (problems []string) {
	now := self.nowUtc()
	if window := contractLegacyExportClosedWindow(now); window != "" {
		problems = append(problems, "inside "+window)
	}
	if left := gates.At.Add(gates.ValidatorIdle).Sub(now); left < self.MinValidatorLeft {
		problems = append(problems, fmt.Sprintf("the validator's idle time ends in %s, under %s", left.Round(time.Second), self.MinValidatorLeft))
	}
	return
}

// Runs callback in one read committed maintenance transaction with the tool's
// bounds, and returns its failure. The statements of an id batch read their
// rows with bitmap scans, as the reaper's do, and compile nothing.
func (self *ContractLegacyExportSettings) tx(ctx context.Context, callback func(PgTx)) error {
	return contractPartitionTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(self.StatementTimeout)))
		RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(self.LockTimeout)))
		RaisePgResult(tx.Exec(ctx, `SET LOCAL jit = off`))
		for _, setting := range contractLegacyExportSessionSql {
			RaisePgResult(tx.Exec(ctx, setting))
		}
		callback(tx)
	})
}

// A row prints the same on both sides of every comparison.
var contractLegacyExportSessionSql = []string{
	`SET LOCAL DateStyle = 'ISO, MDY'`,
	`SET LOCAL IntervalStyle = 'postgres'`,
	`SET LOCAL TimeZone = 'UTC'`,
	`SET LOCAL plan_cache_mode = force_custom_plan`,
}

// A statement that names its rows by a short id range or a list of ids: each
// heap page once, in block order, with prefetch (the reaper's
// contractHorizonBitmapSettings).
var contractLegacyExportBitmapSql = []string{
	`SET LOCAL enable_seqscan = off`,
	`SET LOCAL enable_indexscan = off`,
	`SET LOCAL effective_io_concurrency = 64`,
}

func contractLegacyExportRead(ctx context.Context, callback func(PgConn)) error {
	return partitionRegistryRun(func() {
		MaintenanceDb(ctx, callback)
	})
}

// Runs a step alone: a session advisory lock on a direct session, released by
// the session's end however it ends.
func contractLegacyExportLocked(ctx context.Context, step string, run func() error) (err error) {
	conn, err := AcquireMaintenanceDbConn(ctx)
	if err != nil {
		return err
	}
	released := false
	defer func() {
		if !released {
			conn.Release()
		}
	}()
	var locked bool
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, int64(contractLegacyExportLockKey)).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return contractLegacyExportRefused(step, "another step of the export runs")
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), PgPingTimeout)
		defer cancel()
		var unlocked bool
		if unlockErr := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, int64(contractLegacyExportLockKey)).Scan(&unlocked); unlockErr != nil || !unlocked {
			// the session's end releases it
			physical := conn.Hijack()
			released = true
			physical.Close(unlockCtx)
		}
	}()
	return run()
}

// What the database refuses a live step for, whatever the step: a base backup
// or a replica reading it, a prepared transaction, an index build on the
// relations, or a transaction id age past the wraparound margin.
const contractLegacyExportActivitySql = `
	SELECT
		(SELECT count(*) FROM pg_stat_replication),
		(SELECT count(*) FROM pg_stat_progress_basebackup),
		(SELECT count(*) FROM pg_prepared_xacts WHERE database = current_database()),
		(SELECT count(*) FROM pg_stat_progress_create_index AS build WHERE build.datid = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND build.relid IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name)),
		(SELECT max(age(datfrozenxid)) FROM pg_database),
		(SELECT coalesce(max(extract(epoch FROM clock_timestamp() - activity.xact_start)), 0)::float8 FROM pg_stat_activity AS activity
			WHERE activity.datname = current_database() AND activity.backend_type = 'client backend' AND activity.pid <> pg_backend_pid())
`

// What the read found. Tests present what no test session can make.
type contractLegacyExportActivity struct {
	replicas int64
	backups  int64
	prepared int64
	builds   int64
	xidAge   int64
	// the oldest client transaction
	oldest time.Duration
}

// Sees what each read found, and returns what the gates judge. Nil in
// production.
var contractLegacyExportActivityObserved func(activity contractLegacyExportActivity) contractLegacyExportActivity

// Why the database refuses a live step. A client transaction older than
// MaxTransactionAge refuses only an exclusive one, whose copies every older
// snapshot must have ended before.
func (self *ContractLegacyExportSettings) databaseProblems(ctx context.Context, relations []string, exclusive bool) (problems []string, err error) {
	var activity contractLegacyExportActivity
	var oldest float64
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, contractLegacyExportActivitySql, relations).Scan(&activity.replicas, &activity.backups, &activity.prepared, &activity.builds, &activity.xidAge, &oldest))
	})
	if err != nil {
		return nil, err
	}
	activity.oldest = time.Duration(oldest * float64(time.Second))
	if contractLegacyExportActivityObserved != nil {
		activity = contractLegacyExportActivityObserved(activity)
	}
	if 0 < activity.replicas || 0 < activity.backups {
		problems = append(problems, fmt.Sprintf("a backup or a replica reads the database (%d base backups, %d replication sessions)", activity.backups, activity.replicas))
	}
	if 0 < activity.prepared {
		problems = append(problems, fmt.Sprintf("%d prepared transactions", activity.prepared))
	}
	if 0 < activity.builds {
		problems = append(problems, fmt.Sprintf("%d index builds on the export's relations", activity.builds))
	}
	if self.DbXidAgeMax <= activity.xidAge {
		problems = append(problems, fmt.Sprintf("a database is %d transaction ids old, past %d", activity.xidAge, self.DbXidAgeMax))
	}
	if exclusive && self.MaxTransactionAge < activity.oldest {
		problems = append(problems, fmt.Sprintf("a client transaction is %s old, past %s", activity.oldest.Round(time.Second), self.MaxTransactionAge))
	}
	return
}

// The leaves whose transaction id age leaves them to their vacuum, by name.
func (self *ContractLegacyExportSettings) xidAgeProblems(ctx context.Context, relations []string) (problems []string, err error) {
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		result, queryErr := conn.Query(ctx, `
			SELECT relation.oid::regclass::text, age(relation.relfrozenxid)::bigint, mxid_age(relation.relminmxid)::bigint
			FROM pg_class AS relation
			WHERE relation.oid IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name) AND relation.relkind = 'r'
			ORDER BY 1`, relations)
		WithPgResult(result, queryErr, func() {
			for result.Next() {
				var name string
				var xidAge, mxidAge int64
				Raise(result.Scan(&name, &xidAge, &mxidAge))
				if self.leftToVacuum(xidAge, mxidAge) {
					problems = append(problems, fmt.Sprintf("%s is %d transaction ids and %d multixacts old, left to its vacuum", name, xidAge, mxidAge))
				}
			}
		})
	})
	return
}

// Whether a leaf this old is left to its vacuum: at or over XidAgeMax, or at
// or over MxidAgeMax.
func (self *ContractLegacyExportSettings) leftToVacuum(xidAge int64, mxidAge int64) bool {
	return self.XidAgeMax <= xidAge || self.MxidAgeMax <= mxidAge
}

// Whether a run is in progress, and its state.
type contractLegacyExportRun struct {
	RunId    string
	Step     string
	Cutover  Id
	From     Id
	FromWeek time.Time
	// the keep rule's close time: contracts closed at or after it stay
	KeepCloseTime time.Time
	// contracts minted at or after it stay; the zero id keeps none for it
	KeepMintId Id
	// the transaction id of the last transaction that wrote a copied row
	CopiesXid string
}

// The steps, in order.
const (
	contractLegacyExportPreparing = "preparing"
	contractLegacyExportPrepared  = "prepared"
	contractLegacyExportCaptured  = "captured"
	contractLegacyExportKept      = "kept"
	contractLegacyExportChecked   = "checked"
	contractLegacyExportSwapped   = "swapped"
	contractLegacyExportVerified  = "verified"
	contractLegacyExportDropping  = "dropping"
)

var contractLegacyExportSteps = []string{
	contractLegacyExportPreparing,
	contractLegacyExportPrepared,
	contractLegacyExportCaptured,
	contractLegacyExportKept,
	contractLegacyExportChecked,
	contractLegacyExportSwapped,
	contractLegacyExportVerified,
	contractLegacyExportDropping,
}

func contractLegacyExportStepAtLeast(step string, least string) bool {
	return slices.Index(contractLegacyExportSteps, least) <= slices.Index(contractLegacyExportSteps, step)
}

// The run in progress, nil when there is none.
func readContractLegacyExportRun(ctx context.Context, conn PgQuerier) (run *contractLegacyExportRun) {
	var exists bool
	Raise(conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, contractLegacyExportSchema+".run").Scan(&exists))
	if !exists {
		return nil
	}
	run = &contractLegacyExportRun{}
	err := conn.QueryRow(ctx, `SELECT run_id::text, step, cutover_id, from_id, from_week, keep_close_time, keep_mint_id, copies_xid FROM contract_legacy_export.run`).
		Scan(&run.RunId, &run.Step, &run.Cutover, &run.From, &run.FromWeek, &run.KeepCloseTime, &run.KeepMintId, &run.CopiesXid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	Raise(err)
	run.FromWeek = run.FromWeek.UTC()
	run.KeepCloseTime = run.KeepCloseTime.UTC()
	return run
}

func contractLegacyExportRunNow(ctx context.Context) (run *contractLegacyExportRun, err error) {
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		run = readContractLegacyExportRun(ctx, conn)
	})
	return
}

// The run, locked against a concurrent change of its step, which must be one
// of steps.
func requireContractLegacyExportRun(ctx context.Context, tx PgTx, step string, steps ...string) *contractLegacyExportRun {
	RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM contract_legacy_export.run FOR UPDATE`))
	run := readContractLegacyExportRun(ctx, tx)
	if run == nil || !slices.Contains(steps, run.Step) {
		at := "no run"
		if run != nil {
			at = run.Step
		}
		panic(contractLegacyExportRefused(step, fmt.Sprintf("the run is at %q, not %s", at, strings.Join(steps, " or "))))
	}
	return run
}

// Moves the run to step in the caller's transaction.
func setContractLegacyExportStep(ctx context.Context, tx PgTx, step string) {
	RaisePgResult(tx.Exec(ctx, `UPDATE contract_legacy_export.run SET step = $1, update_time = now() AT TIME ZONE 'UTC'`, step))
}

// Marks the caller's transaction as one that wrote a copied row.
const contractLegacyExportCopiedSql = `UPDATE contract_legacy_export.run SET copies_xid = pg_current_xact_id()::text, update_time = now() AT TIME ZONE 'UTC'`

// A statement its statement_timeout ended.
func contractLegacyExportTimedOut(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "57014"
}

func contractLegacyExportTableName(schema string, name string) string {
	return quoteIdentifier(schema) + "." + quoteIdentifier(name)
}

// The row digest of an archive row, one 64-bit hash a row; a set's digest is
// their exact sum, whatever the order.
func contractLegacyExportArchiveDigestSql(alias string) string {
	return fmt.Sprintf(
		`hashtextextended(%[1]s.contract_id::text || E'\t' || %[1]s.outcome || E'\t' || coalesce(%[1]s.close_time::text, E'\\N') || E'\t' || coalesce(%[1]s.provider_usage::text, E'\\N'), 0)::numeric`,
		alias,
	)
}

// The digest of a whole row, by its record text.
func contractLegacyExportRowDigestSql(alias string) string {
	return fmt.Sprintf(`hashtextextended(%s::text, 0)::numeric`, alias)
}

// An id as the mint time it leads with, for messages.
func contractLegacyExportIdText(id Id) string {
	return fmt.Sprintf("%s (%s)", id, ContractIdTime(id).Format(time.RFC3339))
}
