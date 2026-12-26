package work

import (
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The ends of memberships that a team's identity provider made and that waited, since they would have left the team
// without the admins it needs (model/network_member_suspend_model.go; owner decision 1446). The people's access ended at
// once; a pass ends each membership that strands its team no longer. Not scheduled in a binary that does not link its
// migration group.

type EndWaitingNetworkMemberRemovalsArgs struct {
}

type EndWaitingNetworkMemberRemovalsResult struct {
	EndedCount int `json:"ended_count"`
}

// Schedules the next pass, a RunInterval on.
func ScheduleEndWaitingNetworkMemberRemovals(clientSession *session.ClientSession, tx server.PgTx) {
	if !server.SidecarMemberSuspensionLinked() {
		return
	}
	settings := model.DefaultWaitingNetworkMemberRemovalSettings()
	task.ScheduleTaskInTx(
		tx,
		EndWaitingNetworkMemberRemovals,
		&EndWaitingNetworkMemberRemovalsArgs{},
		clientSession,
		task.RunOnce("end_waiting_network_member_removals"),
		task.RunAt(server.NowUtc().Add(settings.RunInterval)),
		task.MaxTime(settings.MaxTime),
	)
}

// One pass. A team whose log doesn't read keeps what waits for the next pass and holds up no other team.
func EndWaitingNetworkMemberRemovals(
	endWaitingNetworkMemberRemovals *EndWaitingNetworkMemberRemovalsArgs,
	clientSession *session.ClientSession,
) (*EndWaitingNetworkMemberRemovalsResult, error) {
	ctx := clientSession.Ctx
	settings := model.DefaultWaitingNetworkMemberRemovalSettings()
	result := &EndWaitingNetworkMemberRemovalsResult{}
	var after *server.Id
	for {
		networkIds := model.ListNetworksWithWaitingMemberRemovals(ctx, after, settings.NetworkPageCount)
		for _, networkId := range networkIds {
			ended, err := model.EndWaitingNetworkMemberRemovals(ctx, networkId, model.GetNetworkAdminSignaturesAtWorker, server.NowUtc())
			if err != nil {
				glog.Warningf("[team]%s the ends that wait: %v\n", networkId, err)
			}
			result.EndedCount += len(ended)
		}
		if len(networkIds) < settings.NetworkPageCount {
			return result, nil
		}
		after = &networkIds[len(networkIds)-1]
	}
}

// Schedules the next pass.
func EndWaitingNetworkMemberRemovalsPost(
	endWaitingNetworkMemberRemovals *EndWaitingNetworkMemberRemovalsArgs,
	endWaitingNetworkMemberRemovalsResult *EndWaitingNetworkMemberRemovalsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleEndWaitingNetworkMemberRemovals(clientSession, tx)
	return nil
}
