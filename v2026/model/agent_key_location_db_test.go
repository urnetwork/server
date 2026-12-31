package model

// Where an agent key opens a proxy, on the database: by country code, without
// a location, and never at a place its locations do not hold. Needs the test
// database (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func TestAgentKeyOpensProxiesAtItsLocations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		// this test opens more proxies than the free plan's cap (1) and rate (5
		// a minute) allow
		defer Testing_SetConcurrentClientsLimit(1000, 1000)()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentlocation", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentlocation", false, false))

		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)
		paloAlto := &Location{LocationType: LocationTypeCity, City: "Palo Alto", Region: "California", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, paloAlto)
		sdkId := func(id server.Id) *sdk.Id { return server.ToSdkId(id) }

		keySession := func(name string, locations ...string) *session.ClientSession {
			key, err := CreateApiKey(&CreateApiKeyArgs{Name: name, Agent: &AgentKeyPolicyArgs{Locations: locations}}, owner)
			connect.AssertEqual(t, err, nil)
			return agentKeyDbTestKeySession(ctx, networkId, userId, key.Id)
		}
		open := func(clientSession *session.ClientSession, proxyConfig *ProxyConfig) *AuthNetworkClientResult {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{
				Description: "agent",
				DeviceSpec:  "agent",
				ProxyConfig: proxyConfig,
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		opensAt := func(clientSession *session.ClientSession, proxyConfig *ProxyConfig, locationId server.Id) {
			result := open(clientSession, proxyConfig)
			if result.Error != nil {
				t.Fatalf("open a proxy: %s", result.Error.Message)
			}
			config := GetProxyDeviceConfig(ctx, result.ProxyConfigResult.ProxyId)
			connect.AssertEqual(t, *config.InitialDeviceState.Location.ConnectLocationId, sdk.ConnectLocationId{LocationId: sdkId(locationId)})
		}
		refused := func(clientSession *session.ClientSession, proxyConfig *ProxyConfig) {
			result := open(clientSession, proxyConfig)
			if result.Error == nil || result.Error.AgentKeyRefused != AgentKeyRefusalLocation || result.ClientId != nil {
				t.Fatalf("a place the key does not hold: %+v", result)
			}
		}
		countryCode := func(countryCode string) *ProxyConfig {
			return &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{CountryCode: countryCode}}
		}
		at := func(connectLocationId *sdk.ConnectLocationId, backup *sdk.FixedIpBackupSpec) *ProxyConfig {
			state := ProxyDeviceState{Location: &sdk.ConnectLocation{ConnectLocationId: connectLocationId}}
			if backup != nil {
				state.PerformanceProfile = &sdk.PerformanceProfile{FixedIpBackup: backup}
			}
			return &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: state}}
		}

		germany := keySession("germany", "de")
		opensAt(germany, countryCode("de"), berlin.CountryLocationId)
		opensAt(germany, countryCode("DE"), berlin.CountryLocationId)
		opensAt(germany, &ProxyConfig{}, berlin.CountryLocationId)
		opensAt(germany, at(&sdk.ConnectLocationId{LocationId: sdkId(berlin.LocationId)}, nil), berlin.LocationId)
		countryIn := func(countryCode string) *ProxyConfig {
			state := ProxyDeviceState{Location: &sdk.ConnectLocation{CountryCode: countryCode}}
			return &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: state}}
		}
		opensAt(germany, countryIn("DE"), berlin.CountryLocationId)
		refused(germany, countryIn("us"))
		// a place that is not found is not replaced by the key's
		refused(germany, countryIn("zz"))
		refused(germany, countryCode("us"))
		refused(germany, countryCode("US"))
		refused(germany, countryCode("zz"))
		refused(germany, at(&sdk.ConnectLocationId{BestAvailable: true}, nil))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: sdkId(paloAlto.LocationId)}, nil))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: sdkId(paloAlto.RegionLocationId)}, nil))

		// an allowed location id does not carry another place beside it
		allowedId := sdkId(berlin.CountryLocationId)
		refused(germany, at(&sdk.ConnectLocationId{LocationId: allowedId, BestAvailable: true}, nil))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: allowedId, ClientId: sdkId(server.NewId())}, nil))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: allowedId, LocationGroupId: sdkId(server.NewId())}, nil))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: allowedId}, &sdk.FixedIpBackupSpec{LocationId: paloAlto.LocationId.String()}))
		refused(germany, at(&sdk.ConnectLocationId{LocationId: allowedId}, &sdk.FixedIpBackupSpec{ClientId: server.NewId().String()}))

		city := keySession("city", berlin.LocationId.String())
		opensAt(city, &ProxyConfig{}, berlin.LocationId)
		refused(city, countryCode("de"))

		// a proxy has one location, so a key with several names it
		several := keySession("several", "de", "us")
		refused(several, &ProxyConfig{})
		opensAt(several, countryCode("US"), paloAlto.CountryLocationId)

		// a client's token opens proxies where its key may
		client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent"}, germany)
		connect.AssertEqual(t, err, nil)
		clientByJwt, err := session.ParseByJwtUnverified(ctx, *client.ByClientJwt)
		connect.AssertEqual(t, err, nil)
		clientSession := session.Testing_CreateClientSession(ctx, clientByJwt)
		openFromClient := func(proxyConfig *ProxyConfig) *AuthNetworkClientResult {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{SourceClientId: client.ClientId, Description: "agent", DeviceSpec: "agent", ProxyConfig: proxyConfig}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		connect.AssertEqual(t, openFromClient(countryCode("de")).Error == nil, true)
		connect.AssertEqual(t, openFromClient(countryCode("us")).Error.AgentKeyRefused, AgentKeyRefusalLocation)

		// a key without locations, and an account, are as before
		anywhere := keySession("anywhere")
		for _, clientSession := range []*session.ClientSession{anywhere, owner} {
			opensAt(clientSession, countryCode("us"), paloAlto.CountryLocationId)
			result := open(clientSession, &ProxyConfig{})
			connect.AssertEqual(t, result.Error != nil && result.Error.Message == "Invalid location", true)
			connect.AssertEqual(t, open(clientSession, at(&sdk.ConnectLocationId{BestAvailable: true}, nil)).Error == nil, true)
		}
	})
}
