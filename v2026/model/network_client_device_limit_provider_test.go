package model

// Providers don't count toward the device limit. The top-level client cap left
// out a provider only by its install record, which a provider from before the
// records does not have, so each of those took a device's place in the cap.
// These tests need the database (postgres and redis), with synthetic names and
// ids.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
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

// A network whose providers from before the install records fill the device
// limit still signs in a device: an app, any other caller with a network token,
// and a versioned registration. Before, each was refused with the device limit.
// The limit still holds for the network's devices.
func TestDeviceLimitSignsInADeviceBesideOldProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetEnforceConcurrentClients(true)()
		// no connected client limit, so only the device limit can refuse
		defer Testing_SetConcurrentClientsLimit(0, 0)()
		defer Testing_ClearNetworkClientLimitCache()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-providers")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(LimitTopLevelClientIdsPerNetwork+5))

		signIn := func(deviceType string) *AuthNetworkClientResult {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "device"}, testClientInfoSession(ctx, network, deviceType))
			connect.AssertEqual(t, err, nil)
			return result
		}
		for _, deviceType := range []string{"android", "ios", ""} {
			if result := signIn(deviceType); result.Error != nil || result.ClientId == nil {
				t.Fatalf("a sign-in (%q) beside old providers = %+v, want a client", deviceType, result.Error)
			}
		}

		// the limit holds for devices: 3 signed in above
		createTestRecordlessClients(ctx, network.networkId, testRecordlessClients{
			count:      LimitTopLevelClientIdsPerNetwork - 3,
			createTime: server.NowUtc(),
		})
		if result := signIn("android"); result.Error == nil || !result.Error.ClientLimitExceeded || result.ClientId != nil {
			t.Fatalf("a sign-in past the device limit = %+v, want the refusal", result.Error)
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
		createTestRecordlessClients(ctx, clientSession.ByJwt.NetworkId, testOldProviders(LimitTopLevelClientIdsPerNetwork+5))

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
		clientIds := createTestRecordlessClients(ctx, network.networkId, testOldProviders(LimitTopLevelClientIdsPerNetwork))
		_, _, category, _, _ := GetNetworkPeerProfile(ctx, clientIds[0])
		connect.AssertEqual(t, category, NetworkPeerCategoryClient)
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, network.networkId), true)

		createTestRecordlessClients(ctx, network.networkId, testOldProviders(1))
		Testing_ClearNetworkPeersEnabledCache()
		connect.AssertEqual(t, NetworkPeersEnabled(ctx, network.networkId), false)
	})
}
