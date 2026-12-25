package sidecarrestore

// A deleted account's hosted storage, deleted (DESIGN.md §11.13.1's delete row and §21.9, which both build on "a
// network's deletion deletes its evs data"; §11.12's shred phases; owner decisions 133 and 526). The evs job
// network.deleted_storage, queued by the account's deletion in its own transaction, which first reads what leads to the
// storage from the rows it then removes (model/deleted_network_storage_model.go):
//
//	repos     reads the repos the network's verified log names, the log held to the head the deletion found, and
//	          moves each to shredding{the network's deletion id} by If-Match with no signer, and queues evs.shred for
//	          it, again on every run until it ends, so a kill between the two loses nothing. One a create, a move or a
//	          merge left open goes too: its network is gone, so nobody can finish it (the core's step for that,
//	          sidecar.EvsRepoShreddingOfGoneNetwork, which evs refuses). It looks again each RecheckInterval, and once
//	          every repo is shredded, moved away with nothing of it left here, another network's, or held at the
//	          shred's step 4, the log stage follows it in the transaction that ends it. evs queues a moved repo's frees
//	          only once repo/ says moved, so a kill between the two leaves its content with nothing on the way to
//	          delete it: a moved repo with an object left has them queued here again, under its migration
//	log       deletes the Redis keys api kept for the log, the network's delegation keys, projrows/ and proj/ on the
//	          first cluster, then the rows the nightly count may have written since the deletion
//	sidecars  deletes the gkm objects of the devices its args name
//	arrival   for a network that lives: deletes the half written log of a move that ended (model/network_log_arrival.go),
//	          the move read again before each page. A log with an entry or a Genesis that the move never wrote stays
//
// A preservation hold blocks and delays none of what the person asked for (owner decisions 133, 184): it is not read
// before a repo moves or its shred is queued, so the keys go on the day they go without one, whenever it was placed. It
// keeps only what they leave: the shred stops at its step 4 with the ciphertext until the hold ends and then goes on by
// itself, and the log and the devices' objects, which hold no secret key, wait for the hold's end, read again before
// each DELETE; there a hold read that fails deletes nothing.
//
// What stops a run, nothing deleted: a network whose row is there, which was not deleted or which a restore brought
// back, and one with no record of a deletion, which a restore lost (QD-813: §19.10's own path has those, orphan_logs.go).
// Both end the job. While sidecar.yml's reseed or restore_hold is on it waits (PausedRecheckInterval). No other switch
// stops it: quota.downgrade_grace_delete's mode is a plan's end's, not a deletion's the person asked for.
//
// A repo that does not read stops only itself: the others go, and the run's error has the queue run it again. A log
// that does not read, or does not reach the head the deletion found, names no repo to trust, so nothing is shredded by
// it and the run fails until it reads. A log with no entry left, where the deletion found a head, is one somebody else
// removed: its repos cannot be named, so the request stays, looks again each StuckRecheckInterval, and the operator's
// count names it (DeletedNetworkStorageSurvey.LogMissing).
//
// Accounts deleted before the job existed have their logs still on the first cluster and no row that leads to them.
// SurveyDeletedNetworkStorage finds them by the logs and counts, changing nothing; QueueDeletedNetworkStorage queues
// the job for those it names, which only the operator does (sidecarctl network deleted-storage). Their devices' ids
// went with their rows, so those devices' gkm objects, public keys and sealed Welcome pointers, stay.
//
// Every run is idempotent: it rereads what it changes and moves each repo once by If-Match.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

var (
	// Args that name no stage or network: no run of them can succeed, and none touched anything.
	ErrDeletedNetworkStorageArgs = errors.New("network.deleted_storage args invalid")
	// Deps or settings no run can use: nothing was touched.
	ErrDeletedNetworkStorageDeps = errors.New("network.deleted_storage deps invalid")
)

// The run stopped before a repo's write, which was not made: sidecar.yml paused it, or the network is on record as
// deleted no longer.
var errDeletedNetworkStoragePaused = errors.New("a reseed or a restore hold is on, or the network is back")

// The job's tunables.
type DeletedNetworkStorageJobSettings struct {
	// How long the repos stage waits before it looks again while a shred has not ended: 15 min, past the 10 min 20 s
	// a shred takes from its move to its tombstone (§11.12's steps 1 and 6).
	RecheckInterval time.Duration
	// How long it waits while all that is left is a repo in a state no move takes: a day.
	StuckRecheckInterval time.Duration
	// How long after a deletion the survey leaves it out where nothing of the job is in the queue: 3 days, well past the
	// at most 26 h its own job takes, so the count never takes a deletion that is just ending for one that never began.
	SurveySettleInterval time.Duration
	// How long a stage waits while a reseed or restore hold is on: 10 min.
	PausedRecheckInterval time.Duration
	// When to look again at a hold with no trusted end: 1 h.
	HoldRecheckInterval time.Duration
	// The most keys one LIST returns.
	ListPageCount int
	// How many times a repo/ write is tried again after its If-Match lost or its answer was lost: 8.
	RepoTransitionRetryCount int
	// The XFS block size the job prices its P0 writes at: evs's own setting.
	PriceBlockByteCount int64
	// The bound of the Redis calls that delete a network's keys: 5 s.
	RedisTimeout time.Duration
	// How long one run may take: 30 min.
	RunMaxTime time.Duration
}

func DefaultDeletedNetworkStorageJobSettings() *DeletedNetworkStorageJobSettings {
	return &DeletedNetworkStorageJobSettings{
		RecheckInterval:          15 * time.Minute,
		StuckRecheckInterval:     24 * time.Hour,
		PausedRecheckInterval:    10 * time.Minute,
		SurveySettleInterval:     3 * 24 * time.Hour,
		HoldRecheckInterval:      time.Hour,
		ListPageCount:            1000,
		RepoTransitionRetryCount: 8,
		PriceBlockByteCount:      evsservice.DefaultEvsSettings().PriceBlockByteCount,
		RedisTimeout:             5 * time.Second,
		RunMaxTime:               model.DefaultDeletedNetworkStorageSettings().RunMaxTime,
	}
}

// A wait that is not positive would run a stage without pause, and a count that is not positive reads nothing.
func (self *DeletedNetworkStorageJobSettings) validate() error {
	switch {
	case self.RecheckInterval <= 0, self.StuckRecheckInterval <= 0, self.PausedRecheckInterval <= 0, self.HoldRecheckInterval <= 0:
		return fmt.Errorf("%w: an interval that is not positive", ErrDeletedNetworkStorageDeps)
	case self.SurveySettleInterval < 0:
		return fmt.Errorf("%w: a settle interval under zero", ErrDeletedNetworkStorageDeps)
	case self.ListPageCount <= 0, self.RepoTransitionRetryCount < 0:
		return fmt.Errorf("%w: a count that is not positive", ErrDeletedNetworkStorageDeps)
	case self.RedisTimeout <= 0, self.RunMaxTime < 0:
		return fmt.Errorf("%w: a bound that is not positive", ErrDeletedNetworkStorageDeps)
	}
	return nil
}

// What the job, and the survey, run on.
type DeletedNetworkStorageDeps struct {
	// every cluster: the first holds proj/, projrows/, place/, hold/ and gkm's per-device objects
	Blobs sidecar.BlobStore
	// where the stages and the shreds are queued
	Tasks sidecar.Tasks
	// the process's write budget, every write P0 on it; required by the job, not by the survey, which writes nothing
	Budget sidecar.WriteBudget
	// the holds read before a repo counts held and before each delete; nil reads through a set of the run's own
	Holds *sidecar.HoldSet
	// the clock the job and its hold reads are timed by; nil is real time
	Clock sidecar.Clock
	// the log sequencer that reads a network's repos; nil for the worker's (model.CurrentWorkerConfigLogSequencer)
	Sequencer *model.ConfigLogSequencer
	// whether sidecar.yml's reseed or restore_hold is on; nil reads as off
	Paused func() bool
	// the job's requests still in the queue, waiting or running; required by the survey, not by the job
	Pending func(ctx context.Context) ([]*sidecar.TaskRequest, error)
	// nil for the defaults
	Settings *DeletedNetworkStorageJobSettings
}

func (self *DeletedNetworkStorageDeps) clockOrReal() sidecar.Clock {
	if self.Clock == nil {
		return sidecar.RealClock{}
	}
	return self.Clock
}

// One run's state.
type deletedNetworkStorageRun struct {
	ctx          context.Context
	deps         *DeletedNetworkStorageDeps
	settings     *DeletedNetworkStorageJobSettings
	args         *model.DeletedNetworkStorageArgs
	clock        sidecar.Clock
	now          time.Time
	firstCluster sidecar.BlobCluster
	holds        *sidecar.HoldSet
	priceTable   *evsservice.PriceTable
}

func (self *deletedNetworkStorageRun) schedule(args *model.DeletedNetworkStorageArgs, runAt time.Time) error {
	return self.deps.Tasks.Schedule(self.ctx, args.Request(runAt, self.settings.RunMaxTime))
}

// Queues the run's own request again at runAt: the same args under the same once key.
func (self *deletedNetworkStorageRun) again(runAt time.Time) error {
	return self.schedule(self.args, runAt)
}

func (self *deletedNetworkStorageRun) paused() bool {
	return self.deps.Paused != nil && self.deps.Paused()
}

// One run of the job (see the file header).
func RunDeletedNetworkStorageJob(ctx context.Context, deps *DeletedNetworkStorageDeps, argsBytes []byte) error {
	args, err := model.ParseDeletedNetworkStorageArgs(argsBytes)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDeletedNetworkStorageArgs, err)
	}
	if deps == nil || deps.Blobs == nil || deps.Tasks == nil || deps.Budget == nil {
		return fmt.Errorf("%w: no blobs, tasks or write budget", ErrDeletedNetworkStorageDeps)
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultDeletedNetworkStorageJobSettings()
	}
	if err := settings.validate(); err != nil {
		return err
	}
	clock := deps.clockOrReal()
	run := &deletedNetworkStorageRun{ctx: ctx, deps: deps, settings: settings, args: args, clock: clock, now: clock.Now().UTC(), holds: deps.Holds}
	if run.paused() {
		// the rows and the stores may not be what they were: nothing is judged by them
		return run.again(run.now.Add(settings.PausedRecheckInterval))
	}
	var arrival *model.NetworkLogArrival
	if args.Stage == model.DeletedNetworkStorageStageArrival {
		// the network lives: its move alone says that what lies here is no log of it
		if arrival, err = model.GetNetworkLogArrival(ctx, args.NetworkId); err != nil {
			return err
		}
		if !arrival.Clearing() {
			return nil
		}
	} else {
		records, err := model.GetDeletedNetworkRecords(ctx, []server.Id{args.NetworkId})
		if err != nil {
			return err
		}
		if !records[0].Deleted() {
			glog.Infof("[dnc][storage]%s is not on record as deleted, or is back: its hosted storage stays\n", args.NetworkId)
			return nil
		}
	}
	if startTime := time.UnixMilli(args.StartMs).UTC(); run.now.Before(startTime) {
		// early, as a run the queue gave sooner
		return run.again(startTime)
	}
	if run.firstCluster, err = deps.Blobs.FirstCluster(); err != nil {
		return err
	}
	if run.holds == nil {
		run.holds = sidecar.NewHoldSet(deps.Blobs, clock, nil)
	}
	if run.priceTable, err = evsservice.DefaultPriceTable(settings.PriceBlockByteCount); err != nil {
		return err
	}
	switch args.Stage {
	case model.DeletedNetworkStorageStageRepos:
		return run.repos()
	case model.DeletedNetworkStorageStageLog:
		return run.log()
	case model.DeletedNetworkStorageStageArrival:
		return run.arrival(arrival)
	default:
		return run.sidecars()
	}
}

func (self *DeletedNetworkStorageDeps) sequencer() (*model.ConfigLogSequencer, error) {
	if self.Sequencer != nil {
		return self.Sequencer, nil
	}
	return model.CurrentWorkerConfigLogSequencer()
}

func surveyDowngradeGraceUnread(ctx context.Context, deps *DeletedNetworkStorageDeps) (int, []*DowngradeGraceUnread, error) {
	if !server.SidecarMg2Linked() {
		// a binary without MG2 has no graces to read
		return 0, nil, nil
	}
	sequencer, err := deps.sequencer()
	if err != nil {
		return 0, nil, err
	}
	return SurveyDowngradeGraceUnread(ctx, sequencer, deps.clockOrReal().Now(), nil)
}

// The run of the plan's end's job that judges a repo for this one (repoState): it only reads.
func (self *DeletedNetworkStorageDeps) states(ctx context.Context, holds *sidecar.HoldSet) *downgradeGraceDeleteRun {
	return &downgradeGraceDeleteRun{ctx: ctx, deps: &DowngradeGraceDeleteDeps{Blobs: self.Blobs}, holds: holds}
}

// The repos the network's log names, the log held to the head the deletion found; hasLog false where no object of it is
// left (see the file header), model.ErrDowngradeGraceLogUnread where some are and none is an entry.
func deletedNetworkRepoIds(ctx context.Context, deps *DeletedNetworkStorageDeps, firstCluster sidecar.BlobCluster, networkId server.Id, head *model.NetworkAclHead) (repoIds []sidecar.Id, hasLog bool, returnErr error) {
	infos, _, err := firstCluster.List(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId)), "", 1)
	if err != nil {
		return nil, false, err
	}
	if len(infos) == 0 {
		return nil, false, nil
	}
	sequencer, err := deps.sequencer()
	if err != nil {
		return nil, true, err
	}
	repoIds, err = model.DowngradeGraceRepoIds(ctx, sequencer, &model.DowngradeGraceDue{NetworkId: networkId, Head: head})
	return repoIds, true, err
}

// The repos stage.
func (self *deletedNetworkStorageRun) repos() error {
	networkId := self.args.NetworkId
	deletionId := model.DeletedNetworkDeletionId(networkId)
	repoIds, hasLog, err := deletedNetworkRepoIds(self.ctx, self.deps, self.firstCluster, networkId, self.args.Head())
	if err != nil {
		return err
	}
	if head := self.args.Head(); !hasLog && head != nil {
		// no repo of it can be named, so what they hold would stay with nobody knowing: the request stays in the queue,
		// where the operator's count finds it, and goes on by itself should the log come back
		glog.Errorf("[dnc][storage]the log of the deleted network %s is missing, its head at the deletion was %d: its repos are unknown and stay\n", networkId, head.Version)
		return self.again(self.now.Add(self.settings.StuckRecheckInterval))
	}
	shreddingCount, stuckCount := 0, 0
	repoErrs := []error{}
	for _, repoId := range repoIds {
		state, err := self.shred(repoId, deletionId)
		switch {
		case errors.Is(err, errDeletedNetworkStoragePaused):
			// repos moved before it shred on; the rest wait for the next look, which reads the rows first
			return self.again(self.now.Add(self.settings.PausedRecheckInterval))
		case self.ctx.Err() != nil:
			return self.ctx.Err()
		case err != nil:
			repoErrs = append(repoErrs, fmt.Errorf("repo %s: %w", sidecar.EvsKeyId(repoId), err))
			continue
		}
		switch state {
		case downgradeGraceRepoShredding, downgradeGraceRepoFreeing:
			shreddingCount += 1
		case downgradeGraceRepoWaiting:
			stuckCount += 1
		}
		// one held at the shred's step 4 is done here as a shredded one is, and nothing says so (owner decision 184)
	}
	if 0 < len(repoErrs) {
		// the others are shredding; the queue runs this again, and its error says what is left
		return fmt.Errorf("deleted network %s: %d of %d repos not reached: %w", networkId, len(repoErrs), len(repoIds), repoErrs[0])
	}
	if 0 < shreddingCount {
		return self.again(self.now.Add(self.settings.RecheckInterval))
	}
	if 0 < stuckCount {
		// a repo/ this build cannot end, as one that names no network: what it holds stays, and the log that names it
		// with it
		glog.Errorf("[dnc][storage]%d repos of the deleted network %s are open in a state nothing here can end: they and its log stay\n", stuckCount, networkId)
		return self.again(self.now.Add(self.settings.StuckRecheckInterval))
	}
	glog.Infof("[dnc][storage]the shreds of the %d repos of the deleted network %s have run: its log goes next\n", len(repoIds), networkId)
	log := *self.args
	log.Stage = model.DeletedNetworkStorageStageLog
	// under this run's own key, in the transaction that ends it: a kill before it runs the repos again over a whole log
	return sidecarhost.ScheduleContinuation(self.ctx, self.deps.Tasks, log.Request(self.now, self.settings.RunMaxTime))
}

// Moves the repo towards its shred and answers what it then comes to for the network.
func (self *deletedNetworkStorageRun) shred(repoId sidecar.Id, deletionId sidecar.Id) (downgradeGraceRepoState, error) {
	networkId := self.args.NetworkId
	read, err := ReadPlacedRepo(self.ctx, self.deps.Blobs, self.firstCluster, networkId, repoId)
	if err != nil {
		return 0, err
	}
	if read.MovedUnder(deletionId) && !read.Shredded() {
		// first, so that no hold read which fails below keeps the keys: queued again after a kill between the move and its
		// queue, it coalesces with the one queued
		if err := QueueRepoShred(self.ctx, self.deps.Tasks, repoId, deletionId, self.now); err != nil {
			return 0, err
		}
	}
	if err := queueMovedFrees(self.ctx, self.deps.Blobs, self.deps.Tasks, networkId, repoId, read, self.now); err != nil {
		return 0, err
	}
	// the plan's end's job judges a repo the same way
	states := self.deps.states(self.ctx, self.holds)
	state, err := states.repoState(networkId, repoId, read)
	if err != nil {
		return 0, err
	}
	move := &RepoShredMove{
		Budget:     self.deps.Budget,
		PriceTable: self.priceTable,
		RetryCount: self.settings.RepoTransitionRetryCount,
		BeforeWrite: func(ctx context.Context, read *EvsRepoRead) error {
			// both read again before each write, so a switch or a restore mid-run stops the run here: the core's step
			// rests on the network being gone
			if self.paused() {
				return errDeletedNetworkStoragePaused
			}
			records, err := model.GetDeletedNetworkRecords(ctx, []server.Id{networkId})
			if err != nil {
				return err
			}
			if !records[0].Deleted() {
				return errDeletedNetworkStoragePaused
			}
			return nil
		},
	}
	if state == downgradeGraceRepoMovable || state == downgradeGraceRepoWaiting {
		if read, err = MoveGoneNetworkRepoToShredding(self.ctx, move, read, networkId, repoId, self.now); err != nil {
			return 0, err
		}
		if read.MovedUnder(deletionId) && !read.Shredded() {
			// moved now: its shred has every step to run, whatever covers it
			return downgradeGraceRepoShredding, QueueRepoShred(self.ctx, self.deps.Tasks, repoId, deletionId, self.now)
		}
		// another writer took it first: what it left decides
		return states.repoState(networkId, repoId, read)
	}
	return state, nil
}

// When to look again under cover: its end, or HoldRecheckInterval on, whichever comes first; a nil cover, which no read
// gave, at the interval.
func (self *deletedNetworkStorageRun) lookAgainAt(cover *sidecar.HoldCover) time.Time {
	recheck := self.now.Add(self.settings.HoldRecheckInterval)
	if cover == nil {
		return recheck
	}
	if expireTime, bounded := cover.ExpireTime(); bounded && expireTime.Before(recheck) {
		return expireTime
	}
	return recheck
}

// What gkm's own deletes run on.
func (self *deletedNetworkStorageRun) gkmDeps() *gkmservice.SidecarObjectsDeleteDeps {
	return &gkmservice.SidecarObjectsDeleteDeps{
		Blobs:  self.deps.Blobs,
		Budget: self.deps.Budget,
		Holds:  self.holds,
		Clock:  self.clock,
		Settings: &gkmservice.SidecarObjectsDeleteSettings{
			ListPageCount:       self.settings.ListPageCount,
			HoldRecheckInterval: self.settings.HoldRecheckInterval,
		},
	}
}

// The log stage. The repos stage queued it once nothing of the repos was left to shred, so nothing reads the log again.
func (self *deletedNetworkStorageRun) log() error {
	networkId := self.args.NetworkId
	if done, err := self.deleteLog(func() (time.Time, bool, error) {
		if err := model.DeleteNetworkLogKeys(self.ctx, networkId, self.settings.RedisTimeout); err != nil {
			return time.Time{}, false, err
		}
		result, err := gkmservice.DeleteDelegationKeys(self.ctx, self.gkmDeps(), sidecar.Id(networkId))
		if err != nil {
			return time.Time{}, false, err
		}
		return result.LookAgainAt, result.Held, nil
	}, nil); err != nil || !done {
		return err
	}
	if err := model.RemoveDeletedNetworkStorageRows(self.ctx, networkId, self.now); err != nil {
		return err
	}
	glog.Infof("[dnc][storage]the hosted storage of the deleted network %s is gone\n", networkId)
	return nil
}

// The arrival stage: the half written log of a move that ended, so that another log of the network may come. No repo,
// key or gate ever knew it.
func (self *deletedNetworkStorageRun) arrival(arrival *model.NetworkLogArrival) error {
	mayClear := func(ctx context.Context) (bool, error) {
		return model.NetworkLogArrivalMayClear(ctx, self.args.NetworkId, arrival.MoveId)
	}
	if may, err := mayClear(self.ctx); err != nil || !may {
		return err
	}
	if alone, err := self.arrivalAlone(arrival); err != nil {
		return err
	} else if !alone {
		// Postgres knows of no log here, as after a restore whose head was refused. What lies there may be the only log of
		// a network that lives, so it stays, and no other comes in until somebody looked
		glog.Errorf("[dnc][storage]%s's log holds more than its ended move wrote: it stays\n", self.args.NetworkId)
		return self.again(self.now.Add(self.settings.StuckRecheckInterval))
	}
	if done, err := self.deleteLog(nil, mayClear); err != nil || !done {
		return err
	}
	if err := model.NetworkLogArrivalCleared(self.ctx, self.args.NetworkId, arrival.MoveId); err != nil {
		return err
	}
	glog.Infof("[dnc][storage]what an ended move left of %s's log is gone\n", self.args.NetworkId)
	return nil
}

// Whether the network's log here holds nothing but what the ended move wrote: no entry past the tip that api reserved for
// it, and no Genesis but its own.
func (self *deletedNetworkStorageRun) arrivalAlone(arrival *model.NetworkLogArrival) (bool, error) {
	networkId := sidecar.Id(self.args.NetworkId)
	past, _, err := self.firstCluster.List(
		self.ctx,
		sidecar.ConfigEntryKeyPrefix(networkId),
		sidecar.ConfigEntryKey(networkId, arrival.Tip.GetVersion()),
		1,
	)
	if err != nil || 0 < len(past) {
		return false, err
	}
	genesis, err := self.firstCluster.Get(self.ctx, sidecar.ConfigEntryKey(networkId, 0))
	if errors.Is(err, sidecar.ErrBlobNotFound) {
		// a write puts it last, and a deletion takes it first
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer genesis.Body.Close()
	signedGenesis, err := io.ReadAll(genesis.Body)
	if err != nil {
		return false, err
	}
	genesisSha256 := sha256.Sum256(signedGenesis)
	return bytes.Equal(genesisSha256[:], arrival.GenesisSha256), nil
}

// Deletes the objects of the network's log, first running first, which says when to look again where a hold keeps what
// it deletes. may is asked before each page where it is given, and its no ends the run for good. false once this run
// queued itself again instead, or was ended.
func (self *deletedNetworkStorageRun) deleteLog(
	first func() (lookAgainAt time.Time, held bool, returnErr error),
	may func(ctx context.Context) (bool, error),
) (done bool, returnErr error) {
	networkId := self.args.NetworkId
	var cover *sidecar.HoldCover
	beforeDelete := func(ctx context.Context, key string) (bool, error) {
		next, err := self.holds.CoveringAtDelete(ctx, cover, sidecar.Id(networkId), sidecar.Id{})
		if err != nil {
			return false, err
		}
		cover = next
		return !cover.Covered(), nil
	}
	paused, ended := false, false
	beforePage := func(ctx context.Context) (bool, error) {
		if paused = self.paused(); paused {
			return false, nil
		}
		if may != nil {
			ok, err := may(ctx)
			ended = !ok
			return ok, err
		}
		return true, nil
	}
	if ok, err := beforeDelete(self.ctx, ""); err != nil {
		return false, err
	} else if !ok {
		return false, self.again(self.lookAgainAt(cover))
	}
	if first != nil {
		if lookAgainAt, held, err := first(); err != nil {
			return false, err
		} else if held {
			return false, self.again(lookAgainAt)
		}
	}
	deletePrice, err := self.priceTable.Price(evsservice.WriteOperation{Kind: evsservice.WriteOperationDelete, Count: 1})
	if err != nil {
		return false, err
	}
	how := &PrefixDelete{
		Budget:       self.deps.Budget,
		Kind:         sidecar.WriteP0KindLog,
		Price:        deletePrice,
		PageCount:    self.settings.ListPageCount,
		BeforePage:   beforePage,
		BeforeDelete: beforeDelete,
	}
	for _, prefix := range []string{
		fmt.Sprintf("projrows/%s/", sidecar.Id(networkId)),
		sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId)),
	} {
		done, err := DeleteFirstClusterPrefix(self.ctx, how, self.firstCluster, prefix)
		if err != nil {
			return false, err
		}
		if ended {
			return false, nil
		}
		if paused {
			return false, self.again(self.now.Add(self.settings.PausedRecheckInterval))
		}
		if !done {
			return false, self.again(self.lookAgainAt(cover))
		}
	}
	return true, nil
}

// The sidecars stage.
func (self *deletedNetworkStorageRun) sidecars() error {
	sidecarIds := make([]sidecar.Id, 0, len(self.args.SidecarIds))
	for _, sidecarId := range self.args.SidecarIds {
		sidecarIds = append(sidecarIds, sidecar.Id(sidecarId))
	}
	result, err := gkmservice.DeleteSidecarObjects(self.ctx, self.gkmDeps(), sidecar.Id(self.args.NetworkId), sidecarIds)
	if err != nil {
		return err
	}
	if result.Held {
		return self.again(result.LookAgainAt)
	}
	return nil
}

// ----- accounts deleted before the job existed -----

// A log on the first cluster whose network has no row.
type DeletedNetworkStorageLeft struct {
	Record *model.DeletedNetworkRecord
	// the repos its log names, and those of them that still hold content or keys: placed, the network's own, and
	// neither shredded nor moved away with nothing of it left here
	RepoCount int
	LeftCount int
	// a hold covers the network, so its content stays until the hold ends
	Held bool
	// why the log or a repo did not read; its counts are then not to be trusted
	Err error
}

// A repo the log of a gone network names, left open by a create, a move or a merge, whose repo/ names no network. It
// can't be told to be the account's, so nothing ends it: it stays, and the log with it.
type DeletedNetworkNamelessRepo struct {
	// the network whose log names it
	NetworkId server.Id
	RepoId    sidecar.Id
	State     protocol.EvsRepoState
}

// What the logs on the first cluster say of the accounts that are gone.
type DeletedNetworkStorageSurvey struct {
	// every log there, and those whose network has its row
	LogCount     int
	NetworkCount int
	// deleted accounts not counted below: a request of the job is in the queue, waiting or running; and those of them
	// with a log or a repo that did not read here, whose job stands still while that lasts
	UnderWayCount  int
	UnderWayUnread []*DeletedNetworkStorageLeft
	// deleted accounts not counted below: deleted within SurveySettleInterval, with no request in the queue
	RecentCount int
	// deleted accounts whose repos stage waits for a log that is missing: their repos are unknown and stay
	LogMissing []*model.DeletedNetworkRecord
	// a deletion is on record, older than SurveySettleInterval, and nothing of the job is in the queue
	Deleted []*DeletedNetworkStorageLeft
	// no row and no record of a deletion: deleted before deletions were recorded, or lost in a restore. The job
	// leaves these alone; nobody can tell the two apart by the rows.
	Unrecorded []*DeletedNetworkStorageLeft
	// the repos of all these accounts, those under way included, that name no network
	Nameless []*DeletedNetworkNamelessRepo
	// accounts that exist, whose paid storage ended and whose grace is over, so that their content is due for deletion;
	// and those of them whose log does not read, whose deletion stands still (downgrade_grace_unread.go)
	GraceDueCount int
	GraceUnread   []*DowngradeGraceUnread
}

// The accounts QueueDeletedNetworkStorage queues: those whose deletion is on record and whose log and repos read. A job
// for one that does not read would fail for ever, so it is the operator's to look at.
func (self *DeletedNetworkStorageSurvey) Queueable() []*DeletedNetworkStorageLeft {
	lefts := []*DeletedNetworkStorageLeft{}
	for _, left := range self.Deleted {
		if left.Err == nil {
			lefts = append(lefts, left)
		}
	}
	return lefts
}

// Finds the hosted storage of networks that are gone, by the logs on the first cluster, one LIST each, and counts it. It
// changes nothing and queues nothing.
func SurveyDeletedNetworkStorage(ctx context.Context, deps *DeletedNetworkStorageDeps) (*DeletedNetworkStorageSurvey, error) {
	if deps == nil || deps.Blobs == nil || deps.Pending == nil {
		return nil, fmt.Errorf("%w: no blobs or no way to read the queue", ErrDeletedNetworkStorageDeps)
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultDeletedNetworkStorageJobSettings()
	}
	if err := settings.validate(); err != nil {
		return nil, err
	}
	firstCluster, err := deps.Blobs.FirstCluster()
	if err != nil {
		return nil, err
	}
	networkIds, err := listLogNetworks(ctx, firstCluster, settings.ListPageCount)
	if err != nil {
		return nil, fmt.Errorf("the logs on the first cluster: %w", err)
	}
	records, err := model.GetDeletedNetworkRecords(ctx, networkIds)
	if err != nil {
		return nil, err
	}
	// after the logs, so a request a run's end replaces with the next stage's is never missed between two reads
	pending, err := deps.Pending(ctx)
	if err != nil {
		return nil, fmt.Errorf("the job's requests in the queue: %w", err)
	}
	hasLogs := map[server.Id]bool{}
	for _, networkId := range networkIds {
		hasLogs[networkId] = true
	}
	// by network, the head its repos stage holds the log to, nil at a later stage
	underWay := map[server.Id]*model.NetworkAclHead{}
	missingIds := []server.Id{}
	for _, request := range pending {
		args, err := model.ParseDeletedNetworkStorageArgs(request.Args)
		if err != nil {
			return nil, fmt.Errorf("request %s in the queue: %w", request.OnceKey, err)
		}
		if args.Stage == model.DeletedNetworkStorageStageSidecars {
			continue
		}
		var head *model.NetworkAclHead
		if args.Stage == model.DeletedNetworkStorageStageRepos {
			head = args.Head()
		}
		underWay[args.NetworkId] = head
		if head != nil && !hasLogs[args.NetworkId] {
			missingIds = append(missingIds, args.NetworkId)
		}
	}
	missing, err := model.GetDeletedNetworkRecords(ctx, missingIds)
	if err != nil {
		return nil, err
	}
	holds := deps.Holds
	if holds == nil {
		holds = sidecar.NewHoldSet(deps.Blobs, deps.clockOrReal(), nil)
	}
	survey := &DeletedNetworkStorageSurvey{LogCount: len(networkIds)}
	for _, record := range missing {
		if record.Deleted() {
			survey.LogMissing = append(survey.LogMissing, record)
		}
	}
	if survey.GraceDueCount, survey.GraceUnread, err = surveyDowngradeGraceUnread(ctx, deps); err != nil {
		return nil, fmt.Errorf("the accounts whose grace is over: %w", err)
	}
	settledBefore := deps.clockOrReal().Now().Add(-settings.SurveySettleInterval)
	for _, record := range records {
		if record.Exists {
			survey.NetworkCount += 1
			continue
		}
		if head, ok := underWay[record.NetworkId]; ok {
			survey.UnderWayCount += 1
			// a repo the job can't end keeps its request in the queue for good, and nothing else would show it
			counted := countDeletedNetworkRepos(ctx, deps, firstCluster, holds, record.NetworkId, head)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if counted.err != nil {
				survey.UnderWayUnread = append(survey.UnderWayUnread, &DeletedNetworkStorageLeft{
					Record: record, RepoCount: counted.repoCount, LeftCount: counted.leftCount, Err: counted.err,
				})
			}
			survey.Nameless = append(survey.Nameless, counted.nameless...)
			continue
		}
		if record.Deleted() && settledBefore.Before(record.DeleteTime) {
			survey.RecentCount += 1
			continue
		}
		counted := countDeletedNetworkRepos(ctx, deps, firstCluster, holds, record.NetworkId, nil)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		left := &DeletedNetworkStorageLeft{Record: record, RepoCount: counted.repoCount, LeftCount: counted.leftCount, Err: counted.err}
		survey.Nameless = append(survey.Nameless, counted.nameless...)
		if !counted.hasLog && counted.err == nil {
			// its own job ended since the logs were listed
			survey.LogCount -= 1
			continue
		}
		if cover, err := holds.Covering(ctx, sidecar.Id(record.NetworkId), sidecar.Id{}); err != nil {
			left.Err = errors.Join(left.Err, err)
		} else {
			left.Held = cover.Covered()
		}
		if record.Deleted() {
			survey.Deleted = append(survey.Deleted, left)
		} else {
			survey.Unrecorded = append(survey.Unrecorded, left)
		}
	}
	return survey, nil
}

// What countDeletedNetworkRepos counted.
type deletedNetworkRepoCount struct {
	// false where the log is gone; the counts are then zero
	hasLog bool
	// the repos the log names, and those not yet shredded or moved away with nothing of it left here
	repoCount int
	leftCount int
	// those of the left that name no network and that no step ends
	nameless []*DeletedNetworkNamelessRepo
	// the first read that failed; the counts are then not to be trusted
	err error
}

// head is where the deletion found the network's log, nil where nobody knows it.
func countDeletedNetworkRepos(ctx context.Context, deps *DeletedNetworkStorageDeps, firstCluster sidecar.BlobCluster, holds *sidecar.HoldSet, networkId server.Id, head *model.NetworkAclHead) *deletedNetworkRepoCount {
	repoIds, hasLog, err := deletedNetworkRepoIds(ctx, deps, firstCluster, networkId, head)
	counted := &deletedNetworkRepoCount{hasLog: hasLog, repoCount: len(repoIds), err: err}
	if err != nil || !hasLog {
		return counted
	}
	states := deps.states(ctx, holds)
	for _, repoId := range repoIds {
		read, err := ReadPlacedRepo(ctx, deps.Blobs, firstCluster, networkId, repoId)
		state := downgradeGraceRepoNone
		if err == nil {
			state, err = states.repoState(networkId, repoId, read)
		}
		if err != nil {
			if counted.err == nil {
				counted.err = fmt.Errorf("repo %s: %w", sidecar.EvsKeyId(repoId), err)
			}
			continue
		}
		if state == downgradeGraceRepoNone {
			continue
		}
		counted.leftCount += 1
		if state == downgradeGraceRepoWaiting && len(read.Object.GetNetworkId()) != len(sidecar.Id{}) {
			counted.nameless = append(counted.nameless, &DeletedNetworkNamelessRepo{NetworkId: networkId, RepoId: repoId, State: read.Object.GetState()})
		}
	}
	return counted
}

// Queues the job for each network of the survey that is Queueable, now, and answers how many it queued. One whose own job
// is under way keeps it: a request for the same network and stage is the same request.
func QueueDeletedNetworkStorage(ctx context.Context, deps *DeletedNetworkStorageDeps, survey *DeletedNetworkStorageSurvey) (int, error) {
	if deps == nil || deps.Tasks == nil {
		return 0, fmt.Errorf("%w: no tasks", ErrDeletedNetworkStorageDeps)
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultDeletedNetworkStorageJobSettings()
	}
	now := deps.clockOrReal().Now().UTC()
	queued := 0
	for _, left := range survey.Queueable() {
		args := &model.DeletedNetworkStorageArgs{
			Stage:     model.DeletedNetworkStorageStageRepos,
			NetworkId: left.Record.NetworkId,
			StartMs:   now.UnixMilli(),
		}
		if err := deps.Tasks.Schedule(ctx, args.Request(now, settings.RunMaxTime)); err != nil {
			return queued, err
		}
		queued += 1
	}
	return queued, nil
}
