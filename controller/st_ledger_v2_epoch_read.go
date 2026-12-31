package controller

// st_ledger_v2_epoch_read.go — how a settlement v2 root's build reads its
// covered epochs' usage, and the precompute that reads it ahead
// (model/st_epoch_usage_checkpoint.go).
//
// On 2026-11-27 epoch 7's root missed its commit window: its build read the
// epoch in one snapshot when the window opened, ran past the epoch step's
// bound twice, starting from nothing each time, and the window closed. The
// next root also pays epoch 7 from its own usage (VERSION2-FINAL.md §6.4), so
// it reads two epochs in one window.
//
// A build now reads each epoch in hour slices of close time, each its own
// short snapshot, and keeps its running totals as checkpoints in the ledger
// object store, so an attempt cut by its bound resumes on the next. The
// precompute, a usage step of its own (a failure there delays no close or
// commit), reads ahead: for the running epoch and the epochs before it that a
// root will still read, it reads each slice once it ended PrecomputeLag ago,
// a batch at a time, so when a window opens the build reads only the last
// hours. While a window is open the build reads the ended epochs itself, and
// the precompute reads only the running one.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urfoundation/sn/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The usage step that reads an epoch's usage ahead of its root's build.
const StLedgerV2UsageStepPrecompute = "usage_precompute"

// Tunables of a root's epoch reads and of their precompute.
type StLedgerV2EpochReadSettings struct {
	// Close-time span of one slice, read in its own short REPEATABLE READ
	// snapshot: an hour of a 7-day epoch closes about 2.4M contracts, a read
	// of 15 to 20 s on Main, well inside the role's 15-minute
	// transaction_timeout.
	ReadSliceSpan time.Duration
	// Reads of one slice that may fail in a row before the read fails.
	ReadSliceAttempts int
	// Wait before a failed slice is read again.
	ReadSliceRetryDelay time.Duration
	// Least read time between two saved checkpoints; a read that stops saves
	// what it read since its last.
	CheckpointEvery time.Duration
	// How long after its end a slice is first precomputed: past every
	// transaction that can still stamp a close time in it, which the role's
	// 15-minute transaction_timeout bounds.
	PrecomputeLag time.Duration
	// How much newly aged usage of the running epoch a precompute waits for
	// before it reads it, so that a window's build reads at most about this
	// and the lag.
	PrecomputeBatch time.Duration
	// Bound of one precompute attempt's reads; it then saves and its chain
	// goes on.
	PrecomputeRunTime time.Duration
	// The ended epochs before the running one that the precompute reads while
	// their rows are not recorded.
	PrecomputeEndedEpochs uint64
	// How long a precompute chain with nothing to read waits before it looks
	// again: an ended epoch read whole, waiting for its root's build, an epoch
	// not readable now, or a running epoch whose next batch has not aged. Each
	// look finds the newest checkpoint again, so one that is gone is noticed
	// within this, not at the next batch. The chain stays pending, so a sync
	// turn starts no other.
	PrecomputeIdleDelay time.Duration
	// A precompute slice whose read takes longer than this means Main is
	// struggling (an hour slice reads in 15 to 20 s on a healthy Main): the
	// precompute stops after it, its totals saved, and its chain waits
	// PrecomputeSlowDelay before it reads again. Zero never pauses. A root's
	// build never pauses.
	PrecomputeSlowSlice time.Duration
	// The same for a slice that ended more than two batches and the lag ago,
	// which only a read that is behind still has to read. Its pages have left
	// the database's memory, so it takes longer: on Main, in the week to
	// 2026-12-22, the first hour slice of a batch, seven hours old, often took 60
	// to 105 s against a usual 42. A read from the epoch's start that paused
	// after each such slice would take days. That read runs for hours, so it also
	// pauses after any old slice that finds the database saturated
	// (server.DbSaturation). Zero uses PrecomputeSlowSlice alone.
	PrecomputeSlowOldSlice time.Duration
	// How long a paused precompute chain waits before it reads again.
	PrecomputeSlowDelay time.Duration
}

// Hour slices, each tried three times 15 s apart; a checkpoint at most every
// 10 minutes of reading; slices precomputed an hour after they end, 6 hours
// at a time, 40 minutes per attempt, for the running epoch and the two
// before it; a chain with nothing to read looks again hourly; a slice over a
// minute, three times a healthy one, pauses the precompute for 15 minutes, an
// old slice only over three minutes or while the database is saturated.
func DefaultStLedgerV2EpochReadSettings() *StLedgerV2EpochReadSettings {
	return &StLedgerV2EpochReadSettings{
		ReadSliceSpan:         1 * time.Hour,
		ReadSliceAttempts:     3,
		ReadSliceRetryDelay:   15 * time.Second,
		CheckpointEvery:       10 * time.Minute,
		PrecomputeLag:         1 * time.Hour,
		PrecomputeBatch:       6 * time.Hour,
		PrecomputeRunTime:     40 * time.Minute,
		PrecomputeEndedEpochs: 2,
		PrecomputeIdleDelay:   1 * time.Hour,
		PrecomputeSlowSlice:   1 * time.Minute,
		PrecomputeSlowDelay:   15 * time.Minute,

		PrecomputeSlowOldSlice: 3 * time.Minute,
	}
}

// errStLedgerV2PrecomputeSlow stops a precompute read after a slice that took
// longer than its limit, or that found the database saturated.
var errStLedgerV2PrecomputeSlow = errors.New("st ledger v2: a precompute slice read slowly")

// How long after its start an epoch's first two batches are due: its reads have
// saved checkpoints by then, and a slice that ended longer ago is an old one.
func (self *StLedgerV2EpochReadSettings) behindAge() time.Duration {
	return self.PrecomputeLag + 2*self.PrecomputeBatch
}

// Why the database should get no more optional load now, or "": a seam the
// tests replace.
var stLedgerV2DbSaturation = server.DbSaturation

// The precompute's pace (model.StEpochUsageSlices.Pace): it stops after a
// slice slower than the settings' PrecomputeSlowSlice. After an old one it
// stops when that was slower than their PrecomputeSlowOldSlice, or when the
// database is saturated or cannot say.
func stLedgerV2PrecomputePace(ctx context.Context, epoch uint64, settings *StLedgerV2EpochReadSettings) func(time.Time, time.Duration, int) error {
	return func(sliceStart time.Time, elapsed time.Duration, rows int) error {
		limit := settings.PrecomputeSlowSlice
		if limit <= 0 {
			return nil
		}
		old := limit < settings.PrecomputeSlowOldSlice && settings.behindAge() < stLedgerV2EpochReadNow().Sub(sliceStart.Add(settings.ReadSliceSpan))
		if old {
			limit = settings.PrecomputeSlowOldSlice
		}
		slice := fmt.Sprintf("epoch %d's slice from %s (%d rows) took %s", epoch, sliceStart.UTC().Format(time.RFC3339), rows, elapsed.Round(time.Millisecond))
		if limit < elapsed {
			return fmt.Errorf("%w: %s, over %s", errStLedgerV2PrecomputeSlow, slice, limit)
		}
		if !old {
			return nil
		}
		saturation, err := stLedgerV2DbSaturation(ctx)
		if ctx.Err() != nil {
			// the read ends by its own bound, which is no pause
			return nil
		}
		if err != nil {
			saturation = fmt.Sprintf("its load could not be read: %s", err)
		}
		if saturation != "" {
			return fmt.Errorf("%w: %s, and the database is loaded: %s", errStLedgerV2PrecomputeSlow, slice, saturation)
		}
		return nil
	}
}

// The settings in use: a seam the tests replace.
var stLedgerV2EpochReadSettings = DefaultStLedgerV2EpochReadSettings

// The clock the precompute ages slices by: a seam the tests replace.
var stLedgerV2EpochReadNow = server.NowUtc

// The slicing of a root's read of an epoch: the settings' slices, with
// checkpoints in the ledger object store under the configured pool, saved only
// through slices that ended PrecomputeLag ago, so that a checkpoint holds only
// final slices. An epoch with a pending rebuild request reads under that
// request (stLedgerV2CheckpointScope), so the rebuild reads the epoch again
// from v1's inputs (§6.4) and never resumes what an earlier build read.
func stLedgerV2BuildSlicing(ctx context.Context, epoch uint64) model.StEpochUsageSlices {
	settings := stLedgerV2EpochReadSettings()
	slicing := model.StEpochUsageSlices{Span: settings.ReadSliceSpan, Attempts: settings.ReadSliceAttempts, RetryDelay: settings.ReadSliceRetryDelay}
	if cfg := stConfig(); cfg != nil {
		scope := stLedgerV2CheckpointScope(cfg)
		if rows := model.GetStLedgerV2EpochRows(ctx, cfg.DeploymentKey(), cfg.NoId, epoch, epoch)[epoch]; rows != nil && rows.RebuildRequestedBy != "" {
			scope = fmt.Sprintf("%s|rebuild of the rows of %s requested by %s", scope, rows.CreateTime.UTC().Format(time.RFC3339Nano), rows.RebuildRequestedBy)
		}
		// a shadow close resumes from the checkpoints and saves none
		// (st_ledger_v2_shadow_close.go)
		slicing.Checkpoints = &model.StEpochUsageCheckpoints{Store: stLedgerV2BuildCheckpointStore(ctx), Scope: scope, SaveEvery: settings.CheckpointEvery,
			SaveThrough: stLedgerV2EpochReadNow().Add(-settings.PrecomputeLag),
			// a requested rebuild and a recovery's source epoch are read from
			// their start on purpose
			Report: stLedgerV2UsageCheckpointReport(cfg, settings, scope != stLedgerV2CheckpointScope(cfg) || stLedgerV2IsRecoverySource(cfg, epoch))}
	}
	return slicing
}

// StLedgerV2AlertUsageFromStart is raised once per process and epoch when an
// epoch whose checkpoints should exist is read from its start.
const StLedgerV2AlertUsageFromStart = "v2_usage_read_from_start"

// Counts the problems epoch usage reads have with their stored checkpoints
// (stLedgerV2UsageCheckpointProblems), and raises an alert for an epoch read
// from its start: that can take longer than a commit window of 4 hours. On
// Main, on 2026-12-22, 12 minutes of closes were read in 18 to 27 s and one
// whole hour in 100 s; 169 such hours are 2.4 to 4.7 hours. The first read of an
// epoch finds none, so a missing checkpoint counts only once the epoch is two
// batches past the time its first one was due, and never for a read that starts
// there on purpose.
//
// The time of each kind's last problem is exported beside its count: a problem
// met before a new process's first scrape is no increase of a counter, and a
// restart is when an epoch's read looks for its checkpoints again.
func stLedgerV2UsageCheckpointReport(cfg *StConfig, settings *StLedgerV2EpochReadSettings, onPurpose bool) func(problem *model.StEpochUsageCheckpointProblem) {
	return func(problem *model.StEpochUsageCheckpointProblem) {
		age := stLedgerV2EpochReadNow().Sub(problem.EarningStart)
		if problem.Kind == model.StEpochUsageCheckpointMissing && (onPurpose || age <= settings.behindAge()) {
			return
		}
		stLedgerV2UsageCheckpointProblems.WithLabelValues(problem.Kind).Inc()
		stLedgerV2UsageCheckpointProblemTime.WithLabelValues(problem.Kind).Set(stLedgerV2Timestamp(stLedgerV2EpochReadNow()))
		why := ""
		switch problem.Kind {
		case model.StEpochUsageCheckpointMissing:
			why = "none of its checkpoints is stored any more"
		case model.StEpochUsageCheckpointRefused:
			why = "none of its stored checkpoints can be used"
		default:
			return
		}
		stLedgerV2Alert(cfg, StLedgerV2AlertUsageFromStart, fmt.Sprintf("epoch %d", problem.Epoch), "epoch %d usage is read from its start, %s of it: %s. The read can outlast the epoch's commit window",
			problem.Epoch, age.Round(time.Minute), why)
	}
}

// The pool a checkpoint belongs to.
func stLedgerV2CheckpointScope(cfg *StConfig) string {
	return fmt.Sprintf("%s|%d", cfg.DeploymentKey(), cfg.NoId)
}

// ---------------------------------------------------------------------------
// Checkpoints in the ledger object store
// ---------------------------------------------------------------------------

// The epoch usage checkpoints, kept in the ledger object store
// (stLedgerV2Store) under st/v2/usage-checkpoint/<epoch>/<inputs>/, one object
// per checkpoint, named by the close time it reads through and replaced only
// when a read could not use it.
type stLedgerV2CheckpointStore struct{}

const stLedgerV2CheckpointSuffix = ".bin"

func stLedgerV2CheckpointPrefix(store server.BlobStore, key string) string {
	return path.Join(store.Prefix(), "st", "v2", "usage-checkpoint", key) + "/"
}

// A checkpoint's object: a name sorts as its time.
func stLedgerV2CheckpointObjectKey(store server.BlobStore, key string, through time.Time) string {
	return stLedgerV2CheckpointPrefix(store, key) + fmt.Sprintf("%020d", through.UnixNano()) + stLedgerV2CheckpointSuffix
}

// The checkpoint objects under key by the times their names hold, newest first.
func (stLedgerV2CheckpointStore) Throughs(ctx context.Context, key string) ([]time.Time, error) {
	store, err := stLedgerV2Store()
	if err != nil {
		return nil, err
	}
	prefix := stLedgerV2CheckpointPrefix(store, key)
	objects, err := store.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	throughs := []time.Time{}
	for _, object := range objects {
		name, ok := strings.CutSuffix(strings.TrimPrefix(object.Key, prefix), stLedgerV2CheckpointSuffix)
		if !ok || strings.Contains(name, "/") {
			continue
		}
		nanos, err := strconv.ParseInt(name, 10, 64)
		if err != nil {
			continue
		}
		throughs = append(throughs, time.Unix(0, nanos).UTC())
	}
	slices.SortFunc(throughs, func(a, b time.Time) int { return b.Compare(a) })
	return throughs, nil
}

func (stLedgerV2CheckpointStore) Read(ctx context.Context, key string, through time.Time) ([]byte, bool, error) {
	store, err := stLedgerV2Store()
	if err != nil {
		return nil, false, err
	}
	data, err := func() ([]byte, error) {
		reader, err := store.Get(ctx, stLedgerV2CheckpointObjectKey(store, key, through))
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return io.ReadAll(reader)
	}()
	if server.IsBlobNotFound(err) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (stLedgerV2CheckpointStore) Put(ctx context.Context, key string, through time.Time, data []byte, replace bool) error {
	store, err := stLedgerV2Store()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp("", "urnetwork-st-usage-checkpoint-*.bin")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	objectKey := stLedgerV2CheckpointObjectKey(store, key, through)
	if replace {
		return store.Put(ctx, objectKey, tmpPath, "application/octet-stream")
	}
	// an equal name holds the same totals
	_, err = store.PutIfAbsent(ctx, objectKey, tmpPath, "application/octet-stream")
	return err
}

// ---------------------------------------------------------------------------
// Precompute
// ---------------------------------------------------------------------------

// What one epoch's precompute reads: the spec its root's build will read, the
// epoch's end once it has ended, and the close time it may read up to.
type stLedgerV2PrecomputePlan struct {
	spec    *model.StEpochUsageSpec
	endTime *time.Time
	until   time.Time
}

// Whether an epoch's provider rows are still to be built: none are recorded,
// or the operator has asked for them to be built again.
func stLedgerV2EpochRowsPending(ctx context.Context, cfg *StConfig, epoch uint64) bool {
	rows := model.GetStLedgerV2EpochRows(ctx, cfg.DeploymentKey(), cfg.NoId, epoch, epoch)[epoch]
	return rows == nil || rows.RebuildRequestedBy != ""
}

// The epochs the precompute reads at a head: the running epoch and the
// settings' ended epochs before it, from the pool's first v2 epoch, each while
// its rows are still to be built. While the latest ended epoch's commit window
// is open, its root's build reads the ended epochs, and only the running epoch
// is read.
func stLedgerV2PrecomputeEpochs(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, state *StEpochState, firstEpoch uint64, settings *StLedgerV2EpochReadSettings) ([]uint64, error) {
	if state.Epoch < firstEpoch {
		return nil, nil
	}
	from := firstEpoch
	if settings.PrecomputeEndedEpochs < state.Epoch && from < state.Epoch-settings.PrecomputeEndedEpochs {
		from = state.Epoch - settings.PrecomputeEndedEpochs
	}
	if firstEpoch < state.Epoch {
		end, window, err := stLedgerV2Window(ctx, cfg, v2, state.Epoch-1)
		if err != nil {
			return nil, err
		}
		if state.HeadBlock <= end+window {
			from = state.Epoch
		}
	}
	epochs := []uint64{}
	for epoch := from; epoch <= state.Epoch; epoch++ {
		if stLedgerV2EpochRowsPending(ctx, cfg, epoch) {
			epochs = append(epochs, epoch)
		}
	}
	return epochs, nil
}

// StLedgerV2PrecomputeSync plans one sync turn's precompute steps: one chain
// for each epoch stLedgerV2PrecomputeEpochs names. A chain paces itself, so a
// turn that finds one pending leaves it alone.
func StLedgerV2PrecomputeSync(ctx context.Context, state *StEpochState) ([]*StLedgerV2UsageStep, error) {
	cfg, v2, err := stLedgerV2Require()
	if errors.Is(err, errStLedgerV2NotConfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	firstEpoch, registered, err := stLedgerV2FirstEpoch(ctx, cfg, v2)
	if err != nil || !registered {
		return nil, err
	}
	epochs, err := stLedgerV2PrecomputeEpochs(ctx, cfg, v2, state, firstEpoch, stLedgerV2EpochReadSettings())
	if err != nil {
		return nil, err
	}
	// and the recovery source epochs whose rows are recorded ahead
	// (st_ledger_v2_recovery.go)
	sources, err := stLedgerV2RecoverySourceEpochs(ctx, cfg, v2, state, firstEpoch)
	if err != nil {
		return nil, err
	}
	epochs = append(sources, epochs...)
	steps := []*StLedgerV2UsageStep{}
	for _, epoch := range epochs {
		steps = append(steps, &StLedgerV2UsageStep{Kind: StLedgerV2UsageStepPrecompute, Epoch: epoch, RunAt: server.NowUtc()})
	}
	return steps, nil
}

// The spec, end and read limit of an epoch's precompute at now, or nil when the
// epoch is not one to read. The spec is exactly the one its root's build reads
// (stLedgerV2AmendedEpochRows): the epoch's start from its authenticated
// window, or from the previous epoch's end while it runs; the extender
// amendment in force for it, and for an epoch it covers the extender pool's
// measurement networks.
func stLedgerV2PlanPrecompute(ctx context.Context, cfg *StConfig, client StClient, state *StEpochState, epoch uint64, now time.Time, settings *StLedgerV2EpochReadSettings) (*stLedgerV2PrecomputePlan, error) {
	plan := &stLedgerV2PrecomputePlan{until: now.Add(-settings.PrecomputeLag)}
	var authority *StPayoutEpochAuthority
	var err error
	switch {
	case epoch < state.Epoch:
		if authority, err = client.PayoutEpochAuthority(ctx, epoch); err != nil {
			return nil, err
		}
		if authority == nil || authority.Epoch != epoch || authority.PolicyHash != cfg.PolicyHash {
			return nil, fmt.Errorf("the payout authority of epoch %d is absent or differs", epoch)
		}
		endTime := authority.EndTime
		plan.endTime = &endTime
	case epoch == state.Epoch && 0 < epoch:
		// the running epoch starts where the epoch before it ended
		previous, err := client.PayoutEpochAuthority(ctx, epoch-1)
		if err != nil {
			return nil, err
		}
		if previous == nil || previous.Epoch != epoch-1 || previous.End.Block != state.EpochStartBlock {
			return nil, fmt.Errorf("the payout authority of epoch %d is absent or does not end where epoch %d starts", epoch-1, epoch)
		}
		authority = &StPayoutEpochAuthority{Epoch: epoch, PolicyHash: previous.PolicyHash, Start: previous.End, StartTime: previous.EndTime}
		if authority.PolicyHash != cfg.PolicyHash {
			return nil, fmt.Errorf("the payout policy of epoch %d differs", epoch)
		}
		// nothing within the lag of the epoch's estimated end, which a stale
		// head could put after it
		if 0 < state.TEpochBlocks {
			end := stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, state.EpochStartBlock+state.TEpochBlocks, stLedgerV2BlockSeconds(cfg))
			if limit := end.Add(-settings.PrecomputeLag); limit.Before(plan.until) {
				plan.until = limit
			}
		}
	default:
		return nil, nil
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	end := authority.StartTime.Add(time.Nanosecond)
	if plan.endTime != nil {
		end = *plan.endTime
	}
	if start, _ := transition.SnWindow(authority.StartTime, end); !start.Equal(authority.StartTime) {
		// a clipped window is refused by the build (ErrStLedgerV2WindowClipped)
		return nil, nil
	}
	amendments, err := stLedgerV2ReadAmendments(ctx, cfg)
	if err != nil {
		return nil, err
	}
	amendment, err := amendments.extenders(ctx, epoch)
	if err != nil {
		return nil, err
	}
	spec := &model.StEpochUsageSpec{Epoch: epoch, StartTime: authority.StartTime, Amendment: amendment}
	if amendment.InForce(epoch) {
		spec.MeasurementNetworkIds = stExtenderPoolMeasurementNetworks(ctx, amendments.pool)
		// the closes answer from the same set (model/contract_usage_answer.go)
		model.PublishStMeasurementNetworks(ctx, spec.MeasurementNetworkIds)
	}
	// epoch 8's cut at the validator release, as its build reads it
	split, read, err := stLedgerV2PrecomputeSplit(ctx, cfg, client, state, epoch, authority, plan.endTime == nil, StEpoch8LateBindingValidatorReleaseBlock)
	if err != nil || !read {
		return nil, err
	}
	spec.Split = split
	plan.spec = spec
	return plan, nil
}

// The split an epoch's build cuts its read at (stEpoch8LateBindingPoolCreditAt:
// the epoch 8 late-binding window's validator release, on the SN25 mainnet
// coordinator), for its precompute: nil for every other epoch and deployment.
// read is false when the precompute must leave the epoch to its build: the
// release block is unset, which the build refuses before any usage is read,
// or the running epoch's cut is its end, which is not known yet. A running
// epoch's authority holds no end, so the release is placed against its epoch
// clock's end block and that block's estimated time.
func stLedgerV2PrecomputeSplit(ctx context.Context, cfg *StConfig, client StClient, state *StEpochState, epoch uint64, authority *StPayoutEpochAuthority, running bool, releaseBlock uint64) (split *time.Time, read bool, returnErr error) {
	creditAuthority := authority
	if running {
		end := *authority
		end.End = protocol.ClientKeyEffectiveBoundary{Block: state.EpochStartBlock + state.TEpochBlocks, Epoch: epoch + 1}
		end.EndTime = stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, end.End.Block, stLedgerV2BlockSeconds(cfg))
		creditAuthority = &end
	}
	credit, err := stEpoch8LateBindingPoolCreditAt(ctx, cfg, client, epoch, creditAuthority, releaseBlock)
	switch {
	case errors.Is(err, ErrStEpoch8LateBindingValidatorReleaseBlockUnset):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case credit == nil:
		return nil, true, nil
	case running && !credit.Split.Before(creditAuthority.EndTime):
		return nil, false, nil
	}
	at := credit.Split
	return &at, true, nil
}

// Reads one epoch ahead of its root's build, up to PrecomputeRunTime: the
// slices that ended PrecomputeLag ago once a batch of them is due, or an ended
// epoch through its end. The chain waits until the next batch is due, or
// PrecomputeIdleDelay while it has nothing to read, and ends once the epoch's
// rows are recorded or the epoch is not one to read ahead, as while its root's
// build reads it.
func stLedgerV2RunPrecompute(ctx context.Context, cfg *StConfig, client StClient, v2 StLedgerV2Client, epoch uint64) *StPublishOutcome {
	settings := stLedgerV2EpochReadSettings()
	// a recovery's source epoch is read until its rows are recorded ahead
	// (st_ledger_v2_recovery.go), a covered epoch until its rows are recorded
	source := stLedgerV2IsRecoverySource(cfg, epoch)
	if source {
		record, err := stLedgerV2ReadRecoveryRecord(ctx, cfg, epoch)
		if err != nil {
			return stLedgerV2UsageRetry(fmt.Sprintf("epoch %d precompute: %s", epoch, err))
		}
		if record != nil {
			return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("recovery source epoch %d rows are recorded", epoch)}
		}
	} else if !stLedgerV2EpochRowsPending(ctx, cfg, epoch) {
		return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("epoch %d rows are recorded", epoch)}
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return stLedgerV2UsageRetry(err.Error())
	}
	firstEpoch, registered, err := stLedgerV2FirstEpoch(ctx, cfg, v2)
	if err != nil {
		return stLedgerV2UsageRetry(err.Error())
	}
	if !registered {
		return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: "the pool is not registered"}
	}
	var epochs []uint64
	if source {
		epochs, err = stLedgerV2RecoverySourceEpochs(ctx, cfg, v2, state, firstEpoch)
	} else {
		epochs, err = stLedgerV2PrecomputeEpochs(ctx, cfg, v2, state, firstEpoch, settings)
	}
	if err != nil {
		return stLedgerV2UsageRetry(err.Error())
	}
	if !slices.Contains(epochs, epoch) {
		return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("epoch %d is not read ahead at epoch %d", epoch, state.Epoch)}
	}
	now := stLedgerV2EpochReadNow()
	plan, err := stLedgerV2PlanPrecompute(ctx, cfg, client, state, epoch, now, settings)
	if err != nil {
		return stLedgerV2UsageRetry(fmt.Sprintf("epoch %d precompute: %s", epoch, err))
	}
	idle := func(status string, reason string) *StPublishOutcome {
		next := now.Add(settings.PrecomputeIdleDelay)
		return &StPublishOutcome{Status: status, Reason: fmt.Sprintf("%s; it looks again from %s", reason, next.UTC().Format(time.RFC3339)), Retry: true, RetryAt: next.Add(server.NowUtc().Sub(now))}
	}
	if plan == nil {
		return idle(model.StPublishStatusSkipped, fmt.Sprintf("epoch %d is not read ahead now", epoch))
	}
	slicing := stLedgerV2BuildSlicing(ctx, epoch)
	epochState := "running"
	switch {
	case source:
		epochState = "recovery_source"
	case plan.endTime != nil:
		epochState = "ended"
	}
	// the whole epoch is read: an ended epoch waits for its root's build, and a
	// source epoch's rows are built from it and recorded, which ends its chain
	complete := func(through time.Time) *StPublishOutcome {
		stLedgerV2UsageCheckpointMetrics(epochState, 0, now)
		if !source {
			return idle(model.StPublishStatusConfirmed, fmt.Sprintf("epoch %d usage checkpoint holds the whole epoch through %s", epoch, through.UTC().Format(time.RFC3339)))
		}
		recordCtx, cancel := context.WithTimeout(ctx, StLedgerV2RecoveryRecordTime)
		defer cancel()
		record, err := stLedgerV2RecordRecoveryAhead(recordCtx, cfg, epoch)
		if err != nil {
			return idle(model.StPublishStatusFailed, fmt.Sprintf("recovery source epoch %d rows could not be recorded: %s", epoch, stScrubEndpoints(err.Error())))
		}
		return &StPublishOutcome{Status: model.StPublishStatusConfirmed, Reason: fmt.Sprintf("recovery source epoch %d rows recorded in %d chunks", epoch, len(record.ProviderChunks))}
	}
	through, earningStart, found, err := model.StEpochUsageCheckpointThrough(ctx, plan.spec, slicing)
	if err != nil {
		return stLedgerV2UsageRetry(fmt.Sprintf("epoch %d precompute: %s", epoch, err))
	}
	if !found {
		through = earningStart
	}
	if plan.endTime != nil && !through.Before(*plan.endTime) {
		return complete(through)
	}
	// what may be read now: the epoch's end, or the last slice past the lag;
	// read once that is the end, or a batch past the checkpoint
	target := stLedgerV2PrecomputeTarget(earningStart, plan, settings)
	atEnd := plan.endTime != nil && !target.Before(*plan.endTime)
	due := through.Before(target) && (atEnd || settings.PrecomputeBatch <= target.Sub(through))
	if due {
		runCtx, cancel := context.WithTimeout(ctx, settings.PrecomputeRunTime)
		var done bool
		// sets the lag to what a read cut short left stored: nothing saved is
		// the whole epoch, not the lag before the read
		saved := func() {
			through, earningStart, found, err := model.StEpochUsageCheckpointThrough(ctx, plan.spec, slicing)
			if err != nil {
				return
			}
			if !found {
				through = earningStart
			}
			stLedgerV2UsageCheckpointMetrics(epochState, max(0, target.Sub(through)), now)
		}
		// the precompute yields to a struggling Main; a root's build never does
		slicing.Pace = stLedgerV2PrecomputePace(runCtx, epoch, settings)
		through, done, err = model.AdvanceStEpochUsageCheckpoint(runCtx, plan.spec, plan.endTime, plan.until, slicing)
		cancel()
		if errors.Is(err, errStLedgerV2PrecomputeSlow) {
			// what it read is saved; the chain reads again once Main has had time
			next := server.NowUtc().Add(settings.PrecomputeSlowDelay)
			stLedgerV2PrecomputePauses.WithLabelValues(epochState).Inc()
			glog.Warningf("[st]v2 usage_precompute step epoch %d paused: %s; it reads again from %s\n", epoch, err, next.Format(time.RFC3339))
			saved()
			return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("epoch %d precompute paused: %s; it reads again from %s", epoch, err, next.Format(time.RFC3339)), Retry: true, RetryAt: next}
		}
		if err != nil && !(errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil) {
			return stLedgerV2UsageRetry(fmt.Sprintf("epoch %d precompute: %s", epoch, err))
		}
		if err != nil {
			// cut by its own bound: what it read is saved; the chain goes on at once
			saved()
			return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("epoch %d precompute ran its %s; it goes on", epoch, settings.PrecomputeRunTime), Retry: true, RetryAt: server.NowUtc()}
		}
		if done && source {
			// the rows are built on the next attempt, with its whole bound
			return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("recovery source epoch %d usage checkpoint holds the whole epoch through %s; its rows are built next", epoch, through.UTC().Format(time.RFC3339)), Retry: true, RetryAt: server.NowUtc()}
		}
		if done {
			return complete(through)
		}
	}
	stLedgerV2UsageCheckpointMetrics(epochState, max(0, target.Sub(through)), now)
	// the next batch: once a batch past the checkpoint has aged, or once the
	// epoch's end has. Until then the chain looks at least every
	// PrecomputeIdleDelay whether its checkpoint is still stored.
	next := through.Add(settings.PrecomputeBatch).Add(settings.PrecomputeLag)
	if plan.endTime != nil {
		next = plan.endTime.Add(settings.PrecomputeLag)
	}
	if next.Before(now.Add(stLedgerV2UsagePollDelay)) {
		next = now.Add(stLedgerV2UsagePollDelay)
	}
	look := next
	if limit := now.Add(max(settings.PrecomputeIdleDelay, stLedgerV2UsagePollDelay)); limit.Before(look) {
		look = limit
	}
	return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("epoch %d usage checkpoint through %s; next read from %s, next look from %s", epoch, through.UTC().Format(time.RFC3339), next.UTC().Format(time.RFC3339), look.UTC().Format(time.RFC3339)),
		Retry: true, RetryAt: look.Add(server.NowUtc().Sub(now))}
}

// The close time a precompute may read up to: the epoch's end once the lag has
// passed it, else the last slice boundary at or before the plan's limit.
func stLedgerV2PrecomputeTarget(earningStart time.Time, plan *stLedgerV2PrecomputePlan, settings *StLedgerV2EpochReadSettings) time.Time {
	if plan.endTime != nil && !plan.until.Before(*plan.endTime) {
		return *plan.endTime
	}
	if plan.until.Before(earningStart) {
		return earningStart
	}
	span := settings.ReadSliceSpan
	target := earningStart.Add(plan.until.Sub(earningStart) / span * span)
	if plan.endTime != nil && plan.endTime.Before(target) {
		return *plan.endTime
	}
	return target
}

// How long a usage checkpoint is kept (owner decision 2026-11-30). A
// checkpoint is read only until its epoch's rows are recorded: the running
// epoch and at most the two before it, about three weeks after it was
// written. One gone sooner costs a read from the start, never a different
// total: a read that can outlast the epoch's commit window, so it is paged
// (stLedgerV2UsageCheckpointReport).
const stLedgerV2UsageCheckpointTtl = 30 * 24 * time.Hour

// How long a usage checkpoint's noncurrent version is kept once an expiry
// leaves it behind.
const stLedgerV2UsageCheckpointNoncurrentTtl = 24 * time.Hour

// The usage checkpoints' retention in the ledger object store, which
// ApplyBlobRetention applies with the store's other code-owned rules (a merge
// by rule id, so every other rule of the bucket stays). The bucket is
// versioned, so the versions an expiry leaves behind go a day later, and the
// bytes are reclaimed. Only a process with settlement v2 configured writes
// checkpoints, so only it sets the rule.
func stLedgerV2UsageCheckpointLifecycleRules(store server.BlobStore) []server.BlobLifecycleRule {
	if store == nil || !stConfig().LedgerV2Enabled() {
		return nil
	}
	return []server.BlobLifecycleRule{{
		KeyPrefix:     path.Join(store.Prefix(), "st", "v2", "usage-checkpoint") + "/",
		TTL:           stLedgerV2UsageCheckpointTtl,
		NoncurrentTTL: stLedgerV2UsageCheckpointNoncurrentTtl,
	}}
}
