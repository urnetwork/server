// The legacy export's verify, drop, finish and status
// (db_contract_legacy_export.go).
//
// Verify reads the detached leaves, which nothing writes: every contract is
// counted and is either kept, or archived with the same digest in the week's
// leaf, or one the capture trigger archives nothing for; every dependent row is
// counted; every row of a replaced week's leaf is in its replacement. A drop
// needs all of that, the owner's go and the table's name and verified row
// count, typed.
package server

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// An exact sum of sets.
type contractLegacyExportSum struct {
	rows   int64
	digest *big.Int
}

func newContractLegacyExportSum() *contractLegacyExportSum {
	return &contractLegacyExportSum{digest: new(big.Int)}
}

func (self *contractLegacyExportSum) add(set contractLegacyExportSet) {
	digest, ok := new(big.Int).SetString(set.digest, 10)
	if !ok {
		panic(fmt.Errorf("a digest is %q", set.digest))
	}
	self.rows += set.rows
	self.digest.Add(self.digest, digest)
}

func (self *contractLegacyExportSum) set() contractLegacyExportSet {
	return contractLegacyExportSet{rows: self.rows, digest: self.digest.String()}
}

// The plans of a count: each window through the key alone.
var contractLegacyExportCountSql = []string{
	`SET LOCAL enable_seqscan = off`,
	`SET LOCAL enable_bitmapscan = off`,
	`SET LOCAL max_parallel_workers_per_gather = 0`,
}

func contractLegacyExportOldName(name string) string {
	return contractLegacyExportOldSchema + "." + name
}

// What a window of the detached contracts holds. $1 and $2 the ids, $3 the keep
// time, $4 the keep id (the zero id for none).
var contractLegacyExportVerifySql = fmt.Sprintf(`
	WITH source AS MATERIALIZED (
		SELECT contract.contract_id, contract.outcome, contract.close_time, contract.provider_usage, kept.contract_id IS NOT NULL AS kept,
			(%[1]s) IS TRUE AS archives
		FROM ONLY contract_legacy_export_old.transfer_contract_legacy AS contract
		LEFT JOIN contract_legacy_export.keep_contract AS kept ON kept.contract_id = contract.contract_id
		WHERE $1 <= contract.contract_id AND contract.contract_id < $2
	)
	SELECT
		count(*),
		count(*) FILTER (WHERE kept),
		count(*) FILTER (WHERE NOT kept AND archives),
		(coalesce(sum(%[2]s) FILTER (WHERE NOT kept AND archives), 0))::text,
		count(*) FILTER (WHERE NOT kept AND outcome IS NOT NULL AND NOT archives),
		count(*) FILTER (WHERE NOT kept AND outcome IS NULL),
		count(*) FILTER (WHERE NOT kept AND (close_time IS NULL OR $3 <= close_time OR ($4::uuid <> '00000000-0000-0000-0000-000000000000'::uuid AND $4::uuid <= contract_id)))
	FROM source`, ProviderUsageArchiveKeepsSql("contract"), contractLegacyExportArchiveDigestSql("source"))

// Verify: see the file comment. Resumable: each window's counts commit with it,
// and the next run goes on from the last.
func VerifyContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings) error {
	const step = "verify"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if run == nil || (run.Step != contractLegacyExportSwapped && run.Step != contractLegacyExportVerified) {
		return contractLegacyExportRefused(step, "the run is not swapped")
	}
	if settings.DryRun {
		for _, statement := range plan.verifySql() {
			settings.logf("%s;", statement)
		}
		return nil
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		return plan.verify(ctx, run)
	})
}

var errContractLegacyExportMismatch = errors.New("the archive does not hold what the legacy held")

func (self *contractLegacyExportPlan) verify(ctx context.Context, run *contractLegacyExportRun) error {
	const step = "verify"
	settings := self.settings
	if err := self.verifyContracts(ctx, run); err != nil {
		return err
	}
	for _, table := range self.inputs.Tables {
		if table.Table == "transfer_contract" {
			continue
		}
		if err := self.countWindows(ctx, table.Table, contractLegacyExportOldName(table.Leaf), self.inputs.cutover); err != nil {
			return err
		}
	}
	for _, leaf := range self.leaves {
		if err := self.countWindows(ctx, leaf.Leaf, contractLegacyExportOldName(leaf.Leaf), leaf.upper); err != nil {
			return err
		}
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportSwapped, contractLegacyExportVerified)
		var kept, recorded int64
		Raise(tx.QueryRow(ctx, `SELECT coalesce(sum(kept_rows), 0)::bigint FROM contract_legacy_export.tally WHERE relation = 'transfer_contract'`).Scan(&kept))
		Raise(tx.QueryRow(ctx, `SELECT row_count FROM contract_legacy_export.keep_table WHERE table_name = 'transfer_contract'`).Scan(&recorded))
		if kept != recorded {
			panic(contractLegacyExportRefused(step, fmt.Sprintf("the detached legacy holds %d kept contracts, the kept leaf took %d", kept, recorded)))
		}
		RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_legacy_export.verified WHERE dropped_time IS NULL`))
		RaisePgResult(tx.Exec(ctx, `
			INSERT INTO contract_legacy_export.verified (relation, relation_oid, row_count)
			SELECT relation.name, to_regclass(relation.name)::oid, coalesce(sum(tally.row_count), 0)
			FROM unnest($1::text[], $2::text[]) AS relation (tallied, name)
			LEFT JOIN contract_legacy_export.tally ON tally.relation = relation.tallied
			GROUP BY relation.name
			ON CONFLICT (relation) DO NOTHING`, self.talliedNames(), self.detachedNames()))
		setContractLegacyExportStep(ctx, tx, contractLegacyExportVerified)
		settings.beforeCommit(ctx, tx, "verified")
	}); err != nil {
		return err
	}
	settings.committed("verified", 0)
	return self.logVerified(ctx)
}

// The detached relations, and the names their tallies are under.
func (self *contractLegacyExportPlan) detachedNames() (names []string) {
	for _, table := range ContractPartitionTables {
		names = append(names, contractLegacyExportOldName(ContractLegacyPartitionName(table)))
	}
	for _, leaf := range self.leaves {
		names = append(names, contractLegacyExportOldName(leaf.Leaf))
	}
	return
}

func (self *contractLegacyExportPlan) talliedNames() (names []string) {
	names = append(names, ContractPartitionTables...)
	for _, leaf := range self.leaves {
		names = append(names, leaf.Leaf)
	}
	return
}

// Where a relation's tally goes on: the end of its windows, or its oldest id's
// millisecond, with a first window below it of no rows. done when the relation
// holds no row.
func (self *contractLegacyExportPlan) tallyStart(ctx context.Context, tallied string, relation string, upper Id) (lower Id, err error) {
	settings := self.settings
	var last *Id
	if err = contractLegacyExportRead(ctx, func(conn PgConn) {
		last = nil
		Raise(conn.QueryRow(ctx, `SELECT (SELECT upper_id FROM contract_legacy_export.tally WHERE relation = $1 ORDER BY lower_id DESC LIMIT 1)`, tallied).Scan(&last))
	}); err != nil {
		return
	}
	if last != nil {
		return *last, nil
	}
	err = settings.tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
		var oldest *Id
		Raise(tx.QueryRow(ctx, fmt.Sprintf(`SELECT (SELECT contract_id FROM ONLY %s ORDER BY contract_id LIMIT 1)`, relation)).Scan(&oldest))
		lower = upper
		if oldest != nil && oldest.Less(upper) {
			lower = ContractIdFloor(ContractIdTime(*oldest))
		}
		if lower != (Id{}) {
			RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_legacy_export.tally (relation, lower_id, upper_id, row_count) VALUES ($1, $2, $3, 0)`, tallied, Id{}, lower))
		}
	})
	return
}

// Counts a detached relation's rows in windows of ids, each committed with its
// count.
func (self *contractLegacyExportPlan) countWindows(ctx context.Context, tallied string, relation string, upper Id) error {
	const step = "verify"
	settings := self.settings
	lower, err := self.tallyStart(ctx, tallied, relation, upper)
	if err != nil {
		return fmt.Errorf("%s: %w", relation, err)
	}
	started := time.Now()
	total := int64(0)
	if err := self.windowsPlanned(ctx, lower, upper, contractLegacyExportCountSql, func(tx PgTx, lower Id, upper Id) func() {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportSwapped, contractLegacyExportVerified)
		var rows int64
		Raise(tx.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM ONLY %s WHERE $1 <= contract_id AND contract_id < $2`, relation), lower, upper).Scan(&rows))
		RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_legacy_export.tally (relation, lower_id, upper_id, row_count) VALUES ($1, $2, $3, $4)`, tallied, lower, upper, rows))
		settings.beforeCommit(ctx, tx, "tally")
		return func() {
			total += rows
			settings.committed("tally", int(rows))
		}
	}); err != nil {
		return fmt.Errorf("%s: %w", relation, err)
	}
	if 0 < total {
		settings.logf("%s: %d rows counted in %s", relation, total, time.Since(started).Round(time.Second))
	}
	return nil
}

// The detached contracts, window by window: every one kept, archived or
// unarchived by the capture trigger's rule, and the week's leaf equal to its
// archived ones and its replaced leaf's rows.
func (self *contractLegacyExportPlan) verifyContracts(ctx context.Context, run *contractLegacyExportRun) error {
	// below the first captured week every contract is kept
	if err := self.verifyRange(ctx, run, nil, self.lower()); err != nil {
		return err
	}
	for _, leaf := range self.leaves {
		if err := self.verifyRange(ctx, run, leaf, leaf.upper); err != nil {
			return err
		}
	}
	return nil
}

func (self *contractLegacyExportPlan) verifyRange(ctx context.Context, run *contractLegacyExportRun, leaf *ContractLegacyExportLeaf, upper Id) error {
	const step = "verify"
	settings := self.settings
	// from the oldest contract, or from the first captured week when it is
	// later: a week's leaf is compared whole, also where the legacy holds nothing
	lower, err := self.tallyStart(ctx, "transfer_contract", contractLegacyExportOldName(ContractLegacyPartitionName("transfer_contract")), self.lower())
	if err != nil {
		return err
	}
	name := "the contracts below the captured weeks"
	if leaf != nil {
		name = leaf.Leaf
	}
	return self.windowsPlanned(ctx, lower, upper, contractLegacyExportBitmapSql, func(tx PgTx, lower Id, upper Id) func() {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportSwapped, contractLegacyExportVerified)
		var rows, kept, unarchived, open, recent int64
		captured := contractLegacyExportSet{}
		Raise(tx.QueryRow(ctx, contractLegacyExportVerifySql, lower, upper, run.KeepCloseTime, run.KeepMintId).Scan(&rows, &kept, &captured.rows, &captured.digest, &unarchived, &open, &recent))
		var problems []string
		refuse := func(refused bool, format string, args ...any) {
			if refused {
				problems = append(problems, fmt.Sprintf(format, args...))
			}
		}
		refuse(0 < open, "%d contracts without an outcome are not kept", open)
		refuse(0 < recent, "%d contracts closed at or after %s, minted inside the horizon or never closed are not kept", recent, run.KeepCloseTime.Format(time.RFC3339))
		if leaf == nil {
			refuse(0 < captured.rows+unarchived, "%d contracts below the captured weeks are not kept", captured.rows+unarchived)
		} else {
			expected := newContractLegacyExportSum()
			expected.add(captured)
			expected.add(queryContractLegacyExportSet(ctx, tx, fmt.Sprintf(
				`SELECT count(*), coalesce(sum(%s), 0) FROM ONLY %s AS replaced WHERE $1 <= replaced.contract_id AND replaced.contract_id < $2`,
				contractLegacyExportArchiveDigestSql("replaced"), contractLegacyExportTableName(contractLegacyExportOldSchema, leaf.Leaf),
			), lower, upper))
			archived := queryContractLegacyExportSet(ctx, tx, fmt.Sprintf(
				`SELECT count(*), coalesce(sum(%s), 0) FROM ONLY public.%s AS archived WHERE $1 <= archived.contract_id AND archived.contract_id < $2
					AND NOT EXISTS (SELECT 1 FROM contract_legacy_export.archive_log AS logged WHERE logged.leaf = '%s' AND logged.contract_id = archived.contract_id)`,
				contractLegacyExportArchiveDigestSql("archived"), quoteIdentifier(leaf.Leaf), leaf.Leaf,
			), lower, upper)
			refuse(archived != expected.set(), "%s holds %s, not the %s of the legacy and the leaf it replaced", leaf.Leaf, archived, expected.set())
		}
		if 0 < len(problems) {
			panic(fmt.Errorf("%w: %s, %s to %s: %s", errContractLegacyExportMismatch, name, contractLegacyExportIdText(lower), contractLegacyExportIdText(upper), strings.Join(problems, "; ")))
		}
		RaisePgResult(tx.Exec(ctx,
			`INSERT INTO contract_legacy_export.tally (relation, lower_id, upper_id, row_count, captured_rows, kept_rows, unarchived_rows) VALUES ('transfer_contract', $1, $2, $3, $4, $5, $6)`,
			lower, upper, rows, captured.rows, kept, unarchived,
		))
		settings.beforeCommit(ctx, tx, "verify")
		return func() {
			settings.committed("verify", int(rows))
		}
	})
}

// As windows, with the plan settings of each window.
func (self *contractLegacyExportPlan) windowsPlanned(ctx context.Context, lower Id, upper Id, planSql []string, read func(tx PgTx, lower Id, upper Id) func()) error {
	return self.windows(ctx, lower, upper, func(tx PgTx, lower Id, upper Id) func() {
		RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = on`))
		RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_indexscan = on`))
		for _, setting := range planSql {
			RaisePgResult(tx.Exec(ctx, setting))
		}
		return read(tx, lower, upper)
	})
}

func (self *contractLegacyExportPlan) verifySql() (statements []string) {
	for _, leaf := range self.leaves {
		statements = append(statements, contractLegacyExportInline(contractLegacyExportVerifySql, []any{leaf.lower, leaf.upper, self.keepCloseTime, self.keepMintId}))
	}
	for _, name := range self.detachedNames() {
		statements = append(statements, fmt.Sprintf("SELECT count(*) FROM ONLY %s WHERE <a window of contract ids>", name))
	}
	return
}

// The detached relations as verified, with their tallies.
func (self *contractLegacyExportPlan) logVerified(ctx context.Context) error {
	settings := self.settings
	return contractLegacyExportRead(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, `
			SELECT week.leaf, coalesce(sum(tally.row_count), 0)::bigint, coalesce(sum(tally.captured_rows), 0)::bigint, coalesce(sum(tally.kept_rows), 0)::bigint, coalesce(sum(tally.unarchived_rows), 0)::bigint
			FROM contract_legacy_export.week
			LEFT JOIN contract_legacy_export.tally ON tally.relation = 'transfer_contract' AND week.lower_id <= tally.lower_id AND tally.lower_id < week.upper_id
			GROUP BY week.leaf ORDER BY week.leaf`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var leaf string
				var rows, captured, kept, unarchived int64
				Raise(result.Scan(&leaf, &rows, &captured, &kept, &unarchived))
				settings.logf("week %s: %d contracts of the legacy, %d archived, %d kept, %d that nothing archives", leaf, rows, captured, kept, unarchived)
			}
		})
		result, err = conn.Query(ctx, `SELECT relation, row_count, coalesce(pg_total_relation_size(to_regclass(relation)), 0), dropped_time IS NOT NULL FROM contract_legacy_export.verified ORDER BY relation`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var relation string
				var rows, bytes int64
				var dropped bool
				Raise(result.Scan(&relation, &rows, &bytes, &dropped))
				settings.logf("verified %s: %d rows, %d GiB, dropped %t", relation, rows, bytes/gibibyte, dropped)
			}
		})
	})
}

// What the operator types to drop one detached table.
type ContractLegacyExportDrop struct {
	// the schema qualified name of the detached table
	Table string
	// the same, typed as the confirmation, and the row count verify printed
	ConfirmTable string
	ConfirmRows  int64
}

// Drop: one detached table, once verified, by name. The point of no return: an
// undo is refused from here on.
func DropContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates, drop ContractLegacyExportDrop) error {
	const step = "drop"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if run == nil || !contractLegacyExportStepAtLeast(run.Step, contractLegacyExportVerified) {
		return contractLegacyExportRefused(step, "the run is not verified")
	}
	var problems []string
	known := false
	for _, name := range plan.detachedNames() {
		known = known || name == drop.Table
	}
	if !known {
		problems = append(problems, fmt.Sprintf("%q is not a detached table of the export (%s)", drop.Table, strings.Join(plan.detachedNames(), ", ")))
	}
	if drop.ConfirmTable != drop.Table {
		problems = append(problems, fmt.Sprintf("the confirmation names %q, not %q", drop.ConfirmTable, drop.Table))
	}
	if gates == nil || strings.TrimSpace(gates.OwnerGo) == "" {
		problems = append(problems, "no owner go")
	}
	var rows int64
	var relationOid, recordedOid uint32
	var dropped, verified bool
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, `SELECT row_count, relation_oid, coalesce(to_regclass(relation)::oid, 0), dropped_time IS NOT NULL FROM contract_legacy_export.verified WHERE relation = $1`, drop.Table)
		WithPgResult(result, err, func() {
			if result.Next() {
				verified = true
				Raise(result.Scan(&rows, &recordedOid, &relationOid, &dropped))
			}
		})
	}); err != nil {
		return err
	}
	switch {
	case !verified:
		problems = append(problems, fmt.Sprintf("%q is not verified", drop.Table))
	case dropped:
		problems = append(problems, fmt.Sprintf("%q is dropped already", drop.Table))
	case relationOid != recordedOid:
		problems = append(problems, fmt.Sprintf("%q is not the relation that was verified", drop.Table))
	case drop.ConfirmRows != rows:
		problems = append(problems, fmt.Sprintf("the confirmation's %d rows are not the verified count of %q", drop.ConfirmRows, drop.Table))
	}
	statement := fmt.Sprintf("DROP TABLE %s", drop.Table)
	if settings.DryRun {
		for _, problem := range problems {
			settings.logf("drop would refuse: %s", problem)
		}
		settings.logf("%s;", statement)
		return nil
	}
	if 0 < len(problems) {
		return contractLegacyExportRefused(step, problems...)
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		problems := settings.gateProblems(gates, true, contractLegacyExportWritesNone)
		databaseProblems, err := settings.databaseProblems(ctx, plan.publicRelations(), true)
		if err != nil {
			return err
		}
		if problems = append(problems, databaseProblems...); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		scope := &contractLockScope{relations: []string{drop.Table}, toast: true, request: contractLockAccessExclusive, settings: settings.LockSettings}
		start := time.Now()
		if err := contractPartitionRetryWhen(ctx, scope, func() error {
			err := settings.tx(ctx, func(tx PgTx) {
				requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportVerified, contractLegacyExportDropping)
				RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.DropWorkTimeout)))
				RaisePgResult(tx.Exec(ctx, statement))
				RaisePgResult(tx.Exec(ctx, `UPDATE contract_legacy_export.verified SET dropped_time = now() AT TIME ZONE 'UTC', owner_go = $2 WHERE relation = $1`, drop.Table, gates.OwnerGo))
				setContractLegacyExportStep(ctx, tx, contractLegacyExportDropping)
				settings.beforeCommit(ctx, tx, "drop")
			})
			if err == nil && settings.Hooks != nil && settings.Hooks.AfterCommit != nil {
				err = settings.Hooks.AfterCommit(ctx, step)
			}
			return err
		}, settings.LockAttempts, settings.LockRetryWait, settings.logf); err != nil {
			// The server unlinks the table's files inside its commit, after the
			// commit record: a TB-size table can outlast PgCommitTimeout, and the
			// commit's answer is then an error for a drop that is durable
			// (12-08: 571 GiB and 1,821 GiB tables). The record decides: the
			// table gone and its row marked dropped is a made drop.
			committed, readErr := plan.dropCommitted(ctx, drop.Table)
			if readErr != nil || !committed {
				return fmt.Errorf("drop %s: %w", drop.Table, err)
			}
			settings.logf("drop %s: the commit's answer was lost (%v), and the record says dropped", drop.Table, err)
		}
		settings.committed("dropped", 0)
		settings.logf("dropped %s (%d rows) in %s", drop.Table, rows, time.Since(start).Round(time.Millisecond))
		return nil
	})
}

// Whether the drop of table is made: the table gone and its verified row
// marked dropped, read in a transaction of its own.
func (self *contractLegacyExportPlan) dropCommitted(ctx context.Context, table string) (committed bool, err error) {
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `
			SELECT coalesce((SELECT dropped_time IS NOT NULL FROM contract_legacy_export.verified WHERE relation = $1), false)
				AND to_regclass($1) IS NULL`, table).Scan(&committed))
	})
	return
}

// Finish: once every detached table is dropped, the tool's triggers, checks and
// schemas.
func FinishContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "finish"
	run, err := contractLegacyExportRunNow(ctx)
	if err != nil {
		return err
	}
	if run == nil || run.Step != contractLegacyExportDropping {
		return contractLegacyExportRefused(step, "nothing was dropped")
	}
	plan, _, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	var left []string
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		for _, name := range plan.detachedNames() {
			if contractLegacyExportRelationExists(ctx, conn, name) {
				left = append(left, name+" is not dropped")
			}
		}
	}); err != nil {
		return err
	}
	if settings.DryRun {
		live, work := plan.abortSql()
		for _, statement := range live {
			settings.logf("%s;", statement.statement)
		}
		for _, statement := range work {
			settings.logf("%s;", statement)
		}
		return nil
	}
	if 0 < len(left) {
		return contractLegacyExportRefused(step, left...)
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		if problems := settings.gateProblems(gates, false, contractLegacyExportWritesNone); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		if err := plan.publishStatistics(ctx); err != nil {
			return err
		}
		return plan.abort(ctx)
	})
}

// The kept leaves' statistics objects that are still in the work schema.
const contractLegacyExportStatisticsSql = `
	SELECT quote_ident(object.stxname)
	FROM pg_statistic_ext AS object
	JOIN pg_class AS relation ON relation.oid = object.stxrelid
	WHERE object.stxnamespace = to_regnamespace($1) AND relation.relnamespace = 'public'::regnamespace
	ORDER BY object.stxname
`

// Moves the kept leaves' statistics objects into the public schema, under the
// names that went with the dropped leaves'.
func (self *contractLegacyExportPlan) publishStatistics(ctx context.Context) error {
	settings := self.settings
	names := []string{}
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, contractLegacyExportStatisticsSql, contractLegacyExportSchema)
		WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				Raise(result.Scan(&name))
				names = append(names, name)
			}
		})
	}); err != nil {
		return err
	}
	for _, name := range names {
		if err := settings.tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, fmt.Sprintf("ALTER STATISTICS %s.%s SET SCHEMA public", contractLegacyExportSchema, name)))
			settings.beforeCommit(ctx, tx, "statistics")
		}); err != nil {
			return fmt.Errorf("the statistics object %s: %w", name, err)
		}
		settings.committed("statistics", 0)
	}
	return nil
}

// Status: where a run stands, read only.
func ContractLegacyExportStatus(ctx context.Context, settings *ContractLegacyExportSettings) error {
	return contractLegacyExportRead(ctx, func(conn PgConn) {
		run := readContractLegacyExportRun(ctx, conn)
		if run == nil {
			settings.logf("no run is in progress")
			return
		}
		settings.logf("run %s at %q: the legacy below %s, captured from the week of %s, closed before %s", run.RunId, run.Step, contractLegacyExportIdText(run.Cutover), run.FromWeek.Format(time.DateOnly), run.KeepCloseTime.Format(time.RFC3339))
		result, err := conn.Query(ctx, `
			SELECT week.leaf, week.captured_rows, week.merged_rows, week.removed_rows,
				(SELECT count(*) FROM contract_legacy_export.batch WHERE batch.week_start = week.week_start AND source = 'legacy'),
				(SELECT max(upper_id::text) FROM contract_legacy_export.batch WHERE batch.week_start = week.week_start AND source = 'legacy'),
				week.capture_upper_id::text
			FROM contract_legacy_export.week ORDER BY week.week_start`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var leaf, upper string
				var captured, merged, removed, batches int64
				var reached *string
				Raise(result.Scan(&leaf, &captured, &merged, &removed, &batches, &reached, &upper))
				at := "nothing"
				if reached != nil {
					at = *reached
				}
				settings.logf("%s: %d captured in %d batches to %s of %s, %d merged, %d removed as kept", leaf, captured, batches, at, upper, merged, removed)
			}
		})
		result, err = conn.Query(ctx, `SELECT reason, count(*) FROM contract_legacy_export.keep_contract GROUP BY reason ORDER BY reason`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var reason string
				var count int64
				Raise(result.Scan(&reason, &count))
				settings.logf("kept %s: %d", reason, count)
			}
		})
		result, err = conn.Query(ctx, `SELECT relation, row_count, dropped_time IS NOT NULL FROM contract_legacy_export.verified ORDER BY relation`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var relation string
				var rows int64
				var dropped bool
				Raise(result.Scan(&relation, &rows, &dropped))
				settings.logf("verified %s: %d rows, dropped %t", relation, rows, dropped)
			}
		})
	})
}
