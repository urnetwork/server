package model

// The network authority notice (R-TEAM-12, §7.8's notices): a change to who may
// admit devices or sign people in to a network owes its Owners and Admins an
// email, so an owner notices a change they did not make:
//
//	delegation   a new Delegation landed in the network's log, whose key
//	             admits agents until it ends (TEAM-M2-16's effects)
//	admin_set    the AdminSet changed: its members' roles or its threshold
//	             (TEAM-M2-16's effects)
//	role_rights  what a team's own roles let somebody manage changed, or a
//	             member who held such a right was removed
//	member_suspended, member_restored  the access of a member of the AdminSet,
//	             or of one who held such a right, was ended until they are
//	             brought back, or they were (owner decision 1446)
//	removal_waits, owner_removal_waits  a team's IdP ended the membership of an
//	             Owner or Admin whose removal waits, and why
//	admin_end_owed, admins_short  an Owner or Admin is gone whose end is not
//	             signed, and one more who goes leaves too few to sign, or too few
//	             are left already
//	idp          a team gained an OIDC IdP, which signs members in
//	             (TEAM-M6-05), and idp_removed when an Owner took one away
//	domain       a team added a domain to verify, and domain_verified when it
//	             proved one, from when the domain's sign-ins route to the
//	             team's IdP (TEAM-M6-06)
//	audit_webhook  a team gained a webhook its admin events are sent to
//	             (TEAM-M6-09)
//	member_invite  a team invited a person to join it, whose first device an
//	             admin's device then admits (TEAM-M6-04)
//	oauth_client  a team gained a network OAuth client, whose credentials
//	             mint auth keys for CI (TEAM-M6-08)
//	scim_token   a team was issued a SCIM bearer, with which its IdP denies
//	             members at once and queues changes for admin devices (QD-828)
//
// The recipients are the sign-in email addresses of the network's Owners and
// Admins: in a personal network its owner's, the account security notices
// already go to; in a team each Owner's and Admin's member user's, since the
// team's owner of record never signs in (D-TEAM-2). Like the other notices it
// is owed under the notice's savepoint in the change's own transaction, so it
// never fails the change, and repeats within the coalescing window join one
// email. It names no key, delegation, member or IdP, only what kind of change
// it was and when.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The notice's template; the controller's template of the same name renders it.
const SecurityNetworkAuthorityTemplateName = "security_network_authority_changed"

// The notice label of the metric.
const SecurityNoticeNetworkAuthority = "network_authority"

// What changed.
const (
	SecurityNetworkAuthorityDelegation = "delegation"
	SecurityNetworkAuthorityAdminSet   = "admin_set"
	SecurityNetworkAuthorityRoleRights = "role_rights"
	SecurityNetworkAuthorityIdp        = "idp"
	// what an Owner changes of the team's IdPs (network_idp_change_model.go)
	SecurityNetworkAuthorityIdpSecret      = "idp_secret"
	SecurityNetworkAuthorityIdpRemoved     = "idp_removed"
	SecurityNetworkAuthorityIdpKeyMade     = "idp_key_made"
	SecurityNetworkAuthorityIdpKeyUsed     = "idp_key_used"
	SecurityNetworkAuthoritySsoRequired    = "sso_required"
	SecurityNetworkAuthoritySsoNotRequired = "sso_not_required"
	// members came in again whose access had ended with their IdP sign-in
	SecurityNetworkAuthorityMemberReadmit = "member_readmit"
	// an Owner signed in past the requirement, to repair the IdP
	// (network_team_repair_model.go)
	SecurityNetworkAuthorityIdpRepair = "idp_repair"
	// owner decision 1446: access that ended while the membership stays, and why
	// a removal waits
	SecurityNetworkAuthorityMemberSuspended   = "member_suspended"
	SecurityNetworkAuthorityMemberRestored    = "member_restored"
	SecurityNetworkAuthorityRemovalWaits      = "removal_waits"
	SecurityNetworkAuthorityOwnerRemovalWaits = "owner_removal_waits"
	SecurityNetworkAuthorityAdminEndOwed      = "admin_end_owed"
	SecurityNetworkAuthorityAdminsShort       = "admins_short"
	SecurityNetworkAuthorityDomain            = "domain"
	// the domain's TXT record was found
	SecurityNetworkAuthorityDomainVerified = "domain_verified"
	SecurityNetworkAuthorityAuditWebhook   = "audit_webhook"
	SecurityNetworkAuthorityMemberInvite   = "member_invite"
	// a team gained a network OAuth client, whose credentials mint auth keys
	// (TEAM-M6-08)
	SecurityNetworkAuthorityOauthClient = "oauth_client"
	// a team was issued a SCIM bearer, which replaced any earlier one (QD-828)
	SecurityNetworkAuthorityScimToken = "scim_token"
	// the record of the last domain that leads to the IdP a team requires was
	// not found, for the first time in its failing run (§7.6)
	SecurityNetworkAuthoritySsoDomainFailing = "sso_domain_failing"
	// the operator cleared the reauth_deadline of Owners of a team whose IdP is
	// gone and that did not require it (§7.6)
	SecurityNetworkAuthorityOwnerReauth = "owner_reauth"
)

// One change of a network's authority.
type SecurityNetworkAuthorityChange struct {
	ChangeTime time.Time `json:"change_time"`
	// one of SecurityNetworkAuthority*
	Action string `json:"action"`
	// one of SecurityNoticeVia*, or "" when unknown, as for a change the
	// network's log carried
	Via string `json:"via,omitempty"`
}

// The network authority notice: the changes it lists, oldest first.
type SecurityNetworkAuthorityNotice struct {
	Changes []*SecurityNetworkAuthorityChange `json:"changes"`
	// changes made between the listed ones and not listed
	MoreCount int `json:"more_count,omitempty"`
}

// Adds a change, keeping the latest change last when the list is full.
func (self *SecurityNetworkAuthorityNotice) add(change *SecurityNetworkAuthorityChange) {
	self.Changes, self.MoreCount = addSecurityNoticeChange(self.Changes, self.MoreCount, change)
}

// The sign-in email addresses of the network's Owners and Admins, read in tx:
// its owner's in a personal network; in a team each standing, not pending
// Owner's member user's first, then each such Admin's, up to the settings'
// TeamRecipientMemberMaxCount people (securityNoticeMemberRecipientsInTx,
// QD-1218).
func securityNoticeAuthorityRecipientsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) []string {
	if !securityNoticeTeamInTx(ctx, tx, networkId) {
		return securityNoticeRecipientsInTx(ctx, tx, networkId)
	}
	return securityNoticeMemberRecipientsInTx(ctx, tx, networkId, []NetworkMemberRole{
		NetworkMemberRoleOwner,
		NetworkMemberRoleAdmin,
	})
}

// Owes the network authority notice for a change the caller's transaction
// made or carried out, to the network's Owners and Admins. It never fails the
// change (guardSecurityNoticeInTx).
func oweSecurityNetworkAuthorityNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, change *SecurityNetworkAuthorityChange) {
	guardSecurityNoticeInTx(ctx, tx, SecurityNoticeNetworkAuthority, func() string {
		recipients := securityNoticeAuthorityRecipientsInTx(ctx, tx, networkId)
		return oweSecurityNoticeInTx(ctx, tx, networkId, recipients, SecurityNetworkAuthorityTemplateName, func(templateJson string) (string, error) {
			return applySecurityNoticeChanges(templateJson, (*SecurityNetworkAuthorityNotice).add, []*SecurityNetworkAuthorityChange{change})
		})
	})
}
