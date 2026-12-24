// An epoch's usage read for a settlement v2 root's build, in short slices of
// close time, resumable from durable checkpoints of its running totals.
//
// The defect (settlement v2, 2026-11-27): a root's build read each covered
// epoch's usage in one REPEATABLE READ snapshot once the epoch's commit window
// opened. Epoch 7's read alone ran past the epoch step's two-hour bound twice,
// each attempt starting again from nothing, and the four-hour window closed
// with no root. The same week-long snapshot pinned Main's xmin horizon and
// stalled the debit flush. The next root covers two epochs, so it reads twice
// as much in the same window.
//
// Here an epoch is read in slices of close time, each its own short snapshot
// under the role's transaction_timeout, as GetStEpochAmendedUsageInSlices
// reads them. The running totals after a slice are a checkpoint: stored, the
// next read of the same epoch and inputs resumes from the newest one instead
// of from nothing, so a build cut by its time bound resumes on its next
// attempt. A precompute reads an epoch's slices once they are past the
// precompute lag, during the epoch and after it, so at the window's start a
// build reads only the slices since.
//
// The totals are those of the read in one snapshot. Every row is read exactly
// once and added as that read adds it: a row's terminal outcome, close time
// and usage snapshot never change once written
// (transfer_contract_usage_guard), an archived row is an exact copy of its
// live row, and each slice reads its live and archived rows in one snapshot,
// refusing a row that is both, as the whole read does. A precompute reads a
// slice only once it ended at least the precompute lag ago, and its owner's
// lag outlasts every transaction that can still stamp a close time inside it
// (the role's transaction_timeout ends each within 15 minutes). The totals are
// sums, refused alike in any order, so neither the cut nor the order of the
// slices changes them. A checkpoint is resumed only by a read of exactly the
// same inputs (stEpochUsageFingerprint): the pool, the epoch, its earning
// start, the span, an amended epoch's amendment and measurement networks, the
// split, and this reader's version.
//
// Reading an epoch from its start can take longer than its commit window, so a
// read does that only when its store was read and holds no checkpoint it can
// use (findStEpochUsageStart). A store that cannot be read is an error, never
// an empty one, and a damaged checkpoint costs only the slices since the one
// before it. Either is reported to the read's owner
// (StEpochUsageCheckpoints.Report).
package model

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The version of what a checkpoint holds and of how its rows were added. A
// checkpoint of another version is never resumed: raise it with any change to
// a usage statement, to what one row adds (checkStEpochUsageRow,
// stEpochAmendedUsage.add, stContractSharesForEpoch) or to the encoding.
const stEpochUsageCheckpointVersion = 1

const stEpochUsageCheckpointMagic = "urnetwork st epoch usage checkpoint\n"

// The most entries of one list a decoded checkpoint may hold: far past any
// epoch's clients, and a bound on what a damaged object can make it allocate.
const stEpochUsageCheckpointMaxEntries = 1 << 26

// How long a read that stops may take to save what it read, past its own
// context's end.
const stEpochUsageCheckpointFinalSaveTimeout = 2 * time.Minute

// How long one try of a read from the checkpoint store may take, so that a
// store that hangs is tried again like one that fails.
var stEpochUsageCheckpointReadTimeout = 2 * time.Minute

// What one epoch's checkpointed read reads. A build and the precompute that
// prepares it read the same spec, so that one resumes the other.
type StEpochUsageSpec struct {
	Epoch uint64
	// the epoch's start: its authenticated window's, or, while the epoch runs,
	// the previous epoch's end
	StartTime time.Time
	// the extender amendment the epoch is read under; an epoch it does not
	// cover is read as GetStEpochProviderUsageAtEpoch reads it
	Amendment StExtenderAmendment
	// the payer networks the operator declares for measurement or testing,
	// read only for an epoch the amendment covers
	MeasurementNetworkIds map[server.Id]bool
	// Split, when set, also keeps each client's usage of the contracts that
	// closed before it, a time in the epoch (the epoch 8 late-binding
	// window's credit)
	Split *time.Time
}

// Where a sliced read keeps its checkpoints, and how often it saves one.
type StEpochUsageCheckpoints struct {
	Store StEpochUsageCheckpointStore
	// the deployment and pool the checkpoints belong to
	Scope string
	// the least time between two saves while slices are read; a read that
	// stops, finished or not, saves what it read since its last save.
	// Non-positive saves after every slice.
	SaveEvery time.Duration
	// SaveThrough, when set, bounds what is saved to the running totals
	// through slices that ended at or before it: its owner keeps it at least
	// the precompute lag behind now, past every close time that can still be
	// stamped, so a checkpoint holds only final slices. The read reads on, and
	// the next read reads again what this one did not save.
	SaveThrough time.Time
	// Report, when set, is called with each problem a read has with the
	// stored checkpoints, as it meets it.
	Report func(problem *StEpochUsageCheckpointProblem)
}

// The problems a read can have with its stored checkpoints.
const (
	// none of its inputs is stored, so the epoch is read from its start: every
	// epoch's first read, or checkpoints that are gone
	StEpochUsageCheckpointMissing = "missing"
	// some are stored and none can be used, so the epoch is read from its start
	StEpochUsageCheckpointRefused = "refused"
	// one could not be used, and the read resumes from an older one
	StEpochUsageCheckpointPassedOver = "passed_over"
	// the store could not be read, so the read did not start
	StEpochUsageCheckpointStoreUnreadable = "store_unreadable"
)

// One problem a read had with its stored checkpoints.
type StEpochUsageCheckpointProblem struct {
	Kind         string
	Epoch        uint64
	EarningStart time.Time
	// passed_over: the end of reading of the checkpoint not used
	Through time.Time
	// passed_over and store_unreadable: why
	Err error
}

// Durable checkpoints of epoch usage reads, by key. Checkpoints are written
// once each and never replaced; a key's newest is the one read furthest.
type StEpochUsageCheckpointStore interface {
	// The ends of reading of the checkpoints stored under key, newest first,
	// without reading their bytes. None stored is an empty list; a store that
	// cannot be read is an error, never an empty list.
	Throughs(ctx context.Context, key string) ([]time.Time, error)
	// The bytes of key's checkpoint through through; ok is false when it is
	// not stored any more.
	Read(ctx context.Context, key string, through time.Time) (data []byte, ok bool, err error)
	// Stores data as key's checkpoint through through. One already stored is
	// kept, since it holds the same totals, unless replace says that it cannot
	// be used.
	Put(ctx context.Context, key string, through time.Time, data []byte, replace bool) error
}

// One epoch's usage, read through its checkpoints.
type StEpochUsageRead struct {
	// one usage per client, in client id order
	Usages []*StProviderUsage
	// the epoch's extender pool; nil for an epoch the amendment does not cover
	Pool *StEpochExtenderPool
	// with a split: each client's usage of the contracts that closed before
	// it, in client id order
	Before []*StProviderUsage
	// the close-time end of what is read: the epoch's end once whole
	Through time.Time
	// where this read started: its checkpoint's end, or the earning start
	ResumedFrom time.Time
	// the slices and rows this read read itself
	Slices int
	Rows   int
}

// One epoch's running totals through a slice boundary.
type stEpochUsageCheckpoint struct {
	fingerprint  string
	epoch        uint64
	earningStart time.Time
	span         time.Duration
	plain        bool
	through      time.Time
	// rows and slices read into it, by every read that built it
	rows   uint64
	slices uint64
	usage  *stEpochAmendedUsage
	// each client's usage through the cut, held once through has reached it
	hasBefore bool
	before    map[server.Id]*StProviderUsage
}

// GetStEpochUsageCheckpointed reads spec's epoch through endTime, its whole
// earning window, in slices of slicing.Span from the newest checkpoint of the
// same inputs in slicing.Checkpoints, saving its progress there as it goes:
// the totals of GetStEpochAmendedUsageAtEpoch's read of the same window, and
// with a split, each client's usage before it as
// GetStEpochAmendedUsageSplitInSlices returns it. A read that fails, or that
// its context ends, keeps its checkpoint, and the next read resumes it.
func GetStEpochUsageCheckpointed(ctx context.Context, spec *StEpochUsageSpec, endTime time.Time, slicing StEpochUsageSlices) (*StEpochUsageRead, error) {
	if !spec.StartTime.Before(endTime) {
		return nil, fmt.Errorf("invalid subnet usage window")
	}
	readStart := time.Now()
	progress, err := advanceStEpochUsage(ctx, spec, &endTime, endTime, slicing)
	if err != nil {
		return nil, err
	}
	checkpoint := progress.checkpoint
	if !checkpoint.through.Equal(*progress.earningEnd) {
		return nil, fmt.Errorf("epoch %d usage read through %s, short of its end %s", spec.Epoch, checkpoint.through.UTC().Format(time.RFC3339Nano), progress.earningEnd.UTC().Format(time.RFC3339Nano))
	}
	read := &StEpochUsageRead{Through: checkpoint.through, ResumedFrom: progress.resumedFrom, Slices: progress.slices, Rows: progress.rows}
	read.Usages, read.Pool = checkpoint.usage.result()
	if checkpoint.plain {
		read.Pool = nil
	}
	if spec.Split != nil {
		if !checkpoint.hasBefore {
			return nil, fmt.Errorf("epoch %d usage read holds no totals before its split", spec.Epoch)
		}
		read.Before = stEpochUsageSorted(checkpoint.before)
	}
	glog.Infof("[st]epoch %d usage read through its checkpoints: %d closed contracts in %d slices for %d providers in %s, resumed from %s (%d contracts in %d slices in all)\n",
		spec.Epoch, progress.rows, progress.slices, len(read.Usages), time.Since(readStart).Round(time.Millisecond), progress.resumedFrom.UTC().Format(time.RFC3339), checkpoint.rows, checkpoint.slices)
	return read, nil
}

// AdvanceStEpochUsageCheckpoint reads spec's epoch forward from the newest
// checkpoint of the same inputs to the last slice boundary at or before until,
// or to endTime when it is known and until reaches it, and saves the
// checkpoint. through is where the checkpoint ends, and done reports that it
// holds the whole epoch. The caller keeps until behind every close time that
// can still be written.
func AdvanceStEpochUsageCheckpoint(ctx context.Context, spec *StEpochUsageSpec, endTime *time.Time, until time.Time, slicing StEpochUsageSlices) (through time.Time, done bool, returnErr error) {
	if endTime != nil && !spec.StartTime.Before(*endTime) {
		return time.Time{}, false, fmt.Errorf("invalid subnet usage window")
	}
	if slicing.Checkpoints == nil || slicing.Checkpoints.Store == nil {
		return time.Time{}, false, errors.New("st epoch usage: a precompute needs a checkpoint store")
	}
	readStart := time.Now()
	progress, err := advanceStEpochUsage(ctx, spec, endTime, until, slicing)
	if err != nil {
		return time.Time{}, false, err
	}
	checkpoint := progress.checkpoint
	done = progress.earningEnd != nil && checkpoint.through.Equal(*progress.earningEnd)
	if 0 < progress.slices {
		glog.Infof("[st]epoch %d usage checkpoint through %s: %d closed contracts in %d slices in %s, resumed from %s (%d contracts in %d slices in all)\n",
			spec.Epoch, checkpoint.through.UTC().Format(time.RFC3339), progress.rows, progress.slices, time.Since(readStart).Round(time.Millisecond), progress.resumedFrom.UTC().Format(time.RFC3339), checkpoint.rows, checkpoint.slices)
	}
	return checkpoint.through, done, nil
}

// StEpochUsageCheckpointThrough is where the newest stored checkpoint of
// spec's read ends, from the store's listing alone, and the earning start the
// read's slices are cut from. ok is false when none is stored.
func StEpochUsageCheckpointThrough(ctx context.Context, spec *StEpochUsageSpec, slicing StEpochUsageSlices) (through time.Time, earningStart time.Time, ok bool, returnErr error) {
	if slicing.Checkpoints == nil || slicing.Checkpoints.Store == nil || slicing.Span <= 0 {
		return time.Time{}, time.Time{}, false, errors.New("st epoch usage: no checkpoint store or slice span")
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	earningStart, _ = stEpochUsageEarningWindow(transition, spec.StartTime, nil)
	plain := !spec.Amendment.InForce(spec.Epoch)
	key := stEpochUsageCheckpointKey(spec.Epoch, stEpochUsageFingerprint(spec, slicing.Checkpoints.Scope, earningStart, slicing.Span, plain))
	throughs, err := stEpochUsageStoreRead(ctx, slicing, func(ctx context.Context) ([]time.Time, error) {
		return slicing.Checkpoints.Store.Throughs(ctx, key)
	})
	if err != nil {
		return time.Time{}, earningStart, false, slicing.Checkpoints.unreadable(ctx, spec.Epoch, earningStart, err)
	}
	if len(throughs) == 0 {
		return time.Time{}, earningStart, false, nil
	}
	return throughs[0], earningStart, true, nil
}

// ErrStEpochUsageCheckpointStore is a read that did not start because its
// stored checkpoints could not be read. Its owner tries again: the checkpoints
// are most likely still there, and a root's build publishes its rows to the
// same store.
var ErrStEpochUsageCheckpointStore = errors.New("st epoch usage: the checkpoint store cannot be read")

// How many of a key's checkpoints a read may fail to get before it asks whether
// the store answers at all (stEpochUsageStoreAnswers).
const stEpochUsageCheckpointUnreadMax = 2

// How long a read goes on trying older checkpoints while the store answers but
// they cannot be got. A failing get returns at once; one that hangs takes its
// whole timeout, and a hundred of those would outlast a commit window.
var stEpochUsageCheckpointOlderTimeout = 10 * time.Minute

func (self *StEpochUsageCheckpoints) report(problem *StEpochUsageCheckpointProblem) {
	if self.Report != nil {
		self.Report(problem)
	}
}

// Reports a store that could not be read, unless it is the read that ended,
// and returns the read's error.
func (self *StEpochUsageCheckpoints) unreadable(ctx context.Context, epoch uint64, earningStart time.Time, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	glog.Errorf("[st]epoch %d usage checkpoints could not be read, so the epoch is not read: %s\n", epoch, err)
	self.report(&StEpochUsageCheckpointProblem{Kind: StEpochUsageCheckpointStoreUnreadable, Epoch: epoch, EarningStart: earningStart, Err: err})
	return fmt.Errorf("%w: epoch %d: %w", ErrStEpochUsageCheckpointStore, epoch, err)
}

// Reads from the checkpoint store up to slicing.Attempts times, RetryDelay
// apart, as a slice is read, each try within its own timeout.
func stEpochUsageStoreRead[R any](ctx context.Context, slicing StEpochUsageSlices, read func(ctx context.Context) (R, error)) (R, error) {
	for attempt := 1; ; attempt++ {
		result, err := func() (R, error) {
			readCtx, cancel := context.WithTimeout(ctx, stEpochUsageCheckpointReadTimeout)
			defer cancel()
			return read(readCtx)
		}()
		if err == nil || ctx.Err() != nil || max(1, slicing.Attempts) <= attempt {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(slicing.RetryDelay):
		}
	}
}

// Whether the checkpoint store answers reads: it is asked for the checkpoint
// that ends at the read's start, which no read ever saves, so a store that
// answers says there is none.
func stEpochUsageStoreAnswers(ctx context.Context, key string, blank *stEpochUsageCheckpoint, slicing StEpochUsageSlices) error {
	_, err := stEpochUsageStoreRead(ctx, slicing, func(ctx context.Context) (bool, error) {
		_, ok, err := slicing.Checkpoints.Store.Read(ctx, key, blank.earningStart)
		return ok, err
	})
	return err
}

// Finds where a read of blank's inputs starts: at the newest stored checkpoint
// it can use, at an older one when a newer cannot be used, and at blank, the
// epoch's start, only once the store was read and holds none it can use. A
// store that cannot be read is ErrStEpochUsageCheckpointStore. passedOver holds
// the ends of the newer checkpoints it could not use, in nanoseconds: the read
// saves those again when it reaches them.
//
// Checkpoints that cannot be got while the store answers other reads are
// themselves unreadable. They are tried once more, and the older ones after
// them, for up to stEpochUsageCheckpointOlderTimeout, and are then passed over
// like damaged ones, so two bad objects never keep an epoch from being read.
func findStEpochUsageStart(ctx context.Context, key string, blank *stEpochUsageCheckpoint, newReader func() *stEpochAmendedUsage, earningEnd *time.Time, cut *time.Time, slicing StEpochUsageSlices) (start *stEpochUsageCheckpoint, passedOver map[int64]bool, returnErr error) {
	checkpoints := slicing.Checkpoints
	throughs, err := stEpochUsageStoreRead(ctx, slicing, func(ctx context.Context) ([]time.Time, error) {
		return checkpoints.Store.Throughs(ctx, key)
	})
	if err != nil {
		return nil, nil, checkpoints.unreadable(ctx, blank.epoch, blank.earningStart, err)
	}
	passedOver = map[int64]bool{}
	passOver := func(through time.Time, err error) {
		passedOver[through.UnixNano()] = true
		glog.Errorf("[st]epoch %d usage checkpoint through %s is not used; trying the one before it: %s\n", blank.epoch, through.UTC().Format(time.RFC3339), err)
		checkpoints.report(&StEpochUsageCheckpointProblem{Kind: StEpochUsageCheckpointPassedOver, Epoch: blank.epoch, EarningStart: blank.earningStart, Through: through, Err: err})
	}
	// tries each checkpoint not passed over yet, newest first, until one can be
	// used or unreadMax could not be got
	unread := map[int64]error{}
	try := func(ctx context.Context, slicing StEpochUsageSlices, unreadMax int) *stEpochUsageCheckpoint {
		clear(unread)
		for _, through := range throughs {
			if passedOver[through.UnixNano()] {
				continue
			}
			var data []byte
			var ok bool
			_, err := stEpochUsageStoreRead(ctx, slicing, func(ctx context.Context) (bool, error) {
				var err error
				data, ok, err = checkpoints.Store.Read(ctx, key, through)
				return ok, err
			})
			if err != nil {
				unread[through.UnixNano()] = err
				if ctx.Err() != nil || unreadMax <= len(unread) {
					return nil
				}
				continue
			}
			if !ok {
				// gone since the listing
				continue
			}
			stored, err := decodeStEpochUsageCheckpoint(data, blank, newReader)
			if err == nil && !stored.through.Equal(through) {
				err = fmt.Errorf("it holds the totals through %s", stored.through.UTC().Format(time.RFC3339Nano))
			} else if err == nil && !stored.usableFor(earningEnd, cut) {
				err = errors.New("it does not fit the epoch's window")
			}
			if err == nil {
				return stored
			}
			passOver(through, err)
		}
		return nil
	}
	start = try(ctx, slicing, stEpochUsageCheckpointUnreadMax)
	if start == nil && 0 < len(unread) {
		if err := stEpochUsageStoreAnswers(ctx, key, blank, slicing); err != nil {
			return nil, nil, checkpoints.unreadable(ctx, blank.epoch, blank.earningStart, err)
		}
		once := slicing
		once.Attempts = 1
		olderCtx, cancel := context.WithTimeout(ctx, stEpochUsageCheckpointOlderTimeout)
		start = try(olderCtx, once, len(throughs)+1)
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
	}
	for _, through := range throughs {
		if err := unread[through.UnixNano()]; err != nil {
			passOver(through, err)
		}
	}
	if start != nil {
		return start, passedOver, nil
	}
	kind := StEpochUsageCheckpointMissing
	if 0 < len(passedOver) {
		kind = StEpochUsageCheckpointRefused
	}
	glog.Infof("[st]epoch %d usage checkpoints: %d stored, none used; reading from the start\n", blank.epoch, len(throughs))
	checkpoints.report(&StEpochUsageCheckpointProblem{Kind: kind, Epoch: blank.epoch, EarningStart: blank.earningStart})
	return blank, passedOver, nil
}

// What one advance read and where it stands.
type stEpochUsageProgress struct {
	checkpoint   *stEpochUsageCheckpoint
	earningStart time.Time
	// the earning window's end, nil while the epoch's end is unknown
	earningEnd  *time.Time
	resumedFrom time.Time
	slices      int
	rows        int
}

// Reads spec's epoch from its newest usable checkpoint to the last slice
// boundary at or before until, or to the earning window's end when endTime is
// known and until reaches it. It saves the running totals as it goes and once
// more when it stops, finished, failed or cut short, unless a merge refused a
// slice, which leaves no totals to keep.
func advanceStEpochUsage(ctx context.Context, spec *StEpochUsageSpec, endTime *time.Time, until time.Time, slicing StEpochUsageSlices) (*stEpochUsageProgress, error) {
	if slicing.Span <= 0 {
		return nil, errors.New("st epoch usage: a checkpointed read needs a positive slice span")
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	span := slicing.Span
	earningStart, earningEnd := stEpochUsageEarningWindow(transition, spec.StartTime, endTime)
	plain := !spec.Amendment.InForce(spec.Epoch)
	var store StEpochUsageCheckpointStore
	var scope string
	var saveEvery time.Duration
	var saveThrough time.Time
	checkpoints := slicing.Checkpoints
	if checkpoints != nil {
		store, scope, saveEvery, saveThrough = checkpoints.Store, checkpoints.Scope, checkpoints.SaveEvery, checkpoints.SaveThrough
	}
	// whether the totals through a slice end may be saved
	savable := func(through time.Time) bool {
		return saveThrough.IsZero() || !saveThrough.Before(through)
	}
	fingerprint := stEpochUsageFingerprint(spec, scope, earningStart, span, plain)
	key := stEpochUsageCheckpointKey(spec.Epoch, fingerprint)

	// this read's end: the epoch's end once until reaches it, else the last
	// slice boundary at or before until
	target := stEpochUsageGridFloor(earningStart, span, until)
	if earningEnd != nil && (!until.Before(*earningEnd) || earningEnd.Before(target)) {
		target = *earningEnd
	}
	// the split, inside the earning window
	var cut *time.Time
	if spec.Split != nil {
		at := *spec.Split
		if at.Before(earningStart) {
			at = earningStart
		}
		if earningEnd != nil && earningEnd.Before(at) {
			at = *earningEnd
		}
		cut = &at
	}
	newReader := func() *stEpochAmendedUsage {
		if plain {
			return newStEpochPlainUsage(spec.Epoch)
		}
		return newStEpochAmendedUsage(spec.Epoch, spec.Amendment, spec.MeasurementNetworkIds)
	}
	checkpoint := &stEpochUsageCheckpoint{fingerprint: fingerprint, epoch: spec.Epoch, earningStart: earningStart, span: span, plain: plain, through: earningStart, usage: newReader()}
	if cut != nil && !earningStart.Before(*cut) {
		checkpoint.hasBefore, checkpoint.before = true, map[server.Id]*StProviderUsage{}
	}
	var passedOver map[int64]bool
	if store != nil {
		if checkpoint, passedOver, err = findStEpochUsageStart(ctx, key, checkpoint, newReader, earningEnd, cut, slicing); err != nil {
			return nil, err
		}
	}
	progress := &stEpochUsageProgress{checkpoint: checkpoint, earningStart: earningStart, earningEnd: earningEnd, resumedFrom: checkpoint.through}

	saved, lastSave, refused := checkpoint.through, time.Now(), false
	save := func(saveCtx context.Context) {
		if store == nil || refused || !saved.Before(checkpoint.through) || !savable(checkpoint.through) {
			return
		}
		data, err := encodeStEpochUsageCheckpoint(checkpoint)
		if err == nil {
			// a stored one this read could not use would stay the newest and be
			// passed over again, its slices read again by every later read
			err = store.Put(saveCtx, key, checkpoint.through, data, passedOver[checkpoint.through.UnixNano()])
		}
		if err != nil {
			glog.Infof("[st]epoch %d usage checkpoint through %s not saved: %s\n", spec.Epoch, checkpoint.through.UTC().Format(time.RFC3339), err)
			return
		}
		saved, lastSave = checkpoint.through, time.Now()
	}
	defer func() {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stEpochUsageCheckpointFinalSaveTimeout)
		defer cancel()
		save(saveCtx)
	}()

	// the end of the slice that starts at sliceStart
	nextEnd := func(sliceStart time.Time) time.Time {
		sliceEnd := stEpochUsageGridFloor(earningStart, span, sliceStart).Add(span)
		if cut != nil && sliceStart.Before(*cut) && cut.Before(sliceEnd) {
			sliceEnd = *cut
		}
		if target.Before(sliceEnd) {
			sliceEnd = target
		}
		return sliceEnd
	}
	for checkpoint.through.Before(target) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sliceStart := checkpoint.through
		sliceEnd := nextEnd(sliceStart)
		began := time.Now()
		reader, rows, err := readStEpochUsageCheckpointSlice(ctx, spec.Epoch, newReader, sliceStart, sliceEnd, slicing)
		if err != nil {
			return nil, err
		}
		elapsed := time.Since(began)
		if err := checkpoint.usage.merge(reader); err != nil {
			// a merge that refuses may have added part of the slice
			refused = true
			return nil, err
		}
		checkpoint.through = sliceEnd
		checkpoint.rows += uint64(rows)
		checkpoint.slices++
		progress.rows += rows
		progress.slices++
		if cut != nil && sliceEnd.Equal(*cut) {
			checkpoint.hasBefore, checkpoint.before = true, stEpochUsageClone(checkpoint.usage.clientIdUsages)
		}
		// the last savable totals are saved before the read passes the bound
		lastSavable := savable(checkpoint.through) && checkpoint.through.Before(target) && !savable(nextEnd(checkpoint.through))
		if checkpoint.through.Before(target) && (saveEvery <= 0 || saveEvery <= time.Since(lastSave) || lastSavable) {
			save(ctx)
		}
		// the reader's own pace: a stop keeps what is read, saved on the way out
		if pace := slicing.Pace; pace != nil && checkpoint.through.Before(target) {
			if err := pace(sliceStart, elapsed, rows); err != nil {
				return nil, err
			}
		}
	}
	return progress, nil
}

// Reads one slice into a reader of its own, as GetStEpochAmendedUsageInSlices
// reads one: in one snapshot under the role's transaction_timeout, read again
// from nothing up to slicing.Attempts times, a refused row failing at once.
func readStEpochUsageCheckpointSlice(
	ctx context.Context,
	epoch uint64,
	newReader func() *stEpochAmendedUsage,
	sliceStart time.Time,
	sliceEnd time.Time,
	slicing StEpochUsageSlices,
) (*stEpochAmendedUsage, int, error) {
	for attempt := 1; ; attempt++ {
		reader := newReader()
		rows, err := func() (int, error) {
			if hook := stEpochUsageSliceHook; hook != nil {
				if err := hook(sliceStart, attempt, false); err != nil {
					return 0, err
				}
			}
			rows, err := readStEpochAmendedUsageWindow(ctx, reader, sliceStart, sliceEnd, false)
			if err != nil {
				return 0, err
			}
			if hook := stEpochUsageSliceHook; hook != nil {
				if err := hook(sliceStart, attempt, true); err != nil {
					return 0, err
				}
			}
			return rows, nil
		}()
		if err == nil {
			return reader, rows, nil
		}
		var refusal *stEpochUsageRefusal
		if errors.As(err, &refusal) || ctx.Err() != nil || max(1, slicing.Attempts) <= attempt {
			return nil, 0, fmt.Errorf("epoch %d usage slice from %s: %w", epoch, sliceStart.UTC().Format(time.RFC3339), err)
		}
		glog.Infof("[st]epoch %d usage slice from %s failed on attempt %d, read again: %s\n", epoch, sliceStart.UTC().Format(time.RFC3339), attempt, err)
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(slicing.RetryDelay):
		}
	}
}

// The earning window's start, and its end when endTime is known, as
// transition.SnWindow cuts them. Without the end, the start is the epoch's
// start or the cutoff, whichever is later, as SnWindow's is for any window
// that ends after both.
func stEpochUsageEarningWindow(transition *server.ProviderPayoutTransition, startTime time.Time, endTime *time.Time) (time.Time, *time.Time) {
	if endTime != nil {
		start, end := transition.SnWindow(startTime, *endTime)
		return start, &end
	}
	if transition != nil && startTime.Before(transition.Cutoff) {
		return transition.Cutoff, nil
	}
	return startTime, nil
}

// The last slice boundary at or before t: origin plus a whole number of spans,
// and never before origin.
func stEpochUsageGridFloor(origin time.Time, span time.Duration, t time.Time) time.Time {
	if t.Before(origin) {
		return origin
	}
	return origin.Add(t.Sub(origin) / span * span)
}

// Whether a decoded checkpoint can be resumed for a window that ends at
// earningEnd (nil while unknown) and is cut at cut: it ends inside the window,
// on a slice boundary, and holds the totals before the cut exactly when it has
// reached it.
func (self *stEpochUsageCheckpoint) usableFor(earningEnd *time.Time, cut *time.Time) bool {
	if self.through.Before(self.earningStart) || (earningEnd != nil && earningEnd.Before(self.through)) {
		return false
	}
	onGrid := stEpochUsageGridFloor(self.earningStart, self.span, self.through).Equal(self.through)
	atCut := cut != nil && self.through.Equal(*cut)
	atEnd := earningEnd != nil && self.through.Equal(*earningEnd)
	if !onGrid && !atCut && !atEnd {
		return false
	}
	if cut != nil && self.hasBefore == self.through.Before(*cut) {
		return false
	}
	return cut != nil || !self.hasBefore
}

// The inputs a checkpoint belongs to, as a hex sha256: a checkpoint of any
// other inputs is never resumed. A plain epoch's read depends on neither the
// amendment nor the measurement networks, so they are left out of its
// fingerprint.
func stEpochUsageFingerprint(spec *StEpochUsageSpec, scope string, earningStart time.Time, span time.Duration, plain bool) string {
	hash := sha256.New()
	field := func(value string) {
		var size [binary.MaxVarintLen64]byte
		hash.Write(size[:binary.PutUvarint(size[:], uint64(len(value)))])
		hash.Write([]byte(value))
	}
	field(strconv.Itoa(stEpochUsageCheckpointVersion))
	field(scope)
	field(strconv.FormatUint(spec.Epoch, 10))
	field(earningStart.UTC().Format(time.RFC3339Nano))
	field(strconv.FormatInt(int64(span), 10))
	if plain {
		field("plain")
	} else {
		field("amended")
		field(strconv.FormatUint(spec.Amendment.FirstEpoch, 10))
		// the platform endpoints: only when each registration held matters
		clientIds := slices.SortedFunc(maps.Keys(spec.Amendment.PlatformEndpoints), func(a, b server.Id) int { return a.Cmp(b) })
		field(strconv.Itoa(len(clientIds)))
		for _, clientId := range clientIds {
			field(clientId.String())
			held := []string{}
			for _, registration := range spec.Amendment.PlatformEndpoints[clientId] {
				revoked := "-"
				if registration.RevokeTime != nil {
					revoked = registration.RevokeTime.UTC().Format(time.RFC3339Nano)
				}
				held = append(held, registration.RegisterTime.UTC().Format(time.RFC3339Nano)+" "+revoked)
			}
			slices.Sort(held)
			field(strconv.Itoa(len(held)))
			for _, interval := range held {
				field(interval)
			}
		}
		networkIds := []server.Id{}
		for networkId, measured := range spec.MeasurementNetworkIds {
			if measured {
				networkIds = append(networkIds, networkId)
			}
		}
		slices.SortFunc(networkIds, func(a, b server.Id) int { return a.Cmp(b) })
		field(strconv.Itoa(len(networkIds)))
		for _, networkId := range networkIds {
			field(networkId.String())
		}
	}
	if spec.Split != nil {
		field("split " + spec.Split.UTC().Format(time.RFC3339Nano))
	} else {
		field("no split")
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// A checkpoint's key in its store: the epoch, then the fingerprint of its
// inputs.
func stEpochUsageCheckpointKey(epoch uint64, fingerprint string) string {
	return fmt.Sprintf("%d/%s", epoch, fingerprint)
}

// A copy of usages, each entry its own.
func stEpochUsageClone(usages map[server.Id]*StProviderUsage) map[server.Id]*StProviderUsage {
	out := make(map[server.Id]*StProviderUsage, len(usages))
	for clientId, usage := range usages {
		copied := *usage
		out[clientId] = &copied
	}
	return out
}

// The usages in client id order, each its own copy.
func stEpochUsageSorted(usages map[server.Id]*StProviderUsage) []*StProviderUsage {
	out := make([]*StProviderUsage, 0, len(usages))
	for _, usage := range usages {
		copied := *usage
		out = append(out, &copied)
	}
	slices.SortFunc(out, func(a, b *StProviderUsage) int { return a.ClientId.Cmp(b.ClientId) })
	return out
}

// ---------------------------------------------------------------------------
// Encoding: a magic line, then varints and 16-byte ids in a fixed order, every
// list sorted, then the sha256 of all of it, the whole gzipped.
// ---------------------------------------------------------------------------

type stEpochUsageCheckpointWriter struct {
	buffer bytes.Buffer
}

func (self *stEpochUsageCheckpointWriter) uvarint(value uint64) {
	var encoded [binary.MaxVarintLen64]byte
	self.buffer.Write(encoded[:binary.PutUvarint(encoded[:], value)])
}

func (self *stEpochUsageCheckpointWriter) varint(value int64) {
	var encoded [binary.MaxVarintLen64]byte
	self.buffer.Write(encoded[:binary.PutVarint(encoded[:], value)])
}

func (self *stEpochUsageCheckpointWriter) id(id server.Id) {
	self.buffer.Write(id[:])
}

func (self *stEpochUsageCheckpointWriter) text(value string) {
	self.uvarint(uint64(len(value)))
	self.buffer.WriteString(value)
}

func (self *stEpochUsageCheckpointWriter) flag(value bool) {
	if value {
		self.uvarint(1)
	} else {
		self.uvarint(0)
	}
}

func (self *stEpochUsageCheckpointWriter) usages(usages map[server.Id]*StProviderUsage) {
	self.uvarint(uint64(len(usages)))
	for _, usage := range stEpochUsageSorted(usages) {
		self.id(usage.ClientId)
		self.id(usage.NetworkId)
		self.varint(usage.PayoutByteCount)
	}
}

func encodeStEpochUsageCheckpoint(checkpoint *stEpochUsageCheckpoint) ([]byte, error) {
	out := &stEpochUsageCheckpointWriter{}
	out.buffer.WriteString(stEpochUsageCheckpointMagic)
	out.uvarint(stEpochUsageCheckpointVersion)
	out.text(checkpoint.fingerprint)
	out.uvarint(checkpoint.epoch)
	out.varint(checkpoint.earningStart.UnixNano())
	out.varint(int64(checkpoint.span))
	out.flag(checkpoint.plain)
	out.varint(checkpoint.through.UnixNano())
	out.uvarint(checkpoint.rows)
	out.uvarint(checkpoint.slices)
	usage := checkpoint.usage
	out.usages(usage.clientIdUsages)
	if !checkpoint.plain {
		pool := &usage.pool
		for _, bytes := range []ByteCount{pool.IntraPlatform, pool.IntraNetwork, pool.UnfundedBytes, pool.MeasurementBytes} {
			out.varint(bytes)
		}
		for _, count := range []uint64{pool.Contracts, pool.UnfundedContracts, pool.MeasurementContracts} {
			out.uvarint(count)
		}
		payers := slices.SortedFunc(maps.Keys(usage.payerNetworkIds), func(a, b server.Id) int { return a.Cmp(b) })
		out.uvarint(uint64(len(payers)))
		for _, networkId := range payers {
			out.id(networkId)
		}
		pooled := slices.SortedFunc(maps.Keys(pool.ClientIdPooledBytes), func(a, b server.Id) int { return a.Cmp(b) })
		out.uvarint(uint64(len(pooled)))
		for _, clientId := range pooled {
			out.id(clientId)
			out.varint(pool.ClientIdPooledBytes[clientId])
		}
	}
	out.flag(checkpoint.hasBefore)
	if checkpoint.hasBefore {
		out.usages(checkpoint.before)
	}
	digest := sha256.Sum256(out.buffer.Bytes())
	out.buffer.Write(digest[:])

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(out.buffer.Bytes()); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

type stEpochUsageCheckpointReader struct {
	data []byte
	err  error
}

func (self *stEpochUsageCheckpointReader) fail(format string, args ...any) {
	if self.err == nil {
		self.err = fmt.Errorf(format, args...)
	}
}

func (self *stEpochUsageCheckpointReader) uvarint() uint64 {
	if self.err != nil {
		return 0
	}
	value, size := binary.Uvarint(self.data)
	if size <= 0 {
		self.fail("checkpoint: a truncated or overlong number")
		return 0
	}
	self.data = self.data[size:]
	return value
}

func (self *stEpochUsageCheckpointReader) varint() int64 {
	if self.err != nil {
		return 0
	}
	value, size := binary.Varint(self.data)
	if size <= 0 {
		self.fail("checkpoint: a truncated or overlong number")
		return 0
	}
	self.data = self.data[size:]
	return value
}

func (self *stEpochUsageCheckpointReader) id() server.Id {
	var id server.Id
	if self.err != nil {
		return id
	}
	if len(self.data) < len(id) {
		self.fail("checkpoint: a truncated id")
		return id
	}
	copy(id[:], self.data)
	self.data = self.data[len(id):]
	return id
}

func (self *stEpochUsageCheckpointReader) text() string {
	size := self.uvarint()
	if self.err != nil {
		return ""
	}
	if uint64(len(self.data)) < size {
		self.fail("checkpoint: a truncated text")
		return ""
	}
	value := string(self.data[:size])
	self.data = self.data[size:]
	return value
}

func (self *stEpochUsageCheckpointReader) flag() bool {
	switch value := self.uvarint(); value {
	case 0:
		return false
	case 1:
		return true
	default:
		self.fail("checkpoint: a flag of %d", value)
		return false
	}
}

func (self *stEpochUsageCheckpointReader) count() int {
	count := self.uvarint()
	if stEpochUsageCheckpointMaxEntries < count {
		self.fail("checkpoint: a list of %d entries", count)
		return 0
	}
	return int(count)
}

// Reads usages in strictly increasing client id order, each with a
// non-negative total.
func (self *stEpochUsageCheckpointReader) usages() map[server.Id]*StProviderUsage {
	count := self.count()
	usages := make(map[server.Id]*StProviderUsage, count)
	var previous *server.Id
	for range count {
		usage := &StProviderUsage{ClientId: self.id(), NetworkId: self.id(), PayoutByteCount: self.varint()}
		if self.err != nil {
			return nil
		}
		if (previous != nil && !previous.Less(usage.ClientId)) || usage.PayoutByteCount < 0 {
			self.fail("checkpoint: usages out of order or negative")
			return nil
		}
		previous = &usage.ClientId
		usages[usage.ClientId] = usage
	}
	return usages
}

// Decodes a checkpoint and requires the identity of want: its version,
// fingerprint, epoch, earning start, span and kind. newReader makes the
// reader its totals go into.
func decodeStEpochUsageCheckpoint(data []byte, want *stEpochUsageCheckpoint, newReader func() *stEpochAmendedUsage) (*stEpochUsageCheckpoint, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	if len(raw) < len(stEpochUsageCheckpointMagic)+sha256.Size || !bytes.HasPrefix(raw, []byte(stEpochUsageCheckpointMagic)) {
		return nil, errors.New("checkpoint: not a usage checkpoint")
	}
	body, digest := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], digest) {
		return nil, errors.New("checkpoint: its digest does not match")
	}
	in := &stEpochUsageCheckpointReader{data: body[len(stEpochUsageCheckpointMagic):]}
	if version := in.uvarint(); in.err == nil && version != stEpochUsageCheckpointVersion {
		return nil, fmt.Errorf("checkpoint: version %d, not %d", version, stEpochUsageCheckpointVersion)
	}
	checkpoint := &stEpochUsageCheckpoint{fingerprint: in.text(), epoch: in.uvarint()}
	checkpoint.earningStart = time.Unix(0, in.varint()).UTC()
	checkpoint.span = time.Duration(in.varint())
	checkpoint.plain = in.flag()
	checkpoint.through = time.Unix(0, in.varint()).UTC()
	checkpoint.rows, checkpoint.slices = in.uvarint(), in.uvarint()
	if in.err != nil {
		return nil, in.err
	}
	if checkpoint.fingerprint != want.fingerprint || checkpoint.epoch != want.epoch || !checkpoint.earningStart.Equal(want.earningStart) || checkpoint.span != want.span || checkpoint.plain != want.plain {
		return nil, errors.New("checkpoint: another read's inputs")
	}
	usage := newReader()
	usage.clientIdUsages = in.usages()
	if !checkpoint.plain {
		pool := &usage.pool
		pool.IntraPlatform, pool.IntraNetwork, pool.UnfundedBytes, pool.MeasurementBytes = in.varint(), in.varint(), in.varint(), in.varint()
		pool.Contracts, pool.UnfundedContracts, pool.MeasurementContracts = in.uvarint(), in.uvarint(), in.uvarint()
		for range in.count() {
			usage.payerNetworkIds[in.id()] = true
		}
		var previous *server.Id
		for range in.count() {
			clientId := in.id()
			bytes := in.varint()
			if in.err == nil && ((previous != nil && !previous.Less(clientId)) || bytes < 0) {
				in.fail("checkpoint: pooled bytes out of order or negative")
			}
			previous = &clientId
			pool.ClientIdPooledBytes[clientId] = bytes
		}
		if pool.IntraPlatform < 0 || pool.IntraNetwork < 0 || pool.UnfundedBytes < 0 || pool.MeasurementBytes < 0 {
			in.fail("checkpoint: negative pool bytes")
		}
	}
	checkpoint.hasBefore = in.flag()
	if checkpoint.hasBefore {
		checkpoint.before = in.usages()
	}
	if in.err == nil && len(in.data) != 0 {
		in.fail("checkpoint: %d bytes past its end", len(in.data))
	}
	if in.err != nil {
		return nil, in.err
	}
	checkpoint.usage = usage
	return checkpoint, nil
}
