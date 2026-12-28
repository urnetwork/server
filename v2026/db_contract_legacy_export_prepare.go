// The legacy export's prepare, its undo (abort), and the statements of both
// (db_contract_legacy_export.go).
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The relations, parameters and statements of one export, from its inputs.
type contractLegacyExportPlan struct {
	settings *ContractLegacyExportSettings
	inputs   *ContractLegacyExportInputs
	// the captured weeks' leaves, in week order
	leaves []*ContractLegacyExportLeaf
	from   Id
	// contracts closed at or after keepCloseTime, or with an id at or past
	// keepMintId (the zero id for none), stay
	keepCloseTime time.Time
	keepMintId    Id
	// the snapshot before the payment rules' last full read (paymentPass), as
	// text; empty before one
	paymentSnapshot string
}

// The plan of settings over the inputs, refused by the settings' and the
// shape's problems.
func newContractLegacyExportPlan(step string, settings *ContractLegacyExportSettings, inputs *ContractLegacyExportInputs) (*contractLegacyExportPlan, error) {
	if err := settings.Validate(); err != nil {
		return nil, contractLegacyExportRefused(step, err.Error())
	}
	plan := &contractLegacyExportPlan{settings: settings, inputs: inputs, from: ContractIdFloor(settings.FromWeek)}
	problems := inputs.shapeProblems(settings.FromWeek)
	plan.leaves, _ = inputs.weeks(settings.FromWeek)
	var problem string
	if plan.keepCloseTime, plan.keepMintId, problem = inputs.keepFloors(settings); problem != "" {
		problems = append(problems, "the SN floor: "+problem)
	}
	if 0 < len(problems) {
		return nil, contractLegacyExportRefused(step, problems...)
	}
	return plan, nil
}

// The first and the last id of the captured weeks.
func (self *contractLegacyExportPlan) lower() Id {
	return self.leaves[0].lower
}

func (self *contractLegacyExportPlan) upper() Id {
	return self.leaves[len(self.leaves)-1].upper
}

// The legacy ids a week's batches capture.
func (self *contractLegacyExportPlan) captureRange(leaf *ContractLegacyExportLeaf) (lower Id, upper Id) {
	lower, upper = leaf.lower, leaf.upper
	if self.inputs.cutover.Less(upper) {
		upper = self.inputs.cutover
	}
	return
}

func (self *contractLegacyExportPlan) stage(leaf *ContractLegacyExportLeaf) string {
	return contractLegacyExportTableName(contractLegacyExportSchema, leaf.Leaf)
}

// The public relations the export manages, and the parents its swap locks.
func (self *contractLegacyExportPlan) publicRelations() []string {
	return self.inputs.publicRelations(self.settings.FromWeek)
}

const contractLegacyExportStateSql = `
	CREATE TABLE contract_legacy_export.run (
		singleton boolean NOT NULL DEFAULT true CHECK (singleton),
		run_id uuid NOT NULL DEFAULT gen_random_uuid(),
		step text NOT NULL,
		cutover_id uuid NOT NULL,
		from_id uuid NOT NULL,
		from_week timestamp NOT NULL,
		keep_close_time timestamp NOT NULL,
		keep_mint_id uuid NOT NULL,
		copies_xid text NOT NULL DEFAULT '0',
		create_time timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'UTC'),
		update_time timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'UTC'),
		PRIMARY KEY (singleton)
	);
	CREATE TABLE contract_legacy_export.week (
		week_start timestamp NOT NULL,
		leaf text NOT NULL,
		lower_id uuid NOT NULL,
		upper_id uuid NOT NULL,
		capture_lower_id uuid NOT NULL,
		capture_upper_id uuid NOT NULL,
		-- rows written to the staged leaf, and their digests: captured from the
		-- legacy, merged from the week's leaf, removed as kept
		captured_rows bigint NOT NULL DEFAULT 0,
		captured_digest numeric NOT NULL DEFAULT 0,
		merged_rows bigint NOT NULL DEFAULT 0,
		merged_digest numeric NOT NULL DEFAULT 0,
		removed_rows bigint NOT NULL DEFAULT 0,
		removed_digest numeric NOT NULL DEFAULT 0,
		PRIMARY KEY (week_start)
	);
	CREATE TABLE contract_legacy_export.batch (
		source text NOT NULL CHECK (source IN ('legacy', 'archive')),
		lower_id uuid NOT NULL,
		upper_id uuid NOT NULL CHECK (lower_id < upper_id),
		week_start timestamp NOT NULL,
		source_rows bigint NOT NULL,
		staged_rows bigint NOT NULL,
		digest numeric NOT NULL,
		commit_time timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'UTC'),
		PRIMARY KEY (source, lower_id)
	);
	CREATE TABLE contract_legacy_export.keep_contract (
		contract_id uuid NOT NULL,
		reason text NOT NULL,
		PRIMARY KEY (contract_id)
	);
	CREATE TABLE contract_legacy_export.keep_table (
		table_name text NOT NULL,
		row_count bigint NOT NULL,
		digest numeric NOT NULL,
		PRIMARY KEY (table_name)
	);
	CREATE TABLE contract_legacy_export.archive_log (
		contract_id uuid NOT NULL,
		leaf text NOT NULL
	);
	CREATE TABLE contract_legacy_export.tally (
		relation text NOT NULL,
		lower_id uuid NOT NULL,
		upper_id uuid NOT NULL CHECK (lower_id < upper_id),
		row_count bigint NOT NULL,
		captured_rows bigint NOT NULL DEFAULT 0,
		kept_rows bigint NOT NULL DEFAULT 0,
		unarchived_rows bigint NOT NULL DEFAULT 0,
		PRIMARY KEY (relation, lower_id)
	);
	CREATE TABLE contract_legacy_export.verified (
		relation text NOT NULL,
		relation_oid oid NOT NULL,
		row_count bigint NOT NULL,
		dropped_time timestamp NULL,
		owner_go text NULL,
		PRIMARY KEY (relation)
	);
	CREATE FUNCTION contract_legacy_export.archive_logged() RETURNS trigger
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $archive_logged$
	BEGIN
		INSERT INTO contract_legacy_export.archive_log (contract_id, leaf) VALUES (NEW.contract_id, TG_TABLE_NAME);
		RETURN NULL;
	END
	$archive_logged$;
	CREATE FUNCTION contract_legacy_export.frozen() RETURNS trigger
	LANGUAGE plpgsql AS $frozen$
	BEGIN
		RAISE EXCEPTION '%.% is detached: it is read until it is dropped or attached again', TG_TABLE_SCHEMA, TG_TABLE_NAME;
	END
	$frozen$;
`

// The state's statements, one transaction: the schemas, the state tables, the
// log's function and the run's row.
func (self *contractLegacyExportPlan) stateSql() []string {
	statements := []string{
		"CREATE SCHEMA " + contractLegacyExportSchema,
		"CREATE SCHEMA " + contractLegacyExportOldSchema,
		contractLegacyExportStateSql,
		fmt.Sprintf(
			"INSERT INTO contract_legacy_export.run (step, cutover_id, from_id, from_week, keep_close_time, keep_mint_id) VALUES ('%s', %s, %s, '%s', '%s', %s)",
			contractLegacyExportPreparing,
			contractIdLiteral(self.inputs.cutover),
			contractIdLiteral(self.from),
			self.settings.FromWeek.UTC().Format(partitionTimestampLayout),
			self.keepCloseTime.UTC().Format(partitionTimestampLayout),
			contractIdLiteral(self.keepMintId),
		),
	}
	for _, leaf := range self.leaves {
		lower, upper := self.captureRange(leaf)
		statements = append(statements, fmt.Sprintf(
			"INSERT INTO contract_legacy_export.week (week_start, leaf, lower_id, upper_id, capture_lower_id, capture_upper_id) VALUES ('%s', '%s', %s, %s, %s, %s)",
			leaf.week.Format(partitionTimestampLayout), leaf.Leaf,
			contractIdLiteral(leaf.lower), contractIdLiteral(leaf.upper), contractIdLiteral(lower), contractIdLiteral(upper),
		))
	}
	return statements
}

func contractLegacyExportBoundSql(lower Id, upper Id) string {
	return fmt.Sprintf("contract_id >= %s AND contract_id < %s", contractIdLiteral(lower), contractIdLiteral(upper))
}

// A staged leaf: the week's leaf without its rows, outside the archive's tree.
// Autovacuum stays off it until the swap: a vacuum of the load would hold the
// lock the swap needs.
func (self *contractLegacyExportPlan) stageSql(leaf *ContractLegacyExportLeaf) []string {
	return []string{
		fmt.Sprintf(
			"CREATE TABLE %s (LIKE public.%s INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS INCLUDING INDEXES INCLUDING STORAGE INCLUDING COMPRESSION)",
			self.stage(leaf), quoteIdentifier(leaf.Leaf),
		),
		fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s", self.stage(leaf), contractLegacyExportBound),
		fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK (%s)", self.stage(leaf), contractLegacyExportBound, contractLegacyExportBoundSql(leaf.lower, leaf.upper)),
		fmt.Sprintf("ALTER TABLE %s SET (autovacuum_enabled = false)", self.stage(leaf)),
	}
}

// The week's leaf: the log of the rows added to it from here on, and the bound
// check an undo's attach reads instead of its rows.
func (self *contractLegacyExportPlan) leafLogSql(leaf *ContractLegacyExportLeaf) []string {
	quoted := "public." + quoteIdentifier(leaf.Leaf)
	return []string{
		fmt.Sprintf("CREATE TRIGGER %s AFTER INSERT ON %s FOR EACH ROW EXECUTE FUNCTION contract_legacy_export.archive_logged()", contractLegacyExportLogTrigger, quoted),
		fmt.Sprintf("ALTER TABLE %s ENABLE ALWAYS TRIGGER %s", quoted, contractLegacyExportLogTrigger),
	}
}

func (self *contractLegacyExportPlan) leafBoundSql(leaf *ContractLegacyExportLeaf) (add string, validate string) {
	quoted := "public." + quoteIdentifier(leaf.Leaf)
	return fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK (%s) NOT VALID", quoted, contractLegacyExportBound, contractLegacyExportBoundSql(leaf.lower, leaf.upper)),
		fmt.Sprintf("ALTER TABLE %s VALIDATE CONSTRAINT %s", quoted, contractLegacyExportBound)
}

// The DEFAULT partition's check that it holds no id of the captured weeks: an
// attach beside a DEFAULT partition scans it unless a check proves that.
func (self *contractLegacyExportPlan) defaultBoundSql() (add string, validate string) {
	quoted := "public." + quoteIdentifier(self.inputs.Archive.DefaultLeaf)
	return fmt.Sprintf(
			"ALTER TABLE %s ADD CONSTRAINT %s CHECK (contract_id < %s OR contract_id >= %s) NOT VALID",
			quoted, contractLegacyExportBound, contractIdLiteral(self.lower()), contractIdLiteral(self.upper()),
		),
		fmt.Sprintf("ALTER TABLE %s VALIDATE CONSTRAINT %s", quoted, contractLegacyExportBound)
}

// The renames that give a clone's indexes the names of the indexes they were
// cloned from, matched by definition.
func contractLegacyExportIndexRenameSql(schema string, source []ContractLegacyExportIndex, clone []ContractLegacyExportIndex) (statements []string, err error) {
	matched := map[string]bool{}
	for _, index := range clone {
		match := ""
		for _, candidate := range source {
			if candidate.Primary != index.Primary || contractIndexShape(candidate.Definition) != contractIndexShape(index.Definition) {
				continue
			}
			if match != "" {
				return nil, fmt.Errorf("indexes %s and %s have the same definition", match, candidate.Name)
			}
			match = candidate.Name
		}
		if match == "" {
			return nil, fmt.Errorf("cloned index %s has no counterpart", index.Name)
		}
		if matched[match] {
			return nil, fmt.Errorf("index %s was cloned twice", match)
		}
		matched[match] = true
		if index.Name != match {
			// through a name no other clone has
			statements = append(statements, fmt.Sprintf("ALTER INDEX %s RENAME TO %s", contractLegacyExportTableName(schema, index.Name), quoteIdentifier(match)))
		}
	}
	for _, index := range source {
		if !matched[index.Name] {
			return nil, fmt.Errorf("index %s was not cloned", index.Name)
		}
	}
	return
}

// A relation's indexes, as the inputs read them.
func readContractLegacyExportIndexes(ctx context.Context, conn PgQuerier, schema string, table string) (indexes []ContractLegacyExportIndex) {
	result, err := conn.Query(ctx, `
		SELECT index_class.relname, pg_get_indexdef(index.indexrelid), index.indisprimary, index.indisvalid AND index.indisready
		FROM pg_index AS index
		JOIN pg_class AS index_class ON index_class.oid = index.indexrelid
		WHERE index.indrelid = to_regclass($1)
		ORDER BY index_class.relname`,
		contractLegacyExportTableName(schema, table),
	)
	WithPgResult(result, err, func() {
		for result.Next() {
			var index ContractLegacyExportIndex
			Raise(result.Scan(&index.Name, &index.Definition, &index.Primary, &index.Valid))
			indexes = append(indexes, index)
		}
	})
	return
}

// Creates a clone with create's statements and names its indexes as source's.
func contractLegacyExportClone(ctx context.Context, tx PgTx, schema string, table string, create []string, source []ContractLegacyExportIndex) {
	for _, statement := range create {
		RaisePgResult(tx.Exec(ctx, statement))
	}
	renames, err := contractLegacyExportIndexRenameSql(schema, source, readContractLegacyExportIndexes(ctx, tx, schema, table))
	Raise(err)
	for _, statement := range renames {
		RaisePgResult(tx.Exec(ctx, statement))
	}
}

func contractLegacyExportRelationExists(ctx context.Context, conn PgQuerier, name string) (exists bool) {
	Raise(conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists))
	return
}

// Whether relation (schema qualified) has the export's bound check, and
// whether it is valid.
func contractLegacyExportBoundState(ctx context.Context, conn PgQuerier, relation string) (exists bool, valid bool) {
	Raise(conn.QueryRow(ctx, `
		SELECT count(*) = 1, coalesce(bool_and(convalidated), false)
		FROM pg_constraint
		WHERE conrelid = to_regclass($1) AND conname = $2 AND contype = 'c'`,
		relation, contractLegacyExportBound,
	).Scan(&exists, &valid))
	return
}

func contractLegacyExportTriggerExists(ctx context.Context, conn PgQuerier, relation string, trigger string) (exists bool) {
	Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = to_regclass($1) AND tgname = $2 AND tgenabled = 'A')`, relation, trigger).Scan(&exists))
	return
}

// Runs statements that lock one live relation in exclusive mode, each attempt
// after its admission (never queueing behind a vacuum or a long transaction).
func (self *ContractLegacyExportSettings) exclusiveStep(ctx context.Context, request contractLockRequest, relation string, statements []string) error {
	scope := &contractLockScope{only: []string{relation}, request: request, settings: self.LockSettings}
	return contractPartitionRetryWhen(ctx, scope, func() error {
		return self.tx(ctx, func(tx PgTx) {
			for _, statement := range statements {
				RaisePgResult(tx.Exec(ctx, statement))
			}
			self.beforeCommit(ctx, tx, "exclusive")
		})
	}, self.LockAttempts, self.LockRetryWait, self.logf)
}

// The rows the capture takes from the legacy, and from the weeks' leaves, by the
// statistics; and the bytes they take in the staged leaves. A leaf's rows take
// no less than the leaf does.
func (self *contractLegacyExportPlan) stageSize() (captureRows int64, mergeRows int64, bytes int64) {
	for _, leaf := range self.leaves {
		lower, upper := self.captureRange(leaf)
		rows := max(0, self.inputs.mintRows(ContractIdTime(lower), ContractIdTime(upper)))
		captureRows += rows
		mergeRows += max(0, leaf.LiveRows)
		bytes += rows*self.settings.BytesPerRow + max(leaf.HeapBytes+leaf.IndexBytes, max(0, leaf.LiveRows)*self.settings.BytesPerRow)
	}
	return
}

func (self *contractLegacyExportPlan) stageBytes() int64 {
	_, _, bytes := self.stageSize()
	return bytes
}

// Prepare: see the file comment of db_contract_legacy_export.go. Resumable:
// what is there already is left as it is, for the same parameters.
func PrepareContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "prepare"
	inputs, err := ReadContractLegacyExportInputs(ctx)
	if err != nil {
		return err
	}
	plan, err := newContractLegacyExportPlan(step, settings, inputs)
	if err != nil {
		return err
	}
	if settings.Policy == nil {
		return contractLegacyExportRefused(step, "the reaper's payment and block rules were not read")
	}
	var problems []string
	if problem := inputs.statisticsProblem(); problem != "" {
		problems = append(problems, problem)
	}
	for _, leaf := range plan.leaves {
		if settings.MaxOfficialBytes < leaf.HeapBytes && !slices.ContainsFunc(leaf.Checks, func(check ContractLegacyExportCheck) bool {
			return check.Name == contractLegacyExportBound && check.Valid
		}) {
			problems = append(problems, fmt.Sprintf(
				"%s already holds %d GiB: the scan of its bound check would pass the %s statement bound; prepare before the reaper fills the week, or hold the reaper out of it",
				leaf.Leaf, leaf.HeapBytes/gibibyte, settings.StatementTimeout,
			))
		}
	}
	if settings.DryRun {
		for _, problem := range problems {
			settings.logf("prepare would refuse: %s", problem)
		}
		for _, statement := range plan.prepareSql() {
			settings.logf("%s;", statement)
		}
		return nil
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		problems = append(problems, settings.gateProblems(gates, false, plan.stageBytes())...)
		databaseProblems, err := settings.databaseProblems(ctx, plan.publicRelations(), false)
		if err != nil {
			return err
		}
		if problems = append(problems, databaseProblems...); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		return plan.prepare(ctx)
	})
}

func (self *contractLegacyExportPlan) prepare(ctx context.Context) error {
	const step = "prepare"
	settings := self.settings
	run, err := contractLegacyExportRunNow(ctx)
	if err != nil {
		return err
	}
	if run == nil {
		if err := settings.tx(ctx, func(tx PgTx) {
			for _, statement := range self.stateSql() {
				RaisePgResult(tx.Exec(ctx, statement))
			}
			settings.beforeCommit(ctx, tx, "state")
		}); err != nil {
			return fmt.Errorf("prepare the state: %w", err)
		}
		settings.committed("state", 0)
		settings.logf("prepared the state in %s", contractLegacyExportSchema)
	} else {
		if run.Step != contractLegacyExportPreparing {
			return contractLegacyExportRefused(step, fmt.Sprintf("the run is at %q already", run.Step))
		}
		if run.From != self.from || run.Cutover != self.inputs.cutover {
			return contractLegacyExportRefused(step, "a run with other parameters is in progress; undo it first")
		}
		// the parameters of the run, not of this call
		self.keepCloseTime = run.KeepCloseTime
		self.keepMintId = run.KeepMintId
	}
	for i, leaf := range self.leaves {
		if err := self.prepareLeaf(ctx, leaf); err != nil {
			return fmt.Errorf("prepare %s: %w", leaf.Leaf, err)
		}
		settings.committed("leaf", i)
	}
	if self.inputs.Archive.DefaultLeaf != "" {
		if err := self.prepareBound(ctx, "public."+quoteIdentifier(self.inputs.Archive.DefaultLeaf), self.defaultBoundSql); err != nil {
			return fmt.Errorf("prepare the DEFAULT partition's check: %w", err)
		}
		settings.committed("default", 0)
	}
	// the first keep selection: every contract it leaves out is terminal from
	// here on, so the capture reads it whole
	contracts, err := self.selectKeep(ctx, false)
	if err != nil {
		return fmt.Errorf("the keep selection: %w", err)
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportPreparing)
		addContractLegacyExportKeep(ctx, tx, contracts)
		setContractLegacyExportStep(ctx, tx, contractLegacyExportPrepared)
		settings.beforeCommit(ctx, tx, "prepared")
	}); err != nil {
		return err
	}
	settings.committed("prepared", 0)
	settings.logf("prepared: %d contracts to keep so far", len(contracts))
	return nil
}

func (self *contractLegacyExportPlan) prepareLeaf(ctx context.Context, leaf *ContractLegacyExportLeaf) error {
	settings := self.settings
	quoted := "public." + quoteIdentifier(leaf.Leaf)
	var staged, logged bool
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		staged = contractLegacyExportRelationExists(ctx, conn, self.stage(leaf))
		logged = contractLegacyExportTriggerExists(ctx, conn, quoted, contractLegacyExportLogTrigger)
	}); err != nil {
		return err
	}
	if !staged {
		if err := settings.tx(ctx, func(tx PgTx) {
			contractLegacyExportClone(ctx, tx, contractLegacyExportSchema, leaf.Leaf, self.stageSql(leaf), leaf.Indexes)
			settings.beforeCommit(ctx, tx, "stage")
		}); err != nil {
			return err
		}
		settings.committed("stage", 0)
	}
	if !logged {
		// CREATE TRIGGER waits for the leaf's writers (SHARE ROW EXCLUSIVE), so
		// every row added after it is logged
		if err := settings.exclusiveStep(ctx, contractLockAccessExclusive, quoted, self.leafLogSql(leaf)); err != nil {
			return err
		}
		settings.committed("log", 0)
	}
	return self.prepareBound(ctx, quoted, func() (string, string) {
		return self.leafBoundSql(leaf)
	})
}

// Adds a bound check without a scan, then validates it: a scan under SHARE
// UPDATE EXCLUSIVE, within the statement bound.
func (self *contractLegacyExportPlan) prepareBound(ctx context.Context, relation string, statements func() (add string, validate string)) error {
	settings := self.settings
	add, validate := statements()
	var exists, valid bool
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		exists, valid = contractLegacyExportBoundState(ctx, conn, relation)
	}); err != nil {
		return err
	}
	if !exists {
		if err := settings.exclusiveStep(ctx, contractLockAccessExclusive, relation, []string{add}); err != nil {
			return err
		}
		settings.committed("bound", 0)
	}
	if !valid {
		if err := settings.exclusiveStep(ctx, contractLockShareUpdateExclusive, relation, []string{validate}); err != nil {
			return err
		}
		settings.committed("valid", 0)
	}
	return nil
}

// Prepare's statements, for a dry run.
func (self *contractLegacyExportPlan) prepareSql() (statements []string) {
	statements = append(statements, self.stateSql()...)
	for _, leaf := range self.leaves {
		statements = append(statements, self.stageSql(leaf)...)
		statements = append(statements, self.leafLogSql(leaf)...)
		add, validate := self.leafBoundSql(leaf)
		statements = append(statements, add, validate)
	}
	if self.inputs.Archive.DefaultLeaf != "" {
		add, validate := self.defaultBoundSql()
		statements = append(statements, add, validate)
	}
	for _, rule := range self.keepRules() {
		statements = append(statements, contractLegacyExportInline(rule.sql, rule.args))
	}
	return
}

// The statements that remove everything prepare and capture made, in an order
// that leaves the live relations first. Each is its own transaction.
func (self *contractLegacyExportPlan) abortSql() (live []contractLegacyExportLiveStatement, work []string) {
	for _, leaf := range self.leaves {
		quoted := "public." + quoteIdentifier(leaf.Leaf)
		live = append(live, contractLegacyExportLiveStatement{relation: quoted, trigger: contractLegacyExportLogTrigger, statement: fmt.Sprintf(
			"DROP TRIGGER IF EXISTS %s ON %s", contractLegacyExportLogTrigger, quoted,
		)}, contractLegacyExportLiveStatement{relation: quoted, check: contractLegacyExportBound, statement: fmt.Sprintf(
			"ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s", quoted, contractLegacyExportBound,
		)})
	}
	if self.inputs.Archive.DefaultLeaf != "" {
		quoted := "public." + quoteIdentifier(self.inputs.Archive.DefaultLeaf)
		live = append(live, contractLegacyExportLiveStatement{relation: quoted, check: contractLegacyExportBound, statement: fmt.Sprintf(
			"ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s", quoted, contractLegacyExportBound,
		)})
	}
	for _, trigger := range self.paymentLogTriggers() {
		live = append(live, contractLegacyExportLiveStatement{relation: trigger.relation, trigger: contractLegacyExportLogTrigger, statement: fmt.Sprintf(
			"DROP TRIGGER IF EXISTS %s ON %s", contractLegacyExportLogTrigger, trigger.relation,
		)})
	}
	for _, leaf := range self.leaves {
		work = append(work, fmt.Sprintf("DROP TABLE IF EXISTS %s", self.stage(leaf)))
	}
	for _, table := range self.inputs.Tables {
		work = append(work, fmt.Sprintf("DROP TABLE IF EXISTS %s", contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf)))
	}
	work = append(work, contractLegacyExportDropStateSql...)
	return
}

// A statement on a live relation, and the name of the trigger or the check it
// removes.
type contractLegacyExportLiveStatement struct {
	relation  string
	statement string
	trigger   string
	check     string
}

// Whether there is still something for the statement to remove.
func (self contractLegacyExportLiveStatement) due(ctx context.Context, conn PgQuerier) (due bool) {
	if self.trigger != "" {
		Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = to_regclass($1) AND tgname = $2)`, self.relation, self.trigger).Scan(&due))
		return
	}
	Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2)`, self.relation, self.check).Scan(&due))
	return
}

// The state's removal. The schemas are dropped without CASCADE: a relation the
// tool did not make, or a detached leaf, keeps them.
var contractLegacyExportDropStateSql = []string{
	"DROP TABLE IF EXISTS contract_legacy_export.tally, contract_legacy_export.verified, contract_legacy_export.keep_table, contract_legacy_export.keep_contract, contract_legacy_export.archive_log, contract_legacy_export.payment_log, contract_legacy_export.batch, contract_legacy_export.week",
	"DROP FUNCTION IF EXISTS contract_legacy_export.archive_logged()",
	"DROP FUNCTION IF EXISTS contract_legacy_export.payment_logged()",
	"DROP FUNCTION IF EXISTS contract_legacy_export.frozen()",
	"DROP TABLE IF EXISTS contract_legacy_export.run",
	"DROP SCHEMA IF EXISTS " + contractLegacyExportSchema,
	"DROP SCHEMA IF EXISTS " + contractLegacyExportOldSchema,
}

// Undoes everything up to the swap: the live relations as they were, the staged
// rows dropped. The archive and the contract tables keep every row they had.
func (self *contractLegacyExportPlan) abort(ctx context.Context) error {
	settings := self.settings
	live, work := self.abortSql()
	for _, statement := range live {
		due := false
		if err := contractLegacyExportRead(ctx, func(conn PgConn) {
			due = statement.due(ctx, conn)
		}); err != nil {
			return err
		}
		if !due {
			continue
		}
		if err := settings.exclusiveStep(ctx, contractLockAccessExclusive, statement.relation, []string{statement.statement}); err != nil {
			return fmt.Errorf("%s: %w", statement.statement, err)
		}
		settings.committed("live", 0)
	}
	for _, statement := range work {
		if err := settings.tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, statement))
		}); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
		settings.committed("work", 0)
	}
	settings.logf("undone: nothing of the export is left")
	return nil
}

// A statement with its arguments as literals, for a dry run's text.
func contractLegacyExportInline(sql string, args []any) string {
	text := strings.Join(strings.Fields(sql), " ")
	for i := len(args); 0 < i; i -= 1 {
		text = strings.ReplaceAll(text, fmt.Sprintf("$%d", i), contractLegacyExportLiteral(args[i-1]))
	}
	return text
}

func contractLegacyExportLiteral(arg any) string {
	switch value := arg.(type) {
	case Id:
		return contractIdLiteral(value)
	case time.Time:
		return "'" + value.UTC().Format(partitionTimestampLayout) + "'"
	case []time.Time:
		texts := []string{}
		for _, t := range value {
			texts = append(texts, `"`+t.UTC().Format(partitionTimestampLayout)+`"`)
		}
		return "'{" + strings.Join(texts, ",") + "}'::timestamp[]"
	case string:
		return "'" + strings.ReplaceAll(value, "'", "''") + "'"
	case []string:
		return "'{" + strings.Join(value, ",") + "}'"
	default:
		return fmt.Sprint(value)
	}
}

var errContractLegacyExportBusy = errors.New("the relations stayed busy")
