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
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The refusal of a client the session's agent key may not open, or nil.
func agentKeyClientRefused(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) *AuthNetworkClientResult {
	if clientSession == nil || clientSession.ApiKeyId == nil || clientSession.ByJwt == nil || authClient == nil {
		return nil
	}
	ctx := clientSession.Ctx
	apiKeyId := *clientSession.ApiKeyId
	networkId := clientSession.ByJwt.NetworkId

	refusal := AgentKeyRefusalNone
	if proxyConfig := authClient.ProxyConfig; proxyConfig == nil {
		// a client with no proxy has no location here to check
		refusal = checkAgentKeyClientCreateNoLocation(clientSession, apiKeyId, networkId)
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
func checkAgentKeyClientCreateNoLocation(clientSession *session.ClientSession, apiKeyId server.Id, networkId server.Id) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(clientSession.Ctx, apiKeyId)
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
		if !agentKeyBytesWithin(policy, getAgentKeySpent(clientSession.Ctx, networkId, apiKeyId, now)) {
			return AgentKeyRefusalByteCap
		}
	}
	return AgentKeyRefusalNone
}

// Records the client an agent key opened, after its create committed.
func recordAgentKeyClient(clientSession *session.ClientSession, result *AuthNetworkClientResult, err error) {
	if err != nil || result == nil || result.Error != nil || result.ClientId == nil {
		return
	}
	if clientSession == nil || clientSession.ApiKeyId == nil || clientSession.ByJwt == nil {
		return
	}
	server.HandleError(func() {
		// an agent key's, one with a policy: a plain API key's clients are
		// not recorded, as before
		if GetAgentKeyPolicy(clientSession.Ctx, *clientSession.ApiKeyId) == nil {
			return
		}
		recordApiKeyClient(clientSession.Ctx, *clientSession.ApiKeyId, clientSession.ByJwt.NetworkId, *result.ClientId)
	}, func(err error) {
		// the client stands; its revoke will not find it, which the log says
		glog.Errorf("[api key]client %s of key %s was not recorded: %s\n", *result.ClientId, *clientSession.ApiKeyId, err)
	})
}
