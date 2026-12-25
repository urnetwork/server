package sidecarrestore

// The evs job network.hosted_delete: what a deleted network leaves on the clusters (DESIGN.md §11.13.1's delete row,
// §11.12's shred phases, §2.8's evs-1, gkm-1, gkm-4, gkm-5 and api-7, §21.9). The network's deletion queues it in its
// own transaction (model/network_hosted_delete.go), with everything a run needs of the rows that transaction deletes.
//
//	store     moves each repo the network's log names to shredding by If-Match with no signer, its deletion id the
//	          network's id, and queues each one's evs.shred on every run until it ends, so a kill between a move and
//	          its queue loses nothing. It looks again until every repo is shredded, moved away or held at the shred's
//	          step 4, then queues the log stage. There is no restore window: the account is gone
//	log       deletes api's Redis keys for the log, the delegation keys, projrows/ and proj/, which last named the
//	          repos and so go last
//	sidecars  one page of its sidecars' gkm objects
//
// A hold covering the network defers a stage's deletes to its end, read at the bound before each DELETE. Nothing runs
// while sidecar.yml's reseed or restore_hold is on, nor for a network whose row a restore brought back. Both are read
// at each run's start and again before each repo's move and each page of the log's deletes, so a restore begun mid-run
// stops the run at its next write. Each run rereads what it changes, so a repeat changes nothing more.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Deps or settings no run can use: nothing was touched.
var ErrNetworkHostedDeleteDeps = errors.New("network.hosted_delete deps invalid")

// Why a run stopped before a repo's move, which ends the run and is no failure of it.
var (
	// a restore or a re-seed began
	errNetworkHostedDeletePaused = errors.New("a restore or a re-seed is under way")
	// the network's row came back
	errNetworkHostedDeleteRestored = errors.New("the network's row came back")
)

// The job's tunables. Every limit is a field (QD-702).
type NetworkHostedDeleteSettings struct {
	// How long the store stage waits before it looks again at repos still shredding: 15 min, past the 10 min 20 s a
	// shred takes from its move to its tombstone (§11.12's steps 1 and 6).
	RecheckInterval time.Duration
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
	// How long one run may take: 30 min.
	RunMaxTime time.Duration
	// The bound of the Redis calls that delete a network's keys: 5 s.
	RedisTimeout time.Duration
}

func DefaultNetworkHostedDeleteSettings() *NetworkHostedDeleteSettings {
	return &NetworkHostedDeleteSettings{
		RecheckInterval:          15 * time.Minute,
		PausedRecheckInterval:    10 * time.Minute,
		HoldRecheckInterval:      time.Hour,
		ListPageCount:            1000,
		RepoTransitionRetryCount: 8,
		PriceBlockByteCount:      evsservice.DefaultEvsSettings().PriceBlockByteCount,
		RunMaxTime:               30 * time.Minute,
		RedisTimeout:             5 * time.Second,
	}
}

// A wait that is not positive would run the job without pause, and a page that is not positive reads nothing.
func (self *NetworkHostedDeleteSettings) validate() error {
	switch {
	case self.RecheckInterval <= 0, self.PausedRecheckInterval <= 0, self.HoldRecheckInterval <= 0:
		return fmt.Errorf("%w: an interval that is not positive", ErrNetworkHostedDeleteDeps)
	case self.ListPageCount <= 0, self.RepoTransitionRetryCount < 0:
		return fmt.Errorf("%w: a count that is not positive", ErrNetworkHostedDeleteDeps)
	case self.RunMaxTime < 0, self.RedisTimeout <= 0:
		return fmt.Errorf("%w: a bound that is not positive", ErrNetworkHostedDeleteDeps)
	}
	return nil
}

// What the job runs on.
type NetworkHostedDeleteDeps struct {
	// every cluster: the first holds proj/, projrows/, place/, hold/ and gkm's per-sidecar objects
	Blobs sidecar.BlobStore
	// where the stages and the shreds are queued
	Tasks sidecar.Tasks
	// the process's write budget, every write P0 on it; required
	Budget sidecar.WriteBudget
	// nil is real time
	Clock sidecar.Clock
	// the log sequencer that names the network's repos; nil for the worker's
	Sequencer *model.ConfigLogSequencer
	// whether sidecar.yml's reseed or restore_hold is on; nil reads as off
	Paused func() bool
	// nil for the defaults
	Settings *NetworkHostedDeleteSettings
}

// One run's state.
type networkHostedDeleteRun struct {
	ctx          context.Context
	deps         *NetworkHostedDeleteDeps
	settings     *NetworkHostedDeleteSettings
	args         *model.NetworkHostedDeleteArgs
	clock        sidecar.Clock
	now          time.Time
	firstCluster sidecar.BlobCluster
	holds        *sidecar.HoldSet
	priceTable   *evsservice.PriceTable
}

// One run of the job (see the file header).
func RunNetworkHostedDeleteJob(ctx context.Context, deps *NetworkHostedDeleteDeps, argsBytes []byte) error {
	args, err := model.ParseNetworkHostedDeleteArgs(argsBytes)
	if err != nil {
		return err
	}
	if deps == nil || deps.Blobs == nil || deps.Tasks == nil || deps.Budget == nil {
		return fmt.Errorf("%w: no blobs, tasks or write budget", ErrNetworkHostedDeleteDeps)
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultNetworkHostedDeleteSettings()
	}
	if err := settings.validate(); err != nil {
		return err
	}
	clock := deps.Clock
	if clock == nil {
		clock = sidecar.RealClock{}
	}
	run := &networkHostedDeleteRun{ctx: ctx, deps: deps, settings: settings, args: args, clock: clock, now: clock.Now().UTC()}
	if run.paused() {
		return run.again(run.now.Add(settings.PausedRecheckInterval))
	}
	if restored, err := run.restored(); err != nil || restored {
		return err
	}
	if run.firstCluster, err = deps.Blobs.FirstCluster(); err != nil {
		return err
	}
	run.holds = sidecar.NewHoldSet(deps.Blobs, clock, nil)
	if run.priceTable, err = evsservice.DefaultPriceTable(settings.PriceBlockByteCount); err != nil {
		return err
	}
	switch args.Stage {
	case model.NetworkHostedDeleteStageStore:
		return run.store()
	case model.NetworkHostedDeleteStageLog:
		return run.log()
	default:
		return run.sidecars()
	}
}

func (self *networkHostedDeleteRun) paused() bool {
	return self.deps.Paused != nil && self.deps.Paused()
}

// Whether the network's row exists: a restore brought the account back, and its store is its own again.
func (self *networkHostedDeleteRun) restored() (bool, error) {
	restored, err := restoredNetworkIds(self.ctx, []server.Id{self.args.NetworkId})
	if err != nil {
		return false, err
	}
	if restored[self.args.NetworkId] {
		glog.Infof("[network][delete]%s exists again: its hosted store stays\n", self.args.NetworkId)
		return true, nil
	}
	return false, nil
}

// Queues the run's own request again at runAt: the same args under the same once key.
func (self *networkHostedDeleteRun) again(runAt time.Time) error {
	return self.deps.Tasks.Schedule(self.ctx, self.args.Request(runAt, self.settings.RunMaxTime))
}

func (self *networkHostedDeleteRun) store() error {
	sequencer := self.deps.Sequencer
	if sequencer == nil {
		var err error
		if sequencer, err = model.CurrentWorkerConfigLogSequencer(); err != nil {
			return err
		}
	}
	repoIds, _, err := model.NetworkHostedDeleteRepoIds(self.ctx, sequencer, self.args.NetworkId, self.args.HeadVersion)
	if err != nil {
		return err
	}
	pendingCount := 0
	for _, repoId := range repoIds {
		pending, err := self.shred(repoId)
		switch {
		case errors.Is(err, errNetworkHostedDeletePaused):
			return self.again(self.now.Add(self.settings.PausedRecheckInterval))
		case errors.Is(err, errNetworkHostedDeleteRestored):
			return nil
		case err != nil:
			return err
		}
		if pending {
			pendingCount += 1
		}
	}
	if 0 < pendingCount {
		return self.again(self.now.Add(self.settings.RecheckInterval))
	}
	logArgs := &model.NetworkHostedDeleteArgs{Stage: model.NetworkHostedDeleteStageLog, NetworkId: self.args.NetworkId}
	return self.deps.Tasks.Schedule(self.ctx, logArgs.Request(self.now, self.settings.RunMaxTime))
}

// Takes one repo as far as this run can, and says whether something of it is still to end. An error of
// errNetworkHostedDeletePaused or errNetworkHostedDeleteRestored moved nothing.
func (self *networkHostedDeleteRun) shred(repoId sidecar.Id) (pending bool, returnErr error) {
	networkId := self.args.NetworkId
	// one deletion of one network: its id names it, the same on every run
	deletionId := sidecar.Id(networkId)
	read, err := ReadPlacedRepo(self.ctx, self.deps.Blobs, self.firstCluster, networkId, repoId)
	if err != nil {
		return false, err
	}
	read, err = MoveRepoToShreddingUnsigned(self.ctx, &RepoShredMove{
		Budget:     self.deps.Budget,
		PriceTable: self.priceTable,
		RetryCount: self.settings.RepoTransitionRetryCount,
		// no move is undone, and one waits on the write budget's and the clusters' time
		BeforeWrite: func(ctx context.Context, read *EvsRepoRead) error {
			if self.paused() {
				return errNetworkHostedDeletePaused
			}
			restored, err := self.restored()
			if err != nil {
				return err
			}
			if restored {
				return errNetworkHostedDeleteRestored
			}
			return nil
		},
	}, read, networkId, repoId, deletionId, self.now)
	if err != nil {
		return false, err
	}
	if read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
		return false, nil
	}
	switch read.Object.GetState() {
	case protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED:
		return false, nil
	case protocol.EvsRepoState_EVS_REPO_SHREDDING:
		held, err := repoHeldAtStep4(self.ctx, self.holds, read, repoId)
		if err != nil {
			return false, err
		}
		if read.MovedUnder(deletionId) {
			// also while held: evs's own shred looks again at the hold's end, and a request queued twice runs once
			if err := QueueRepoShred(self.ctx, self.deps.Tasks, repoId, deletionId, self.now); err != nil {
				return false, err
			}
		}
		return !held, nil
	default:
		// a create or a move between clusters still under way: its outcome decides, and until then the log, which
		// names the repo, stays
		glog.Infof("[network][delete]repo %s of the deleted %s waits: %s\n", repoId, networkId, read.Object.GetState())
		return true, nil
	}
}

func (self *networkHostedDeleteRun) gkmDeps() *gkmservice.SidecarObjectsDeleteDeps {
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

func (self *networkHostedDeleteRun) sidecars() error {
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

func (self *networkHostedDeleteRun) log() error {
	networkId := self.args.NetworkId
	// api's soft state for the log, no object a hold keeps
	if err := model.DeleteNetworkLogKeys(self.ctx, networkId, self.settings.RedisTimeout); err != nil {
		return err
	}
	result, err := gkmservice.DeleteDelegationKeys(self.ctx, self.gkmDeps(), sidecar.Id(networkId))
	if err != nil {
		return err
	}
	if result.Held {
		return self.again(result.LookAgainAt)
	}
	deletePrice, err := self.priceTable.Price(evsservice.WriteOperation{Kind: evsservice.WriteOperationDelete, Count: 1})
	if err != nil {
		return err
	}
	// why the deletes stopped, when they did
	var cover *sidecar.HoldCover
	restored := false
	how := &PrefixDelete{
		Budget:    self.deps.Budget,
		Kind:      sidecar.WriteP0KindLog,
		Price:     deletePrice,
		PageCount: self.settings.ListPageCount,
		BeforePage: func(ctx context.Context) (bool, error) {
			if self.paused() {
				return false, nil
			}
			var err error
			restored, err = self.restored()
			return !restored, err
		},
		BeforeDelete: func(ctx context.Context, key string) (bool, error) {
			next, err := self.holds.CoveringAtDelete(ctx, cover, sidecar.Id(networkId), sidecar.Id{})
			if err != nil {
				return false, err
			}
			cover = next
			return !cover.Covered(), nil
		},
	}
	for _, prefix := range []string{
		fmt.Sprintf("projrows/%s/", sidecar.Id(networkId)),
		sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId)),
	} {
		done, err := DeleteFirstClusterPrefix(self.ctx, how, self.firstCluster, prefix)
		switch {
		case err != nil:
			return err
		case done:
		case restored:
			return nil
		case cover != nil && cover.Covered():
			return self.again(holdLookAgainAt(cover, self.now, self.settings.HoldRecheckInterval))
		default:
			return self.again(self.now.Add(self.settings.PausedRecheckInterval))
		}
	}
	glog.Infof("[network][delete]%s's hosted store is deleted\n", networkId)
	return nil
}
