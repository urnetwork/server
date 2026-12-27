package model

// The deletion of our copy of a network's files after its plan's end (owner decision 1504), as the rows judge it. The job
// is quota.downgrade_grace_delete's, which takes these networks after a downgrade grace's (sidecarrestore/
// network_evs_delete.go). One rule decides it, and a compute account's suspension deletes nothing by itself (owner
// decision 1203): a network whose plan runs keeps everything, however long its credit is out.
//
//	due      nothing pays, read from the plans and the credit; the day came, and everyone who may act was told it, the
//	         last time a whole day ago (NetworkPlanEndDeletion.due); nothing holds it; no storage moves in either
//	         direction; no payment is on its way, and no invoice open (network_payment_under_way.go); our servers have
//	         the network's log, at a head row. Read again before each repo, and in the transaction that ends it
//	content  the repos of files, sessions, mail, saved passwords and keys, and of what each agent keeps
//	         (PlanEndContentKind), taken only from a log that stands exactly at the head row
//	stays    the log, its head and the repos with the network's settings, so its devices go on working: the config repo, the
//	         mail's settings, a Team's directory, the listeners and the lists of agents. A log takes no second one of them
//	late     a day that passed LateAfter ago without a deletion, because someone had closed it, is told again first
//	begun    start_time, before the first repo is taken: from then on nobody is told another day
//	ended    deleted_time, with the count of what stays

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The deletion that each repo names, the same on every run of one round. It keeps the whole precision of the round's
// time, and never meets a downgrade grace's.
func PlanEndDeletionId(networkId server.Id, unpaidTime time.Time) sidecar.Id {
	hash := sha256.New()
	hash.Write([]byte("UR plan end"))
	hash.Write(networkId.Bytes())
	var micros [8]byte
	binary.BigEndian.PutUint64(micros[:], uint64(unpaidTime.UnixMicro()))
	hash.Write(micros[:])
	var id sidecar.Id
	copy(id[:], hash.Sum(nil))
	return id
}

// The network as due at now, with its head; nil when it isn't. With lock its rows are locked until tx ends.
func planEndDeleteDueInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time, settings *NetworkPlanEndNoticeSettings, lock bool) (*DowngradeGraceDue, error) {
	if !networkPlanEndNoticesOn() {
		return nil, nil
	}
	plan := loadNetworkPlanEndIn(ctx, tx, networkId, now, settings, lock)
	if plan == nil || !plan.fixed || plan.moving || plan.paying || plan.invoicing || plan.DeletedTime != nil || !plan.due(now, settings) {
		return nil, nil
	}
	headOf := getNetworkAclHeadInTx
	if lock {
		headOf = lockNetworkAclHeadInTx
	}
	head, err := headOf(ctx, tx, networkId)
	if err != nil || head == nil || head.Version == 0 || len(head.Chain) == 0 {
		return nil, err
	}
	return &DowngradeGraceDue{
		NetworkId:  networkId,
		Head:       head,
		PlanEnd:    &plan.NetworkPlanEndDeletion,
		EndTime:    plan.DeleteTime,
		DeletionId: PlanEndDeletionId(networkId, plan.UnpaidTime),
	}, nil
}

func planEndNoticeSettingsOr(settings *NetworkPlanEndNoticeSettings) *NetworkPlanEndNoticeSettings {
	if settings == nil {
		return DefaultNetworkPlanEndNoticeSettings()
	}
	return settings
}

// The network as due for the deletion after its plan's end at now, nil when it isn't.
func PlanEndDeleteDue(ctx context.Context, networkId server.Id, now time.Time, settings *NetworkPlanEndNoticeSettings) (due *DowngradeGraceDue, returnErr error) {
	if !NetworkPlanEndNoticeLinked() {
		return nil, ErrNetworkPlanEndNoticeUnavailable
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			due, err = planEndDeleteDueInTx(ctx, tx, networkId, now, planEndNoticeSettingsOr(settings), false)
			server.Raise(err)
		})
	}); r != nil {
		return nil, errors.New("network plan end: whether the deletion is due did not read")
	}
	return due, nil
}

// The due networks among the next limit rows whose day has come, in network order after after. next is where the following
// page starts, nil once the rows ran out.
func ListPlanEndDeletes(ctx context.Context, now time.Time, after *server.Id, limit int, settings *NetworkPlanEndNoticeSettings) (dues []*DowngradeGraceDue, next *server.Id, returnErr error) {
	if !NetworkPlanEndNoticeLinked() {
		return nil, nil, ErrNetworkPlanEndNoticeUnavailable
	}
	if limit <= 0 {
		return nil, nil, errors.New("network plan end: a page of no networks")
	}
	if !networkPlanEndNoticesOn() {
		return nil, nil, nil
	}
	networkIds := []server.Id{}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT network_id
				FROM network_plan_end_deletion
				WHERE
					deleted_time IS NULL AND told_time IS NOT NULL AND held_reason IS NULL AND delete_time <= $1 AND
					($2::uuid IS NULL OR $2 < network_id)
				ORDER BY network_id
				LIMIT $3
			`, now.UTC(), after, limit)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					server.Raise(result.Scan(&networkId))
					networkIds = append(networkIds, networkId)
				}
			})
		})
	}); r != nil {
		return nil, nil, errors.New("network plan end: the networks whose day came did not read")
	}
	for _, networkId := range networkIds {
		due, err := PlanEndDeleteDue(ctx, networkId, now, settings)
		if err != nil {
			return nil, nil, err
		}
		if due != nil {
			dues = append(dues, due)
		}
	}
	if len(networkIds) == limit {
		next = &networkIds[len(networkIds)-1]
	}
	return dues, next, nil
}

// Whether both reads name the same deletion at the identical head.
func (self *DowngradeGraceDue) SamePlanEndDelete(current *DowngradeGraceDue) bool {
	return self != nil && current != nil && self.PlanEnd != nil && current.PlanEnd != nil &&
		self.NetworkId == current.NetworkId && self.PlanEnd.UnpaidTime.Equal(current.PlanEnd.UnpaidTime) &&
		self.Head != nil && current.Head != nil && self.Head.Version == current.Head.Version &&
		bytes.Equal(self.Head.Chain, current.Head.Chain)
}

// What a network's log names, by what becomes of it after the network's plan's end.
type NetworkPlanEndRepos struct {
	// deleted
	Content []sidecar.Id
	// what stays: the config repo, and the others with settings
	Config sidecar.Id
	Kept   []sidecar.Id
}

// Whether a repo of the kind goes after its network's plan's end, as the mails say (controller/storage_plan_end.go). One of
// a kind that isn't named here stays, since no mail told that it goes.
func PlanEndContentKind(kind protocol.RepoKind) bool {
	switch kind {
	case protocol.RepoKind_REPO_KIND_GENERAL, protocol.RepoKind_REPO_KIND_RECORD, protocol.RepoKind_REPO_KIND_TEAM_RECORD,
		protocol.RepoKind_REPO_KIND_VAULT, protocol.RepoKind_REPO_KIND_MAILBOX, protocol.RepoKind_REPO_KIND_SECRET,
		protocol.RepoKind_REPO_KIND_AGENT:
		return true
	}
	return false
}

// The repos that the network's log names, from one verified state exactly at head. A log that is missing, or stands
// anywhere else, names none: ErrDowngradeGraceLogOffHead.
func ReadNetworkPlanEndRepos(ctx context.Context, sequencer *ConfigLogSequencer, networkId server.Id, head *NetworkAclHead) (*NetworkPlanEndRepos, error) {
	if head == nil {
		return nil, ErrDowngradeGraceLogOffHead
	}
	repos := &NetworkPlanEndRepos{}
	err := sequencer.withFreshLog(ctx, networkId, func(log *sidecar.ConfigLog) error {
		if log == nil {
			return ErrDowngradeGraceLogOffHead
		}
		state := log.State()
		if state.Pin().GetVersion() != head.Version || !state.OnChain(&bridge.AuthPin{Version: head.Version, Chain: head.Chain}) {
			return ErrDowngradeGraceLogOffHead
		}
		acl, err := state.Acl()
		if err != nil {
			return err
		}
		config, ok := acl.ConfigRepoId()
		if !ok || config == (sidecar.Id{}) || !bytes.Equal(state.Genesis().GetConfigRepoId(), config.Bytes()) ||
			!bytes.Equal(state.Genesis().GetNetworkId(), networkId.Bytes()) {
			return ErrDowngradeGraceLogOffHead
		}
		repos.Config, repos.Content, repos.Kept = config, nil, nil
		for _, id := range acl.RepoIds() {
			switch {
			case id == config:
			case PlanEndContentKind(acl.Repo(id).GetKind()):
				repos.Content = append(repos.Content, id)
			default:
				repos.Kept = append(repos.Kept, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return repos, nil
}

// Records, before the first repo is taken, that the deletion began. False where the network is no longer due.
func StartPlanEndDelete(ctx context.Context, due *DowngradeGraceDue, now time.Time, settings *NetworkPlanEndNoticeSettings) (started bool, returnErr error) {
	if due == nil || due.PlanEnd == nil || !NetworkPlanEndNoticeLinked() {
		return false, ErrNetworkPlanEndNoticeUnavailable
	}
	first := false
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			started, first = false, false
			current, err := planEndDeleteDueInTx(ctx, tx, due.NetworkId, now, planEndNoticeSettingsOr(settings), true)
			server.Raise(err)
			if !due.SamePlanEndDelete(current) {
				return
			}
			started, first = true, current.PlanEnd.StartTime == nil
			if first {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_plan_end_deletion SET start_time = $2 WHERE network_id = $1
				`, due.NetworkId, now.UTC()))
			}
		})
	}); r != nil {
		return false, errors.New("network plan end: the deletion's start did not commit")
	}
	if first {
		glog.Infof("[quota][plan end]%s's files are deleted from now on: its plan ended %s, nothing pays since %s, and its day was %s\n",
			due.NetworkId, due.PlanEnd.EndTime.Format(time.DateOnly), due.PlanEnd.UnpaidTime.Format(time.DateOnly), due.PlanEnd.DeleteTime.Format(time.DateOnly))
	}
	return started, nil
}

// Whether the day passed so long ago, without a deletion, that it is told again before one begins.
func (self *DowngradeGraceDue) PlanEndLate(now time.Time, settings *NetworkPlanEndNoticeSettings) bool {
	return self.PlanEnd != nil && self.PlanEnd.StartTime == nil && !now.Before(self.PlanEnd.DeleteTime.Add(planEndNoticeSettingsOr(settings).LateAfter))
}

// Fixes a new day LateDays away for a network whose own passed long ago, so that its mails go out again first.
func TellPlanEndAgain(ctx context.Context, due *DowngradeGraceDue, now time.Time, settings *NetworkPlanEndNoticeSettings) error {
	if due == nil || due.PlanEnd == nil || !NetworkPlanEndNoticeLinked() {
		return ErrNetworkPlanEndNoticeUnavailable
	}
	settings = planEndNoticeSettingsOr(settings)
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan := loadNetworkPlanEndIn(ctx, tx, due.NetworkId, now, settings, true)
			if plan == nil || !plan.fixed || plan.StartTime != nil || !plan.UnpaidTime.Equal(due.PlanEnd.UnpaidTime) || !plan.DeleteTime.Equal(due.PlanEnd.DeleteTime) {
				return
			}
			moveNetworkPlanEndDayInTx(ctx, tx, plan, networkPlanEndDay(now.Add(planEndLead(settings.LateDays))), now, settings)
		})
	}); r != nil {
		return errors.New("network plan end: the later day did not commit")
	}
	return nil
}

// Ends the deletion once every content repo is gone or held for good: the network's count falls to remaining, what its
// settings take. Its plan, log, head, the repos with its settings and its keys stay untouched. A run whose network is no longer due, or
// whose head moved, writes nothing, and so does one that comes again.
func FinishPlanEndDelete(ctx context.Context, due *DowngradeGraceDue, remaining int64, now time.Time, settings *NetworkPlanEndNoticeSettings) (finished bool, returnErr error) {
	if due == nil || due.PlanEnd == nil || remaining < 0 || !NetworkPlanEndNoticeLinked() {
		return false, ErrNetworkPlanEndNoticeUnavailable
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			finished = false
			current, err := planEndDeleteDueInTx(ctx, tx, due.NetworkId, now, planEndNoticeSettingsOr(settings), true)
			server.Raise(err)
			if !due.SamePlanEndDelete(current) {
				return
			}
			limit := NetworkStorageLimitByteCountInTx(ctx, tx, due.NetworkId)
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_quota_state
				SET stored_byte_count = $2, storage_over = $3
				WHERE network_id = $1
			`, due.NetworkId, remaining, networkStorageOver(remaining, limit)))
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_plan_end_deletion
				SET start_time = COALESCE(start_time, $2), deleted_time = $2
				WHERE network_id = $1
			`, due.NetworkId, now.UTC()))
			finished = true
		})
	}); r != nil {
		return false, errors.New("network plan end: the deletion's end did not commit")
	}
	if finished {
		glog.Infof("[quota][plan end]%s's files are deleted, its log and settings stay\n", due.NetworkId)
	}
	return finished, nil
}
