package model

// §7.5's invitations (TEAM-M6-04; R-TEAM-3, D-TEAM-16, I-4; §2.8 api-3): a
// team's Owner or Admin invites a person by email, and the person joins as a
// member once signed in with that email. So does a member whose own role gives
// the people right, as a Member alone, and only an Owner invites an Owner or a
// Billing admin (NetworkMemberAccess.InvitesAs).
//
//	create   POST /network/member-invite {email, role, expire_days <= 30}, a
//	         network credential of such a member of a team on the team
//	         tier, or a one-command admin token whose use the invite's
//	         transaction spends: network_invite keeps the email, the role, the
//	         expiry and only the SHA-256 of the invite's secret. The answer
//	         alone holds ur-invite-<invite_id>-<secret>, the bearer; the
//	         inviting device appends the link's client-only fragment (sidecar's
//	         config_invite.go), which no request carries. An admin token's use
//	         keeps the answer without the bearer, so a replay answers the
//	         invite with none. New invites owe the network authority notice and
//	         an admin event
//	accept   POST /network/member-invite-accept {invite_bearer}, the invitee's
//	         network credential, never a client's or an API key: one of the
//	         person's verified emails is the invite's, the invite is unexpired,
//	         and the person holds no membership of the team, or only the one
//	         that a sign-in through its IdP left waiting for an admin, whose
//	         address that IdP verified counts for this team. The membership
//	         starts as member: roles are signed in the config repo and mirrored
//	         from it, never set from a request (TEAM-M6-03), so the invite's
//	         role is answered for the device that admits the person's first
//	         device, which signs it. Its id is the one the team's IdP was
//	         answered for the person, where one provisioned them, so that its
//	         active=false finds them (§7.6). The invite is spent in the same
//	         transaction, and owes an admin event
//	         `ur login --invite` accepts with a one-command admin token that the
//	         person consented to for this one invite: {invite_id,
//	         bearer_sha256}, which the consent page shows, and the bearer in the
//	         X-UR-Invite-Bearer header, which nothing here logs. Its answer adds
//	         an auth key the person's own device enrolls with: untagged, one use,
//	         five minutes. A replay of the token answers without the key
//	again    a spent invite stays, without its email, until its own end. The
//	         person who accepted it is answered the same membership while it
//	         lives, with another key for another token, AcceptKeyLimit keys an
//	         invite; anyone else, and a person removed since, finds no invite
//	in       a person who is in the team already spends no invite. The refusal
//	         names the team, so an app can open it; a suspended person's doesn't
//	wait     where every seat the team pays for is taken the person joins and
//	         waits (team_seat_model.go): waiting_for_seat with approver_roles,
//	         who may add one, and no key. The same command run again gives one
//	         once they have a seat. The invite's creation says so too, seats_full
//	switch   POST /auth/network-switch {network_id} (network_invite_controller.go)
//	end      an invite is accepted only while the member who made it may invite
//	         a person as its role, and ends with their membership, with that
//	         right, and with the person it is for (network_invite_end.go)
//	open     whoever may invite reads the open invites and takes one back
//	         (network_invite_open_model.go)
//
// A refusal never repeats the bearer or the invite's email. A device's join is
// MACed with the fragment's one-time secret, which only devices hold; api never
// sees it, and refuses no device here: an ephemeral or read_only first device
// carries no invite's consent (§8.5's invited clause, QD-072), which every
// reader judges.
//
// Nothing here reads or writes network_invite unless the binary links MG6.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of invitations.
type NetworkInviteSettings struct {
	// The longest an invite lives, in days: 30 (§7.5's expire_days <= 30). An
	// invite lives at least one day.
	MaxExpireDays int
	// The auth keys one invite gives the person who accepted it with ur-cli: a
	// key lives five minutes and enrolls one device, so a lost answer or a slow
	// enrollment asks again.
	AcceptKeyLimit int
	// How long such a key lives, ur-cli's longest (oauth's MaxAuthKeyDuration).
	AcceptKeyLifetime time.Duration
	// The most open invites one read answers.
	ReadLimit int
}

func DefaultNetworkInviteSettings() *NetworkInviteSettings {
	return &NetworkInviteSettings{
		MaxExpireDays:     30,
		AcceptKeyLimit:    5,
		AcceptKeyLifetime: 5 * time.Minute,
		ReadLimit:         100,
	}
}

// The bearer's format values: ur-invite-<invite_id>-<secret>, each part
// lowercase RFC 4648 base32 with no padding, as an auth key's bearer is written.
const (
	networkInviteBearerPrefix = "ur-invite-"
	// the secret's random bytes
	networkInviteSecretByteCount = 32
)

var networkInviteEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// The header `ur login --invite` sends the bearer in, on the accept alone.
const NetworkInviteBearerHeader = "X-UR-Invite-Bearer"

// The admin event words of invitations.
const (
	AdminEventTargetMemberInvite       = "member_invite"
	AdminEventActionMemberInviteCreate = "member_invite.create"
)

// The scope an admin token needs to invite: §7.8's OAuth client scopes hold
// none narrower for members, so only all.
const networkInviteAdminScope = "all"

// Refusals, fixed text that names neither the bearer nor the email.
const (
	networkInviteRefusedMessage       = "Only the team's Owners and Admins, and those who may manage its people, may invite members."
	networkInviteOwnersRoleMessage    = "Only the team's Owners may invite an Owner or a Billing admin."
	networkInviteMemberOnlyMessage    = "You may invite people as a Member only."
	networkInviteOtherNetworkMessage  = "You are signed in to another network than the one this invite is for."
	networkInviteEmailMessage         = "The invite needs an email address."
	networkInviteRoleMessage          = "The invite needs one of the seven member roles."
	networkInviteInvalidMessage       = "The invite is not valid."
	networkInviteExpiredMessage       = "The invite expired."
	networkInviteOtherEmailMessage    = "The invite is for another email address."
	networkInviteInviterSignInMessage = "The person who invited you has to sign in to the team again first. Then try once more."
	networkInviteAlreadyMemberMessage = "You are already a member of this team."
	networkInviteCredentialMessage    = "An invite is accepted with a person's own sign-in."
	networkInviteCommandMessage       = "The command names one invite and the SHA-256 of its bearer."
	networkInviteKeysUsedMessage      = "This invite has given all the keys it may. Ask for a new invite."
)

func init() {
	// a one-command admin token reaches the route, and its use is spent in the
	// invite's transaction (session.RegisterAdminCommandRoute)
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/member-invite")
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/member-invite-accept", checkNetworkInviteAcceptCommand)
}

// The body a person consents to for `ur login --invite`: the invite and its
// bearer's hash and nothing else, so no bearer reaches the browser or the page.
func checkNetworkInviteAcceptCommand(body []byte) error {
	command := &struct {
		InviteId     *server.Id `json:"invite_id"`
		BearerSha256 string     `json:"bearer_sha256"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(command); err != nil || command.InviteId == nil {
		return errors.New(networkInviteCommandMessage)
	}
	if hash, err := hex.DecodeString(command.BearerSha256); err != nil || len(hash) != sha256.Size || hex.EncodeToString(hash) != command.BearerSha256 {
		return errors.New(networkInviteCommandMessage)
	}
	return nil
}

// What invitations depend on apart from the database, so tests can replace it.
type networkInvites struct {
	settings *NetworkInviteSettings
	now      func() time.Time
	tierOf   func(ctx context.Context, networkId server.Id) NetworkTier
	// the network's verified state at its log's tip, nil before base 1
	tipState func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error)
}

func newNetworkInvites() *networkInvites {
	return &networkInvites{
		settings: DefaultNetworkInviteSettings(),
		now:      server.NowUtc,
		tierOf:   NetworkTierOf,
		tipState: configTipState,
	}
}

// The bearer a person holds for an invite.
func networkInviteBearer(inviteId server.Id, secret []byte) string {
	return networkInviteBearerPrefix + networkInviteEncoding.EncodeToString(inviteId.Bytes()) + "-" + networkInviteEncoding.EncodeToString(secret)
}

// An invite's id and secret from its bearer, given with or without its prefix;
// false for anything else. A decoding that does not encode back is refused.
func parseNetworkInviteBearer(text string) (inviteId server.Id, secret []byte, ok bool) {
	idText, secretText, found := strings.Cut(strings.TrimPrefix(text, networkInviteBearerPrefix), "-")
	if !found {
		return server.Id{}, nil, false
	}
	idBytes, idErr := networkInviteEncoding.DecodeString(idText)
	secretBytes, secretErr := networkInviteEncoding.DecodeString(secretText)
	if idErr != nil || secretErr != nil || len(idBytes) != len(server.Id{}) || len(secretBytes) != networkInviteSecretByteCount ||
		networkInviteEncoding.EncodeToString(idBytes) != idText || networkInviteEncoding.EncodeToString(secretBytes) != secretText {
		return server.Id{}, nil, false
	}
	inviteId, err := server.IdFromBytes(idBytes)
	if err != nil {
		return server.Id{}, nil, false
	}
	return inviteId, secretBytes, true
}

// An email as an invite stores and matches it: trimmed and lowercase, false for
// one with no @ or past the column's width.
func normalizeNetworkInviteEmail(email string) (string, bool) {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, found := strings.Cut(email, "@")
	if !found || local == "" || domain == "" || strings.ContainsAny(email, " \t\r\n") || DefaultNetworkMemberSettings().EmailMaxLength < len(email) {
		return "", false
	}
	return email, true
}

type CreateNetworkMemberInviteArgs struct {
	Email string `json:"email"`
	// one of §7.5's seven, which the admitting device signs in the config repo
	Role NetworkMemberRole `json:"role"`
	// 1 to the settings' MaxExpireDays
	ExpireDays int `json:"expire_days"`
	// the team the caller means, refused where the credential is another
	// network's; nil asks nothing
	NetworkId *server.Id `json:"network_id,omitempty"`
}

type CreateNetworkMemberInviteError struct {
	Message string `json:"message"`
}

// Prints without the bearer.
type CreateNetworkMemberInviteResult struct {
	InviteId *server.Id `json:"invite_id,omitempty"`
	// ur-invite-<invite_id>-<secret>, which this answer alone holds
	InviteBearer string     `json:"invite_bearer,omitempty"`
	ExpireTime   *time.Time `json:"expire_time,omitempty"`
	// every seat the team bought is taken, so the person will wait for one
	// more, which a member of one of approver_roles adds at ur.io (§20.9)
	SeatsFull     bool                            `json:"seats_full,omitempty"`
	ApproverRoles []NetworkMemberRole             `json:"approver_roles,omitempty"`
	Error         *CreateNetworkMemberInviteError `json:"error,omitempty"`
}

// Never the bearer.
func (self *CreateNetworkMemberInviteResult) String() string {
	return "CreateNetworkMemberInviteResult{}"
}

// As String, for %#v.
func (self *CreateNetworkMemberInviteResult) GoString() string {
	return self.String()
}

// POST /network/member-invite (see the file header).
func CreateNetworkMemberInvite(args *CreateNetworkMemberInviteArgs, clientSession *session.ClientSession) (*CreateNetworkMemberInviteResult, error) {
	return newNetworkInvites().create(args, clientSession)
}

func (self *networkInvites) create(args *CreateNetworkMemberInviteArgs, clientSession *session.ClientSession) (*CreateNetworkMemberInviteResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil || clientSession.ApiKeyAuthenticated {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteRefusedMessage)
	}
	adminCommand := clientSession.AdminCommand
	if adminCommand != nil && !slices.Contains(adminCommand.Scopes, networkInviteAdminScope) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "The admin token does not carry the all scope.")
	}
	if clientSession.UnsignedIdentity && adminCommand == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteRefusedMessage)
	}
	if err := requireTeamTierOf(self.tierOf(ctx, byJwt.NetworkId)); err != nil {
		return nil, err
	}
	refuse := func(message string) (*CreateNetworkMemberInviteResult, error) {
		return &CreateNetworkMemberInviteResult{Error: &CreateNetworkMemberInviteError{Message: message}}, nil
	}
	if args.NetworkId != nil && *args.NetworkId != byJwt.NetworkId {
		return refuse(networkInviteOtherNetworkMessage)
	}
	email, ok := normalizeNetworkInviteEmail(args.Email)
	if !ok {
		return refuse(networkInviteEmailMessage)
	}
	if !args.Role.Valid() {
		return refuse(networkInviteRoleMessage)
	}
	maxExpireDays := max(self.settings.MaxExpireDays, 1)
	if args.ExpireDays < 1 || maxExpireDays < args.ExpireDays {
		return refuse(fmt.Sprintf("An invite lives 1 to %d days.", maxExpireDays))
	}
	if byJwt.MemberId == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteRefusedMessage)
	}

	secret := make([]byte, networkInviteSecretByteCount)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	secretSha256 := sha256.Sum256(secret)
	now := self.now().UTC().Truncate(time.Microsecond)
	inviteId := server.NewId()
	expireTime := now.Add(time.Duration(args.ExpireDays) * 24 * time.Hour)
	created := &CreateNetworkMemberInviteResult{
		InviteId:     &inviteId,
		InviteBearer: networkInviteBearer(inviteId, secret),
		ExpireTime:   &expireTime,
	}
	clear(secret)

	var answer *CreateNetworkMemberInviteResult
	var refusedErr error
	server.Tx(ctx, func(tx server.PgTx) {
		answer, refusedErr = nil, nil
		created.SeatsFull, created.ApproverRoles = false, nil
		access, permitted := networkInviterInTx(ctx, tx, byJwt, self.now())
		if !permitted || !access.InvitesAs(args.Role) {
			message := networkInviteRefusedMessage
			switch {
			case permitted && access.Permits(RolePermissionMembers):
				message = networkInviteOwnersRoleMessage
			case permitted:
				message = networkInviteMemberOnlyMessage
			}
			refusedErr = fmt.Errorf("%d %s", http.StatusForbidden, message)
			return
		}
		if adminCommand != nil {
			storedResult, first, err := ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
			server.Raise(err)
			if !first {
				// a replay of the token: the first use's answer, and nothing runs
				replayed := &CreateNetworkMemberInviteResult{}
				server.Raise(json.Unmarshal(storedResult, replayed))
				answer = replayed
				return
			}
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_invite (
					invite_id,
					network_id,
					token_sha256,
					email,
					role,
					expire_time,
					inviter_member_id
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
			`,
			inviteId,
			byJwt.NetworkId,
			secretSha256[:],
			email,
			string(args.Role),
			expireTime,
			*byJwt.MemberId,
		))
		if NetworkMemberRoleTakesSeat(args.Role) && !TeamSeatsInTx(ctx, tx, byJwt.NetworkId, now).Free() {
			// the person will join and wait (team_seat_model.go)
			created.SeatsFull, created.ApproverRoles = true, TeamSeatApproverRoles()
		}
		if scimUserId := networkScimUserIdOfEmailInTx(ctx, tx, byJwt.NetworkId, email, now); scimUserId != nil && server.SidecarInviteScimUserLinked() {
			// the id the team's IdP knows the person by, for a join past the
			// queue's 7 days, and so that its active=false ends this invitation
			// with the others (network_scim_model.go)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_invite SET scim_user_id = $2 WHERE invite_id = $1`, inviteId, *scimUserId))
		}
		event := NewSessionAdminEvent(clientSession, AdminEventActionMemberInviteCreate, AdminEventTargetMemberInvite, &inviteId)
		AddAdminEventInTx(ctx, tx, event)
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, byJwt.NetworkId, &SecurityNetworkAuthorityChange{
			ChangeTime: now,
			Action:     SecurityNetworkAuthorityMemberInvite,
			Via:        securityNoticeVia(ctx),
		})
		if adminCommand != nil {
			// the bearer never rests on the server, which keeps only its hash:
			// a replay answers the invite without it, and a person who lost the
			// first answer invites again, the first invite expiring unspent
			withoutBearer := *created
			withoutBearer.InviteBearer = ""
			resultJson, err := json.Marshal(&withoutBearer)
			server.Raise(err)
			server.Raise(StoreAdminTokenUseResultInTx(ctx, tx, adminCommand.Jti, resultJson))
		}
		answer = created
	})
	if refusedErr != nil {
		return nil, refusedErr
	}
	return answer, nil
}

// Whether the credential's member may invite people at now, as a Member at
// least, with what they may do, which says as what else (InvitesAs): who may
// create an invite, and who may read the joins that name one
// (network_invite_join_model.go). The membership is held to the end of tx
// (networkInviterStandingInTx).
func networkInviterInTx(ctx context.Context, tx server.PgTx, byJwt *session.ByJwt, now time.Time) (access NetworkMemberAccess, permitted bool) {
	if byJwt.MemberId == nil {
		return NetworkMemberAccess{}, false
	}
	access, signInDue := networkInviterStandingInTx(ctx, tx, byJwt.NetworkId, *byJwt.MemberId, &byJwt.UserId, now)
	return access, access.Permits(RolePermissionPeople) && !signInDue
}

type AcceptNetworkMemberInviteArgs struct {
	// ur-invite-<invite_id>-<secret>, never its #fragment
	InviteBearer string `json:"invite_bearer,omitempty"`
	// an admin token's command names the invite and the bearer's SHA-256, in
	// lowercase hex, in place of the bearer
	InviteId     *server.Id `json:"invite_id,omitempty"`
	BearerSha256 string     `json:"bearer_sha256,omitempty"`
	// the bearer of an admin token's command, from its header alone
	HeaderBearer string `json:"-"`
}

// Never a bearer.
func (self *AcceptNetworkMemberInviteArgs) String() string {
	return "AcceptNetworkMemberInviteArgs{}"
}

// As String, for %#v.
func (self *AcceptNetworkMemberInviteArgs) GoString() string {
	return self.String()
}

// The bearer of the invite the caller accepts: the body's, or for an admin
// token the header's, which must be the one the consented command names. False
// for none.
func (self *AcceptNetworkMemberInviteArgs) bearer(adminCommand *session.AdminCommandUse) (string, bool) {
	if adminCommand == nil {
		return self.InviteBearer, true
	}
	bearerSha256 := sha256.Sum256([]byte(self.HeaderBearer))
	inviteId, secret, ok := parseNetworkInviteBearer(self.HeaderBearer)
	clear(secret)
	if !ok || self.InviteBearer != "" || self.InviteId == nil || *self.InviteId != inviteId ||
		subtle.ConstantTimeCompare([]byte(self.BearerSha256), []byte(hex.EncodeToString(bearerSha256[:]))) != 1 {
		return "", false
	}
	return self.HeaderBearer, true
}

type AcceptNetworkMemberInviteError struct {
	Message string `json:"message"`
	// a NetworkInviteCode* value (network_invite_read.go)
	Code string `json:"code,omitempty"`
}

// Prints without the key.
type AcceptNetworkMemberInviteResult struct {
	// the team; with a refusal, only where the person is a member of it already
	NetworkId *server.Id `json:"network_id,omitempty"`
	MemberId  *server.Id `json:"member_id,omitempty"`
	// the role the invite names, which the device that admits the member's
	// first device signs; the membership holds member until the config repo
	// gives it
	InvitedRole NetworkMemberRole `json:"invited_role,omitempty"`
	// every paid seat is taken: the member has no access, and gets no key, until
	// a member of one of approver_roles adds one or one becomes free (§20.9)
	WaitingForSeat bool                `json:"waiting_for_seat,omitempty"`
	ApproverRoles  []NetworkMemberRole `json:"approver_roles,omitempty"`
	// the key the person's own device enrolls with, which the first answer to an
	// admin token alone holds
	AuthKey string                          `json:"auth_key,omitempty"`
	Error   *AcceptNetworkMemberInviteError `json:"error,omitempty"`
}

// Never the key.
func (self *AcceptNetworkMemberInviteResult) String() string {
	return "AcceptNetworkMemberInviteResult{}"
}

// As String, for %#v.
func (self *AcceptNetworkMemberInviteResult) GoString() string {
	return self.String()
}

// POST /network/member-invite-accept (see the file header).
func AcceptNetworkMemberInvite(args *AcceptNetworkMemberInviteArgs, clientSession *session.ClientSession) (*AcceptNetworkMemberInviteResult, error) {
	return newNetworkInvites().accept(args, clientSession)
}

// An invite as network_invite holds it.
type networkInviteRow struct {
	networkId   server.Id
	tokenSha256 []byte
	email       string
	role        NetworkMemberRole
	expireTime  time.Time
	// the person who accepted it and the membership that gave, nil while unspent
	acceptUserId   *server.Id
	acceptMemberId *server.Id
	// the keys it gave
	acceptKeyCount int
}

func (self *networkInvites) accept(args *AcceptNetworkMemberInviteArgs, clientSession *session.ClientSession) (*AcceptNetworkMemberInviteResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	adminCommand := clientSession.AdminCommand
	if byJwt == nil || byJwt.ClientId != nil || clientSession.ApiKeyAuthenticated || (clientSession.UnsignedIdentity && adminCommand == nil) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkInviteCredentialMessage)
	}
	if adminCommand != nil {
		if !server.SidecarMg1Linked() {
			return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, authKeysUnavailableMessage)
		}
		if !slices.Contains(adminCommand.Scopes, networkInviteAdminScope) {
			return nil, fmt.Errorf("%d %s", http.StatusForbidden, "The admin token does not carry the all scope.")
		}
	}
	refusal := func(message string) *AcceptNetworkMemberInviteResult {
		return &AcceptNetworkMemberInviteResult{Error: &AcceptNetworkMemberInviteError{Message: message, Code: networkInviteCode(message)}}
	}
	bearer, ok := args.bearer(adminCommand)
	if !ok {
		return refusal(networkInviteInvalidMessage), nil
	}
	inviteId, secret, ok := parseNetworkInviteBearer(bearer)
	if !ok {
		return refusal(networkInviteInvalidMessage), nil
	}
	secretSha256 := sha256.Sum256(secret)
	clear(secret)
	now := self.now().UTC().Truncate(time.Microsecond)
	keySecret := make([]byte, authKeySecretByteCount)
	if _, err := rand.Read(keySecret); err != nil {
		return nil, err
	}
	defer clear(keySecret)
	offered, err := self.offered(ctx, inviteId, secretSha256[:], now)
	if err != nil {
		return nil, err
	}

	var answer *AcceptNetworkMemberInviteResult
	var answerErr error
	server.Tx(ctx, func(tx server.PgTx) {
		answer, answerErr = nil, nil
		inviterRefusal := offered.refusalInTx(ctx, tx, now)
		invite := networkInviteForUpdateInTx(ctx, tx, inviteId)
		if invite == nil || subtle.ConstantTimeCompare(invite.tokenSha256, secretSha256[:]) != 1 {
			answer = refusal(networkInviteInvalidMessage)
			return
		}
		if !now.Before(invite.expireTime) {
			// an expired invite is gone for good
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite WHERE invite_id = $1`, inviteId))
			answer = refusal(networkInviteExpiredMessage)
			return
		}
		standing := lockNetworkJoinInTx(ctx, tx, invite.networkId, byJwt.UserId)
		spent, waiting := invite.acceptUserId != nil, false
		if spent {
			// the same person's again, while the membership it gave stands or waits for its seat
			live := false
			if standing && *invite.acceptUserId == byJwt.UserId && invite.acceptMemberId != nil {
				live, waiting = invitedMemberStateInTx(ctx, tx, invite.networkId, *invite.acceptMemberId, byJwt.UserId)
			}
			if !live && !waiting {
				answer = refusal(networkInviteInvalidMessage)
				return
			}
		} else if !standing || !networkInviteEmailOfUserInTx(ctx, tx, invite.networkId, byJwt.UserId, invite.email) {
			answer = refusal(networkInviteOtherEmailMessage)
			return
		} else if inviterRefusal != "" {
			answer = refusal(inviterRefusal)
			return
		}
		if err := requireTeamTierOf(self.tierOf(ctx, invite.networkId)); err != nil {
			answerErr = err
			return
		}
		if GetNetworkTeamInTx(ctx, tx, invite.networkId) == nil {
			answer = refusal(networkInviteInvalidMessage)
			return
		}
		if !spent {
			memberId, waits, joined := joinNetworkByInviteInTx(ctx, tx, inviteId, invite, byJwt.UserId, now)
			if !joined {
				answer = refusal(networkInviteAlreadyMemberMessage)
				// the invite stays unspent, and its team is named, so an app can
				// open it; not to a suspended person, who can't
				if member := GetNetworkMemberOfUserInTx(ctx, tx, invite.networkId, byJwt.UserId); member != nil && !member.Pending {
					answer.NetworkId = &member.NetworkId
				}
				return
			}
			invite.acceptMemberId, waiting = &memberId, waits
		}
		networkId, memberId := invite.networkId, *invite.acceptMemberId
		answer = &AcceptNetworkMemberInviteResult{NetworkId: &networkId, MemberId: &memberId, InvitedRole: invite.role, WaitingForSeat: waiting}
		if waiting {
			answer.ApproverRoles = TeamSeatApproverRoles()
		}
		if adminCommand == nil {
			return
		}

		storedResult, first, err := ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
		server.Raise(err)
		if !first {
			// a replay of the token: the first use's answer, which holds no key
			replayed := &AcceptNetworkMemberInviteResult{}
			server.Raise(json.Unmarshal(storedResult, replayed))
			answer = replayed
			return
		}
		if waiting {
			// no key: a device would enroll in a team its person can't use yet
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
			return
		}
		if self.settings.AcceptKeyLimit <= invite.acceptKeyCount {
			answer = refusal(networkInviteKeysUsedMessage)
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
			return
		}
		server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
		authKey := &NetworkAuthKey{
			AuthKeyId:     server.NewId(),
			NetworkId:     networkId,
			CreatorUserId: byJwt.UserId,
			TagIds:        [][]byte{},
			CreateTime:    now,
			ExpireTime:    now.Add(self.settings.AcceptKeyLifetime),
			MaxUses:       1,
		}
		insertNetworkAuthKeyInTx(ctx, tx, authKey, keySecret,
			networkInviteAcceptEvent(ctx, networkId, byJwt.UserId, AdminEventActionAuthKeyCreate, AdminEventTargetAuthKey, authKey.AuthKeyId))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_invite SET accept_key_count = accept_key_count + 1 WHERE invite_id = $1`, inviteId))
		answer.AuthKey = authKeyBearer(authKey.AuthKeyId, keySecret)
	})
	if answerErr != nil {
		return nil, answerErr
	}
	return answer, nil
}

// POST /network/member-invite at a clock and tier a test gives.
func Testing_CreateNetworkMemberInvite(args *CreateNetworkMemberInviteArgs, clientSession *session.ClientSession, now func() time.Time, tierOf func(ctx context.Context, networkId server.Id) NetworkTier) (*CreateNetworkMemberInviteResult, error) {
	return testingNetworkInvites(now, tierOf).create(args, clientSession)
}

// POST /network/member-invite-accept at a clock and tier a test gives.
func Testing_AcceptNetworkMemberInvite(args *AcceptNetworkMemberInviteArgs, clientSession *session.ClientSession, now func() time.Time, tierOf func(ctx context.Context, networkId server.Id) NetworkTier) (*AcceptNetworkMemberInviteResult, error) {
	return testingNetworkInvites(now, tierOf).accept(args, clientSession)
}

func testingNetworkInvites(now func() time.Time, tierOf func(ctx context.Context, networkId server.Id) NetworkTier) *networkInvites {
	invites := newNetworkInvites()
	invites.now, invites.tierOf = now, tierOf
	return invites
}

// The invite, its row held to the end of tx; nil for none.
func networkInviteForUpdateInTx(ctx context.Context, tx server.PgTx, inviteId server.Id) (invite *networkInviteRow) {
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id, token_sha256, email, role, expire_time, accept_user_id, accept_member_id, accept_key_count
			FROM network_invite
			WHERE invite_id = $1
			FOR UPDATE
		`,
		inviteId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			invite = &networkInviteRow{}
			var role string
			server.Raise(result.Scan(&invite.networkId, &invite.tokenSha256, &invite.email, &role, &invite.expireTime,
				&invite.acceptUserId, &invite.acceptMemberId, &invite.acceptKeyCount))
			invite.role = NetworkMemberRole(role)
		}
	})
	return
}

// Whether the membership an invite gave its person stands, and whether it still
// waits for a seat, read under a share lock as authKeyCreatorMemberLiveInTx's.
func invitedMemberStateInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, userId server.Id) (live bool, waiting bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT NOT pending, seat_wait_time IS NOT NULL
			FROM network_member
			WHERE network_id = $1 AND member_id = $2 AND user_id = $3
			FOR SHARE
		`,
		networkId,
		memberId,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&live, &waiting))
		}
	})
	return
}

// Makes the invited user a member, waiting where every paid seat is taken, and
// spends the invite, which keeps who accepted it and no longer their email;
// joined is false for a user who already holds a membership of the team.
func joinNetworkByInviteInTx(ctx context.Context, tx server.PgTx, inviteId server.Id, invite *networkInviteRow, userId server.Id, now time.Time) (memberId server.Id, waiting bool, joined bool) {
	email := invite.email
	// a person who waited already had the notice of their seat then
	waited := false
	var scimUserId *server.Id
	if GetNetworkMemberOfUserInTx(ctx, tx, invite.networkId, userId) == nil {
		// the person's id at the team's IdP, so that its active=false finds them
		// (§7.6); nil for a new one
		scimUserId = takeNetworkScimUserIdInTx(ctx, tx, invite.networkId, userId, email, now)
	}
	member, waiting, err := addJoiningTeamMemberInTx(ctx, tx, &AddNetworkMemberArgs{
		MemberId:  scimUserId,
		NetworkId: invite.networkId,
		UserId:    userId,
		Email:     &email,
		Role:      NetworkMemberRoleMember,
	}, invite.role, now)
	if errors.Is(err, ErrNetworkMemberExists) {
		// a person who came by the team's IdP and waits for an admin: the
		// invite is that admin's word. Or one who waits for a seat, and now in
		// this invite's role
		waited = true
		member, waiting = joinPendingNetworkMemberInTx(ctx, tx, invite, userId)
		if member == nil {
			return server.Id{}, false, false
		}
		keepNetworkMemberScimUserIdInTx(ctx, tx, invite.networkId, member.MemberId, userId, email, now)
	} else {
		server.Raise(err)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_invite
			SET email = '', accept_user_id = $2, accept_member_id = $3, accept_time = $4
			WHERE invite_id = $1
		`,
		inviteId,
		userId,
		member.MemberId,
		now,
	))
	endJoinedUserNetworkInvitesInTx(ctx, tx, invite.networkId, userId, email)
	AddAdminEventInTx(ctx, tx, networkInviteAcceptEvent(ctx, invite.networkId, userId, AdminEventActionMemberAdd, AdminEventTargetMember, member.MemberId))
	if waiting && !waited {
		addTeamSeatWaitNoticeInTx(ctx, tx, invite.networkId, member.MemberId, email, now)
	}
	return member.MemberId, waiting, true
}

// Makes the membership that a sign-in through the team's IdP left waiting for an
// admin (§7.6) the one the invite gives: it waits for nobody but its seat, which
// it holds, or waits for, since that sign-in, unless the invite's role takes
// none. One that waits for its seat alone keeps its place in the same way. Nil
// for any other membership of the user's, and for a suspended one, which an
// Owner or Admin brings back and no invite does.
func joinPendingNetworkMemberInTx(ctx context.Context, tx server.PgTx, invite *networkInviteRow, userId server.Id) (member *NetworkMember, waiting bool) {
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_member
			SET
				email = $3,
				invited_role = $4,
				pending = $5 AND seat_wait_time IS NOT NULL,
				seat_wait_time = CASE WHEN $5 THEN seat_wait_time ELSE NULL END,
				seat_wait_pending = false
			WHERE network_id = $1 AND user_id = $2 AND pending AND NOT `+networkMemberSuspendedSql()+`
			RETURNING member_id, pending
		`,
		invite.networkId,
		userId,
		invite.email,
		string(invite.role),
		NetworkMemberRoleTakesSeat(invite.role),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			member = &NetworkMember{NetworkId: invite.networkId, UserId: userId}
			server.Raise(result.Scan(&member.MemberId, &waiting))
		}
	})
	return
}

// The memberships a sign-in through the team's IdP made, that no admin has let
// in: an invited one is pending too while it waits for a paid seat, and only the
// first kind is pending beside that wait.
const networkMemberAwaitsAdminSql = `network_member.pending AND (network_member.seat_wait_time IS NULL OR network_member.seat_wait_pending)`

// An event of the team the user joins, which is not the network their
// credential names.
func networkInviteAcceptEvent(ctx context.Context, networkId server.Id, userId server.Id, action string, targetKind string, targetId server.Id) *AdminEvent {
	event := &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorUser,
		ActorId:    &userId,
		Action:     action,
		TargetKind: targetKind,
		TargetId:   &targetId,
		Result:     AdminEventResultOk,
	}
	if requestId, ok := session.RequestIdFromContext(ctx); ok {
		event.RequestId = &requestId
	}
	return event
}

// Deletes the invites that ended by now, spent or not, everywhere: an email
// nobody accepted under goes with its invite. A no-op without MG6.
func RemoveExpiredNetworkInvites(ctx context.Context, now time.Time) (removedCount int64) {
	if !server.SidecarMg6Linked() {
		return 0
	}
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite WHERE expire_time <= $1`, now.UTC()))
		removedCount = tag.RowsAffected()
	})
	return
}

// Whether one of the user's verified emails is email, already normalized: a
// verified email password sign-in, an SSO sign-in's email, or, for this team
// alone, the address its own IdP verified for them when they came by it and an
// admin has not let them in yet.
func networkInviteEmailOfUserInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, email string) bool {
	found := false
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_user_auth_password
				WHERE user_id = $1 AND auth_type = $2 AND verified AND lower(user_auth) = $3
				UNION ALL
				SELECT 1
				FROM network_user_auth_sso
				WHERE user_id = $1 AND lower(user_auth) = $3
				UNION ALL
				SELECT 1
				FROM network_member
				WHERE network_id = $4 AND user_id = $1 AND lower(email) = $3 AND `+networkMemberAwaitsAdminSql+`
			)
		`,
		userId,
		string(UserAuthTypeEmail),
		email,
		networkId,
	).Scan(&found))
	return found
}
