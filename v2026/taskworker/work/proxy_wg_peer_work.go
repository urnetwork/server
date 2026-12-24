package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The sweep of replaced WireGuard peers past their expire_time
// (model.RemoveExpiredProxyWgPeers), as the OpenVPN profiles' sweep
// (proxy_openvpn_profile_work.go). A replaced config works for 30 days; once
// it has expired no host adds its peer, and its row, with its sealed secret and
// the tunnel address it held, goes at the chain's next run. One chain, an hour
// between runs, in batches. Deletes are
// urnetwork_retention_deleted_rows_total{table="proxy_client_wg_peer"}.

const removeExpiredProxyWgPeersInterval = 1 * time.Hour

const removeExpiredProxyWgPeersBatchSize = 1000

type RemoveExpiredProxyWgPeersArgs struct {
}

type RemoveExpiredProxyWgPeersResult struct {
	RemovedCount int64 `json:"removed_count,omitempty"`
}

func ScheduleRemoveExpiredProxyWgPeers(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveExpiredProxyWgPeers,
		&RemoveExpiredProxyWgPeersArgs{},
		clientSession,
		task.RunOnce("remove_expired_proxy_wg_peers"),
		task.RunAt(server.NowUtc().Add(removeExpiredProxyWgPeersInterval)),
		task.MaxTime(removeExpiredProxyWgPeersInterval),
	)
}

// One run: deletes the replaced peers expired by the run's start, a batch at a
// time, until a batch comes back short.
func RemoveExpiredProxyWgPeers(
	_ *RemoveExpiredProxyWgPeersArgs,
	clientSession *session.ClientSession,
) (*RemoveExpiredProxyWgPeersResult, error) {
	now := server.NowUtc()
	var removedCount int64
	for {
		removed := model.RemoveExpiredProxyWgPeers(clientSession.Ctx, now, removeExpiredProxyWgPeersBatchSize)
		removedCount += removed
		if removed < removeExpiredProxyWgPeersBatchSize {
			break
		}
	}
	if glog.V(1) {
		glog.Infof("[wg]removed %d expired peers\n", removedCount)
	}
	return &RemoveExpiredProxyWgPeersResult{
		RemovedCount: removedCount,
	}, nil
}

func RemoveExpiredProxyWgPeersPost(
	_ *RemoveExpiredProxyWgPeersArgs,
	_ *RemoveExpiredProxyWgPeersResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveExpiredProxyWgPeers(clientSession, tx)
	return nil
}
