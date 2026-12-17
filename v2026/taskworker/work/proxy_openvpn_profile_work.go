package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The sweep of replaced OpenVPN profiles past their expire_time
// (model.RemoveExpiredProxyOpenVpnProfiles; proxy/OPENVPN.md, section 6). A
// replaced profile works for 30 days; once it has expired no host serves it,
// and its row goes at the chain's next run. One chain, an hour between runs,
// in batches. Deletes are
// urnetwork_retention_deleted_rows_total{table="proxy_client_openvpn_profile"}.

const removeExpiredProxyOpenVpnProfilesInterval = 1 * time.Hour

const removeExpiredProxyOpenVpnProfilesBatchSize = 1000

type RemoveExpiredProxyOpenVpnProfilesArgs struct {
}

type RemoveExpiredProxyOpenVpnProfilesResult struct {
	RemovedCount int64 `json:"removed_count,omitempty"`
}

func ScheduleRemoveExpiredProxyOpenVpnProfiles(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredProxyOpenVpnProfiles,
		&RemoveExpiredProxyOpenVpnProfilesArgs{},
		clientSession,
		task.RunOnce("remove_expired_proxy_openvpn_profiles"),
		task.RunAt(server.NowUtc().Add(removeExpiredProxyOpenVpnProfilesInterval)),
		task.MaxTime(removeExpiredProxyOpenVpnProfilesInterval),
	)
}

// One run: deletes the replaced profiles expired by the run's start, a batch
// at a time, until a batch comes back short.
func RemoveExpiredProxyOpenVpnProfiles(
	_ *RemoveExpiredProxyOpenVpnProfilesArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredProxyOpenVpnProfilesResult, error) {
	now := server.NowUtc()
	var removedCount int64
	for {
		removed := model.RemoveExpiredProxyOpenVpnProfiles(clientSession.Ctx, now, removeExpiredProxyOpenVpnProfilesBatchSize)
		removedCount += removed
		if removed < removeExpiredProxyOpenVpnProfilesBatchSize {
			break
		}
	}
	if glog.V(1) {
		glog.Infof("[openvpn]removed %d expired profiles\n", removedCount)
	}
	return &RemoveExpiredProxyOpenVpnProfilesResult{
		RemovedCount: removedCount,
	}, nil
}

func RemoveExpiredProxyOpenVpnProfilesPost(
	_ *RemoveExpiredProxyOpenVpnProfilesArgs,
	_ *RemoveExpiredProxyOpenVpnProfilesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveExpiredProxyOpenVpnProfiles(clientSession, tx)
	return nil
}
