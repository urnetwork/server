package model

// What a team's Owner changes of its IdPs beside adding one
// (network_idp_model.go), for the apps' Identity provider page (DESIGN-UI TM8):
//
//	POST /network/idp-secret     a new client secret, sealed as the first one was.
//	                             An IdP's secrets expire, and with an old one
//	                             nobody signs in
//	POST /network/idp-remove     removes an IdP, and every identity linked to it
//	POST /network/sso-required   whether the team takes its IdP's sign-ins alone
//	                             (§7.6). On only for an Owner who signed in
//	                             through the IdP themselves within a
//	                             ReauthWindow: that shows it works, and that this
//	                             Owner gets in by it
//	POST /network/member-readmit lets members in again whose access ended because
//	                             they did not sign in through an IdP that is gone
//
// used      a team may hold several IdPs. Its sign-ins go to one, the first it
//           added, which every answer names (networkIdpUsedSql); once that is
//           removed, to the next
//
// deadline  a member's reauth_deadline ends their access a window after their
//           newest IdP sign-in. Whose identities were all the removed IdP's can
//           renew it no more, so one that is still ahead goes with the IdP. One
//           that has passed stays: nobody comes back because an IdP went. The
//           removal answers who they are, and an Owner or Admin lets those they
//           choose in again, each an admin event. The Owner who removes the IdP
//           is asked nothing more, since a team whose Owners are all past their
//           deadline would have nobody to do it
//
// last      a team with no IdP cannot require one, so the last one's removal ends
//           the requirement too, and says so
//
// command   an Owner makes each of the first three in a terminal too (`ur admin
//           idp`), by a one-command admin token with the all scope. Its use is
//           spent in the change's transaction, and a replay answers what the
//           first use did. A new secret's command commits to the secret, which
//           comes in the request's header, as an added IdP's does
//
// Every change is an admin event, and owes the team's Owners and Admins the
// network authority notice. The first three are the Owner's, and an Owner whom
// the requirement keeps out has them alone (network_team_repair_model.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/idp-secret", func(body []byte) error {
		args := &NetworkIdpSecretArgs{}
		if !adminCommandBodyNames(body, args, "idp_id", "client_secret_commitment") || args.IdpId == (server.Id{}) ||
			!sidecar.IsAdminCommandSecretCommitment(args.ClientSecretCommitment) {
			return errors.New("A new secret's command names idp_id and client_secret_commitment alone. The secret follows once the person agreed.")
		}
		return nil
	})
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/idp-remove", func(body []byte) error {
		args := &NetworkIdpRemoveArgs{}
		if !adminCommandBodyNames(body, args, "idp_id") || args.IdpId == (server.Id{}) {
			return errors.New("A removal's command names idp_id alone.")
		}
		return nil
	})
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/sso-required", func(body []byte) error {
		if !adminCommandBodyNames(body, &NetworkSsoRequiredArgs{}, "required") {
			return errors.New("This command names required alone, true or false.")
		}
		return nil
	})
}

// Whether a command's body is an object with exactly these members, none of
// them null, that reads into args. encoding/json takes a member's name in any
// case and leaves out a missing one, and the consent page shows the body as it
// is: what the person read is what runs.
func adminCommandBodyNames(body []byte, args any, names ...string) bool {
	members := map[string]json.RawMessage{}
	if json.Unmarshal(body, &members) != nil || len(members) != len(names) {
		return false
	}
	for _, name := range names {
		if value, found := members[name]; !found || string(value) == "null" {
			return false
		}
	}
	return json.Unmarshal(body, args) == nil
}

// The IdP a team's sign-ins go to: the first it added that it still holds.
// networkIdSql is a SQL expression of the team's id.
func networkIdpUsedSql(networkIdSql string) string {
	return `(
		SELECT used_idp.idp_id
		FROM network_idp used_idp
		WHERE used_idp.network_id = ` + networkIdSql + `
		ORDER BY used_idp.idp_id
		LIMIT 1
	)`
}

// The admin events of these changes.
const (
	AdminEventActionIdpSecret       = "idp.secret"
	AdminEventActionIdpRemove       = "idp.remove"
	AdminEventActionSsoRequiredOn   = "sso_required.on"
	AdminEventActionSsoRequiredOff  = "sso_required.off"
	AdminEventActionMemberReadmit   = "member.readmit"
	networkIdpMemberReadmitMaxCount = 1000
)

const (
	networkIdpChangeRefusedMessage  = "Only the team's Owners may change its IdPs."
	networkIdpReadmitRefusedMessage = "Only the team's Owners and Admins may let members in again."
	networkIdpGoneMessage           = "The team has no such IdP."
	networkIdpOwnSignInMessage      = "Sign in through your team's IdP yourself first. Then you can require it."
	networkIdpNoneMessage           = "Connect an IdP first."
)

type NetworkIdpChangeError struct {
	// a NetworkIdpError* value that an app words itself, or none
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type NetworkIdpSecretArgs struct {
	IdpId server.Id `json:"idp_id"`
	// sealed at once and never answered back
	ClientSecret string `json:"client_secret,omitempty"`
	// an admin token's command alone: what the secret in its header must match
	ClientSecretCommitment string `json:"client_secret_commitment,omitempty"`
	// the request's sidecar.AdminCommandSecretHeader
	HeaderSecret string `json:"-"`
}

// The secret the caller gives (networkIdpSecretOf).
func (self *NetworkIdpSecretArgs) secret(adminCommand *session.AdminCommandUse) (string, bool) {
	return networkIdpSecretOf(adminCommand, self.ClientSecret, self.ClientSecretCommitment, self.HeaderSecret)
}

// Never the secret.
func (self *NetworkIdpSecretArgs) String() string {
	return "NetworkIdpSecretArgs{" + self.IdpId.String() + "}"
}

// As String, for %#v.
func (self *NetworkIdpSecretArgs) GoString() string {
	return self.String()
}

type NetworkIdpRemoveArgs struct {
	IdpId server.Id `json:"idp_id"`
}

type NetworkSsoRequiredArgs struct {
	Required bool `json:"required"`
}

// Why a change was refused, for an app's own words (NetworkIdpChangeError.Code).
const (
	NetworkIdpErrorProviderGone = "provider_gone"
	NetworkIdpErrorOwnSignIn    = "own_sign_in_first"
	NetworkIdpErrorNoProvider   = "no_provider"
)

var networkIdpErrorCodes = map[string]string{
	networkIdpGoneMessage:      NetworkIdpErrorProviderGone,
	networkIdpOwnSignInMessage: NetworkIdpErrorOwnSignIn,
	networkIdpNoneMessage:      NetworkIdpErrorNoProvider,
}

// The team's IdPs after a change.
type NetworkIdpChangeResult struct {
	Idp *NetworkTeamIdpState `json:"idp,omitempty"`
	// after a removal, the members whose access ended before it and who can't
	// renew it now
	LateMembers []*NetworkIdpLateMember `json:"late_members,omitempty"`
	// late members follow the last one listed
	MoreLateMembers bool                   `json:"more_late_members,omitempty"`
	Error           *NetworkIdpChangeError `json:"error,omitempty"`
}

// A member whose access ended with their newest IdP sign-in's window.
type NetworkIdpLateMember struct {
	MemberId server.Id         `json:"member_id"`
	Email    *string           `json:"email,omitempty"`
	Role     NetworkMemberRole `json:"role"`
	// when their access ended
	ReauthDeadline time.Time `json:"reauth_deadline"`
}

type NetworkMemberReadmitArgs struct {
	MemberIds []server.Id `json:"member_ids"`
}

type NetworkMemberReadmitResult struct {
	// whom this let in again; a member who was not kept out, or signs in through
	// an IdP that the team has, is left as they are
	MemberIds []server.Id            `json:"member_ids"`
	Error     *NetworkIdpChangeError `json:"error,omitempty"`
}

// A change's caller: the session of a full sign-in, or an Owner's repair
// (network_team_repair_model.go).
type networkIdpChange struct {
	ctx       context.Context
	networkId server.Id
	userId    server.Id
	now       time.Time
	// the admin event of an action by the caller
	event func(action string, targetKind string, targetId *server.Id) *AdminEvent
}

func newNetworkIdpChange(clientSession *session.ClientSession) *networkIdpChange {
	return &networkIdpChange{
		ctx:       clientSession.Ctx,
		networkId: clientSession.ByJwt.NetworkId,
		userId:    clientSession.ByJwt.UserId,
		now:       server.NowUtc(),
		event: func(action string, targetKind string, targetId *server.Id) *AdminEvent {
			return NewSessionAdminEvent(clientSession, action, targetKind, targetId)
		},
	}
}

func (self *networkIdpChange) record(tx server.PgTx, action string, targetId *server.Id, notice string) {
	targetKind := AdminEventTargetIdp
	if targetId == nil {
		targetKind, targetId = AdminEventTargetNetwork, &self.networkId
	}
	AddAdminEventInTx(self.ctx, tx, self.event(action, targetKind, targetId))
	oweSecurityNetworkAuthorityNoticeInTx(self.ctx, tx, self.networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: self.now,
		Action:     notice,
		Via:        securityNoticeVia(self.ctx),
	})
}

// Holds the team's IdPs and its requirement still to the end of tx, so two
// changes come one after the other; false for no team.
func (self *networkIdpChange) lockTeamInTx(tx server.PgTx) (team bool, ssoRequired bool) {
	result, err := tx.Query(self.ctx, `SELECT sso_required FROM network_team WHERE network_id = $1 FOR UPDATE`, self.networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			team = true
			server.Raise(result.Scan(&ssoRequired))
		}
	})
	return
}

// The new secret, sealed for the IdP, or why it can't be. The IdP is read
// before, so a wrong one costs no seal.
func sealNetworkIdpNewSecret(ctx context.Context, networkId server.Id, idpId server.Id, clientSecret string) (sealed []byte, refusal string, err error) {
	idp := GetNetworkIdp(ctx, idpId)
	switch {
	case idp == nil || idp.NetworkId != networkId:
		return nil, networkIdpGoneMessage, nil
	case idp.ClientAuth != NetworkIdpClientAuthClientSecret:
		return nil, "This IdP takes no client secret.", nil
	case clientSecret == "":
		return nil, "The new secret is missing.", nil
	}
	key := networkIdpSecretKey()
	if key == nil {
		return nil, "Client secrets are not available yet.", nil
	}
	sealed, err = sealNetworkIdpSecret(key, idp.IdpId, clientSecret)
	return
}

func (self *networkIdpChange) secretInTx(tx server.PgTx, idpId server.Id, sealed []byte) (refusal string) {
	tag := server.RaisePgResult(tx.Exec(
		self.ctx,
		`UPDATE network_idp SET client_secret_ciphertext = $3 WHERE network_id = $1 AND idp_id = $2`,
		self.networkId,
		idpId,
		sealed,
	))
	if tag.RowsAffected() != 1 {
		return networkIdpGoneMessage
	}
	self.record(tx, AdminEventActionIdpSecret, &idpId, SecurityNetworkAuthorityIdpSecret)
	return ""
}

func (self *networkIdpChange) removeInTx(tx server.PgTx, idpId server.Id, ssoRequired bool) (refusal string) {
	// first of all, as a sign-in through it holds it before a member's row
	held := false
	result, err := tx.Query(self.ctx, `SELECT 1 FROM network_idp WHERE network_id = $1 AND idp_id = $2 FOR UPDATE`, self.networkId, idpId)
	server.WithPgResult(result, err, func() {
		held = result.Next()
	})
	if !held {
		return networkIdpGoneMessage
	}
	// whose identities are all this IdP's, read before they go
	renewsNoMore := []server.Id{}
	result, err = tx.Query(
		self.ctx,
		`
			SELECT network_member.member_id
			FROM network_member
			WHERE
				network_member.network_id = $1 AND
				network_member.reauth_deadline IS NOT NULL AND
				(network_member.user_id = $3 OR $4 < network_member.reauth_deadline) AND
				NOT EXISTS (
					SELECT 1
					FROM network_idp_identity
					INNER JOIN network_idp ON network_idp.idp_id = network_idp_identity.idp_id
					WHERE
						network_idp_identity.user_id = network_member.user_id AND
						network_idp.network_id = $1 AND
						network_idp.idp_id <> $2
				)
			ORDER BY network_member.member_id
			FOR UPDATE OF network_member
		`,
		self.networkId,
		idpId,
		self.userId,
		self.now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			server.Raise(result.Scan(&memberId))
			renewsNoMore = append(renewsNoMore, memberId)
		}
	})
	server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_idp WHERE network_id = $1 AND idp_id = $2`, self.networkId, idpId))
	server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_idp_identity WHERE idp_id = $1`, idpId))
	server.RaisePgResult(tx.Exec(
		self.ctx,
		`UPDATE network_member SET reauth_deadline = NULL WHERE network_id = $1 AND member_id = ANY($2)`,
		self.networkId,
		renewsNoMore,
	))
	self.record(tx, AdminEventActionIdpRemove, &idpId, SecurityNetworkAuthorityIdpRemoved)
	if ssoRequired {
		server.Raise(tx.QueryRow(self.ctx, `SELECT EXISTS (SELECT 1 FROM network_idp WHERE network_id = $1)`, self.networkId).Scan(&held))
		if !held {
			self.setSsoRequiredInTx(tx, false)
		}
	}
	return ""
}

func (self *networkIdpChange) setSsoRequiredInTx(tx server.PgTx, required bool) {
	server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_team SET sso_required = $2 WHERE network_id = $1`, self.networkId, required))
	if required {
		self.record(tx, AdminEventActionSsoRequiredOn, nil, SecurityNetworkAuthoritySsoRequired)
	} else {
		self.record(tx, AdminEventActionSsoRequiredOff, nil, SecurityNetworkAuthoritySsoNotRequired)
	}
}

// Lifts the caller's own window where it has ended, for an Owner whose repair
// ended the requirement while no other Owner can sign in (the caller of this has
// asked that in tx). It is a member let in again, in the log and to the others.
func (self *networkIdpChange) readmitOwnerInTx(tx server.PgTx, memberId server.Id) {
	tag := server.RaisePgResult(tx.Exec(
		self.ctx,
		`
			UPDATE network_member
			SET reauth_deadline = NULL
			WHERE
				network_id = $1 AND
				member_id = $2 AND
				user_id = $3 AND
				role = $4 AND
				NOT pending AND
				reauth_deadline <= $5
		`,
		self.networkId,
		memberId,
		self.userId,
		string(NetworkMemberRoleOwner),
		self.now,
	))
	if tag.RowsAffected() != 1 {
		return
	}
	AddAdminEventInTx(self.ctx, tx, self.event(AdminEventActionMemberReadmit, AdminEventTargetMember, &memberId))
	oweSecurityNetworkAuthorityNoticeInTx(self.ctx, tx, self.networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: self.now,
		Action:     SecurityNetworkAuthorityMemberReadmit,
		Via:        securityNoticeVia(self.ctx),
	})
}

// Whether the caller signed in through the IdP the team uses within a window:
// their identity there is linked, and their access runs from such a sign-in.
func (self *networkIdpChange) signedInThroughUsedIdpInTx(tx server.PgTx) (signedIn bool) {
	server.Raise(tx.QueryRow(
		self.ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_member
				INNER JOIN network_idp_identity ON network_idp_identity.user_id = network_member.user_id
				WHERE
					network_member.network_id = $1 AND
					network_member.user_id = $2 AND
					$3 < network_member.reauth_deadline AND
					network_idp_identity.idp_id = `+networkIdpUsedSql("$1")+`
			)
		`,
		self.networkId,
		self.userId,
		self.now,
	).Scan(&signedIn))
	return
}

// The team's IdPs and whether it requires one, as its Identity provider page
// shows them. Never a secret, sealed or not.
func networkTeamIdpStateInTx(ctx context.Context, tx server.PgTx, networkId server.Id, ssoRequired bool, readLimit int) *NetworkTeamIdpState {
	readLimit = max(readLimit, 1)
	idp := &NetworkTeamIdpState{
		SsoRequired: ssoRequired,
		Providers:   []*NetworkTeamIdpProvider{},
		// a part of a day is told as the whole one
		AccessDays: int((DefaultNetworkIdpSettings().ReauthWindow + 24*time.Hour - 1) / (24 * time.Hour)),
	}
	rows, err := tx.Query(
		ctx,
		`
			SELECT idp_id, issuer, client_id, client_auth, idp_id = `+networkIdpUsedSql("$1")+`
			FROM network_idp
			WHERE network_id = $1
			ORDER BY idp_id
			LIMIT $2
		`,
		networkId,
		readLimit+1,
	)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			provider := &NetworkTeamIdpProvider{}
			server.Raise(rows.Scan(&provider.IdpId, &provider.Issuer, &provider.ClientId, &provider.ClientAuth, &provider.Used))
			if readLimit <= len(idp.Providers) {
				idp.More = true
				continue
			}
			idp.Providers = append(idp.Providers, provider)
		}
	})
	idp.Connected = 0 < len(idp.Providers)
	idp.readKeysInTx(ctx, tx, networkId, server.NowUtc())
	return idp
}

// The members whose access ended by now with a window that no IdP of the team
// renews, in the order it ended.
const networkIdpLateMemberSql = `
	network_member.network_id = $1 AND
	NOT network_member.pending AND
	network_member.reauth_deadline <= $2 AND
	NOT EXISTS (
		SELECT 1
		FROM network_idp_identity
		INNER JOIN network_idp ON network_idp.idp_id = network_idp_identity.idp_id
		WHERE network_idp_identity.user_id = network_member.user_id AND network_idp.network_id = $1
	)`

func (self *networkIdpChange) lateMembersInTx(tx server.PgTx, limit int) (lateMembers []*NetworkIdpLateMember, more bool) {
	result, err := tx.Query(
		self.ctx,
		`
			SELECT member_id, email, role, reauth_deadline
			FROM network_member
			WHERE `+networkIdpLateMemberSql+`
			ORDER BY reauth_deadline, member_id
			LIMIT $3
		`,
		self.networkId,
		self.now,
		limit+1,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			late := &NetworkIdpLateMember{}
			server.Raise(result.Scan(&late.MemberId, &late.Email, &late.Role, &late.ReauthDeadline))
			if limit <= len(lateMembers) {
				more = true
				continue
			}
			lateMembers = append(lateMembers, late)
		}
	})
	return
}

// Whether the session's caller holds the permission in the team and is in it now:
// their access may have ended since their request was let in.
func (self *networkIdpChange) callerPermitsInTx(tx server.PgTx, clientSession *session.ClientSession, permission RolePermission) bool {
	if !teamCallerPermitsWithQuery(self.ctx, tx, clientSession, permission) {
		return false
	}
	caller := getNetworkMemberOfUserWithQuery(self.ctx, tx, self.networkId, self.userId)
	return caller != nil && (caller.ReauthDeadline == nil || self.now.Before(*caller.ReauthDeadline))
}

// Whether another Owner of the team can sign in to it in full now: one whose
// window through an IdP is still ahead, or who has none where the team requires
// no IdP, and who stands. Their rows stay to the end of tx.
func (self *networkIdpChange) otherOwnerInTx(tx server.PgTx, ssoRequired bool, stands func(memberId server.Id) bool) (other bool) {
	result, err := tx.Query(
		self.ctx,
		`
			SELECT member_id
			FROM network_member
			WHERE
				network_id = $1 AND
				user_id <> $2 AND
				role = $3 AND
				NOT pending AND
				($4 < reauth_deadline OR reauth_deadline IS NULL AND NOT $5)
			ORDER BY member_id
			FOR SHARE
		`,
		self.networkId,
		self.userId,
		string(NetworkMemberRoleOwner),
		self.now,
		ssoRequired,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			server.Raise(result.Scan(&memberId))
			other = other || stands(memberId)
		}
	})
	return
}

// Runs one change of a full sign-in, or of a command the Owner agreed to: the
// team's tier, then in one transaction the caller's Owner membership, the team's
// lock and the change, whose refusal changes nothing. A command's use is spent
// on the answer, a refusal too, and a refused caller spends none.
func changeNetworkIdp(clientSession *session.ClientSession, change func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) (refusal string)) (*NetworkIdpChangeResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonOrAdminCommand(clientSession); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	if err := networkIdpRequireTeamTier(ctx, clientSession.ByJwt.NetworkId); err != nil {
		return nil, err
	}
	self := newNetworkIdpChange(clientSession)
	adminCommand := clientSession.AdminCommand
	var result *NetworkIdpChangeResult
	refused := false
	server.Tx(ctx, func(tx server.PgTx) {
		refused, result = false, &NetworkIdpChangeResult{}
		if !self.callerPermitsInTx(tx, clientSession, RolePermissionOwner) {
			refused = true
			return
		}
		team, ssoRequired := self.lockTeamInTx(tx)
		if !team {
			refused = true
			return
		}
		if adminCommand != nil {
			replayed := &NetworkIdpChangeResult{}
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, self.now, replayed)
			server.Raise(err)
			if replay {
				// the first use's answer, and nothing runs
				result = replayed
				return
			}
		}
		if refusal := change(self, tx, ssoRequired, result); refusal != "" {
			result = &NetworkIdpChangeResult{Error: &NetworkIdpChangeError{Code: networkIdpErrorCodes[refusal], Message: refusal}}
		} else {
			_, ssoRequired = self.lockTeamInTx(tx)
			result.Idp = networkTeamIdpStateInTx(ctx, tx, self.networkId, ssoRequired, DefaultNetworkTeamSettingsReadSettings().IdpReadLimit)
		}
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, result))
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkIdpChangeRefusedMessage)
	}
	return result, nil
}

// POST /network/idp-secret (the file header).
func SetNetworkIdpSecret(args *NetworkIdpSecretArgs, clientSession *session.ClientSession) (*NetworkIdpChangeResult, error) {
	if !server.SidecarMg6Linked() || clientSession.ByJwt == nil {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonOrAdminCommand(clientSession); err != nil {
		return nil, err
	}
	clientSecret, ok := args.secret(clientSession.AdminCommand)
	if !ok {
		// nothing ran, so nothing is spent
		return &NetworkIdpChangeResult{Error: &NetworkIdpChangeError{Message: networkIdpSecretNotAgreedMessage}}, nil
	}
	sealed, refusal, err := sealNetworkIdpNewSecret(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.IdpId, clientSecret)
	if err != nil {
		return nil, err
	}
	return changeNetworkIdp(clientSession, func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) string {
		if refusal != "" {
			return refusal
		}
		return self.secretInTx(tx, args.IdpId, sealed)
	})
}

// POST /network/idp-remove (the file header).
func RemoveNetworkIdp(args *NetworkIdpRemoveArgs, clientSession *session.ClientSession) (*NetworkIdpChangeResult, error) {
	return changeNetworkIdp(clientSession, func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) string {
		if refusal := self.removeInTx(tx, args.IdpId, ssoRequired); refusal != "" {
			return refusal
		}
		result.LateMembers, result.MoreLateMembers = self.lateMembersInTx(tx, networkIdpMemberReadmitMaxCount)
		return ""
	})
}

// POST /network/sso-required (the file header).
func SetNetworkSsoRequired(args *NetworkSsoRequiredArgs, clientSession *session.ClientSession) (*NetworkIdpChangeResult, error) {
	return changeNetworkIdp(clientSession, func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) string {
		if args.Required == ssoRequired {
			return ""
		}
		if args.Required {
			if !networkTeamIdpStateInTx(self.ctx, tx, self.networkId, ssoRequired, 1).Connected {
				return networkIdpNoneMessage
			}
			if !self.signedInThroughUsedIdpInTx(tx) {
				return networkIdpOwnSignInMessage
			}
		}
		self.setSsoRequiredInTx(tx, args.Required)
		return ""
	})
}

// POST /network/member-readmit (the file header): an Owner's or an Admin's, who
// lets in again only whom they could invite.
func ReadmitNetworkMembers(args *NetworkMemberReadmitArgs, clientSession *session.ClientSession) (*NetworkMemberReadmitResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	if len(args.MemberIds) == 0 || networkIdpMemberReadmitMaxCount < len(args.MemberIds) {
		return nil, fmt.Errorf("%d Name between 1 and %d members.", http.StatusBadRequest, networkIdpMemberReadmitMaxCount)
	}
	ctx := clientSession.Ctx
	if err := networkIdpRequireTeamTier(ctx, clientSession.ByJwt.NetworkId); err != nil {
		return nil, err
	}
	self := newNetworkIdpChange(clientSession)
	var result *NetworkMemberReadmitResult
	refused := false
	server.Tx(ctx, func(tx server.PgTx) {
		refused, result = false, &NetworkMemberReadmitResult{MemberIds: []server.Id{}}
		if !self.callerPermitsInTx(tx, clientSession, RolePermissionMembers) {
			refused = true
			return
		}
		if team, _ := self.lockTeamInTx(tx); !team {
			refused = true
			return
		}
		caller := getNetworkMemberOfUserWithQuery(ctx, tx, self.networkId, self.userId)
		roles := []string{}
		for role := range networkMemberRoleBridgeRoles {
			if caller.Access().InvitesAs(role) {
				roles = append(roles, string(role))
			}
		}
		rows, err := tx.Query(
			ctx,
			`
				UPDATE network_member
				SET reauth_deadline = NULL
				WHERE `+networkIdpLateMemberSql+` AND network_member.member_id = ANY($3) AND network_member.role = ANY($4)
				RETURNING member_id
			`,
			self.networkId,
			self.now,
			args.MemberIds,
			roles,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var memberId server.Id
				server.Raise(rows.Scan(&memberId))
				result.MemberIds = append(result.MemberIds, memberId)
			}
		})
		for _, memberId := range result.MemberIds {
			AddAdminEventInTx(ctx, tx, self.event(AdminEventActionMemberReadmit, AdminEventTargetMember, &memberId))
		}
		if 0 < len(result.MemberIds) {
			oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, self.networkId, &SecurityNetworkAuthorityChange{
				ChangeTime: self.now,
				Action:     SecurityNetworkAuthorityMemberReadmit,
				Via:        securityNoticeVia(ctx),
			})
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkIdpReadmitRefusedMessage)
	}
	return result, nil
}

// Whether the team still holds the IdP, whose row then stays to the end of tx:
// a sign-in through it is over before a removal, or meets one.
func HoldNetworkIdpInTx(ctx context.Context, tx server.PgTx, networkId server.Id, idpId server.Id) (held bool) {
	result, err := tx.Query(ctx, `SELECT 1 FROM network_idp WHERE network_id = $1 AND idp_id = $2 FOR SHARE`, networkId, idpId)
	server.WithPgResult(result, err, func() {
		held = result.Next()
	})
	return
}

// Refused: the sign-in's IdP is no longer the team's.
var ErrNetworkSsoProviderGone = errors.New("The team no longer uses this IdP.")
