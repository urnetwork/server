// The legacy export's capture (db_contract_legacy_export.go): the legacy's
// credit-bearing contracts, what the reaper's capture trigger would archive at
// each delete (ProviderUsageArchiveKeepsSql, the trigger's own condition),
// copied into the staged leaves in id-range batches; then the rows the captured
// weeks' own leaves hold; then the rows added to them since, from the log.
//
// A batch commits its rows with its record. The records of a week form a chain
// from its first id to its last: a capture that stops, however it stops, goes
// on from the chain's end, and a week is captured only when its chain reaches
// its last id.
package server

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// A batch of one week: its ids [lower, upper).
type contractLegacyExportBatch struct {
	lower      Id
	upper      Id
	sourceRows int64
	stagedRows int64
	digest     string
}

const (
	contractLegacyExportSourceLegacy  = "legacy"
	contractLegacyExportSourceArchive = "archive"
)

// The relation a week's batches of source read.
func (self *contractLegacyExportPlan) batchRelation(source string, leaf *ContractLegacyExportLeaf) string {
	if source == contractLegacyExportSourceLegacy {
		return contractLegacyExportLeafSql("transfer_contract")
	}
	return "ONLY public." + quoteIdentifier(leaf.Leaf)
}

// The ids a week's batches of source cover.
func (self *contractLegacyExportPlan) batchRange(source string, leaf *ContractLegacyExportLeaf) (lower Id, upper Id) {
	if source == contractLegacyExportSourceLegacy {
		return self.captureRange(leaf)
	}
	return leaf.lower, leaf.upper
}

// The mint time a batch reads at most, adapted between these as the rows are:
// the key between two batches can hold the reaper's deletes that no vacuum has
// removed, which a count of rows does not bound. On Main (2026-12-04 19:32Z)
// a batch of 1,000 rows of w20261116 ran past the statement bound: the first
// batch's walk of the key crossed the contracts the reaper had deleted there
// since the last vacuum (about 50M) to find its rows, at every size.
const (
	contractLegacyExportBatchWindow    = 10 * time.Minute
	contractLegacyExportMinBatchWindow = time.Second
	contractLegacyExportMaxBatchWindow = time.Hour
)

// The end of a batch's window: window of mint time after lower, within upper.
func contractLegacyExportWindowEnd(lower Id, upper Id, window time.Duration) Id {
	if end := ContractIdFloor(ContractIdTime(lower).Add(window)); lower.Less(end) && end.Less(upper) {
		return end
	}
	return upper
}

// The id after a batch of rows: the first past them, from the key. NULL when no
// more than the batch remain. $1 the batch's first id, $2 the end of its window,
// $3 the rows.
func contractLegacyExportBatchEndSql(relation string) string {
	return fmt.Sprintf(`SELECT (SELECT contract_id FROM %s WHERE $1 <= contract_id AND contract_id < $2 ORDER BY contract_id OFFSET $3 LIMIT 1)`, relation)
}

// One batch: the source's rows of the ids [$1, $2) in id order into the staged
// leaf, and what they were. A row the staged leaf already holds is not written
// again. From the legacy that is refused (a contract live and archived at
// once); from the week's leaf it is a contract captured and then reaped, whose
// two copies must be equal.
func (self *contractLegacyExportPlan) batchSql(source string, leaf *ContractLegacyExportLeaf) string {
	archives := ""
	if source == contractLegacyExportSourceLegacy {
		// a contract the trigger would not archive leaves no word in the log when
		// it is deleted: staged, it would outlive its contract
		archives = " AND " + ProviderUsageArchiveKeepsSql("source")
	}
	return fmt.Sprintf(`
		WITH source AS MATERIALIZED (
			SELECT contract_id, outcome, close_time, provider_usage
			FROM %[1]s AS source
			WHERE $1 <= contract_id AND contract_id < $2%[2]s
			ORDER BY contract_id
		), staged AS (
			INSERT INTO %[3]s AS staged (contract_id, outcome, close_time, provider_usage)
			SELECT contract_id, outcome, close_time, provider_usage FROM source
			ON CONFLICT (contract_id) DO NOTHING
			RETURNING staged.contract_id, staged.outcome, staged.close_time, staged.provider_usage
		)
		SELECT
			(SELECT count(*) FROM source),
			(SELECT count(*) FROM source WHERE close_time IS NULL),
			(SELECT count(*) FROM staged),
			(SELECT coalesce(sum(%[4]s), 0)::text FROM staged)`,
		self.batchRelation(source, leaf), archives, self.stage(leaf), contractLegacyExportArchiveDigestSql("staged"),
	)
}

// Of the ids [$1, $2): the rows that the week's leaf and the staged leaf both
// hold and that differ, and the archived rows whose contract is still live in
// the legacy. Deleting a contract archives it in the same transaction, so one
// snapshot never sees both of a contract unless something else archived it.
func (self *contractLegacyExportPlan) differSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf(`
		SELECT (
			SELECT count(*)
			FROM ONLY public.%[1]s AS archived
			JOIN %[2]s AS staged ON staged.contract_id = archived.contract_id
			WHERE $1 <= archived.contract_id AND archived.contract_id < $2
				AND (archived.outcome, archived.close_time, archived.provider_usage) IS DISTINCT FROM (staged.outcome, staged.close_time, staged.provider_usage)
		), (
			SELECT count(*)
			FROM ONLY public.%[1]s AS archived
			JOIN %[3]s AS live ON live.contract_id = archived.contract_id
			WHERE $1 <= archived.contract_id AND archived.contract_id < $2
		)`,
		quoteIdentifier(leaf.Leaf), self.stage(leaf), contractLegacyExportLeafSql("transfer_contract"))
}

// The end of a week's chain of source, or its range's start: where the next
// batch begins. A gap or an overlap in the chain is refused.
func (self *contractLegacyExportPlan) chainEnd(ctx context.Context, conn PgQuerier, source string, leaf *ContractLegacyExportLeaf) (end Id, batches int64) {
	lower, upper := self.batchRange(source, leaf)
	end = lower
	result, err := conn.Query(ctx, `SELECT lower_id, upper_id FROM contract_legacy_export.batch WHERE source = $1 AND week_start = $2 ORDER BY lower_id`, source, leaf.week)
	WithPgResult(result, err, func() {
		for result.Next() {
			var batchLower, batchUpper Id
			Raise(result.Scan(&batchLower, &batchUpper))
			if batchLower != end {
				panic(fmt.Errorf("the %s batches of %s break at %s: the next starts at %s", source, leaf.Leaf, contractLegacyExportIdText(end), contractLegacyExportIdText(batchLower)))
			}
			end = batchUpper
			batches += 1
		}
	})
	if upper.Less(end) {
		panic(fmt.Errorf("the %s batches of %s pass its range at %s", source, leaf.Leaf, contractLegacyExportIdText(end)))
	}
	return
}

// Whether every week's chain of source reaches its range's end.
func (self *contractLegacyExportPlan) incompleteWeeks(ctx context.Context, conn PgQuerier, source string) (incomplete []string) {
	for _, leaf := range self.leaves {
		_, upper := self.batchRange(source, leaf)
		if end, _ := self.chainEnd(ctx, conn, source, leaf); end != upper {
			incomplete = append(incomplete, fmt.Sprintf("the %s rows of %s are captured to %s of %s", source, leaf.Leaf, contractLegacyExportIdText(end), contractLegacyExportIdText(upper)))
		}
	}
	return
}

// A capture stopped between batches: its duration was spent, or a gate closed.
// Run it again to go on.
type ContractLegacyExportPaused struct {
	Reason string
}

func (self *ContractLegacyExportPaused) Error() string {
	return "paused: " + self.Reason
}

// The capture's clock: its duration, its pace and the space it has written.
type contractLegacyExportPacer struct {
	settings  *ContractLegacyExportSettings
	gates     *ContractLegacyExportGates
	relations []string
	start     time.Time
	written   int64
	checked   time.Time
}

// Why the next batch waits for another run, or "".
func (self *contractLegacyExportPacer) pause(ctx context.Context) (string, error) {
	settings := self.settings
	if 0 < settings.MaxDuration && settings.MaxDuration <= time.Since(self.start) {
		return fmt.Sprintf("the run's %s are spent", settings.MaxDuration), nil
	}
	if free := self.gates.FreeBytes - self.written*settings.BytesPerRow; free < settings.FloorBytes {
		return fmt.Sprintf("the free space attested less what was written, %d GiB, is under the %d GiB floor", free/gibibyte, settings.FloorBytes/gibibyte), nil
	}
	if self.checked.IsZero() || settings.ActivityInterval <= time.Since(self.checked) {
		problems, err := settings.databaseProblems(ctx, self.relations, false)
		if err != nil {
			return "", err
		}
		if 0 < len(problems) {
			return problems[0], nil
		}
		self.checked = time.Now()
	}
	return "", nil
}

// Waits so that rows in duration stay within the rate.
func (self *contractLegacyExportPacer) pace(ctx context.Context, rows int64, duration time.Duration) error {
	self.written += rows
	wait := time.Duration(float64(rows)/self.settings.MaxRowsPerSecond*float64(time.Second)) - duration
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Capture: the legacy's rows of every week, then the weeks' leaves' own, then
// the log. Returns ContractLegacyExportPaused when it stopped between batches.
func CaptureContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings, gates *ContractLegacyExportGates) error {
	const step = "capture"
	plan, run, err := contractLegacyExportPlanOfRun(ctx, step, settings)
	if err != nil {
		return err
	}
	if settings.DryRun {
		for _, statement := range plan.captureSql() {
			settings.logf("%s;", statement)
		}
		return nil
	}
	if run == nil {
		return contractLegacyExportRefused(step, "nothing is prepared")
	}
	return contractLegacyExportLocked(ctx, step, func() error {
		var problems []string
		remaining := int64(0)
		if run.Step == contractLegacyExportPrepared {
			var err error
			if remaining, err = plan.remainingBytes(ctx); err != nil {
				return err
			}
			if problem := plan.inputs.statisticsProblem(); problem != "" {
				problems = append(problems, problem)
			}
		}
		problems = append(problems, settings.gateProblems(gates, false, remaining)...)
		databaseProblems, err := settings.databaseProblems(ctx, plan.publicRelations(), false)
		if err != nil {
			return err
		}
		if problems = append(problems, databaseProblems...); 0 < len(problems) {
			return contractLegacyExportRefused(step, problems...)
		}
		return plan.capture(ctx, gates)
	})
}

// The bytes the capture still writes: the plan's, less what the batches wrote.
func (self *contractLegacyExportPlan) remainingBytes(ctx context.Context) (remaining int64, err error) {
	var staged int64
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT coalesce(sum(staged_rows), 0)::bigint FROM contract_legacy_export.batch`).Scan(&staged))
	})
	return max(0, self.stageBytes()-staged*self.settings.BytesPerRow), err
}

func (self *contractLegacyExportPlan) capture(ctx context.Context, gates *ContractLegacyExportGates) error {
	const step = "capture"
	settings := self.settings
	pacer := &contractLegacyExportPacer{settings: settings, gates: gates, relations: self.publicRelations(), start: time.Now()}
	for _, source := range []string{contractLegacyExportSourceLegacy, contractLegacyExportSourceArchive} {
		for _, leaf := range self.leaves {
			if err := self.captureWeek(ctx, source, leaf, pacer); err != nil {
				return err
			}
		}
	}
	if _, err := self.applyLog(ctx, pacer); err != nil {
		return err
	}
	if err := settings.tx(ctx, func(tx PgTx) {
		run := requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportPrepared, contractLegacyExportCaptured, contractLegacyExportKept, contractLegacyExportChecked)
		incomplete := append(self.incompleteWeeks(ctx, tx, contractLegacyExportSourceLegacy), self.incompleteWeeks(ctx, tx, contractLegacyExportSourceArchive)...)
		if 0 < len(incomplete) {
			panic(contractLegacyExportRefused(step, incomplete...))
		}
		if run.Step == contractLegacyExportPrepared {
			setContractLegacyExportStep(ctx, tx, contractLegacyExportCaptured)
		}
		settings.beforeCommit(ctx, tx, "captured")
	}); err != nil {
		return err
	}
	settings.committed("captured", 0)
	settings.logf("captured: every batch of %d weeks is committed", len(self.leaves))
	return nil
}

func (self *contractLegacyExportPlan) captureWeek(ctx context.Context, source string, leaf *ContractLegacyExportLeaf, pacer *contractLegacyExportPacer) error {
	settings := self.settings
	rows := settings.BatchRows
	window := contractLegacyExportBatchWindow
	_, upper := self.batchRange(source, leaf)
	started := time.Now()
	total := int64(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		reason, err := pacer.pause(ctx)
		if err != nil {
			return err
		}
		if reason != "" {
			return &ContractLegacyExportPaused{Reason: reason}
		}
		start := time.Now()
		batch, done, windowed, err := self.captureBatch(ctx, source, leaf, upper, rows, window)
		if err != nil {
			if contractLegacyExportTimedOut(err) && (settings.MinBatchRows < rows || contractLegacyExportMinBatchWindow < window) {
				// nothing was committed; a smaller batch reads less
				rows = max(settings.MinBatchRows, rows/4)
				window = max(contractLegacyExportMinBatchWindow, window/4)
				settings.logf("a batch of %s ran past %s; the next takes %d rows and %s of mint time at most", leaf.Leaf, settings.StatementTimeout, rows, window)
				continue
			}
			return fmt.Errorf("the %s rows of %s: %w", source, leaf.Leaf, err)
		}
		if done {
			break
		}
		duration := time.Since(start)
		total += batch.stagedRows
		settings.committed("batch_"+source, int(batch.stagedRows))
		if err := pacer.pace(ctx, batch.sourceRows, duration); err != nil {
			return err
		}
		switch {
		case settings.TargetBatchDuration < duration:
			rows = max(settings.MinBatchRows, rows/2)
			window = max(contractLegacyExportMinBatchWindow, window/2)
		case duration < settings.TargetBatchDuration/4:
			rows = min(settings.BatchRows, rows+max(1, rows/2))
			if windowed {
				// the window ended the batch before its rows: few rows, or the
				// deleted ones
				window = min(contractLegacyExportMaxBatchWindow, window*2)
			}
		}
	}
	if 0 < total {
		settings.logf("the %s rows of %s: %d staged in %s", source, leaf.Leaf, total, time.Since(started).Round(time.Second))
	}
	return nil
}

var errContractLegacyExportLiveAndArchived = errors.New("a contract is live in the legacy and in the archive at once")

// One batch of at most rows rows and window of mint time, or done once the
// chain reaches upper. windowed when the window ended it.
func (self *contractLegacyExportPlan) captureBatch(ctx context.Context, source string, leaf *ContractLegacyExportLeaf, upper Id, rows int64, window time.Duration) (batch contractLegacyExportBatch, done bool, windowed bool, err error) {
	const step = "capture"
	settings := self.settings
	err = settings.tx(ctx, func(tx PgTx) {
		requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportPrepared, contractLegacyExportCaptured, contractLegacyExportKept, contractLegacyExportChecked)
		lower, _ := self.chainEnd(ctx, tx, source, leaf)
		if lower == upper {
			done = true
			return
		}
		relation := self.batchRelation(source, leaf)
		windowEnd := contractLegacyExportWindowEnd(lower, upper, window)
		batch = contractLegacyExportBatch{lower: lower, upper: windowEnd}
		windowed = windowEnd != upper
		var end *Id
		Raise(tx.QueryRow(ctx, contractLegacyExportBatchEndSql(relation), lower, windowEnd, rows).Scan(&end))
		if end != nil {
			batch.upper = *end
			windowed = false
		}
		for _, setting := range contractLegacyExportBitmapSql {
			RaisePgResult(tx.Exec(ctx, setting))
		}
		var noCloseTime int64
		Raise(tx.QueryRow(ctx, self.batchSql(source, leaf), batch.lower, batch.upper).Scan(&batch.sourceRows, &noCloseTime, &batch.stagedRows, &batch.digest))
		if 0 < noCloseTime && source == contractLegacyExportSourceLegacy {
			// in the archive such a row stops every epoch read; the keep set
			// holds it, so the keep step removes it from the staged leaf
			settings.logf("%s: %d credit-bearing contracts without a close time; they stay", leaf.Leaf, noCloseTime)
		}
		if batch.stagedRows != batch.sourceRows {
			if source == contractLegacyExportSourceLegacy {
				panic(fmt.Errorf("%w: %d contracts of %s are staged already", errContractLegacyExportLiveAndArchived, batch.sourceRows-batch.stagedRows, leaf.Leaf))
			}
			var differ, live int64
			Raise(tx.QueryRow(ctx, self.differSql(leaf), batch.lower, batch.upper).Scan(&differ, &live))
			if 0 < differ {
				panic(fmt.Errorf("%d archived rows of %s differ from their captured copies", differ, leaf.Leaf))
			}
			if 0 < live {
				panic(fmt.Errorf("%w: %d contracts of %s", errContractLegacyExportLiveAndArchived, live, leaf.Leaf))
			}
		}
		RaisePgResult(tx.Exec(ctx,
			`INSERT INTO contract_legacy_export.batch (source, lower_id, upper_id, week_start, source_rows, staged_rows, digest) VALUES ($1, $2, $3, $4, $5, $6, $7::numeric)`,
			source, batch.lower, batch.upper, leaf.week, batch.sourceRows, batch.stagedRows, batch.digest,
		))
		column := "captured"
		if source == contractLegacyExportSourceArchive {
			column = "merged"
		}
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
			`UPDATE contract_legacy_export.week SET %[1]s_rows = %[1]s_rows + $1, %[1]s_digest = %[1]s_digest + $2::numeric WHERE week_start = $3`, column,
		), batch.stagedRows, batch.digest, leaf.week))
		RaisePgResult(tx.Exec(ctx, contractLegacyExportCopiedSql))
		settings.beforeCommit(ctx, tx, "batch_"+source)
	})
	return
}

// The log's statement for one week: takes log rows, and copies the archived
// rows they name into the staged leaf. A row staged already (captured, then
// reaped) is compared. Only rows whose archived row the statement sees are
// taken: the log row and the archived row commit together.
func (self *contractLegacyExportPlan) logSql(leaf *ContractLegacyExportLeaf) string {
	return fmt.Sprintf(`
		WITH taken AS MATERIALIZED (
			DELETE FROM contract_legacy_export.archive_log
			WHERE ctid = ANY(ARRAY(
				SELECT ctid FROM contract_legacy_export.archive_log WHERE leaf = '%[1]s' LIMIT %[2]d
			))
			RETURNING contract_id
		), archived AS MATERIALIZED (
			SELECT DISTINCT archived.contract_id, archived.outcome, archived.close_time, archived.provider_usage
			FROM taken
			JOIN ONLY public.%[3]s AS archived ON archived.contract_id = taken.contract_id
		), staged AS (
			INSERT INTO %[4]s AS staged (contract_id, outcome, close_time, provider_usage)
			SELECT contract_id, outcome, close_time, provider_usage FROM archived
			ON CONFLICT (contract_id) DO NOTHING
			RETURNING staged.contract_id, staged.outcome, staged.close_time, staged.provider_usage
		), counted AS (
			SELECT count(*) AS row_count, coalesce(sum(%[5]s), 0) AS digest FROM staged
		), week AS (
			UPDATE contract_legacy_export.week
			SET merged_rows = merged_rows + counted.row_count, merged_digest = merged_digest + counted.digest
			FROM counted
			WHERE week.leaf = '%[1]s'
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM taken), (SELECT count(*) FROM archived), (SELECT row_count FROM counted), (SELECT count(*) FROM week),
			(
				SELECT count(*)
				FROM archived
				JOIN %[4]s AS earlier ON earlier.contract_id = archived.contract_id
				WHERE (archived.outcome, archived.close_time, archived.provider_usage) IS DISTINCT FROM (earlier.outcome, earlier.close_time, earlier.provider_usage)
			),
			(SELECT count(*) FROM archived JOIN %[6]s AS live ON live.contract_id = archived.contract_id)`,
		leaf.Leaf, self.settings.LogRows, quoteIdentifier(leaf.Leaf), self.stage(leaf), contractLegacyExportArchiveDigestSql("staged"), contractLegacyExportLeafSql("transfer_contract"),
	)
}

// Applies the log until it is empty. pacer nil never pauses. Returns the rows
// taken.
func (self *contractLegacyExportPlan) applyLog(ctx context.Context, pacer *contractLegacyExportPacer) (applied int64, err error) {
	const step = "log"
	settings := self.settings
	for _, leaf := range self.leaves {
		for {
			if pacer != nil {
				reason, err := pacer.pause(ctx)
				if err != nil {
					return applied, err
				}
				if reason != "" {
					return applied, &ContractLegacyExportPaused{Reason: reason}
				}
			}
			var taken, archived, staged, weeks, differ, live int64
			start := time.Now()
			if err = settings.tx(ctx, func(tx PgTx) {
				requireContractLegacyExportRun(ctx, tx, step, contractLegacyExportPrepared, contractLegacyExportCaptured, contractLegacyExportKept, contractLegacyExportChecked)
				RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
				RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_hashjoin = off`))
				RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_mergejoin = off`))
				Raise(tx.QueryRow(ctx, self.logSql(leaf)).Scan(&taken, &archived, &staged, &weeks, &differ, &live))
				if taken != archived {
					panic(fmt.Errorf("%d rows logged on %s name %d archived rows", taken, leaf.Leaf, archived))
				}
				if 0 < differ {
					panic(fmt.Errorf("%d archived rows of %s differ from their captured copies", differ, leaf.Leaf))
				}
				if 0 < live {
					panic(fmt.Errorf("%w: %d contracts of %s", errContractLegacyExportLiveAndArchived, live, leaf.Leaf))
				}
				if 0 < staged {
					RaisePgResult(tx.Exec(ctx, contractLegacyExportCopiedSql))
				}
				settings.beforeCommit(ctx, tx, "log")
			}); err != nil {
				return applied, fmt.Errorf("the log of %s: %w", leaf.Leaf, err)
			}
			applied += taken
			if taken == 0 {
				break
			}
			settings.committed("log_applied", int(taken))
			if pacer != nil {
				if err = pacer.pace(ctx, taken, time.Since(start)); err != nil {
					return applied, err
				}
			}
		}
	}
	return applied, nil
}

// The capture as statements, for a dry run: one batch of each kind a week.
func (self *contractLegacyExportPlan) captureSql() (statements []string) {
	for _, source := range []string{contractLegacyExportSourceLegacy, contractLegacyExportSourceArchive} {
		for _, leaf := range self.leaves {
			lower, upper := self.batchRange(source, leaf)
			statements = append(statements,
				contractLegacyExportInline(contractLegacyExportBatchEndSql(self.batchRelation(source, leaf)), []any{lower, upper, self.settings.BatchRows}),
				contractLegacyExportInline(self.batchSql(source, leaf), []any{lower, upper}),
			)
		}
	}
	for _, leaf := range self.leaves {
		statements = append(statements, contractLegacyExportInline(self.logSql(leaf), nil))
	}
	return
}

// The plan of the run in progress over fresh inputs: its weeks and its keep
// floors, never the caller's. Without a run, the settings' own.
func contractLegacyExportPlanOfRun(ctx context.Context, step string, settings *ContractLegacyExportSettings) (plan *contractLegacyExportPlan, run *contractLegacyExportRun, err error) {
	inputs, err := ReadContractLegacyExportInputs(ctx)
	if err != nil {
		return nil, nil, err
	}
	if run, err = contractLegacyExportRunNow(ctx); err != nil {
		return nil, nil, err
	}
	if run != nil {
		settings.FromWeek = run.FromWeek
	}
	if plan, err = newContractLegacyExportPlan(step, settings, inputs); err != nil {
		return nil, nil, err
	}
	if run != nil {
		if run.Cutover != inputs.cutover {
			return nil, nil, contractLegacyExportRefused(step, fmt.Sprintf("the run was prepared for the cutover %s, not %s", run.Cutover, inputs.cutover))
		}
		if run.KeepCloseTime.Before(plan.keepCloseTime) {
			// the floors only widen what is kept: the run's own, or an earlier
			// one the epochs ask for now
			plan.keepCloseTime = run.KeepCloseTime
		}
		if run.KeepMintId != (Id{}) && (plan.keepMintId == (Id{}) || run.KeepMintId.Less(plan.keepMintId)) {
			plan.keepMintId = run.KeepMintId
		}
	}
	return plan, run, nil
}
