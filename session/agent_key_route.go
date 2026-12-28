package session

import (
	"context"
	"errors"

	"github.com/urnetwork/server/apikey"
)

// An agent key is an API key with a policy (model/agent_key_model.go): caps,
// locations, an expiry, a revoke. The network hands it to an agent, a program
// it trusts only as far as the caps. So the key is refused by default: it
// authenticates only on a request to a route that takes an agent key, one the
// router marked with WithAgentKeyRoute (api/route_authz.go agentKeyRoutes).
// On every other route, whatever its handler, its wrapper or its class, and
// on any route added later, its authentication fails here. A route that
// authenticates no one is unaffected; one that authenticates optionally serves
// the request signed out, or refuses it, as it does an invalid credential.
//
// An API key without a policy is the network's credential as before
// (AUTHZ1.md), and is not refused here.

// The message an agent key is refused with on a route that does not take one.
const AgentKeyRouteRefusedMessage = "An agent key cannot call this route; sign in as the network."

// ErrAgentKeyRouteRefused is the authentication error of an agent key on a
// route that does not take one. The router answers it 403 with
// AgentKeyRouteRefusedMessage.
var ErrAgentKeyRouteRefused = errors.New(AgentKeyRouteRefusedMessage)

type agentKeyRouteKey struct{}

// WithAgentKeyRoute marks ctx as the context of a request to a route that
// takes an agent key. Only the router marks one (router.AllowAgentKeys).
func WithAgentKeyRoute(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentKeyRouteKey{}, true)
}

// AgentKeyRoute reports whether ctx is the context of a request to a route
// that takes an agent key.
func AgentKeyRoute(ctx context.Context) bool {
	allowed, _ := ctx.Value(agentKeyRouteKey{}).(bool)
	return allowed
}

// lookupApiKey resolves a presented API key. Tests replace it with
// Testing_ReplaceApiKeyLookup.
var lookupApiKey = apikey.GetNetworkByApiKey

// NetworkByApiKey resolves a presented API key as the request's authentication
// does, nil for none that is active. A gate that reads whose key it is before
// the handler authenticates it asks here, so the two never see different keys.
func NetworkByApiKey(apiKey string, ctx context.Context) *apikey.NetworkByApiKey {
	return lookupApiKey(apiKey, ctx)
}

// Testing_ReplaceApiKeyLookup resolves every API key a request presents with
// lookup until restore is called.
func Testing_ReplaceApiKeyLookup(lookup func(apiKey string, ctx context.Context) *apikey.NetworkByApiKey) (restore func()) {
	previous := lookupApiKey
	lookupApiKey = lookup
	return func() {
		lookupApiKey = previous
	}
}
