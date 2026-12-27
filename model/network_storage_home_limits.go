package model

// Whether a network can bring what our servers hold of it back to a device of its own (QuotaLimits.StorageHomeOpen;
// owner decision 1493's other half): its log is here and has not moved, and its plan keeps no storage with us. The gate
// storage_move is for what comes here and closes nothing on the way out.

import (
	"context"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The limits with whether the network's storage can go home, read fresh by two keys, so that a plan and a move show at
// the next request. A read that fails leaves it out.
func NetworkStorageHomeLimits(ctx context.Context, networkId server.Id, limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	if limits == nil || !GetNetworkLogLocalSettings().MoveHome {
		return limits
	}
	stays, err := networkLogStays(ctx, networkId)
	if err != nil {
		glog.Warningf("[quota]%s: whether its storage can go home did not read: %v\n", networkId, err)
		return limits
	}
	if !stays {
		return limits
	}
	own := false
	if failure := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			own = networkPlanKeepsOwnStorageWithQuery(ctx, conn, networkId)
		})
	}); failure != nil {
		glog.Warningf("[quota]%s: whether its plan keeps its storage did not read: %v\n", networkId, failure)
		return limits
	}
	if !own {
		return limits
	}
	open := *limits
	open.StorageHomeOpen = true
	return &open
}
