package model

// GET /account/networks (AN-12; §7.5's one person in several networks): the
// networks the signed-in person may switch to, for the apps' network switcher
// (DESIGN-UI A3), read from what the server already keeps, with no column of
// its own:
//
//	which    every network the person signs in to now: its personal networks
//	         and each team it holds a live membership of, neither JIT pending
//	         nor past its reauth deadline (ResolveNetworkSignIn's rules, the
//	         ones POST /auth/network-switch takes, which
//	         GetNetworkSignInsOfUser lists). A network converted into a team
//	         in place (owner decision 854) is listed once, the person its
//	         first Owner, under the sign-in from before the conversion as
//	         under the one renewed from it
//	order    the personal networks, then the teams, each in network id order
//	bound    one statement reads the first NetworkReadLimit sign-ins and one
//	         more, which only says more follow, and the listed networks' tiers
//	         are read on the same connection: the work stops at the limit,
//	         however many networks the person is in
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
	"context"
	"fmt"
	"net/http"
	"time"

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
// admin token or a network OAuth client's token. The account reads answer only
// the person (GET /account/networks).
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

// requirePersonNetworkSignIn for a route that a one-command admin token reaches
// too: the command that a member of the team read and agreed to on ur.io, with
// the all scope (`ur admin`). Nobody else gets in by it, and the route spends
// its use in the command's transaction.
func requirePersonOrAdminCommand(clientSession *session.ClientSession) error {
	if clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil || clientSession.AdminCommand == nil {
		return requirePersonNetworkSignIn(clientSession)
	}
	byJwt := clientSession.ByJwt
	if byJwt.MemberId == nil || byJwt.ClientId != nil || byJwt.DeviceId != nil || byJwt.ApiKeyId != nil ||
		clientSession.ApiKeyAuthenticated || clientSession.OauthClient != nil ||
		clientSession.AdminCommand.NetworkId != byJwt.NetworkId || clientSession.AdminCommand.MemberId != *byJwt.MemberId {
		return fmt.Errorf("%d %s", http.StatusForbidden, personNetworkSignInRequiredMessage)
	}
	return requireAdminCommandTeamScope(clientSession)
}

// The fields the network switcher receives for one of the person's networks.
type AccountNetworkMembership struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	// the person's role there; a personal network's owner is its Owner
	Role NetworkMemberRole `json:"role"`
	// what the team's own roles let the person do beside it, by name: read,
	// policy, devices, people, keys, billing
	Rights []string `json:"rights"`
	// free, pro or team
	Tier NetworkTier `json:"tier"`
}

// The authenticated person's own networks.
type GetAccountNetworksResult struct {
	Networks []AccountNetworkMembership `json:"networks"`
	// the person signs in to more networks than one answer lists
	More bool `json:"more,omitempty"`
	// the teams the person belongs to and does not sign in to now, and why
	Closed []ClosedNetworkMembership `json:"closed,omitempty"`
}

// Why a team is closed to one of its people.
const (
	// they came by the team's IdP, and an admin has not let them in yet
	ClosedNetworkAwaitsAdmin = "awaits_admin"
	// every seat the team pays for is taken
	ClosedNetworkAwaitsSeat = "awaits_seat"
	// they have to sign in through the team's IdP again
	ClosedNetworkSignInDue = "sign_in_due"
)

// A team the person belongs to and does not sign in to now.
type ClosedNetworkMembership struct {
	NetworkId   server.Id         `json:"network_id"`
	NetworkName string            `json:"network_name"`
	Role        NetworkMemberRole `json:"role"`
	// a ClosedNetwork* value
	Reason string `json:"reason"`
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
	now := server.NowUtc()
	result := &GetAccountNetworksResult{Networks: []AccountNetworkMembership{}}
	server.Db(ctx, func(conn server.PgConn) {
		signIns, more := getNetworkSignInsOfUserWithQuery(ctx, conn, byJwt.UserId, now, max(settings.NetworkReadLimit, 1))
		networks := make([]AccountNetworkMembership, 0, len(signIns))
		for _, signIn := range signIns {
			if byJwt.TeamSso && signIn.NetworkId != byJwt.NetworkId {
				// a team's IdP learns nothing of the person's other networks
				continue
			}
			// Load the current entitlement on this connection without updating caches.
			_, tier := loadNetworkTierWithConn(ctx, conn, signIn.NetworkId)
			networks = append(networks, AccountNetworkMembership{
				NetworkId:   signIn.NetworkId,
				NetworkName: signIn.NetworkName,
				Role:        signIn.Role,
				Rights:      signIn.Access().RightNames(),
				Tier:        tier.tier,
			})
		}
		result.Networks = networks
		result.More = more
		if !byJwt.TeamSso {
			result.Closed = closedNetworksOfUserWithQuery(ctx, conn, byJwt.UserId, now, max(settings.NetworkReadLimit, 1))
		}
	})
	return result, nil
}

// GetNetworkSignInsOfUser stopped at limit: the user's first limit sign-ins
// at now, and whether more follow. One statement on query reads them, with
// ResolveNetworkSignIn's rules in its SQL, and reads at most limit+1 of them,
// so the work stops at the limit however many networks the user is in:
//
//	personal  each network the user owns that is no team, in network id
//	          order: its Owner, naming no member
//	team      then each team the user holds a membership of, neither JIT
//	          pending nor past its reauth_deadline, in network id order: that
//	          membership, its role and its rights. A team's admin_user_id is its owner of
//	          record, which never signs in, and a network converted in place
//	          moved its own to one (owner decision 854), so a team is listed
//	          only by a membership, as ResolveNetworkSignIn finds it
//
// A binary that does not link MG6 lists each network the user owns as its
// Owner, as ResolveNetworkSignIn does there. A non-positive limit lists none,
// and more says whether the user signs in anywhere.
func getNetworkSignInsOfUserWithQuery(ctx context.Context, query server.PgCanQuery, userId server.Id, now time.Time, limit int) (signIns []*NetworkSignIn, more bool) {
	limit = max(limit, 0)
	// Each branch walks the user's own entries of an index in network id order
	// (network_admin_user_id, network_member_user_id) and stops at its
	// limit+1st sign-in; the entries it passes over are the user's own, the
	// networks and memberships it does not sign in by.
	notTeamSql := ""
	if server.SidecarMg6Linked() {
		notTeamSql = ` AND NOT EXISTS (
			SELECT 1 FROM network_team WHERE network_team.network_id = network.network_id
		)`
	}
	signInSql := `(
		SELECT
			0 AS kind,
			network.network_id,
			network.network_name,
			NULL::uuid AS member_id,
			$2::varchar AS role,
			0 AS rights,
			false AS sso_required
		FROM network
		WHERE network.admin_user_id = $1` + notTeamSql + `
		ORDER BY network.network_id
		LIMIT $3
	)`
	args := []any{userId, string(NetworkMemberRoleOwner), limit + 1}
	if server.SidecarMg6Linked() {
		signInSql += ` UNION ALL (
			SELECT
				1 AS kind,
				network.network_id,
				network.network_name,
				network_member.member_id,
				network_member.role,
				network_member.rights,
				network_team.sso_required
			FROM network_member
			INNER JOIN network_team ON network_team.network_id = network_member.network_id
			INNER JOIN network ON network.network_id = network_member.network_id
			WHERE
				network_member.user_id = $1 AND
				NOT network_member.pending AND
				(network_member.reauth_deadline IS NULL OR $4 < network_member.reauth_deadline)
			ORDER BY network_member.network_id
			LIMIT $3
		)`
		args = append(args, now)
	}
	signIns = []*NetworkSignIn{}
	result, err := query.Query(
		ctx,
		`
			SELECT
				sign_in.network_id,
				sign_in.network_name,
				sign_in.member_id,
				sign_in.role,
				sign_in.rights,
				sign_in.sso_required
			FROM (`+signInSql+`) sign_in
			ORDER BY sign_in.kind, sign_in.network_id
			LIMIT $3
		`,
		args...,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			signIn := &NetworkSignIn{UserId: userId}
			var role string
			server.Raise(result.Scan(
				&signIn.NetworkId,
				&signIn.NetworkName,
				&signIn.MemberId,
				&role,
				&signIn.Rights,
				&signIn.SsoRequired,
			))
			signIn.Role = NetworkMemberRole(role)
			signIns = append(signIns, signIn)
		}
	})
	if limit < len(signIns) {
		signIns = signIns[:limit]
		more = true
	}
	return
}

// The user's teams that getNetworkSignInsOfUserWithQuery passes over, the first
// limit of them in network id order.
func closedNetworksOfUserWithQuery(ctx context.Context, query server.PgCanQuery, userId server.Id, now time.Time, limit int) (closed []ClosedNetworkMembership) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	result, err := query.Query(
		ctx,
		`
			SELECT
				network.network_id,
				network.network_name,
				network_member.role,
				CASE
					WHEN `+networkMemberAwaitsAdminSql+` THEN $4::text
					WHEN network_member.pending THEN $5::text
					ELSE $6::text
				END
			FROM network_member
			INNER JOIN network_team ON network_team.network_id = network_member.network_id
			INNER JOIN network ON network.network_id = network_member.network_id
			WHERE
				network_member.user_id = $1 AND
				(network_member.pending OR network_member.reauth_deadline <= $2)
			ORDER BY network_member.network_id
			LIMIT $3
		`,
		userId,
		now,
		limit,
		ClosedNetworkAwaitsAdmin,
		ClosedNetworkAwaitsSeat,
		ClosedNetworkSignInDue,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			team := ClosedNetworkMembership{}
			server.Raise(result.Scan(&team.NetworkId, &team.NetworkName, &team.Role, &team.Reason))
			closed = append(closed, team)
		}
	})
	return
}
