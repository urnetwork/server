package model

// §7.5's members (R-TEAM-2, Q-TEAM-7; §2.8 api-3): the people of a team network,
// one network_member row each, holding only what sign-in and roles need: the
// member's user, an email and a role, with §7.6's pending JIT state and
// reauthentication deadline. Groups, tags, device names and admissions are never
// here; they live in the config repo (owner decision 46).
//
// member_id is new per join. It rides in tokens and rev/ objects in place of the
// user id a personal network uses, so a removal and a re-invite never revive a
// token minted for the earlier membership: the earlier member_id names no row.
// A user holds at most one live membership in a network, and a removal deletes
// the row. A network converted into a team in place keeps its owner's member
// as its first Owner's membership: that member_id is the user's id, the member
// the personal network already named, and no join ever takes it again.
//
// Roles are §7.5's seven. They are signed in the config repo (AdminSet for the
// first four, MemberAdmit for the rest) and the server mirrors them from verified
// log entries, never from a request (TEAM-M6-03), and so the rights that the
// team's own roles give a member (network_member_role_model.go). No request sets
// a right. The one role set from a request
// is the first Owner, which POST /network/team-create writes as it converts the
// network, whose config repo already holds that member as its genesis's Owner
// (network_team_model.go).
//
// Nothing here reads or writes network_member unless the binary links MG6
// (server.SidecarMg6Linked).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A member's role (§7.5), as network_member.role stores it: the lowercase name of
// its bridge.MemberRole without the MEMBER_ROLE_ prefix.
type NetworkMemberRole string

const (
	// all, including deletion, the IdP and the admin set
	NetworkMemberRoleOwner NetworkMemberRole = "owner"
	// members, roles, admissions; policy, tags, groups, DNS, edge, versioning
	// rules; keys, OAuth clients; read
	NetworkMemberRoleAdmin NetworkMemberRole = "admin"
	// policy, tags, groups, DNS, edge, versioning rules; keys for owned tags; read
	NetworkMemberRoleNetworkAdmin NetworkMemberRole = "network_admin"
	// admissions; untagged keys; read
	NetworkMemberRoleItAdmin NetworkMemberRole = "it_admin"
	// billing, payouts; read
	NetworkMemberRoleBillingAdmin NetworkMemberRole = "billing_admin"
	// read: settings, clients, audit
	NetworkMemberRoleAuditor NetworkMemberRole = "auditor"
	// own devices
	NetworkMemberRoleMember NetworkMemberRole = "member"
)

// Each role's bridge.MemberRole, the config repo's form.
var networkMemberRoleBridgeRoles = map[NetworkMemberRole]bridge.MemberRole{
	NetworkMemberRoleOwner:        bridge.MemberRole_MEMBER_ROLE_OWNER,
	NetworkMemberRoleAdmin:        bridge.MemberRole_MEMBER_ROLE_ADMIN,
	NetworkMemberRoleNetworkAdmin: bridge.MemberRole_MEMBER_ROLE_NETWORK_ADMIN,
	NetworkMemberRoleItAdmin:      bridge.MemberRole_MEMBER_ROLE_IT_ADMIN,
	NetworkMemberRoleBillingAdmin: bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN,
	NetworkMemberRoleAuditor:      bridge.MemberRole_MEMBER_ROLE_AUDITOR,
	NetworkMemberRoleMember:       bridge.MemberRole_MEMBER_ROLE_MEMBER,
}

// Whether the role is one of the seven.
func (self NetworkMemberRole) Valid() bool {
	_, ok := networkMemberRoleBridgeRoles[self]
	return ok
}

// The config repo's form of the role, MEMBER_ROLE_UNSPECIFIED for no valid role.
func (self NetworkMemberRole) BridgeRole() bridge.MemberRole {
	return networkMemberRoleBridgeRoles[self]
}

// The role of a bridge.MemberRole, false for MEMBER_ROLE_UNSPECIFIED or a value
// this build does not know.
func NetworkMemberRoleOfBridge(role bridge.MemberRole) (NetworkMemberRole, bool) {
	for memberRole, bridgeRole := range networkMemberRoleBridgeRoles {
		if bridgeRole == role {
			return memberRole, true
		}
	}
	return "", false
}

// Whether the role signs config records under AdminSet (§7.5's first four).
func (self NetworkMemberRole) AdminSet() bool {
	switch self {
	case NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin:
		return true
	default:
		return false
	}
}

// Tunables of memberships.
type NetworkMemberSettings struct {
	// The longest email a membership or an invite keeps: 256 characters, the
	// width of network_member.email and network_invite.email, user_auth's.
	// A longer one is no email here.
	EmailMaxLength int
}

// The defaults, a fresh value each call.
func DefaultNetworkMemberSettings() *NetworkMemberSettings {
	return &NetworkMemberSettings{
		EmailMaxLength: 256,
	}
}

// The answer of a member route while the binary does not link MG6.
const networkTeamsUnavailableMessage = "Teams are not available."

// A member as network_member holds it.
type NetworkMember struct {
	MemberId  server.Id
	NetworkId server.Id
	UserId    server.Id
	// the member's sign-in email, nil when the user has none
	Email *string
	Role  NetworkMemberRole
	// what the team's own roles let the member do beside their role, as
	// mirrored; none for a member who has just joined
	Rights sidecar.MemberRights
	// the member reaches nothing yet: an IdP login made the row and no admin
	// device has admitted the member (§7.6's JIT state), or WaitingForSeat
	Pending bool
	// the member joined while every paid seat was taken, and waits for one
	// (team_seat_model.go)
	WaitingForSeat bool
	// §7.6: without SCIM, the member's access ends here unless the IdP signs
	// it in again; nil when no IdP bounds it
	ReauthDeadline *time.Time
}

// What the member may do in the team, once it is not Pending.
func (self *NetworkMember) Access() NetworkMemberAccess {
	return NetworkMemberAccess{Role: self.Role, Rights: self.Rights}
}

// Refused: the user already holds a membership in the network.
var ErrNetworkMemberExists = errors.New("The user is already a member of the network.")

type AddNetworkMemberArgs struct {
	// nil for a member_id new to this join, as every join takes. A personal
	// network's conversion into a team in place names its owner's user id,
	// the member its personal network named (network_team_model.go), and the
	// join of a person the team's IdP provisioned the id the IdP was answered,
	// which no other join is given (takeNetworkScimUserIdInTx)
	MemberId  *server.Id
	NetworkId server.Id
	UserId    server.Id
	Email     *string
	Role      NetworkMemberRole
	Pending   bool
}

// An invite or an IdP sign-in must not recreate a membership after a
// concurrent account or Team deletion. Shared locks let joins run together
// and serialize them against both deletion paths. A conversion already holds
// its network's update lock.
func lockNetworkJoinInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id) (found bool) {
	result, err := tx.Query(ctx, `
		SELECT 1 FROM network n, network_user u
		WHERE n.network_id = $1 AND u.user_id = $2
		FOR KEY SHARE OF n, u
	`, networkId, userId)
	server.WithPgResult(result, err, func() { found = result.Next() })
	return
}

// Adds a membership in the caller's transaction, with a member_id new to this
// join unless args names one, and returns it. A user that already holds a
// membership in the network is refused with ErrNetworkMemberExists and nothing
// is written, so the earlier member_id stays the only one; a member_id another
// membership holds fails the insert. A binary that does not link MG6 refuses.
func AddNetworkMemberInTx(ctx context.Context, tx server.PgTx, args *AddNetworkMemberArgs) (*NetworkMember, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if !args.Role.Valid() {
		return nil, fmt.Errorf("%q is not a member role", args.Role)
	}
	email := args.Email
	if email != nil && (*email == "" || DefaultNetworkMemberSettings().EmailMaxLength < len(*email)) {
		email = nil
	}
	memberId := server.NewId()
	if args.MemberId != nil {
		memberId = *args.MemberId
	}
	member := &NetworkMember{
		MemberId:  memberId,
		NetworkId: args.NetworkId,
		UserId:    args.UserId,
		Email:     email,
		Role:      args.Role,
		Pending:   args.Pending,
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_member (
				member_id,
				network_id,
				user_id,
				email,
				role,
				pending
			)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (network_id, user_id) DO NOTHING
		`,
		member.MemberId,
		member.NetworkId,
		member.UserId,
		member.Email,
		string(member.Role),
		member.Pending,
	))
	if tag.RowsAffected() != 1 {
		return nil, ErrNetworkMemberExists
	}
	return member, nil
}

const networkMemberColumns = `
	member_id,
	network_id,
	user_id,
	email,
	role,
	rights,
	pending,
	seat_wait_time IS NOT NULL,
	reauth_deadline
`

// Scans a row of networkMemberColumns.
func scanNetworkMember(result server.PgResult) *NetworkMember {
	member := &NetworkMember{}
	var role string
	server.Raise(result.Scan(
		&member.MemberId,
		&member.NetworkId,
		&member.UserId,
		&member.Email,
		&role,
		&member.Rights,
		&member.Pending,
		&member.WaitingForSeat,
		&member.ReauthDeadline,
	))
	member.Role = NetworkMemberRole(role)
	return member
}

// The membership member_id names, nil when none does: a member_id of an ended
// membership names nothing, whatever the user joined since. Nil while the binary
// does not link MG6.
func GetNetworkMember(ctx context.Context, memberId server.Id) (member *NetworkMember) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		member = getNetworkMemberWithQuery(ctx, conn, memberId)
	})
	return
}

// GetNetworkMember in the caller's transaction.
func GetNetworkMemberInTx(ctx context.Context, tx server.PgTx, memberId server.Id) *NetworkMember {
	if !server.SidecarMg6Linked() {
		return nil
	}
	return getNetworkMemberWithQuery(ctx, tx, memberId)
}

func getNetworkMemberWithQuery(ctx context.Context, query server.PgCanQuery, memberId server.Id) (member *NetworkMember) {
	result, err := query.Query(
		ctx,
		`SELECT `+networkMemberColumns+` FROM network_member WHERE member_id = $1`,
		memberId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			member = scanNetworkMember(result)
		}
	})
	return
}

// The user's membership in the network, nil when it holds none or the binary
// does not link MG6.
func GetNetworkMemberOfUser(ctx context.Context, networkId server.Id, userId server.Id) (member *NetworkMember) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		member = getNetworkMemberOfUserWithQuery(ctx, conn, networkId, userId)
	})
	return
}

// Every membership of the team, pending ones too, in member_id order. None
// for a network that is no team, or in a binary that does not link MG6.
func ListNetworkMembers(ctx context.Context, networkId server.Id) []*NetworkMember {
	members := []*NetworkMember{}
	if !server.SidecarMg6Linked() {
		return members
	}
	server.Db(ctx, func(conn server.PgConn) {
		members = members[:0]
		result, err := conn.Query(
			ctx,
			`SELECT `+networkMemberColumns+` FROM network_member WHERE network_id = $1 ORDER BY member_id`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				members = append(members, scanNetworkMember(result))
			}
		})
	})
	return members
}

// GetNetworkMemberOfUser in the caller's transaction.
func GetNetworkMemberOfUserInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id) *NetworkMember {
	if !server.SidecarMg6Linked() {
		return nil
	}
	return getNetworkMemberOfUserWithQuery(ctx, tx, networkId, userId)
}

func getNetworkMemberOfUserWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, userId server.Id) (member *NetworkMember) {
	result, err := query.Query(
		ctx,
		`SELECT `+networkMemberColumns+` FROM network_member WHERE network_id = $1 AND user_id = $2`,
		networkId,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			member = scanNetworkMember(result)
		}
	})
	return
}

// The email a new membership of the user records: its oldest verified email
// sign-in, else the email of its oldest Apple or Google sign-in, else none. A
// phone, a wallet or a seed phrase is no email.
func networkMemberEmailOfUserInTx(ctx context.Context, tx server.PgTx, userId server.Id) (email *string) {
	result, err := tx.Query(
		ctx,
		`
			SELECT user_auth FROM (
				SELECT user_auth, 0 AS source, create_time
				FROM network_user_auth_password
				WHERE user_id = $1 AND auth_type = $2 AND verified
				UNION ALL
				SELECT user_auth, 1 AS source, create_time
				FROM network_user_auth_sso
				WHERE user_id = $1
			) emails
			ORDER BY source, create_time, user_auth
			LIMIT 1
		`,
		userId,
		string(UserAuthTypeEmail),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&email))
		}
	})
	if email != nil && (!strings.Contains(*email, "@") || DefaultNetworkMemberSettings().EmailMaxLength < len(*email)) {
		return nil
	}
	return
}

// The members of the user's network go with the user, in the caller's
// transaction: its memberships and its IdP identities, as §2.8 api-1 and api-3
// keep them for the account's life. The teams keep their synthetic owners of
// record, so each stays sound (D-TEAM-2). A no-op while the binary does not link
// MG6.
func removeNetworkMembershipsOfUserInTx(ctx context.Context, tx server.PgTx, userId server.Id) {
	if !server.SidecarMg6Linked() {
		return
	}
	// Take the same revocation path as a member removal. The account row
	// has gone, so the fallback creates no personal network for it.
	members := []*NetworkMember{}
	result, err := tx.Query(ctx, `
		SELECT `+networkMemberColumns+` FROM network_member WHERE user_id = $1
		ORDER BY network_id, member_id FOR UPDATE
	`, userId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			members = append(members, scanNetworkMember(result))
		}
	})
	for _, member := range members {
		now := server.NowUtc()
		event := &AdminEvent{
			NetworkId:  member.NetworkId,
			ActorKind:  AdminEventActorUser,
			ActorId:    &userId,
			Action:     AdminEventActionMemberRemove,
			TargetKind: AdminEventTargetMember,
			TargetId:   &member.MemberId,
			Result:     AdminEventResultOk,
		}
		if requestId, ok := session.RequestIdFromContext(ctx); ok {
			event.RequestId = &requestId
		}
		_, err := DenyNetworkMemberInTx(ctx, tx, &NetworkMemberDenial{
			NetworkId: member.NetworkId,
			MemberId:  member.MemberId,
			Time:      now,
			Event:     event,
		})
		server.Raise(err)
	}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp_identity WHERE user_id = $1`, userId))
}

type GetNetworkMembersArgs struct {
	// the member_id to read after, in member_id order; nil from the first
	After *server.Id
}

// A member as GET /network/members shows it: §2.8 api-3's user, email and role,
// with the rights the team's own roles give, the JIT state, the wait for a seat
// and the reauthentication deadline.
type NetworkMemberResult struct {
	MemberId server.Id         `json:"member_id"`
	UserId   server.Id         `json:"user_id"`
	Email    *string           `json:"email,omitempty"`
	Role     NetworkMemberRole `json:"role"`
	// by name: read, policy, devices, people, keys, billing; for display, since
	// an app decides by the signed state
	Rights         []string `json:"rights"`
	Pending        bool     `json:"pending,omitempty"`
	WaitingForSeat bool     `json:"waiting_for_seat,omitempty"`
	// their access was ended and the team can bring them back
	// (network_member_suspend_model.go), pending then too, and whether it is the
	// identity provider's end of the membership, which waits
	Suspended      bool       `json:"suspended,omitempty"`
	RemovalWaits   bool       `json:"removal_waits,omitempty"`
	ReauthDeadline *time.Time `json:"reauth_deadline,omitempty"`
}

type GetNetworkMembersResult struct {
	Members []*NetworkMemberResult `json:"members"`
	// members follow the last one: read again after it
	More bool `json:"more,omitempty"`
	// on the first page: one_left where one more Owner or Admin who goes before
	// the ends that are owed are signed leaves too few to change the team's
	// admins, short where too few are left already; absent for a team that can
	// lose one, and while its log doesn't read
	AdminsStanding NetworkAdminsStanding `json:"admins_standing,omitempty"`
}

// The refusal of a member route to a caller that may not use it.
const networkMembersRefusedMessage = "Only the team's Owners and Admins, and those who may manage its people, may list its members."

func init() {
	// `ur admin members` and `ur acl push` read a page with a one-command admin
	// token, its use spent in the read's transaction, a page past the first by
	// the after its command's body names (QD-1162), which the body check holds
	// to that one field before any consent shows the command
	// (session.RegisterAdminCommandRouteWithBodyCheck)
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodGet, "/network/members", func(body []byte) error {
		_, err := NetworkMembersCommandArgs(body)
		return err
	})
}

// A page command's body that is not empty, {} or {"after": <member_id>}: the
// error names what was refused, never a value.
var ErrNetworkMembersCommandBody = errors.New("the members page command's body names at most after, a member_id")

// The page a one-command admin token's GET /network/members reads (QD-1162).
// Its command binds the method, the query-free path and the canonical body, so
// a query cursor would sit outside the consented command: a page past the first
// names the member_id to read after in the body, inside the command's digest,
// and each further page is a command of its own. The body is empty or one JSON
// object naming at most after, so a directory request carries nothing of a
// policy, no email among it. An account session pages by its query, as before.
func NetworkMembersCommandArgs(body []byte) (*GetNetworkMembersArgs, error) {
	args := &GetNetworkMembersArgs{}
	text := strings.TrimSpace(string(body))
	if len(text) == 0 {
		return args, nil
	}
	if !strings.HasPrefix(text, "{") {
		return nil, ErrNetworkMembersCommandBody
	}
	// by exact name: encoding/json would match a struct field's name in any case, so AFTER beside after could name a
	// second cursor the consent page shows apart from the one read
	decoder := json.NewDecoder(strings.NewReader(text))
	page := map[string]json.RawMessage{}
	if err := decoder.Decode(&page); err != nil {
		return nil, ErrNetworkMembersCommandBody
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, ErrNetworkMembersCommandBody
	}
	for name := range page {
		if name != "after" {
			return nil, ErrNetworkMembersCommandBody
		}
	}
	if raw, found := page["after"]; found {
		text := ""
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, ErrNetworkMembersCommandBody
		}
		after, err := server.ParseId(text)
		if err != nil || after == (server.Id{}) {
			return nil, ErrNetworkMembersCommandBody
		}
		args.After = &after
	}
	return args, nil
}

// GET /network/members: the members of the session's network, a team on any
// tier, in member_id order, at most the settings' MemberReadLimit at a time.
//
// A member who holds RolePermissionPeople reads them, an Owner, an Admin or one
// whose own role gives people, as the route's role gate asks too (TEAM-M6-03). A pending member reads
// nothing. A one-command admin token with the all scope reads one page once
// (`ur admin members`, TEAM-M6-08; `ur acl push`), the first or the one past
// the after its command's body names (NetworkMembersCommandArgs, QD-1162), its
// use spent in the read's transaction, a replay answering the first read.
func GetNetworkMembers(args *GetNetworkMembersArgs, clientSession *session.ClientSession) (*GetNetworkMembersResult, error) {
	return newNetworkTeams().getMembers(args, clientSession)
}

func (self *networkTeams) getMembers(args *GetNetworkMembersArgs, clientSession *session.ClientSession) (*GetNetworkMembersResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkMembersRefusedMessage)
	}
	if err := allowTeamOffTier(ctx, byJwt.NetworkId, self.requireTeamTier(ctx, byJwt.NetworkId)); err != nil {
		return nil, err
	}

	adminCommand := clientSession.AdminCommand
	if adminCommand != nil && !slices.Contains(adminCommand.Scopes, ApiKeyScopeAll) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "The admin token does not carry the all scope.")
	}
	limit := max(self.settings.MemberReadLimit, 1)
	result := &GetNetworkMembersResult{
		Members: []*NetworkMemberResult{},
	}
	var signatures *NetworkAdminSignatures
	if args.After == nil {
		// what the list says beside the members, so an unread log leaves it out
		var err error
		if signatures, err = GetNetworkAdminSignatures(ctx, byJwt.NetworkId); err != nil {
			glog.Warningf("[team]%s the admins' signatures: %v\n", byJwt.NetworkId, err)
		}
	}
	refused := false
	read := func(query server.PgCanQuery) {
		caller := getNetworkMemberOfUserWithQuery(ctx, query, byJwt.NetworkId, byJwt.UserId)
		if caller == nil || caller.Pending || !caller.Access().Permits(RolePermissionPeople) {
			refused = true
			return
		}
		suspensions := networkMemberSuspensionsWithQuery(ctx, query, byJwt.NetworkId)
		result.AdminsStanding = networkAdminsStandingWithQuery(ctx, query, byJwt.NetworkId, signatures)
		rows, err := query.Query(
			ctx,
			`
				SELECT `+networkMemberColumns+`
				FROM network_member
				WHERE network_id = $1 AND ($2::uuid IS NULL OR $2::uuid < member_id)
				ORDER BY member_id
				LIMIT $3
			`,
			byJwt.NetworkId,
			args.After,
			limit+1,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				member := scanNetworkMember(rows)
				if limit <= len(result.Members) {
					result.More = true
					continue
				}
				result.Members = append(result.Members, &NetworkMemberResult{
					MemberId:       member.MemberId,
					UserId:         member.UserId,
					Email:          member.Email,
					Role:           member.Role,
					Rights:         member.Access().RightNames(),
					Pending:        member.Pending,
					WaitingForSeat: member.WaitingForSeat,
					Suspended:      suspensions[member.MemberId].Any(),
					RemovalWaits:   suspensions[member.MemberId].RemovalWaits,
					ReauthDeadline: member.ReauthDeadline,
				})
			}
		})
	}
	if adminCommand == nil {
		server.Db(ctx, func(conn server.PgConn) {
			read(conn)
		})
	} else {
		server.Tx(ctx, func(tx server.PgTx) {
			refused = false
			result.Members, result.More = []*NetworkMemberResult{}, false
			read(tx)
			if refused {
				return
			}
			now := self.now().UTC().Truncate(time.Microsecond)
			storedResult, first, err := ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
			server.Raise(err)
			if !first {
				replayed := &GetNetworkMembersResult{}
				server.Raise(json.Unmarshal(storedResult, replayed))
				result = replayed
				return
			}
			resultJson, err := json.Marshal(result)
			server.Raise(err)
			server.Raise(StoreAdminTokenUseResultInTx(ctx, tx, adminCommand.Jti, resultJson))
		})
	}
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkMembersRefusedMessage)
	}
	return result, nil
}
