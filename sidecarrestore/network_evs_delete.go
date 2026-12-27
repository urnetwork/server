package sidecarrestore

// A network's hosted repos and log removed without a signer, the steps §19.10's orphan path (orphan_logs.go, QD-813)
// and a downgrade grace's deletion (below, storage-grace-delete; §19.4, D-OPS-23) share: a repo's read from place/ and
// repo/, its move to shredding{deletion} by If-Match with no signer, §11.12's shred queued under evs's own once key,
// and a first-cluster prefix's deletion a page at a time. Every repo/ write rereads the object it changes and is
// If-Match on that read, so a rerun after a crash, or two runs racing, move each repo once. Writes are P0 on the
// process's write budget (§11.13): repo/'s of kind lifecycle, as DELETE's are, and a prefix's deletes of the kind the
// caller names.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// evs's once key for a repo's first shred pass, the one evsservice's evsShredTaskRequest builds: the job's name, the
// repo's and the deletion's key ids, then pass 0. A shred queued here coalesces with the ones evs's DELETE and its
// reconciler queue, which TestOrphanLogJobMovesEachRepoToShreddingAndQueuesItsShred pins against the reconciler.
const repoShredOnceKeyFormat = "%s.%s.%s.0"

// §11.12's first shred pass of a repo shredding under deletionId, due at runAt, as evs queues it (shred.go): its
// once key and args are evs's own, so a repeat runs once.
func RepoShredRequest(repoId sidecar.Id, deletionId sidecar.Id, runAt time.Time) *sidecar.TaskRequest {
	return &sidecar.TaskRequest{
		Name:    evsservice.EvsShredTaskName,
		OnceKey: fmt.Sprintf(repoShredOnceKeyFormat, evsservice.EvsShredTaskName, sidecar.EvsKeyId(repoId), sidecar.EvsKeyId(deletionId)),
		Args:    evsservice.EvsShredArgs(repoId, deletionId, false),
		RunAt:   runAt,
	}
}

// Queues the repo's first shred pass under deletionId at runAt; queued again, it coalesces with the one queued.
func QueueRepoShred(ctx context.Context, tasks sidecar.Tasks, repoId sidecar.Id, deletionId sidecar.Id, runAt time.Time) error {
	return tasks.Schedule(ctx, RepoShredRequest(repoId, deletionId, runAt))
}

// One repo a network's log names, as its clusters hold it.
type EvsRepoRead struct {
	// its metadata cluster, nil when it was never placed
	Cluster sidecar.BlobCluster
	// repo/ and its ETag, nil when the repo was never placed or its create never wrote repo/
	Object *protocol.EvsRepoObject
	Etag   string
	// why a signerless move cannot take it, empty when it can or when nothing is left for one: a state no such move
	// takes (keying, or a migration's moving or arriving), or an active or deleted repo/ naming another network
	Left string
}

// Left for an active or deleted repo/ that names another network than the one whose log named the repo.
const repoLeftAnotherNetwork = "repo/ names another network"

// Whether a signerless move takes it to shredding: active, or deleted under a RepoDelete of its own.
func (self *EvsRepoRead) Movable() bool {
	if self.Object == nil || self.Left != "" {
		return false
	}
	state := self.Object.GetState()
	return state == protocol.EvsRepoState_EVS_REPO_ACTIVE || state == protocol.EvsRepoState_EVS_REPO_DELETED
}

// Whether it is shredding or shredded under deletionId.
func (self *EvsRepoRead) MovedUnder(deletionId sidecar.Id) bool {
	if self.Object == nil {
		return false
	}
	state := self.Object.GetState()
	if state != protocol.EvsRepoState_EVS_REPO_SHREDDING && state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
		return false
	}
	named, err := sidecar.IdFromBytes(self.Object.GetDeletionId())
	return err == nil && named == deletionId
}

// Whether its content moved to another store of the network's, leaving a tombstone that holds none (QD-1559).
func (self *EvsRepoRead) MovedAway() bool {
	return self.Object != nil && self.Object.GetState() == protocol.EvsRepoState_EVS_REPO_MOVED
}

// Whether nothing of it is left to shred: never placed, or shredded under any deletion.
func (self *EvsRepoRead) Shredded() bool {
	return self.Object == nil || self.Object.GetState() == protocol.EvsRepoState_EVS_REPO_SHREDDED
}

// One repo the network's log names, from place/ on the first cluster and repo/ on its own.
func ReadPlacedRepo(ctx context.Context, blobs sidecar.BlobStore, firstCluster sidecar.BlobCluster, networkId server.Id, repoId sidecar.Id) (*EvsRepoRead, error) {
	place, err := sidecar.ReadEvsRepoPlace(ctx, firstCluster, repoId)
	if errors.Is(err, sidecar.ErrEvsRepoNotPlaced) {
		return &EvsRepoRead{}, nil
	}
	if err != nil {
		return nil, err
	}
	cluster, err := blobs.Cluster(place.ClusterId)
	if err != nil {
		return nil, err
	}
	return RereadRepo(ctx, cluster, networkId, repoId)
}

// repo/ on the repo's cluster. No signerless move takes a keying repo, which no transition takes to shredding, nor an
// active or deleted one whose repo/ names another network. One that moved away needs none.
func RereadRepo(ctx context.Context, cluster sidecar.BlobCluster, networkId server.Id, repoId sidecar.Id) (*EvsRepoRead, error) {
	object, etag, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
	if errors.Is(err, sidecar.ErrEvsRepoNotFound) {
		return &EvsRepoRead{Cluster: cluster}, nil
	}
	if err != nil {
		return nil, err
	}
	read := &EvsRepoRead{Cluster: cluster, Object: object, Etag: etag}
	switch object.GetState() {
	case protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED:
		if len(object.GetNetworkId()) == 16 && sidecar.Id(object.GetNetworkId()) != sidecar.Id(networkId) {
			read.Left = repoLeftAnotherNetwork
		}
	case protocol.EvsRepoState_EVS_REPO_SHREDDING, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED:
	default:
		read.Left = object.GetState().String()
	}
	return read, nil
}

// ctx for one write on cluster, issued to budget as P0 of kind at operation's price; ctx as it is with no budget.
func IssueRepoP0(ctx context.Context, budget sidecar.WriteBudget, priceTable *evsservice.PriceTable, cluster sidecar.BlobCluster, kind sidecar.WriteP0Kind, operation evsservice.WriteOperation) (context.Context, error) {
	if budget == nil {
		return ctx, nil
	}
	price, err := priceTable.Price(operation)
	if err != nil {
		return nil, err
	}
	return budget.IssueP0(ctx, cluster.ClusterId(), kind, price), nil
}

// How MoveRepoToShreddingUnsigned writes.
type RepoShredMove struct {
	// the process's write budget; nil issues unpriced
	Budget     sidecar.WriteBudget
	PriceTable *evsservice.PriceTable
	// how many times a write is tried again after its If-Match lost or its answer was lost
	RetryCount int
	// called before each write with the read it is If-Match on: an error ends the move with nothing written. nil
	// checks nothing.
	BeforeWrite func(ctx context.Context, read *EvsRepoRead) error
}

// Moves the repo read found to shredding{deletionId, at} by If-Match while it is active or deleted, naming no signer,
// rereading repo/ on each try, and answers repo/ as it then stands. A repo in any other state is answered as read,
// unchanged.
func MoveRepoToShreddingUnsigned(ctx context.Context, move *RepoShredMove, read *EvsRepoRead, networkId server.Id, repoId sidecar.Id, deletionId sidecar.Id, at time.Time) (*EvsRepoRead, error) {
	return writeRepoUnsigned(ctx, move, read, networkId, repoId, func(read *EvsRepoRead) (*protocol.EvsRepoObject, error) {
		if !read.Movable() {
			return nil, nil
		}
		return shreddingUnsigned(read, deletionId, at)
	})
}

// Moves the repo read found, one of networkId, which is gone, to shredding{the network's one deletion, at}, as
// MoveRepoToShreddingUnsigned does, but from every state it may have been left open in: a create, a move, a merge or a
// whole move nobody is left to finish (sidecar.EvsRepoShreddingOfGoneNetwork, a step evs refuses). Only for a network
// whose deletion is on record. A repo that names no network and is not active or deleted is answered as read.
func MoveGoneNetworkRepoToShredding(ctx context.Context, move *RepoShredMove, read *EvsRepoRead, networkId server.Id, repoId sidecar.Id, at time.Time) (*EvsRepoRead, error) {
	return writeRepoUnsigned(ctx, move, read, networkId, repoId, func(read *EvsRepoRead) (*protocol.EvsRepoObject, error) {
		if read.Movable() {
			return shreddingUnsigned(read, model.DeletedNetworkDeletionId(networkId), at)
		}
		if read.Object == nil {
			return nil, nil
		}
		// not held to read.Left, which names every open state: the step takes those, and refuses another network's repo
		next, err := sidecar.EvsRepoShreddingOfGoneNetwork(read.Object, sidecar.Id(networkId), at)
		if errors.Is(err, sidecar.ErrEvsRepoTransition) {
			// shredding or gone already, or a state this build cannot end: the caller judges what stands
			return nil, nil
		}
		return next, err
	})
}

// What an active or deleted repo becomes under deletionId, held to the state machine.
func shreddingUnsigned(read *EvsRepoRead, deletionId sidecar.Id, at time.Time) (*protocol.EvsRepoObject, error) {
	next := proto.Clone(read.Object).(*protocol.EvsRepoObject)
	next.State = protocol.EvsRepoState_EVS_REPO_SHREDDING
	next.DeletionId = deletionId.Bytes()
	// shredding names no signer: nothing was signed for this deletion
	next.StateSigner = nil
	// only an active repo carries the receipt of the merge that brought it, as evs's own transitions have it
	next.MigrationActivationReceipt = nil
	// the shred's first step waits from it
	next.StateMs = at.UnixMilli()
	if err := sidecar.CheckEvsRepoTransition(read.Object, next); err != nil {
		return nil, err
	}
	return next, nil
}

// Writes what decide makes of the repo read found, by If-Match, rereading repo/ and deciding again while another write
// came first, and answers repo/ as it then stands. A decision of nil changes nothing.
func writeRepoUnsigned(ctx context.Context, move *RepoShredMove, read *EvsRepoRead, networkId server.Id, repoId sidecar.Id, decide func(read *EvsRepoRead) (*protocol.EvsRepoObject, error)) (*EvsRepoRead, error) {
	for attempt := 0; ; attempt += 1 {
		next, err := decide(read)
		if err != nil {
			return nil, err
		}
		if next == nil {
			return read, nil
		}
		if move.BeforeWrite != nil {
			if err := move.BeforeWrite(ctx, read); err != nil {
				return nil, err
			}
		}
		nextBytes, err := sidecar.MarshalEvsRepoObject(next)
		if err != nil {
			return nil, err
		}
		writeCtx, err := IssueRepoP0(ctx, move.Budget, move.PriceTable, read.Cluster, sidecar.WriteP0KindLifecycle, evsservice.WriteOperation{
			Kind:            evsservice.WriteOperationOverwrite,
			ObjectByteCount: int64(len(nextBytes)),
			Count:           1,
		})
		if err != nil {
			return nil, err
		}
		etag, err := read.Cluster.PutIfMatch(writeCtx, sidecar.EvsRepoObjectKey(repoId), read.Etag, nextBytes, nil)
		var unknown *sidecar.BlobUnknownError
		switch {
		case err == nil:
			return &EvsRepoRead{Cluster: read.Cluster, Object: next, Etag: etag}, nil
		case errors.Is(err, sidecar.ErrBlobPrecondition), errors.As(err, &unknown):
			// another write came first, or this one's answer was lost: the next read decides again
			if move.RetryCount <= attempt {
				return nil, fmt.Errorf("repo %s: repo/ kept moving under %d tries", repoId, attempt+1)
			}
		default:
			return nil, err
		}
		// err here is the loop body's own, so the reread's error is checked where it is assigned
		read, err = RereadRepo(ctx, read.Cluster, networkId, repoId)
		if err != nil {
			return nil, err
		}
	}
}

// How DeleteFirstClusterPrefix deletes.
type PrefixDelete struct {
	// the process's write budget, each DELETE P0 of Kind at Price on it; nil issues unpriced
	Budget sidecar.WriteBudget
	Kind   sidecar.WriteP0Kind
	Price  int64
	// the most keys one LIST returns
	PageCount int
	// BeforePage is called before each page's deletes and BeforeDelete before each DELETE with its key: false stops
	// there, the rest kept, and an error is the caller's. nil checks nothing.
	BeforePage   func(ctx context.Context) (bool, error)
	BeforeDelete func(ctx context.Context, key string) (bool, error)
}

// Deletes every object under prefix on cluster, a page at a time, and answers true once none is left; false when a
// check of how stopped it first. A key already gone is no error.
func DeleteFirstClusterPrefix(ctx context.Context, how *PrefixDelete, cluster sidecar.BlobCluster, prefix string) (bool, error) {
	for {
		infos, _, err := cluster.List(ctx, prefix, "", max(how.PageCount, 1))
		if err != nil {
			return false, err
		}
		if len(infos) == 0 {
			return true, nil
		}
		if how.BeforePage != nil {
			if ok, err := how.BeforePage(ctx); err != nil || !ok {
				return false, err
			}
		}
		for _, info := range infos {
			if how.BeforeDelete != nil {
				if ok, err := how.BeforeDelete(ctx, info.Key); err != nil || !ok {
					return false, err
				}
			}
			deleteCtx := ctx
			if how.Budget != nil {
				deleteCtx = how.Budget.IssueP0(ctx, cluster.ClusterId(), how.Kind, how.Price)
			}
			if err := cluster.Delete(deleteCtx, info.Key); err != nil && !errors.Is(err, sidecar.ErrBlobNotFound) {
				return false, err
			}
		}
	}
}

// ----- a downgrade grace's deletion -----
//
// The evs job quota.downgrade_grace_delete (storage-grace-delete; DESIGN.md §11.13.1's delete row, §19.4's downgrade
// grace, §20.7's delete row, D-OPS-23, §11.12's shred phases, §21.9 with owner decision 526, FI-31; FS-136). Its args
// carry its state, as the orphan job's do: what a request works on, which never changes under its once key, since a
// request made during a run owns a successor that keeps the running args (sidecar.TaskRequest). Everything else a run
// reads again from the stores. Three stages:
//
//	start    queues each metadata cluster's chain (each taskworker start and the pass's QueueDelete queue it,
//	         once-keyed, so a repeat runs once)
//	cluster  one chain per metadata cluster, its args the cluster, once-keyed quota.downgrade_grace_delete.<cluster_id>.
//	         A run walks the due networks, earliest end first (model.ListDowngradeGraceDeleteDue), reading each one's
//	         repos (model.DowngradeGraceRepoIds: the worker sequencer's RestoreRepoIds, held to the head row;
//	         placement from place/, state from repo/). A grace takes no repo: the network brought its storage home, and
//	         one of its repos that is not moved away, on whichever cluster, is one that its own store has not proven
//	         yet, so the run passes the whole network, says so, and keeps its log however long that lasts
//	         (repoLeftHome; owner decision 1585). The deletion after a plan's end (below) does take them: the first
//	         network that still has work on the cluster holds its slot, and the run goes no further: each of its active
//	         or deleted repos there moves to shredding{the deletion id} by If-Match with no signer, all that makes it
//	         due read again before each move, so a payment or a log that moved mid-run keeps every
//	         repo not yet moved, and each one's evs.shred is queued, again on every run until it ends, so a kill
//	         between a move and its queue loses nothing. A repo keying (a create's) is never shredded: the slot waits
//	         for its outcome until MigrationWaitMax past the day, then goes on to the next network, the repo kept and
//	         said in the log on every run until the outcome lets a chain take it. The slot frees once every repo of the
//	         network there is shredded, moved away, or held at the shred's step 4: shredding or being freed under a hold that covers
//	         it, its slot/ keys gone. A shred that has not ended ShredWaitMax after it began, as one that gkm refuses
//	         for good, frees the slot too, its network's log kept and said in the log on every run. A repo moved away
//	         with an object of it left here never holds the slot: its frees are queued again and run beside it, as
//	         evs's own do, and only its own network's log waits for them; with nothing left it is a tombstone that
//	         holds no content (QD-1559). A network a run passes with nothing left on any cluster ends: the objects
//	         stage queued, then model.FinishDowngradeGraceDelete (the head copied into the holds that cover the
//	         network, then deleted; the grace and its warnings cleared; the hosted count zeroed)
//	objects  per network and fall, while the network is still on Community after that fall with no head row
//	         (model.DowngradeGraceDeleteEnded, read again before each page): deletes the Redis keys api keeps for the
//	         log, then the network's sidecars' gkm objects and its delegation keys (gkmservice.DeleteSidecarObjects,
//	         DeleteDelegationKeys), projrows/ and proj/ on the first cluster. A hold covering the network, read at
//	         the bound before each DELETE, defers what is left, the stage queued again at the hold's end; a hold read
//	         that fails deletes nothing
//
// The slot is whatever the stores show, not a record: the earliest-ending due network with work on the cluster holds
// it, so a rerun after a kill at any point finds the same network. Two networks shred on one cluster together only
// when one becomes due, its last warning sent late, with an earlier end than the network then shredding, or pays
// mid-run with shreds still to end.
//
// A network whose repos do not read (a store's log off its head row, a cluster that does not answer) is passed, said
// in the log, nothing of it shredded or deleted that run; where its log is what does not read, the chain waits longer
// each time before it looks again (downgrade_grace_unread.go). Every stage but the start waits while sidecar.yml's
// downgrade_grace mode is not on (IdleInterval) and while its reseed or restore_hold is on (PausedRecheckInterval;
// answer 21), read at each run's start and again before each repo move, the grace's end and each page of deletes, so a
// switch made mid-run stops the run at its next write. Each run is idempotent: it rereads what it changes, moves each repo once by
// If-Match, and its shreds' once keys are evs's own.

// After the graces, the same cluster slot takes the networks whose plan ended (owner decision 1504;
// model/network_plan_end_delete.go), under the same mode. Their content repos alone are shredded; the repos with settings, the log
// and its objects stay. What makes a network due, its head and where its settings stand are read again at every move,
// and a network of which any repo moves in either direction is passed. Once every other repo is gone or held for good, one
// transaction writes what stays as the network's count and that the deletion ended.

// The job's name in taskworker's sidecar job registry.
const DowngradeGraceDeleteJobName = "quota.downgrade_grace_delete"

// The once keys: the start's is the job's name; a chain's, the name, a dot and its cluster's id; an objects stage's
// has a prefix no chain's can share.
const (
	downgradeGraceDeleteStartOnceKey         = DowngradeGraceDeleteJobName
	downgradeGraceDeleteClusterOnceKeyPrefix = DowngradeGraceDeleteJobName + "."
	downgradeGraceDeleteObjectsOnceKeyPrefix = DowngradeGraceDeleteJobName + "_objects."
)

// The stages.
const (
	downgradeGraceDeleteStageStart   = "start"
	downgradeGraceDeleteStageCluster = "cluster"
	downgradeGraceDeleteStageObjects = "objects"
)

// slot/<repo>/, the keys §11.12's step 2 deletes first (evsservice's slotKeyPrefix, which it does not export;
// TestDowngradeGraceDeleteHoldStopsAtPhase4AndCopiesTheHead holds this to the shred's own deletes).
const repoSlotKeyPrefixFormat = "slot/%s/"

var (
	// Args that name no stage, cluster or network: no run of them can succeed, and none touched anything.
	ErrDowngradeGraceDeleteArgs = errors.New("quota.downgrade_grace_delete args invalid")
	// Deps or settings no run can use: nothing was touched.
	ErrDowngradeGraceDeleteDeps = errors.New("quota.downgrade_grace_delete deps invalid")
	// The network stopped being due between a move's read and its write, or never was for a repo's: the move wrote nothing.
	errDowngradeGraceNoLongerDue = errors.New("the network is no longer due for its deletion")
)

// sidecar.yml stopped a run before a write: the mode is no longer on, or a reseed or restore hold turned on. The write
// was not made, and the run's request looks again wait on.
type downgradeGraceHaltedError struct {
	wait time.Duration
}

func (self *downgradeGraceHaltedError) Error() string {
	return fmt.Sprintf("sidecar.yml stopped the run: it looks again in %s", self.wait)
}

// The job's tunables. Every limit is a field (QD-702).
type DowngradeGraceDeleteSettings struct {
	// What makes a network due: the pass's settings.
	Due *model.DowngradeGraceSettings
	// How long a chain waits before it looks again while a network holds its slot: 15 min, past the 10 min 20 s a
	// shred takes from its move to its tombstone (§11.12's steps 1 and 6).
	RecheckInterval time.Duration
	// How long a chain with nothing to take waits, and any stage while the mode is not on: 1 h, the pass's interval.
	IdleInterval time.Duration
	// How long a stage waits while a reseed or restore hold is on: 10 min.
	PausedRecheckInterval time.Duration
	// How long past its grace's end a network holds a slot for a create's or a migration's outcome on one of its
	// repos, before the chain goes on to the next network: 24 h.
	MigrationWaitMax time.Duration
	// How long after a repo began to shred its network holds a slot for the shred's end, before the chain goes on to the
	// next network: 24 h. Not counted from the grace's end, which after a long pause would let every network shred at once.
	ShredWaitMax time.Duration
	// The most rows one read of the due networks returns.
	DuePageCount int
	// The most sidecars one read of a network's sidecars returns, their gkm objects deleted before the next read.
	SidecarPageCount int
	// The most keys one LIST returns.
	ListPageCount int
	// How many times a repo/ write is tried again after its If-Match lost or its answer was lost: 8.
	RepoTransitionRetryCount int
	// The XFS block size the job prices its P0 writes at: evs's own setting.
	PriceBlockByteCount int64
	// When to look again at a hold with no trusted end: 1 h.
	HoldRecheckInterval time.Duration
	// How long a chain waits before it reads again a network whose log did not read, doubled at each further failure up
	// to the second: 1 h, 24 h (downgrade_grace_unread.go).
	UnreadRecheckInterval time.Duration
	UnreadRecheckMax      time.Duration
	// The most such networks a process remembers; one past it is read at every look: 1024.
	UnreadMemoryCount int
	// How long one run of a chain or an objects stage may take: 30 min.
	RunMaxTime time.Duration
	// The bound of the Redis calls that delete a network's keys: 5 s.
	RedisTimeout time.Duration
}

func DefaultDowngradeGraceDeleteSettings() *DowngradeGraceDeleteSettings {
	return &DowngradeGraceDeleteSettings{
		Due:                      model.DefaultDowngradeGraceSettings(),
		RecheckInterval:          15 * time.Minute,
		IdleInterval:             time.Hour,
		PausedRecheckInterval:    10 * time.Minute,
		MigrationWaitMax:         24 * time.Hour,
		ShredWaitMax:             24 * time.Hour,
		DuePageCount:             100,
		SidecarPageCount:         32,
		ListPageCount:            1000,
		RepoTransitionRetryCount: 8,
		PriceBlockByteCount:      evsservice.DefaultEvsSettings().PriceBlockByteCount,
		HoldRecheckInterval:      time.Hour,
		UnreadRecheckInterval:    time.Hour,
		UnreadRecheckMax:         24 * time.Hour,
		UnreadMemoryCount:        1024,
		RunMaxTime:               30 * time.Minute,
		RedisTimeout:             5 * time.Second,
	}
}

// A wait that is not positive would run a chain without pause, and a count that is not positive reads nothing.
func (self *DowngradeGraceDeleteSettings) validate() error {
	switch {
	case self.Due == nil:
		return fmt.Errorf("%w: no due settings", ErrDowngradeGraceDeleteDeps)
	case self.RecheckInterval <= 0, self.IdleInterval <= 0, self.PausedRecheckInterval <= 0, self.HoldRecheckInterval <= 0:
		return fmt.Errorf("%w: an interval that is not positive", ErrDowngradeGraceDeleteDeps)
	case self.UnreadRecheckInterval <= 0, self.UnreadRecheckMax < self.UnreadRecheckInterval:
		return fmt.Errorf("%w: a wait for an unread log that is not positive, or past its bound", ErrDowngradeGraceDeleteDeps)
	case self.MigrationWaitMax < 0, self.ShredWaitMax < 0, self.RunMaxTime < 0, self.RedisTimeout <= 0:
		return fmt.Errorf("%w: a bound that is not positive", ErrDowngradeGraceDeleteDeps)
	case self.DuePageCount <= 0, self.SidecarPageCount <= 0, self.ListPageCount <= 0, self.RepoTransitionRetryCount < 0:
		return fmt.Errorf("%w: a count that is not positive", ErrDowngradeGraceDeleteDeps)
	}
	return nil
}

// What the deletion after a plan's end (model/network_plan_end_delete.go) uses beside the grace's: the host's checked
// clock, and its count of the repos that stay. A binary that doesn't link the rows omits it.
type PlanEndDeleteDeps struct {
	Host *sidecar.ServiceHost
	Evs  *evsservice.EvsSettings
	// nil for the defaults
	Settings *model.NetworkPlanEndNoticeSettings
}

// What the job runs on.
type DowngradeGraceDeleteDeps struct {
	// The same per-cluster slot serves both policies. Only a downgrade's grace can remove a log. nil for the grace alone.
	PlanEnd *PlanEndDeleteDeps
	// every cluster: the first holds proj/, projrows/, place/, hold/ and gkm's per-sidecar objects
	Blobs sidecar.BlobStore
	// where the chains, the objects stage and the shreds are queued
	Tasks sidecar.Tasks
	// the process's write budget, every write P0 on it; required
	Budget sidecar.WriteBudget
	// the holds read before a repo counts held and before each delete; nil reads through a set of the run's own
	Holds *sidecar.HoldSet
	// the clock the job and its hold reads are timed by; nil is real time
	Clock sidecar.Clock
	// the log sequencer whose RestoreRepoIds names a network's repos; nil for the worker's
	// (model.CurrentWorkerConfigLogSequencer)
	Sequencer *model.ConfigLogSequencer
	// sidecar.yml's downgrade_grace mode; nil reads as observe, which deletes nothing
	Mode func() server.SidecarDowngradeGraceMode
	// whether sidecar.yml's reseed or restore_hold is on; nil reads as off
	Paused func() bool
	// the networks whose log did not read, kept from run to run; nil reads them at every look
	Unread *DowngradeGraceUnreadLogs
	// nil for the defaults
	Settings *DowngradeGraceDeleteSettings
}

// The job's args: what the request works on, ids and a time alone (host_tasks.go), the same for every request under
// one once key.
type downgradeGraceDeleteArgs struct {
	Stage string `json:"stage"`
	// a chain's metadata cluster
	ClusterId string `json:"cluster_id,omitempty"`
	// an objects stage's network and its fall, NetworkDowngradeTime in Unix milliseconds, which names its deletion
	NetworkId   *server.Id `json:"network_id,omitempty"`
	DowngradeMs int64      `json:"downgrade_ms,omitempty"`
}

func (self *downgradeGraceDeleteArgs) onceKey() string {
	switch self.Stage {
	case downgradeGraceDeleteStageCluster:
		return downgradeGraceDeleteClusterOnceKeyPrefix + self.ClusterId
	case downgradeGraceDeleteStageObjects:
		return fmt.Sprintf("%s%s.%d", downgradeGraceDeleteObjectsOnceKeyPrefix, self.NetworkId, self.DowngradeMs)
	}
	return downgradeGraceDeleteStartOnceKey
}

func (self *downgradeGraceDeleteArgs) check() error {
	switch self.Stage {
	case downgradeGraceDeleteStageStart:
	case downgradeGraceDeleteStageCluster:
		if self.ClusterId == "" {
			return fmt.Errorf("%w: a chain with no cluster", ErrDowngradeGraceDeleteArgs)
		}
	case downgradeGraceDeleteStageObjects:
		if self.NetworkId == nil || *self.NetworkId == (server.Id{}) || self.DowngradeMs == 0 {
			return fmt.Errorf("%w: an objects stage with no network or fall", ErrDowngradeGraceDeleteArgs)
		}
	default:
		return fmt.Errorf("%w: stage %q", ErrDowngradeGraceDeleteArgs, self.Stage)
	}
	return nil
}

// The request that runs args at runAt, for at most maxTime (zero: the host's default).
func downgradeGraceDeleteRequest(args *downgradeGraceDeleteArgs, runAt time.Time, maxTime time.Duration) *sidecar.TaskRequest {
	// ids, a short string and an integer alone: the marshal cannot fail
	argsBytes, _ := json.Marshal(args)
	return &sidecar.TaskRequest{
		Name:    DowngradeGraceDeleteJobName,
		OnceKey: args.onceKey(),
		Args:    argsBytes,
		RunAt:   runAt,
		MaxTime: maxTime,
	}
}

// The start's request at runAt.
func DowngradeGraceDeleteStartRequest(runAt time.Time) *sidecar.TaskRequest {
	return downgradeGraceDeleteRequest(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageStart}, runAt, 0)
}

// One run's state.
type downgradeGraceDeleteRun struct {
	// after the grace's networks, the same cluster slot takes those whose plan ended, their content alone
	planEnd bool
	// the repos that the network taken last keeps then, its config repo and the others with settings
	configRepoId sidecar.Id
	keptRepoIds  []sidecar.Id
	ctx          context.Context
	deps         *DowngradeGraceDeleteDeps
	settings     *DowngradeGraceDeleteSettings
	args         *downgradeGraceDeleteArgs
	clock        sidecar.Clock
	now          time.Time
	firstCluster sidecar.BlobCluster
	sequencer    *model.ConfigLogSequencer
	holds        *sidecar.HoldSet
	priceTable   *evsservice.PriceTable
}

// Queues args at runAt.
func (self *downgradeGraceDeleteRun) schedule(args *downgradeGraceDeleteArgs, runAt time.Time) error {
	return self.deps.Tasks.Schedule(self.ctx, downgradeGraceDeleteRequest(args, runAt, self.settings.RunMaxTime))
}

// Queues the run's own request again at runAt: the same args under the same once key.
func (self *downgradeGraceDeleteRun) again(runAt time.Time) error {
	return self.schedule(self.args, runAt)
}

// Whether sidecar.yml stops the run now, and how long until it looks again: while the downgrade_grace mode is not on,
// which deletes nothing (IdleInterval), and while a reseed or restore hold is on, since the stores may not hold what
// the rows name (PausedRecheckInterval; answer 21). The deletion after a plan's end stops too while the host isn't sure
// of its clock, since it goes by a day.
func (self *downgradeGraceDeleteRun) halted() (bool, time.Duration) {
	mode := server.SidecarDowngradeGraceObserve
	if self.deps.Mode != nil {
		mode = self.deps.Mode()
	}
	if !mode.Deletes() {
		return true, self.settings.IdleInterval
	}
	if self.deps.Paused != nil && self.deps.Paused() {
		return true, self.settings.PausedRecheckInterval
	}
	if self.planEnd {
		deps := self.deps.PlanEnd
		if deps == nil || deps.Host == nil || deps.Host.ClockCheck == nil || !deps.Host.ClockCheck.Sure() || self.deps.Paused == nil {
			return true, self.settings.PausedRecheckInterval
		}
	}
	return false, 0
}

// One run of the job (see the section's header).
func RunDowngradeGraceDeleteJob(ctx context.Context, deps *DowngradeGraceDeleteDeps, argsBytes []byte) error {
	args := &downgradeGraceDeleteArgs{}
	if err := json.Unmarshal(argsBytes, args); err != nil {
		return fmt.Errorf("%w: %v", ErrDowngradeGraceDeleteArgs, err)
	}
	if err := args.check(); err != nil {
		return err
	}
	if deps == nil || deps.Blobs == nil || deps.Tasks == nil || deps.Budget == nil {
		return fmt.Errorf("%w: no blobs, tasks or write budget", ErrDowngradeGraceDeleteDeps)
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultDowngradeGraceDeleteSettings()
	}
	if err := settings.validate(); err != nil {
		return err
	}
	clock := deps.Clock
	if clock == nil {
		clock = sidecar.RealClock{}
	}
	run := &downgradeGraceDeleteRun{ctx: ctx, deps: deps, settings: settings, args: args, clock: clock, now: clock.Now().UTC()}
	if args.Stage == downgradeGraceDeleteStageStart {
		for _, clusterId := range deps.Blobs.MetadataClusterIds() {
			if err := run.schedule(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageCluster, ClusterId: clusterId}, run.now); err != nil {
				return err
			}
		}
		return nil
	}
	if halted, wait := run.halted(); halted {
		// nothing changes while the mode is not on, nor while a reseed or restore hold is
		return run.again(run.now.Add(wait))
	}
	firstCluster, err := deps.Blobs.FirstCluster()
	if err != nil {
		return err
	}
	run.firstCluster = firstCluster
	run.holds = deps.Holds
	if run.holds == nil {
		run.holds = sidecar.NewHoldSet(deps.Blobs, clock, nil)
	}
	run.priceTable, err = evsservice.DefaultPriceTable(settings.PriceBlockByteCount)
	if err != nil {
		return err
	}
	if args.Stage == downgradeGraceDeleteStageObjects {
		return run.objects()
	}
	run.sequencer = deps.Sequencer
	if run.sequencer == nil {
		run.sequencer, err = model.CurrentWorkerConfigLogSequencer()
		if err != nil {
			return err
		}
	}
	return run.cluster()
}

// What one of a network's repos comes to for its grace's deletion.
type downgradeGraceRepoState int

const (
	// nothing of the network's to shred: never placed, no repo/, a repo/ naming another network, or a tombstone that
	// holds no content, shredded or moved away and its content here freed (QD-1559)
	downgradeGraceRepoNone downgradeGraceRepoState = iota
	// active or deleted: the chain of its cluster moves it
	downgradeGraceRepoMovable
	// shredding, its shred still to end
	downgradeGraceRepoShredding
	// moved away with an object of it still here, its frees still to end
	downgradeGraceRepoFreeing
	// either of the two, stopped at the shred's step 4: a hold covers it and its keys are gone
	downgradeGraceRepoHeld
	// keying, moving or arriving: a create's or a migration's outcome is awaited
	downgradeGraceRepoWaiting
)

// One repo a due network's log names, as the clusters hold it.
type downgradeGraceRepo struct {
	repoId sidecar.Id
	// its metadata cluster by place/, empty when it was never placed
	clusterId string
	// nil when it was never placed
	read  *EvsRepoRead
	state downgradeGraceRepoState
}

// Whether repo/ names another network than networkId: such a repo is not the network's whatever its log says, so
// nothing of it is moved or waited for.
func repoNamesAnotherNetwork(object *protocol.EvsRepoObject, networkId server.Id) bool {
	return len(object.GetNetworkId()) == 16 && sidecar.Id(object.GetNetworkId()) != sidecar.Id(networkId)
}

// Whether a repo that is shredding, or moved away and not yet freed, is stopped at the shred's step 4: a hold covers it
// as the shred reads holds (a repo/ naming no network reads as held), and its slot/ keys, which step 2 deletes first,
// are gone. A hold read that fails is the caller's error.
func repoHeldAtStep4(ctx context.Context, holds *sidecar.HoldSet, read *EvsRepoRead, repoId sidecar.Id) (bool, error) {
	if namedId, err := sidecar.IdFromBytes(read.Object.GetNetworkId()); err == nil {
		cover, err := holds.Covering(ctx, namedId, repoId)
		if err != nil {
			return false, err
		}
		if !cover.Covered() {
			return false, nil
		}
	}
	infos, _, err := read.Cluster.List(ctx, fmt.Sprintf(repoSlotKeyPrefixFormat, sidecar.EvsKeyId(repoId)), "", 1)
	if err != nil {
		return false, err
	}
	return len(infos) == 0, nil
}

// What read comes to for networkId.
func (self *downgradeGraceDeleteRun) repoState(networkId server.Id, repoId sidecar.Id, read *EvsRepoRead) (downgradeGraceRepoState, error) {
	if read == nil || read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
		return downgradeGraceRepoNone, nil
	}
	switch read.Object.GetState() {
	case protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED:
		return downgradeGraceRepoMovable, nil
	case protocol.EvsRepoState_EVS_REPO_SHREDDED:
		return downgradeGraceRepoNone, nil
	case protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_SHREDDING:
		if read.Object.GetState() == protocol.EvsRepoState_EVS_REPO_MOVED {
			if _, left, err := movedRepoLeft(self.ctx, self.deps.Blobs, repoId, read); err != nil {
				return 0, err
			} else if !left {
				return downgradeGraceRepoNone, nil
			}
		}
		held, err := repoHeldAtStep4(self.ctx, self.holds, read, repoId)
		if err != nil {
			return 0, err
		}
		if held {
			return downgradeGraceRepoHeld, nil
		}
		if read.Object.GetState() == protocol.EvsRepoState_EVS_REPO_MOVED {
			return downgradeGraceRepoFreeing, nil
		}
		return downgradeGraceRepoShredding, nil
	}
	return downgradeGraceRepoWaiting, nil
}

// Whether the repo moved away and still has an object here, and the migration its frees run under in a deletion's place
// (evs.shred's moved row). An error for one that names no migration, which no frees can run for.
func movedRepoLeft(ctx context.Context, blobs sidecar.BlobStore, repoId sidecar.Id, read *EvsRepoRead) (sidecar.Id, bool, error) {
	if read.Object == nil || read.Object.GetState() != protocol.EvsRepoState_EVS_REPO_MOVED {
		return sidecar.Id{}, false, nil
	}
	if left, err := evsservice.EvsMovedRepoLeft(ctx, blobs, read.Cluster, repoId); err != nil || !left {
		return sidecar.Id{}, false, err
	}
	migrationId, err := sidecar.IdFromBytes(read.Object.GetMigrationId())
	if err != nil {
		return sidecar.Id{}, false, fmt.Errorf("moved away under no migration, with content left: %w", err)
	}
	return migrationId, true, nil
}

// Queues the frees of a repo of networkId that moved away and still has an object here, as evs's move completion queues
// them: evs queues them only after repo/ says moved, so a kill between the two leaves nothing on the way to delete what
// is left. Queued again, they coalesce with the ones queued. Nothing for any other repo.
func queueMovedFrees(ctx context.Context, blobs sidecar.BlobStore, tasks sidecar.Tasks, networkId server.Id, repoId sidecar.Id, read *EvsRepoRead, runAt time.Time) error {
	if read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
		return nil
	}
	migrationId, left, err := movedRepoLeft(ctx, blobs, repoId, read)
	if err != nil || !left {
		return err
	}
	return QueueRepoShred(ctx, tasks, repoId, migrationId, runAt)
}

// Every repo due's log names, each read from place/ on the first cluster and repo/ on its own.
func (self *downgradeGraceDeleteRun) repos(due *model.DowngradeGraceDue) ([]*downgradeGraceRepo, error) {
	var repoIds []sidecar.Id
	var err error
	if self.planEnd {
		self.configRepoId, self.keptRepoIds = sidecar.Id{}, nil
		var named *model.NetworkPlanEndRepos
		if named, err = model.ReadNetworkPlanEndRepos(self.ctx, self.sequencer, due.NetworkId, due.Head); err == nil {
			repoIds, self.configRepoId, self.keptRepoIds = named.Content, named.Config, named.Kept
		}
	} else {
		repoIds, err = model.DowngradeGraceRepoIds(self.ctx, self.sequencer, due)
	}
	if err != nil {
		return nil, err
	}
	repos := make([]*downgradeGraceRepo, 0, len(repoIds))
	for _, repoId := range repoIds {
		repo := &downgradeGraceRepo{repoId: repoId}
		repos = append(repos, repo)
		place, err := sidecar.ReadEvsRepoPlace(self.ctx, self.firstCluster, repoId)
		if errors.Is(err, sidecar.ErrEvsRepoNotPlaced) {
			continue
		}
		if err != nil {
			return nil, err
		}
		cluster, err := self.deps.Blobs.Cluster(place.ClusterId)
		if err != nil {
			return nil, err
		}
		repo.clusterId = place.ClusterId
		if repo.read, err = RereadRepo(self.ctx, cluster, due.NetworkId, repoId); err != nil {
			return nil, err
		}
		if self.planEnd && repo.read.Object != nil {
			if id, err := sidecar.IdFromBytes(repo.read.Object.GetNetworkId()); err != nil || id != sidecar.Id(due.NetworkId) ||
				!model.PlanEndContentKind(repo.read.Object.GetKind()) {
				return nil, errors.New("plan end: a repo whose owner or kind does not verify")
			}
		}
		if repo.state, err = self.repoState(due.NetworkId, repoId, repo.read); err != nil {
			return nil, err
		}
	}
	return repos, nil
}

// One run of a cluster's chain.
func (self *downgradeGraceDeleteRun) cluster() error {
	clusterId := self.args.ClusterId
	if !slices.Contains(self.deps.Blobs.MetadataClusterIds(), clusterId) {
		// a cluster the process no longer names: its chain ends, and a start queues the chains of those it does
		glog.Warningf("[quota][grace]%s is no metadata cluster of this process: its chain ends\n", clusterId)
		return nil
	}
	var after *model.DowngradeGraceDueCursor
	var planEndAfter *server.Id
	for {
		var dues []*model.DowngradeGraceDue
		var err error
		if self.planEnd {
			dues, planEndAfter, err = model.ListPlanEndDeletes(self.ctx, self.now, planEndAfter, self.settings.DuePageCount, self.deps.PlanEnd.Settings)
		} else {
			dues, after, err = model.ListDowngradeGraceDeleteDue(self.ctx, self.now, after, self.settings.DuePageCount, self.settings.Due)
		}
		if err != nil {
			return err
		}
		for _, due := range dues {
			unreadKey := downgradeGraceUnreadKey{clusterId: clusterId, networkId: due.NetworkId, downgradeMs: due.DowngradeTime.UnixMilli(), planEnd: self.planEnd}
			if self.deps.Unread.waits(unreadKey, self.now) {
				continue
			}
			repos, err := self.repos(due)
			if err != nil {
				if ctxErr := self.ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				// passed, nothing of it shredded or deleted: it stays due
				if downgradeGraceLogUnread(err) {
					if wait := self.deps.Unread.failed(unreadKey, self.now, self.settings); 0 < wait {
						glog.Errorf("[quota][grace]%s's log does not read, so cluster %s deletes nothing of it and looks again in %s; `sidecarctl network deleted-storage` lists it: %v\n", due.NetworkId, clusterId, wait, err)
						continue
					}
				}
				// the next run reads it again
				glog.Errorf("[quota][grace]%s's repos did not read, so cluster %s passes it: %v\n", due.NetworkId, clusterId, err)
				continue
			}
			self.deps.Unread.read(unreadKey)
			if !self.planEnd {
				if waits := graceUnprovenRepo(due.NetworkId, repos); waits != nil {
					glog.Errorf("[quota][grace]%s moved home, but its repo %s is %s here, so its own store has not proven that it holds it: nothing of the network is deleted\n",
						due.NetworkId, sidecar.EvsKeyId(waits.repoId), waits.read.Object.GetState())
					continue
				}
			}
			if self.planEnd {
				begins, err := self.beginPlanEnd(due, repos, clusterId)
				if err != nil {
					if ctxErr := self.ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					glog.Errorf("[quota][plan end]%s could not begin, so cluster %s passes it: %v\n", due.NetworkId, clusterId, err)
					continue
				}
				if !begins {
					continue
				}
			}
			holds, err := self.shred(due, repos, clusterId)
			if err == nil && !holds {
				err = self.finishIfDone(due, repos)
			}
			var halted *downgradeGraceHaltedError
			if errors.As(err, &halted) {
				// repos moved before the switch shred on; the rest wait for the next look
				glog.Infof("[quota][grace]sidecar.yml stopped cluster %s's run at %s: %v\n", clusterId, due.NetworkId, err)
				return self.again(self.now.Add(halted.wait))
			}
			if err != nil {
				return err
			}
			if holds {
				return self.again(self.now.Add(self.settings.RecheckInterval))
			}
		}
		if after != nil || planEndAfter != nil {
			continue
		}
		if !self.planEnd && self.deps.PlanEnd != nil && model.NetworkPlanEndNoticeLinked() {
			self.planEnd = true
			if halted, wait := self.halted(); halted {
				return self.again(self.now.Add(wait))
			}
			continue
		}
		return self.again(self.now.Add(self.settings.IdleInterval))
	}
}

// The first of a due network's repos that keeps the end of its grace waiting, on whichever cluster, nil for none: one that
// did not leave for the network's own store (repoLeftHome).
func graceUnprovenRepo(networkId server.Id, repos []*downgradeGraceRepo) *downgradeGraceRepo {
	for _, repo := range repos {
		if _, left := repoLeftHome(networkId, repo.read); !left {
			return repo
		}
	}
	return nil
}

// The network's repos on the chain's cluster: each active or deleted one moved and its shred queued, each one
// shredding under the network's deletion queued again, and the frees of each one moved away. Answers whether the run
// ends here, the chain looking again RecheckInterval on: the network holds the cluster's slot, a shred of its repos
// there still to end or a create's or a migration's outcome awaited, each within its bound; or the network stopped
// being due or its head moved mid-run, whose repos already moved shred on. A *downgradeGraceHaltedError when
// sidecar.yml stopped the run before a move. repos' states follow the moves.
func (self *downgradeGraceDeleteRun) shred(due *model.DowngradeGraceDue, repos []*downgradeGraceRepo, clusterId string) (bool, error) {
	networkId, deletionId := due.NetworkId, due.DeletionId
	move := &RepoShredMove{
		Budget:     self.deps.Budget,
		PriceTable: self.priceTable,
		RetryCount: self.settings.RepoTransitionRetryCount,
		BeforeWrite: func(ctx context.Context, read *EvsRepoRead) error {
			// sidecar.yml read again before each move, so a switch made mid-run stops the run here
			if halted, wait := self.halted(); halted {
				return &downgradeGraceHaltedError{wait: wait}
			}
			if !self.planEnd || due.PlanEnd == nil {
				// a grace takes no repo, whatever its state
				return errDowngradeGraceNoLongerDue
			}
			// read again at every conditional write, one after a lost answer too
			owner, err := sidecar.IdFromBytes(read.Object.GetNetworkId())
			if err != nil || owner != sidecar.Id(networkId) || !model.PlanEndContentKind(read.Object.GetKind()) {
				return errDowngradeGraceNoLongerDue
			}
			current, err := model.PlanEndDeleteDue(ctx, networkId, self.clock.Now(), self.deps.PlanEnd.Settings)
			if err != nil {
				return err
			}
			if !due.SamePlanEndDelete(current) {
				return errDowngradeGraceNoLongerDue
			}
			_, stays, err := self.planEndKeptRepos(networkId)
			if err != nil {
				return err
			}
			if !stays {
				return errDowngradeGraceNoLongerDue
			}
			return nil
		},
	}
	holds := false
	for _, repo := range repos {
		if repo.clusterId != clusterId {
			continue
		}
		switch repo.state {
		case downgradeGraceRepoMovable:
			read, err := MoveRepoToShreddingUnsigned(self.ctx, move, repo.read, networkId, repo.repoId, deletionId, self.now)
			switch {
			case errors.Is(err, errDowngradeGraceNoLongerDue):
				// repos moved before this one shred on; the next look finds the network gone from the due
				glog.Infof("[quota][grace]%s stopped being due mid-run: cluster %s keeps every repo not yet moved\n", networkId, clusterId)
				return true, nil
			case err != nil:
				return false, err
			}
			repo.read = read
			if read.MovedUnder(deletionId) && !read.Shredded() {
				// moved now: its shred has every step to run, so it holds the slot whatever covers it
				if err := QueueRepoShred(self.ctx, self.deps.Tasks, repo.repoId, deletionId, self.now); err != nil {
					return false, err
				}
				repo.state = downgradeGraceRepoShredding
				holds = true
				continue
			}
			// another writer took it first: what it left decides
			if repo.state, err = self.repoState(networkId, repo.repoId, read); err != nil {
				return false, err
			}
			switch repo.state {
			case downgradeGraceRepoMovable, downgradeGraceRepoShredding, downgradeGraceRepoWaiting:
				holds = true
			}
		case downgradeGraceRepoFreeing:
			// no slot for these: evs runs a move's frees beside any shred, and ones that never end would keep every later
			// network of the cluster waiting
			if err := queueMovedFrees(self.ctx, self.deps.Blobs, self.deps.Tasks, networkId, repo.repoId, repo.read, self.now); err != nil {
				return false, err
			}
		case downgradeGraceRepoShredding:
			if repo.read.MovedUnder(deletionId) {
				// queued again after a kill between the move and its queue, it coalesces with the one queued
				if err := QueueRepoShred(self.ctx, self.deps.Tasks, repo.repoId, deletionId, self.now); err != nil {
					return false, err
				}
			}
			// under another deletion, that deletion's own shred runs
			if self.now.Before(time.UnixMilli(repo.read.Object.GetStateMs()).Add(self.settings.ShredWaitMax)) {
				holds = true
				continue
			}
			glog.Errorf("[quota][grace]%s's repo %s on cluster %s has not finished shredding in %s: the chain goes on, and the repo and its network's log stay until it has\n",
				networkId, sidecar.EvsKeyId(repo.repoId), clusterId, self.settings.ShredWaitMax)
		case downgradeGraceRepoWaiting:
			if self.now.Before(due.EndTime.Add(self.settings.MigrationWaitMax)) {
				holds = true
				continue
			}
			glog.Errorf("[quota][grace]%s's repo %s on cluster %s is still %s, %s past its grace's end: the chain goes on, and the repo and its network's log stay until its outcome\n",
				networkId, sidecar.EvsKeyId(repo.repoId), clusterId, repo.read.Object.GetState(), self.settings.MigrationWaitMax)
		}
	}
	return holds, nil
}

// Ends a due network's grace once every repo its log names, on every cluster, is shredded, held at the shred's step 4
// or not its own: the objects stage queued first, then the head copied and deleted, the grace cleared and the hosted
// count zeroed in one transaction, which commits only while the head is where the run read the repos. The objects
// stage deletes nothing until that commits. A *downgradeGraceHaltedError, nothing written, when sidecar.yml stopped
// the run first.
func (self *downgradeGraceDeleteRun) finishIfDone(due *model.DowngradeGraceDue, repos []*downgradeGraceRepo) error {
	for _, repo := range repos {
		if repo.state != downgradeGraceRepoNone && repo.state != downgradeGraceRepoHeld {
			return nil
		}
	}
	if halted, wait := self.halted(); halted {
		return &downgradeGraceHaltedError{wait: wait}
	}
	// the network's log stays: no objects stage, and no grace to end
	if self.planEnd || due.PlanEnd != nil {
		return self.finishPlanEnd(due)
	}
	objects := &downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageObjects, NetworkId: &due.NetworkId, DowngradeMs: due.DowngradeTime.UnixMilli()}
	if err := self.schedule(objects, self.now); err != nil {
		return err
	}
	finished, err := model.FinishDowngradeGraceDelete(self.ctx, due.NetworkId, due.DowngradeTime, due.HeadVersion(), self.now, self.settings.Due)
	if err != nil {
		return err
	}
	if finished {
		glog.Infof("[quota][grace]%s's grace ended: its repos shredded or held, its head removed\n", due.NetworkId)
	}
	return nil
}

// The repos that a network keeps after its plan's end, as far as they hold something here, and whether they stand here as
// repos that stay. The config repo does while it is active, or has no repo/ at all, never placed or placed by a create that
// didn't write it, which holds nothing. The others may have been deleted by their people, or have moved away. In any other
// state the network's storage is on its way somewhere.
func (self *downgradeGraceDeleteRun) planEndKeptRepos(networkId server.Id) (kept []*downgradeGraceRepo, stays bool, returnErr error) {
	if self.configRepoId == (sidecar.Id{}) {
		return nil, false, ErrDowngradeGraceDeleteDeps
	}
	config, err := ReadPlacedRepo(self.ctx, self.deps.Blobs, self.firstCluster, networkId, self.configRepoId)
	if err != nil {
		return nil, false, err
	}
	stays = true
	if config.Object != nil {
		kept = append(kept, &downgradeGraceRepo{repoId: self.configRepoId, read: config})
		stays = config.Object.GetState() == protocol.EvsRepoState_EVS_REPO_ACTIVE && config.Object.GetKind() == protocol.RepoKind_REPO_KIND_CONFIG
	}
	for _, repoId := range self.keptRepoIds {
		read, err := ReadPlacedRepo(self.ctx, self.deps.Blobs, self.firstCluster, networkId, repoId)
		if err != nil {
			return nil, false, err
		}
		if read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
			continue
		}
		switch state := read.Object.GetState(); {
		case planEndRepoMoving(state):
			stays = false
		case state == protocol.EvsRepoState_EVS_REPO_SHREDDING, state == protocol.EvsRepoState_EVS_REPO_SHREDDED, state == protocol.EvsRepoState_EVS_REPO_MOVED:
			// counts nothing, as before (NetworkContentBytes)
		default:
			kept = append(kept, &downgradeGraceRepo{repoId: repoId, read: read})
		}
	}
	return kept, stays, nil
}

// Whether a repo in state is on its way out, or here in one of the ways that a repo arrives.
func planEndRepoMoving(state protocol.EvsRepoState) bool {
	switch state {
	case protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED,
		protocol.EvsRepoState_EVS_REPO_SHREDDING, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED:
		return false
	}
	return true
}

// Whether the deletion after a plan's end may take the network's repos on the cluster now. Not while any repo of the
// network, those with its settings first of all, moves in either direction, whose devices would lose what is on its way. Nor
// where its day passed long ago: that is told again first. Its beginning is recorded before the first repo is taken.
func (self *downgradeGraceDeleteRun) beginPlanEnd(due *model.DowngradeGraceDue, repos []*downgradeGraceRepo, clusterId string) (bool, error) {
	_, stays, err := self.planEndKeptRepos(due.NetworkId)
	if err != nil {
		return false, err
	}
	takes := false
	for _, repo := range repos {
		if repo.read != nil && repo.read.Object != nil && !repoNamesAnotherNetwork(repo.read.Object, due.NetworkId) && planEndRepoMoving(repo.read.Object.GetState()) {
			stays = false
		}
		takes = takes || (repo.clusterId == clusterId && repo.state == downgradeGraceRepoMovable)
	}
	if !stays {
		glog.Infof("[quota][plan end]%s's storage is moving, or its settings don't stand here, so nothing of it is deleted\n", due.NetworkId)
		return false, nil
	}
	if due.PlanEndLate(self.clock.Now(), self.deps.PlanEnd.Settings) {
		glog.Infof("[quota][plan end]%s's day passed long ago, so it is told another first\n", due.NetworkId)
		return false, model.TellPlanEndAgain(self.ctx, due, self.clock.Now(), self.deps.PlanEnd.Settings)
	}
	if !takes {
		return true, nil
	}
	return model.StartPlanEndDelete(self.ctx, due, self.clock.Now(), self.deps.PlanEnd.Settings)
}

// Ends the deletion after a plan's end once every repo that goes is gone or held for good. The network keeps its log and the
// repos with its settings, whose bytes are what it stores from then on. One of them that does not read or count leaves the
// network due until the next look, and is no error of the run: the chain would start over at each, and never reach a later
// one.
func (self *downgradeGraceDeleteRun) finishPlanEnd(due *model.DowngradeGraceDue) error {
	if !self.planEnd || due.PlanEnd == nil {
		return ErrDowngradeGraceDeleteDeps
	}
	deps := self.deps.PlanEnd
	var remaining int64
	kept, stays, err := self.planEndKeptRepos(due.NetworkId)
	if err == nil && stays {
		for _, repo := range kept {
			var byteCount int64
			if byteCount, err = storedRepoBytes(self.ctx, deps.Host, deps.Evs, repo.read.Cluster, repo.repoId, due.NetworkId); err != nil {
				break
			}
			remaining += byteCount
		}
	}
	if err != nil {
		if ctxErr := self.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		glog.Errorf("[quota][plan end]%s's deletion does not end now, since the repos with its settings did not count: %v\n", due.NetworkId, err)
		return nil
	}
	if !stays {
		glog.Infof("[quota][plan end]%s's settings are moving, so its deletion does not end now\n", due.NetworkId)
		return nil
	}
	if halted, wait := self.halted(); halted {
		return &downgradeGraceHaltedError{wait: wait}
	}
	_, err = model.FinishPlanEndDelete(self.ctx, due, remaining, self.clock.Now(), deps.Settings)
	return err
}

// The objects stage (see the section's header).
func (self *downgradeGraceDeleteRun) objects() error {
	networkId := *self.args.NetworkId
	downgradeTime := time.UnixMilli(self.args.DowngradeMs).UTC()
	ended, err := model.DowngradeGraceDeleteEnded(self.ctx, networkId, downgradeTime)
	if err != nil {
		return err
	}
	if !ended {
		due, err := model.CheckDowngradeGraceDeleteDue(self.ctx, networkId, downgradeTime, self.now, self.settings.Due)
		if err != nil {
			return err
		}
		if due == nil {
			// paid again, fallen again or gone since its repos were shredded: what is left is not this deletion's
			return nil
		}
		// queued ahead of the grace's end, which a chain commits or finds the network no longer due
		return self.again(self.now.Add(self.settings.RecheckInterval))
	}
	// api's soft state for the log, no object a hold keeps
	if err := model.DeleteNetworkLogKeys(self.ctx, networkId, self.settings.RedisTimeout); err != nil {
		return err
	}

	// a hold of the network defers every object left until its end; one placed mid-run stops the deletes where it is
	// first read, at the bound before each DELETE
	var cover *sidecar.HoldCover
	changed := false
	beforeDelete := func(ctx context.Context, key string) (bool, error) {
		next, err := self.holds.CoveringAtDelete(ctx, cover, sidecar.Id(networkId), sidecar.Id{})
		if err != nil {
			return false, err
		}
		cover = next
		return !cover.Covered(), nil
	}
	// sidecar.yml and the network read again before each page: a switch made since stops the deletes until the stage
	// looks again, and a network that paid since keeps what is left
	var haltWait time.Duration
	beforePage := func(ctx context.Context) (bool, error) {
		if halted, wait := self.halted(); halted {
			haltWait = wait
			return false, nil
		}
		ended, err := model.DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
		if err != nil {
			return false, err
		}
		changed = !ended
		return ended, nil
	}
	stopped := func() error {
		if 0 < haltWait {
			glog.Infof("[quota][grace]sidecar.yml stopped the deletion of %s's hosted log: it looks again in %s\n", networkId, haltWait)
			return self.again(self.now.Add(haltWait))
		}
		if changed {
			glog.Infof("[quota][grace]%s changed while its hosted log's objects were deleted: the rest stay\n", networkId)
			return nil
		}
		return self.again(self.lookAgainAt(cover))
	}
	if ok, err := beforeDelete(self.ctx, ""); err != nil {
		return err
	} else if !ok {
		return stopped()
	}

	gkmDeps := &gkmservice.SidecarObjectsDeleteDeps{
		Blobs:  self.deps.Blobs,
		Budget: self.deps.Budget,
		Holds:  self.holds,
		Clock:  self.clock,
		Settings: &gkmservice.SidecarObjectsDeleteSettings{
			ListPageCount:       self.settings.ListPageCount,
			HoldRecheckInterval: self.settings.HoldRecheckInterval,
		},
	}
	var after *server.Id
	for {
		sidecarIds, err := model.ListNetworkSidecarIds(self.ctx, networkId, after, self.settings.SidecarPageCount)
		if err != nil {
			return err
		}
		if len(sidecarIds) == 0 {
			break
		}
		if ok, err := beforePage(self.ctx); err != nil {
			return err
		} else if !ok {
			return stopped()
		}
		gkmSidecarIds := make([]sidecar.Id, 0, len(sidecarIds))
		for _, sidecarId := range sidecarIds {
			gkmSidecarIds = append(gkmSidecarIds, sidecar.Id(sidecarId))
		}
		result, err := gkmservice.DeleteSidecarObjects(self.ctx, gkmDeps, sidecar.Id(networkId), gkmSidecarIds)
		if err != nil {
			return err
		}
		if result.Held {
			return self.again(result.LookAgainAt)
		}
		after = &sidecarIds[len(sidecarIds)-1]
	}
	if ok, err := beforePage(self.ctx); err != nil {
		return err
	} else if !ok {
		return stopped()
	}
	result, err := gkmservice.DeleteDelegationKeys(self.ctx, gkmDeps, sidecar.Id(networkId))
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
			return err
		}
		if !done {
			return stopped()
		}
	}
	glog.Infof("[quota][grace]%s's hosted log, its sidecars' gkm objects and its keys are deleted\n", networkId)
	return nil
}

func (self *downgradeGraceDeleteRun) lookAgainAt(cover *sidecar.HoldCover) time.Time {
	return holdLookAgainAt(cover, self.now, self.settings.HoldRecheckInterval)
}

// When to look again under cover: its end, or recheckInterval after now, whichever comes first; a nil cover, which no
// read gave, at the interval.
func holdLookAgainAt(cover *sidecar.HoldCover, now time.Time, recheckInterval time.Duration) time.Time {
	recheck := now.Add(recheckInterval)
	if cover == nil {
		return recheck
	}
	if expireTime, bounded := cover.ExpireTime(); bounded && expireTime.Before(recheck) {
		return expireTime
	}
	return recheck
}
