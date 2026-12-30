package model

// NetworkDeviceRoom and NetworkDeviceLimits (owner decision 1515): how many devices a network may
// still connect, as a program asks before it starts one and as GET /sidecar/limits tells a device.
// network_device_limit_pending_test.go holds what needs MG0 and MG1.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The room is the network's limit less its connected devices, an upgrade where Pro allows more than
// are connected; a network at the largest plan's number, with an Embed plan row, or with no limit
// offers none.
func TestNetworkDeviceRoom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(3, 10)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 5)

		empty := NetworkDeviceRoom(ctx, networkId, nil)
		connect.AssertEqual(t, *empty, DeviceRoom{Limit: 3, Connected: 0, Upgrade: true, Known: true})
		connect.AssertEqual(t, empty.Fits(3), true)
		connect.AssertEqual(t, empty.Fits(4), false)

		for _, clientId := range clientIds[:3] {
			connect.AssertEqual(t, NetworkDeviceRoom(ctx, networkId, nil).Fits(1), true)
			registerTestPeer(t, ctx, networkId, clientId)
		}
		full := NetworkDeviceRoom(ctx, networkId, nil)
		connect.AssertEqual(t, *full, DeviceRoom{Limit: 3, Connected: 3, Upgrade: true, Known: true})
		connect.AssertEqual(t, full.Fits(1), false)
		connect.AssertEqual(t, full.Fits(0), true)
		connect.AssertEqual(t, *full.Refusal(), sidecar.QuotaRefusal{LimitKey: "concurrent_clients", Limit: 3, Used: 3, Upgrade: true})

		// a device that leaves for the new one: its place is free, while one that is not
		// connected frees none
		replaced := NetworkDeviceRoom(ctx, networkId, []server.Id{clientIds[0]})
		connect.AssertEqual(t, *replaced, DeviceRoom{Limit: 3, Connected: 2, Upgrade: true, Known: true})
		connect.AssertEqual(t, replaced.Fits(1), true)
		connect.AssertEqual(t, replaced.Fits(2), false)
		connect.AssertEqual(t, NetworkDeviceRoom(ctx, networkId, []server.Id{clientIds[4], server.NewId()}).Connected, int64(3))

		// Pro allows no more than are connected: no plan lifts it
		func() {
			defer Testing_SetConcurrentClientsLimit(3, 3)()
			room := NetworkDeviceRoom(ctx, networkId, nil)
			connect.AssertEqual(t, room.Fits(1), false)
			connect.AssertEqual(t, room.Refusal().Upgrade, false)
		}()
		// no limit: everything fits, and the count is read all the same
		func() {
			defer Testing_SetConcurrentClientsLimit(0, 0)()
			room := NetworkDeviceRoom(ctx, networkId, nil)
			connect.AssertEqual(t, room.Limit, int64(-1))
			connect.AssertEqual(t, room.Connected, int64(3))
			connect.AssertEqual(t, room.Known, true)
			connect.AssertEqual(t, room.Fits(1_000_000), true)
		}()
		// an Embed plan row is the limit, and no upgrade lifts it
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, networkId, 5), nil)
		connect.AssertEqual(t, *NetworkDeviceRoom(ctx, networkId, nil), DeviceRoom{Limit: 5, Connected: 3, Upgrade: false, Known: true})
		ClearNetworkTopLevelClientLimit(ctx, networkId)

		// Pro's own number, with nothing above it
		now := server.NowUtc()
		testingAddTierBalance(t, ctx, networkId, true, now.Add(-time.Hour), now.Add(time.Hour))
		UpdateProNetwork(ctx, networkId)
		connect.AssertEqual(t, *NetworkDeviceRoom(ctx, networkId, nil), DeviceRoom{Limit: 10, Connected: 3, Upgrade: false, Known: true})
	})
}

// Where nothing counts a network's devices, there is no limit and no count to tell: enforcement off,
// with no I/O at all, a closed plan_limits, and a network on an Embed plan whose peers are off.
func TestNetworkDeviceRoomWhereNothingCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearNetworkPeersEnabledCache()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		registerTestPeer(t, ctx, networkId, clientIds[0])
		connect.AssertEqual(t, *NetworkDeviceRoom(ctx, networkId, nil), DeviceRoom{Limit: 1, Connected: 1, Known: true})

		requireNone := func(name string) {
			t.Helper()
			for _, without := range [][]server.Id{nil, {clientIds[0]}} {
				if room := NetworkDeviceRoom(ctx, networkId, without); *room != (DeviceRoom{Limit: -1}) || !room.Fits(1_000_000) {
					t.Errorf("%s: %+v, want no limit and no count", name, room)
				}
			}
		}
		func() {
			defer Testing_SetEnforceConcurrentClients(false)()
			attempts, stop := server.DenyPostgresForTest(t)
			requireNone("enforcement off")
			stop()
			connect.AssertEqual(t, attempts(), uint64(0))
		}()
		func() {
			defer server.Testing_PushSidecarConfig("sidecar: {plan_limits: {enabled: false}}")()
			requireNone("plan_limits closed")
		}()
		// more devices than the peer list holds change nothing, but on an Embed plan, which nothing counts then
		networkPeersEnabledCache.Put(networkId, false)
		connect.AssertEqual(t, *NetworkDeviceRoom(ctx, networkId, nil), DeviceRoom{Limit: 1, Connected: 1, Known: true})
		defer Testing_ClearNetworkClientLimitCache()
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, networkId, 5), nil)
		requireNone("an Embed plan with its peers off")
	})
}

// What GET /sidecar/limits adds to a network's limits: concurrent_clients among them and how many
// devices are connected, on a copy, and no count where nothing counts them.
func TestNetworkDeviceLimits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(4, 2000)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		registerTestPeer(t, ctx, networkId, clientIds[0])

		plan := &sidecar.QuotaLimits{Tier: "free", Limits: map[string]int64{"dns_entries": 5}}
		limits := NetworkDeviceLimits(ctx, networkId, plan)
		connect.AssertEqual(t, limits.Tier, "free")
		connect.AssertEqual(t, limits.Limits, map[string]int64{"dns_entries": 5, "concurrent_clients": 4})
		if limits.DevicesConnected == nil || *limits.DevicesConnected != 1 {
			t.Fatalf("devices_connected = %v, want 1", limits.DevicesConnected)
		}
		body, err := json.Marshal(limits)
		connect.AssertEqual(t, err, nil)
		if !strings.Contains(string(body), `"concurrent_clients":4`) || !strings.Contains(string(body), `"devices_connected":1`) {
			t.Fatalf("the body: %s", body)
		}
		// the plan's own limits are as they were
		connect.AssertEqual(t, plan.Limits, map[string]int64{"dns_entries": 5})
		connect.AssertEqual(t, plan.DevicesConnected == nil, true)

		Testing_SetEnforceConcurrentClients(false)
		dark := NetworkDeviceLimits(ctx, networkId, plan)
		connect.AssertEqual(t, dark.Limits["concurrent_clients"], int64(-1))
		connect.AssertEqual(t, dark.DevicesConnected == nil, true)
		body, err = json.Marshal(dark)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, strings.Contains(string(body), "devices_connected"), false)

		connect.AssertEqual(t, NetworkDeviceLimits(ctx, networkId, nil) == nil, true)
	})
}

// Pro's cache entry and the tier's are filled at different times, so one of them can still name a plan that ended, or miss
// one that began, for a minute. The answer, enrollment and the connection's gate all go by the tier, which the answer names.
func TestDeviceLimitGoesByTheTierTheLimitsName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 3)()

		check := func(networkId server.Id, clientIds []server.Id, tier NetworkTier, limit int) {
			t.Helper()
			limits := NetworkDeviceLimits(ctx, networkId, NetworkQuotaLimits(ctx, networkId))
			connect.AssertEqual(t, limits.Tier, string(tier))
			connect.AssertEqual(t, limits.Limits["concurrent_clients"], int64(limit))
			for _, clientId := range clientIds[:limit] {
				connect.AssertEqual(t, networkConcurrentClientLimitRefusal(ctx, networkId) == nil, true)
				connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, true)
			}
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientIds[limit], false, time.Hour).Admitted, false)
			refusal := networkConcurrentClientLimitRefusal(ctx, networkId)
			if refusal == nil || refusal.Limit != int64(limit) || refusal.UpgradeRequired != (tier == NetworkTierFree) {
				t.Fatalf("one device past %s's %d is refused with %+v", tier, limit, refusal)
			}
		}
		now := server.NowUtc()

		// the plan ends with no writer, and the tier's entry runs out before Pro's
		ended, endedClientIds := testingPeerAdmissionClients(t, ctx, 4)
		testingAddTierBalance(t, ctx, ended, true, now.Add(-time.Hour), now.Add(time.Hour))
		connect.AssertEqual(t, UpdateProNetwork(ctx, ended), true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1`, ended, now.Add(-time.Second)))
		})
		Testing_ExpireNetworkTierCache(ctx, ended)
		connect.AssertEqual(t, IsProNetwork(ctx, ended), true)
		check(ended, endedClientIds, NetworkTierFree, 2)

		// a plan begins with no writer, and Pro's entry still misses it
		begun, begunClientIds := testingPeerAdmissionClients(t, ctx, 4)
		connect.AssertEqual(t, IsProNetwork(ctx, begun), false)
		testingAddTierBalance(t, ctx, begun, true, now.Add(-time.Hour), now.Add(time.Hour))
		Testing_ExpireNetworkTierCache(ctx, begun)
		connect.AssertEqual(t, IsProNetwork(ctx, begun), false)
		check(begun, begunClientIds, NetworkTierPro, 3)

		// limits that were read as the plan stood name its number, whatever the tier is by now
		before := &sidecar.QuotaLimits{Tier: string(NetworkTierPro), Limits: map[string]int64{}}
		connect.AssertEqual(t, NetworkDeviceLimits(ctx, ended, before).Limits["concurrent_clients"], int64(3))
	})
}
