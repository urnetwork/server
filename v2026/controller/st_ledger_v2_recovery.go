package controller

// st_ledger_v2_recovery.go — a root's phase C recovery components
// (VERSION2-FINAL.md §16 step 6; sn ledger/recovery.go).
//
// The v1 sweep's surplus is assigned to a v2 epoch's funding (vault2
// assignSurplus, which emits SurplusAssigned). The owner's recovery schedule
// (ledger.ScheduledRecovery) makes the first part of a pool's surplus, through
// the schedule's last epoch, the recovery of a v1 source epoch's missed-root
// funding, allocated by that source epoch's own provider rows; the rest of
// the epoch's funding is ordinary. The validator plans the components with
// ledger.PlanRecovery from vault2's SurplusAssigned events, less the pool's
// STSettlement2 OperatorTopUp events (ledger.RecoverySurplus: an operator
// top-up is the operator's own alpha and stays ordinary funding), and
// refuses a root that omits one (check 10, ledger.ErrRecoveryMissing). The
// builder plans them the same way, from the mirrored events.
//
// A source epoch's rows are built as a covered epoch's are, from v1's inputs
// over the source epoch's own earning window, wallets and head bindings
// (stLedgerV2NewAmendedEpochRows), and recorded once: their chunk references,
// in the ledger object store under st/v2/recovery-rows/, written once and
// never replaced. Every later build reads the recorded rows, so the source
// rows a root lists never change (§6.4 fixed inputs). The record is kept
// apart from the covered epochs' (st_ledger_v2_epoch_rows), whose readers
// report a provider's epochs.
//
// The rows are built ahead: while the schedule can still place its recovery,
// the usage precompute reads each source epoch to the end of its checkpoints
// and then builds and records its rows (stLedgerV2RecordRecoveryAhead), days
// before the window of the root that carries them, which then reads no
// source epoch usage.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"time"

	"github.com/holiman/uint256"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The mirrored kind of vault2's SurplusAssigned event.
const stLedgerV2SurplusAssignedKind = "V2SurplusAssigned"

// The mirrored kind of STSettlement2's OperatorTopUp event, which the top-up
// implementation emits beside vault2's SurplusAssigned of the same amount.
const stLedgerV2OperatorTopUpKind = "V2OperatorTopUp"

// The largest recovery record read back.
const stLedgerV2RecoveryRecordMaxBytes = 1 << 20

// Bound of building and recording a source epoch's rows ahead, from its
// complete usage checkpoint: an epoch step's build bound, inside the usage
// precompute's MaxTime (taskworker/work/st_ledger_v2_usage_work.go).
const StLedgerV2RecoveryRecordTime = 80 * time.Minute

// ErrStLedgerV2RecoveryRowsFixed refuses a recovery source epoch's rows that
// differ from the ones recorded for it.
var ErrStLedgerV2RecoveryRowsFixed = errors.New("st ledger v2: a recovery source epoch's rows are recorded and cannot change")

// ErrStLedgerV2RecoveryRowsUnrecorded refuses to build a recovery source
// epoch's rows where only recorded rows may be read.
var ErrStLedgerV2RecoveryRowsUnrecorded = errors.New("st ledger v2: a recovery source epoch has no recorded rows")

// The recovery rows' metrics: source epochs and reasons only, no client,
// coldkey or address in a label.
var (
	stLedgerV2RecoveryRowsRecorded = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "recovery_rows_recorded_timestamp_seconds",
		Help: "When this process recorded the rows of a recovery's source epoch ahead of the root that carries them, by source epoch.",
	}, []string{"epoch"})
	stLedgerV2RecoveryRowsFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "recovery_rows_failures_total",
		Help: "Attempts to record the rows of a recovery's source epoch ahead that failed, by reason: chain (a boundary read no endpoint answered), wallet_retention (a wallet differs from one retained for the epoch) or other.",
	}, []string{"reason"})
)

func init() {
	prometheus.MustRegister(stLedgerV2RecoveryRowsRecorded, stLedgerV2RecoveryRowsFailures)
	// every reason starts at 0, so the first failure is an increase
	for _, reason := range []string{"chain", "wallet_retention", "other"} {
		stLedgerV2RecoveryRowsFailures.WithLabelValues(reason)
	}
}

// The configured pool's recovery schedule, nil without one: a seam the tests
// replace.
var stLedgerV2RecoveryScheduleOf = func(cfg *StConfig) *ledger.RecoverySchedule {
	return ledger.ScheduledRecovery([20]byte(cfg.VaultV2), cfg.NoId)
}

// Whether epoch is one of the configured pool's recovery source epochs.
func stLedgerV2IsRecoverySource(cfg *StConfig, epoch uint64) bool {
	schedule := stLedgerV2RecoveryScheduleOf(cfg)
	return schedule != nil && slices.ContainsFunc(schedule.Sources, func(source ledger.Recovery) bool { return source.Epoch == epoch })
}

// stLedgerV2SurplusAssigned sums the pool's mirrored SurplusAssigned amounts
// by epoch, from the schedule's first block: what vault2 added to each epoch's
// funding.
func stLedgerV2SurplusAssigned(ctx context.Context, cfg *StConfig, schedule *ledger.RecoverySchedule) (map[uint64]uint256.Int, error) {
	return stLedgerV2PoolEventTotals(ctx, cfg, schedule, stLedgerV2SurplusAssignedKind, "SurplusAssigned")
}

// stLedgerV2OperatorTopUps sums the pool's mirrored OperatorTopUp amounts by
// epoch, from the schedule's first block: the part of the assigned surplus
// that is the operator's own alpha.
func stLedgerV2OperatorTopUps(ctx context.Context, cfg *StConfig, schedule *ledger.RecoverySchedule) (map[uint64]uint256.Int, error) {
	return stLedgerV2PoolEventTotals(ctx, cfg, schedule, stLedgerV2OperatorTopUpKind, "OperatorTopUp")
}

// stLedgerV2RecoverySurplus is the surplus the pool's recovery may be placed
// in, as the validator reads it: the assigned surplus less the operator's
// top-ups (ledger.RecoverySurplus).
func stLedgerV2RecoverySurplus(ctx context.Context, cfg *StConfig, schedule *ledger.RecoverySchedule) (map[uint64]uint256.Int, error) {
	assigned, err := stLedgerV2SurplusAssigned(ctx, cfg, schedule)
	if err != nil {
		return nil, err
	}
	topUps, err := stLedgerV2OperatorTopUps(ctx, cfg, schedule)
	if err != nil {
		return nil, err
	}
	surplus, err := ledger.RecoverySurplus(assigned, topUps)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: %w", err)
	}
	return surplus, nil
}

// stLedgerV2PoolEventTotals sums the amounts of the pool's mirrored events of
// kind, which carry no_id, e and amount, by epoch from the schedule's first
// block.
func stLedgerV2PoolEventTotals(ctx context.Context, cfg *StConfig, schedule *ledger.RecoverySchedule, kind string, name string) (map[uint64]uint256.Int, error) {
	totals := map[uint64]uint256.Int{}
	for _, event := range model.GetStEventsOfKind(ctx, cfg.DeploymentKey(), kind, schedule.FromBlock) {
		var data stLedgerV2EventData
		if err := json.Unmarshal([]byte(event.DataJson), &data); err != nil {
			return nil, fmt.Errorf("st ledger v2: %s at block %d log %d: %w", name, event.BlockNumber, event.LogIndex, err)
		}
		noId, err := stParseUint(data.NoId)
		if err != nil {
			return nil, fmt.Errorf("st ledger v2: %s at block %d log %d: pool: %w", name, event.BlockNumber, event.LogIndex, err)
		}
		if noId != schedule.NoID {
			continue
		}
		epoch, err := stParseUint(data.E)
		if err != nil {
			return nil, fmt.Errorf("st ledger v2: %s at block %d log %d: epoch: %w", name, event.BlockNumber, event.LogIndex, err)
		}
		var amount uint256.Int
		if err := amount.SetFromDecimal(data.Amount); err != nil {
			return nil, fmt.Errorf("st ledger v2: %s at block %d log %d: amount: %w", name, event.BlockNumber, event.LogIndex, err)
		}
		total := totals[epoch]
		if _, overflow := total.AddOverflow(&total, &amount); overflow {
			return nil, fmt.Errorf("st ledger v2: the %s amounts of epoch %d overflow", name, epoch)
		}
		totals[epoch] = total
	}
	return totals, nil
}

// stLedgerV2RecoveryPlan plans the recovery components of the root of epoch
// e over the finalized root of epoch p, as the validator does
// (ledger.PlanRecovery over the pool's SurplusAssigned totals less its
// OperatorTopUp totals, stLedgerV2RecoverySurplus). Surplus is
// assigned to an epoch only until it closes, and only epochs through the
// schedule's last place a recovery, so the totals are final once the funding
// snapshot of the earlier of e and that epoch is mirrored: the event sync
// mirrors every log before it first.
func stLedgerV2RecoveryPlan(ctx context.Context, cfg *StConfig, firstEpoch uint64, p uint64, e uint64) (map[uint64][]ledger.Recovery, error) {
	schedule := stLedgerV2RecoveryScheduleOf(cfg)
	if schedule == nil || len(schedule.Sources) == 0 {
		return nil, nil
	}
	last := min(e, schedule.ThroughEpoch)
	if last <= p || last < firstEpoch {
		return nil, nil
	}
	if model.GetStLedgerV2Funding(ctx, cfg.DeploymentKey(), cfg.NoId, last) == nil {
		return nil, fmt.Errorf("st ledger v2: epoch %d's funding snapshot is not mirrored yet, so neither may be the surplus assigned through it", last)
	}
	surplus, err := stLedgerV2RecoverySurplus(ctx, cfg, schedule)
	if err != nil {
		return nil, err
	}
	return ledger.PlanRecovery(schedule, surplus, firstEpoch, p, e), nil
}

// The recorded rows of a recovery's source epoch: their chunk references, in
// order.
type stLedgerV2RecoveryRecord struct {
	NoId           uint64    `json:"no_id"`
	Epoch          uint64    `json:"epoch"`
	ProviderChunks []string  `json:"provider_chunks"`
	RecordTime     time.Time `json:"record_time"`
}

// The object a source epoch's record is kept in, by deployment and pool.
func stLedgerV2RecoveryRecordKey(store server.BlobStore, cfg *StConfig, epoch uint64) string {
	deployment := fmt.Sprintf("%d-%x", cfg.ChainId, cfg.ContractAddress[:])
	return path.Join(store.Prefix(), "st", "v2", "recovery-rows", deployment, fmt.Sprintf("%d", cfg.NoId), fmt.Sprintf("%d.json", epoch))
}

// stLedgerV2ReadRecoveryRecord reads a source epoch's record, nil without one.
func stLedgerV2ReadRecoveryRecord(ctx context.Context, cfg *StConfig, epoch uint64) (*stLedgerV2RecoveryRecord, error) {
	store, err := stLedgerV2Store()
	if err != nil {
		return nil, err
	}
	reader, err := store.Get(ctx, stLedgerV2RecoveryRecordKey(store, cfg, epoch))
	if server.IsBlobNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, stLedgerV2RecoveryRecordMaxBytes+1))
	// a store that opens lazily, as MinIO's GetObject does, reports the
	// missing key at the first read
	if server.IsBlobNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record stLedgerV2RecoveryRecord
	if len(data) > stLedgerV2RecoveryRecordMaxBytes || json.Unmarshal(data, &record) != nil || record.NoId != cfg.NoId || record.Epoch != epoch || record.ProviderChunks == nil {
		return nil, fmt.Errorf("st ledger v2: the recorded rows of recovery source epoch %d are unreadable", epoch)
	}
	return &record, nil
}

// stLedgerV2WriteRecoveryRecord records a source epoch's chunk references
// once; its chunks are already published. A record already there must name
// the same chunks.
func stLedgerV2WriteRecoveryRecord(ctx context.Context, cfg *StConfig, epoch uint64, chunks []string) error {
	store, err := stLedgerV2Store()
	if err != nil {
		return err
	}
	data, err := json.Marshal(&stLedgerV2RecoveryRecord{NoId: cfg.NoId, Epoch: epoch, ProviderChunks: slices.Clone(chunks), RecordTime: server.NowUtc()})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp("", "urnetwork-st-recovery-rows-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	created, err := store.PutIfAbsent(ctx, stLedgerV2RecoveryRecordKey(store, cfg, epoch), tmpPath, "application/json")
	if err != nil || created {
		return err
	}
	existing, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, epoch)
	if err != nil {
		return err
	}
	if existing == nil || !slices.Equal(existing.ProviderChunks, chunks) {
		return fmt.Errorf("%w: epoch %d", ErrStLedgerV2RecoveryRowsFixed, epoch)
	}
	return nil
}

// stLedgerV2NewRecoveryRows builds a source epoch's rows as a covered epoch's
// are built, under the amendments in force for it, which cover no source
// epoch: every source epoch is a v1 epoch, before the extender amendment.
func stLedgerV2NewRecoveryRows(ctx context.Context, amendments *stLedgerV2Amendments, epoch uint64) ([]protocol.LedgerUsageRow, error) {
	amendment, err := amendments.extenders(ctx, epoch)
	if err != nil {
		return nil, err
	}
	if amendment.InForce(epoch) {
		return nil, fmt.Errorf("st ledger v2: recovery source epoch %d is covered by the extender amendment", epoch)
	}
	rows, _, _, err := stLedgerV2NewAmendedEpochRows(ctx, epoch, amendment, amendments.pool)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: recovery source epoch %d: %w", epoch, err)
	}
	return rows, nil
}

// A source epoch's rows with the chunks they were recorded with, nil when
// they were built now.
type stLedgerV2RecoverySource struct {
	rows   []protocol.LedgerUsageRow
	chunks []ledger.Ref
}

// stLedgerV2RecoverySourceRows returns a source epoch's recorded rows, read
// back from their chunks, or, when none are recorded and recordedOnly is not
// set, rows built now, which the root's publish records.
func stLedgerV2RecoverySourceRows(ctx context.Context, cfg *StConfig, amendments *stLedgerV2Amendments, epoch uint64, recordedOnly bool) (*stLedgerV2RecoverySource, error) {
	record, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, epoch)
	if err != nil {
		return nil, err
	}
	if record == nil {
		if recordedOnly {
			return nil, fmt.Errorf("%w: epoch %d", ErrStLedgerV2RecoveryRowsUnrecorded, epoch)
		}
		rows, err := stLedgerV2NewRecoveryRows(ctx, amendments, epoch)
		if err != nil {
			return nil, err
		}
		glog.Infof("[st]v2 recovery source epoch %d rows built for the root: %s\n", epoch, stLedgerV2RowsSummary(rows))
		return &stLedgerV2RecoverySource{rows: rows}, nil
	}
	chunks := make([][]byte, len(record.ProviderChunks))
	refs := make([]ledger.Ref, len(chunks))
	for i, ref := range record.ProviderChunks {
		chunk, err := GetStLedgerV2Object(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("st ledger v2: recovery source epoch %d: %w", epoch, err)
		}
		// the object store returns only bytes that hash to the reference
		chunks[i], refs[i] = chunk, ledger.RefOf(chunk)
	}
	rows, err := ledger.DecodeProviderChunks(chunks)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: recovery source epoch %d: %w", epoch, err)
	}
	return &stLedgerV2RecoverySource{rows: rows, chunks: refs}, nil
}

// stLedgerV2RecoveryInputs returns each covered epoch's recovery components
// (stLedgerV2RecoveryPlan) with their source rows, and the root's source
// epochs, ascending.
func stLedgerV2RecoveryInputs(ctx context.Context, cfg *StConfig, amendments *stLedgerV2Amendments, input *StLedgerV2BuildInput, firstEpoch uint64, p uint64) (map[uint64][]ledger.RecoveryInput, error) {
	plan, err := stLedgerV2RecoveryPlan(ctx, cfg, firstEpoch, p, input.Epoch)
	if err != nil || len(plan) == 0 {
		return nil, err
	}
	sources := map[uint64]*stLedgerV2RecoverySource{}
	inputs := map[uint64][]ledger.RecoveryInput{}
	for k, components := range plan {
		for _, component := range components {
			source := sources[component.Epoch]
			if source == nil {
				if source, err = stLedgerV2RecoverySourceRows(ctx, cfg, amendments, component.Epoch, input.RecordedRowsOnly); err != nil {
					return nil, err
				}
				sources[component.Epoch] = source
			}
			inputs[k] = append(inputs[k], ledger.RecoveryInput{Recovery: component, Rows: source.rows, Chunks: source.chunks})
			glog.Infof("[st]v2 the root of epoch %d carries epoch %d's recovery of %d rao of epoch %d's funding, by %d rows (recorded %t)\n",
				input.Epoch, k, component.Amount, component.Epoch, len(source.rows), source.chunks != nil)
		}
	}
	return inputs, nil
}

// stLedgerV2EpochAmounts is a covered epoch's positive amount per coldkey in
// coldkey order: its own delta plus its recovery components' deltas, which
// the root pays with the epoch.
func stLedgerV2EpochAmounts(noId uint64, epoch *ledger.EpochAllocation) []*model.StLedgerV2Amount {
	sums := map[[32]byte]*uint256.Int{}
	add := func(deltas []protocol.LedgerDelta) {
		for i := range deltas {
			delta := &deltas[i]
			if delta.Delta.IsZero() {
				continue
			}
			sum := sums[delta.Coldkey]
			if sum == nil {
				sum = new(uint256.Int)
				sums[delta.Coldkey] = sum
			}
			sum.Add(sum, &delta.Delta)
		}
	}
	add(epoch.Deltas)
	for i := range epoch.Recovery {
		add(epoch.Recovery[i].Deltas)
	}
	coldkeys := make([][32]byte, 0, len(sums))
	for coldkey := range sums {
		coldkeys = append(coldkeys, coldkey)
	}
	slices.SortFunc(coldkeys, func(a [32]byte, b [32]byte) int {
		return slices.Compare(a[:], b[:])
	})
	amounts := make([]*model.StLedgerV2Amount, 0, len(coldkeys))
	for _, coldkey := range coldkeys {
		amounts = append(amounts, &model.StLedgerV2Amount{NoId: noId, Epoch: epoch.Epoch, Coldkey: coldkey, Amount: *sums[coldkey]})
	}
	return amounts
}

// What a source epoch's rows hold, for the log: rows, usage, eligible usage,
// rows with a coldkey and head-excluded rows.
func stLedgerV2RowsSummary(rows []protocol.LedgerUsageRow) string {
	var usage uint64
	withColdkey, headExcluded := 0, 0
	for i := range rows {
		usage += rows[i].UsageBytes
		if rows[i].Coldkey != ([32]byte{}) {
			withColdkey++
		}
		if rows[i].HeadExcluded {
			headExcluded++
		}
	}
	return fmt.Sprintf("%d rows, %d usage bytes, %d eligible, %d with a coldkey, %d head-excluded", len(rows), usage, ledger.EligibleUsage(rows), withColdkey, headExcluded)
}

// stLedgerV2RecordRecoveryAhead builds a source epoch's rows and records them,
// ahead of the root that carries them: the chunks first, then the record. A
// failure is logged at Error and counted by reason, and the precompute tries
// again.
func stLedgerV2RecordRecoveryAhead(ctx context.Context, cfg *StConfig, epoch uint64) (*stLedgerV2RecoveryRecord, error) {
	record, err := stLedgerV2RecordRecoveryRows(ctx, cfg, epoch)
	if err != nil {
		reason := "other"
		switch {
		case errors.Is(err, protocol.ErrWalletMappingIntegrity):
			reason = "wallet_retention"
		case stIsHistoricalChainReadMissing(err):
			reason = "chain"
		}
		stLedgerV2RecoveryRowsFailures.WithLabelValues(reason).Inc()
		glog.Errorf("[st]v2 recovery source epoch %d rows could not be recorded ahead (%s): %v\n", epoch, reason, err)
		return nil, err
	}
	stLedgerV2RecoveryRowsRecorded.WithLabelValues(fmt.Sprintf("%d", epoch)).Set(float64(record.RecordTime.Unix()))
	return record, nil
}

func stLedgerV2RecordRecoveryRows(ctx context.Context, cfg *StConfig, epoch uint64) (*stLedgerV2RecoveryRecord, error) {
	if record, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, epoch); err != nil || record != nil {
		return record, err
	}
	amendments, err := stLedgerV2ReadAmendments(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: the amendments in force for recovery source epoch %d: %w", epoch, err)
	}
	rows, err := stLedgerV2NewRecoveryRows(ctx, amendments, epoch)
	if err != nil {
		return nil, err
	}
	chunks := ledger.EncodeProviderChunks(rows)
	refs := make([]string, len(chunks))
	for i, chunk := range chunks {
		ref, err := PutStLedgerV2Object(ctx, chunk)
		if err != nil {
			return nil, err
		}
		if want := ledger.RefOf(chunk).String(); ref != want {
			return nil, fmt.Errorf("st ledger v2: recovery source epoch %d chunk %d stored as %s, not %s", epoch, i, ref, want)
		}
		refs[i] = ref
	}
	if err := stLedgerV2WriteRecoveryRecord(ctx, cfg, epoch, refs); err != nil {
		return nil, err
	}
	record, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, epoch)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, fmt.Errorf("st ledger v2: the record of recovery source epoch %d is not readable after its write", epoch)
	}
	glog.Infof("[st]v2 recovery source epoch %d rows recorded ahead: %s, in %d chunks\n", epoch, stLedgerV2RowsSummary(rows), len(refs))
	return record, nil
}

// The recovery source epochs the precompute records ahead at a head: each
// scheduled source epoch without recorded rows, while the schedule can still
// place its recovery, until its last epoch closes, and while no root's commit
// window is open, when the root's build reads.
func stLedgerV2RecoverySourceEpochs(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, state *StEpochState, firstEpoch uint64) ([]uint64, error) {
	schedule := stLedgerV2RecoveryScheduleOf(cfg)
	if schedule == nil || schedule.ThroughEpoch < state.Epoch {
		return nil, nil
	}
	if firstEpoch < state.Epoch {
		end, window, err := stLedgerV2Window(ctx, cfg, v2, state.Epoch-1)
		if err != nil {
			return nil, err
		}
		if state.HeadBlock <= end+window {
			return nil, nil
		}
	}
	epochs := []uint64{}
	for _, source := range schedule.Sources {
		if state.Epoch <= source.Epoch {
			continue
		}
		record, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, source.Epoch)
		if err != nil {
			return nil, err
		}
		if record == nil {
			epochs = append(epochs, source.Epoch)
		}
	}
	return epochs, nil
}
