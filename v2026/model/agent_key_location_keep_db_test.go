package model

// The open proxies of agent keys with locations that a proxy's config does not
// mark yet: which are marked, and that both copies of the config say so. Needs
// the test database (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func TestAgentKeyProxyLocationsAreMarkedWhereTheirKeyAllowsThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		// this test opens more proxies than the free plan's cap (1) and rate (5
		// a minute) allow
		defer Testing_SetConcurrentClientsLimit(1000, 1000)()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentkeep", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentkeep", false, false))
		germany := &Location{LocationType: LocationTypeCountry, Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, germany)
		france := &Location{LocationType: LocationTypeCountry, Country: "France", CountryCode: "fr"}
		CreateLocation(ctx, france)

		newKey := func(name string, locations ...string) (keyId server.Id, keySession *session.ClientSession) {
			key, err := CreateApiKey(&CreateApiKeyArgs{Name: name, Agent: &AgentKeyPolicyArgs{Locations: locations}}, owner)
			connect.AssertEqual(t, err, nil)
			return key.Id, agentKeyDbTestKeySession(ctx, networkId, userId, key.Id)
		}
		// opens a proxy in Germany and stores it as change leaves it, without
		// the mark, in both copies
		open := func(clientSession *session.ClientSession, sourceClientId *server.Id, change func(config *ProxyDeviceConfig)) *ProxyDeviceConfig {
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
			config := GetProxyDeviceConfig(ctx, result.ProxyConfigResult.ProxyId)
			config.LocationFixed = false
			if change != nil {
				change(config)
			}
			configJson, err := json.Marshal(config)
			connect.AssertEqual(t, err, nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_device_config SET config_json = $2 WHERE proxy_id = $1`, config.ProxyId, string(configJson)))
			})
			setProxyDeviceConfigMirror(ctx, config.ProxyId, configJson, server.NowUtc())
			return config
		}
		at := func(location *Location) *sdk.ConnectLocation {
			return &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(location.LocationId)}}
		}
		// a unique exit pinned to a device, drawn from the location
		uniqueExitFrom := func(location *Location) func(config *ProxyDeviceConfig) {
			return func(config *ProxyDeviceConfig) {
				config.UniqueExit = true
				config.InitialDeviceState.Location = UniqueExitPinnedLocation(server.NewId(), location.CountryCode)
				server.Tx(ctx, func(tx server.PgTx) {
					specs := []*ProviderSpec{{LocationId: &location.LocationId}}
					insertProxyUniqueExitInTx(ctx, tx, config.ClientId, networkId, UniqueExitReplaceAuto, specs, "", server.NowUtc())
				})
			}
		}

		keyId, keySession := newKey("germany", "de")
		client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent"}, keySession)
		connect.AssertEqual(t, err, nil)
		clientByJwt, err := session.ParseByJwtUnverified(ctx, *client.ByClientJwt)
		connect.AssertEqual(t, err, nil)

		states := map[server.Id]AgentKeyProxyLocationState{}
		allowed := open(keySession, nil, nil)
		states[allowed.ProxyId] = AgentKeyProxyLocationMark
		allowedExit := open(keySession, nil, uniqueExitFrom(germany))
		states[allowedExit.ProxyId] = AgentKeyProxyLocationMark
		descendant := open(session.Testing_CreateClientSession(ctx, clientByJwt), client.ClientId, nil)
		// a client opened under the key's client that only its source ties to
		// the key
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_api_key_client WHERE client_id = $1`, descendant.ClientId))
		})
		states[descendant.ProxyId] = AgentKeyProxyLocationMark
		for _, change := range []func(config *ProxyDeviceConfig){
			func(config *ProxyDeviceConfig) { config.InitialDeviceState.Location = at(france) },
			func(config *ProxyDeviceConfig) {
				config.InitialDeviceState.Location = &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}}
			},
			func(config *ProxyDeviceConfig) { config.InitialDeviceState = nil },
			func(config *ProxyDeviceConfig) {
				config.InitialDeviceState.PerformanceProfile = &sdk.PerformanceProfile{FixedIpBackup: &sdk.FixedIpBackupSpec{LocationId: france.LocationId.String()}}
			},
			// pinned to a device, with no record of what it is drawn from
			func(config *ProxyDeviceConfig) {
				config.UniqueExit = true
				config.InitialDeviceState.Location = UniqueExitPinnedLocation(server.NewId(), "de")
			},
			uniqueExitFrom(france),
		} {
			states[open(keySession, nil, change).ProxyId] = AgentKeyProxyLocationOutside
		}
		kept := open(keySession, nil, func(config *ProxyDeviceConfig) { config.LocationFixed = true })
		states[kept.ProxyId] = AgentKeyProxyLocationKept

		// not listed: of a closed proxy, of an ended key, of a key without
		// locations, and of an account
		removed, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: open(keySession, nil, nil).ClientId}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removed.Error == nil, true)
		endedKeyId, endedSession := newKey("ended", "de")
		open(endedSession, nil, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_api_key_policy SET expire_time = $2 WHERE api_key_id = $1`, endedKeyId, server.NowUtc().Add(-1)))
		})
		_, anywhere := newKey("anywhere")
		open(anywhere, nil, nil)
		open(owner, nil, nil)

		read := func() map[server.Id]*AgentKeyProxyLocation {
			proxies := map[server.Id]*AgentKeyProxyLocation{}
			for _, proxy := range GetAgentKeyProxyLocations(ctx) {
				connect.AssertEqual(t, proxy.AgentKeyId, keyId)
				proxies[proxy.ProxyId] = proxy
			}
			return proxies
		}
		proxies := read()
		connect.AssertEqual(t, len(proxies), len(states))
		for proxyId, state := range states {
			if proxies[proxyId] == nil || proxies[proxyId].State != state {
				t.Fatalf("proxy %s: %+v, want %s", proxyId, proxies[proxyId], state)
			}
		}

		// a config that changed since the read is not written over
		moved := open(keySession, nil, nil)
		beforeMove := read()[moved.ProxyId]
		server.Tx(ctx, func(tx server.PgTx) {
			setProxyDeviceConfigLocationInTx(ctx, tx, moved.ClientId, at(france))
		})
		connect.AssertEqual(t, MarkAgentKeyProxyLocation(ctx, beforeMove), false)
		connect.AssertEqual(t, GetProxyDeviceConfigForClient(ctx, moved.ClientId, moved.InstanceId).LocationFixed, false)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, moved.ProxyId).LocationFixed, false)

		for _, config := range []*ProxyDeviceConfig{allowed, allowedExit, descendant} {
			connect.AssertEqual(t, MarkAgentKeyProxyLocation(ctx, proxies[config.ProxyId]), true)
			for _, stored := range []*ProxyDeviceConfig{
				GetProxyDeviceConfigForClient(ctx, config.ClientId, config.InstanceId),
				GetProxyDeviceConfig(ctx, config.ProxyId),
			} {
				connect.AssertEqual(t, stored.LocationFixed, true)
				connect.AssertEqual(t, stored.InitialDeviceState.Location.ConnectLocationId.Cmp(config.InitialDeviceState.Location.ConnectLocationId), 0)
			}
			connect.AssertEqual(t, read()[config.ProxyId].State, AgentKeyProxyLocationKept)
		}

		// the mirror of a writer that read the config before the mark, written
		// after it
		setProxyDeviceConfigMirror(ctx, allowed.ProxyId, []byte(proxies[allowed.ProxyId].ConfigJson), server.NowUtc())
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, allowed.ProxyId).LocationFixed, false)
		late := read()[allowed.ProxyId]
		connect.AssertEqual(t, late.State, AgentKeyProxyLocationMark)
		connect.AssertEqual(t, MarkAgentKeyProxyLocation(ctx, late), true)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, allowed.ProxyId).LocationFixed, true)
		connect.AssertEqual(t, read()[allowed.ProxyId].State, AgentKeyProxyLocationKept)

		// a proxy whose mirror is not written is not marked
		unwritten := open(keySession, nil, nil)
		removeProxyDeviceConfigMirrors(ctx, []server.Id{unwritten.ProxyId})
		var markErr error
		server.HandleError(func() {
			MarkAgentKeyProxyLocation(ctx, read()[unwritten.ProxyId])
		}, func(err error) {
			markErr = err
		})
		connect.AssertEqual(t, errors.Is(markErr, errProxyDeviceConfigMirrorNotWritten), true)
		connect.AssertEqual(t, read()[unwritten.ProxyId].State, AgentKeyProxyLocationMark)
	})
}
