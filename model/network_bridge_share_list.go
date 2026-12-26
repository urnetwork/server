package model

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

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
//	granted                 to the invited side alone: the sharing network's hosts
//	                        that its newest verified state lets the caller's network
//	                        reach now, as the contract gate reads it. Absent while
//	                        that state is not loaded, so none is told from unknown
//	paused                  why the share carries nothing now, though it stands: the
//	                        caller's own plan, storage or standing, or the other
//	                        network. The other side's reason is never told

// Why a share is paused.
type NetworkBridgeSharePaused string

const (
	// the caller's plan includes no shares with other networks
	NetworkBridgeSharePausedOwnPlan NetworkBridgeSharePaused = "own_plan"
	// the caller's own devices hold its log, so the contract gate finds no share
	NetworkBridgeSharePausedOwnStorage NetworkBridgeSharePaused = "own_storage"
	// the caller's standing gives it no outbound share
	NetworkBridgeSharePausedOwnStanding NetworkBridgeSharePaused = "own_standing"
	// the other network, for a reason that is not the caller's to know
	NetworkBridgeSharePausedOtherNetwork NetworkBridgeSharePaused = "other_network"
)

// A host of the sharing network that the caller's network may reach now.
type NetworkBridgeShareGrantedHost struct {
	SidecarId server.Id `json:"sidecar_id"`
	// ms since the epoch, when the last rule that allows it ends; 0 for never.
	ExpiresMs int64 `json:"expires_ms"`
}

// One share of GET /network/bridge/shares.
type NetworkBridgeShareListItem struct {
	ShareId            server.Id                        `json:"share_id"`
	NetworkId          server.Id                        `json:"network_id"`
	NetworkName        string                           `json:"network_name"`
	InvitedNetworkId   *server.Id                       `json:"invited_network_id,omitempty"`
	InvitedNetworkName string                           `json:"invited_network_name,omitempty"`
	AcceptStatus       NetworkBridgeShareAcceptStatus   `json:"accept_status,omitempty"`
	TargetTableVersion int64                            `json:"target_table_version"`
	AliasTableVersion  int64                            `json:"alias_table_version"`
	ExpireTime         *time.Time                       `json:"expire_time,omitempty"`
	UseCount           *int                             `json:"use_count,omitempty"`
	Granted            *[]NetworkBridgeShareGrantedHost `json:"granted,omitempty"`
	Paused             NetworkBridgeSharePaused         `json:"paused,omitempty"`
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

// The hosts state lets networkId dial or route to at now, in id order, at most
// maxCount of them, by the contract gate's own check (AclState.Reach).
func networkBridgeShareGrantedHosts(state *sidecar.AclState, networkId server.Id, now time.Time, maxCount int) (hosts []NetworkBridgeShareGrantedHost, cut bool) {
	hosts = []NetworkBridgeShareGrantedHost{}
	view := state.View()
	// a rule reaches another network by an atom that lists it, so a state with none
	// is answered with no look at its hosts
	named := slices.ContainsFunc(state.Rows().GetAtoms(), func(atom *protocol.AclAtom) bool {
		return slices.ContainsFunc(atom.GetNetworkIds(), func(idBytes []byte) bool {
			return bytes.Equal(idBytes, networkId.Bytes())
		})
	})
	if view == nil || !named {
		return
	}
	source := sidecar.AclRemoteSubject(sidecar.Id(networkId))
	sidecarIds := slices.Clone(view.SidecarIds())
	slices.SortFunc(sidecarIds, sidecar.Id.Cmp)
	for _, sidecarId := range sidecarIds {
		destination := sidecar.AclSidecarSubject(sidecarId)
		decision := state.Reach(source, destination, now)
		if !decision.Allowed {
			continue
		}
		if maxCount <= len(hosts) {
			cut = true
			return
		}
		// the last to end of every rule that allows it, one with no end above all
		expiresMs := int64(decision.Rule.GetExpires())
		for _, rules := range [][]sidecar.AclReachRule{
			state.DialRules(source, destination, now),
			state.RouteRules(source, destination, now),
		} {
			for _, rule := range rules {
				if rule.ExpiresMs == 0 || expiresMs == 0 {
					expiresMs = 0
				} else {
					expiresMs = max(expiresMs, rule.ExpiresMs)
				}
			}
		}
		hosts = append(hosts, NetworkBridgeShareGrantedHost{SidecarId: server.Id(sidecarId), ExpiresMs: expiresMs})
	}
	return
}

// The shares of networkId (the file header).
func GetNetworkBridgeShares(ctx context.Context, networkId server.Id, now time.Time) (*NetworkBridgeSharesResult, error) {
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
	atHome := map[server.Id]bool{}
	isAtHome := func(networkId server.Id) bool {
		answer, found := atHome[networkId]
		if !found {
			// one that doesn't read is not told as a reason: the gate decides, not this
			answer, _, _ = NetworkLogLocal(ctx, networkId)
			atHome[networkId] = answer
		}
		return answer
	}
	sharingNetworkIds := []server.Id{}
	for _, item := range items {
		sharing := item.NetworkId == networkId
		otherNetworkId := item.InvitedNetworkId
		if !sharing {
			otherNetworkId = &item.NetworkId
			if !slices.Contains(sharingNetworkIds, item.NetworkId) {
				sharingNetworkIds = append(sharingNetworkIds, item.NetworkId)
			}
		}
		switch {
		case !isIncluded(networkId):
			item.Paused = NetworkBridgeSharePausedOwnPlan
		case isAtHome(networkId):
			item.Paused = NetworkBridgeSharePausedOwnStorage
		case sharing && !isOutbound(networkId):
			item.Paused = NetworkBridgeSharePausedOwnStanding
		case otherNetworkId != nil && (!isIncluded(*otherNetworkId) || isAtHome(*otherNetworkId)),
			!sharing && !isOutbound(item.NetworkId):
			item.Paused = NetworkBridgeSharePausedOtherNetwork
		}
	}

	if len(sharingNetworkIds) == 0 {
		return shares, nil
	}
	networkIdStates := loadNetworkBridgeShareStates(ctx, sharingNetworkIds, settings.StateLoadWait)
	networkIdHosts := map[server.Id]*[]NetworkBridgeShareGrantedHost{}
	for sharingNetworkId, state := range networkIdStates {
		hosts, hostsCut := networkBridgeShareGrantedHosts(state, networkId, now, settings.GrantedMaxCount)
		networkIdHosts[sharingNetworkId] = &hosts
		shares.Cut = shares.Cut || hostsCut
	}
	for _, item := range items {
		if item.NetworkId != networkId {
			item.Granted = networkIdHosts[item.NetworkId]
		}
	}
	return shares, nil
}

// GET /network/bridge/shares (the file header), to any sidecar of the network, as
// each of its shares is by GET /network/bridge/share/<share_id>. Client class, on
// the strict_exp allowlist.
func GetNetworkBridgeSharesForSidecar(clientSession *session.ClientSession) (*NetworkBridgeSharesResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	shares, err := GetNetworkBridgeShares(clientSession.Ctx, clientSession.ByJwt.NetworkId, server.NowUtc())
	if err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	return shares, nil
}
