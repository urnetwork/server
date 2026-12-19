// The contract origin unlink, a pass beside the contract horizon reaper
// (owner, 2026-12-16, for the wording "No traffic logs"). A contract names the
// client and network that originated its traffic (the usage origin: the
// source of an ordinary contract, the destination of a companion), the
// network that paid for it, and the balance its escrow drew on. Settlement,
// the subnet epochs and the payout keep rules need those only for a bounded
// time after the contract closes. After that, this pass removes them and
// keeps what the providers' records need: the provider's client and network,
// the bytes, the times and the usage snapshot. The reaper still deletes the
// whole contract at its horizon, so this matters for every day a contract is
// kept past the window, by a horizon longer than the window or by a keep rule.
//
// The window. A contract's origin is removed once every one of these holds:
//   - it is resolved (outcome IS NOT NULL). The usage guard makes a set
//     outcome and close time immutable, so it is closed and no dispute can
//     open on it again;
//   - its id time and its close time are both older than Age, 14 days by
//     default and never less (ContractOriginUnlinkFloor);
//   - it closed before the SN epochs' floor (server.SnEpochCloseFloorSql): a
//     week before the window of the earliest epoch an epoch build can still
//     read. The amended epoch reads the live row's usage origin network and
//     payer until its epoch is recorded (stEpochAmendedUsageSql), and refuses
//     an unlinked one (stEpochUnlinkedOriginError). While epochs are recorded
//     on time (about 9 days after their window opens) this floor is 9 to 16
//     days before now, so the unlink comes 14 to 16 days after the close; an
//     epoch recorded late holds it back as long as the epoch is late;
//   - every check that keeps a contract past the reaper's horizon passes
//     (contractHorizonHoldSql): every escrow settled, every sweep discharged
//     by its payment or unpaid, no unpaid sweep in the window of an operator
//     block still to be awarded, no payment under attribution review;
//   - it has no legacy sweep (provider_payouts NULL), whose payout
//     attribution reads the contract's endpoints (contractProviderPayoutRowsSql);
//     no legacy settlement intent, whose settlement reads them; and no
//     payment plan row, which names the sweep's balance.
//
// The unlink, in one short transaction per batch:
//   - the origin party's client and network ids become the zero id, and the
//     other party's too when both are of one network (a network's own
//     devices); payer_network_id becomes the zero id where it is set. The
//     zero id is never a client or network, so every reader that joins or
//     compares a party finds no match, and every reader that scans a party
//     into an id still reads a value: no column changes type and no running
//     release reads a NULL it does not expect;
//   - the contract's settled escrows are deleted (each names the paying
//     balance); nothing reads a settled escrow after settlement but the
//     reaper's own settled check, which an absent escrow passes;
//   - the balance id of each unpaid sweep becomes a new random id. The sweep
//     keeps its provider network, bytes, payouts and time, which the provider
//     stats and the operator block points read; nothing reads an unpaid
//     sweep's balance. A paid sweep keeps its balance: its payment plan and
//     payment name it. Payments ended with the USDC payouts (2026-11-13), so
//     only contracts from before then have one.
//
// A contract that is not yet final when the pass reads it keeps its origin
// until the reaper deletes it: the pass never starts over, so its cost is one
// read and one update of each contract. The counts of what it kept and why
// go to the run's log line.
//
// What the unlink does not reach: the provider stats' distinct clients count
// only contracts younger than the window (an unlinked contract has no origin
// to count), and the close evidence keeps its own 7 days
// (server.CloseEvidenceRetentionWindow).
//
// The runtime control, the Redis hash `{contract_origin_unlink}control`, turns
// the pass on, off or to a dry run, sets its rate and lengthens its window,
// read before every batch. A run that cannot read the control stops, as if the
// mode were off. The mode is off until an operator sets it, as the reaper's is.
package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The shortest window the unlink applies, whatever its settings or control
// say: the reaper's floor, 14 days. Past the operator block awards (at most
// about 10.5 days, ClientReliabilityRetention), the prober shards' eight
// generations, the close evidence's 7 days and a weekly epoch's first build
// (about 9 days after its window opened). The SN floor (above) binds past it.
const ContractOriginUnlinkFloor = ContractHorizonFloor

// Code settings, which bound the runtime control.
type ContractOriginUnlinkSettings struct {
	// False forces the mode off, whatever the control says.
	Enable bool
	// The mode while the control sets none.
	DefaultMode ContractHorizonMode
	// How long past its creation and its close a contract keeps its origin
	// while the control sets no age. Below ContractOriginUnlinkFloor counts as
	// the floor.
	Age time.Duration
	// The longest age the control can set.
	MaxAge time.Duration
	// How far past the window a contract's mint time must be before the pass
	// reads it, as the reaper's CloseSettleTime: a contract that lives no
	// longer than this has closed before the window when the pass reads it.
	CloseSettleTime time.Duration
	// Contracts read per batch transaction, at most.
	BatchSize int
	// Contracts read per second while the control sets no rate.
	DefaultMaxRowsPerSecond float64
	// The control's rate never exceeds this.
	MaxRowsPerSecond float64
	// Wall clock for one run, pacing included. Well under TaskMaxTime.
	RunBudget time.Duration
	// Bounds each statement of a batch.
	StatementTimeout time.Duration
	// Bounds each lock wait of a batch. The contract and sweep locks skip
	// locked rows.
	LockTimeout time.Duration
	// Bounds the control read.
	ControlTimeout time.Duration
	// Gap between runs while the pass has work left.
	ResumeInterval time.Duration
	// Gap after a run that reached the window, or found the pass off.
	IdleInterval time.Duration
	// The task's claim bound.
	TaskMaxTime time.Duration
}

func DefaultContractOriginUnlinkSettings() *ContractOriginUnlinkSettings {
	return &ContractOriginUnlinkSettings{
		Enable:      true,
		DefaultMode: ContractHorizonModeOff,
		Age:         ContractOriginUnlinkFloor,
		// the reaper's longest horizon: past it no contract is left to unlink
		MaxAge:          server.ContractRetention,
		CloseSettleTime: 2 * DefaultContractExpiration,
		BatchSize:       2000,
		// about 17M contracts a day, the reaper's cautious start
		DefaultMaxRowsPerSecond: 200,
		// each contract read is at most one update and one escrow delete,
		// about the work of the reaper's delete of it
		MaxRowsPerSecond: 5000,
		RunBudget:        10 * time.Minute,
		StatementTimeout: 30 * time.Second,
		LockTimeout:      2 * time.Second,
		ControlTimeout:   2 * time.Second,
		ResumeInterval:   15 * time.Second,
		IdleInterval:     5 * time.Minute,
		TaskMaxTime:      30 * time.Minute,
	}
}

// The code's age: never below the floor.
func (self *ContractOriginUnlinkSettings) age() time.Duration {
	return max(self.Age, ContractOriginUnlinkFloor)
}

// The control hash. A singleton key on its own slot.
const contractOriginUnlinkControlKey = "{contract_origin_unlink}control"

// The control's fields, all optional:
//   - `mode`: off, dry_run or on;
//   - `maxRowsPerSecond`: contracts read per second, at most the code's;
//     zero is off;
//   - `ageDays`: the window in whole days, between ContractOriginUnlinkFloor
//     (14) and the code's MaxAge (91); a value past either end counts as that
//     end.
//
// A field that does not parse narrows as far as it can: mode off, rate zero
// (which is off), the longest age.
const (
	ContractOriginUnlinkControlFieldMode             = "mode"
	ContractOriginUnlinkControlFieldMaxRowsPerSecond = "maxRowsPerSecond"
	ContractOriginUnlinkControlFieldAgeDays          = "ageDays"
)

// The effective control: the code settings as the Redis control narrowed them.
type ContractOriginUnlinkControl struct {
	Mode             ContractHorizonMode
	MaxRowsPerSecond float64
	// How long past its creation and its close a contract keeps its origin.
	Age time.Duration
}

// The control the fields narrow the settings to. Pure: fields is the control
// hash as read, empty when the key is absent.
func NarrowContractOriginUnlinkControl(fields map[string]string, settings *ContractOriginUnlinkSettings) *ContractOriginUnlinkControl {
	maxAge := max(settings.MaxAge, settings.age())
	control := &ContractOriginUnlinkControl{
		Mode:             settings.DefaultMode,
		MaxRowsPerSecond: min(settings.DefaultMaxRowsPerSecond, settings.MaxRowsPerSecond),
		Age:              min(settings.age(), maxAge),
	}
	if value, ok := fields[ContractOriginUnlinkControlFieldMode]; ok {
		// a value that does not parse is off
		control.Mode, _ = ParseContractHorizonMode(value)
	}
	if value, ok := fields[ContractOriginUnlinkControlFieldMaxRowsPerSecond]; ok {
		rate, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err == nil && !math.IsNaN(rate) {
			control.MaxRowsPerSecond = min(settings.MaxRowsPerSecond, rate)
		} else {
			control.MaxRowsPerSecond = 0
		}
	}
	if value, ok := fields[ContractOriginUnlinkControlFieldAgeDays]; ok {
		// a value that does not parse keeps the longest age, the narrowest
		if days, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			control.Age = contractOriginUnlinkAgeFromDays(days, maxAge)
		} else {
			control.Age = maxAge
		}
	}
	if !settings.Enable || !(0 < control.MaxRowsPerSecond) {
		control.Mode = ContractHorizonModeOff
	}
	return control
}

// days as an age between the floor and ceiling. Clamped while still in days,
// so that no count of days overflows into a short duration. Pure.
func contractOriginUnlinkAgeFromDays(days int64, ceiling time.Duration) time.Duration {
	const day = 24 * time.Hour
	switch {
	case days <= int64(ContractOriginUnlinkFloor/day):
		return ContractOriginUnlinkFloor
	case int64(ceiling/day) < days:
		return ceiling
	default:
		return time.Duration(days) * day
	}
}

// Reads the control and narrows the settings with it. One bounded Redis read,
// never retried. On an error the caller acts as if the mode were off.
func GetContractOriginUnlinkControl(ctx context.Context, settings *ContractOriginUnlinkSettings) (*ContractOriginUnlinkControl, error) {
	fields, err := GetContractOriginUnlinkControlFields(ctx, settings)
	if err != nil {
		return nil, err
	}
	return NarrowContractOriginUnlinkControl(fields, settings), nil
}

// Reads the control hash as stored, empty when the key is absent. One bounded
// Redis read, never retried. For GetContractOriginUnlinkControl and operator
// tools, which print the stored fields beside the effective control.
func GetContractOriginUnlinkControlFields(ctx context.Context, settings *ContractOriginUnlinkSettings) (map[string]string, error) {
	readCtx, cancel := context.WithTimeout(ctx, settings.ControlTimeout)
	defer cancel()
	var fields map[string]string
	err := server.RedisWithDeadline(readCtx, func(r server.RedisClient) error {
		var err error
		fields, err = r.HGetAll(readCtx, contractOriginUnlinkControlKey).Result()
		return err
	}, server.OptRedisNoPreflight())
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// Sets control fields, keeping the others. For operator tools and tests.
// ctx must carry a deadline.
func SetContractOriginUnlinkControl(ctx context.Context, fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	values := make([]any, 0, 2*len(fields))
	for field, value := range fields {
		values = append(values, field, value)
	}
	return server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		return r.HSet(ctx, contractOriginUnlinkControlKey, values...).Err()
	}, server.OptRedisNoPreflight())
}

// Deletes the control, so the code settings apply. ctx must carry a deadline.
func RemoveContractOriginUnlinkControl(ctx context.Context) error {
	return server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		return r.Del(ctx, contractOriginUnlinkControlKey).Err()
	}, server.OptRedisNoPreflight())
}

// Where the pass resumes. It round trips through the task args. The pass
// walks the primary key forward and never starts over.
type ContractOriginUnlinkCursor struct {
	// The last contract id the pass committed past. The zero id starts at the
	// oldest contract.
	ContractId server.Id `json:"contract_id,omitzero"`
}

// Why a contract the pass read keeps its origin for now. Besides the reaper's
// keep reasons (contractHorizonProtectedReasons).
const (
	// already unlinked
	contractOriginUnlinkKeptUnlinked = "unlinked"
	// a legacy sweep, legacy settlement intent or payment plan row reads it
	contractOriginUnlinkKeptLegacy = "legacy"
)

// One run's figures, for its log line and tests.
type ContractOriginUnlinkReport struct {
	Mode ContractHorizonMode
	// Contracts closed before this keep no origin once the pass reads them:
	// the earlier of the age's time and the SN floor.
	WindowTime time.Time
	Batches    int
	Scanned    int64
	Unlinked   int64
	// settled escrows deleted
	EscrowsDeleted int64
	// unpaid sweeps given a random balance id
	SweepsRekeyed int64
	Kept          map[string]int64
	// the pass read up to its window
	CaughtUp bool
	Stop     string
}

// The run stopped because the pass reached its window, found the mode off, or
// only dry ran: the next run waits the idle interval.
func (self *ContractOriginUnlinkReport) Idle() bool {
	return self.CaughtUp || self.Mode != ContractHorizonModeOn
}

const (
	contractOriginUnlinkStopCaughtUp = "caught_up"
	contractOriginUnlinkStopBudget   = "budget"
	contractOriginUnlinkStopOff      = "off"
	contractOriginUnlinkStopCanceled = "canceled"
	contractOriginUnlinkStopError    = "error"
)

// The window's contracts not yet unlinked and their checks, as the reaper's
// scan: resolved, closed before the window time and still naming an origin.
// In on mode the candidates are locked, skipping any another transaction
// holds. $1 the window ids, $2 the window time.
const contractOriginUnlinkScanSqlFormat = `
	WITH scanned AS MATERIALIZED (
		SELECT contract_id, outcome, close_time,
			(CASE WHEN coalesce(usage_origin_is_source, companion_contract_id IS NULL)
				THEN source_id ELSE destination_id END) = '00000000-0000-0000-0000-000000000000'::uuid AS unlinked
		FROM transfer_contract
		WHERE contract_id = ANY($1::uuid[])
	), candidate AS MATERIALIZED (
		SELECT contract_id
		FROM scanned
		WHERE outcome IS NOT NULL AND close_time < $2 AND NOT unlinked
	)%s
	SELECT
		(SELECT count(*) FROM scanned WHERE outcome IS NULL),
		(SELECT count(*) FROM scanned WHERE outcome IS NOT NULL AND (close_time IS NULL OR $2 <= close_time) AND NOT unlinked),
		(SELECT count(*) FROM scanned WHERE unlinked),
		(SELECT count(*) FROM candidate),
		ARRAY(SELECT contract_id FROM %s ORDER BY contract_id)
`

const contractOriginUnlinkLockSql = `, locked AS MATERIALIZED (
		SELECT transfer_contract.contract_id
		FROM transfer_contract
		WHERE transfer_contract.contract_id = ANY(ARRAY(SELECT contract_id FROM candidate))
			AND transfer_contract.outcome IS NOT NULL
			AND transfer_contract.close_time < $2
		FOR UPDATE OF transfer_contract SKIP LOCKED
	)`

var contractOriginUnlinkScanSql = fmt.Sprintf(contractOriginUnlinkScanSqlFormat, "", "candidate")

var contractOriginUnlinkScanLockSql = fmt.Sprintf(contractOriginUnlinkScanSqlFormat, contractOriginUnlinkLockSql, "locked")

// The candidates whose endpoints or balance a legacy reader still needs: a
// sweep without provider payouts (legacy payout attribution reads the
// contract's endpoints), a legacy settlement intent (its settlement reads
// them) or a payment plan row (it names the sweep's balance). Each table's
// key leads with the contract id. $1 the candidate ids.
const contractOriginUnlinkLegacySql = `
	SELECT ARRAY(
		SELECT candidate.contract_id
		FROM unnest($1::uuid[]) AS candidate(contract_id)
		WHERE
			EXISTS (SELECT 1 FROM transfer_escrow_sweep AS sweep
				WHERE sweep.contract_id = candidate.contract_id AND sweep.provider_payouts IS NULL) OR
			EXISTS (SELECT 1 FROM legacy_settlement_intent AS intent
				WHERE intent.contract_id = candidate.contract_id) OR
			EXISTS (SELECT 1 FROM payment_plan_sweep AS plan
				WHERE plan.contract_id = candidate.contract_id)
		ORDER BY candidate.contract_id
	)
`

// Removes the eligible contracts' origin and payer, deletes their settled
// escrows and gives their unpaid sweeps a random balance id. Every expression
// of the contract update reads the row as it was. $1 the eligible ids.
const contractOriginUnlinkSql = `
	WITH unlinked AS (
		UPDATE transfer_contract SET
			source_network_id = CASE
				WHEN coalesce(usage_origin_is_source, companion_contract_id IS NULL) OR source_network_id = destination_network_id
				THEN '00000000-0000-0000-0000-000000000000'::uuid ELSE source_network_id END,
			source_id = CASE
				WHEN coalesce(usage_origin_is_source, companion_contract_id IS NULL) OR source_network_id = destination_network_id
				THEN '00000000-0000-0000-0000-000000000000'::uuid ELSE source_id END,
			destination_network_id = CASE
				WHEN NOT coalesce(usage_origin_is_source, companion_contract_id IS NULL) OR source_network_id = destination_network_id
				THEN '00000000-0000-0000-0000-000000000000'::uuid ELSE destination_network_id END,
			destination_id = CASE
				WHEN NOT coalesce(usage_origin_is_source, companion_contract_id IS NULL) OR source_network_id = destination_network_id
				THEN '00000000-0000-0000-0000-000000000000'::uuid ELSE destination_id END,
			payer_network_id = CASE
				WHEN payer_network_id IS NULL THEN NULL
				ELSE '00000000-0000-0000-0000-000000000000'::uuid END
		WHERE contract_id = ANY($1::uuid[])
		RETURNING 1
	), deleted_escrow AS (
		DELETE FROM transfer_escrow
		WHERE contract_id = ANY($1::uuid[]) AND settled
		RETURNING 1
	), rekeyed_sweep AS (
		UPDATE transfer_escrow_sweep SET balance_id = gen_random_uuid()
		WHERE contract_id = ANY($1::uuid[]) AND payment_id IS NULL
		RETURNING 1
	)
	SELECT
		(SELECT count(*) FROM unlinked),
		(SELECT count(*) FROM deleted_escrow),
		(SELECT count(*) FROM rekeyed_sweep)
`

var errContractOriginUnlinkChanged = errors.New("contract origin unlink updated a different number of contracts than it locked")

// One batch's reads and writes.
type contractOriginUnlinkBatch struct {
	scanned        int64
	lastId         server.Id
	eligibleIds    []server.Id
	kept           map[string]int64
	unlinked       int64
	escrowsDeleted int64
	sweepsRekeyed  int64
}

// One run's clock and window.
type contractOriginUnlinker struct {
	settings   *ContractOriginUnlinkSettings
	now        time.Time
	snFloor    *time.Time
	windowTime time.Time
	// a batch reads only ids below this: the floor of the window less
	// CloseSettleTime
	windowId                server.Id
	blockPointsWindowStarts []time.Time
	blockPointsWindowEnds   []time.Time
	paymentDischargeTime    time.Time
}

// The window for age: the earlier of now less age and the SN floor. A floor
// at -infinity, an epoch whose window cannot be placed, reads as the zero
// time, so the pass reads nothing. Pure.
func contractOriginUnlinkWindowTime(now time.Time, age time.Duration, snFloor *time.Time) time.Time {
	windowTime := now.Add(-age)
	if snFloor != nil && snFloor.Before(windowTime) {
		windowTime = *snFloor
	}
	return windowTime
}

func (self *contractOriginUnlinker) setAge(age time.Duration) {
	self.windowTime = contractOriginUnlinkWindowTime(self.now, age, self.snFloor)
	if self.windowTime.IsZero() || self.windowTime.Before(time.UnixMilli(0)) {
		self.windowId = server.Id{}
		return
	}
	self.windowId = server.ContractIdFloor(self.windowTime.Add(-self.settings.CloseSettleTime))
}

// Reads the SN epochs' floor: nil when the database holds no epoch, the zero
// time when an epoch's window cannot be placed (-infinity). The contract
// horizon reaper reads it too (readContractHorizonSnFloor).
func readSnEpochCloseFloor(ctx context.Context) (snFloor *time.Time, returnErr error) {
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		var infinite bool
		var floor *time.Time
		returnErr = conn.QueryRow(ctx, `
			WITH sn AS (SELECT (`+server.SnEpochCloseFloorSql()+`) AS floor)
			SELECT coalesce(floor = '-infinity'::timestamp, false), CASE WHEN isfinite(floor) THEN floor END FROM sn
		`).Scan(&infinite, &floor)
		if returnErr != nil {
			return
		}
		if infinite {
			zero := time.Time{}
			snFloor = &zero
		} else if floor != nil {
			utc := floor.UTC()
			snFloor = &utc
		}
	})
	return
}

// One run: batches from cursor toward the window of now, paced to the
// control's rate, until the pass reaches the window, or the budget, the mode
// or ctx stops it. next is where the following run resumes, also when err is
// set: every batch before the failed one committed. A dry run reads and never
// moves the cursor.
func UnlinkContractOrigins(
	ctx context.Context,
	now time.Time,
	cursor ContractOriginUnlinkCursor,
	settings *ContractOriginUnlinkSettings,
) (report *ContractOriginUnlinkReport, next ContractOriginUnlinkCursor, returnErr error) {
	next = cursor
	report = &ContractOriginUnlinkReport{Kept: map[string]int64{}}
	defer func() {
		glog.Infof(
			"[contract_origin_unlink]mode=%s window=%s batches=%d scanned=%d unlinked=%d escrows_deleted=%d sweeps_rekeyed=%d kept=%v caught_up=%t stop=%s\n",
			report.Mode,
			report.WindowTime.Format(time.RFC3339),
			report.Batches,
			report.Scanned,
			report.Unlinked,
			report.EscrowsDeleted,
			report.SweepsRekeyed,
			report.Kept,
			report.CaughtUp,
			report.Stop,
		)
	}()

	control, err := GetContractOriginUnlinkControl(ctx, settings)
	if err != nil || control.Mode == ContractHorizonModeOff {
		report.Stop = contractOriginUnlinkStopOff
		return
	}
	report.Mode = control.Mode

	unlinker := &contractOriginUnlinker{
		settings:             settings,
		now:                  now.UTC(),
		paymentDischargeTime: now.UTC().Add(-CompletedContractExpiration),
	}
	unlinker.snFloor, err = readSnEpochCloseFloor(ctx)
	if err != nil {
		report.Stop = contractOriginUnlinkStopError
		returnErr = err
		return
	}
	// operator block awards read the unpaid sweeps of their blocks, as the
	// reaper's keep rule reads them; read once a run
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		report.Stop = contractOriginUnlinkStopError
		returnErr = err
		return
	}
	unlinker.blockPointsWindowStarts = []time.Time{}
	unlinker.blockPointsWindowEnds = []time.Time{}
	if transition != nil {
		unlinker.blockPointsWindowStarts, unlinker.blockPointsWindowEnds, err = OperatorBlockPointsPendingWindows(ctx, transition.Cutoff, unlinker.now)
		if err != nil {
			report.Stop = contractOriginUnlinkStopError
			returnErr = err
			return
		}
	}

	runEnd := time.Now().Add(settings.RunBudget)
	start := cursor.ContractId
	for {
		if ctx.Err() != nil {
			report.Stop = contractOriginUnlinkStopCanceled
			return
		}
		if !time.Now().Before(runEnd) {
			report.Stop = contractOriginUnlinkStopBudget
			return
		}
		if 0 < report.Batches {
			control, err = GetContractOriginUnlinkControl(ctx, settings)
			if err != nil || control.Mode == ContractHorizonModeOff {
				report.Stop = contractOriginUnlinkStopOff
				return
			}
		}
		unlinker.setAge(control.Age)
		report.WindowTime = unlinker.windowTime

		batchStart := time.Now()
		batch, err := unlinker.unlinkBatch(ctx, start, settings.BatchSize, control.Mode)
		if err != nil {
			if ctx.Err() != nil {
				report.Stop = contractOriginUnlinkStopCanceled
				return
			}
			report.Stop = contractOriginUnlinkStopError
			returnErr = err
			return
		}
		report.Batches += 1
		report.Scanned += batch.scanned
		report.Unlinked += batch.unlinked
		report.EscrowsDeleted += batch.escrowsDeleted
		report.SweepsRekeyed += batch.sweepsRekeyed
		for reason, count := range batch.kept {
			report.Kept[reason] += count
		}
		if batch.scanned == 0 {
			report.CaughtUp = true
			report.Stop = contractOriginUnlinkStopCaughtUp
			return
		}
		if control.Mode == ContractHorizonModeOn {
			start = batch.lastId
			next = ContractOriginUnlinkCursor{ContractId: start}
		} else {
			// a dry run reads on within the run and hands back its cursor
			// unchanged
			start = batch.lastId
		}
		delay := min(contractHorizonPaceDelay(batch.scanned, control.MaxRowsPerSecond, time.Since(batchStart)), time.Until(runEnd))
		if 0 < delay {
			select {
			case <-ctx.Done():
				report.Stop = contractOriginUnlinkStopCanceled
				return
			case <-time.After(delay):
			}
		}
	}
}

// One batch transaction, at most batchSize contracts after start. In dry run
// mode it reads only, in a read only transaction, and takes no lock.
func (self *contractOriginUnlinker) unlinkBatch(
	ctx context.Context,
	start server.Id,
	batchSize int,
	mode ContractHorizonMode,
) (batch *contractOriginUnlinkBatch, returnErr error) {
	dryRun := mode != ContractHorizonModeOn
	options := []any{server.TxReadCommitted, server.TxLockTimeout(self.settings.LockTimeout)}
	if dryRun {
		options = append(options, pgx.ReadOnly)
	}
	if r := server.HandleError(func() {
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			// a retried transaction starts over
			batch = &contractOriginUnlinkBatch{kept: map[string]int64{}}
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, self.settings.StatementTimeout.Milliseconds())))
			// as the reaper's batches: no compile for misestimated counts, and
			// each statement planned for its actual ids
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL jit = off`))
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_custom_plan`))

			var contractIds []server.Id
			server.Raise(tx.QueryRow(ctx, contractHorizonWindowSql, start, self.windowId, batchSize).Scan(&contractIds))
			batch.scanned = int64(len(contractIds))
			if batch.scanned == 0 {
				return
			}
			batch.lastId = contractIds[len(contractIds)-1]
			for _, setting := range contractHorizonBitmapSettings {
				server.RaisePgResult(tx.Exec(ctx, setting))
			}

			scanSql := contractOriginUnlinkScanLockSql
			if dryRun {
				scanSql = contractOriginUnlinkScanSql
			}
			var unresolvedCount, recentCloseCount, unlinkedCount, candidateCount int64
			var heldIds []server.Id
			server.Raise(tx.QueryRow(ctx, scanSql, contractIds, self.windowTime).Scan(
				&unresolvedCount,
				&recentCloseCount,
				&unlinkedCount,
				&candidateCount,
				&heldIds,
			))
			batch.kept[contractHorizonProtectedUnresolved] = unresolvedCount
			batch.kept[contractHorizonProtectedRecentClose] = recentCloseCount
			batch.kept[contractOriginUnlinkKeptUnlinked] = unlinkedCount
			busyCount := candidateCount - int64(len(heldIds))
			if !dryRun && 0 < len(heldIds) {
				var lockedSweepCount int64
				var busySweepIds []server.Id
				server.Raise(tx.QueryRow(ctx, contractHorizonSweepLockSql, heldIds).Scan(&lockedSweepCount, &busySweepIds))
				if 0 < len(busySweepIds) {
					busyCount += int64(len(busySweepIds))
					heldIds = withoutContractIds(heldIds, busySweepIds)
				}
			}
			batch.kept[contractHorizonProtectedBusy] = busyCount
			if len(heldIds) == 0 {
				return
			}

			var legacyIds []server.Id
			server.Raise(tx.QueryRow(ctx, contractOriginUnlinkLegacySql, heldIds).Scan(&legacyIds))
			if 0 < len(legacyIds) {
				batch.kept[contractOriginUnlinkKeptLegacy] = int64(len(legacyIds))
				heldIds = withoutContractIds(heldIds, legacyIds)
			}
			if len(heldIds) == 0 {
				return
			}

			var unsettledCount, paymentHoldCount, paymentIncompleteCount, paymentRecentCount, blockPointsCount, paymentReviewCount int64
			server.Raise(tx.QueryRow(
				ctx,
				contractHorizonHoldSql,
				heldIds,
				self.paymentDischargeTime,
				self.blockPointsWindowStarts,
				self.blockPointsWindowEnds,
			).Scan(
				&unsettledCount,
				&paymentHoldCount,
				&paymentIncompleteCount,
				&paymentRecentCount,
				&blockPointsCount,
				&paymentReviewCount,
				&batch.eligibleIds,
			))
			batch.kept[contractHorizonProtectedUnsettled] = unsettledCount
			batch.kept[contractHorizonProtectedPaymentHold] = paymentHoldCount
			batch.kept[contractHorizonProtectedPaymentIncomplete] = paymentIncompleteCount
			batch.kept[contractHorizonProtectedPaymentRecent] = paymentRecentCount
			batch.kept[contractHorizonProtectedBlockPoints] = blockPointsCount
			batch.kept[contractHorizonProtectedPaymentReview] = paymentReviewCount
			if dryRun || len(batch.eligibleIds) == 0 {
				return
			}

			server.Raise(tx.QueryRow(ctx, contractOriginUnlinkSql, batch.eligibleIds).Scan(
				&batch.unlinked,
				&batch.escrowsDeleted,
				&batch.sweepsRekeyed,
			))
			if batch.unlinked != int64(len(batch.eligibleIds)) {
				// every eligible contract is locked by this transaction
				panic(errContractOriginUnlinkChanged)
			}
		}, options...)
	}); r != nil {
		batch = nil
		if err, ok := r.(error); ok {
			returnErr = err
		} else {
			returnErr = fmt.Errorf("%v", r)
		}
	}
	return
}
