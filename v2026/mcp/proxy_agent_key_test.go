package mcp

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// An agent key with one location gets its proxy there when the call names no
// location, and a second call shares it. A key with several has to name one.
// Needs the test database (server.DefaultTestEnv).
func TestAcquireProxyOpensAtTheAgentKeysOnlyLocation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		networkName := fmt.Sprintf("mcp-agent-%s", networkId)
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		model.CreateLocation(ctx, &model.Location{LocationType: model.LocationTypeCountry, Country: "Germany", CountryCode: "de"})
		binding := identityStateBinding(userId.String(), networkId, "oauth-client", McpResource)
		keySession := func(name string, locations ...string) *session.ClientSession {
			apiKeyId, _, err := model.CreateAgentKeyForNetwork(ctx, networkId, name, &model.AgentKeyPolicyArgs{Locations: locations})
			connect.AssertEqual(t, err, nil)
			clientSession := session.NewLocalClientSession(ctx, "", session.NewByJwt(networkId, userId, networkName, false, false))
			clientSession.ApiKeyId = &apiKeyId
			return clientSession
		}

		germany := keySession("germany", "de")
		defer germany.Cancel()
		first, upgrade, err := acquireProxy(germany, binding, "", "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, upgrade == nil, true)
		connect.AssertEqual(t, first.created, true)
		connect.AssertEqual(t, first.location, "Germany")
		second, _, err := acquireProxy(germany, binding, "", "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, second.created, false)
		connect.AssertEqual(t, second.proxyClient.ProxyId, first.proxyClient.ProxyId)

		several := keySession("several", "de", "us")
		defer several.Cancel()
		_, _, err = acquireProxy(several, binding, "", "")
		connect.AssertEqual(t, err != nil && err.Error() == "This agent key allows only these locations: de, us.", true)
	})
}
