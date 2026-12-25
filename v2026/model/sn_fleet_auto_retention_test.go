package model

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Stores generation of the network, built in its own epoch, with one member
// for clientId, whose bind the relay takes when status is not empty: sent
// with nonce from fromAddress, and settled when status is final.
func testSnFleetAutoGeneration(t testing.TB, networkId server.Id, generation uint64, clientId server.Id, status string, fromAddress string, nonce uint64) {
	t.Helper()
	ctx := t.Context()
	key := testStDeploymentKey
	member := &SnFleetAutoMember{
		NetworkId:      networkId,
		Generation:     generation,
		ClientId:       clientId,
		ClientKey:      [32]byte{byte(generation)},
		ValidFromEpoch: generation + 1,
		ValidToEpoch:   generation + 4,
		Digest:         make([]byte, 32),
		BindingJson:    "{}",
	}
	if !InsertSnFleetAutoGeneration(ctx, key, &SnFleetAutoGeneration{NetworkId: networkId, Generation: generation, BuiltEpoch: generation, Manifest: "{}"}, []*SnFleetAutoMember{member}) {
		t.Fatalf("generation %d was not stored", generation)
	}
	if status == "" {
		return
	}
	relayId := server.NewId()
	if !EnqueueSnFleetAutoRelayForMember(ctx, key, &SnFleetAutoRelay{
		RelayId: relayId, NetworkId: networkId, Kind: SnFleetAutoRelayBind, Operation: fmt.Sprintf("bind:%s:%d", clientId, generation),
		FromKey: SnFleetAutoRelayKeyBinding, ToAddress: "0x0000000000000000000000000000000000000001", Calldata: []byte{1},
	}, member) {
		t.Fatalf("generation %d's bind was not queued", generation)
	}
	testSnFleetAutoRelayTo(t, relayId, status, fromAddress, nonce)
}

// Takes a queued relay to status: sent with nonce, and settled if final.
func testSnFleetAutoRelayTo(t testing.TB, relayId server.Id, status string, fromAddress string, nonce uint64) {
	t.Helper()
	ctx := t.Context()
	if status == SnFleetAutoRelayQueued {
		return
	}
	SetSnFleetAutoRelaySent(ctx, relayId, fromAddress, nonce, fmt.Sprintf("0x%064x", nonce), []byte{1})
	if status != SnFleetAutoRelaySent {
		SetSnFleetAutoRelaySettled(ctx, relayId, status, "")
	}
}

// A relay the claim owes that no member names, as a top-up or a Leave's is.
func testSnFleetAutoLooseRelay(t testing.TB, networkId server.Id, kind string, status string, fromAddress string, nonce uint64) server.Id {
	t.Helper()
	relayId := server.NewId()
	if !EnqueueSnFleetAutoRelay(t.Context(), testStDeploymentKey, &SnFleetAutoRelay{
		RelayId: relayId, NetworkId: networkId, Kind: kind, Operation: fmt.Sprintf("%s:%s", kind, relayId),
		FromKey: SnFleetAutoRelayKeyBinding, ToAddress: "0x0000000000000000000000000000000000000001", Calldata: []byte{1},
	}) {
		t.Fatal("the relay was not queued")
	}
	testSnFleetAutoRelayTo(t, relayId, status, fromAddress, nonce)
	return relayId
}

func testSnFleetAutoGenerations(t testing.TB, networkId server.Id) []uint64 {
	t.Helper()
	generations := []uint64{}
	server.Db(t.Context(), func(conn server.PgConn) {
		result, err := conn.Query(t.Context(), `SELECT generation FROM sn_fleet_auto_generation WHERE network_id = $1 ORDER BY generation`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var generation int64
				server.Raise(result.Scan(&generation))
				generations = append(generations, uint64(generation))
			}
		})
	})
	return generations
}

func testSnFleetAutoRowCount(t testing.TB, sql string, args ...any) (count int64) {
	t.Helper()
	server.Db(t.Context(), func(conn server.PgConn) {
		server.Raise(conn.QueryRow(t.Context(), sql, args...).Scan(&count))
	})
	return
}

// The Top 200 claim keeps less (owner 2026-12-12, "Keep less"): a network's
// two newest generations, and an older one only while a relay of its members
// is owed to the chain; a device that left for 30 days and has not asked
// since goes; a deleted account's relays go once final; a relay that holds its
// key's highest nonce stays; and a member keeps no prefix hash. Before, every
// generation, member, device and relay was kept for good, with each member's
// prefix hash.
func TestTopTwoHundredClaimKeepsTwoGenerationsAndLeftDevicesThirtyDays(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		key := testStDeploymentKey
		now := server.NowUtc()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "sn-fleet-retention-"+networkId.String()[24:], server.NewId())
		client := server.NewId()
		const binder = "0x00000000000000000000000000000000000000b1"

		// generation 1 settled, 2 still sent, 3 settled with the key's highest
		// nonce, 4 not relayed yet
		testSnFleetAutoGeneration(t, networkId, 1, client, SnFleetAutoRelayDone, binder, 1)
		testSnFleetAutoGeneration(t, networkId, 2, client, SnFleetAutoRelaySent, binder, 2)
		testSnFleetAutoGeneration(t, networkId, 3, client, SnFleetAutoRelayFailed, binder, 3)
		testSnFleetAutoGeneration(t, networkId, 4, client, "", "", 0)
		// a member keeps no prefix hash: zero bytes while the release before
		// may still run
		connect.AssertEqual(t, server.ReleaseBeforeMayRun(ctx, server.SnFleetAutoPrefixMigrationVersion()), true)
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_member WHERE prefix_hash <> decode(repeat('00', 32), 'hex')`), int64(0))

		// devices: left 31 days ago and silent, left 31 days ago and asking
		// since, left 29 days ago, and never left but silent 40 days
		leftSilent, leftAsking, leftRecently, silent := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		SetSnFleetAutoDeviceLeft(ctx, key, networkId, leftSilent, now.Add(-31*24*time.Hour))
		SetSnFleetAutoDeviceLeft(ctx, key, networkId, leftAsking, now.Add(-31*24*time.Hour))
		TouchSnFleetAutoDevice(ctx, key, networkId, leftAsking, now.Add(-24*time.Hour))
		SetSnFleetAutoDeviceLeft(ctx, key, networkId, leftRecently, now.Add(-29*24*time.Hour))
		TouchSnFleetAutoDevice(ctx, key, networkId, silent, now.Add(-40*24*time.Hour))

		// a deleted account's relays: one final below its key's highest nonce,
		// one final holding another key's highest, one still owed
		deletedNetworkId := server.NewId()
		passed := testSnFleetAutoLooseRelay(t, deletedNetworkId, SnFleetAutoRelayRevoke, SnFleetAutoRelayDone, binder, 0)
		const floorKey = "0x00000000000000000000000000000000000000b2"
		floor := testSnFleetAutoLooseRelay(t, deletedNetworkId, SnFleetAutoRelayTopUp, SnFleetAutoRelayDone, floorKey, 9)
		owed := testSnFleetAutoLooseRelay(t, deletedNetworkId, SnFleetAutoRelayRevoke, SnFleetAutoRelayQueued, "", 0)

		retention := RemoveExpiredSnFleetAuto(ctx, key, now)

		connect.AssertEqual(t, testSnFleetAutoGenerations(t, networkId), []uint64{2, 3, 4})
		connect.AssertEqual(t, retention.Generations, int64(1))
		connect.AssertEqual(t, retention.Members, int64(1))
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_member WHERE network_id = $1`, networkId), int64(3))
		// generation 1's bind goes; 2's is owed and 3's holds the nonce floor
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_relay WHERE network_id = $1 AND nonce = 1`, networkId), int64(0))
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_relay WHERE network_id = $1`, networkId), int64(2))
		connect.AssertEqual(t, GetSnFleetAutoRelayNonceFloor(ctx, key, binder), uint64(4))

		devices := map[server.Id]bool{}
		for _, device := range GetSnFleetAutoDevices(ctx, key, networkId, time.Time{}) {
			devices[device.ClientId] = true
		}
		connect.AssertEqual(t, devices, map[server.Id]bool{leftAsking: true, leftRecently: true, silent: true})

		connect.AssertEqual(t, GetSnFleetAutoRelay(ctx, passed) == nil, true)
		connect.AssertEqual(t, GetSnFleetAutoRelay(ctx, floor) != nil, true)
		connect.AssertEqual(t, GetSnFleetAutoRelay(ctx, owed) != nil, true)
		connect.AssertEqual(t, retention.Relays, int64(2))

		// once the release before is gone, no member keeps even the zero bytes
		connect.AssertEqual(t, ClearKeptSnFleetAutoPrefixHashes(ctx), int64(3))
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_member WHERE prefix_hash IS NOT NULL`), int64(0))
		if member := GetSnFleetAutoDeviceMember(ctx, key, networkId, client); member == nil || member.Generation != 4 {
			t.Fatalf("the device's binding after the retention = %+v, want generation 4's", member)
		}
	})
}

// An account deletion removes the account's Top 200 claim: its authorization,
// devices, generations, members, top-up and the relays final on chain. A
// relay still owed stays for the relay to settle, and the claim's retention
// takes it once it is final. Another account's claim stays. Before, all of it
// was kept as settlement evidence.
func TestDeletedNetworkCleanupRemovesTheTopTwoHundredClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		key := testStDeploymentKey
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		const binder = "0x00000000000000000000000000000000000000b1"
		claim := func(networkId server.Id, clientId server.Id, hotkey byte, nonce uint64) (settled server.Id, owed server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO sn_fleet_auto_authorization (deployment_key, network_id, coldkey, hotkey, fleet_id, message, signature, create_time, update_time)
						VALUES ($1, $2, $3, $4, $3, 'synthetic', $5, now(), now())
					`,
					string(key),
					networkId,
					make([]byte, 32),
					append([]byte{hotkey}, make([]byte, 31)...),
					make([]byte, 64),
				))
			})
			TouchSnFleetAutoDevice(ctx, key, networkId, clientId, server.NowUtc())
			testSnFleetAutoGeneration(t, networkId, 1, clientId, SnFleetAutoRelayDone, binder, nonce)
			testSnFleetAutoGeneration(t, networkId, 2, clientId, SnFleetAutoRelaySent, binder, nonce+1)
			settled = testSnFleetAutoLooseRelay(t, networkId, SnFleetAutoRelayTopUp, SnFleetAutoRelayDone, binder, nonce+2)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO sn_fleet_auto_top_up (deployment_key, network_id, coldkey, burn_rao, fee_rao, amount_rao, relay_id, create_time)
						VALUES ($1, $2, $3, 1, 1, 2, $4, now())
					`,
					string(key),
					networkId,
					make([]byte, 32),
					settled,
				))
			})
			owed = testSnFleetAutoLooseRelay(t, networkId, SnFleetAutoRelayRevoke, SnFleetAutoRelayQueued, "", 0)
			return
		}
		claim(fixture.NetworkId, fixture.ClientIds[0], 1, 1)
		_, liveOwed := claim(live.NetworkId, live.ClientIds[0], 2, 10)
		rows := func(networkId server.Id) map[string]int64 {
			counts := map[string]int64{}
			for _, table := range []string{"sn_fleet_auto_authorization", "sn_fleet_auto_device", "sn_fleet_auto_generation", "sn_fleet_auto_member", "sn_fleet_auto_relay", "sn_fleet_auto_top_up"} {
				if count := testSnFleetAutoRowCount(t, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, networkId); 0 < count {
					counts[table] = count
				}
			}
			return counts
		}
		liveBefore := rows(live.NetworkId)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), DefaultDeletedNetworkCleanupSettings())

		// the generation 2 bind still sent and the Leave still queued stay,
		// owed to the chain; the rest goes
		connect.AssertEqual(t, rows(fixture.NetworkId), map[string]int64{"sn_fleet_auto_relay": 2})
		connect.AssertEqual(t, testSnFleetAutoRowCount(t, `SELECT count(*) FROM sn_fleet_auto_relay WHERE network_id = $1 AND status IN ('queued', 'sent')`, fixture.NetworkId), int64(2))
		connect.AssertEqual(t, rows(live.NetworkId), liveBefore)

		// once the relay settles them, the claim's retention takes them
		var owedRelays []server.Id
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT relay_id FROM sn_fleet_auto_relay WHERE network_id = $1`, fixture.NetworkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var relayId server.Id
					server.Raise(result.Scan(&relayId))
					owedRelays = append(owedRelays, relayId)
				}
			})
		})
		for _, relayId := range owedRelays {
			SetSnFleetAutoRelaySettled(ctx, relayId, SnFleetAutoRelayFailed, "synthetic")
		}
		// the live account's next transaction is past them on the key
		testSnFleetAutoRelayTo(t, liveOwed, SnFleetAutoRelaySent, binder, 99)
		RemoveExpiredSnFleetAuto(ctx, key, server.NowUtc())
		connect.AssertEqual(t, rows(fixture.NetworkId), map[string]int64{})
		connect.AssertEqual(t, rows(live.NetworkId)["sn_fleet_auto_relay"], liveBefore["sn_fleet_auto_relay"])
	})
}
