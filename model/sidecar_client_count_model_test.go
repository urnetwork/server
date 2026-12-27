//go:build sidecar_pending

package model

// Counting sidecar clients (DESIGN.md 20.8): §20.8's table, the plan's limit of devices at
// enrollment and connect for a computer with `ur` alone (owner decision 1515; sidecar_clients
// counts and refuses nobody), and the create cap per tier. MG0 holds the owner row, so these
// run under -tags sidecar_pending, through .stack/server-test.sh.
// sidecar_client_count_release_test.go holds the release leg.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A client of the network with an owner row of these marks, or none when the client is
// an app device without one. A child takes parentId as its source.
func testingSidecarCountClient(t testing.TB, ctx context.Context, networkId server.Id, parentId *server.Id, owner bool, strictExp bool, declaresNoEgress bool) server.Id {
	t.Helper()
	clientId := server.NewId()
	if parentId == nil {
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
	} else {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id, device_id, source_client_id, description, create_time, auth_time)
					SELECT $1, network_id, device_id, client_id, 'synthetic', $3, $3
					FROM network_client WHERE client_id = $2
				`,
				clientId,
				*parentId,
				server.NowUtc(),
			))
		})
	}
	if owner {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_owner (client_id, admin_refused, strict_exp, declares_no_egress)
					VALUES ($1, true, $2, $3)
				`,
				clientId,
				strictExp,
				declaresNoEgress,
			))
		})
	}
	return clientId
}

// §20.8's four kinds of client in one network.
type sidecarCountKinds struct {
	networkId        server.Id
	appDevice        server.Id
	sidecarChild     server.Id
	declaredSidecar  server.Id
	egressSidecar    server.Id
	ordinaryOccupant server.Id
}

func testingSidecarCountKinds(t testing.TB, ctx context.Context) *sidecarCountKinds {
	t.Helper()
	kinds := &sidecarCountKinds{networkId: server.NewId()}
	Testing_CreateNetwork(ctx, kinds.networkId, fmt.Sprintf("sidecarcount%s", kinds.networkId), server.NewId())
	// an app device client, minted admin_refused with no sidecar mark
	kinds.appDevice = testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, false, false)
	kinds.sidecarChild = testingSidecarCountClient(t, ctx, kinds.networkId, &kinds.appDevice, true, true, false)
	kinds.declaredSidecar = testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, true)
	kinds.egressSidecar = testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, false)
	// a legacy client with no owner row, which takes the one concurrent slot
	kinds.ordinaryOccupant = testingSidecarCountClient(t, ctx, kinds.networkId, nil, false, false, false)
	Testing_ClearNetworkPeersEnabledCache()
	return kinds
}

// §20.8's table as a table: each kind of client against each of the three counters, the
// limits enforced and dark.
func TestSidecarClientCountTable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if !server.SidecarMg0Linked() {
			t.Fatal("a pending build does not link MG0")
		}
		kinds := testingSidecarCountKinds(t, ctx)

		// concurrent_clients: one slot, held by the ordinary occupant
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		AddNetworkPeer(ctx, kinds.networkId, &NetworkPeer{ClientId: kinds.ordinaryOccupant}, server.NewId(), time.Hour)

		for _, c := range []struct {
			name     string
			clientId server.Id
			// whether it takes a concurrent slot, counts toward the create cap and
			// the peer valve, and counts in the connected sidecar set
			concurrent bool
			createCap  bool
			sidecar    bool
			category   NetworkPeerCategory
			topLevel   bool
		}{
			{name: "app device", clientId: kinds.appDevice, concurrent: true, createCap: true, sidecar: false, category: NetworkPeerCategoryClient, topLevel: true},
			{name: "sidecar child", clientId: kinds.sidecarChild, concurrent: false, createCap: false, sidecar: true, category: NetworkPeerCategoryClient, topLevel: false},
			{name: "declared no-egress", clientId: kinds.declaredSidecar, concurrent: true, createCap: false, sidecar: true, category: NetworkPeerCategorySidecar, topLevel: true},
			{name: "with egress", clientId: kinds.egressSidecar, concurrent: true, createCap: true, sidecar: true, category: NetworkPeerCategoryClient, topLevel: true},
		} {
			_, topLevel, category, peer, _ := GetNetworkPeerProfile(ctx, c.clientId)
			if peer == nil || topLevel != c.topLevel || category != c.category {
				t.Errorf("%s: top-level %t, category %d", c.name, topLevel, category)
			}
			// the concurrent gate refuses a device with the slot taken, and passes a
			// child, whose device counts already
			if canConnect := CanConnectNetworkPeer(ctx, c.clientId, false); canConnect == c.concurrent {
				t.Errorf("%s: concurrent gate passes %t, want counted %t", c.name, canConnect, c.concurrent)
			}
			_, marked := getSidecarClientMark(ctx, c.clientId)
			connect.AssertEqual(t, marked, c.sidecar)
		}

		// the create cap's count: the app device, the sidecar with egress and the
		// ordinary occupant; no child and no declared client
		var count int
		server.Tx(ctx, func(tx server.PgTx) {
			count = countNetworkActiveTopLevelClients(ctx, tx, kinds.networkId, 100, topLevelClientCountExamineBudget)
		})
		connect.AssertEqual(t, count, 3)

		// the connected sidecar set counts every marked client its residents register,
		// child and declared included, and never the app device, and refuses none of
		// them: a number for sidecar_clients is no limit
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"sidecar_clients": 1})()
		connect.AssertEqual(t, SidecarClientCountingOn(), true)
		for _, clientId := range []server.Id{kinds.sidecarChild, kinds.declaredSidecar, kinds.egressSidecar} {
			admission := AdmitSidecarClient(ctx, clientId, time.Hour)
			connect.AssertEqual(t, admission.Admitted && admission.Added, true)
			connect.AssertEqual(t, admission.Limit, int64(-1))
		}
		connect.AssertEqual(t, AdmitSidecarClient(ctx, kinds.appDevice, time.Hour).NetworkId == nil, true)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(3))
		// the {np_} count is untouched by them: one ordinary occupant
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)

		// dark: nothing is counted or refused, and the gates do no I/O
		Testing_SetEnforceSidecarLimits(false)
		connect.AssertEqual(t, SidecarClientCountingOn(), false)
		attempts, stop := server.DenyPostgresForTest(t)
		for _, clientId := range []server.Id{kinds.appDevice, kinds.sidecarChild, kinds.declaredSidecar, kinds.egressSidecar} {
			admission := AdmitSidecarClient(ctx, clientId, time.Hour)
			connect.AssertEqual(t, admission.Admitted && admission.NetworkId == nil, true)
		}
		stop()
		connect.AssertEqual(t, attempts(), uint64(0))
	})
}

// A declared client is never listed: its category keeps it out of the peer registry,
// and the peer valve does not count it, so 101 of them leave a network's peers on.
func TestDeclaredClientUnlisted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("declared%s", networkId), server.NewId())
		for i := 0; i < NetworkPeersMaxRecentClients+1; i += 1 {
			testingSidecarCountClient(t, ctx, networkId, nil, true, true, true)
		}
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, networkId), true)

		// the same count of ordinary clients turns the peer list off
		other := server.NewId()
		Testing_CreateNetwork(ctx, other, fmt.Sprintf("ordinary%s", other), server.NewId())
		for i := 0; i < NetworkPeersMaxRecentClients+1; i += 1 {
			testingSidecarCountClient(t, ctx, other, nil, false, false, false)
		}
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, other), false)

		declared := testingSidecarCountClient(t, ctx, networkId, nil, true, true, true)
		_, topLevel, category, peer, _ := GetNetworkPeerProfile(ctx, declared)
		connect.AssertEqual(t, topLevel, true)
		connect.AssertEqual(t, peer != nil, true)
		connect.AssertEqual(t, category, NetworkPeerCategorySidecar)
	})
}

// The 21st computer with `ur` alone on a plan of twenty devices: the room enrollment asks for is
// none, an upgrade since Pro allows more, and the connect gate refuses a new one, adding nothing,
// while a re-nomination of a connected one and a device's child pass. sidecar_clients refuses
// nobody meanwhile, whatever number a file gives it.
func TestSidecarDevicesLimitAtEnrollmentAndConnect(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(20, 200)()
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"sidecar_clients": 1})()
		kinds := testingSidecarCountKinds(t, ctx)

		connected := []*NetworkPeerAdmission{}
		for i := 0; i < 20; i += 1 {
			clientId := testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, true)
			connect.AssertEqual(t, NetworkDeviceRoom(ctx, kinds.networkId, nil).Fits(1), true)
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, admission.Admitted, true)
			connect.AssertEqual(t, admission.Added, true)
			connect.AssertEqual(t, admission.ConnectedCount, i)
			connect.AssertEqual(t, *admission.NetworkId, kinds.networkId)
			connected = append(connected, admission)
			// as its nomination does next: counted, and refused by no number
			sidecarAdmission := AdmitSidecarClient(ctx, clientId, time.Hour)
			connect.AssertEqual(t, sidecarAdmission.Admitted && sidecarAdmission.Added, true)
			connect.AssertEqual(t, sidecarAdmission.Limit, int64(-1))
			connect.AssertEqual(t, *sidecarAdmission.NetworkId, kinds.networkId)
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 20)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(20))

		room := NetworkDeviceRoom(ctx, kinds.networkId, nil)
		if room.Fits(1) {
			t.Fatalf("the 21st sidecar was admitted at enrollment: %+v", room)
		}
		refusal := room.Refusal()
		connect.AssertEqual(t, refusal.LimitKey, "concurrent_clients")
		connect.AssertEqual(t, refusal.Limit, int64(20))
		connect.AssertEqual(t, refusal.Used, int64(20))
		connect.AssertEqual(t, refusal.Upgrade, true)

		twentyFirst := testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, true)
		refused := AdmitNetworkPeer(ctx, twentyFirst, false, time.Hour)
		connect.AssertEqual(t, refused.Admitted, false)
		connect.AssertEqual(t, refused.NetworkId == nil && !refused.Added, true)
		connect.AssertEqual(t, refused.Limit, 20)
		connect.AssertEqual(t, refused.ConnectedCount, 20)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 20)
		// connected clients stay: a re-nomination is no new connection and keeps the
		// entry it finds
		again := AdmitNetworkPeer(ctx, connected[0].ClientId, false, 2*time.Hour)
		connect.AssertEqual(t, again.Admitted, true)
		connect.AssertEqual(t, again.Added, false)
		// and its sidecar mark, kept from the first ask, costs it no query
		attempts, stop := server.DenyPostgresForTest(t)
		sidecarAgain := AdmitSidecarClient(ctx, connected[0].ClientId, time.Hour)
		stop()
		connect.AssertEqual(t, attempts(), uint64(0))
		connect.AssertEqual(t, sidecarAgain.Admitted, true)
		connect.AssertEqual(t, sidecarAgain.Added, false)
		// a device's own sidecar takes no place, and the device itself would
		child := AdmitNetworkPeer(ctx, kinds.sidecarChild, false, time.Hour)
		connect.AssertEqual(t, child.Admitted && child.NetworkId == nil, true)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.appDevice, false, time.Hour).Admitted, false)

		// one leaves, and the next is admitted
		RemoveNetworkPeerHold(ctx, kinds.networkId, again.ClientId, again.HoldExpiryMs)
		connect.AssertEqual(t, NetworkDeviceRoom(ctx, kinds.networkId, nil).Fits(1), true)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, twentyFirst, false, time.Hour).Admitted, true)
		connect.AssertEqual(t, NetworkDeviceRoom(ctx, kinds.networkId, nil).Fits(1), false)

		// none: no limit, and nothing held for one
		defer Testing_SetConcurrentClientsLimit(0, 0)()
		unlimited := AdmitNetworkPeer(ctx, connected[0].ClientId, false, time.Hour)
		connect.AssertEqual(t, unlimited.Admitted && unlimited.NetworkId == nil, true)
		connect.AssertEqual(t, NetworkDeviceRoom(ctx, kinds.networkId, nil).Fits(1), true)
	})
}

// Removing a sidecar gives its place among the connected sidecars back with the removal's
// commit, whatever resident of it still stands: before, the removed client's entry held the
// place until it lapsed, up to five minutes later. The next one is counted at once, and none
// is refused here, whatever limit a file names (owner decision 1515). An app device's removal frees its sidecar child's place,
// several going in more writes than one, and a sidecar that was not removed keeps its own.
func TestRemovedSidecarClientGivesItsConnectedPlaceBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"sidecar_clients": 3})()
		settings := DefaultSidecarClientCountSettings()
		settings.RemoveBatchCount = 1
		defer Testing_SetSidecarClientCountSettings(settings)()
		kinds := testingSidecarCountKinds(t, ctx)
		owner := session.NewLocalClientSession(ctx, "192.0.2.2:1", &session.ByJwt{NetworkId: kinds.networkId})
		defer owner.Cancel()
		remove := func(clientId server.Id) {
			t.Helper()
			result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, owner)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error, (*RemoveNetworkClientError)(nil))
		}

		for _, clientId := range []server.Id{kinds.sidecarChild, kinds.declaredSidecar, kinds.egressSidecar} {
			connect.AssertEqual(t, AdmitSidecarClient(ctx, clientId, time.Hour).Added, true)
		}
		next := testingSidecarCountClient(t, ctx, kinds.networkId, nil, true, true, true)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(3))

		remove(kinds.declaredSidecar)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(2))
		connect.AssertEqual(t, AdmitSidecarClient(ctx, next, time.Hour).Added, true)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(3))

		// the app device has no place of its own, and its sidecar child goes with it
		remove(kinds.appDevice)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(2))
		connect.AssertEqual(t, AdmitSidecarClient(ctx, kinds.egressSidecar, time.Hour).Added, false)
		connect.AssertEqual(t, AdmitSidecarClient(ctx, next, time.Hour).Added, false)
	})
}

// An entry counts only until its expiry: a resident that stopped refreshing it drops out
// of the connected sidecar set, whose next write ages it out, and of the network's devices,
// whose gate judges its client as a new connection.
func TestSidecarClientEntryExpires(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceSidecarLimits(true)()
		kinds := testingSidecarCountKinds(t, ctx)
		live := kinds.declaredSidecar
		lapsed := kinds.egressSidecar
		Testing_AddNetworkSidecarClient(ctx, kinds.networkId, live, time.Hour)
		Testing_AddNetworkSidecarClient(ctx, kinds.networkId, lapsed, -time.Second)
		Testing_AddNetworkSidecarClient(ctx, kinds.networkId, kinds.sidecarChild, -time.Second)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(1))

		// the lapsed client is no connected one: its gate adds it anew, and the other
		// expired entry is aged out
		readmitted := AdmitSidecarClient(ctx, lapsed, time.Hour)
		connect.AssertEqual(t, readmitted.Admitted && readmitted.Added, true)
		var remaining int64
		server.Redis(ctx, func(r server.RedisClient) {
			remaining = r.ZCard(ctx, networkSidecarConnectedKey(kinds.networkId)).Val()
		})
		connect.AssertEqual(t, remaining, int64(2))
		connect.AssertEqual(t, AdmitSidecarClient(ctx, live, time.Hour).Added, false)

		// the plan's one device: the one whose entry lapsed has lost its place to the
		// one that connected since
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, lapsed, false, time.Millisecond).Added, true)
		time.Sleep(20 * time.Millisecond)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 0)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, live, false, time.Hour).Added, true)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, lapsed, false, time.Hour).Admitted, false)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, live, false, time.Hour).Admitted, true)
	})
}

// No plan has a create cap (owner decision 1530), whatever number a file or an older one gives the retired key, and an
// absent pro.yml brings none back. An Embed row is a network's own, on any plan.
func TestTopLevelClientCreateCapIsAnEmbedRowsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		free := server.NewId()
		Testing_CreateNetwork(ctx, free, fmt.Sprintf("capfree%s", free), server.NewId())
		pro := server.NewId()
		Testing_CreateNetwork(ctx, pro, fmt.Sprintf("cappro%s", pro), server.NewId())
		now := server.NowUtc()
		testingAddTierBalance(t, ctx, pro, true, now.Add(-time.Hour), now.Add(time.Hour))
		UpdateProNetwork(ctx, pro)

		capOf := func(networkId server.Id) (limit int, capped bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				limit, capped = readNetworkTopLevelClientLimit(ctx, tx, networkId)
			})
			return
		}
		requireNone := func() {
			t.Helper()
			for _, networkId := range []server.Id{free, pro} {
				if limit, capped := capOf(networkId); limit != 0 || capped {
					t.Fatalf("a network without an Embed row has a create cap of %d", limit)
				}
			}
		}
		requireNone()
		for _, limit := range []int64{0, 3, 100} {
			restore := []func(){}
			for _, tier := range []NetworkTier{NetworkTierFree, NetworkTierPro, NetworkTierTeam} {
				restore = append(restore, Testing_SetSidecarLimits(tier, map[string]int64{"top_level_client_limit": limit}))
			}
			requireNone()
			for _, undo := range restore {
				undo()
			}
		}

		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, free, 250), nil)
		limit, capped := capOf(free)
		connect.AssertEqual(t, limit, 250)
		connect.AssertEqual(t, capped, true)
	})
}

// The gate counts a marked client from its nomination, before any announce or poll, and an
// unmarked one not at all; dark, it reads and writes nothing.
func TestSidecarClientCountsFromItsGate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)

		defer Testing_SetEnforceSidecarLimits(false)()
		attempts, stop := server.DenyPostgresForTest(t)
		dark := AdmitSidecarClient(ctx, kinds.declaredSidecar, time.Hour)
		stop()
		connect.AssertEqual(t, attempts(), uint64(0))
		connect.AssertEqual(t, dark.Admitted && dark.NetworkId == nil && !dark.Added, true)
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(0))

		Testing_SetEnforceSidecarLimits(true)
		for _, c := range []struct {
			clientId server.Id
			counted  bool
		}{
			{clientId: kinds.appDevice, counted: false},
			{clientId: kinds.sidecarChild, counted: true},
			{clientId: kinds.declaredSidecar, counted: true},
			{clientId: kinds.egressSidecar, counted: true},
			{clientId: kinds.ordinaryOccupant, counted: false},
		} {
			admission := AdmitSidecarClient(ctx, c.clientId, time.Hour)
			connect.AssertEqual(t, admission.Admitted, true)
			connect.AssertEqual(t, admission.Added, c.counted)
			connect.AssertEqual(t, admission.NetworkId != nil, c.counted)
		}
		connect.AssertEqual(t, GetNetworkSidecarConnectedCount(ctx, kinds.networkId), int64(3))
	})
}
