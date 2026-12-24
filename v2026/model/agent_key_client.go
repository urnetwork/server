package model

// The clients and proxies an agent key opens (sidecar DESIGN-MCP.md §51.5;
// AGENTS-HANDOFF.md item 3; D-AG-3): refused at a location the key does not
// allow, past its transfer caps, or once it is revoked or expired; recorded,
// so its revoke removes them and the usage drain counts their bytes to it. A
// key with no policy row, a plain API key, is neither checked nor recorded.
//
// A proxy's location is checked as it is created: its initial location and,
// for a unique exit, every exit location it may draw from. A client with no
// proxy (a device the egress packages or ur sign in) picks its providers on
// the device, so only its key's revoke, expiry and transfer caps hold it here.

import (
	"context"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The agent key that holds the client a session asks for, and the refusal of
// one the key may not open. The key is the session's own; for the client token
// of a client an agent key opened, it is that key, which holds the proxies the
// token opens too: a proxy is a new exit, at a location of its own. The window
// clients of a client or a proxy carry its traffic, and are not checked again.
//
// A key names only clients it opened. The token of another client of the
// network is not reissued to it, and it opens no child of one: either would
// be a token the key's limits do not follow. Another's client answers as one
// that does not exist. A key without a policy is no agent key: nil.
func agentKeyClientAdmission(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) (agentKeyId *server.Id, refused *AuthNetworkClientResult) {
	if clientSession == nil || clientSession.ByJwt == nil || authClient == nil {
		return nil, nil
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if clientSession.ApiKeyId != nil {
		if GetAgentKeyPolicy(ctx, *clientSession.ApiKeyId) == nil {
			return nil, nil
		}
		agentKeyId = clientSession.ApiKeyId
		for _, namedClientId := range []*server.Id{authClient.ClientId, authClient.SourceClientId} {
			if namedClientId == nil {
				continue
			}
			if openedBy := agentKeyOfClient(ctx, *namedClientId); openedBy == nil || *openedBy != *agentKeyId {
				return nil, &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Client does not exist.",
					},
				}
			}
		}
	} else if clientSession.ByJwt.ClientId != nil && authClient.ClientId == nil && authClient.ProxyConfig != nil {
		agentKeyId = agentKeyOfClient(ctx, *clientSession.ByJwt.ClientId)
	}
	if agentKeyId == nil {
		return nil, nil
	}
	if refused = agentKeyClientRefused(ctx, authClient, *agentKeyId, networkId); refused != nil {
		return nil, refused
	}
	return agentKeyId, nil
}

// The refusal of a client the agent key may not open, or nil.
func agentKeyClientRefused(ctx context.Context, authClient *AuthNetworkClientArgs, apiKeyId server.Id, networkId server.Id) *AuthNetworkClientResult {
	refusal := AgentKeyRefusalNone
	if proxyConfig := authClient.ProxyConfig; proxyConfig == nil {
		// a client with no proxy has no location here to check
		refusal = checkAgentKeyClientCreateNoLocation(ctx, apiKeyId, networkId)
	} else {
		var location *sdk.ConnectLocation
		if proxyConfig.InitialDeviceState != nil {
			location = proxyConfig.InitialDeviceState.Location
		}
		locations := []*sdk.ConnectLocation{location}
		for _, exitLocationId := range proxyConfig.ExitLocationIds {
			locations = append(locations, &sdk.ConnectLocation{
				ConnectLocationId: &sdk.ConnectLocationId{LocationId: sdk.RequireIdFromBytes(exitLocationId.Bytes())},
			})
		}
		for _, location := range locations {
			if refusal = CheckAgentKeyClientCreate(ctx, networkId, apiKeyId, location); refusal != AgentKeyRefusalNone {
				break
			}
		}
	}
	if refusal == AgentKeyRefusalNone {
		return nil
	}
	return &AuthNetworkClientResult{
		Error: &AuthNetworkClientError{
			AgentKeyRefused: refusal,
			Message:         AgentKeyRefusalMessage(ctx, apiKeyId, refusal),
		},
	}
}

// A client with no proxy: the key's revoke, expiry and transfer caps.
func checkAgentKeyClientCreateNoLocation(ctx context.Context, apiKeyId server.Id, networkId server.Id) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(ctx, apiKeyId)
	if policy == nil {
		return AgentKeyRefusalNone
	}
	withoutLocations := *policy
	withoutLocations.Locations = nil
	now := server.NowUtc()
	if !withoutLocations.UsableAt(now) {
		return AgentKeyRefusalRevoked
	}
	if policy.ByteCapDay != nil || policy.ByteCapMonth != nil {
		if !agentKeyBytesWithin(policy, getAgentKeySpent(ctx, networkId, apiKeyId, now)) {
			return AgentKeyRefusalByteCap
		}
	}
	return AgentKeyRefusalNone
}

// Whether a session may be handed a proxy that is already open at the location,
// rather than open one, and the agent key whose proxies it is limited to: an
// agent key reuses only its own, and only where it could open one now. nil and
// true for every other session, which reuses any of its network's.
func AgentKeyProxyReuse(clientSession *session.ClientSession, location *sdk.ConnectLocation) (agentKeyId *server.Id, allowed bool) {
	if !agentKeySession(clientSession) {
		return nil, true
	}
	agentKeyId = clientSession.ApiKeyId
	refusal := CheckAgentKeyClientCreate(clientSession.Ctx, clientSession.ByJwt.NetworkId, *agentKeyId, location)
	return agentKeyId, refusal == AgentKeyRefusalNone
}

// ----- the clients of an agent key, by client -----

// The most clients agentKeyOfClient's verdicts are kept for in this process.
const agentKeyOfClientMaxCount = 64 * 1024

// Which agent key opened a client never changes once the client exists: the
// record commits with the client (mintNetworkClient). So a verdict of a client
// that exists, a nil one included, is kept without an expiry, and it is the
// client's alone: whoever names the client reads the same one.
var agentKeyOfClientVerdicts = newBoundedClientMap[*server.Id](agentKeyOfClientMaxCount)

// The agent key that opened the client, or a client it descends from, or nil:
// whatever a client's token opens is still the key's.
func agentKeyOfClient(ctx context.Context, clientId server.Id) (apiKeyId *server.Id) {
	if verdict, ok := agentKeyOfClientVerdicts.Load(clientId); ok {
		return verdict
	}
	exists := false
	server.Db(ctx, func(conn server.PgConn) {
		// reset in case the read is retried on a transient error
		apiKeyId = nil
		server.Raise(conn.QueryRow(
			ctx,
			`
				WITH RECURSIVE chain AS (
					SELECT client_id, source_client_id, 1 AS depth
					FROM network_client
					WHERE client_id = $1
					UNION ALL
					SELECT parent.client_id, parent.source_client_id, chain.depth + 1
					FROM chain
					INNER JOIN network_client parent ON parent.client_id = chain.source_client_id
					WHERE chain.depth < $2
				)
				SELECT
					EXISTS (SELECT 1 FROM chain),
					(
						SELECT account_api_key_client.api_key_id
						FROM chain
						INNER JOIN account_api_key_client ON account_api_key_client.client_id = chain.client_id
						ORDER BY chain.depth
						LIMIT 1
					)
			`,
			clientId,
			session.ClientAncestryDepthLimit,
		).Scan(&exists, &apiKeyId))
	})
	if exists {
		agentKeyOfClientVerdicts.Store(clientId, apiKeyId)
	}
	return
}

// AgentKeyOfSession is the key whose caps hold what the session buys, and whose
// usage counts it: the API key the caller signed in with, or for the token of a
// client an agent key opened, that key. nil for any other credential.
func AgentKeyOfSession(clientSession *session.ClientSession) *server.Id {
	if clientSession.ApiKeyId != nil {
		return clientSession.ApiKeyId
	}
	if clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		return nil
	}
	return agentKeyOfClient(clientSession.Ctx, *clientSession.ByJwt.ClientId)
}

// ClientOpenedByAgentKey reports whether the client token is of a client an
// agent key opened, or of one that descends from it. The key administers
// nothing (api/route_authz.go agentKeyRoutes), so neither do the tokens it
// mints (ClientCredentialRefusesAdmin). False for a network credential.
func ClientOpenedByAgentKey(ctx context.Context, byJwt *session.ByJwt) bool {
	return byJwt.ClientId != nil && agentKeyOfClient(ctx, *byJwt.ClientId) != nil
}
