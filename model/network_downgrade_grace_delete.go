package model

// The rows' side of a downgrade grace's deletion (storage-grace-delete; DESIGN.md §11.13.1's delete row, §19.4's
// downgrade grace, §20.7's delete row, D-OPS-23, §21.9 with owner decision 526; FS-136). taskworker's
// quota.downgrade_grace_delete (sidecarrestore/network_evs_delete.go) waits until every repo of the network left for its
// own store and its content here is freed, one network at a time per metadata cluster, then removes its hosted log. It
// takes no repo itself. What it reads and writes here:
//
//	due      still on Community after the same fall, or with no fall and the same first pass (QD-1933), no plan that
//	         keeps its store with us, no log on its way here, the hosted log moved home by the person at least
//	         the shortest grace ago (owner decision 1188; network_log_hosted.go), its kind set, its end passed,
//	         and its shortest warning lead sent and given its whole lead (the pass's own rule before
//	         deps.QueueDelete). Read again in the transaction that ends the grace, with the head row
//	         (CheckDowngradeGraceDeleteDue)
//	id       what names the deletion: the first 16 bytes of SHA-256("UR downgrade grace" || network_id ||
//	         NDT ms, 8 bytes big-endian), the same on every run for one fall (DowngradeGraceDeletionId)
//	repos    the repos the network's hosted log names, RestoreRepoIds's read of the worker's sequencer, taken only
//	         while the store's log reaches the head row and passes through it, so a store that lost part of the log
//	         deletes nothing by what is left of it (DowngradeGraceRepoIds)
//	finish   once every repo is shredded or held at the shred's step 4, in one transaction: the head row locked, due
//	         read again with the head where the run read it, the head row copied into the holds that cover the network
//	         (copyHeldAclHeadBeforeRemovalInTx) and deleted, the grace columns and the warnings cleared, and the
//	         hosted count set to zero, since from then storage counts nothing for the network
//	         (FinishDowngradeGraceDelete)
//	ended    what the deletion's last step asks before it deletes the hosted log's objects: the network is still
//	         on Community after the same fall or has the same change start, its head row is gone, and no log of it is
//	         on its way here again (DowngradeGraceDeleteEnded)
//	queue    the pass's QueueDelete, which queues the job through what taskworker set
//	         (QueueDowngradeGraceDelete, SetDowngradeGraceDeleteQueue)
//
// The network's sidecars (ListNetworkSidecarIds), whose gkm objects go, and the Redis keys api keeps for its log
// (DeleteNetworkLogKeys) are read and deleted here too.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The prefix of the deletion id's hash.
const downgradeGraceDeletionIdDomain = "UR downgrade grace"

// The deletion id of networkId's grace after its fall at downgradeTime.
func DowngradeGraceDeletionId(networkId server.Id, downgradeTime time.Time) sidecar.Id {
	hash := sha256.New()
	hash.Write([]byte(downgradeGraceDeletionIdDomain))
	hash.Write(networkId.Bytes())
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(downgradeTime.UnixMilli()))
	hash.Write(ms[:])
	var id sidecar.Id
	copy(id[:], hash.Sum(nil)[:16])
	return id
}

// One network due for deletion.
type DowngradeGraceDue struct {
	// Only for a plan's end (network_plan_end_delete.go), which never takes a log.
	PlanEnd       *NetworkPlanEndDeletion
	NetworkId     server.Id
	EndTime       time.Time
	DowngradeTime time.Time
	DeletionId    sidecar.Id
	// the head row at the read, nil with none
	Head       *NetworkAclHead
	changeTime *time.Time
}

// The head's version at the read, 0 with no head.
func (self *DowngradeGraceDue) HeadVersion() uint64 {
	if self.Head == nil {
		return 0
	}
	return self.Head.Version
}

// Whether the row is due at now under settings: kind set, end passed, the shortest lead sent and its lead passed.
func downgradeGraceRowDue(row downgradeGraceRow, now time.Time, settings *DowngradeGraceSettings) bool {
	if !row.exists || row.endTime == nil || row.kind == "" || now.Before(*row.endTime) {
		return false
	}
	leads := slices.Clone(settings.LapseLeadDays)
	if row.kind == NetworkDowngradeGraceKindChosen {
		leads = slices.Clone(settings.ChosenLeadDays)
	}
	if len(leads) == 0 {
		return true
	}
	slices.Sort(leads)
	shortest := leads[0]
	return row.warnedLeadDays != nil && *row.warnedLeadDays <= shortest && row.warnedTime != nil &&
		!now.Before(row.warnedTime.Add(time.Duration(shortest)*24*time.Hour))
}

// The network read in tx: due after its fall at downgradeTime, with its head; nil when not. The tier is read from the
// balances in tx, never the tier cache. With lockHead the head row is locked until tx ends, after the grace's row,
// which this read always locks, so no hand-back raises the head between this read and what tx then does with it.
func checkDowngradeGraceDeleteDueInTx(ctx context.Context, tx server.PgTx, networkId server.Id, downgradeTime time.Time, now time.Time, settings *DowngradeGraceSettings, lockHead bool) (*DowngradeGraceDue, error) {
	_, tier := loadNetworkTierWithConn(ctx, tx, networkId)
	if networkStoragePlanHostsInTx(ctx, tx, networkId) || networkLogArrivingInTx(ctx, tx, networkId) {
		// its store is here, or on its way
		return nil, nil
	}
	if movedTime := networkLogMovedTimeInTx(ctx, tx, networkId); movedTime == nil || now.Before(movedTime.Add(networkDowngradeGraceSettings.shortest())) {
		// what this would delete is the only copy, or was until less than a grace ago
		return nil, nil
	}
	row := loadDowngradeGraceRowInTx(ctx, tx, networkId)
	if !downgradeGraceRowDue(row, now, settings) {
		return nil, nil
	}
	if row.kind == NetworkDowngradeGraceKindChange {
		if (tier.tier != NetworkTierPro && tier.tier != NetworkTierFree) || row.changeTime == nil ||
			row.changeTime.UnixMilli() != downgradeTime.UnixMilli() || !networkStoragePlanRulesLinked() {
			return nil, nil
		}
	} else if tier.tier != NetworkTierFree {
		return nil, nil
	}
	readHead := getNetworkAclHeadInTx
	if lockHead {
		readHead = lockNetworkAclHeadInTx
	}
	head, err := readHead(ctx, tx, networkId)
	if err != nil {
		return nil, err
	}
	if row.kind == NetworkDowngradeGraceKindChange && head == nil {
		return nil, nil
	}
	return &DowngradeGraceDue{
		NetworkId:     networkId,
		EndTime:       *row.endTime,
		DowngradeTime: downgradeTime,
		DeletionId:    DowngradeGraceDeletionId(networkId, downgradeTime),
		Head:          head,
		changeTime:    row.changeTime,
	}, nil
}

// The network's fall as the source of truth reads it, false with none or another than downgradeTime when that is set.
func downgradeGraceFall(ctx context.Context, networkId server.Id, downgradeTime time.Time) (time.Time, bool) {
	fallTime, _, fell := NetworkDowngradeTime(ctx, networkId)
	if !fell && networkStoragePlanRulesLinked() {
		// Pro has no market fall, nor has a network that never had a plan. The persisted start survives a late warning
		// and the deletion's objects stage.
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT grace_change_time FROM network_quota_state
				WHERE network_id = $1 AND grace_change_time IS NOT NULL
			`, networkId)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&fallTime))
					fell = true
				}
			})
		})
	}
	if !fell {
		return time.Time{}, false
	}
	if !downgradeTime.IsZero() && fallTime.UnixMilli() != downgradeTime.UnixMilli() {
		return time.Time{}, false
	}
	return fallTime.UTC(), true
}

// The network due for deletion at now, after its fall at downgradeTime (zero for whatever fall it has), with its head;
// nil when it is not: paid again, fallen again since, or its grace cleared or not yet at its end.
func CheckDowngradeGraceDeleteDue(ctx context.Context, networkId server.Id, downgradeTime time.Time, now time.Time, settings *DowngradeGraceSettings) (due *DowngradeGraceDue, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, ErrNetworkQuotaStateUnavailable
	}
	if settings == nil {
		settings = DefaultDowngradeGraceSettings()
	}
	if r := server.HandleError(func() {
		fallTime, fell := downgradeGraceFall(ctx, networkId, downgradeTime)
		if !fell {
			return
		}
		server.Tx(ctx, func(tx server.PgTx) {
			due, returnErr = checkDowngradeGraceDeleteDueInTx(ctx, tx, networkId, fallTime, now, settings, false)
		})
	}); r != nil {
		return nil, errors.New("downgrade grace delete: the network's grace did not read")
	}
	return
}

// The store's log is absent under the network's head row, ends before it, or does not pass through it: its repo rows
// are not the hosted log's, so nothing is shredded or deleted by them.
var ErrDowngradeGraceLogOffHead = errors.New("the store's log is not at the network's head row")

// Objects stand where the network's log would, and none of them is an entry: nobody can say which repos it had, so
// nothing is shredded or deleted by it, the objects included.
var ErrDowngradeGraceLogUnread = errors.New("the network's log holds no entry that reads")

// The repos a due network's hosted log names, for its grace's deletion: sequencer.RestoreRepoIds's read, nil with no
// log. With a head row, the store's log is first verified to reach the row and pass through it, as the restore's heads
// step holds a head to its log (verifiedTip); the log only grows, so the repos are then read at the row or past it.
// ErrDowngradeGraceLogOffHead when it does not, or when a head row has no log. With no head row nothing says that a log
// should be there, so one that is missing names no repo only while no object stands in its place:
// ErrDowngradeGraceLogUnread otherwise.
func DowngradeGraceRepoIds(ctx context.Context, sequencer *ConfigLogSequencer, due *DowngradeGraceDue) ([]sidecar.Id, error) {
	if head := due.Head; head != nil {
		err := sequencer.withFreshLog(ctx, due.NetworkId, func(log *sidecar.ConfigLog) error {
			if log == nil {
				return fmt.Errorf("%w: no log under a head at %d", ErrDowngradeGraceLogOffHead, head.Version)
			}
			state := log.State()
			if tip := state.Pin().GetVersion(); tip < head.Version {
				return fmt.Errorf("%w: the log ends at %d under a head at %d", ErrDowngradeGraceLogOffHead, tip, head.Version)
			}
			if state.RetentionPoint() <= head.Version && !state.OnChain(&bridge.AuthPin{Version: head.Version, Chain: head.Chain}) {
				return fmt.Errorf("%w: the log does not pass through the head at %d", ErrDowngradeGraceLogOffHead, head.Version)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	repoIds, found, err := sequencer.RestoreRepoIds(ctx, due.NetworkId)
	if err != nil {
		return nil, err
	}
	if !found {
		if due.Head != nil {
			return nil, fmt.Errorf("%w: no log under a head at %d", ErrDowngradeGraceLogOffHead, due.Head.Version)
		}
		infos, _, err := sequencer.cluster.List(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(due.NetworkId)), "", 1)
		if err != nil {
			return nil, err
		}
		if len(infos) != 0 {
			return nil, ErrDowngradeGraceLogUnread
		}
		return nil, nil
	}
	return repoIds, nil
}

// Where a listing of the due networks stopped: the last row it read.
type DowngradeGraceDueCursor struct {
	EndTime   time.Time
	NetworkId server.Id
}

// The networks due for deletion at now among the next limit rows past their end, earliest end first, network id
// breaking ties, starting after the cursor when it is set. next is where the following page starts, nil once the rows
// ran out; a page may hold no due network and still have a next.
func ListDowngradeGraceDeleteDue(ctx context.Context, now time.Time, after *DowngradeGraceDueCursor, limit int, settings *DowngradeGraceSettings) (dues []*DowngradeGraceDue, next *DowngradeGraceDueCursor, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, nil, ErrNetworkQuotaStateUnavailable
	}
	if settings == nil {
		settings = DefaultDowngradeGraceSettings()
	}
	limit = max(limit, 1)
	candidates := []*DowngradeGraceDueCursor{}
	var afterEndTime *time.Time
	var afterNetworkId *server.Id
	if after != nil {
		endTime := after.EndTime.UTC()
		afterEndTime, afterNetworkId = &endTime, &after.NetworkId
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT network_id, grace_end_time
					FROM network_quota_state
					WHERE
						grace_end_time IS NOT NULL AND
						grace_kind IS NOT NULL AND
						grace_end_time <= $1 AND
						($2::timestamp IS NULL OR (grace_end_time, network_id) > ($2::timestamp, $3::uuid))
					ORDER BY grace_end_time, network_id
					LIMIT $4
				`,
				now.UTC(),
				afterEndTime,
				afterNetworkId,
				limit,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					candidate := &DowngradeGraceDueCursor{}
					server.Raise(result.Scan(&candidate.NetworkId, &candidate.EndTime))
					candidate.EndTime = candidate.EndTime.UTC()
					candidates = append(candidates, candidate)
				}
			})
		})
	}); r != nil {
		return nil, nil, errors.New("downgrade grace delete: the due networks did not read")
	}
	dues = []*DowngradeGraceDue{}
	for _, candidate := range candidates {
		due, err := CheckDowngradeGraceDeleteDue(ctx, candidate.NetworkId, time.Time{}, now, settings)
		if err != nil {
			return nil, nil, err
		}
		if due != nil {
			dues = append(dues, due)
		}
	}
	if limit <= len(candidates) {
		next = candidates[len(candidates)-1]
	}
	return dues, next, nil
}

// Ends the network's grace once its hosted repos are shredded or held (see the file header): in one transaction, due
// read again, the head row copied into the holds that cover the network and deleted, the grace and its warnings
// cleared, and the hosted count set to zero. Answers false, changing nothing, when the network is no longer due after
// its fall at downgradeTime, or its head is no longer at headVersion (0 for none), where the caller read the repos it
// found shredded or held: a log that grew since may name a repo the caller never read.
func FinishDowngradeGraceDelete(ctx context.Context, networkId server.Id, downgradeTime time.Time, headVersion uint64, now time.Time, settings *DowngradeGraceSettings) (finished bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkQuotaStateUnavailable
	}
	if settings == nil {
		settings = DefaultDowngradeGraceSettings()
	}
	if r := server.HandleError(func() {
		fallTime, fell := downgradeGraceFall(ctx, networkId, downgradeTime)
		if !fell {
			return
		}
		committed := false
		server.Tx(ctx, func(tx server.PgTx) {
			// a retried transaction starts over
			committed = false
			// the head row locked as it is read: a hand-back that raises it waits for this transaction, so the row
			// removed below is the one read here, at headVersion or not at all
			due, err := checkDowngradeGraceDeleteDueInTx(ctx, tx, networkId, fallTime, now, settings, true)
			server.Raise(err)
			if due == nil || due.HeadVersion() != headVersion {
				return
			}
			copyHeldAclHeadBeforeRemovalInTx(ctx, tx, networkId, now)
			removeNetworkAclHeadInTx(ctx, tx, networkId)
			// Leave the change start with the removed head so the objects stage checks the same deletion.
			clearDowngradeGraceInTx(ctx, tx, networkId)
			// §20.7's delete row: from then storage counts nothing for the network. Its repos are shredded, or held
			// with their keys gone, and the nightly count writes what the clusters hold from then on.
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_quota_state
					SET stored_byte_count = 0, storage_over = false, grace_change_time = $2
					WHERE network_id = $1
				`,
				networkId, due.changeTime,
			))
			committed = true
		})
		finished = committed
	}); r != nil {
		return false, errors.New("downgrade grace delete: the grace's end did not commit")
	}
	return
}

// Whether networkId's hosted log is removed after its fall at downgradeTime and nothing changed since, each read at the
// source of truth. A Community network must still have the same fall, or like Pro the same change start.
// The objects stage requires the head to remain absent, the network to keep its own store, and no log to be on its way
// here, whose objects would lie where the old one's did.
func DowngradeGraceDeleteEnded(ctx context.Context, networkId server.Id, downgradeTime time.Time) (ended bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkQuotaStateUnavailable
	}
	if r := server.HandleError(func() {
		start, fell := downgradeGraceFall(ctx, networkId, downgradeTime)
		if !fell {
			return
		}
		server.Tx(ctx, func(tx server.PgTx) {
			ended = false
			_, tier := loadNetworkTierWithConn(ctx, tx, networkId)
			row := loadDowngradeGraceRowInTx(ctx, tx, networkId)
			if row.changeTime != nil {
				if (tier.tier != NetworkTierPro && tier.tier != NetworkTierFree) || !networkStoragePlanRulesLinked() ||
					row.endTime != nil || row.changeTime.UnixMilli() != start.UnixMilli() {
					return
				}
			} else if tier.tier != NetworkTierFree {
				return
			}
			if networkStoragePlanHostsInTx(ctx, tx, networkId) || networkLogArrivingInTx(ctx, tx, networkId) {
				return
			}
			head, err := getNetworkAclHeadIn(ctx, tx, networkId)
			server.Raise(err)
			ended = head == nil
		})
	}); r != nil {
		return false, errors.New("downgrade grace delete: the grace's end did not read")
	}
	return
}

// What queues the deletion job in a pass's transaction.
type DowngradeGraceDeleteQueue func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error

// The pass's queue of the deletion job, which taskworker sets at init (taskworker/downgrade_grace_jobs.go), since
// model imports no taskworker.
var downgradeGraceDeleteQueue atomic.Pointer[DowngradeGraceDeleteQueue]

// Sets what QueueDowngradeGraceDelete queues through; nil for none.
func SetDowngradeGraceDeleteQueue(queue DowngradeGraceDeleteQueue) {
	if queue == nil {
		downgradeGraceDeleteQueue.Store(nil)
		return
	}
	downgradeGraceDeleteQueue.Store(&queue)
}

// DowngradeGraceDeps.QueueDelete for a process that runs the deletion job: queues it in tx through what taskworker
// set. ErrDowngradeGraceDeleteUnavailable while nothing is set, so the network stays overdue and nothing is queued.
func QueueDowngradeGraceDelete(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error {
	queue := downgradeGraceDeleteQueue.Load()
	if queue == nil {
		return ErrDowngradeGraceDeleteUnavailable
	}
	return (*queue)(ctx, tx, networkId, grace)
}

// Up to limit of the network's sidecars, every one sidecar_identity holds, revoked ones included, in id order after
// after (nil: from the first).
func ListNetworkSidecarIds(ctx context.Context, networkId server.Id, after *server.Id, limit int) (sidecarIds []server.Id, returnErr error) {
	sidecarIds = []server.Id{}
	if !server.SidecarMg1Linked() {
		return sidecarIds, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT sidecar_id
					FROM sidecar_identity
					WHERE network_id = $1 AND ($2::uuid IS NULL OR $2::uuid < sidecar_id)
					ORDER BY sidecar_id
					LIMIT $3
				`,
				networkId,
				after,
				max(limit, 1),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var sidecarId server.Id
					server.Raise(result.Scan(&sidecarId))
					sidecarIds = append(sidecarIds, sidecarId)
				}
			})
		})
	}); r != nil {
		return nil, errors.New("downgrade grace delete: the network's sidecars did not read")
	}
	return sidecarIds, nil
}

// The network's {acl_} keys, one hash slot: §7.9's {acl_}e and §8.9's {acl_}v, the limiter's {acl_}q and the reseed's
// {acl_}r.
func NetworkAclKeys(networkId server.Id) []string {
	return []string{
		sidecar.AclVersionKey(sidecar.Id(networkId)),
		sidecar.AclEntryCacheKey(sidecar.Id(networkId)),
		configLogLimitKey(networkId),
		configReseedKey(networkId),
	}
}

// The Redis keys api keeps for the network's hosted log: its {acl_} keys, and {scf_}, its sidecars' stated features.
func NetworkLogKeys(networkId server.Id) []string {
	return append(NetworkAclKeys(networkId), sidecarFeaturesKey(networkId))
}

// Deletes the network's {acl_} keys in one DEL, then {scf_}, which is another hash slot, the two calls bounded by
// timeout together. Keys already gone are no error.
func DeleteNetworkLogKeys(ctx context.Context, networkId server.Id, timeout time.Duration) error {
	boundedCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return server.RedisWithDeadline(boundedCtx, func(r server.RedisClient) error {
		if err := r.Del(boundedCtx, NetworkAclKeys(networkId)...).Err(); err != nil {
			return err
		}
		return r.Del(boundedCtx, sidecarFeaturesKey(networkId)).Err()
	})
}

// Sets the network's grace as the pass leaves it at its end: kind, end, and the shortest lead sent at warnedTime, its
// hosted log moved home a lapse's grace before the end. For tests, which turn the move on.
func Testing_SetNetworkDowngradeGraceDue(ctx context.Context, networkId server.Id, kind string, endTime time.Time, warnedLeadDays int, warnedTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_quota_state (network_id, grace_kind, grace_end_time, grace_warned_lead_days, grace_warned_time)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (network_id) DO UPDATE
				SET
					grace_kind = EXCLUDED.grace_kind,
					grace_end_time = EXCLUDED.grace_end_time,
					grace_warned_lead_days = EXCLUDED.grace_warned_lead_days,
					grace_warned_time = EXCLUDED.grace_warned_time
			`,
			networkId,
			kind,
			endTime.UTC(),
			warnedLeadDays,
			warnedTime.UTC(),
		))
		Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, endTime.Add(-networkDowngradeGraceSettings.LapseGrace))
	})
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}
