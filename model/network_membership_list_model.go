package model

// The network switcher's account-scoped membership read (AN-12).

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The fields the network switcher receives for one of the person's networks.
type AccountNetworkMembership struct {
	NetworkId   server.Id         `json:"network_id"`
	NetworkName string            `json:"network_name"`
	Role        NetworkMemberRole `json:"role"`
	Tier        NetworkTier       `json:"tier"`
}

// The authenticated person's own networks.
type GetAccountNetworksResult struct {
	Networks []AccountNetworkMembership `json:"networks"`
}

// Reads the memberships of the person in the authenticated request session.
// The membership resolver includes a personal network's conversion in place.
func GetAccountNetworks(clientSession *session.ClientSession) (*GetAccountNetworksResult, error) {
	if clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil {
		return nil, fmt.Errorf("%d Not authorized.", http.StatusUnauthorized)
	}
	byJwt := clientSession.ByJwt
	if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity ||
		clientSession.AdminCommand != nil || clientSession.OauthClient != nil ||
		byJwt.ApiKeyId != nil || byJwt.ClientId != nil || byJwt.DeviceId != nil ||
		byJwt.StrictExp || byJwt.LagGuest || byJwt.GuestMode {
		return nil, fmt.Errorf("%d A person's network sign-in is required.", http.StatusForbidden)
	}
	if byJwt.UserId == (server.Id{}) || byJwt.NetworkId == (server.Id{}) {
		return nil, fmt.Errorf("%d Not authorized.", http.StatusUnauthorized)
	}

	ctx := clientSession.Ctx
	signIns := GetNetworkSignInsOfUser(ctx, byJwt.UserId, server.NowUtc())
	result := &GetAccountNetworksResult{Networks: make([]AccountNetworkMembership, len(signIns))}
	if len(signIns) == 0 {
		return result, nil
	}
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
