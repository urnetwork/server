// What the legacy export keeps (db_contract_legacy_export.go): the keep
// selection, by the contract horizon reaper's rules, and the small legacy
// leaves that replace the big ones.
//
// The reaper reads every contract it judges. The selection instead reads the
// exceptions, each through the index that holds only them or their range: a
// contract no rule names is one the reaper would delete, or the owner's
// parameters drop (model's TestContractLegacyExportKeepsWhatTheReaperKeeps
// holds the two to the same set). So it is cheap enough to repeat under the
// swap's locks.
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A kept contract and the first rule that keeps it.
type contractLegacyExportKeptContract struct {
	contractId Id
	reason     string
}

// One rule: a SELECT of (contract_id, reason), with $n its arguments.
type contractLegacyExportKeepRule struct {
	name string
	sql  string
	args []any
	// what it keeps is let go by the clock alone, hours or days later
	lapses bool
	// read gap by gap by selectMissingPayments, not by sql alone: sql is one
	// batch's statement
	missingPayments bool
	// read in full before the swap's locks (paymentPass), and under them only
	// for what the payment log holds since that read (paymentLoggedSql): in
	// full they read every payment, past the locks' bound
	beforeLocks bool
}

func contractLegacyExportLeafSql(table string) string {
	return "ONLY public." + quoteIdentifier(ContractLegacyPartitionName(table))
}

// The rules, but the one by mint time below the captured weeks (selectBelow),
// which reads its range in windows.
func (self *contractLegacyExportPlan) keepRules() []contractLegacyExportKeepRule {
	policy := self.settings.Policy
	if policy == nil {
		policy = &ContractLegacyExportPolicy{}
	}
	starts, ends := policy.BlockPointsWindowStarts, policy.BlockPointsWindowEnds
	if starts == nil {
		starts = []time.Time{}
	}
	if ends == nil {
		ends = []time.Time{}
	}
	names := contractLegacyExportKeepNames()
	rules := []contractLegacyExportKeepRule{
		{
			// open, or under dispute: the partial index of unresolved contracts
			name: "unresolved",
			sql: names.Replace(`
				SELECT contract_id, CASE WHEN dispute THEN 'unresolved' ELSE 'open' END AS reason
				FROM {contract}
				WHERE outcome IS NULL`),
		},
		{
			// an unsettled escrow, also one whose contract is gone: the partial
			// index of unsettled escrows
			name: "unsettled",
			sql: names.Replace(`
				SELECT DISTINCT contract_id, 'unsettled' AS reason
				FROM {escrow}
				WHERE settled = false`),
		},
		{
			// a sweep of a payment the reaper waits for: the payments that hold
			// a contract, read from the payment table (621k rows on Main), and
			// then the legacy sweeps of only those, one index probe each. The
			// conditions are contractHorizonHoldSql's. It never reads the sweeps
			// of a payment that holds nothing: a walk of the sweep index's
			// distinct payments read the index entries of every sweep the reaper
			// had deleted and no vacuum had removed (Main, 2026-12-04: the
			// sweeps of two completed payments, tens of millions), and ran past
			// its statement bound.
			name: "payment",
			sql: names.Replace(`
				WITH held AS MATERIALIZED (
					SELECT account_payment.payment_id, {reason} AS reason
					FROM account_payment
				)
				SELECT DISTINCT sweep.contract_id, held.reason
				FROM held
				JOIN {sweep} AS sweep ON sweep.payment_id = held.payment_id
				WHERE held.reason IS NOT NULL`),
			args:        []any{policy.PaymentDischargeTime.UTC()},
			beforeLocks: true,
		},
		{
			// a sweep whose payment has no row, which the reaper keeps as
			// payment_incomplete: a sweep whose payment id falls in a gap between
			// two payments' ids. One index probe a gap, which stops at the next
			// payment's first entry without reading it (selectMissingPayments)
			name:            "payment_missing",
			sql:             names.Replace(contractLegacyExportMissingPaymentSql),
			args:            []any{"{<payment ids>}", "{<the next payment ids>}"},
			missingPayments: true,
			beforeLocks:     true,
		},
		{
			// an unpaid sweep in an operator block whose points can still be
			// awarded: the sweep time index, one probe a window
			// (contractLegacyExportMissingPaymentSql has why the probe is a
			// subquery). A block's award or its expiry lets every one of it go
			name:   "block_points",
			lapses: true,
			sql: names.Replace(`
				SELECT DISTINCT found.contract_id, 'block_points' AS reason
				FROM unnest($1::timestamp[], $2::timestamp[]) AS pending (window_start, window_end)
				CROSS JOIN LATERAL (
					SELECT sweep.contract_id
					FROM {sweep} AS sweep
					WHERE pending.window_start <= sweep.sweep_time AND sweep.sweep_time < pending.window_end AND sweep.payment_id IS NULL
					OFFSET 0
				) AS found`),
			args: []any{starts, ends},
		},
		{
			// closed at or after the keep time: the index of resolved contracts
			// by close time
			name: "recent_close",
			sql: names.Replace(`
				SELECT contract_id, 'recent_close' AS reason
				FROM {contract}
				WHERE outcome IS NOT NULL AND $1 <= close_time`),
			args: []any{self.keepCloseTime.UTC()},
		},
		{
			// resolved without a close time: the same index's NULL end
			name: "no_close_time",
			sql: names.Replace(`
				SELECT contract_id, 'no_close_time' AS reason
				FROM {contract}
				WHERE outcome IS NOT NULL AND close_time IS NULL`),
		},
	}
	if self.keepMintId != (Id{}) {
		rules = append(rules, contractLegacyExportKeepRule{
			// minted inside the horizon (owner decision F4, not taken)
			name: "not_reached",
			sql: names.Replace(`
				SELECT contract_id, 'not_reached' AS reason
				FROM {contract}
				WHERE $1 <= contract_id`),
			args: []any{self.keepMintId},
		})
	}
	return rules
}

// The keep rules' names for the leaves and the payment conditions.
func contractLegacyExportKeepNames() *strings.Replacer {
	return strings.NewReplacer(
		"{contract}", contractLegacyExportLeafSql("transfer_contract"),
		"{escrow}", contractLegacyExportLeafSql("transfer_escrow"),
		"{sweep}", contractLegacyExportLeafSql("transfer_escrow_sweep"),
		"{reason}", strings.NewReplacer(
			"{hold}", ContractPaymentRetentionHoldSql,
			"{settled}", AccountPaymentRetentionSettledSql,
		).Replace(contractLegacyExportPaymentReasonSql),
	)
}

// Why a payment holds its sweeps' contracts, the conditions of
// contractHorizonHoldSql, or NULL: of the account_payment row, with $1 the
// payment discharge time.
const contractLegacyExportPaymentReasonSql = `CASE
	WHEN ({hold}) IS TRUE THEN 'payment_hold'
	WHEN ({settled}) IS NOT TRUE THEN 'payment_incomplete'
	WHEN account_payment.completed IS TRUE AND (account_payment.complete_time IS NULL OR $1 <= account_payment.complete_time) THEN 'payment_recent'
	WHEN account_payment.completed IS TRUE AND account_payment.attribution_review_required IS TRUE THEN 'payment_review'
END`

// Read plans of the keep rules: each through its index. One round trip.
const contractLegacyExportKeepPlanSql = `SET LOCAL enable_seqscan = off; SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off; SET LOCAL max_parallel_workers_per_gather = 0`

func setContractLegacyExportKeepPlan(ctx context.Context, tx PgTx) {
	RaisePgResult(tx.Exec(ctx, contractLegacyExportKeepPlanSql))
}

// The contracts each rule keeps now, with the first rule that does. More than
// the bound is refused: the keep set is copied, and compared under the swap's
// locks. Without lapsing the rules whose contracts are let go by the clock, and
// the contracts below the first week, which the reaper may yet delete, are only
// counted: before the capture they name what may be gone by the keep step. No
// capture reads a contract below the first week, so none of it must be
// terminal before.
func (self *contractLegacyExportPlan) selectKeep(ctx context.Context, lapsing bool) (contracts []contractLegacyExportKeptContract, err error) {
	const step = "keep"
	settings := self.settings
	seen := map[Id]bool{}
	add := func(rule string, kept []contractLegacyExportKeptContract) error {
		for _, contract := range kept {
			if !seen[contract.contractId] {
				seen[contract.contractId] = true
				contracts = append(contracts, contract)
			}
		}
		if settings.MaxKeepContracts < int64(len(contracts)) {
			return contractLegacyExportRefused(step, fmt.Sprintf(
				"more than %d contracts to keep, at the rule %s: keep them out of the export (a later first week, or the reaper first), or raise the bound",
				settings.MaxKeepContracts, rule,
			))
		}
		return nil
	}
	bounded := func(sql string) string {
		return contractLegacyExportBoundedSql(sql, settings.MaxKeepContracts)
	}
	for _, rule := range self.keepRules() {
		if rule.missingPayments {
			if err = self.selectMissingPayments(ctx, bounded, func(kept []contractLegacyExportKeptContract) error {
				return add(rule.name, kept)
			}); err != nil {
				return nil, fmt.Errorf("the rule %s: %w", rule.name, err)
			}
			continue
		}
		var kept []contractLegacyExportKeptContract
		if err = settings.tx(ctx, func(tx PgTx) {
			setContractLegacyExportKeepPlan(ctx, tx)
			kept = queryContractLegacyExportKept(ctx, tx, contractLegacyExportBoundedSql(rule.sql, settings.MaxKeepContracts), rule.args...)
		}); err != nil {
			return nil, fmt.Errorf("the rule %s: %w", rule.name, err)
		}
		if rule.lapses && !lapsing {
			count := fmt.Sprint(len(kept))
			if settings.MaxKeepContracts < int64(len(kept)) {
				count = fmt.Sprintf("more than %d", settings.MaxKeepContracts)
			}
			settings.logf("the rule %s names %s contracts now; the keep step keeps those it names then, and refuses past %d", rule.name, count, settings.MaxKeepContracts)
			continue
		}
		if err = add(rule.name, kept); err != nil {
			return nil, err
		}
	}
	if lapsing {
		err = self.selectBelow(ctx, func(kept []contractLegacyExportKeptContract) error {
			return add("below_first_week", kept)
		})
		return
	}
	below := int64(0)
	err = self.selectBelow(ctx, func(kept []contractLegacyExportKeptContract) error {
		if below += int64(len(kept)); settings.MaxKeepContracts < below {
			return errContractLegacyExportCounted
		}
		return nil
	})
	count := fmt.Sprint(below)
	if errors.Is(err, errContractLegacyExportCounted) {
		count, err = fmt.Sprintf("more than %d", settings.MaxKeepContracts), nil
	}
	settings.logf("%s contracts minted before the first week are live now; the keep step keeps those left then (the reaper's to delete before), and refuses past %d", count, settings.MaxKeepContracts)
	return
}

// Ends a count past the bound.
var errContractLegacyExportCounted = errors.New("counted past the bound")

// Payments a statement of the missing payment rule reads the gaps of.
var contractLegacyExportPaymentGapBatch = 10_000

// The legacy sweeps whose payment id is in a gap (lower, upper) between two
// payments' ids: their payment has no row. $1 the gaps' lower ids, $2 their
// upper ids.
//
// Each gap is its own probe of the sweeps' payment index. The probe is a
// LATERAL subquery with OFFSET 0, which the planner cannot merge into the
// join: as a plain join, under the LIMIT of the keep bound, it walked the
// whole leaf in contract order and tested every sweep against every gap (Main,
// 2026-12-04: 569M sweeps by the primary key, past the statement bound),
// because it expected to meet the bound's count of matches early.
const contractLegacyExportMissingPaymentSql = `
	SELECT DISTINCT found.contract_id, 'payment_incomplete' AS reason
	FROM unnest($1::uuid[], $2::uuid[]) AS gap (lower_id, upper_id)
	CROSS JOIN LATERAL (
		SELECT sweep.contract_id
		FROM {sweep} AS sweep
		WHERE gap.lower_id < sweep.payment_id AND sweep.payment_id < gap.upper_id
		OFFSET 0
	) AS found`

// The legacy sweeps whose payment id is below the first payment's, $1 a
// one-element array of it; a probe, as the gaps'.
const contractLegacyExportBelowPaymentsSql = `
	SELECT DISTINCT found.contract_id, 'payment_incomplete' AS reason
	FROM unnest($1::uuid[]) AS bound (upper_id)
	CROSS JOIN LATERAL (
		SELECT sweep.contract_id
		FROM {sweep} AS sweep
		WHERE sweep.payment_id < bound.upper_id
		OFFSET 0
	) AS found`

// The legacy sweeps whose payment id is above the last payment's, $1 a
// one-element array of it; a probe, as the gaps'. NULL, an unpaid sweep, ends
// the probe.
const contractLegacyExportAbovePaymentsSql = `
	SELECT DISTINCT found.contract_id, 'payment_incomplete' AS reason
	FROM unnest($1::uuid[]) AS bound (lower_id)
	CROSS JOIN LATERAL (
		SELECT sweep.contract_id
		FROM {sweep} AS sweep
		WHERE bound.lower_id < sweep.payment_id
		OFFSET 0
	) AS found`

// A rule's statement with the bound of its rows: one past the keep bound, so
// a count past it is seen.
func contractLegacyExportBoundedSql(sql string, bound int64) string {
	return fmt.Sprintf("SELECT kept.contract_id, kept.reason FROM (%s) AS kept LIMIT %d", sql, bound+1)
}

// The contracts whose sweep names a payment with no row, by the gaps between
// the payments' ids, a batch of payments a statement, each its own bounded
// transaction. A gap's probe of the sweep index stops at the next payment's
// first entry, so no entry of an existing payment's sweeps, live or deleted, is
// read.
func (self *contractLegacyExportPlan) selectMissingPayments(ctx context.Context, wrap func(sql string) string, take func([]contractLegacyExportKeptContract) error) (err error) {
	settings := self.settings
	defer func() {
		if r := recover(); r != nil {
			if recovered, ok := r.(error); ok && err == nil {
				err = recovered
				return
			}
			panic(r)
		}
	}()
	self.missingPaymentsIn(ctx, func(sql string, args ...any) []contractLegacyExportKeptContract {
		var kept []contractLegacyExportKeptContract
		Raise(settings.tx(ctx, func(tx PgTx) {
			setContractLegacyExportKeepPlan(ctx, tx)
			kept = queryContractLegacyExportKept(ctx, tx, wrap(sql), args...)
		}))
		Raise(take(kept))
		return kept
	}, func(previous *Id) (ids []Id) {
		Raise(settings.tx(ctx, func(tx PgTx) {
			ids = queryContractLegacyExportPaymentIds(ctx, tx, previous)
		}))
		return
	})
	return nil
}

// The gaps' statements of the missing payment rule, through query, with the
// payments' ids in batches from paymentIds.
func (self *contractLegacyExportPlan) missingPaymentsIn(ctx context.Context, query func(sql string, args ...any) []contractLegacyExportKeptContract, paymentIds func(previous *Id) []Id) {
	sweep := contractLegacyExportLeafSql("transfer_escrow_sweep")
	gapSql := strings.ReplaceAll(contractLegacyExportMissingPaymentSql, "{sweep}", sweep)
	belowSql := strings.ReplaceAll(contractLegacyExportBelowPaymentsSql, "{sweep}", sweep)
	aboveSql := strings.ReplaceAll(contractLegacyExportAbovePaymentsSql, "{sweep}", sweep)
	var previous *Id
	for {
		ids := paymentIds(previous)
		if len(ids) == 0 {
			break
		}
		lowers, uppers := []Id{}, []Id{}
		if previous == nil {
			// below the first payment
			query(belowSql, []Id{ids[0]})
		} else {
			lowers, uppers = append(lowers, *previous), append(uppers, ids[0])
		}
		for i := 1; i < len(ids); i += 1 {
			lowers, uppers = append(lowers, ids[i-1]), append(uppers, ids[i])
		}
		if 0 < len(lowers) {
			query(gapSql, lowers, uppers)
		}
		last := ids[len(ids)-1]
		previous = &last
		if len(ids) < contractLegacyExportPaymentGapBatch {
			break
		}
	}
	if previous == nil {
		// no payment at all: every paid sweep names a missing one
		query(fmt.Sprintf(`SELECT DISTINCT sweep.contract_id, 'payment_incomplete' AS reason FROM %s AS sweep WHERE sweep.payment_id IS NOT NULL`, sweep))
		return
	}
	// above the last payment
	query(aboveSql, []Id{*previous})
}

// A batch of the payments' ids after previous, in id order: the primary key.
func queryContractLegacyExportPaymentIds(ctx context.Context, conn PgQuerier, previous *Id) (ids []Id) {
	var result pgx.Rows
	var err error
	if previous == nil {
		result, err = conn.Query(ctx, `SELECT payment_id FROM account_payment ORDER BY payment_id LIMIT $1`, contractLegacyExportPaymentGapBatch)
	} else {
		result, err = conn.Query(ctx, `SELECT payment_id FROM account_payment WHERE $1 < payment_id ORDER BY payment_id LIMIT $2`, *previous, contractLegacyExportPaymentGapBatch)
	}
	WithPgResult(result, err, func() {
		for result.Next() {
			var id Id
			Raise(result.Scan(&id))
			ids = append(ids, id)
		}
	})
	return
}

func queryContractLegacyExportKept(ctx context.Context, conn PgQuerier, sql string, args ...any) (kept []contractLegacyExportKeptContract) {
	result, err := conn.Query(ctx, sql, args...)
	WithPgResult(result, err, func() {
		for result.Next() {
			var contract contractLegacyExportKeptContract
			Raise(result.Scan(&contract.contractId, &contract.reason))
			kept = append(kept, contract)
		}
	})
	return
}

// Every contract minted before the first captured week, in windows of mint time
// from the oldest: the key of the range the reaper has emptied holds its dead
// entries until a vacuum, so one walk of it would have no bound. A window that
// runs past the statement bound is halved; a quick one doubles.
func (self *contractLegacyExportPlan) selectBelow(ctx context.Context, take func([]contractLegacyExportKeptContract) error) error {
	settings := self.settings
	lower := Id{}
	window := 24 * time.Hour
	for lower.Less(self.from) {
		upper := self.from
		if at := ContractIdTime(lower); lower != (Id{}) {
			if bound := ContractIdFloor(at.Add(window)); bound.Less(upper) {
				upper = bound
			}
		} else {
			// the oldest id, so the windows start there and not at the epoch
			var oldest *Id
			if err := settings.tx(ctx, func(tx PgTx) {
				oldest = nil
				result, err := tx.Query(ctx, fmt.Sprintf(`SELECT contract_id FROM %s ORDER BY contract_id LIMIT 1`, contractLegacyExportLeafSql("transfer_contract")))
				WithPgResult(result, err, func() {
					if result.Next() {
						var id Id
						Raise(result.Scan(&id))
						oldest = &id
					}
				})
			}); err != nil {
				return fmt.Errorf("the oldest contract: %w", err)
			}
			if oldest == nil || !oldest.Less(self.from) {
				return nil
			}
			lower = ContractIdFloor(ContractIdTime(*oldest))
			continue
		}
		var kept []contractLegacyExportKeptContract
		start := time.Now()
		err := settings.tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
			kept = queryContractLegacyExportKept(ctx, tx, fmt.Sprintf(
				`SELECT contract_id, 'below_first_week' FROM %s WHERE $1 <= contract_id AND contract_id < $2 ORDER BY contract_id LIMIT %d`,
				contractLegacyExportLeafSql("transfer_contract"), settings.MaxKeepContracts+1,
			), lower, upper)
		})
		if err != nil {
			if contractLegacyExportTimedOut(err) && time.Minute < window {
				window /= 2
				continue
			}
			return fmt.Errorf("contracts from %s to %s: %w", contractLegacyExportIdText(lower), contractLegacyExportIdText(upper), err)
		}
		if err := take(kept); err != nil {
			return err
		}
		lower = upper
		if time.Since(start) < settings.StatementTimeout/8 && window < 7*24*time.Hour {
			window *= 2
		}
	}
	return nil
}

// Adds contracts to the keep set. It never shrinks: a contract a rule named
// once stays kept.
func addContractLegacyExportKeep(ctx context.Context, tx PgTx, contracts []contractLegacyExportKeptContract) {
	ids := make([]Id, 0, len(contracts))
	reasons := make([]string, 0, len(contracts))
	for _, contract := range contracts {
		ids = append(ids, contract.contractId)
		reasons = append(reasons, contract.reason)
	}
	RaisePgResult(tx.Exec(ctx, `
		INSERT INTO contract_legacy_export.keep_contract (contract_id, reason)
		SELECT * FROM unnest($1::uuid[], $2::text[])
		ON CONFLICT (contract_id) DO NOTHING`, ids, reasons))
}

// A kept leaf: the legacy leaf's columns, checks, indexes, storage, statistics
// objects and TRUNCATE guards, without its rows.
func (self *contractLegacyExportPlan) keepTableSql(table *ContractLegacyExportTable) []string {
	name := contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf)
	statements := []string{fmt.Sprintf(
		"CREATE TABLE %s (LIKE public.%s INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS INCLUDING INDEXES INCLUDING STORAGE INCLUDING COMPRESSION)",
		name, quoteIdentifier(table.Leaf),
	)}
	for _, check := range table.Checks {
		if !check.Valid {
			statements = append(statements, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", name, quoteIdentifier(check.Name)))
		}
	}
	if 0 < len(table.Reloptions) {
		statements = append(statements, fmt.Sprintf("ALTER TABLE %s SET (%s)", name, strings.Join(table.Reloptions, ", ")))
	}
	for _, column := range table.Columns {
		if 0 <= column.Statistics {
			statements = append(statements, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET STATISTICS %d", name, quoteIdentifier(column.Name), column.Statistics))
		}
	}
	for _, object := range table.StatisticsObjects {
		// beside the leaf in the work schema, under its own name: the detached
		// leaf's holds the name in the public schema until it is dropped
		// (publishStatistics)
		if definition, ok := object.onTable(table.Leaf, contractLegacyExportSchema, table.Leaf); ok {
			statements = append(statements, definition)
			if 0 <= object.Target {
				statements = append(statements, fmt.Sprintf("ALTER STATISTICS %s SET STATISTICS %d", contractLegacyExportTableName(contractLegacyExportSchema, object.Name), object.Target))
			}
		}
	}
	for _, guard := range table.truncateGuards() {
		if definition, ok := guard.onTable(table.Leaf, contractLegacyExportSchema, table.Leaf); ok {
			statements = append(statements, definition)
		}
	}
	return statements
}

// The legacy leaf's checks that are not valid, as they are, once the rows are in:
// LIKE makes them valid, and a check that is not valid still judges a new row,
// so a kept row from before it could not be copied.
func (self *contractLegacyExportPlan) keepChecksSql(table *ContractLegacyExportTable) (statements []string) {
	for _, check := range table.Checks {
		if !check.Valid {
			statements = append(statements, fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s", contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf), quoteIdentifier(check.Name), check.Definition))
		}
	}
	return
}

// Copies the kept contracts' rows of one table, by a list of their ids ($1).
func (self *contractLegacyExportPlan) keepCopySql(table *ContractLegacyExportTable) string {
	return fmt.Sprintf(
		"INSERT INTO %s (%s) SELECT %s FROM ONLY public.%s WHERE contract_id = ANY($1::uuid[]) ORDER BY %s",
		contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf),
		table.insertColumns(),
		table.insertColumns(),
		quoteIdentifier(table.Leaf),
		strings.Join(quoteIdentifiers(table.PrimaryKey), ", "),
	)
}

func quoteIdentifiers(names []string) []string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, quoteIdentifier(name))
	}
	return quoted
}

// The rows of the kept contracts in relation, and their digest: every column of
// every row, by its record text. relation is a FROM item.
func contractLegacyExportKeptRowsSql(relation string) string {
	return fmt.Sprintf(`
		SELECT count(*), coalesce(sum(%s), 0)
		FROM contract_legacy_export.keep_contract AS kept
		JOIN %s AS source ON source.contract_id = kept.contract_id`,
		contractLegacyExportRowDigestSql("source"), relation)
}

// Every row of a kept leaf, and its digest.
func contractLegacyExportAllRowsSql(relation string) string {
	return fmt.Sprintf(`SELECT count(*), coalesce(sum(%s), 0) FROM %s AS source`, contractLegacyExportRowDigestSql("source"), relation)
}

// The kept contracts that a staged leaf holds and that are live in the legacy:
// removed, with the count and the digest of what went. A kept contract that is
// live no more was reaped since a selection named it: it is archived, and the
// log carries its archived row into the staged leaf.
func (self *contractLegacyExportPlan) keepRemoveSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf(`
		WITH removed AS (
			DELETE FROM %[1]s AS staged
			USING contract_legacy_export.keep_contract AS kept
			JOIN %[4]s AS live ON live.contract_id = kept.contract_id
			WHERE staged.contract_id = kept.contract_id
			RETURNING staged.contract_id, staged.outcome, staged.close_time, staged.provider_usage
		), counted AS (
			SELECT count(*) AS row_count, coalesce(sum(%[2]s), 0) AS digest FROM removed
		)
		UPDATE contract_legacy_export.week
		SET removed_rows = removed_rows + counted.row_count, removed_digest = removed_digest + counted.digest
		FROM counted
		WHERE week.leaf = '%[3]s'`,
		self.stage(leaf), contractLegacyExportArchiveDigestSql("removed"), leaf.Leaf, contractLegacyExportLeafSql("transfer_contract"))
}

// Keep: the selection again, the removal of the kept contracts from the staged
// leaves, and the kept leaves built anew, each its own transaction. Resumable
// by running again: the kept leaves are rebuilt from the keep set.
func KeepContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "keep"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if settings.DryRun {
		for _, statement := range plan.keepSql() {
			settings.logf("%s;", statement)
		}
		return nil
	}
	if run == nil {
		return contractLegacyExportRefused(step, "nothing is prepared")
	}
	if settings.Policy == nil {
		return contractLegacyExportRefused(step, "the reaper's payment and block rules were not read")
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		problems := settings.gateProblems(gates, false, contractLegacyExportWritesNone)
		databaseProblems, err := settings.databaseProblems(ctx, plan.publicRelations(), false)
		if err != nil {
			return err
		}
		if problems = append(problems, databaseProblems...); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		return plan.keep(ctx)
	})
}

func (self *contractLegacyExportPlan) keep(ctx context.Context) error {
	const step = "keep"
	settings := self.settings
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportCaptured, contractLegacyExportKept, contractLegacyExportChecked)
		// until the leaves are built again, the run is not kept
		setContractLegacyExportStep(ctx, tx, contractLegacyExportCaptured)
	}); err != nil {
		return err
	}
	// before the selection: check and swap read the payments in full and then
	// what the log holds since
	if err := self.ensurePaymentLog(ctx); err != nil {
		return err
	}
	if err := self.buildKeep(ctx, contractLegacyExportCaptured); err != nil {
		return err
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportCaptured)
		setContractLegacyExportStep(ctx, tx, contractLegacyExportKept)
		settings.beforeCommit(ctx, tx, "kept")
	}); err != nil {
		return err
	}
	settings.committed("kept", 0)
	return self.logKept(ctx)
}

// The selection, the removal and the kept leaves, with the run at the step at
// throughout. A build that stops leaves the kept leaves behind their records or
// without one, which the swap's checks find; the next build starts over.
func (self *contractLegacyExportPlan) buildKeep(ctx context.Context, at string) error {
	const step = "keep"
	settings := self.settings
	contracts, err := self.selectKeep(ctx, true)
	if err != nil {
		return err
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, at)
		addContractLegacyExportKeep(ctx, tx, contracts)
		settings.beforeCommit(ctx, tx, "selected")
	}); err != nil {
		return err
	}
	settings.committed("selected", len(contracts))
	for _, leaf := range self.leaves {
		if err := settings.tx(ctx, func(tx PgTx) {
			requireContractLegacyExportRun(ctx, tx, step, at)
			setContractLegacyExportKeepPlan(ctx, tx)
			RaisePgResult(tx.Exec(ctx, self.keepRemoveSql(leaf)))
			settings.beforeCommit(ctx, tx, "removed")
		}); err != nil {
			return fmt.Errorf("remove the kept contracts from %s: %w", leaf.Leaf, err)
		}
		settings.committed("removed", 0)
	}
	for i := range self.inputs.Tables {
		table := &self.inputs.Tables[i]
		if err := self.keepTable(ctx, table, at); err != nil {
			return fmt.Errorf("keep %s: %w", table.Leaf, err)
		}
		settings.committed("kept_table", i)
	}
	return nil
}

func (self *contractLegacyExportPlan) logKept(ctx context.Context) error {
	var kept int64
	reasons := map[string]int64{}
	if err := contractLegacyExportRead(ctx, func(conn PgConn) {
		result, err := conn.Query(ctx, `SELECT reason, count(*) FROM contract_legacy_export.keep_contract GROUP BY reason ORDER BY reason`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var reason string
				var count int64
				Raise(result.Scan(&reason, &count))
				reasons[reason] = count
				kept += count
			}
		})
	}); err != nil {
		return err
	}
	self.settings.logf("kept %d contracts: %v", kept, reasons)
	return nil
}

// The times a kept leaf is copied again because its source changed meanwhile.
const contractLegacyExportKeepCopies = 5

// One kept leaf, copied again while its source changes beside it.
func (self *contractLegacyExportPlan) keepTable(ctx context.Context, table *ContractLegacyExportTable, at string) error {
	var changed string
	for range contractLegacyExportKeepCopies {
		var err error
		if changed, err = self.keepTableOnce(ctx, table, at); err != nil || changed == "" {
			return err
		}
		self.settings.logf("%s: %s; copied again", table.Leaf, changed)
	}
	return fmt.Errorf("%s; run keep again", changed)
}

// One kept leaf: created, filled in batches of contracts, compared with its
// source, and recorded unless the source changed since its batch.
func (self *contractLegacyExportPlan) keepTableOnce(ctx context.Context, table *ContractLegacyExportTable, at string) (changed string, err error) {
	const step = "keep"
	settings := self.settings
	name := contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf)
	if err := settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, at)
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s", name)))
		RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_legacy_export.keep_table WHERE table_name = $1`, table.Table))
		contractLegacyExportClone(ctx, tx, contractLegacyExportSchema, table.Leaf, self.keepTableSql(table), table.Indexes)
		settings.beforeCommit(ctx, tx, "keep_create")
	}); err != nil {
		return "", err
	}
	after := Id{}
	for first := true; ; first = false {
		var ids []Id
		if err := settings.tx(ctx, func(tx PgTx) {
			requireContractLegacyExportRun(ctx, tx, step, at)
			for _, setting := range contractLegacyExportBitmapSql {
				RaisePgResult(tx.Exec(ctx, setting))
			}
			Raise(tx.QueryRow(ctx, `
				SELECT coalesce(array_agg(kept.contract_id ORDER BY kept.contract_id), '{}'::uuid[])
				FROM (SELECT contract_id FROM contract_legacy_export.keep_contract WHERE $1 OR $2 < contract_id ORDER BY contract_id LIMIT $3) AS kept`,
				first, after, settings.KeepBatchContracts,
			).Scan(&ids))
			if len(ids) == 0 {
				return
			}
			RaisePgResult(tx.Exec(ctx, self.keepCopySql(table), ids))
			RaisePgResult(tx.Exec(ctx, contractLegacyExportCopiedSql))
			settings.beforeCommit(ctx, tx, "keep_copy")
		}); err != nil {
			return "", err
		}
		if len(ids) == 0 {
			break
		}
		after = ids[len(ids)-1]
		settings.committed("keep_copy", len(ids))
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		for _, statement := range self.keepChecksSql(table) {
			RaisePgResult(tx.Exec(ctx, statement))
		}
		RaisePgResult(tx.Exec(ctx, "ANALYZE "+name))
	}); err != nil {
		return "", err
	}
	err = settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, at)
		setContractLegacyExportKeepPlan(ctx, tx)
		changed = ""
		source, copied := self.compareKept(ctx, tx, table)
		if source != copied {
			// not recorded, so the swap's checks find no kept leaf until it is
			changed = fmt.Sprintf("the kept rows of %s changed while they were copied (%s, then %s)", table.Leaf, copied, source)
			return
		}
		RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_legacy_export.keep_table (table_name, row_count, digest) VALUES ($1, $2, $3::numeric)`, table.Table, copied.rows, copied.digest))
		settings.beforeCommit(ctx, tx, "keep_compare")
	})
	return
}

// A set of rows, by its count and digest.
type contractLegacyExportSet struct {
	rows   int64
	digest string
}

func (self contractLegacyExportSet) String() string {
	return fmt.Sprintf("%d rows, digest %s", self.rows, self.digest)
}

func queryContractLegacyExportSet(ctx context.Context, conn PgQuerier, sql string, args ...any) (set contractLegacyExportSet) {
	Raise(conn.QueryRow(ctx, fmt.Sprintf("SELECT counted.row_count, counted.digest::text FROM (%s) AS counted (row_count, digest)", sql), args...).Scan(&set.rows, &set.digest))
	return
}

// The kept contracts' rows in the legacy leaf and in its kept leaf, as one
// snapshot each.
func (self *contractLegacyExportPlan) compareKept(ctx context.Context, tx PgTx, table *ContractLegacyExportTable) (source contractLegacyExportSet, copied contractLegacyExportSet) {
	source = queryContractLegacyExportSet(ctx, tx, contractLegacyExportKeptRowsSql(contractLegacyExportLeafSql(table.Table)))
	copied = queryContractLegacyExportSet(ctx, tx, contractLegacyExportAllRowsSql(contractLegacyExportTableName(contractLegacyExportSchema, table.Leaf)))
	return
}

// The keep step as statements, for a dry run.
func (self *contractLegacyExportPlan) keepSql() (statements []string) {
	statements = append(statements, strings.TrimSpace(contractLegacyExportPaymentLogStateSql))
	for _, trigger := range self.paymentLogTriggers() {
		statements = append(statements, trigger.statements...)
	}
	for _, rule := range self.keepRules() {
		statements = append(statements, contractLegacyExportInline(rule.sql, rule.args))
	}
	for _, leaf := range self.leaves {
		statements = append(statements, contractLegacyExportInline(self.keepRemoveSql(leaf), nil))
	}
	for i := range self.inputs.Tables {
		table := &self.inputs.Tables[i]
		statements = append(statements, self.keepTableSql(table)...)
		statements = append(statements, contractLegacyExportInline(self.keepCopySql(table), []any{"{<a batch of contract ids>}"}))
		statements = append(statements, self.keepChecksSql(table)...)
	}
	return
}

// Contracts a rule keeps now that are not in the keep set, at most one a rule:
// what the swap refuses on. The same rules, under the caller's locks; the
// payment rules only for what the payment log holds since their full read.
func (self *contractLegacyExportPlan) missingKeep(ctx context.Context, tx PgTx) (missing []string) {
	for _, rule := range self.keepRules() {
		if rule.beforeLocks {
			continue
		}
		for _, contract := range queryContractLegacyExportKept(ctx, tx, contractLegacyExportNotKeptSql(rule.sql), rule.args...) {
			missing = append(missing, contractLegacyExportNotKept(contract))
		}
	}
	if self.paymentSnapshot == "" {
		missing = append(missing, "the payment rules were not read in full before the locks")
	} else {
		// at most a few: one rule, but each logged change may hold its own
		for _, contract := range queryContractLegacyExportKept(ctx, tx, contractLegacyExportNotKeptSqlOf(self.paymentLoggedSql(), contractLegacyExportLoggedReported), self.paymentDischargeTime(), self.paymentSnapshot) {
			missing = append(missing, contractLegacyExportNotKept(contract))
		}
	}
	slices.Sort(missing)
	return
}

// A rule's statement, but the contracts the keep set holds, at most one.
func contractLegacyExportNotKeptSql(sql string) string {
	return contractLegacyExportNotKeptSqlOf(sql, 1)
}

// The contracts of the payment log's check that the swap names.
const contractLegacyExportLoggedReported = 10

func contractLegacyExportNotKeptSqlOf(sql string, limit int) string {
	return fmt.Sprintf(
		`SELECT kept.contract_id, kept.reason FROM (%s) AS kept WHERE NOT EXISTS (SELECT 1 FROM contract_legacy_export.keep_contract AS known WHERE known.contract_id = kept.contract_id) LIMIT %d`,
		sql, limit,
	)
}

func contractLegacyExportNotKept(contract contractLegacyExportKeptContract) string {
	return fmt.Sprintf("%s is to be kept (%s) and is not in the keep set", contract.contractId, contract.reason)
}

func (self *contractLegacyExportPlan) paymentDischargeTime() time.Time {
	if self.settings.Policy == nil {
		return time.Time{}
	}
	return self.settings.Policy.PaymentDischargeTime.UTC()
}

// The payment log (contract_legacy_export.payment_log): the legacy sweeps
// whose payment was set, and the payments that changed or went, each in the
// writer's own transaction. Made by the keep step; the swap's locked check
// reads what it logged since the payment rules' last full read.
const contractLegacyExportPaymentLogStateSql = `
	CREATE TABLE IF NOT EXISTS contract_legacy_export.payment_log (
		log_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
		contract_id uuid NULL,
		payment_id uuid NULL
	);
	CREATE INDEX IF NOT EXISTS payment_log_xid ON contract_legacy_export.payment_log (xid);
	CREATE OR REPLACE FUNCTION contract_legacy_export.payment_logged() RETURNS trigger
	LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $payment_logged$
	BEGIN
		IF TG_TABLE_NAME = 'account_payment' THEN
			INSERT INTO contract_legacy_export.payment_log (payment_id) VALUES (OLD.payment_id);
		ELSE
			INSERT INTO contract_legacy_export.payment_log (contract_id) VALUES (NEW.contract_id);
		END IF;
		RETURN NULL;
	END
	$payment_logged$;
`

// A trigger of the payment log: its live relation and its statements.
type contractLegacyExportPaymentLogTrigger struct {
	relation   string
	statements []string
}

// The legacy sweeps' leaf logs a sweep added or its payment set; the payments
// log a payment changed or gone. Each made under SHARE ROW EXCLUSIVE, catalog
// only, as the archive weeks' log.
func (self *contractLegacyExportPlan) paymentLogTriggers() []contractLegacyExportPaymentLogTrigger {
	sweep := "public." + quoteIdentifier(ContractLegacyPartitionName("transfer_escrow_sweep"))
	trigger := func(relation string, events string) contractLegacyExportPaymentLogTrigger {
		return contractLegacyExportPaymentLogTrigger{relation: relation, statements: []string{
			fmt.Sprintf("CREATE OR REPLACE TRIGGER %s AFTER %s ON %s FOR EACH ROW EXECUTE FUNCTION contract_legacy_export.payment_logged()", contractLegacyExportLogTrigger, events, relation),
			fmt.Sprintf("ALTER TABLE %s ENABLE ALWAYS TRIGGER %s", relation, contractLegacyExportLogTrigger),
		}}
	}
	return []contractLegacyExportPaymentLogTrigger{
		trigger(sweep, "INSERT OR UPDATE OF payment_id"),
		trigger("public.account_payment", "UPDATE OR DELETE"),
	}
}

// Makes the payment log where it is not.
func (self *contractLegacyExportPlan) ensurePaymentLog(ctx context.Context) error {
	settings := self.settings
	if err := settings.tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, contractLegacyExportPaymentLogStateSql))
	}); err != nil {
		return fmt.Errorf("the payment log: %w", err)
	}
	for _, trigger := range self.paymentLogTriggers() {
		logged := false
		if err := contractLegacyExportRead(ctx, func(conn PgConn) {
			logged = contractLegacyExportTriggerExists(ctx, conn, trigger.relation, contractLegacyExportLogTrigger)
		}); err != nil {
			return err
		}
		if logged {
			continue
		}
		if settings.CancelRoutine {
			// as the swap: a routine autovacuum of the legacy sweeps' leaf can
			// run for hours, and the trigger does not queue behind it
			if err := self.cancelRoutineVacuumsOf(ctx, []string{trigger.relation}); err != nil {
				return err
			}
		}
		if err := settings.exclusiveStep(ctx, contractLockAccessExclusive, trigger.relation, trigger.statements); err != nil {
			return fmt.Errorf("the payment log of %s: %w", trigger.relation, err)
		}
		settings.committed("payment_log", 0)
	}
	return nil
}

// Whether every trigger of the payment log is there.
func (self *contractLegacyExportPlan) paymentLogInPlace(ctx context.Context, conn PgQuerier) bool {
	for _, trigger := range self.paymentLogTriggers() {
		if !contractLegacyExportTriggerExists(ctx, conn, trigger.relation, contractLegacyExportLogTrigger) {
			return false
		}
	}
	return true
}

// The payment rules in full, outside the locks, against the keep set: the
// contracts they keep that it lacks. The snapshot taken before them is where
// the locked check reads the payment log from: what changes during this read
// or after it, the log holds.
func (self *contractLegacyExportPlan) paymentPass(ctx context.Context, step string) (missing []string, err error) {
	settings := self.settings
	snapshot := ""
	inPlace := false
	if err = contractLegacyExportRead(ctx, func(conn PgConn) {
		if inPlace = self.paymentLogInPlace(ctx, conn); inPlace {
			Raise(conn.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&snapshot))
		}
	}); err != nil {
		return
	}
	if !inPlace {
		return nil, contractLegacyExportRefused(step, "the payment log is not in place: run keep again")
	}
	report := func(kept []contractLegacyExportKeptContract) error {
		for _, contract := range kept {
			missing = append(missing, contractLegacyExportNotKept(contract))
		}
		return nil
	}
	start := time.Now()
	for _, rule := range self.keepRules() {
		if !rule.beforeLocks {
			continue
		}
		if rule.missingPayments {
			err = self.selectMissingPayments(ctx, contractLegacyExportNotKeptSql, report)
		} else {
			err = settings.tx(ctx, func(tx PgTx) {
				setContractLegacyExportKeepPlan(ctx, tx)
				Raise(report(queryContractLegacyExportKept(ctx, tx, contractLegacyExportNotKeptSql(rule.sql), rule.args...)))
			})
		}
		if err != nil {
			return nil, fmt.Errorf("the rule %s: %w", rule.name, err)
		}
	}
	self.paymentSnapshot = snapshot
	settings.logf("%s: the payment rules read in full in %s", step, time.Since(start).Round(time.Second))
	return
}

// The contracts the payment rules keep among what the payment log holds that
// the snapshot $2 does not see: the sweeps whose payment was set, and the
// sweeps of the payments that changed or went and hold them now. $1 the
// payment discharge time. Each probe a LATERAL subquery with OFFSET 0, as the
// gaps': by contract through the primary key; by payment only for a payment
// that holds, as the payment index holds the deleted sweeps of the old
// payments until a vacuum.
func (self *contractLegacyExportPlan) paymentLoggedSql() string {
	return contractLegacyExportKeepNames().Replace(`
		WITH logged AS MATERIALIZED (
			SELECT DISTINCT log.contract_id, log.payment_id
			FROM contract_legacy_export.payment_log AS log
			WHERE pg_snapshot_xmin($2::text::pg_snapshot) <= log.xid AND NOT pg_visible_in_snapshot(log.xid, $2::text::pg_snapshot)
		), held_payment AS MATERIALIZED (
			SELECT logged.payment_id, CASE WHEN account_payment.payment_id IS NULL THEN 'payment_incomplete' ELSE {reason} END AS reason
			FROM logged
			LEFT JOIN account_payment ON account_payment.payment_id = logged.payment_id
			WHERE logged.payment_id IS NOT NULL
		), swept AS MATERIALIZED (
			SELECT found.contract_id, found.payment_id
			FROM logged
			CROSS JOIN LATERAL (
				SELECT sweep.contract_id, sweep.payment_id
				FROM {sweep} AS sweep
				WHERE sweep.contract_id = logged.contract_id
				OFFSET 0
			) AS found
			WHERE found.payment_id IS NOT NULL
		)
		SELECT DISTINCT held.contract_id, held.reason
		FROM (
			SELECT swept.contract_id, CASE WHEN account_payment.payment_id IS NULL THEN 'payment_incomplete' ELSE {reason} END AS reason
			FROM swept
			LEFT JOIN account_payment ON account_payment.payment_id = swept.payment_id
			UNION ALL
			SELECT found.contract_id, held_payment.reason
			FROM held_payment
			CROSS JOIN LATERAL (
				SELECT sweep.contract_id
				FROM {sweep} AS sweep
				WHERE sweep.payment_id = held_payment.payment_id
				OFFSET 0
			) AS found
			WHERE held_payment.reason IS NOT NULL
		) AS held
		WHERE held.reason IS NOT NULL`)
}
