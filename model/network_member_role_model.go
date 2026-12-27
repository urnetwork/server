package model

// §7.5's roles at the server (R-TEAM-2, D-TEAM-3, I-6; TEAM-M6-03): what each
// of the seven roles may do on the routes that administer a network, as
// permissions api's route table names (api/route_permission.go).
//
//	Owner          all, including deletion, the IdP and the admin set
//	Admin          members, roles, admissions; policy, tags, groups, DNS, edge,
//	               versioning rules; keys, OAuth clients; read
//	Network admin  policy, tags, groups, DNS, edge, versioning rules; keys for
//	               owned tags; read
//	IT admin       admissions; untagged keys; read
//	Billing admin  billing, payouts; read
//	Auditor        read (settings, clients, audit)
//	Member         own devices
//
// Every role holds RolePermissionAccount, the person's own account: its
// sign-ins, email, seed phrases and auth codes, which the account routes change
// for the caller's own user, a member's in a team as an owner's in a personal
// network (QD-1716), so a first Owner whose network converted into a team, and
// who holds no personal network, still keeps its account. None changes the
// team's owner of record, whose account is synthetic and never signs in
// (D-TEAM-2), so no credential names it on these routes. A personal network's
// owner carries no member_id and passes every permission.
//
// Every role holds RolePermissionOwnDevices, the Member's "own devices": every
// member is a person whose devices enroll from an auth key its own credential
// makes, its first one from its invite (§7.5) whatever role the invite names.
// The three auth key routes ask it, and the auth key model narrows a caller
// whose role, cut by its scopes, lacks RolePermissionKeys
// (network_auth_key_model.go's authKeyReachOf): it creates a key for its own
// devices, untagged and not pre-approved, so the device it enrolls is the
// caller's own, and it lists and revokes only the keys it created. Untagged
// keys (IT admin) are such keys. Keys for owned tags (Network admin) are
// RolePermissionOwnedTagKeys: beside a key for its own devices, a tagged key,
// pre-approved or not, whose every tag the network's tagOwners name the
// caller's member an owner of at the newest verified state of its log, which
// the model reads at the key's creation and again at each enrollment
// (network_client_owner_model.go).
//
// Roles are signed in the config repo, AdminSet for the first four and
// MemberAdmit for the rest, and network_member mirrors them from verified log
// entries only (config_log_effects.go's mirrorConfigMemberAccessesInTx), never
// from a request; the one role a request sets is the first Owner, which
// team-create writes before the team's config repo exists.
//
// A team's own roles add to a member's role (sidecar.MemberRights): the Owners
// and Admins sign in the config repo which of six management rights an own role
// has and who holds it, and network_member.rights mirrors what they give the
// member, in the same step as the role. A right opens at most what a built-in
// role already does (memberRightPermissions). Nothing else gives one: no
// policy, group, tag, directory or scope. What a member may do is
// NetworkMemberAccess's to say, never the role's alone.
//
// A credential's scopes cut this further (§7.8): an API key's and an admin
// token's reach is their scopes ∩ their creator's role and rights.

import (
	"context"
	"slices"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// What a network administration route asks of its caller's role and rights.
type RolePermission string

const (
	// the person's own account, which every role holds (QD-1716)
	RolePermissionAccount RolePermission = "account"
	// deletion, the IdP and the admin set: the Owner's alone
	RolePermissionOwner RolePermission = "owner"
	// members' roles, SCIM and the team's settings
	RolePermissionMembers RolePermission = "members"
	// listing the members, inviting a person as a Member and removing one who
	// manages nothing; every role holding RolePermissionMembers holds it too,
	// for any role and any member its own checks allow
	RolePermissionPeople RolePermission = "people"
	// the network's own settings: its name, its emoji, its visibility, its
	// referrer
	RolePermissionAdmin RolePermission = "admin"
	// admissions: the network's clients, devices and proxies
	RolePermissionDevices RolePermission = "devices"
	// policy, tags, groups, DNS, edge and versioning rules, and network-wide
	// blocks
	RolePermissionPolicy RolePermission = "policy"
	// auth keys, API keys and OAuth clients
	RolePermissionKeys RolePermission = "keys"
	// a tagged auth key, pre-approved or not, for tags the caller's member
	// owns under the network's tagOwners (§7.5's Network admin: keys for owned
	// tags); every role holding RolePermissionKeys holds it too
	RolePermissionOwnedTagKeys RolePermission = "owned_tag_keys"
	// an auth key for the caller's own devices: untagged and not pre-approved,
	// so the device it enrolls is the caller's (§7.5's Member: own devices),
	// and the keys the caller created, to list and revoke; every role holds it
	RolePermissionOwnDevices RolePermission = "own_devices"
	// billing, payouts and wallets
	RolePermissionBilling RolePermission = "billing"
	// whether the team pays for its members at other networks' sites: those who manage the team and the one who manages
	// its billing (owner decision 1145)
	RolePermissionTeamCharges RolePermission = "team_charges"
	// reading settings, clients and audit
	RolePermissionRead RolePermission = "read"
	// the caller's own credential and account preferences
	RolePermissionSelf RolePermission = "self"
)

// Every permission, for the tables' tests.
var RolePermissions = []RolePermission{
	RolePermissionAccount,
	RolePermissionOwner,
	RolePermissionMembers,
	RolePermissionPeople,
	RolePermissionAdmin,
	RolePermissionDevices,
	RolePermissionPolicy,
	RolePermissionKeys,
	RolePermissionOwnedTagKeys,
	RolePermissionOwnDevices,
	RolePermissionBilling,
	RolePermissionTeamCharges,
	RolePermissionRead,
	RolePermissionSelf,
}

// §7.5's table as permissions.
var networkMemberRolePermissions = map[NetworkMemberRole]map[RolePermission]bool{
	NetworkMemberRoleOwner: {
		RolePermissionOwner:        true,
		RolePermissionMembers:      true,
		RolePermissionPeople:       true,
		RolePermissionAdmin:        true,
		RolePermissionDevices:      true,
		RolePermissionPolicy:       true,
		RolePermissionKeys:         true,
		RolePermissionOwnedTagKeys: true,
		RolePermissionOwnDevices:   true,
		RolePermissionBilling:      true,
		RolePermissionTeamCharges:  true,
		RolePermissionRead:         true,
		RolePermissionSelf:         true,
		RolePermissionAccount:      true,
	},
	NetworkMemberRoleAdmin: {
		RolePermissionMembers:      true,
		RolePermissionPeople:       true,
		RolePermissionAdmin:        true,
		RolePermissionDevices:      true,
		RolePermissionPolicy:       true,
		RolePermissionKeys:         true,
		RolePermissionOwnedTagKeys: true,
		RolePermissionOwnDevices:   true,
		RolePermissionTeamCharges:  true,
		RolePermissionRead:         true,
		RolePermissionSelf:         true,
		RolePermissionAccount:      true,
	},
	NetworkMemberRoleNetworkAdmin: {
		RolePermissionPolicy:       true,
		RolePermissionOwnedTagKeys: true,
		RolePermissionOwnDevices:   true,
		RolePermissionRead:         true,
		RolePermissionSelf:         true,
		RolePermissionAccount:      true,
	},
	NetworkMemberRoleItAdmin: {
		RolePermissionDevices:    true,
		RolePermissionOwnDevices: true,
		RolePermissionRead:       true,
		RolePermissionSelf:       true,
		RolePermissionAccount:    true,
	},
	NetworkMemberRoleBillingAdmin: {
		RolePermissionBilling:     true,
		RolePermissionOwnDevices:  true,
		RolePermissionTeamCharges: true,
		RolePermissionRead:        true,
		RolePermissionSelf:        true,
		RolePermissionAccount:     true,
	},
	NetworkMemberRoleAuditor: {
		RolePermissionOwnDevices: true,
		RolePermissionRead:       true,
		RolePermissionSelf:       true,
		RolePermissionAccount:    true,
	},
	NetworkMemberRoleMember: {
		RolePermissionOwnDevices: true,
		RolePermissionSelf:       true,
		RolePermissionAccount:    true,
	},
}

// Whether the built-in role alone holds the permission. A role this build does
// not know holds none. What a member may do also counts the rights their team's
// own roles give them: ask NetworkMemberAccess.Permits of a member.
func (self NetworkMemberRole) BuiltInPermits(permission RolePermission) bool {
	return networkMemberRolePermissions[self][permission]
}

// What each right of an own role opens at api's routes.
var memberRightPermissions = map[sidecar.MemberRights][]RolePermission{
	sidecar.MemberRightRead:    {RolePermissionRead},
	sidecar.MemberRightPolicy:  {RolePermissionPolicy, RolePermissionOwnedTagKeys},
	sidecar.MemberRightDevices: {RolePermissionDevices},
	sidecar.MemberRightPeople:  {RolePermissionPeople},
	sidecar.MemberRightKeys:    {RolePermissionKeys, RolePermissionOwnedTagKeys},
	sidecar.MemberRightBilling: {RolePermissionBilling, RolePermissionTeamCharges},
}

// What a member may do in their team: their built-in role, and the rights that
// the team's own roles give them. The zero value may do nothing.
type NetworkMemberAccess struct {
	Role NetworkMemberRole
	// network_member.rights as stored, without what the role gives by itself
	Rights sidecar.MemberRights
}

// Whether the member's role or rights hold the permission. Rights this build
// can't read open nothing.
func (self NetworkMemberAccess) Permits(permission RolePermission) bool {
	if self.Role.BuiltInPermits(permission) {
		return true
	}
	if !self.Role.Valid() {
		return false
	}
	rights := self.readableRights()
	for right, permissions := range memberRightPermissions {
		if rights.Has(right) && slices.Contains(permissions, permission) {
			return true
		}
	}
	return false
}

// The rights as far as this build reads them: none where one of them is unknown
// here or read is missing beside another, which no log leaves.
func (self NetworkMemberAccess) readableRights() sidecar.MemberRights {
	rights, err := sidecar.ParseMemberRights(uint32(self.Rights))
	if err != nil {
		glog.Warningf("[role]a member's rights %d open nothing: %s\n", uint32(self.Rights), err)
	}
	return rights
}

// Whether an own role gives the member any right, one this build can't read
// included.
func (self NetworkMemberAccess) HoldsRights() bool {
	return self.Rights != 0
}

// Whether the member's removal takes the signatures an admin's does: the
// AdminSet's four roles, and whoever holds a right that changes the team
// (bridge.MemberRightsManaging), or one this build can't read.
func (self NetworkMemberAccess) Protected() bool {
	return self.Role.AdminSet() || self.Rights&(bridge.MemberRightsManaging|^sidecar.MemberRightsKnown) != 0
}

// Whether the member may invite a person as role: an Owner as any, an Admin as
// any but Owner and Billing admin, which only an Owner's signature gives, and
// one who only holds people as a Member.
func (self NetworkMemberAccess) InvitesAs(role NetworkMemberRole) bool {
	switch {
	case !role.Valid():
		return false
	case self.Permits(RolePermissionOwner):
		return true
	case self.Permits(RolePermissionMembers):
		return role != NetworkMemberRoleOwner && role != NetworkMemberRoleBillingAdmin
	default:
		return role == NetworkMemberRoleMember && self.Permits(RolePermissionPeople)
	}
}

// The names of the rights the team's own roles give the member, for an answer;
// empty for none.
func (self NetworkMemberAccess) RightNames() []string {
	return self.readableRights().Names()
}

// The permissions each of §7.8's scopes reaches, within its creator's role.
// all reaches everything the role does. Only the scopes that reach
// RolePermissionKeys reach RolePermissionOwnDevices and
// RolePermissionOwnedTagKeys, so moving the auth key routes from the one to
// the others changed no scoped credential's reach there.
var apiKeyScopePermissions = map[string]map[RolePermission]bool{
	ApiKeyScopeDevicesCore: {
		RolePermissionDevices: true,
		RolePermissionRead:    true,
		RolePermissionSelf:    true,
	},
	ApiKeyScopeAuthKeys: {
		RolePermissionKeys:         true,
		RolePermissionOwnedTagKeys: true,
		RolePermissionOwnDevices:   true,
		RolePermissionSelf:         true,
		RolePermissionAccount:      true,
	},
	ApiKeyScopePolicyRead: {
		RolePermissionRead: true,
	},
	ApiKeyScopeLogsRead: {
		RolePermissionRead: true,
	},
	AdminTokenScopeMemberLeave: {
		RolePermissionSelf: true,
	},
	// a terminal's sign-in (terminal_sign_in_model.go)
	AdminTokenScopeSignIn: {
		RolePermissionSelf: true,
	},
	AdminTokenScopeSignInTeam: {
		RolePermissionSelf: true,
	},
}

// The scope of the one admin token that ends its member's own membership
// (POST /network/member-leave). No API key and no OAuth client can have it:
// their scopes are lists of their own.
const AdminTokenScopeMemberLeave = "member_leave"

// Whether scopes reach the permission: nil is a credential with no scopes of
// its own, such as a token or a legacy API key, which reaches what its role
// does; else one of the scopes must, all reaching everything. A scope this
// build does not know reaches nothing.
func ScopesPermit(scopes []string, permission RolePermission) bool {
	if scopes == nil {
		return true
	}
	for _, scope := range scopes {
		if scope == ApiKeyScopeAll || apiKeyScopePermissions[scope][permission] {
			return true
		}
	}
	return false
}

// Whether a credential of a member with access, carrying scopes, may act where
// the permission is asked: what the member may do ∩ its scopes'.
func AccessAndScopesPermit(access NetworkMemberAccess, scopes []string, permission RolePermission) bool {
	return access.Permits(permission) && ScopesPermit(scopes, permission)
}

// The member's role and rights in networkId as network_member mirrors them,
// false when the network holds no such membership or it is JIT pending (§7.6),
// which reaches nothing, or the binary does not link MG6.
func MemberRole(ctx context.Context, networkId server.Id, memberId server.Id) (access NetworkMemberAccess, ok bool) {
	if !server.SidecarMg6Linked() {
		return NetworkMemberAccess{}, false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT role, rights
				FROM network_member
				WHERE network_id = $1 AND member_id = $2 AND NOT pending
			`,
			networkId,
			memberId,
		)
		server.WithPgResult(result, err, func() {
			access, ok = NetworkMemberAccess{}, false
			if result.Next() {
				server.Raise(result.Scan(&access.Role, &access.Rights))
				ok = access.Role.Valid()
			}
		})
	})
	return
}

// Whether the network is a team: a network_team row, which only team-create
// writes. False in a binary that does not link MG6.
func NetworkIsTeam(ctx context.Context, networkId server.Id) (team bool) {
	if !server.SidecarMg6Linked() {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)`,
			networkId,
		).Scan(&team))
	})
	return
}
