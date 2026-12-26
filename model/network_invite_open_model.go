package model

// A team's open invites (§7.5; TM2, owner decision 1452): who was invited and
// has not joined yet, and taking an invite back before its end.
//
//	list    GET /network/member-invites?after=<invite_id>, in invite_id order,
//	        which is the order they were made in: each invite's address, role,
//	        end and the member who made it, never its secret or the secret's
//	        hash. A caller reads the invites to the roles it may invite a person
//	        as, and an invite that was accepted or ended is none of them
//	revoke  POST /network/member-invite-revoke {invite_id} ends one of those.
//	        Taking an invite back asks for no more than making it did, whoever
//	        made it. Its row goes, so whoever holds its link is answered as for
//	        an invite that never was, at once and also where the link was opened
//	        before
//
// Both take a network credential of a member who may invite people
// (networkInviterInTx), never a client's or an API key's, or a one-command admin
// token of `ur admin members`, whose use the transaction spends.
//
// An acceptance holds the invite's row from its first read to its commit
// (networkInviteForUpdateInTx), and so does this. The one that comes first
// wins: the person is in the team and the invite can't be taken back, or the
// invite is gone and nothing of the acceptance is. A person who is in already is
// removed as any member is (§7.10).
//
// The device that made the invite forgets the invite's secret when it hears of
// it (sidecar's ForgetMemberInvite). Until then the secret opens nothing: no
// person joins the team by an invite the server does not hold.
//
// An address stands in the list's answer, which an admin token's use keeps for
// its replay as the members' does, and in no log, admin event or refusal.
//
// Nothing here reads or writes network_invite unless the binary links MG6.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event of an invite taken back, its target the invite.
const AdminEventActionMemberInviteRevoke = "member_invite.revoke"

// The codes of a refusal in the 200's error object, beside its message.
const (
	// The caller's network has no such invite any more: it ended, somebody took it back, or it never was.
	NetworkInviteRevokeCodeNotOpen = "not_open"
	// The person joined by it before it was taken back.
	NetworkInviteRevokeCodeAccepted = "accepted"
)

// Refusals, fixed text that names neither an invite nor an address.
const (
	networkInviteListRefusedMessage         = "Only the team's Owners and Admins, and those who may manage its people, may see its invites."
	networkInviteRevokeOwnersRoleMessage    = "Only the team's Owners may take back an invite as an Owner or a Billing admin."
	networkInviteRevokeMemberOnlyMessage    = "You may take back invites as a Member only."
	networkInviteRevokeNotOpenMessage       = "The invite is not open any more."
	networkInviteRevokeAcceptedMessage      = "The person joined the team already. Remove them from the team instead."
	networkInviteRevokeInviteMessage        = "Name the invite to take back."
	networkInviteAdminScopeRefusedMessage   = "The admin token does not carry the all scope."
	networkInvitesCommandPageRefusedMessage = "The invites page command's body names at most after, an invite_id."
)

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodGet, "/network/member-invites", func(body []byte) error {
		_, err := NetworkMemberInvitesCommandArgs(body)
		return err
	})
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/member-invite-revoke")
}

type GetNetworkMemberInvitesArgs struct {
	// the invite_id to read after, in invite_id order; nil from the first
	After *server.Id
}

// The page a one-command admin token reads: a command covers no query, so its
// body names the invite_id to read after, as the members page's does
// (NetworkMembersCommandArgs).
func NetworkMemberInvitesCommandArgs(body []byte) (*GetNetworkMemberInvitesArgs, error) {
	args, err := NetworkMembersCommandArgs(body)
	if err != nil {
		return nil, errors.New(networkInvitesCommandPageRefusedMessage)
	}
	return &GetNetworkMemberInvitesArgs{After: args.After}, nil
}

// One open invite.
type OpenNetworkMemberInvite struct {
	InviteId server.Id `json:"invite_id"`
	// the address it was made for, in lowercase
	Email string `json:"email"`
	// the role it names, which the device that lets the person's first device in signs
	Role NetworkMemberRole `json:"role"`
	// the member who made it
	InviterMemberId *server.Id `json:"inviter_member_id,omitempty"`
	ExpireTime      time.Time  `json:"expire_time"`
}

// Leaves the address out of a log line.
func (self *OpenNetworkMemberInvite) String() string {
	return fmt.Sprintf("invite %s", self.InviteId)
}

// Leaves the address out of a %#v.
func (self *OpenNetworkMemberInvite) GoString() string {
	return self.String()
}

type GetNetworkMemberInvitesResult struct {
	Invites []*OpenNetworkMemberInvite `json:"invites"`
	// invites follow the last one: read again after it
	More bool `json:"more,omitempty"`
}

// GET /network/member-invites (see the file header).
func GetNetworkMemberInvites(args *GetNetworkMemberInvitesArgs, clientSession *session.ClientSession) (*GetNetworkMemberInvitesResult, error) {
	return newNetworkInvites().list(args, clientSession)
}

// Refuses a credential that no route of a team's invites takes: none, a
// client's, an API key's, an admin token without the scope, and a network
// outside the team tier.
func (self *networkInvites) checkOpenInviteCaller(clientSession *session.ClientSession, refusedMessage string) error {
	if !server.SidecarMg6Linked() {
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	byJwt := clientSession.ByJwt
	adminCommand := clientSession.AdminCommand
	if byJwt == nil || byJwt.ClientId != nil || byJwt.MemberId == nil || clientSession.ApiKeyAuthenticated ||
		clientSession.UnsignedIdentity && adminCommand == nil {
		return fmt.Errorf("%d %s", http.StatusForbidden, refusedMessage)
	}
	if adminCommand != nil && !slices.Contains(adminCommand.Scopes, networkInviteAdminScope) {
		return fmt.Errorf("%d %s", http.StatusForbidden, networkInviteAdminScopeRefusedMessage)
	}
	return requireTeamTierOf(self.tierOf(clientSession.Ctx, byJwt.NetworkId))
}

// Fills result by run in tx, and spends an admin token's use on it: a replay
// answers what the first use stored and runs nothing. A caller that is refused
// is refused before this, so that no use is spent without an answer.
func runNetworkInviteCommandInTx[R any](ctx context.Context, tx server.PgTx, clientSession *session.ClientSession, now time.Time, result *R, run func()) {
	adminCommand := clientSession.AdminCommand
	if adminCommand == nil {
		run()
		return
	}
	storedResult, first, err := ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
	server.Raise(err)
	if !first {
		server.Raise(json.Unmarshal(storedResult, result))
		return
	}
	run()
	resultJson, err := json.Marshal(result)
	server.Raise(err)
	server.Raise(StoreAdminTokenUseResultInTx(ctx, tx, adminCommand.Jti, resultJson))
}

func (self *networkInvites) list(args *GetNetworkMemberInvitesArgs, clientSession *session.ClientSession) (*GetNetworkMemberInvitesResult, error) {
	if err := self.checkOpenInviteCaller(clientSession, networkInviteListRefusedMessage); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	now := self.now().UTC().Truncate(time.Microsecond)
	limit := max(self.settings.ReadLimit, 1)
	var result *GetNetworkMemberInvitesResult
	server.Tx(ctx, func(tx server.PgTx) {
		result = nil
		access, permitted := networkInviterInTx(ctx, tx, byJwt, now)
		if !permitted {
			return
		}
		result = &GetNetworkMemberInvitesResult{Invites: []*OpenNetworkMemberInvite{}}
		runNetworkInviteCommandInTx(ctx, tx, clientSession, now, result, func() {
			rows, err := tx.Query(
				ctx,
				`
					SELECT invite_id, email, role, inviter_member_id, expire_time
					FROM network_invite
					WHERE
						network_id = $1 AND
						accept_user_id IS NULL AND
						$2 < expire_time AND
						role = ANY($3) AND
						($4::uuid IS NULL OR $4::uuid < invite_id)
					ORDER BY invite_id
					LIMIT $5
				`,
				byJwt.NetworkId,
				now,
				access.invitedRoles(),
				args.After,
				limit+1,
			)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					invite := &OpenNetworkMemberInvite{}
					server.Raise(rows.Scan(&invite.InviteId, &invite.Email, &invite.Role, &invite.InviterMemberId, &invite.ExpireTime))
					if limit <= len(result.Invites) {
						result.More = true
						continue
					}
					result.Invites = append(result.Invites, invite)
				}
			})
		})
	})
	if result == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteListRefusedMessage)
	}
	return result, nil
}

type RevokeNetworkMemberInviteArgs struct {
	InviteId server.Id `json:"invite_id"`
}

type RevokeNetworkMemberInviteError struct {
	Message string `json:"message"`
	// a NetworkInviteRevokeCode*
	Code string `json:"code"`
}

type RevokeNetworkMemberInviteResult struct {
	Error *RevokeNetworkMemberInviteError `json:"error,omitempty"`
}

// POST /network/member-invite-revoke (see the file header).
func RevokeNetworkMemberInvite(args *RevokeNetworkMemberInviteArgs, clientSession *session.ClientSession) (*RevokeNetworkMemberInviteResult, error) {
	return newNetworkInvites().revoke(args, clientSession)
}

func (self *networkInvites) revoke(args *RevokeNetworkMemberInviteArgs, clientSession *session.ClientSession) (*RevokeNetworkMemberInviteResult, error) {
	if err := self.checkOpenInviteCaller(clientSession, networkInviteRefusedMessage); err != nil {
		return nil, err
	}
	if args == nil || args.InviteId == (server.Id{}) {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, networkInviteRevokeInviteMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	now := self.now().UTC().Truncate(time.Microsecond)
	var result *RevokeNetworkMemberInviteResult
	var refusedMessage string
	server.Tx(ctx, func(tx server.PgTx) {
		result, refusedMessage = &RevokeNetworkMemberInviteResult{}, ""
		// the caller's membership before the invite's row, the order an
		// acceptance and a removal take them
		access, permitted := networkInviterInTx(ctx, tx, byJwt, now)
		if !permitted {
			refusedMessage = networkInviteRefusedMessage
			return
		}
		invite := networkInviteForUpdateInTx(ctx, tx, args.InviteId)
		if invite != nil && invite.networkId != byJwt.NetworkId {
			// another network's answers as one that never was
			invite = nil
		}
		// before anything is said of the invite
		if invite != nil && !access.InvitesAs(invite.role) {
			refusedMessage = networkInviteRevokeMemberOnlyMessage
			if access.Permits(RolePermissionMembers) {
				refusedMessage = networkInviteRevokeOwnersRoleMessage
			}
			return
		}
		runNetworkInviteCommandInTx(ctx, tx, clientSession, now, result, func() {
			switch {
			case invite == nil || invite.acceptUserId == nil && !now.Before(invite.expireTime):
				result.Error = &RevokeNetworkMemberInviteError{Code: NetworkInviteRevokeCodeNotOpen, Message: networkInviteRevokeNotOpenMessage}
			case invite.acceptUserId != nil:
				result.Error = &RevokeNetworkMemberInviteError{Code: NetworkInviteRevokeCodeAccepted, Message: networkInviteRevokeAcceptedMessage}
			default:
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite WHERE invite_id = $1`, args.InviteId))
				AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionMemberInviteRevoke, AdminEventTargetMemberInvite, &args.InviteId))
			}
		})
	})
	if refusedMessage != "" {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, refusedMessage)
	}
	return result, nil
}

// The roles a member may invite a person as (InvitesAs), as an invite's row
// holds them.
func (self NetworkMemberAccess) invitedRoles() []string {
	roles := []string{}
	for role := range networkMemberRoleBridgeRoles {
		if self.InvitesAs(role) {
			roles = append(roles, string(role))
		}
	}
	slices.Sort(roles)
	return roles
}
