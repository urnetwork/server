package model

// Which proxies keep the location they were created with, in the config their
// host reads. Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func TestAgentKeyWithLocationsFixesItsProxiesLocation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		// this test opens more proxies than the free plan's cap (1) and rate (5
		// a minute) allow
		defer Testing_SetConcurrentClientsLimit(1000, 1000)()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentfixed", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentfixed", false, false))
		country := &Location{LocationType: LocationTypeCountry, Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, country)

		keySession := func(name string, locations ...string) *session.ClientSession {
			key, err := CreateApiKey(&CreateApiKeyArgs{Name: name, Agent: &AgentKeyPolicyArgs{Locations: locations}}, owner)
			connect.AssertEqual(t, err, nil)
			return agentKeyDbTestKeySession(ctx, networkId, userId, key.Id)
		}
		open := func(clientSession *session.ClientSession, sourceClientId *server.Id) *ProxyDeviceConfig {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{
				SourceClientId: sourceClientId,
				Description:    "agent",
				DeviceSpec:     "agent",
				ProxyConfig:    &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{CountryCode: "de"}},
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("open a proxy: %s", result.Error.Message)
			}
			return GetProxyDeviceConfig(ctx, result.ProxyConfigResult.ProxyId)
		}

		germany := keySession("germany", "de")
		created := open(germany, nil)
		connect.AssertEqual(t, created.LocationFixed, true)
		connect.AssertEqual(t, created.InitialDeviceState.Location.ConnectLocationId.LocationId.String(), country.LocationId.String())

		// the proxies a client's token opens are the key's too
		client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent"}, germany)
		connect.AssertEqual(t, err, nil)
		clientByJwt, err := session.ParseByJwtUnverified(ctx, *client.ByClientJwt)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, open(session.Testing_CreateClientSession(ctx, clientByJwt), client.ClientId).LocationFixed, true)

		// a move of the proxy's unique exit keeps the mark
		moved := UniqueExitPinnedLocation(server.NewId(), "de")
		server.Tx(ctx, func(tx server.PgTx) {
			setProxyDeviceConfigLocationInTx(ctx, tx, created.ClientId, moved)
		})
		stored := GetProxyDeviceConfigForClient(ctx, created.ClientId, created.InstanceId)
		connect.AssertEqual(t, stored.LocationFixed, true)
		connect.AssertEqual(t, stored.InitialDeviceState.Location.ConnectLocationId.Cmp(moved.ConnectLocationId), 0)

		// a key without locations, and an account
		connect.AssertEqual(t, open(keySession("anywhere"), nil).LocationFixed, false)
		connect.AssertEqual(t, open(owner, nil).LocationFixed, false)
	})
}
