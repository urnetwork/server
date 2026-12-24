package work

import (
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The hourly sweep of the joins invited devices sent (§7.5): one nobody
// admitted, refused or removed in 30 days goes. Reads leave such a join out
// already (model.NetworkInviteJoinSettings.MaxAge); this deletes the row, and
// each invite past its end with the email it holds. It is not scheduled in a
// binary that does not link MG6.

type RemoveExpiredNetworkInviteJoinsArgs struct {
}

type RemoveExpiredNetworkInviteJoinsResult struct {
}

// Tunables of the sweep.
type RemoveExpiredNetworkInviteJoinsSettings struct {
	// Between two runs. An hour keeps a row at most an hour past its 30 days.
	RunInterval time.Duration
	// One run's bound.
	MaxTime time.Duration
}

// The defaults, a fresh value each call.
func DefaultRemoveExpiredNetworkInviteJoinsSettings() *RemoveExpiredNetworkInviteJoinsSettings {
	return &RemoveExpiredNetworkInviteJoinsSettings{
		RunInterval: time.Hour,
		MaxTime:     10 * time.Minute,
	}
}

// Schedules the next sweep, a RunInterval on.
func ScheduleRemoveExpiredNetworkInviteJoins(clientSession *session.ClientSession, tx server.PgTx) {
	if !server.SidecarMg6Linked() {
		return
	}
	settings := DefaultRemoveExpiredNetworkInviteJoinsSettings()
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredNetworkInviteJoins,
		&RemoveExpiredNetworkInviteJoinsArgs{},
		clientSession,
		task.RunOnce("remove_expired_network_invite_joins"),
		task.RunAt(server.NowUtc().Add(settings.RunInterval)),
		task.MaxTime(settings.MaxTime),
	)
}

// One sweep at real time.
func RemoveExpiredNetworkInviteJoins(
	removeExpiredNetworkInviteJoins *RemoveExpiredNetworkInviteJoinsArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredNetworkInviteJoinsResult, error) {
	now := server.NowUtc()
	minCreateTime := now.Add(-model.DefaultNetworkInviteJoinSettings().MaxAge)
	if removedCount := model.RemoveExpiredNetworkInviteJoins(clientSession.Ctx, minCreateTime); 0 < removedCount {
		glog.Infof("[team]removed %d joins past their 30 days\n", removedCount)
	}
	if removedCount := model.RemoveExpiredNetworkInvites(clientSession.Ctx, now); 0 < removedCount {
		glog.Infof("[team]removed %d invites past their end\n", removedCount)
	}
	return &RemoveExpiredNetworkInviteJoinsResult{}, nil
}

// Schedules the next sweep.
func RemoveExpiredNetworkInviteJoinsPost(
	removeExpiredNetworkInviteJoins *RemoveExpiredNetworkInviteJoinsArgs,
	removeExpiredNetworkInviteJoinsResult *RemoveExpiredNetworkInviteJoinsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveExpiredNetworkInviteJoins(clientSession, tx)
	return nil
}
