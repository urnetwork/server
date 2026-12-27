package model

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// GET /network/bridge/shares (§17.16; owner decision 1438): every share the
// caller's network is a side of, in share id order, with no table in it.
//
// Beside each row's own columns:
//
//	expire_time, use_count  an invite still open, to the sharing side alone. A row
//	                        with no invited network and neither is an invite whose
//	                        time ran out
//	given_statement         what the sharing network signed of the share: which of its
//	                        hosts serve it, and until when. Absent before it said so
//	taken_statement         to the invited side alone: what its own network signed, which
//	                        of its devices use the share (network_share_statement_model.go)
//	paused                  why the share carries nothing now, though it stands: the
//	                        caller's own plan or standing, or the other network. The
//	                        other side's reason is never told
//
// A host that serves shares asks each minute whether they stand, and leaves the
// statements out (statements=false).

// Why a share is paused.
type NetworkBridgeSharePaused string

const (
	// the caller's plan includes no shares with other networks
	NetworkBridgeSharePausedOwnPlan NetworkBridgeSharePaused = "own_plan"
	// the caller's standing gives it no outbound share
	NetworkBridgeSharePausedOwnStanding NetworkBridgeSharePaused = "own_standing"
	// the other network, for a reason that is not the caller's to know
	NetworkBridgeSharePausedOtherNetwork NetworkBridgeSharePaused = "other_network"
)

// One share of GET /network/bridge/shares.
type NetworkBridgeShareListItem struct {
	ShareId            server.Id                      `json:"share_id"`
	NetworkId          server.Id                      `json:"network_id"`
	NetworkName        string                         `json:"network_name"`
	InvitedNetworkId   *server.Id                     `json:"invited_network_id,omitempty"`
	InvitedNetworkName string                         `json:"invited_network_name,omitempty"`
	AcceptStatus       NetworkBridgeShareAcceptStatus `json:"accept_status,omitempty"`
	TargetTableVersion int64                          `json:"target_table_version"`
	AliasTableVersion  int64                          `json:"alias_table_version"`
	ExpireTime         *time.Time                     `json:"expire_time,omitempty"`
	UseCount           *int                           `json:"use_count,omitempty"`
	GivenStatement     []byte                         `json:"given_statement,omitempty"`
	TakenStatement     []byte                         `json:"taken_statement,omitempty"`
	Paused             NetworkBridgeSharePaused       `json:"paused,omitempty"`
}

// GET /network/bridge/shares's answer. Cut: there was more than an answer holds.
type NetworkBridgeSharesResult struct {
	Shares []*NetworkBridgeShareListItem `json:"shares"`
	Cut    bool                          `json:"cut"`
}

// The first settings.ListMaxCount shares networkId is a side of, in share id order,
// and whether there are more.
func getNetworkBridgeShareItems(ctx context.Context, networkId server.Id, now time.Time, settings *NetworkBridgeShareSettings) (items []*NetworkBridgeShareListItem, cut bool) {
	server.Db(ctx, func(conn server.PgConn) {
		items = []*NetworkBridgeShareListItem{}
		// each half in its index's order, so a network of many shares is not sorted
		// whole. No network is both sides of one share, and an open invite is the
		// one that offers its share.
		result, err := conn.Query(
			ctx,
			`
				SELECT
					share.share_id,
					share.network_id,
					COALESCE(sharing.network_name, ''),
					share.invited_network_id,
					COALESCE(invited.network_name, ''),
					share.accept_status,
					share.target_table_version,
					share.alias_table_version,
					invite.use_count,
					invite.expire_time
				FROM (
					(
						SELECT share_id, network_id, invited_network_id, accept_status, target_table_version, alias_table_version
						FROM network_bridge_share
						WHERE network_id = $1
						ORDER BY share_id
						LIMIT $2
					)
					UNION ALL
					(
						SELECT share_id, network_id, invited_network_id, accept_status, target_table_version, alias_table_version
						FROM network_bridge_share
						WHERE invited_network_id = $1
						ORDER BY share_id
						LIMIT $2
					)
				) share
				LEFT JOIN network sharing ON sharing.network_id = share.network_id
				LEFT JOIN network invited ON invited.network_id = share.invited_network_id
				LEFT JOIN network_acl_share invite ON
					share.network_id = $1 AND
					invite.network_id = $1 AND
					invite.share_id = share.share_id AND
					0 < invite.use_count AND
					$3 < invite.expire_time
				ORDER BY share.share_id
				LIMIT $2
			`,
			networkId,
			settings.ListMaxCount+1,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				item := &NetworkBridgeShareListItem{}
				var acceptStatus *string
				server.Raise(result.Scan(
					&item.ShareId,
					&item.NetworkId,
					&item.NetworkName,
					&item.InvitedNetworkId,
					&item.InvitedNetworkName,
					&acceptStatus,
					&item.TargetTableVersion,
					&item.AliasTableVersion,
					&item.UseCount,
					&item.ExpireTime,
				))
				if acceptStatus != nil {
					item.AcceptStatus = NetworkBridgeShareAcceptStatus(*acceptStatus)
				}
				items = append(items, item)
			}
		})
		if settings.ListMaxCount < len(items) {
			items = items[:settings.ListMaxCount]
			cut = true
		}
	})
	return
}

// The shares of networkId (the file header), with what was signed of them or
// without.
func GetNetworkBridgeShares(ctx context.Context, networkId server.Id, statements bool, now time.Time) (*NetworkBridgeSharesResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkBridgeShareUnavailable
	}
	settings := DefaultNetworkBridgeShareSettings()
	items, cut := getNetworkBridgeShareItems(ctx, networkId, now, settings)
	shares := &NetworkBridgeSharesResult{Shares: items, Cut: cut}
	if len(items) == 0 {
		return shares, nil
	}

	// what one network is asked is asked once, however many shares name it
	included := map[server.Id]bool{}
	isIncluded := func(networkId server.Id) bool {
		answer, found := included[networkId]
		if !found {
			answer = checkNetworkAclShareIncluded(ctx, networkId) == nil
			included[networkId] = answer
		}
		return answer
	}
	outbound := map[server.Id]bool{}
	isOutbound := func(networkId server.Id) bool {
		answer, found := outbound[networkId]
		if !found {
			answer = checkNetworkBridgeShareOutbound(ctx, networkId) == nil
			outbound[networkId] = answer
		}
		return answer
	}
	for _, item := range items {
		sharing := item.NetworkId == networkId
		otherNetworkId := item.InvitedNetworkId
		if !sharing {
			otherNetworkId = &item.NetworkId
		}
		switch {
		case !isIncluded(networkId):
			item.Paused = NetworkBridgeSharePausedOwnPlan
		case sharing && !isOutbound(networkId):
			item.Paused = NetworkBridgeSharePausedOwnStanding
		case otherNetworkId != nil && !isIncluded(*otherNetworkId),
			!sharing && !isOutbound(item.NetworkId):
			item.Paused = NetworkBridgeSharePausedOtherNetwork
		}
	}

	if statements && addNetworkShareStatements(ctx, networkId, items) {
		shares.Cut = true
	}
	return shares, nil
}

// GET /network/bridge/shares (the file header), to any sidecar of the network, as
// each of its shares is by GET /network/bridge/share/<share_id>. Client class, on
// the strict_exp allowlist.
func GetNetworkBridgeSharesForSidecar(statements bool, clientSession *session.ClientSession) (*NetworkBridgeSharesResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	shares, err := GetNetworkBridgeShares(clientSession.Ctx, clientSession.ByJwt.NetworkId, statements, server.NowUtc())
	if err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	return shares, nil
}
