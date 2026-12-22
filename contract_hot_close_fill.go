// The operator's two copies into the side tables of a HOT contract close
// (contract_hot_close_schema.go; docs/HOT-CONTRACT-CLOSE.md, phases 3 and 4),
// each run once, by hand, after the triggers:
//
//   - FillContractOpenSet copies the contracts that were open, or terminal
//     without a close time, before the triggers, then writes
//     open_set_complete_time, which moves every open contract reader;
//   - CompleteContractCloseSet writes close_set_complete_time once the close
//     set holds every close of a contract created before the triggers. The
//     reaper takes those contracts within its horizon; the few it keeps longer
//     are copied, up to MaxCopy rows.
//
// Why a copy proves itself. The capture keeps a side row exact from the first
// transaction that can see it. A copied row is the exception while it is
// young: a transaction whose snapshot is older than the copy's commit closes
// the contract, its capture deletes a side row it cannot see, and the copied
// row stays behind as an open contract for good. FOR SHARE on the contract does
// not prevent it, since a repeatable read closer that waited behind the copy
// still reads its older snapshot. So neither the copy nor a count of its rows is
// evidence. Instead:
//
//  1. copy in batches, taking no contract's lock;
//  2. settle: wait until every transaction that began before the copy's last
//     commit has ended. From then on every capture sees every copied row, so a
//     row that is wrong now stays wrong until it is repaired, and no new one
//     goes wrong;
//  3. verify: compare every side row with its contract, and every contract with
//     its side row, a page to a statement, so each page is one snapshot;
//  4. repair what differed, and go back to 2;
//  5. a round that finds nothing proves the side tables exact: only then is the
//     state row written.
//
// A run that stops at any step leaves the state row as it was, so no reader
// moves, and the next run starts over, passing quickly over what is copied.
package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// How far a contract id's creation time may be ahead of its row's commit, and
// so how far past the triggers' commit the ids of contracts created before
// them reach (model.ContractIdCreateTimeMargin).
const contractHotCloseIdMargin = 15 * time.Minute

type ContractHotCloseFillSettings struct {
	// Contracts read, and at most as many side rows written, per copy
	// statement.
	CopyBatch int
	// Paces the copy. Zero does not.
	MaxRowsPerSecond int
	// Rows compared per verify statement.
	VerifyBatch int
	// Bounds each statement.
	StatementTimeout time.Duration
	// Bounds each lock wait: a copy waits for a capture's uncommitted row of
	// the same contract. Below deadlock_timeout (1 s on Main), so a lock cycle
	// with an application transaction always ends the copy's statement, never
	// the application's.
	LockTimeout time.Duration
	// A statement that lost a lock wait runs again this many times in all, this
	// long apart.
	Attempts      int
	RetryInterval time.Duration
	// How long one settle waits for the transactions that began before the
	// copy, and how often it looks. A backup or an export holds one for hours:
	// run neither beside this.
	SettleTimeout      time.Duration
	SettlePollInterval time.Duration
	// Verify rounds before the run gives up. The first normally finds the few
	// rows whose contracts closed under the copy, the second none.
	MaxRounds int
	// The close set's completion refuses when more closes than this are
	// missing: the reaper has not passed the triggers yet.
	MaxCopy int64

	// runs once the copy's last batch committed, before the settle
	afterCopyForTest func()
	// runs before a verify round
	beforeVerifyForTest func(round int)
}

func DefaultContractHotCloseFillSettings() *ContractHotCloseFillSettings {
	return &ContractHotCloseFillSettings{
		CopyBatch:          1000,
		MaxRowsPerSecond:   20000,
		VerifyBatch:        5000,
		StatementTimeout:   30 * time.Second,
		LockTimeout:        500 * time.Millisecond,
		Attempts:           5,
		RetryInterval:      time.Second,
		SettleTimeout:      30 * time.Minute,
		SettlePollInterval: time.Second,
		MaxRounds:          5,
		MaxCopy:            100000,
	}
}

func (self *ContractHotCloseFillSettings) validate() error {
	if self.CopyBatch < 1 || self.VerifyBatch < 1 || self.MaxRowsPerSecond < 0 || self.Attempts < 1 || self.MaxRounds < 1 || self.MaxCopy < 0 ||
		self.StatementTimeout < time.Millisecond || self.LockTimeout < time.Millisecond || self.RetryInterval < 0 ||
		self.SettleTimeout < 0 || self.SettlePollInterval < time.Millisecond {
		return errors.New("the fill requires positive batches, attempts and rounds, timeouts and a poll interval of at least a millisecond, and no negative limit")
	}
	return nil
}

// The capture's state, as the operator's step wrote it.
type contractHotCloseStateRow struct {
	captureTime          time.Time
	closeSetFrom         time.Time
	closeSetCompleteTime *time.Time
	openSetCompleteTime  *time.Time
}

// What one side's verify found, over a run or a round.
type ContractHotCloseFindings struct {
	// side rows compared, and contracts compared
	SideRows  int64
	Contracts int64
	// contracts without their side row
	Missing int64
	// side rows without a contract that belongs in the side table
	Stale int64
	// side rows with another column value than their contract's
	Different int64
}

func (self *ContractHotCloseFindings) clean() bool {
	return self.Missing == 0 && self.Stale == 0 && self.Different == 0
}

// What a run did for one side table.
type ContractHotCloseSideReport struct {
	Table  string
	Copied int64
	// the findings repaired, over every round
	Repaired ContractHotCloseFindings
	// the last round's
	Last ContractHotCloseFindings
}

type ContractHotCloseFillReport struct {
	CaptureTime time.Time
	Sides       []*ContractHotCloseSideReport
	// verify rounds run
	Rounds int
	// how long the settles waited in all
	Settled time.Duration
	// the state was complete before the run, which then did nothing
	AlreadyComplete bool
	// when the state row says the side is complete; nil while it is not
	CompleteTime *time.Time
}

// The settle ran out of its bound. The state row is unchanged.
type ContractHotCloseUnsettledError struct {
	Waited time.Duration
	// the transactions that began before the copy ended, oldest first
	Blockers []string
}

func (self *ContractHotCloseUnsettledError) Error() string {
	return fmt.Sprintf("%d transaction(s) older than the copy still run after %s, so its rows are not proven; run it again once they end: %s",
		len(self.Blockers), self.Waited.Round(time.Second), strings.Join(self.Blockers, "; "))
}

// The close set is missing more closes than the completion copies: contracts
// from before the triggers that the reaper has not reached.
type ContractCloseSetIncompleteError struct {
	// closes missing among the contracts read, which stopped past the limit
	Missing int64
	Limit   int64
	// the oldest missing one's creation
	Oldest time.Time
}

func (self *ContractCloseSetIncompleteError) Error() string {
	return fmt.Sprintf("at least %d closes from before the triggers are not in the close set, over the limit of %d; the oldest was created %s. The reaper takes them at its horizon; run it again then",
		self.Missing, self.Limit, self.Oldest.UTC().Format(time.RFC3339))
}

// One side table's copy and verify statements. Each reads one page in one
// snapshot, from after its cursor on:
//   - copySql ($1 after id, $2 below id, $3 limit) reads the contracts that
//     belong in the side table and inserts the ones it lacks: contracts read,
//     the last id, rows written;
//   - missingSql (the same) reads the same contracts: contracts read, the last
//     id, the ids without their side row;
//   - staleSql ($1 after id, $2 limit; with byCloseTime $1 after close time, $2
//     after id, $3 below close time, $4 limit) reads side rows: rows read, the
//     last close time and id, and the close times and ids of the stale and the
//     different ones;
//   - deleteSql ($1 close times, $2 ids) deletes side rows, by the side's key;
//   - copyIdsSql ($1 ids) inserts the side rows of the contracts named.
type contractHotCloseCopySide struct {
	table       string
	byCloseTime bool
	copySql     string
	missingSql  string
	staleSql    string
	deleteSql   string
	copyIdsSql  string
}

const contractOpenSetColumns = `contract_id, source_id, destination_id, payer_network_id, create_time, expiration_time, dispute, transfer_byte_count, companion_contract_id, priority`

const contractCloseSetColumns = `close_time, contract_id, destination_id, outcome`

// The copy, missing and named copy statements of a side whose contracts are
// condition's, read in order, over the side's columns; key joins side to page.
func contractHotCloseContractsSql(table string, columns string, condition string, order string, conflict string, key string) (copySql string, missingSql string, copyIdsSql string) {
	page := func(selected string) string {
		return fmt.Sprintf(`
	WITH page AS MATERIALIZED (
		SELECT %s FROM transfer_contract
		WHERE %s$1::uuid < contract_id AND contract_id < $2::uuid
		ORDER BY %s LIMIT $3
	)`, selected, condition, order)
	}
	copySql = page(columns) + fmt.Sprintf(`, copied AS (
		INSERT INTO %[1]s (%[2]s)
		SELECT %[2]s FROM page
		ON CONFLICT (%[3]s) DO NOTHING
		RETURNING contract_id
	)
	SELECT
		(SELECT count(*) FROM page),
		(SELECT contract_id FROM page ORDER BY contract_id DESC LIMIT 1),
		(SELECT count(*) FROM copied)`, table, columns, conflict)
	missingSql = page(columns) + fmt.Sprintf(`
	SELECT
		count(*),
		(SELECT contract_id FROM page ORDER BY contract_id DESC LIMIT 1),
		coalesce(array_agg(page.contract_id ORDER BY page.contract_id) FILTER (WHERE side.contract_id IS NULL), ARRAY[]::uuid[])
	FROM page
	LEFT JOIN %s AS side ON %s`, table, key)
	copyIdsSql = fmt.Sprintf(`
	INSERT INTO %[1]s (%[2]s)
	SELECT %[2]s FROM transfer_contract
	WHERE %[3]scontract_id = ANY($1::uuid[])
	ON CONFLICT (%[4]s) DO NOTHING`, table, columns, condition, conflict)
	return
}

// The stale statement of a side keyed by contract id.
func contractHotCloseStaleByIdSql(table string, columns string, condition string) string {
	qualified := func(alias string) string {
		return alias + "." + strings.ReplaceAll(columns, ", ", ", "+alias+".")
	}
	return fmt.Sprintf(`
	WITH page AS MATERIALIZED (
		SELECT %[2]s FROM %[1]s
		WHERE $1::uuid < contract_id
		ORDER BY contract_id LIMIT $2
	), compared AS (
		SELECT
			page.contract_id,
			contract.contract_id IS NULL AS stale,
			contract.contract_id IS NOT NULL AND (%[4]s) IS DISTINCT FROM (%[5]s) AS different
		FROM page
		LEFT JOIN LATERAL (
			SELECT %[2]s FROM transfer_contract
			WHERE transfer_contract.contract_id = page.contract_id AND (%[3]s) IS TRUE
			OFFSET 0
		) AS contract ON true
	)
	SELECT
		count(*),
		NULL::timestamp,
		(SELECT contract_id FROM page ORDER BY contract_id DESC LIMIT 1),
		ARRAY[]::timestamp[],
		coalesce(array_agg(contract_id) FILTER (WHERE stale), ARRAY[]::uuid[]),
		ARRAY[]::timestamp[],
		coalesce(array_agg(contract_id) FILTER (WHERE different), ARRAY[]::uuid[])
	FROM compared`, table, columns, condition, qualified("page"), qualified("contract"))
}

func newContractHotCloseCopySide(table string, columns string, condition string, order string) *contractHotCloseCopySide {
	side := &contractHotCloseCopySide{table: table}
	side.copySql, side.missingSql, side.copyIdsSql = contractHotCloseContractsSql(
		table, columns, condition+" AND ", order, "contract_id", "side.contract_id = page.contract_id")
	side.staleSql = contractHotCloseStaleByIdSql(table, columns, condition)
	side.deleteSql = fmt.Sprintf(`DELETE FROM %s WHERE contract_id = ANY($2::uuid[]) AND $1::timestamp[] IS NOT NULL`, table)
	return side
}

var (
	// the open set: the contracts of transfer_contract_outcome_null
	contractOpenSetCopySide = newContractHotCloseCopySide("contract_open_set", contractOpenSetColumns, "outcome IS NULL", "contract_id")

	// the unstamped set: the NULL end of transfer_contract_closed_usage, in
	// that index's order, so the page never walks the primary key for them
	contractUnstampedCopySide = newContractHotCloseCopySide("contract_close_unstamped", "contract_id, outcome", "outcome IS NOT NULL AND close_time IS NULL", "close_time, contract_id")

	contractCloseSetCopySide = newContractCloseSetCopySide()
)

// The close set's: every contract below the bound is read along the primary
// key, since the oldest are the ones without a row, and only those with a close
// time belong. Its rows are compared along its own key, up to the time from
// which the triggers hold every close.
func newContractCloseSetCopySide() *contractHotCloseCopySide {
	side := &contractHotCloseCopySide{table: contractCloseSetTable, byCloseTime: true}
	const page = `
	WITH page AS MATERIALIZED (
		SELECT ` + contractCloseSetColumns + ` FROM transfer_contract
		WHERE $1::uuid < contract_id AND contract_id < $2::uuid
		ORDER BY contract_id LIMIT $3
	)`
	side.copySql = page + `, copied AS (
		INSERT INTO contract_close_set (` + contractCloseSetColumns + `)
		SELECT ` + contractCloseSetColumns + ` FROM page WHERE close_time IS NOT NULL
		ON CONFLICT (close_time, contract_id) DO NOTHING
		RETURNING contract_id
	)
	SELECT
		(SELECT count(*) FROM page),
		(SELECT contract_id FROM page ORDER BY contract_id DESC LIMIT 1),
		(SELECT count(*) FROM copied)`
	side.missingSql = page + `
	SELECT
		count(*),
		(SELECT contract_id FROM page ORDER BY contract_id DESC LIMIT 1),
		coalesce(array_agg(page.contract_id ORDER BY page.contract_id) FILTER (WHERE page.close_time IS NOT NULL AND side.contract_id IS NULL), ARRAY[]::uuid[])
	FROM page
	LEFT JOIN contract_close_set AS side ON side.close_time = page.close_time AND side.contract_id = page.contract_id`
	side.copyIdsSql = `
	INSERT INTO contract_close_set (` + contractCloseSetColumns + `)
	SELECT ` + contractCloseSetColumns + ` FROM transfer_contract
	WHERE close_time IS NOT NULL AND contract_id = ANY($1::uuid[])
	ON CONFLICT (close_time, contract_id) DO NOTHING`
	side.staleSql = `
	WITH page AS MATERIALIZED (
		SELECT ` + contractCloseSetColumns + ` FROM contract_close_set
		WHERE ($1::timestamp, $2::uuid) < (close_time, contract_id) AND close_time < $3::timestamp
		ORDER BY close_time, contract_id LIMIT $4
	), compared AS (
		SELECT
			page.close_time,
			page.contract_id,
			contract.contract_id IS NULL AS stale,
			contract.contract_id IS NOT NULL AND (page.destination_id, page.outcome) IS DISTINCT FROM (contract.destination_id, contract.outcome) AS different
		FROM page
		LEFT JOIN LATERAL (
			SELECT contract_id, destination_id, outcome FROM transfer_contract
			WHERE transfer_contract.contract_id = page.contract_id AND (transfer_contract.close_time = page.close_time) IS TRUE
			OFFSET 0
		) AS contract ON true
	)
	SELECT
		count(*),
		(SELECT close_time FROM page ORDER BY close_time DESC, contract_id DESC LIMIT 1),
		(SELECT contract_id FROM page ORDER BY close_time DESC, contract_id DESC LIMIT 1),
		coalesce(array_agg(close_time ORDER BY close_time, contract_id) FILTER (WHERE stale), ARRAY[]::timestamp[]),
		coalesce(array_agg(contract_id ORDER BY close_time, contract_id) FILTER (WHERE stale), ARRAY[]::uuid[]),
		coalesce(array_agg(close_time ORDER BY close_time, contract_id) FILTER (WHERE different), ARRAY[]::timestamp[]),
		coalesce(array_agg(contract_id ORDER BY close_time, contract_id) FILTER (WHERE different), ARRAY[]::uuid[])
	FROM compared`
	side.deleteSql = `
	DELETE FROM contract_close_set AS side
	USING unnest($1::timestamp[], $2::uuid[]) AS found (close_time, contract_id)
	WHERE side.close_time = found.close_time AND side.contract_id = found.contract_id`
	return side
}

// One run of either command.
type contractHotCloseFill struct {
	settings *ContractHotCloseFillSettings
	logf     func(string, ...any)
	state    contractHotCloseStateRow
	report   *ContractHotCloseFillReport
	// the copy's pace: rows written since start
	paceStart time.Time
	paceRows  int64
}

// Every contract id is below this.
var contractHotCloseMaxId = Id{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// Runs do in one read committed maintenance transaction under the run's
// bounds, planned along the keys: every read is a page of an index and a key
// lookup per row, whatever the statistics of a table filled minutes ago say.
// A transaction that lost a lock wait runs again.
func (self *contractHotCloseFill) tx(ctx context.Context, do func(tx PgTx)) (err error) {
	for attempt := 1; ; attempt += 1 {
		err = partitionRegistryTx(ctx, func(tx PgTx) {
			for _, setting := range []string{
				contractLockTimeoutSql(self.settings.LockTimeout),
				contractStatementTimeoutSql(self.settings.StatementTimeout),
				`SET LOCAL enable_seqscan = off`,
				`SET LOCAL enable_hashjoin = off`,
				`SET LOCAL enable_mergejoin = off`,
				`SET LOCAL plan_cache_mode = force_custom_plan`,
			} {
				RaisePgResult(tx.Exec(ctx, setting))
			}
			do(tx)
		})
		if err == nil || !contractPartitionLockBusy(err) || self.settings.Attempts <= attempt {
			return
		}
		self.logf("busy, trying again (%d of %d): %s", attempt, self.settings.Attempts, err)
		if err := contractHotCloseSleep(ctx, self.settings.RetryInterval); err != nil {
			return err
		}
	}
}

func contractHotCloseSleep(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// Reads the state row and requires the three triggers, enabled, on
// transfer_contract and on every partition of it: without them the copy would
// go stale unseen.
func (self *contractHotCloseFill) start(ctx context.Context) error {
	return self.tx(ctx, func(tx PgTx) {
		var present bool
		Raise(tx.QueryRow(ctx, `SELECT to_regclass('public.contract_hot_close_state') IS NOT NULL`).Scan(&present))
		if !present {
			panic(errors.New("the side tables are missing: run db migrate first"))
		}
		result, err := tx.Query(ctx, `SELECT capture_time, close_set_from, close_set_complete_time, open_set_complete_time FROM contract_hot_close_state WHERE singleton`)
		found := false
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&self.state.captureTime, &self.state.closeSetFrom, &self.state.closeSetCompleteTime, &self.state.openSetCompleteTime))
				found = true
			}
		})
		if !found {
			panic(errors.New("the capture has not started: the triggers and the state row come first (ContractHotCloseOperatorSql)"))
		}
		self.report.CaptureTime = self.state.captureTime
		lacking := []string{}
		result, err = tx.Query(ctx, `
			WITH relations AS (
				SELECT to_regclass('public.transfer_contract')::oid AS relid
				UNION ALL
				SELECT inhrelid FROM pg_inherits WHERE inhparent = to_regclass('public.transfer_contract')
			)
			SELECT relation.oid::regclass::text
			FROM relations
			JOIN pg_class AS relation ON relation.oid = relations.relid
			WHERE (
				SELECT count(*) FROM pg_trigger AS capture
				WHERE capture.tgrelid = relation.oid AND capture.tgname = ANY($1)
					AND capture.tgenabled IN ('O', 'A') AND capture.tgfoid = to_regprocedure('public.contract_hot_close_capture()')
			) <> 3
			ORDER BY relation.oid::regclass::text
			`, []string{ContractHotCloseInsertTriggerName, ContractHotCloseUpdateTriggerName, ContractHotCloseDeleteTriggerName})
		WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				Raise(result.Scan(&name))
				lacking = append(lacking, name)
			}
		})
		if 0 < len(lacking) {
			panic(fmt.Errorf("the three capture triggers are not all enabled on %s", strings.Join(lacking, ", ")))
		}
	})
}

// Every page of the open contracts is read along their partial index. Once the
// operator dropped it, a page would walk the primary key through every contract
// instead, so neither the copy nor the mirror check runs.
func (self *contractHotCloseFill) requireOpenContractsIndex(ctx context.Context) error {
	return self.tx(ctx, func(tx PgTx) {
		var present bool
		Raise(tx.QueryRow(ctx, `SELECT to_regclass('public.transfer_contract_outcome_null') IS NOT NULL`).Scan(&present))
		if !present {
			panic(errors.New("transfer_contract_outcome_null is dropped, so the open contracts can no longer be compared with the open set"))
		}
	})
}

// Holds the copy to MaxRowsPerSecond.
func (self *contractHotCloseFill) pace(ctx context.Context, rows int64) error {
	if self.settings.MaxRowsPerSecond == 0 {
		return ctx.Err()
	}
	if self.paceStart.IsZero() {
		self.paceStart = time.Now()
	}
	self.paceRows += rows
	due := time.Duration(float64(self.paceRows) / float64(self.settings.MaxRowsPerSecond) * float64(time.Second))
	return contractHotCloseSleep(ctx, due-time.Since(self.paceStart))
}

// Copies side's rows of the contracts with an id below below.
func (self *contractHotCloseFill) copy(ctx context.Context, side *contractHotCloseCopySide, below Id, report *ContractHotCloseSideReport) error {
	after := Id{}
	for {
		var read int64
		var last *Id
		var copied int64
		if err := self.tx(ctx, func(tx PgTx) {
			Raise(tx.QueryRow(ctx, side.copySql, after, below, self.settings.CopyBatch).Scan(&read, &last, &copied))
		}); err != nil {
			return fmt.Errorf("copy into %s: %w", side.table, err)
		}
		report.Copied += copied
		if last == nil || read < int64(self.settings.CopyBatch) {
			return nil
		}
		after = *last
		if err := self.pace(ctx, copied); err != nil {
			return err
		}
	}
}

// Waits until every transaction that began before now, but for this one, has
// ended: from then on every snapshot holds everything this run committed.
// Autovacuum, a base backup and a parallel worker write no contract; a session
// this role cannot see, and a prepared transaction, count.
func (self *contractHotCloseFill) settle(ctx context.Context) error {
	start := time.Now()
	defer func() {
		self.report.Settled += time.Since(start)
	}()
	var boundary time.Time
	if err := self.tx(ctx, func(tx PgTx) {
		Raise(tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&boundary))
	}); err != nil {
		return err
	}
	logged := false
	for {
		blockers := []string{}
		if err := self.tx(ctx, func(tx PgTx) {
			result, err := tx.Query(ctx, `
				SELECT blocker FROM (
					SELECT
						xact_start AS start,
						format('pid %s %s %s, %s s old', pid, coalesce(nullif(application_name, ''), 'unnamed'), coalesce(state, 'hidden from this role'),
							coalesce(round(extract(epoch FROM clock_timestamp() - xact_start))::text, 'unknown')) AS blocker
					FROM pg_stat_activity
					WHERE datname = current_database() AND pid <> pg_backend_pid()
						AND (backend_type IS NULL OR backend_type NOT IN ('autovacuum worker', 'walsender', 'parallel worker') AND xact_start <= $1)
					UNION ALL
					SELECT prepared, format('prepared transaction %s', gid)
					FROM pg_prepared_xacts
					WHERE database = current_database()
				) AS blockers
				ORDER BY start NULLS FIRST, blocker
				`, boundary)
			WithPgResult(result, err, func() {
				for result.Next() {
					var blocker string
					Raise(result.Scan(&blocker))
					blockers = append(blockers, blocker)
				}
			})
		}); err != nil {
			return err
		}
		if len(blockers) == 0 {
			return nil
		}
		if waited := time.Since(start); self.settings.SettleTimeout <= waited {
			return &ContractHotCloseUnsettledError{Waited: waited, Blockers: blockers}
		}
		if !logged {
			logged = true
			self.logf("waiting for %d transaction(s) that began before the copy ended", len(blockers))
		}
		if err := contractHotCloseSleep(ctx, self.settings.SettlePollInterval); err != nil {
			return err
		}
	}
}

// What one verify of a side found, with the rows to repair.
type contractHotCloseVerify struct {
	ContractHotCloseFindings
	// the contracts read are counted, their missing ids not kept
	countOnly bool
	// the first missing contract, the oldest
	firstMissingId *Id
	missingIds     []Id
	// the stale and the different side rows, by their key; the close times
	// are empty for a side keyed by id
	deleteCloseTimes []time.Time
	deleteIds        []Id
	differentIds     []Id
}

// Compares every contract below below that belongs in side with its side row.
// It stops once more than limit are missing, with limit zero or more.
func (self *contractHotCloseFill) verifyContracts(ctx context.Context, side *contractHotCloseCopySide, below Id, limit int64, verify *contractHotCloseVerify) error {
	after := Id{}
	for {
		var read int64
		var last *Id
		var missing []Id
		if err := self.tx(ctx, func(tx PgTx) {
			Raise(tx.QueryRow(ctx, side.missingSql, after, below, self.settings.VerifyBatch).Scan(&read, &last, &missing))
		}); err != nil {
			return fmt.Errorf("compare transfer_contract with %s: %w", side.table, err)
		}
		verify.Contracts += read
		verify.Missing += int64(len(missing))
		if verify.firstMissingId == nil && 0 < len(missing) {
			verify.firstMissingId = &missing[0]
		}
		if !verify.countOnly {
			verify.missingIds = append(verify.missingIds, missing...)
		}
		if last == nil || read < int64(self.settings.VerifyBatch) || 0 <= limit && limit < verify.Missing {
			return ctx.Err()
		}
		after = *last
	}
}

// Compares every side row with its contract; for a side keyed by close time,
// those before the triggers held every close.
func (self *contractHotCloseFill) verifySide(ctx context.Context, side *contractHotCloseCopySide, verify *contractHotCloseVerify) error {
	afterId := Id{}
	// before any close
	afterCloseTime := time.Unix(0, 0).UTC()
	for {
		var read int64
		var lastCloseTime *time.Time
		var lastId *Id
		var staleCloseTimes, differentCloseTimes []time.Time
		var staleIds, differentIds []Id
		if err := self.tx(ctx, func(tx PgTx) {
			arguments := []any{afterId, self.settings.VerifyBatch}
			if side.byCloseTime {
				arguments = []any{afterCloseTime, afterId, self.state.closeSetFrom, self.settings.VerifyBatch}
			}
			Raise(tx.QueryRow(ctx, side.staleSql, arguments...).Scan(&read, &lastCloseTime, &lastId, &staleCloseTimes, &staleIds, &differentCloseTimes, &differentIds))
		}); err != nil {
			return fmt.Errorf("compare %s with transfer_contract: %w", side.table, err)
		}
		verify.SideRows += read
		verify.Stale += int64(len(staleIds))
		verify.Different += int64(len(differentIds))
		verify.deleteCloseTimes = append(append(verify.deleteCloseTimes, staleCloseTimes...), differentCloseTimes...)
		verify.deleteIds = append(append(verify.deleteIds, staleIds...), differentIds...)
		verify.differentIds = append(verify.differentIds, differentIds...)
		if lastId == nil || read < int64(self.settings.VerifyBatch) {
			return ctx.Err()
		}
		afterId = *lastId
		if lastCloseTime != nil {
			afterCloseTime = *lastCloseTime
		}
	}
}

// Deletes the stale and the different side rows, then copies the contracts
// that are left without one. What it writes is as young as the first copy's
// rows, so another settle and round follow.
func (self *contractHotCloseFill) repair(ctx context.Context, side *contractHotCloseCopySide, verify *contractHotCloseVerify) error {
	for i := 0; i < len(verify.deleteIds); i += self.settings.CopyBatch {
		end := min(i+self.settings.CopyBatch, len(verify.deleteIds))
		closeTimes := []time.Time{}
		if side.byCloseTime {
			closeTimes = verify.deleteCloseTimes[i:end]
		}
		if err := self.tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, side.deleteSql, closeTimes, verify.deleteIds[i:end]))
		}); err != nil {
			return fmt.Errorf("repair %s: %w", side.table, err)
		}
	}
	copyIds := append(append([]Id{}, verify.missingIds...), verify.differentIds...)
	for i := 0; i < len(copyIds); i += self.settings.CopyBatch {
		end := min(i+self.settings.CopyBatch, len(copyIds))
		if err := self.tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, side.copyIdsSql, copyIds[i:end]))
		}); err != nil {
			return fmt.Errorf("repair %s: %w", side.table, err)
		}
	}
	return nil
}

// Settles, verifies and repairs until a round finds nothing.
func (self *contractHotCloseFill) prove(ctx context.Context, sides []*contractHotCloseCopySide, below Id) error {
	for round := 1; ; round += 1 {
		if err := self.settle(ctx); err != nil {
			return err
		}
		if self.settings.beforeVerifyForTest != nil {
			self.settings.beforeVerifyForTest(round)
		}
		clean := true
		for i, side := range sides {
			verify := &contractHotCloseVerify{}
			if err := self.verifySide(ctx, side, verify); err != nil {
				return err
			}
			if err := self.verifyContracts(ctx, side, below, -1, verify); err != nil {
				return err
			}
			report := self.report.Sides[i]
			report.Last = verify.ContractHotCloseFindings
			if verify.clean() {
				continue
			}
			clean = false
			self.logf("round %d: %s has %d stale, %d different and %d missing row(s) of %d", round, side.table, verify.Stale, verify.Different, verify.Missing, verify.SideRows)
			if round == self.settings.MaxRounds {
				continue
			}
			if err := self.repair(ctx, side, verify); err != nil {
				return err
			}
			report.Repaired.Stale += verify.Stale
			report.Repaired.Different += verify.Different
			report.Repaired.Missing += verify.Missing
		}
		self.report.Rounds = round
		if clean {
			return nil
		}
		if round == self.settings.MaxRounds {
			return fmt.Errorf("the side tables still differ after %d rounds; the state row is unchanged", round)
		}
	}
}

// Compares only, for a dry run.
func (self *contractHotCloseFill) compare(ctx context.Context, sides []*contractHotCloseCopySide, below Id, limit int64) error {
	for i, side := range sides {
		verify := &contractHotCloseVerify{}
		if err := self.verifySide(ctx, side, verify); err != nil {
			return err
		}
		if err := self.verifyContracts(ctx, side, below, limit, verify); err != nil {
			return err
		}
		self.report.Sides[i].Last = verify.ContractHotCloseFindings
	}
	return nil
}

// Writes a completion time to column of the state row this run read, unless
// the capture started again since.
func (self *contractHotCloseFill) complete(ctx context.Context, column string) error {
	return self.tx(ctx, func(tx PgTx) {
		var completeTime time.Time
		result, err := tx.Query(ctx, fmt.Sprintf(`
			UPDATE contract_hot_close_state SET %[1]s = clock_timestamp() AT TIME ZONE 'UTC'
			WHERE singleton AND capture_time = $1 AND %[1]s IS NULL
			RETURNING %[1]s
			`, column), self.state.captureTime)
		written := false
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&completeTime))
				written = true
			}
		})
		if !written {
			panic(errors.New("the state row changed during the run; nothing was written"))
		}
		self.report.CompleteTime = &completeTime
	})
}

// Statistics for a table a copy filled, before the readers move: they do the
// moment the state row is written. Autovacuum works on the open set nearly all
// the time, and an ANALYZE that waits for it a second would cancel it, so a run
// that never finds the lock free keeps the statistics autovacuum has taken, and
// fails only when there are none. An empty table is left never analyzed.
func (self *contractHotCloseFill) analyze(ctx context.Context, table string) error {
	var analyzeErr error
	for attempt := 1; attempt <= self.settings.Attempts; attempt += 1 {
		_, analyzeErr = partitionRegistryAnalyze(ctx, fmt.Sprintf("ANALYZE public.%s", quoteIdentifier(table)), self.settings.LockTimeout, table)
		if analyzeErr == nil {
			return nil
		}
		if !contractPartitionLockBusy(analyzeErr) {
			break
		}
		if err := contractHotCloseSleep(ctx, self.settings.RetryInterval); err != nil {
			return err
		}
	}
	analyzed := false
	if err := self.tx(ctx, func(tx PgTx) {
		Raise(tx.QueryRow(ctx, `SELECT 0 < relpages AND 0 < reltuples FROM pg_class WHERE oid = to_regclass($1)`, "public."+quoteIdentifier(table)).Scan(&analyzed))
	}); err != nil {
		return err
	}
	if !analyzed {
		return fmt.Errorf("analyze %s: %w", table, analyzeErr)
	}
	self.logf("%s keeps the statistics it has: %s", table, analyzeErr)
	return nil
}

func newContractHotCloseFill(settings *ContractHotCloseFillSettings, logf func(string, ...any), sides []*contractHotCloseCopySide) *contractHotCloseFill {
	report := &ContractHotCloseFillReport{}
	for _, side := range sides {
		report.Sides = append(report.Sides, &ContractHotCloseSideReport{Table: side.table})
	}
	return &contractHotCloseFill{settings: settings, logf: logf, report: report}
}

// The ids of the contracts created before the capture are below this.
func (self *contractHotCloseFill) captureIdBound() Id {
	return ContractIdFloor(self.state.captureTime.Add(contractHotCloseIdMargin))
}

// Copies the contracts that were open, or terminal without a close time, before
// the triggers into contract_open_set and contract_close_unstamped, proves both
// exact and writes open_set_complete_time (see the file comment). A dry run
// compares the side tables with transfer_contract and changes nothing: the
// mirror check of a completed fill. Run it 75 minutes or more after the
// triggers: a contract lives an hour, so by then the capture holds nearly every
// open one and little is left to copy.
func FillContractOpenSet(ctx context.Context, dryRun bool, settings *ContractHotCloseFillSettings, logf func(string, ...any)) (*ContractHotCloseFillReport, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	sides := []*contractHotCloseCopySide{contractOpenSetCopySide, contractUnstampedCopySide}
	fill := newContractHotCloseFill(settings, logf, sides)
	if err := fill.start(ctx); err != nil {
		return fill.report, err
	}
	fill.report.CompleteTime = fill.state.openSetCompleteTime
	if !dryRun && fill.state.openSetCompleteTime != nil {
		fill.report.AlreadyComplete = true
		return fill.report, nil
	}
	if err := fill.requireOpenContractsIndex(ctx); err != nil {
		return fill.report, err
	}
	if dryRun {
		return fill.report, fill.compare(ctx, sides, contractHotCloseMaxId, -1)
	}
	for i, side := range sides {
		if err := fill.copy(ctx, side, fill.captureIdBound(), fill.report.Sides[i]); err != nil {
			return fill.report, err
		}
		logf("copied %d row(s) into %s", fill.report.Sides[i].Copied, side.table)
	}
	if settings.afterCopyForTest != nil {
		settings.afterCopyForTest()
	}
	if err := fill.prove(ctx, sides, contractHotCloseMaxId); err != nil {
		return fill.report, err
	}
	for _, side := range sides {
		if err := fill.analyze(ctx, side.table); err != nil {
			return fill.report, err
		}
	}
	return fill.report, fill.complete(ctx, "open_set_complete_time")
}

// Writes close_set_complete_time once contract_close_set holds every close. The
// triggers hold every close of a contract created after them, so only the
// contracts from before them are read: with more than MaxCopy of their closes
// missing the run refuses (ContractCloseSetIncompleteError) and changes
// nothing; fewer are copied and proven as the open set's are. A dry run
// compares and changes nothing.
func CompleteContractCloseSet(ctx context.Context, dryRun bool, settings *ContractHotCloseFillSettings, logf func(string, ...any)) (*ContractHotCloseFillReport, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	side := contractCloseSetCopySide
	sides := []*contractHotCloseCopySide{side}
	fill := newContractHotCloseFill(settings, logf, sides)
	if err := fill.start(ctx); err != nil {
		return fill.report, err
	}
	fill.report.CompleteTime = fill.state.closeSetCompleteTime
	if !dryRun && fill.state.closeSetCompleteTime != nil {
		fill.report.AlreadyComplete = true
		return fill.report, nil
	}
	below := fill.captureIdBound()
	verify := &contractHotCloseVerify{countOnly: true}
	if err := fill.verifyContracts(ctx, side, below, settings.MaxCopy, verify); err != nil {
		if contractHotCloseTimedOut(err) {
			return fill.report, fmt.Errorf("the contracts from before the triggers could not be read within %s a page; run it again once vacuum has passed them: %w", settings.StatementTimeout, err)
		}
		return fill.report, err
	}
	fill.report.Sides[0].Last = verify.ContractHotCloseFindings
	if settings.MaxCopy < verify.Missing {
		return fill.report, &ContractCloseSetIncompleteError{Missing: verify.Missing, Limit: settings.MaxCopy, Oldest: ContractIdTime(*verify.firstMissingId)}
	}
	if dryRun {
		return fill.report, fill.compare(ctx, sides, below, settings.MaxCopy)
	}
	if 0 < verify.Missing {
		if err := fill.copy(ctx, side, below, fill.report.Sides[0]); err != nil {
			return fill.report, err
		}
		logf("copied %d row(s) into %s", fill.report.Sides[0].Copied, side.table)
	}
	if settings.afterCopyForTest != nil {
		settings.afterCopyForTest()
	}
	if err := fill.prove(ctx, sides, below); err != nil {
		return fill.report, err
	}
	return fill.report, fill.complete(ctx, "close_set_complete_time")
}

func contractHotCloseTimedOut(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.QueryCanceled
}
