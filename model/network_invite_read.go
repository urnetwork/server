package model

// POST /network/member-invite-read (§7.5): which team an invite is for, before its person joins. Its credential is the invite's whole
// bearer and nothing else, so it asks for no sign-in: the person sees the team, the role, who invites them and until when before any
// account of theirs is used for it. The caller is limited per address and per invite (controller/network_invite_read_controller.go).
//
//   - Whoever has no whole bearer learns nothing. A malformed bearer, an id that no invite has, a secret that isn't the invite's, an
//     invite taken back and one whose maker may invite nobody any more all get the same answer, invite_invalid.
//   - The answer never has the address that the invite is for: the person knows their own, and a link that got lost tells nobody whose it is.
//   - It changes nothing: an ended invite is deleted by the accept or by the sweep, never by a read.
//   - An invite that somebody accepted is answered while the membership it gave stands, with accepted, so that the same person can go on
//     where they stopped. The accept still asks who they are.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Why an invite can't be read or accepted (ReadNetworkMemberInviteError.Code and AcceptNetworkMemberInviteError.Code), for each app to say
// in its own words. The messages are for the programs that show none of their own.
const (
	NetworkInviteCodeInvalid       = "invite_invalid"
	NetworkInviteCodeExpired       = "invite_expired"
	NetworkInviteCodeOtherEmail    = "invite_other_email"
	NetworkInviteCodeInviterSignIn = "invite_inviter_sign_in"
	NetworkInviteCodeAlreadyMember = "invite_already_member"
	NetworkInviteCodeKeysUsed      = "invite_keys_used"
)

// The code of a refusal's message, "" for one that has none.
func networkInviteCode(message string) string {
	switch message {
	case networkInviteInvalidMessage:
		return NetworkInviteCodeInvalid
	case networkInviteExpiredMessage:
		return NetworkInviteCodeExpired
	case networkInviteOtherEmailMessage:
		return NetworkInviteCodeOtherEmail
	case networkInviteInviterSignInMessage:
		return NetworkInviteCodeInviterSignIn
	case networkInviteAlreadyMemberMessage:
		return NetworkInviteCodeAlreadyMember
	case networkInviteKeysUsedMessage:
		return NetworkInviteCodeKeysUsed
	}
	return ""
}

// Prints without the bearer.
type ReadNetworkMemberInviteArgs struct {
	InviteBearer string `json:"invite_bearer"`
}

// Never the bearer.
func (self *ReadNetworkMemberInviteArgs) String() string {
	return "ReadNetworkMemberInviteArgs{}"
}

// As String, for %#v.
func (self *ReadNetworkMemberInviteArgs) GoString() string {
	return self.String()
}

// The invite's id, nil for a bearer that is none, for the limit that counts by it.
func (self *ReadNetworkMemberInviteArgs) InviteId() *server.Id {
	inviteId, secret, ok := parseNetworkInviteBearer(self.InviteBearer)
	clear(secret)
	if !ok {
		return nil
	}
	return &inviteId
}

type ReadNetworkMemberInviteError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

type ReadNetworkMemberInviteResult struct {
	// the team's own name
	NetworkName string `json:"network_name,omitempty"`
	// the role the invite names
	InvitedRole NetworkMemberRole `json:"invited_role,omitempty"`
	// the address of the member who made it, "" where the server knows none or they are gone
	InviterEmail string     `json:"inviter_email,omitempty"`
	ExpireTime   *time.Time `json:"expire_time,omitempty"`
	// when the name went to this network from another, 0 where it did not lately
	NameChangedMs int64 `json:"name_changed_ms,omitempty"`
	// its person joined with it already, and may go on with the same invite
	Accepted bool                          `json:"accepted,omitempty"`
	Error    *ReadNetworkMemberInviteError `json:"error,omitempty"`
}

func ReadNetworkMemberInvite(args *ReadNetworkMemberInviteArgs, clientSession *session.ClientSession) (*ReadNetworkMemberInviteResult, error) {
	return newNetworkInvites().read(clientSession.Ctx, args)
}

func (self *networkInvites) read(ctx context.Context, args *ReadNetworkMemberInviteArgs) (*ReadNetworkMemberInviteResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	refusal := func(message string) *ReadNetworkMemberInviteResult {
		return &ReadNetworkMemberInviteResult{Error: &ReadNetworkMemberInviteError{Message: message, Code: networkInviteCode(message)}}
	}
	inviteId, secret, ok := parseNetworkInviteBearer(args.InviteBearer)
	if !ok {
		return refusal(networkInviteInvalidMessage), nil
	}
	secretSha256 := sha256.Sum256(secret)
	clear(secret)
	now := self.now().UTC().Truncate(time.Microsecond)
	offered, err := self.offered(ctx, inviteId, secretSha256[:], now)
	if err != nil {
		return nil, err
	}

	var answer *ReadNetworkMemberInviteResult
	var networkId *server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		answer, networkId = nil, nil
		inviterRefusal := offered.refusalInTx(ctx, tx, now)
		invite, inviterEmail := networkInviteToReadInTx(ctx, tx, inviteId)
		if invite == nil || subtle.ConstantTimeCompare(invite.tokenSha256, secretSha256[:]) != 1 {
			answer = refusal(networkInviteInvalidMessage)
			return
		}
		if !now.Before(invite.expireTime) {
			answer = refusal(networkInviteExpiredMessage)
			return
		}
		accepted := invite.acceptUserId != nil
		switch {
		case accepted:
			live, waiting := false, false
			if invite.acceptMemberId != nil {
				live, waiting = invitedMemberStateInTx(ctx, tx, invite.networkId, *invite.acceptMemberId, *invite.acceptUserId)
			}
			if !live && !waiting {
				answer = refusal(networkInviteInvalidMessage)
				return
			}
		case inviterRefusal != "":
			answer = refusal(inviterRefusal)
			return
		}
		if GetNetworkTeamInTx(ctx, tx, invite.networkId) == nil {
			answer = refusal(networkInviteInvalidMessage)
			return
		}
		expireTime := invite.expireTime.UTC()
		networkId = &invite.networkId
		answer = &ReadNetworkMemberInviteResult{
			NetworkName: getNetworkNameInTx(ctx, tx, invite.networkId), InvitedRole: invite.role, InviterEmail: inviterEmail,
			ExpireTime: &expireTime, Accepted: accepted,
		}
	})
	if networkId != nil {
		// as the accept: a network outside the team tier takes nobody in
		if err := requireTeamTierOf(self.tierOf(ctx, *networkId)); err != nil {
			return nil, err
		}
		answer.NameChangedMs = NetworkNameChangedMs(ctx, answer.NetworkName)
	}
	return answer, nil
}

// The invite, nil for none, and the address of the member who made it. It locks nothing: a read keeps no accept waiting.
func networkInviteToReadInTx(ctx context.Context, tx server.PgTx, inviteId server.Id) (invite *networkInviteRow, inviterEmail string) {
	result, err := tx.Query(
		ctx,
		`
			SELECT
				network_invite.network_id, network_invite.token_sha256, network_invite.role, network_invite.expire_time,
				network_invite.accept_user_id, network_invite.accept_member_id, COALESCE(network_member.email, '')
			FROM network_invite
			LEFT JOIN network_member ON
				network_member.network_id = network_invite.network_id AND
				network_member.member_id = network_invite.inviter_member_id
			WHERE network_invite.invite_id = $1
		`,
		inviteId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			invite = &networkInviteRow{}
			var role string
			server.Raise(result.Scan(&invite.networkId, &invite.tokenSha256, &role, &invite.expireTime,
				&invite.acceptUserId, &invite.acceptMemberId, &inviterEmail))
			invite.role = NetworkMemberRole(role)
		}
	})
	return
}
