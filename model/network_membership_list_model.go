package model

// GET /account/networks (AN-12; §7.5's one person in several networks): the
// networks the signed-in person may switch to, for the apps' network switcher
// (DESIGN-UI A3), read from what the server already keeps, with no column of
// its own:
//
//	which    every network the person signs in to now: its personal networks
//	         and each team it holds a live membership of, neither JIT pending
//	         nor past its reauth deadline (GetNetworkSignInsOfUser, the same
//	         resolution POST /auth/network-switch takes). A network converted
//	         into a team in place (owner decision 854) is listed once, the
//	         person its first Owner, under the sign-in from before the
//	         conversion as under the one renewed from it
//	fields   each network's id and name, the person's role there (a personal
//	         network's owner is its Owner) and the network's tier, loaded from
//	         the source of truth without filling the tier caches, since most of
//	         a person's networks are ones this request does not serve
//	others   nothing about anyone else: no member, email, client or count
//
// Only a person's own network sign-in reads it (requirePersonNetworkSignIn).
// It reads nothing of the request but the credential's user, so it answers the
// same from each of the person's networks.

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of the person's network list.
type AccountNetworksSettings struct {
	// The most networks one answer lists: 1,000, far past the networks a
	// person signs in to. Past it the answer sets more. Non-positive lists
	// one.
	NetworkReadLimit int
}

// The defaults, a fresh value each call.
func DefaultAccountNetworksSettings() *AccountNetworksSettings {
	return &AccountNetworksSettings{
		NetworkReadLimit: 1000,
	}
}

// The refusals of a credential that is not a person's own network sign-in,
// fixed text naming no id.
const (
	personNetworkSignInMissingMessage  = "Not authorized."
	personNetworkSignInRequiredMessage = "A person's network sign-in is required."
)

// Nil for a person's own network sign-in, else its refusal: 401 for a request
// with no credential, 403 for a client's, a device's or a sidecar's token, a
// guest's, an API key or an auth code made from one, an unsigned identity, an
// admin token or a network OAuth client's token. The account and team reads
// answer only the person (GET /account/networks, GET /network/team-settings).
func requirePersonNetworkSignIn(clientSession *session.ClientSession) error {
	if clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil {
		return fmt.Errorf("%d %s", http.StatusUnauthorized, personNetworkSignInMissingMessage)
	}
	byJwt := clientSession.ByJwt
	if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity ||
		clientSession.AdminCommand != nil || clientSession.OauthClient != nil ||
		byJwt.ApiKeyId != nil || byJwt.ClientId != nil || byJwt.DeviceId != nil ||
		byJwt.StrictExp || byJwt.LagGuest || byJwt.GuestMode {
		return fmt.Errorf("%d %s", http.StatusForbidden, personNetworkSignInRequiredMessage)
	}
	if byJwt.UserId == (server.Id{}) || byJwt.NetworkId == (server.Id{}) {
		return fmt.Errorf("%d %s", http.StatusUnauthorized, personNetworkSignInMissingMessage)
	}
	return nil
}

// The fields the network switcher receives for one of the person's networks.
type AccountNetworkMembership struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	// the person's role there; a personal network's owner is its Owner
	Role NetworkMemberRole `json:"role"`
	// free, pro or team
	Tier NetworkTier `json:"tier"`
}

// The authenticated person's own networks.
type GetAccountNetworksResult struct {
	Networks []AccountNetworkMembership `json:"networks"`
	// the person signs in to more networks than one answer lists
	More bool `json:"more,omitempty"`
}

// GET /account/networks (the file header).
func GetAccountNetworks(clientSession *session.ClientSession) (*GetAccountNetworksResult, error) {
	return getAccountNetworks(clientSession, DefaultAccountNetworksSettings())
}

func getAccountNetworks(clientSession *session.ClientSession, settings *AccountNetworksSettings) (*GetAccountNetworksResult, error) {
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	byJwt := clientSession.ByJwt

	ctx := clientSession.Ctx
	signIns := GetNetworkSignInsOfUser(ctx, byJwt.UserId, server.NowUtc())
	result := &GetAccountNetworksResult{Networks: []AccountNetworkMembership{}}
	if limit := max(settings.NetworkReadLimit, 1); limit < len(signIns) {
		signIns = signIns[:limit]
		result.More = true
	}
	if len(signIns) == 0 {
		return result, nil
	}
	result.Networks = make([]AccountNetworkMembership, len(signIns))
	server.Db(ctx, func(conn server.PgConn) {
		for i, signIn := range signIns {
			// Load the current entitlement on this connection without updating caches.
			_, tier := loadNetworkTierWithConn(ctx, conn, signIn.NetworkId)
			result.Networks[i] = AccountNetworkMembership{
				NetworkId:   signIn.NetworkId,
				NetworkName: signIn.NetworkName,
				Role:        signIn.Role,
				Tier:        tier.tier,
			}
		}
	})
	return result, nil
}
