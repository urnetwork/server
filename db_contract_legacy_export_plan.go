// The legacy export's plan (db_contract_legacy_export.go): every step's
// statements with their locks, and what the catalog and the statistics say of
// their size and time. It reads the inputs document alone, so it runs against a
// file as well as against a database, and no leaf is read.
package server

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The rates the estimates use, none of them measured by the plan itself.
const (
	// a sequential or bitmap scan's bytes a second, on the database host
	contractLegacyExportScanBytes = 400 << 20
	// the WAL of one staged row: its heap tuple, two index entries and their
	// share of page images
	contractLegacyExportWalPerRow = 550
)

// One line of a plan: a statement with its locks, or a remark.
type contractLegacyExportPlanLine struct {
	statement string
	locks     string
	time      time.Duration
	note      string
}

func contractLegacyExportGib(bytes int64) string {
	return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(gibibyte))
}

func contractLegacyExportScanTime(bytes int64) time.Duration {
	return time.Duration(float64(bytes) / contractLegacyExportScanBytes * float64(time.Second))
}

func contractLegacyExportDuration(duration time.Duration) string {
	switch {
	case duration <= 0:
		return "ms"
	case duration < time.Second:
		return "under 1 s"
	case duration < 2*time.Minute:
		return fmt.Sprintf("about %d s", int64(duration.Seconds()+0.5))
	case duration < 2*time.Hour:
		return fmt.Sprintf("about %d min", int64(duration.Minutes()+0.5))
	default:
		return fmt.Sprintf("about %.1f h", duration.Hours())
	}
}

// What the statistics say the export would do.
type ContractLegacyExportEstimate struct {
	// the legacy as it stands
	LegacyBytes int64
	LegacyRows  int64
	// rows captured from the legacy and merged from the weeks' leaves, and the
	// bytes the staged leaves take
	CaptureRows int64
	MergeRows   int64
	StageBytes  int64
	WalBytes    int64
	// contracts the keep rules name, by their statistics
	KeepBelow   int64
	KeepRecent  int64
	KeepPayment int64
	// the time of each step
	PrepareTime time.Duration
	CaptureTime time.Duration
	CheckTime   time.Duration
	VerifyTime  time.Duration
	// the bytes the drops return: the legacy, and the weeks' leaves the staged
	// ones replace
	ReturnBytes int64
}

func (self *contractLegacyExportPlan) estimate() (estimate ContractLegacyExportEstimate) {
	settings := self.settings
	pkeyBytes := int64(0)
	for _, table := range self.inputs.Tables {
		estimate.LegacyBytes += table.totalBytes()
		for _, index := range table.Indexes {
			if index.Primary {
				pkeyBytes += index.Bytes
			}
		}
	}
	estimate.LegacyRows = self.inputs.contractRows()
	estimate.ReturnBytes = estimate.LegacyBytes
	estimate.CaptureRows, estimate.MergeRows, estimate.StageBytes = self.stageSize()
	for _, leaf := range self.leaves {
		estimate.ReturnBytes += leaf.HeapBytes + leaf.IndexBytes
		if scan := contractLegacyExportScanTime(leaf.HeapBytes); estimate.PrepareTime < scan {
			estimate.PrepareTime = scan
		}
	}
	rows := estimate.CaptureRows + estimate.MergeRows
	estimate.WalBytes = rows * contractLegacyExportWalPerRow
	estimate.PrepareTime += contractLegacyExportScanTime(self.inputs.Archive.DefaultBytes)
	estimate.CaptureTime = time.Duration(float64(rows) / settings.MaxRowsPerSecond * float64(time.Second))
	estimate.CheckTime = contractLegacyExportScanTime(estimate.StageBytes)
	contract := self.inputs.table("transfer_contract")
	estimate.VerifyTime = contractLegacyExportScanTime(contract.HeapBytes+estimate.StageBytes) + contractLegacyExportScanTime(pkeyBytes)
	if bounds := self.inputs.Statistics.bounds; 0 < len(bounds) {
		estimate.KeepBelow = max(0, self.inputs.mintRows(bounds[0].Add(-time.Second), settings.FromWeek))
		estimate.KeepRecent = max(0, self.inputs.mintRows(self.keepCloseTime, self.inputs.cutoverTime))
		if self.keepMintId != (Id{}) {
			estimate.KeepRecent = max(estimate.KeepRecent, self.inputs.mintRows(ContractIdTime(self.keepMintId), self.inputs.cutoverTime))
		}
	}
	if sweep := self.inputs.table("transfer_escrow_sweep"); sweep != nil && 0 <= self.inputs.Statistics.PaymentNullFraction {
		estimate.KeepPayment = int64((1 - self.inputs.Statistics.PaymentNullFraction) * float64(max(0, sweep.LiveRows)))
	}
	return
}

// The plan's text. Refusals are printed, never hidden: a plan that would refuse
// says why and still shows what it would do.
func ContractLegacyExportPlanText(settings *ContractLegacyExportSettings, inputs *ContractLegacyExportInputs) (lines []string) {
	print := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	print("legacy export plan of %s (PostgreSQL %s), from the catalog and its statistics; nothing was read or locked but the catalog", inputs.Now, inputs.ServerVersion)
	if err := settings.Validate(); err != nil {
		print("REFUSES: %s", err)
		return
	}
	for _, problem := range inputs.shapeProblems(settings.FromWeek) {
		print("REFUSES: %s", problem)
	}
	if problem := inputs.statisticsProblem(); problem != "" {
		print("REFUSES: %s", problem)
	}
	if inputs.cutover == (Id{}) {
		return
	}
	plan := &contractLegacyExportPlan{settings: settings, inputs: inputs, from: ContractIdFloor(settings.FromWeek)}
	if plan.leaves, _ = inputs.weeks(settings.FromWeek); len(plan.leaves) == 0 {
		return
	}
	var problem string
	if plan.keepCloseTime, plan.keepMintId, problem = inputs.keepFloors(settings); problem != "" {
		print("REFUSES: the SN floor: %s", problem)
	}
	estimate := plan.estimate()

	print("legacy partition: contracts minted before %s; %d contracts by the statistics in %s over six leaves", inputs.cutoverTime.Format(time.RFC3339), estimate.LegacyRows, contractLegacyExportGib(estimate.LegacyBytes))
	for _, table := range inputs.Tables {
		print("  leaf %-30s %9s heap, %9s indexes, %13d live rows, %9d dead, transaction id age %d", table.Leaf, contractLegacyExportGib(table.HeapBytes+table.ToastBytes), contractLegacyExportGib(table.IndexBytes), table.LiveRows, table.DeadRows, table.XidAge)
		if settings.XidAgeMax <= table.XidAge {
			print("  WAITS: %s is %d transaction ids old, past %d: the swap leaves it to its vacuum", table.Leaf, table.XidAge, settings.XidAgeMax)
		}
	}
	bounds := inputs.Statistics.bounds
	if 1 < len(bounds) {
		print("minted: from %s to %s by the last ANALYZE, about %d a bucket", bounds[0].Format(time.DateTime), bounds[len(bounds)-1].Format(time.DateTime), estimate.LegacyRows/int64(len(bounds)-1))
		for day := settings.FromWeek; day.Before(inputs.cutoverTime); day = day.Add(24 * time.Hour) {
			print("  %s about %d", day.Format(time.DateOnly), inputs.mintRows(day, day.Add(24*time.Hour)))
		}
	}
	_, earliest, _ := inputs.snAmendedFloor(settings.SnAmendedFromEpoch, settings.SnMargin)
	for _, epoch := range inputs.Epochs {
		if !epoch.Recorded || epoch.Latest {
			print("SN epoch %d is not recorded: its window opens %s; amended %t", epoch.Epoch, epoch.windowStart.Format(time.RFC3339), settings.SnAmendedFromEpoch <= epoch.Epoch)
		}
	}
	print("SN: the earliest window not recorded opens %s; contracts closed at or after %s stay live", earliest.Format(time.RFC3339), plan.keepCloseTime.Format(time.RFC3339))
	if plan.keepMintId != (Id{}) {
		print("horizon: contracts minted at or after %s stay (owner decision F4 not taken)", ContractIdTime(plan.keepMintId).Format(time.RFC3339))
	} else {
		inside := inputs.mintRows(inputs.now.Add(-settings.Horizon), inputs.cutoverTime)
		print("horizon: about %d contracts minted inside the %s horizon go too (owner decision F4)", inside, settings.Horizon)
	}
	keep := func(name string, count int64, waits string) {
		switch {
		case settings.MaxKeepContracts < count && waits != "":
			print("WAITS (by the statistics): about %d contracts %s: %s", count, name, waits)
		case settings.MaxKeepContracts < count:
			print("REFUSES (by the statistics): about %d contracts to keep %s, past the bound of %d", count, name, settings.MaxKeepContracts)
		default:
			print("keep %s: about %d contracts", name, count)
		}
	}
	keep(fmt.Sprintf("minted before the first week %s", settings.FromWeek.Format(time.DateOnly)), estimate.KeepBelow,
		fmt.Sprintf("live below the first week, past the keep step's bound of %d until the reaper has deleted them; prepare and capture go on", settings.MaxKeepContracts))
	keep("closed or minted too recently", estimate.KeepRecent, "")
	print("paid sweeps: about %d of %g payments; kept only while their payment holds them (settled, discharged and unreviewed ones go)", estimate.KeepPayment, inputs.Statistics.PaymentDistinct)
	for _, leaf := range plan.leaves {
		lower, upper := plan.captureRange(leaf)
		print("week %s: about %d contracts to capture, %d rows there already (%s), %d exports recorded", leaf.Leaf, max(0, inputs.mintRows(ContractIdTime(lower), ContractIdTime(upper))), leaf.LiveRows, contractLegacyExportGib(leaf.HeapBytes+leaf.IndexBytes), leaf.Exports)
		if settings.MaxOfficialBytes < leaf.HeapBytes {
			print("REFUSES: %s holds %s: its bound check's scan would pass %s", leaf.Leaf, contractLegacyExportGib(leaf.HeapBytes), settings.StatementTimeout)
		}
	}
	print("space: the staged leaves take about %s (%d rows at %d bytes), and %s must stay free after them: start with at least %s free; about %s of WAL; the drops return %s, net %s", contractLegacyExportGib(estimate.StageBytes), estimate.CaptureRows+estimate.MergeRows, settings.BytesPerRow, contractLegacyExportGib(settings.FloorBytes), contractLegacyExportGib(estimate.StageBytes+settings.FloorBytes), contractLegacyExportGib(estimate.WalBytes), contractLegacyExportGib(estimate.ReturnBytes), contractLegacyExportGib(estimate.ReturnBytes-estimate.StageBytes))
	print("activity: %d replicas, %d base backups, %d prepared transactions, the oldest database %d transaction ids, the oldest client transaction %.0f s", inputs.Activity.Replicas, inputs.Activity.BaseBackups, inputs.Activity.Prepared, inputs.Activity.DbXidAge, inputs.Activity.OldestClient)
	for _, vacuum := range inputs.Activity.Vacuums {
		print("  vacuum of %s: %s%s", vacuum.Relation, vacuum.Phase, map[bool]string{true: " (anti-wraparound)"}[vacuum.Wraparound])
	}
	for _, build := range inputs.Activity.IndexBuilds {
		print("  index build: %s", build)
	}

	step := func(name string, duration time.Duration, format string, args ...any) {
		print("")
		print("== %s: %s; %s", name, contractLegacyExportDuration(duration), fmt.Sprintf(format, args...))
	}
	statements := func(locks string, duration time.Duration, texts ...string) {
		for _, text := range texts {
			for _, part := range strings.Split(strings.TrimSpace(text), ";\n") {
				print("  [%s; %s]", locks, contractLegacyExportDuration(duration))
				print("  %s;", strings.Join(strings.Fields(part), " "))
			}
		}
	}

	step("1 prepare", estimate.PrepareTime, "every statement under %s, every exclusive request waits at most %s and is tried again", settings.StatementTimeout, settings.LockTimeout)
	statements("new relations only", 0, plan.stateSql()...)
	for _, leaf := range plan.leaves {
		statements("new relations only; ACCESS SHARE on "+leaf.Leaf, 0, plan.stageSql(leaf)...)
		statements("SHARE ROW EXCLUSIVE on "+leaf.Leaf+", catalog only", 0, plan.leafLogSql(leaf)...)
		add, validate := plan.leafBoundSql(leaf)
		statements("ACCESS EXCLUSIVE on "+leaf.Leaf+", catalog only", 0, add)
		statements("SHARE UPDATE EXCLUSIVE on "+leaf.Leaf+", a scan of "+contractLegacyExportGib(leaf.HeapBytes), contractLegacyExportScanTime(leaf.HeapBytes), validate)
	}
	add, validate := plan.defaultBoundSql()
	statements("ACCESS EXCLUSIVE on "+inputs.Archive.DefaultLeaf+", catalog only", 0, add)
	statements("SHARE UPDATE EXCLUSIVE on "+inputs.Archive.DefaultLeaf+", a scan of "+contractLegacyExportGib(inputs.Archive.DefaultBytes), contractLegacyExportScanTime(inputs.Archive.DefaultBytes), validate)
	for _, rule := range plan.keepRules() {
		statements("ACCESS SHARE, read only, the rule "+rule.name, 0, contractLegacyExportInline(rule.sql, rule.args))
	}

	step("2 capture", estimate.CaptureTime, "about %d rows at %g a second, batches of at most %d rows (adapted to %s), each its own transaction", estimate.CaptureRows+estimate.MergeRows, settings.MaxRowsPerSecond, settings.BatchRows, settings.TargetBatchDuration)
	for _, source := range []string{contractLegacyExportSourceLegacy, contractLegacyExportSourceArchive} {
		for _, leaf := range plan.leaves {
			lower, upper := plan.batchRange(source, leaf)
			statements("ACCESS SHARE, read only, the key alone", 0, contractLegacyExportInline(contractLegacyExportBatchEndSql(plan.batchRelation(source, leaf)), []any{lower, upper, settings.BatchRows}))
			statements("ACCESS SHARE on the source, ROW EXCLUSIVE on the staged leaf", settings.TargetBatchDuration, contractLegacyExportInline(plan.batchSql(source, leaf), []any{lower, upper}))
		}
	}
	for _, leaf := range plan.leaves {
		statements("ROW EXCLUSIVE on the log and the staged leaf, ACCESS SHARE on "+leaf.Leaf, 0, contractLegacyExportInline(plan.logSql(leaf), nil))
	}

	step("3 keep", 0, "the payment log, the selection again, the kept contracts out of the staged leaves, the kept leaves built")
	statements("new relations only", 0, contractLegacyExportPaymentLogStateSql)
	for _, trigger := range plan.paymentLogTriggers() {
		statements("SHARE ROW EXCLUSIVE on "+trigger.relation+", catalog only; removed after the swap (account_payment) or with the old leaf", 0, trigger.statements...)
	}
	for _, leaf := range plan.leaves {
		statements("ROW EXCLUSIVE on the staged leaf, ACCESS SHARE on transfer_contract_legacy", 0, contractLegacyExportInline(plan.keepRemoveSql(leaf), nil))
	}
	for i := range inputs.Tables {
		table := &inputs.Tables[i]
		statements("new relations only; ACCESS SHARE on "+table.Leaf, 0, plan.keepTableSql(table)...)
		statements("ACCESS SHARE on "+table.Leaf+", by key", 0, contractLegacyExportInline(plan.keepCopySql(table), []any{"{<a batch of contract ids>}"}))
		statements("new relations only", 0, plan.keepChecksSql(table)...)
	}

	step("4 check", estimate.CheckTime, "the staged leaves read whole in windows (ACCESS SHARE), each attach rehearsed on an empty clone and rolled back, the checks under the locks measured (at most %s)", settings.MaxLockedCheck)

	step("5 swap", settings.SwapLockTimeout+settings.SwapWorkTimeout, "one transaction: at most %s of wait for its locks and %s of work under them, after the snapshots from before the last copy have ended", settings.SwapLockTimeout, settings.SwapWorkTimeout)
	statements("ACCESS EXCLUSIVE on every relation named", settings.SwapLockTimeout, plan.lockSql(contractLegacyExportSchema, ""))
	print("  [before the first attempt; the rules payment and payment_missing in full, outside the locks: none but the kept]")
	for _, rule := range plan.keepRules() {
		if !rule.beforeLocks {
			print("  [under the locks; the rule %s again: none but the kept]", rule.name)
		}
	}
	print("  [under the locks; the payment rules for what the payment log holds since their full read: none but the kept]")
	statements("under the locks, by key", 0, contractLegacyExportInline(plan.paymentLoggedSql(), []any{"{<the payment discharge time>}", "{<the snapshot before the full read>}"}))
	statements("under the locks, catalog only", 0, plan.swapSql()...)

	step("5u undo of the swap", settings.SwapLockTimeout+settings.SwapWorkTimeout, "the same locks in reverse, until the first drop; the kept contracts' changes and the rows archived since are carried back")
	statements("under the locks, catalog only", 0, plan.thawSql()...)
	for i := range inputs.Tables {
		remove, add := plan.carryBackSql(&inputs.Tables[i])
		statements("under the locks, by key", 0, contractLegacyExportInline(remove, nil), contractLegacyExportInline(add, nil))
	}
	for _, leaf := range plan.leaves {
		statements("under the locks, by key", 0, contractLegacyExportInline(plan.carryArchiveSql(leaf), nil))
	}
	statements("under the locks, catalog only", 0, plan.undoSql()...)

	step("6 verify", estimate.VerifyTime, "over the detached leaves, which nothing writes, in windows of at most %s of mint time grown to their speed (ACCESS SHARE)", settings.VerifyWindow)
	statements("ACCESS SHARE", settings.StatementTimeout/4, plan.verifySql()...)

	step("7 drop", 0, "one detached table at a time, each with the owner's go, its name and its verified row count typed; after the first no undo is left")
	for _, name := range plan.detachedNames() {
		bytes := int64(0)
		for _, table := range inputs.Tables {
			if name == contractLegacyExportOldName(table.Leaf) {
				bytes = table.totalBytes()
			}
		}
		for _, leaf := range plan.leaves {
			if name == contractLegacyExportOldName(leaf.Leaf) {
				bytes = leaf.HeapBytes + leaf.IndexBytes
			}
		}
		statements("ACCESS EXCLUSIVE on a detached table, "+contractLegacyExportGib(bytes)+" unlinked after the commit", 0, "DROP TABLE "+name)
	}

	step("8 finish", 0, "the tool's triggers, checks and schemas (the undo before the swap runs the same statements and drops the staged leaves)")
	live, work := plan.abortSql()
	for _, statement := range live {
		statements("ACCESS EXCLUSIVE on "+statement.relation+", catalog only", 0, statement.statement)
	}
	statements("the tool's own relations", 0, work...)
	return
}

// The plan over the database the maintenance pool reaches, read only.
func PlanContractLegacyExport(ctx context.Context, settings *ContractLegacyExportSettings) ([]string, error) {
	inputs, err := ReadContractLegacyExportInputs(ctx)
	if err != nil {
		return nil, err
	}
	return ContractLegacyExportPlanText(settings, inputs), nil
}

// The plan's estimate, for a caller that reports it.
func EstimateContractLegacyExport(settings *ContractLegacyExportSettings, inputs *ContractLegacyExportInputs) (ContractLegacyExportEstimate, error) {
	plan, err := newContractLegacyExportPlan("plan", settings, inputs)
	if err != nil {
		return ContractLegacyExportEstimate{}, err
	}
	return plan.estimate(), nil
}
