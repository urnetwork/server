package model

// The model's own limits on a session that signed in with an agent key, on
// every path that opens a client or hands out a credential: a caller that is
// not an api route, such as the hosted MCP, meets them too. Needs the test
// database (server.DefaultTestEnv).

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func agentKeyClientDbTestRegistration(registration string) *RegisterNetworkClientArgs {
	return &RegisterNetworkClientArgs{
		Schema:         NetworkClientRegistrationSchema,
		RegistrationId: strings.Repeat(registration, 32),
		ScopeSha256:    strings.Repeat("0"+registration[:1], 32),
		Description:    "agent",
		DeviceSpec:     "agent",
	}
}

// The versioned registration opens a client under the key's caps and records
// it, as the plain mint does.
func TestAgentKeyCapsHoldTheVersionedRegistration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentregister", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentregister", false, false))

		spent, err := CreateApiKey(&CreateApiKeyArgs{Name: "spent", Agent: &AgentKeyPolicyArgs{ByteCapDayGib: agentKeyDbTestFloat(0)}}, owner)
		connect.AssertEqual(t, err, nil)
		refused, err := RegisterNetworkClient(agentKeyClientDbTestRegistration("a1"), agentKeyDbTestKeySession(ctx, networkId, userId, spent.Id))
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, refused.Error, nil)
		connect.AssertEqual(t, refused.ClientId == nil, true)

		agent, err := CreateApiKey(&CreateApiKeyArgs{Name: "agent", Agent: &AgentKeyPolicyArgs{SpendCapDayUsd: agentKeyDbTestFloat(1)}}, owner)
		connect.AssertEqual(t, err, nil)
		registered, err := RegisterNetworkClient(agentKeyClientDbTestRegistration("c3"), agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, registered.Error, (*RegisterNetworkClientError)(nil))
		openedBy := agentKeyOfClient(ctx, *registered.ClientId)
		connect.AssertNotEqual(t, openedBy, nil)
		connect.AssertEqual(t, *openedBy, agent.Id)

		// so the key's revoke ends it
		revoked, err := RevokeApiKey(&RevokeApiKeyArgs{ApiKeyId: agent.Id}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, revoked.RemovedClientCount, 1)
	})
}

// An agent key's session deletes no key but its own and creates no sign-in
// code, whoever calls the model. A key without a policy still does both.
func TestAgentKeySessionManagesNoCredential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentcredential", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentcredential", false, false))
		agent, err := CreateApiKey(&CreateApiKeyArgs{Name: "agent", Agent: &AgentKeyPolicyArgs{}}, owner)
		connect.AssertEqual(t, err, nil)
		plain, err := CreateApiKey(&CreateApiKeyArgs{Name: "plain"}, owner)
		connect.AssertEqual(t, err, nil)
		other, err := CreateApiKey(&CreateApiKeyArgs{Name: "other"}, owner)
		connect.AssertEqual(t, err, nil)
		agentSession := agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id)
		plainSession := agentKeyDbTestKeySession(ctx, networkId, userId, plain.Id)
		keyCount := func() int {
			keys, err := GetAccountApiKeys(owner)
			connect.AssertEqual(t, err, nil)
			return len(keys)
		}

		connect.AssertEqual(t, ApiKeyManagementRefused(DeleteApiKey(&other.Id, agentSession)), true)
		connect.AssertEqual(t, ApiKeyManagementRefused(DeleteApiKey(nil, agentSession)), true)
		connect.AssertEqual(t, keyCount(), 3)
		_, err = AuthCodeCreate(&AuthCodeCreateArgs{Uses: 1, DurationMinutes: 5}, agentSession)
		connect.AssertEqual(t, err, errAgentKeyCreatesNoAuthCode)

		code, err := AuthCodeCreate(&AuthCodeCreateArgs{Uses: 1, DurationMinutes: 5}, plainSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, code.Error == nil && code.AuthCode != "", true)
		connect.AssertEqual(t, DeleteApiKey(&other.Id, plainSession), nil)
		connect.AssertEqual(t, keyCount(), 2)
		connect.AssertEqual(t, DeleteApiKey(&agent.Id, agentSession), nil)
		connect.AssertEqual(t, keyCount(), 1)
	})
}

// An agent key is handed an open proxy only when it opened it, and only where
// it could open one now. A proxy its client's token opens is the key's too.
func TestAgentKeyReusesOnlyItsOwnProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		// this test opens more proxies than the free plan's cap (1) allows
		defer Testing_SetConcurrentClientsLimit(1000, 1000)()
		defer Testing_SetProxyClientLimits(0, 0)()
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentreuse", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentreuse", false, false))
		agent, err := CreateApiKey(&CreateApiKeyArgs{Name: "agent", Agent: &AgentKeyPolicyArgs{}}, owner)
		connect.AssertEqual(t, err, nil)
		agentSession := agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id)
		bestAvailable := &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}}

		openProxy := func(clientSession *session.ClientSession, sourceClientId *server.Id) (server.Id, server.Id) {
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{
				SourceClientId: sourceClientId,
				Description:    "mcp",
				DeviceSpec:     "mcp",
				ProxyConfig: &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{
					ProxyDeviceState: ProxyDeviceState{Location: bestAvailable},
				}},
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("open a proxy: %s", result.Error.Message)
			}
			return result.ProxyConfigResult.ProxyId, result.ProxyConfigResult.ClientId
		}
		find := func(clientSession *session.ClientSession) *server.Id {
			agentKeyId, allowed := AgentKeyProxyReuse(clientSession, bestAvailable)
			if !allowed {
				return nil
			}
			settings := DefaultReusableNetworkProxySettings()
			settings.AgentKeyId = agentKeyId
			return FindReusableNetworkProxy(ctx, networkId, "mcp", bestAvailable, settings)
		}

		ownerProxyId, ownerClientId := openProxy(owner, nil)
		connect.AssertEqual(t, *find(owner), ownerProxyId)
		connect.AssertEqual(t, find(agentSession) == nil, true)
		connect.AssertEqual(t, agentKeyOfClient(ctx, ownerClientId) == nil, true)

		agentProxyId, _ := openProxy(agentSession, nil)
		connect.AssertEqual(t, *find(agentSession), agentProxyId)

		// the client the key opens, and the proxy its token opens
		client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent"}, agentSession)
		connect.AssertEqual(t, err, nil)
		clientByJwt, err := session.ParseByJwtUnverified(ctx, *client.ByClientJwt)
		connect.AssertEqual(t, err, nil)
		_, tokenProxyClientId := openProxy(session.Testing_CreateClientSession(ctx, clientByJwt), client.ClientId)
		openedBy := agentKeyOfClient(ctx, tokenProxyClientId)
		connect.AssertNotEqual(t, openedBy, nil)
		connect.AssertEqual(t, *openedBy, agent.Id)

		// past its transfer cap the key is handed none, its own included
		_, err = SetApiKeyPolicy(&SetApiKeyPolicyArgs{ApiKeyId: agent.Id, Policy: AgentKeyPolicyArgs{ByteCapDayGib: agentKeyDbTestFloat(0)}}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, find(agentSession) == nil, true)
	})
}
