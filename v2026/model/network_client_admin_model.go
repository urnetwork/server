package model

import (
	"context"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A client token (a by_jwt with a client_id) acts for its own client and the
// clients it created, and never administers the network or the account
// (AUTHZ1.md). The router refuses a client token on the admin routes; the
// model limits the routes a client token keeps to its own clients.

// NetworkRefusesClientAdmin reports whether the network's client tokens are
// refused on every admin route, including the ones the URnetwork apps call
// with their client token today. An Embed network hands its client tokens to
// a third party's users, so none of them may administer it: Embed was ever
// enabled for the network, or it has the Embed plan's client allowance. A
// disable does not re-open the routes: the tokens handed out while Embed was
// on are still valid, and a disable keeps the network's Embed row.
func NetworkRefusesClientAdmin(ctx context.Context, networkId server.Id) bool {
	if NetworkEmbedEverEnabled(ctx, networkId) {
		return true
	}
	_, embedPlan := networkClientLimitOverride(ctx, networkId)
	return embedPlan
}

// ClientCredentialRefusesAdmin reports whether the client token is refused on
// every admin route, including the ones the URnetwork apps call with theirs,
// and on the own client payout routes: every client token of a network that
// refuses them all (NetworkRefusesClientAdmin), the token of a client an agent
// key opened on any network (ClientOpenedByAgentKey), which is no more than
// the key that minted it, and the token of a client that comes from a device
// adoption on any network (ClientDescendsFromAdoption).
func ClientCredentialRefusesAdmin(ctx context.Context, byJwt *session.ByJwt) bool {
	return NetworkRefusesClientAdmin(ctx, byJwt.NetworkId) ||
		ClientOpenedByAgentKey(ctx, byJwt) ||
		ClientDescendsFromAdoption(ctx, byJwt)
}
