// The legacy export's check, swap and undo (db_contract_legacy_export.go).
//
// The swap is one transaction that writes no row: under ACCESS EXCLUSIVE on the
// contract parents, their legacy leaves, the archive's parent, its DEFAULT
// partition and the captured weeks' leaves it compares the kept rows with their
// copies once more, then detaches and attaches. The undo is the same in
// reverse, with the kept rows' changes since the swap carried back.
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// What the caller's locks found changed since the copies: caught up and tried
// again.
type contractLegacyExportChangedError struct {
	changes []string
}

func (self *contractLegacyExportChangedError) Error() string {
	return "changed since the copies: " + strings.Join(self.changes, "; ")
}

func (self *contractLegacyExportPlan) workTable(table *ContractLegacyExportTable) string {
	return contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf)
}

// Every relation the swap and the undo lock, parents first, as application
// statements take them.
func (self *contractLegacyExportPlan) lockTargets(work string, old string) (only []string, relations []string) {
	for _, table := range ContractPartitionTables {
		only = append(only, "public."+quoteIdentifier(table))
	}
	only = append(only, "public.st_provider_usage_archive")
	for _, table := range ContractPartitionTables {
		relations = append(relations, "public."+quoteIdentifier(ContractLegacyPartitionName(table)))
	}
	if self.inputs.Archive.DefaultLeaf != "" {
		relations = append(relations, "public."+quoteIdentifier(self.inputs.Archive.DefaultLeaf))
	}
	for _, leaf := range self.leaves {
		relations = append(relations, "public."+quoteIdentifier(leaf.Leaf))
	}
	for _, schema := range []string{work, old} {
		if schema == "" {
			continue
		}
		for _, table := range ContractPartitionTables {
			relations = append(relations, contractLegacyExportTableName(schema, ContractLegacyPartitionName(table)))
		}
		for _, leaf := range self.leaves {
			relations = append(relations, contractLegacyExportTableName(schema, leaf.Leaf))
		}
	}
	return
}

func (self *contractLegacyExportPlan) lockSql(work string, old string) string {
	only, relations := self.lockTargets(work, old)
	locked := []string{}
	for _, relation := range only {
		locked = append(locked, "ONLY "+relation)
	}
	locked = append(locked, relations...)
	return fmt.Sprintf("LOCK TABLE %s IN ACCESS EXCLUSIVE MODE", strings.Join(locked, ", "))
}

func (self *contractLegacyExportPlan) lockScope(work string, old string) *contractLockScope {
	only, relations := self.lockTargets(work, old)
	return &contractLockScope{only: only, relations: relations, toast: true, request: contractLockAccessExclusive, settings: self.settings.LockSettings}
}

// Replaces parent's partition name by the relation of the same name in the
// schema from, and moves the detached one to the schema to.
func contractLegacyExportReplaceSql(parent string, name string, bound string, from string, to string) []string {
	public := "public." + quoteIdentifier(name)
	return []string{
		fmt.Sprintf("ALTER TABLE public.%s DETACH PARTITION %s", quoteIdentifier(parent), public),
		fmt.Sprintf("ALTER TABLE %s SET SCHEMA %s", public, quoteIdentifier(to)),
		fmt.Sprintf("ALTER TABLE %s SET SCHEMA public", contractLegacyExportTableName(from, name)),
		fmt.Sprintf("ALTER TABLE public.%s ATTACH PARTITION %s %s", quoteIdentifier(parent), public, bound),
	}
}

// Freezes a detached leaf: any write to it is refused, by whoever.
func contractLegacyExportFreezeSql(name string) []string {
	detached := contractLegacyExportTableName(contractLegacyExportOldSchema, name)
	return []string{
		fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION contract_legacy_export.frozen()", contractLegacyExportFrozenTrigger, detached),
		fmt.Sprintf("ALTER TABLE %s ENABLE ALWAYS TRIGGER %s", detached, contractLegacyExportFrozenTrigger),
	}
}

func (self *contractLegacyExportPlan) thawSql() (statements []string) {
	names := []string{}
	for _, table := range ContractPartitionTables {
		names = append(names, ContractLegacyPartitionName(table))
	}
	for _, leaf := range self.leaves {
		names = append(names, leaf.Leaf)
	}
	for _, name := range names {
		statements = append(statements, fmt.Sprintf("DROP TRIGGER %s ON %s", contractLegacyExportFrozenTrigger, contractLegacyExportTableName(contractLegacyExportOldSchema, name)))
	}
	return
}

func (self *contractLegacyExportPlan) legacyBoundSql() string {
	return fmt.Sprintf("FOR VALUES FROM (MINVALUE) TO (%s)", contractIdLiteral(self.inputs.cutover))
}

func (self *contractLegacyExportPlan) weekBoundSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf("FOR VALUES FROM (%s) TO (%s)", contractIdLiteral(leaf.lower), contractIdLiteral(leaf.upper))
}

// The week leaf's TRUNCATE guards, as they stand on the public leaf.
func (self *contractLegacyExportPlan) weekGuards(leaf *ContractLegacyExportLeaf) (guards []ContractLegacyExportTrigger) {
	for _, trigger := range leaf.Triggers {
		if trigger.Truncate && !trigger.Cloned {
			guards = append(guards, trigger)
		}
	}
	return
}

// The swap's catalog work, after its checks.
func (self *contractLegacyExportPlan) swapSql() (statements []string) {
	tables := slices.Clone(ContractPartitionTables)
	slices.Reverse(tables)
	for _, table := range tables {
		statements = append(statements, contractLegacyExportReplaceSql(table, ContractLegacyPartitionName(table), self.legacyBoundSql(), contractLegacyExportSchema, contractLegacyExportOldSchema)...)
		statements = append(statements, contractLegacyExportFreezeSql(ContractLegacyPartitionName(table))...)
	}
	for _, leaf := range self.leaves {
		public := "public." + quoteIdentifier(leaf.Leaf)
		statements = append(statements, contractLegacyExportReplaceSql("st_provider_usage_archive", leaf.Leaf, self.weekBoundSql(leaf), contractLegacyExportSchema, contractLegacyExportOldSchema)...)
		statements = append(statements, contractLegacyExportFreezeSql(leaf.Leaf)...)
		for _, guard := range self.weekGuards(leaf) {
			if definition, ok := guard.onTable(leaf.Leaf, "public", leaf.Leaf); ok {
				statements = append(statements, definition)
			}
		}
		statements = append(statements, fmt.Sprintf("ALTER TABLE %s RESET (autovacuum_enabled)", public))
		if 0 < len(leaf.Reloptions) {
			statements = append(statements, fmt.Sprintf("ALTER TABLE %s SET (%s)", public, strings.Join(leaf.Reloptions, ", ")))
		}
		// what is archived from here on, for an undo
		statements = append(statements, self.leafLogSql(leaf)...)
	}
	return
}

// The undo's catalog work: the swap's in reverse. The detached leaves' bound
// checks let them attach without a scan.
func (self *contractLegacyExportPlan) undoSql() (statements []string) {
	for _, leaf := range self.leaves {
		work := contractLegacyExportTableName(contractLegacyExportSchema, leaf.Leaf)
		statements = append(statements, contractLegacyExportReplaceSql("st_provider_usage_archive", leaf.Leaf, self.weekBoundSql(leaf), contractLegacyExportOldSchema, contractLegacyExportSchema)...)
		for _, guard := range self.weekGuards(leaf) {
			statements = append(statements, fmt.Sprintf("DROP TRIGGER %s ON %s", quoteIdentifier(guard.Name), work))
		}
		statements = append(statements,
			fmt.Sprintf("DROP TRIGGER %s ON %s", contractLegacyExportLogTrigger, work),
			fmt.Sprintf("ALTER TABLE %s SET (autovacuum_enabled = false)", work),
		)
	}
	tables := slices.Clone(ContractPartitionTables)
	slices.Reverse(tables)
	for _, table := range tables {
		statements = append(statements, contractLegacyExportReplaceSql(table, ContractLegacyPartitionName(table), self.legacyBoundSql(), contractLegacyExportOldSchema, contractLegacyExportSchema)...)
	}
	return
}

// Contracts that a kept leaf and a staged leaf both hold.
func (self *contractLegacyExportPlan) keptAndStagedSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf(
		"SELECT count(*) FROM %s AS kept JOIN %s AS staged ON staged.contract_id = kept.contract_id",
		contractLegacyExportTableName(contractLegacyExportSchema, ContractLegacyPartitionName("transfer_contract")), self.stage(leaf),
	)
}

// Everything that must hold where nothing can change it: what the swap checks
// under its locks, and what its rehearsal measures without them. Returns what
// changed since the copies.
func (self *contractLegacyExportPlan) lockedProblems(ctx context.Context, tx PgTx) (changes []string) {
	changed := func(format string, args ...any) {
		changes = append(changes, fmt.Sprintf(format, args...))
	}
	var logged int64
	Raise(tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM contract_legacy_export.archive_log LIMIT 1) AS logged`).Scan(&logged))
	if 0 < logged {
		changed("rows were archived into the captured weeks")
	}
	setContractLegacyExportKeepPlan(ctx, tx)
	for _, missing := range self.missingKeep(ctx, tx) {
		changed("%s", missing)
	}
	for i := range self.inputs.Tables {
		table := &self.inputs.Tables[i]
		var recorded contractLegacyExportSet
		err := tx.QueryRow(ctx, `SELECT row_count, digest::text FROM contract_legacy_export.keep_table WHERE table_name = $1`, table.Table).Scan(&recorded.rows, &recorded.digest)
		if err != nil {
			changed("%s has no kept leaf", table.Leaf)
			continue
		}
		source, copied := self.compareKept(ctx, tx, table)
		if source != copied || copied != recorded {
			changed("the kept rows of %s are %s, their copies %s, recorded %s", table.Leaf, source, copied, recorded)
		}
	}
	for _, leaf := range self.leaves {
		var both int64
		Raise(tx.QueryRow(ctx, self.keptAndStagedSql(leaf)).Scan(&both))
		if 0 < both {
			changed("%d kept contracts are staged in %s", both, leaf.Leaf)
		}
	}
	return
}

// An attach of child to a fresh clone of parent, rolled back: its index names
// must all be attached, and none built, or the swap would build one under its
// locks. The clone is empty, so nothing live is locked.
func (self *contractLegacyExportPlan) rehearseAttach(ctx context.Context, parent string, child string, bound string) (problems []string, err error) {
	errRehearsed := errors.New("rehearsed")
	err = self.settings.tx(ctx, func(tx PgTx) {
		probe := contractLegacyExportTableName(contractLegacyExportSchema, "attach_probe")
		before := readContractLegacyExportIndexes(ctx, tx, contractLegacyExportSchema, child)
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
			"CREATE TABLE %s (LIKE public.%s INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS INCLUDING INDEXES) PARTITION BY RANGE (contract_id)",
			probe, quoteIdentifier(parent),
		)))
		// LIKE makes every check valid; a parent's check that is not valid takes
		// a child's that is not
		notValid := []string{}
		result, err := tx.Query(ctx, `SELECT quote_ident(conname), pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = to_regclass($1) AND contype = 'c' AND NOT convalidated`, "public."+quoteIdentifier(parent))
		WithPgResult(result, err, func() {
			for result.Next() {
				var name, definition string
				Raise(result.Scan(&name, &definition))
				notValid = append(notValid, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", probe, name), fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s", probe, name, definition))
			}
		})
		for _, statement := range notValid {
			RaisePgResult(tx.Exec(ctx, statement))
		}
		RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(self.settings.SwapWorkTimeout)))
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ATTACH PARTITION %s %s", probe, contractLegacyExportTableName(contractLegacyExportSchema, child), bound)))
		after := readContractLegacyExportIndexes(ctx, tx, contractLegacyExportSchema, child)
		if len(after) != len(before) {
			problems = append(problems, fmt.Sprintf("an attach of %s builds %d indexes", child, len(after)-len(before)))
		}
		var unattached int64
		Raise(tx.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_index AS index
			WHERE index.indrelid = to_regclass($1) AND NOT EXISTS (
				SELECT 1 FROM pg_inherits AS inheritance JOIN pg_index AS child ON child.indexrelid = inheritance.inhrelid
				WHERE inheritance.inhparent = index.indexrelid AND child.indrelid = to_regclass($2) AND child.indisvalid
			)`, probe, contractLegacyExportTableName(contractLegacyExportSchema, child)).Scan(&unattached))
		if 0 < unattached {
			problems = append(problems, fmt.Sprintf("an attach of %s leaves %d parent indexes without one", child, unattached))
		}
		panic(errRehearsed)
	})
	if errors.Is(err, errRehearsed) {
		err = nil
	}
	return
}

// Every attach of the swap, rehearsed.
func (self *contractLegacyExportPlan) rehearseAttaches(ctx context.Context) (problems []string, err error) {
	for i := range self.inputs.Tables {
		table := &self.inputs.Tables[i]
		attached, err := self.rehearseAttach(ctx, table.Table, table.Leaf, self.legacyBoundSql())
		if err != nil {
			return nil, fmt.Errorf("rehearse the attach of %s: %w", table.Leaf, err)
		}
		problems = append(problems, attached...)
	}
	for _, leaf := range self.leaves {
		attached, err := self.rehearseAttach(ctx, "st_provider_usage_archive", leaf.Leaf, self.weekBoundSql(leaf))
		if err != nil {
			return nil, fmt.Errorf("rehearse the attach of %s: %w", leaf.Leaf, err)
		}
		problems = append(problems, attached...)
	}
	return
}

// Check: every batch committed, the log applied, the staged leaves equal to
// what was written to them, every attach of the swap rehearsed and the checks
// under its locks measured. Reads the staged leaves whole, in windows.
func CheckContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings) error {
	const step = "check"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if run == nil {
		return contractLegacyExportRefused(step, "nothing is prepared")
	}
	if settings.Policy == nil {
		return contractLegacyExportRefused(step, "the reaper's payment and block rules were not read")
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		return plan.check(ctx)
	})
}

func (self *contractLegacyExportPlan) check(ctx context.Context) error {
	const step = "check"
	settings := self.settings
	at := ""
	if err := settings.tx(ctx, func(tx PgTx) {
		at = requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportKept, contractLegacyExportChecked).Step
	}); err != nil {
		return err
	}
	if err := self.catchUp(ctx, step, at); err != nil {
		return err
	}
	var problems []string
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		problems = append(problems, self.incompleteWeeks(ctx, conn, contractLegacyExportSourceLegacy)...)
		problems = append(problems, self.incompleteWeeks(ctx, conn, contractLegacyExportSourceArchive)...)
	}); err != nil {
		return err
	}
	for _, leaf := range self.leaves {
		staged, recorded, err := self.checkStage(ctx, leaf)
		if err != nil {
			return fmt.Errorf("the staged rows of %s: %w", leaf.Leaf, err)
		}
		if staged != recorded {
			problems = append(problems, fmt.Sprintf("the staged leaf %s holds %s, not the %s written to it", leaf.Leaf, staged, recorded))
		}
		settings.logf("the staged leaf %s holds %s", leaf.Leaf, staged)
	}
	attachProblems, err := self.rehearseAttaches(ctx)
	if err != nil {
		return err
	}
	problems = append(problems, attachProblems...)
	duration, changes, err := self.rehearseLocked(ctx)
	if err != nil {
		return err
	}
	if 0 < len(changes) {
		// beside the check; the swap catches up with it, and judges what is left
		// under its locks
		settings.logf("%s: changed meanwhile: %s", step, strings.Join(changes, "; "))
	}
	if settings.MaxLockedCheck < duration {
		problems = append(problems, fmt.Sprintf("the checks under the swap's locks take %s, past %s", duration.Round(time.Millisecond), settings.MaxLockedCheck))
	}
	if 0 < len(problems) {
		return contractLegacyExportRefused(step, problems...)
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportKept, contractLegacyExportChecked)
		for _, leaf := range self.leaves {
			RaisePgResult(tx.Exec(ctx, "ANALYZE "+self.stage(leaf)))
		}
		setContractLegacyExportStep(ctx, tx, contractLegacyExportChecked)
		settings.beforeCommit(ctx, tx, "checked")
	}); err != nil {
		return err
	}
	settings.committed("checked", 0)
	settings.logf("checked: the swap's checks take %s", duration.Round(time.Millisecond))
	return nil
}

// The times check builds the kept leaves again.
const contractLegacyExportCatchUps = 3

// Applies the log, and builds the kept leaves again for what changed since the
// keep step: a kept contract that was written or reaped, or one that is to be
// kept since. What changes after that is the swap's to catch up with.
func (self *contractLegacyExportPlan) catchUp(ctx context.Context, step string, at string) error {
	for range contractLegacyExportCatchUps {
		if _, err := self.applyLog(ctx, nil); err != nil {
			return err
		}
		missing, err := self.paymentPass(ctx, step)
		if err != nil {
			return err
		}
		_, changes, err := self.rehearseLocked(ctx)
		if err != nil {
			return err
		}
		if changes = append(missing, changes...); len(changes) == 0 {
			return nil
		}
		self.settings.logf("%s: built again: %s", step, strings.Join(changes, "; "))
		if err := self.buildKeep(ctx, at); err != nil {
			return err
		}
	}
	return nil
}

// The checks the swap makes under its locks, made without them: how long they
// take, and what they find. Read twice, so the second is warm.
func (self *contractLegacyExportPlan) rehearseLocked(ctx context.Context) (duration time.Duration, changes []string, err error) {
	for range 2 {
		var start time.Time
		if err = self.settings.tx(ctx, func(tx PgTx) {
			start = time.Now()
			changes = self.lockedProblems(ctx, tx)
			duration = time.Since(start)
		}); err != nil {
			return
		}
	}
	return
}

// The rows of a staged leaf, read in windows of mint time, and what its batches
// wrote: captured and merged, less removed.
func (self *contractLegacyExportPlan) checkStage(ctx context.Context, leaf *ContractLegacyExportLeaf) (staged contractLegacyExportSet, recorded contractLegacyExportSet, err error) {
	total := newContractLegacyExportSum()
	err = self.windows(ctx, leaf.lower, leaf.upper, func(tx PgTx, lower Id, upper Id) func() {
		set := queryContractLegacyExportSet(ctx, tx, fmt.Sprintf(
			"SELECT count(*), coalesce(sum(%s), 0) FROM %s AS staged WHERE $1 <= staged.contract_id AND staged.contract_id < $2",
			contractLegacyExportArchiveDigestSql("staged"), self.stage(leaf),
		), lower, upper)
		return func() {
			total.add(set)
		}
	})
	if err != nil {
		return
	}
	staged = total.set()
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		recorded = queryContractLegacyExportSet(ctx, conn, `
			SELECT captured_rows + merged_rows - removed_rows, captured_digest + merged_digest - removed_digest
			FROM contract_legacy_export.week WHERE leaf = $1`, leaf.Leaf)
	})
	return
}

// Reads [lower, upper) in windows of mint time, each in its own transaction;
// read returns what to do once it committed. A window that runs past the
// statement bound is halved, down to the least window; a quick one grows back.
func (self *contractLegacyExportPlan) windows(ctx context.Context, lower Id, upper Id, read func(tx PgTx, lower Id, upper Id) func()) error {
	settings := self.settings
	window := settings.VerifyWindow
	for lower.Less(upper) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		next := ContractIdFloor(ContractIdTime(lower).Add(window))
		if !next.Less(upper) {
			next = upper
		}
		var commit func()
		start := time.Now()
		err := settings.tx(ctx, func(tx PgTx) {
			for _, setting := range contractLegacyExportBitmapSql {
				RaisePgResult(tx.Exec(ctx, setting))
			}
			commit = read(tx, lower, next)
		})
		if err != nil {
			if contractLegacyExportTimedOut(err) && settings.MinVerifyWindow < window {
				window = max(settings.MinVerifyWindow, window/4)
				continue
			}
			return fmt.Errorf("%s to %s: %w", contractLegacyExportIdText(lower), contractLegacyExportIdText(next), err)
		}
		if commit != nil {
			commit()
		}
		lower = next
		switch duration := time.Since(start); {
		case settings.StatementTimeout/4 < duration:
			window = max(settings.MinVerifyWindow, window/2)
		case duration < settings.StatementTimeout/16 && window < settings.VerifyWindow*64:
			window *= 2
		}
	}
	return nil
}

// Waits until every snapshot that predates the last copy has ended: each
// transaction id up to it is settled, and no other backend's snapshot is older.
// An autovacuum worker's snapshot reads no contract row.
const contractLegacyExportSnapshotSql = `
	WITH copies AS (
		SELECT $1::text::xid8 AS full_id, (($1::text::numeric % 4294967296)::bigint)::text::xid AS id
	)
	SELECT
		copies.full_id < pg_snapshot_xmin(pg_current_snapshot()),
		coalesce((
			SELECT string_agg(format('pid %s (%s), its transaction from %s', activity.pid, activity.backend_type, activity.xact_start), '; ')
			FROM pg_stat_activity AS activity
			WHERE activity.pid <> pg_backend_pid() AND activity.datname = current_database() AND activity.backend_type <> 'autovacuum worker'
				AND activity.backend_xmin IS NOT NULL AND age(copies.id) <= age(activity.backend_xmin)
		), '')
	FROM copies
`

func (self *contractLegacyExportPlan) waitSnapshots(ctx context.Context) error {
	settings := self.settings
	var copies string
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		copies = readContractLegacyExportRun(ctx, conn).CopiesXid
	}); err != nil {
		return err
	}
	deadline := time.Now().Add(settings.SnapshotWait)
	logged := false
	for {
		var settled bool
		var holders string
		if err := contractLegacyExportRead(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, contractLegacyExportSnapshotSql, copies).Scan(&settled, &holders))
		}); err != nil {
			return err
		}
		if settled && holders == "" {
			return nil
		}
		if !logged {
			settings.logf("waiting for snapshots from before the last copy to end: %s", holders)
			logged = true
		}
		if !time.Now().Before(deadline) {
			return contractLegacyExportRefused("swap", fmt.Sprintf("snapshots from before the last copy are still open after %s: %s", settings.SnapshotWait, holders))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Cancels the routine autovacuums of the legacy leaves and their TOAST tables:
// never an anti-wraparound pass, and never one of a leaf at or past the
// transaction id age that leaves it to its vacuum. Each is named.
const contractLegacyExportCancelSql = `
	WITH leaf AS (
		SELECT relation.oid, relation.oid AS relid FROM pg_class AS relation WHERE relation.oid IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name)
		UNION ALL
		SELECT relation.oid, relation.reltoastrelid FROM pg_class AS relation WHERE relation.oid IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name) AND relation.reltoastrelid <> 0
	)
	SELECT leaf.oid::regclass::text || ' (pid ' || vacuum.pid || ')', pg_cancel_backend(vacuum.pid)
	FROM pg_stat_progress_vacuum AS vacuum
	JOIN leaf ON leaf.relid = vacuum.relid
	JOIN pg_class AS relation ON relation.oid = leaf.oid
	JOIN pg_stat_activity AS activity ON activity.pid = vacuum.pid
	WHERE vacuum.datname = current_database() AND activity.backend_type = 'autovacuum worker'
		AND activity.query NOT LIKE '%(to prevent wraparound)%'
		AND age(relation.relfrozenxid) < $2 AND mxid_age(relation.relminmxid) < $3
`

func (self *contractLegacyExportPlan) cancelRoutineVacuums(ctx context.Context) error {
	relations := []string{}
	for _, table := range self.inputs.Tables {
		relations = append(relations, "public."+quoteIdentifier(table.Leaf))
	}
	return self.cancelRoutineVacuumsOf(ctx, relations)
}

func (self *contractLegacyExportPlan) cancelRoutineVacuumsOf(ctx context.Context, relations []string) error {
	return contractLegacyExportRead(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, contractLegacyExportCancelSql, relations, self.settings.XidAgeMax, self.settings.MxidAgeMax)
		WithPgResult(result, err, func() {
			for result.Next() {
				var name string
				var cancelled bool
				Raise(result.Scan(&name, &cancelled))
				self.settings.logf("cancelled the routine autovacuum of %s: %t", name, cancelled)
			}
		})
	})
}

// The median round trip of a statement on a maintenance session.
func contractLegacyExportRoundTrip(ctx context.Context) (trip time.Duration, err error) {
	trips := []time.Duration{}
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		for range 5 {
			var one int
			start := time.Now()
			Raise(conn.QueryRow(ctx, `SELECT 1`).Scan(&one))
			trips = append(trips, time.Since(start))
		}
	})
	if err != nil {
		return 0, err
	}
	slices.Sort(trips)
	return trips[len(trips)/2], nil
}

// A statement or a transaction that its own bound ended.
func contractLegacyExportOverran(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "57014" || pgErr.Code == "25P04")
}

// Runs an exclusive step of the whole tree, attempt by attempt: prepare before
// each, the gates again, the transaction id ages, the admission, and then the
// step's transaction. A busy or changed attempt is tried again.
func (self *contractLegacyExportPlan) exclusive(ctx context.Context, step string, gates *ContractLegacyExportGates, work string, old string, prepare func() error, run func(tx PgTx)) error {
	settings := self.settings
	scope := self.lockScope(work, old)
	trip, err := contractLegacyExportRoundTrip(ctx)
	if err != nil {
		return err
	}
	if settings.MaxRoundTrip < trip {
		return contractLegacyExportRefused(step, fmt.Sprintf("a round trip to the database takes %s, past %s: run it from the database's own network", trip.Round(10*time.Microsecond), settings.MaxRoundTrip))
	}
	var last error
	for attempt := 1; attempt <= settings.SwapAttempts; attempt += 1 {
		if 1 < attempt {
			wait := contractRetryWait(settings.SwapRetryWait)
			var changed *contractLegacyExportChangedError
			if errors.As(last, &changed) {
				// nothing was held: what changed is caught up at once
				wait = 0
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if err := prepare(); err != nil {
			var changed *contractLegacyExportChangedError
			if !errors.As(err, &changed) {
				return err
			}
			settings.logf("%s attempt %d/%d: %v", step, attempt, settings.SwapAttempts, err)
			last = err
			continue
		}
		if problems := settings.attemptProblems(gates); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		waits, err := settings.databaseProblems(ctx, self.publicRelations(), true)
		if err != nil {
			return err
		}
		leaves := []string{}
		for _, table := range self.inputs.Tables {
			leaves = append(leaves, "public."+quoteIdentifier(table.Leaf))
		}
		aged, err := settings.xidAgeProblems(ctx, leaves)
		if err != nil {
			return err
		}
		if waits = append(waits, aged...); 0 < len(waits) {
			last = contractLegacyExportRefused(step, waits...)
			settings.logf("%s attempt %d/%d waits: %s", step, attempt, settings.SwapAttempts, strings.Join(waits, "; "))
			continue
		}
		if settings.CancelRoutine {
			if err := self.cancelRoutineVacuums(ctx); err != nil {
				return err
			}
		}
		blockers, err := contractLockAdmission(ctx, scope)
		if err != nil {
			return err
		}
		if 0 < len(blockers) {
			last = &ContractPartitionBusyError{Blockers: blockers}
			settings.logf("%s attempt %d/%d, not queueing behind: %s", step, attempt, settings.SwapAttempts, strings.Join(blockers, "; "))
			continue
		}
		if settings.Hooks != nil && settings.Hooks.BeforeLock != nil {
			settings.Hooks.BeforeLock(ctx, step, attempt)
		}
		var lockWait, held time.Duration
		var lockedAt time.Time
		last = contractPartitionTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, transactionTimeoutInTxSql(settings.SwapLockTimeout+settings.SwapWorkTimeout+time.Second)))
			for _, setting := range contractLegacyExportSessionSql {
				RaisePgResult(tx.Exec(ctx, setting))
			}
			RaisePgResult(tx.Exec(ctx, `SET LOCAL jit = off`))
			RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.SwapLockTimeout)))
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.SwapLockTimeout)))
			start := time.Now()
			contractExecLockStatement(ctx, tx, self.lockSql(work, old))
			lockedAt = time.Now()
			lockWait = lockedAt.Sub(start)
			// from here on, the whole transaction
			RaisePgResult(tx.Exec(ctx, transactionTimeoutInTxSql(settings.SwapWorkTimeout)))
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.SwapWorkTimeout)))
			if settings.Hooks != nil && settings.Hooks.UnderLock != nil {
				settings.Hooks.UnderLock(ctx, tx, step)
			}
			run(tx)
			settings.beforeCommit(ctx, tx, step)
		})
		if !lockedAt.IsZero() {
			held = time.Since(lockedAt)
		}
		if last == nil {
			settings.logf("%s: waited %s for its locks and held them %s", step, lockWait.Round(time.Millisecond), held.Round(time.Millisecond))
			return nil
		}
		var changed *contractLegacyExportChangedError
		if !contractPartitionLockBusy(last) && !errors.As(last, &changed) {
			if !lockedAt.IsZero() && contractLegacyExportOverran(last) {
				return fmt.Errorf("%s: its work ran past %s under its locks, and nothing changed: %w", step, settings.SwapWorkTimeout, last)
			}
			return last
		}
		settings.logf("%s attempt %d/%d: %v", step, attempt, settings.SwapAttempts, last)
	}
	return fmt.Errorf("%s: %w after %d attempts, the last: %w", step, errContractLegacyExportBusy, settings.SwapAttempts, last)
}

// Swap: see the file comments.
func SwapContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "swap"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if settings.DryRun {
		for _, statement := range append([]string{plan.lockSql(contractLegacyExportSchema, "")}, plan.swapSql()...) {
			settings.logf("%s;", statement)
		}
		return nil
	}
	if run == nil || run.Step != contractLegacyExportChecked {
		return contractLegacyExportRefused(step, "the run is not checked")
	}
	if settings.Policy == nil {
		return contractLegacyExportRefused(step, "the reaper's payment and block rules were not read")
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
		return plan.swap(ctx, gates)
	})
}

// Applies the log until no row has been archived into the captured weeks for
// QuietTime.
func (self *contractLegacyExportPlan) quiet(ctx context.Context) error {
	settings := self.settings
	const tries = 6
	for range tries {
		applied, err := self.applyLog(ctx, nil)
		if err != nil {
			return err
		}
		if 0 < settings.QuietTime {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(settings.QuietTime):
			}
		}
		var logged int64
		if err := contractLegacyExportRead(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM contract_legacy_export.archive_log LIMIT 1) AS logged`).Scan(&logged))
		}); err != nil {
			return err
		}
		if logged == 0 {
			return nil
		}
		settings.logf("rows are still archived into the captured weeks: %d applied, more since", applied)
	}
	return contractLegacyExportRefused("swap", fmt.Sprintf(
		"rows are archived into the captured weeks every %s: stop what deletes contracts (the contract horizon reaper's mode, the prober retention) first", settings.QuietTime,
	))
}

func (self *contractLegacyExportPlan) swap(ctx context.Context, gates *ContractLegacyExportGates) error {
	const step = "swap"
	settings := self.settings
	prepare := func() error {
		// the payment rules in full before the first attempt, and after a
		// measure past the bound: under the locks, only what the payment log
		// holds since
		var missing []string
		fresh := self.paymentSnapshot == ""
		if fresh {
			var err error
			if missing, err = self.paymentPass(ctx, step); err != nil {
				return err
			}
		}
		if err := self.quiet(ctx); err != nil {
			return err
		}
		duration, changes, err := self.rehearseLocked(ctx)
		if err != nil {
			return err
		}
		if changes = append(missing, changes...); 0 < len(changes) {
			// a contract changed since it was copied: the kept leaves are built
			// again, and the attempt starts over
			settings.logf("%s: built again: %s", step, strings.Join(changes, "; "))
			if err := self.buildKeep(ctx, contractLegacyExportChecked); err != nil {
				return err
			}
			if problems, err := self.rehearseAttaches(ctx); err != nil {
				return err
			} else if 0 < len(problems) {
				return contractLegacyExportRefused(step, problems...)
			}
			return &contractLegacyExportChangedError{changes: changes}
		}
		if settings.MaxLockedCheck < duration {
			if fresh {
				return contractLegacyExportRefused(step, fmt.Sprintf("the checks under the locks take %s, past %s", duration.Round(time.Millisecond), settings.MaxLockedCheck))
			}
			// a payment log grown since the full read: read them in full again
			settings.logf("%s: the checks under the locks take %s, past %s: the payments are read in full again", step, duration.Round(time.Millisecond), settings.MaxLockedCheck)
			self.paymentSnapshot = ""
			return &contractLegacyExportChangedError{changes: []string{"the payment log grew past the locks' bound"}}
		}
		return self.waitSnapshots(ctx)
	}
	if err := self.exclusive(ctx, step, gates, contractLegacyExportSchema, "", prepare, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportChecked)
		if changes := self.lockedProblems(ctx, tx); 0 < len(changes) {
			panic(&contractLegacyExportChangedError{changes: changes})
		}
		// one round trip
		RaisePgResult(tx.Exec(ctx, strings.Join(self.swapSql(), ";\n")))
		setContractLegacyExportStep(ctx, tx, contractLegacyExportSwapped)
	}); err != nil {
		return err
	}
	settings.committed("swapped", 0)
	settings.logf("swapped: the legacy partition holds the kept contracts; the old leaves wait in %s for verify and drop", contractLegacyExportOldSchema)
	// the payments' log trigger has nothing more to log; finish removes it if
	// this cannot
	if err := self.dropPaymentLogTrigger(ctx, "public.account_payment"); err != nil {
		settings.logf("swapped: the payment log's trigger on account_payment stays until finish: %v", err)
	}
	return nil
}

// Removes the payment log's trigger from relation, where it is.
func (self *contractLegacyExportPlan) dropPaymentLogTrigger(ctx context.Context, relation string) error {
	statement := contractLegacyExportLiveStatement{relation: relation, trigger: contractLegacyExportLogTrigger, statement: fmt.Sprintf(
		"DROP TRIGGER IF EXISTS %s ON %s", contractLegacyExportLogTrigger, relation,
	)}
	due := false
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		due = statement.due(ctx, conn)
	}); err != nil || !due {
		return err
	}
	return self.settings.exclusiveStep(ctx, contractLockAccessExclusive, relation, []string{statement.statement})
}

// The statements that carry one table's changes since the swap back to its
// detached leaf: the kept contracts' rows that are gone or differ leave it, and
// the rows it lacks come. $1 the kept contracts.
func (self *contractLegacyExportPlan) carryBackSql(table *ContractLegacyExportTable) (remove string, add string) {
	current := "public." + quoteIdentifier(table.Leaf)
	detached := contractLegacyExportTableName(contractLegacyExportOldSchema, table.Leaf)
	key := []string{}
	for _, column := range table.PrimaryKey {
		key = append(key, fmt.Sprintf("current_row.%[1]s = detached_row.%[1]s", quoteIdentifier(column)))
	}
	match := strings.Join(key, " AND ")
	remove = fmt.Sprintf(`
		DELETE FROM %s AS detached_row
		USING contract_legacy_export.keep_contract AS kept
		WHERE detached_row.contract_id = kept.contract_id
			AND NOT EXISTS (SELECT 1 FROM %s AS current_row WHERE %s AND current_row::text = detached_row::text)`,
		detached, current, match)
	add = fmt.Sprintf(`
		INSERT INTO %s (%s)
		SELECT %s
		FROM %s AS current_row
		WHERE NOT EXISTS (SELECT 1 FROM %s AS detached_row WHERE %s)`,
		detached, table.insertColumns(), table.insertColumnsOf("current_row"), current, detached, match)
	return
}

func (self *ContractLegacyExportTable) insertColumnsOf(alias string) string {
	names := []string{}
	for _, column := range self.Columns {
		if column.Generated == "" {
			names = append(names, alias+"."+quoteIdentifier(column.Name))
		}
	}
	return strings.Join(names, ", ")
}

// The archived rows added to a week since the swap, carried to its detached
// leaf.
func (self *contractLegacyExportPlan) carryArchiveSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf(`
		WITH logged AS MATERIALIZED (
			SELECT DISTINCT contract_id FROM contract_legacy_export.archive_log WHERE leaf = '%[1]s'
		), carried AS (
			INSERT INTO %[2]s AS carried (contract_id, outcome, close_time, provider_usage)
			SELECT archived.contract_id, archived.outcome, archived.close_time, archived.provider_usage
			FROM logged
			JOIN public.%[3]s AS archived ON archived.contract_id = logged.contract_id
			RETURNING carried.contract_id, carried.outcome, carried.close_time, carried.provider_usage
		), counted AS (
			SELECT count(*) AS row_count, coalesce(sum(%[4]s), 0) AS digest FROM carried
		), week AS (
			UPDATE contract_legacy_export.week
			SET merged_rows = merged_rows + counted.row_count, merged_digest = merged_digest + counted.digest
			FROM counted
			WHERE week.leaf = '%[1]s'
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM logged), (SELECT row_count FROM counted), (SELECT count(*) FROM week)`,
		leaf.Leaf, contractLegacyExportTableName(contractLegacyExportOldSchema, leaf.Leaf), quoteIdentifier(leaf.Leaf), contractLegacyExportArchiveDigestSql("carried"))
}

// Undo: before the swap, everything the tool made is removed (abort); after it,
// the swap is undone and the run is captured again, with nothing lost, until
// the first drop. Run again, it removes the rest. The undo of a swap is held by
// the same windows, validator, backups and long transactions as the swap.
func UndoContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "undo"
	run, err := contractLegacyExportRunNow(ctx)
	if err != nil {
		return err
	}
	if run != nil {
		settings.FromWeek = run.FromWeek
	}
	inputs, err := ReadContractLegacyExportInputs(ctx)
	if err != nil {
		return err
	}
	// an undo is not refused for what it removes: only the relations are needed
	if err := settings.Validate(); err != nil {
		return contractLegacyExportRefused(step, err.Error())
	}
	plan := &contractLegacyExportPlan{settings: settings, inputs: inputs, from: ContractIdFloor(settings.FromWeek)}
	if plan.leaves, _ = inputs.weeks(settings.FromWeek); len(plan.leaves) == 0 || inputs.cutover == (Id{}) {
		return contractLegacyExportRefused(step, "the captured weeks or the legacy partition are missing")
	}
	swapped := run != nil && contractLegacyExportStepAtLeast(run.Step, contractLegacyExportSwapped)
	if settings.DryRun {
		statements := []string{}
		if swapped {
			statements = append(statements, plan.lockSql("", contractLegacyExportOldSchema))
			statements = append(statements, plan.thawSql()...)
			for i := range inputs.Tables {
				remove, add := plan.carryBackSql(&inputs.Tables[i])
				statements = append(statements, contractLegacyExportInline(remove, nil), contractLegacyExportInline(add, nil))
			}
			statements = append(statements, plan.undoSql()...)
		} else {
			live, work := plan.abortSql()
			for _, statement := range live {
				statements = append(statements, statement.statement)
			}
			statements = append(statements, work...)
		}
		for _, statement := range statements {
			settings.logf("%s;", statement)
		}
		return nil
	}
	if run != nil && run.Step == contractLegacyExportDropping {
		return contractLegacyExportRefused(step, "a detached leaf was dropped: the swap can no longer be undone")
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		problems := settings.gateProblems(gates, swapped, contractLegacyExportWritesNone)
		if 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		if !swapped {
			return plan.abort(ctx)
		}
		busy, err := settings.databaseProblems(ctx, plan.publicRelations(), true)
		if err != nil {
			return err
		}
		if 0 < len(busy) {
			return contractLegacyExportRefused(step, busy...)
		}
		return plan.undoSwap(ctx, gates)
	})
}

func (self *contractLegacyExportPlan) undoSwap(ctx context.Context, gates *ContractLegacyExportGates) error {
	const step = "undo"
	settings := self.settings
	var changed int64
	if err := self.exclusive(ctx, step, gates, "", contractLegacyExportOldSchema, func() error { return nil }, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportSwapped, contractLegacyExportVerified)
		setContractLegacyExportKeepPlan(ctx, tx)
		changed = 0
		RaisePgResult(tx.Exec(ctx, strings.Join(self.thawSql(), ";\n")))
		for i := range self.inputs.Tables {
			remove, add := self.carryBackSql(&self.inputs.Tables[i])
			changed += RaisePgResult(tx.Exec(ctx, remove)).RowsAffected()
			changed += RaisePgResult(tx.Exec(ctx, add)).RowsAffected()
			if settings.MaxKeepDiffRows < changed {
				panic(contractLegacyExportRefused(step, fmt.Sprintf("more than %d rows of the kept contracts changed since the swap", settings.MaxKeepDiffRows)))
			}
		}
		for _, leaf := range self.leaves {
			var logged, carried, weeks int64
			Raise(tx.QueryRow(ctx, self.carryArchiveSql(leaf)).Scan(&logged, &carried, &weeks))
			if logged != carried || weeks != 1 {
				panic(fmt.Errorf("%d rows archived in %s since the swap, %d carried back", logged, leaf.Leaf, carried))
			}
			changed += carried
		}
		// the detached leaf's own log trigger logs the carried rows again; both
		// copies are in place, so neither entry says anything more
		RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_legacy_export.archive_log`))
		RaisePgResult(tx.Exec(ctx, strings.Join(self.undoSql(), ";\n")))
		RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_legacy_export.tally`))
		RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_legacy_export.verified`))
		// the kept leaves may be behind the legacy from here on
		setContractLegacyExportStep(ctx, tx, contractLegacyExportCaptured)
	}); err != nil {
		return err
	}
	settings.committed("undone", 0)
	settings.logf("undone: the legacy partition is back, with %d rows changed since the swap; keep and check lead to the swap again, undo removes the rest", changed)
	return nil
}
