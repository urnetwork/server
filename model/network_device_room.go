package model

import (
	"context"
	"slices"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// How many devices a network may still connect at once (owner decision 1515): what a program asks before it starts
// something that will be a device of its own and costs money, such as a computer in the cloud, and what GET
// /sidecar/limits tells a device. The connection's gate alone decides and reserves (AdmitNetworkPeer); this only reads.

// The devices of one network now.
type DeviceRoom struct {
	// concurrent_clients of the network's plan, or its Embed row; -1 for none, which is also what a network whose
	// devices nothing counts has, and one whose count did not read: a count that is missing refuses nobody.
	Limit int64
	// The connected devices, as the connection's gate counts them.
	Connected int64
	// A bigger plan has more.
	Upgrade bool
	// Whether Connected was read.
	Known bool
}

// Whether more devices fit beside those connected.
func (self *DeviceRoom) Fits(more int64) bool {
	return self.Limit < 0 || self.Connected+more <= self.Limit
}

// The refusal of one more device, for a caller that Fits told there is no room.
func (self *DeviceRoom) Refusal() *sidecar.QuotaRefusal {
	return &sidecar.QuotaRefusal{
		LimitKey: sidecar.QuotaLimitKeyConcurrentClients,
		Limit:    max(0, self.Limit),
		Used:     self.Connected,
		Upgrade:  self.Upgrade,
	}
}

// The network's devices now, without those of without, client ids or sidecar ids, whose places the new one takes: the
// client of a computer that is gone counts until its registration lapses, up to ExchangeResidentTtl (300 s) and a poll
// after its last sign of life, where it ended without closing its connection.
func NetworkDeviceRoom(ctx context.Context, networkId server.Id, without []server.Id) *DeviceRoom {
	return networkDeviceRoomOnTier(ctx, networkId, "", without)
}

// NetworkDeviceRoom for a caller that has read the network's tier, "" for one that hasn't.
func networkDeviceRoomOnTier(ctx context.Context, networkId server.Id, tier NetworkTier, without []server.Id) *DeviceRoom {
	none := &DeviceRoom{Limit: proSidecarLimitNone}
	if !ConcurrentClientsEnforced() {
		return none
	}
	room := &DeviceRoom{}
	if err := server.HandleError(func() {
		if edgeNetworkExempt(networkId) || networkClientsUncounted(ctx, networkId, NetworkPeersEnabled(ctx, networkId)) {
			room = none
			return
		}
		limit, override, isPro := networkConcurrentClientLimitTier(ctx, networkId, tier)
		if limit <= 0 {
			room.Limit = proSidecarLimitNone
		} else {
			room.Limit = int64(limit)
		}
		connectedCount := GetNetworkEnforceableConnectedCount(ctx, networkId)
		if 0 < len(without) {
			for clientId, connected := range networkPeersConnected(ctx, networkId, deviceRoomClientIds(ctx, networkId, without)) {
				if !connected {
					continue
				}
				// a provider that the count leaves out frees no place
				exemptUntil, err := ClientCapExemptUntil(ctx, networkId, clientId, server.NowUtc())
				server.Raise(err)
				if exemptUntil.IsZero() {
					connectedCount -= 1
				}
			}
		}
		room.Connected = int64(max(0, connectedCount))
		proLimit := Pro().MaxConcurrentClients(true)
		room.Upgrade = !override && !isPro && (proLimit <= 0 || connectedCount < proLimit)
		room.Known = true
	}); err != nil {
		glog.Warningf("[nc][%s]the connected devices did not read: %v\n", networkId, err)
		return none
	}
	return room
}

// The limits with the network's devices, as GET /sidecar/limits answers them: concurrent_clients among the limits, -1
// while nothing counts them, and how many are connected, left out when that did not read. The number is that of the tier
// the limits name, so one answer is of one plan.
func NetworkDeviceLimits(ctx context.Context, networkId server.Id, limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	if limits == nil {
		return nil
	}
	room := networkDeviceRoomOnTier(ctx, networkId, NetworkTier(limits.Tier), nil)
	withDevices := *limits
	withDevices.Limits = make(map[string]int64, len(limits.Limits)+1)
	for limitKey, limit := range limits.Limits {
		withDevices.Limits[limitKey] = limit
	}
	withDevices.Limits[sidecar.QuotaLimitKeyConcurrentClients] = room.Limit
	if room.Known {
		connected := room.Connected
		withDevices.DevicesConnected = &connected
	}
	return &withDevices
}

// The clients that ids name in the network: each id itself, and the clients bound to it as a sidecar's.
func deviceRoomClientIds(ctx context.Context, networkId server.Id, ids []server.Id) []server.Id {
	clientIds := slices.Clone(ids)
	if !server.SidecarMg1Linked() {
		return clientIds
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT sidecar_identity_binding.client_id
				FROM sidecar_identity_binding
				INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
				WHERE sidecar_identity_binding.sidecar_id = ANY($2) AND sidecar_identity.network_id = $1
			`,
			networkId,
			ids,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				if !slices.Contains(clientIds, clientId) {
					clientIds = append(clientIds, clientId)
				}
			}
		})
	})
	return clientIds
}
