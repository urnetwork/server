package model

// Whether a plan with hosted storage may be sold to a network (§20.5, §48.6; decision of 2026-12-24, the owner is
// asked). A network whose own devices hold its log goes on keeping its storage there after it pays, since nothing moves
// its log to our servers yet (POST /network/config/adopt has no caller). So before any money is taken:
//
//	Team      refused: its roles, seats, invites and second signatures are judged here, by a log our servers hold. Its
//	          conversion is refused with it, which comes first and can't be taken back: a Team names no one person whom
//	          AI is charged to while its log is elsewhere
//	compute   sold while our servers go by who holds the log (NetworkLogLocalSettings.CommunityLocal): AI runs on the
//	          plan and is charged to the owner, and the storage stays on the network's devices. Refused before, when
//	          every call that needs the log answers 503
//
// Credits are sold either way, and a plan a network has already goes on.

import (
	"context"
	"errors"

	"github.com/urnetwork/server"
)

// The refusal's code, for the apps' own words.
const NetworkPlanSaleRefusalOwnStorage = "own_storage"

// What a person reads where an app has no words of its own.
const NetworkPlanSaleOwnStorageMessage = "This network's settings and files are kept on your own devices. " +
	"This plan needs them with URnetwork, and moving them isn't possible yet. You were not charged."

// The network's own devices hold its log, and the plan asked for needs it here.
var ErrNetworkPlanSaleOwnStorage = errors.New(NetworkPlanSaleOwnStorageMessage)

type NetworkPlanSale int

const (
	NetworkPlanSaleCompute NetworkPlanSale = iota + 1
	NetworkPlanSaleTeam
)

// nil where plan may be sold to the network, ErrNetworkPlanSaleOwnStorage where it may not, and another error where
// that did not read, which sells nothing either.
func NetworkPlanSaleCheck(ctx context.Context, networkId server.Id, plan NetworkPlanSale) (returnErr error) {
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			returnErr = networkPlanSaleCheckWithQuery(ctx, conn, networkId, plan)
		})
	}); r != nil {
		return errors.New("who holds the network's log did not read")
	}
	return
}

func networkPlanSaleCheckWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, plan NetworkPlanSale) error {
	if plan == NetworkPlanSaleCompute && GetNetworkLogLocalSettings().CommunityLocal {
		return nil
	}
	atHome := false
	result, err := query.Query(ctx, `SELECT $1::uuid IS NOT NULL AND `+networkLogAtHomeSql(), networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&atHome))
		}
	})
	if atHome {
		return ErrNetworkPlanSaleOwnStorage
	}
	return nil
}
