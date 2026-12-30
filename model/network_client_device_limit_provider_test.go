package model

// Providers are no devices: neither in a network's count of its devices nor in
// a way that keeps a device from signing in. A provider from before the install
// records has none, so it is told by what the server measured. Only an Embed plan
// caps a network's top-level clients, and its allowance counts such a provider.
// These tests need the database (postgres and redis), with synthetic names and
// ids.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Synthetic active top-level clients of a network, without install records.
type testRecordlessClients struct {
	count      int
	createTime time.Time
	// a public provide key: set to provide publicly
	public bool
	// a probe cycle, with this many measured outcomes, all failed
	probed       bool
	outcomeCount int
	// the length of each text field; 0 for short ones
	textLength int
}

// Clients of testRecordlessClients that were providers before the records:
// public, and measured by the server's probe. All their probes failed, which
// makes them no device.
func testOldProviders(count int) testRecordlessClients {
	return testRecordlessClients{
		count:        count,
		createTime:   time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		public:       true,
		probed:       true,
		outcomeCount: 3,
	}
}

// Writes the clients in one transaction and returns their ids, oldest first.
func createTestRecordlessClients(ctx context.Context, networkId server.Id, clients testRecordlessClients) []server.Id {
	clientIds := make([]server.Id, 0, clients.count)
	deviceIds := make([]server.Id, 0, clients.count)
	for range clients.count {
		clientIds = append(clientIds, server.NewId())
		deviceIds = append(deviceIds, server.NewId())
	}
	textLength := max(8, clients.textLength)
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO device (device_id, network_id, device_name, device_spec, create_time)
				SELECT device_id, $2, repeat('n', $3), repeat('s', $3), $4
				FROM unnest($1::uuid[]) AS device_id
			`,
			deviceIds,
			networkId,
			textLength,
			clients.createTime,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time)
				SELECT client_device.client_id, $3, client_device.device_id, repeat('d', $4), $5, $6
				FROM unnest($1::uuid[], $2::uuid[]) AS client_device (client_id, device_id)
			`,
			clientIds,
			deviceIds,
			networkId,
			textLength,
			clients.createTime,
			now,
		))
		if clients.public {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO provide_key (client_id, provide_mode, secret_key)
					SELECT client_id, $2, 'synthetic'
					FROM unnest($1::uuid[]) AS client_id
				`,
				clientIds,
				ProvideModePublic,
			))
		}
		if clients.probed {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO provider_egress_probe_cycle (client_id, cycle_started_at, next_attempt_at, success_count, error_count, outcome_count)
					SELECT client_id, $2, $2, 0, $3::bigint, $3::bigint
					FROM unnest($1::uuid[]) AS client_id
				`,
				clientIds,
				now,
				clients.outcomeCount,
			))
		}
	})
	return clientIds
}

// More providers from before the install records than the default limit of
// top-level clients once let a network have.
const testManyOldProviderCount = 105

// A network with many providers from before the install records signs in a
// device: an app, and any other caller with a network token. No network without
// an Embed plan has a limit of top-level clients, however many devices it has,
// and its count of devices leaves the providers out. An Embed plan's allowance
// counts them, and holds.
func TestDeviceLimitSignsInADeviceBesideOldProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetEnforceConcurrentClients(true)()
		// no connected client limit, so only a cap of top-level clients can refuse
		defer Testing_SetConcurrentClientsLimit(0, 0)()
		defer Testing_ClearNetworkClientLimitCache()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-providers")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(testManyOldProviderCount))

		signIn := func(deviceType string) *AuthNetworkClientResult {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "device"}, testClientInfoSession(ctx, network, deviceType))
			connect.AssertEqual(t, err, nil)
			return result
		}
		requireSignIn := func(deviceType string) {
			t.Helper()
			if result := signIn(deviceType); result.Error != nil || result.ClientId == nil {
				t.Fatalf("a sign-in (%q) = %+v, want a client", deviceType, result.Error)
			}
		}
		for _, deviceType := range []string{"android", "ios", ""} {
			requireSignIn(deviceType)
		}

		const otherDeviceCount = 100
		createTestRecordlessClients(ctx, network.networkId, testRecordlessClients{
			count:      otherDeviceCount,
			createTime: server.NowUtc(),
		})
		requireSignIn("android")
		deviceCount := 3 + otherDeviceCount + 1
		connect.AssertEqual(t, GetNetworkEmbed(ctx, network.networkId).ActiveClientCount, deviceCount)

		clientCount := testManyOldProviderCount + deviceCount
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, network.networkId, clientCount+1), nil)
		connect.AssertEqual(t, GetNetworkEmbed(ctx, network.networkId).ActiveClientCount, clientCount)
		requireSignIn("android")
		if result := signIn("android"); result.Error == nil || !result.Error.ClientLimitExceeded || result.ClientId != nil {
			t.Fatalf("a sign-in past the allowance = %+v, want the refusal", result.Error)
		}
	})
}

// A device's versioned registration, which is checked before the network's
// allocation lock and again under it.
func TestDeviceLimitRegistersADeviceBesideOldProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(0, 0)()
		clientSession, request := newNetworkClientRegistrationTest(t, ctx)
		createTestRecordlessClients(ctx, clientSession.ByJwt.NetworkId, testOldProviders(testManyOldProviderCount))

		result, err := RegisterNetworkClient(&request, clientSession)
		requireNetworkClientRegistrationTestResult(t, request, result, err)
	})
}

// The peer valve counts what registers as a peer. A provider without an install
// record registers as one, so the valve counts it as before.
func TestPeerValveCountsProvidersWithoutInstallRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_ClearNetworkPeersEnabledCache()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-valve")
		clientIds := createTestRecordlessClients(ctx, network.networkId, testOldProviders(NetworkPeersMaxRecentClients))
		_, _, category, _, _ := GetNetworkPeerProfile(ctx, clientIds[0])
		connect.AssertEqual(t, category, NetworkPeerCategoryClient)
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, network.networkId), true)

		createTestRecordlessClients(ctx, network.networkId, testOldProviders(1))
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, network.networkId), false)
	})
}
