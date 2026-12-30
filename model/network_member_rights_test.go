//go:build sidecar_pending

package model

// What a team's own roles give a person (network_member_role_model.go's NetworkMemberAccess; owner decision 1290). The
// tables need no database. The rest runs on Postgres with MG0, MG1 and MG6 and T2's FakeBlobs for the team's log, whose
// Owner's first device signs who holds which right: a right opens what a built-in role with it does and no more, one
// this build can't read opens nothing, and one that goes while the role stays ends what it carried.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// newCreatorRoleTeam's team, whose creator is a Member and whose log takes own roles' rights.
type rightsTeam struct {
	*creatorRoleTeam
	roleId sidecar.Id
}

func newRightsTeam(t testing.TB) *rightsTeam {
	t.Helper()
	self := &rightsTeam{creatorRoleTeam: newCreatorRoleTeam(t), roleId: sidecar.NewId()}
	self.setCreatorAdmin(t, false)
	// nobody gains a right before a device that they agreed to stands (owner decision 1315): their first one, from an invite
	self.land(t, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		Header:            self.world.Header(),
		NetworkId:         sidecar.Id(self.networkId).Bytes(),
		SidecarId:         sidecar.NewId().Bytes(),
		IdentityPublicKey: testAdmissionIdentityKey(t),
		IdentityAlg:       "mldsa65-ed25519",
		MemberId:          sidecar.Id(self.creator.MemberId).Bytes(),
		Capabilities:      uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED),
	})
	self.foldBase(t, func(rows *bridge.ProjectionRows) {
		if rows.Settings == nil {
			rows.Settings = &bridge.ProjectionSettings{}
		}
		rows.Settings.AuthFeatures |= uint32(sidecar.AuthFeatureTeamRoles)
	})
	return self
}

// The Owner's RoleRights that gives the team's one own role rights and the creator, or takes both.
func (self *rightsTeam) roleRights(t testing.TB, rights sidecar.MemberRights) []byte {
	t.Helper()
	state, err := self.sequencer.CaughtUpState(self.ctx, self.networkId)
	if err != nil || state == nil {
		t.Fatalf("the tip state: %v", err)
	}
	body := &bridge.RoleRights{Header: self.world.Header(), RoleId: self.roleId.Bytes(), Rights: uint32(rights)}
	if rights != 0 {
		body.MemberIds = [][]byte{sidecar.Id(self.creator.MemberId).Bytes()}
	}
	for _, row := range state.RoleRights() {
		if sidecar.Id(row.GetRoleId()) == self.roleId {
			body.ReplacesAt = row.GetAt()
		}
	}
	return self.world.SignAsOwner(bridge.SignedType_SIGNED_ROLE_RIGHTS, body)
}

// Lands it, with its effects unless they are late, and holds the mirror to it.
func (self *rightsTeam) setRights(t testing.TB, rights sidecar.MemberRights, effects bool) {
	t.Helper()
	pin, err := self.sequencer.AppendStatement(self.ctx, self.networkId, self.roleRights(t, rights))
	if err != nil {
		t.Fatalf("the rights %v: %v", rights.Names(), err)
	}
	self.world.SetTip(pin)
	if effects {
		self.applyEffects(t)
		if access, ok := MemberRole(self.ctx, self.networkId, self.creator.MemberId); !ok || access != (NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: rights}) {
			t.Fatalf("the creator's mirrored access is %+v (%t), want a Member with %v", access, ok, rights.Names())
		}
	}
}

func (self *rightsTeam) applyEffects(t testing.TB) {
	t.Helper()
	if _, err := ApplyConfigLogEffects(self.ctx, self.sequencer, self.networkId, DefaultConfigLogEffectsSettings()); err != nil {
		t.Fatal(err)
	}
}

// The team's invites, on the test's clock.
func (self *creatorRoleTeam) invites() *inviteFixture {
	invites := &inviteFixture{
		ctx: self.ctx, teamNetworkId: self.networkId, ownerUserId: self.owner.UserId, ownerMemberId: self.owner.MemberId, now: server.NowUtc(),
	}
	invites.owner = invites.callerOf(self.owner)
	invites.invites = &networkInvites{
		settings: DefaultNetworkInviteSettings(),
		now:      func() time.Time { return invites.now },
		tierOf:   func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam },
		tipState: self.sequencer.CaughtUpState,
	}
	return invites
}

var testBuiltInRoles = []NetworkMemberRole{
	NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin,
	NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
}

var testMemberRights = []sidecar.MemberRights{
	sidecar.MemberRightRead, sidecar.MemberRightPolicy, sidecar.MemberRightDevices, sidecar.MemberRightPeople,
	sidecar.MemberRightKeys, sidecar.MemberRightBilling,
}

// A Member who is given what a built-in role may manage does nothing that role can't, whatever the role, and each right
// opens exactly what is listed here. None opens what only an Owner's or Admin's role does: the Owner's own acts, the
// members' roles and the team's settings.
func TestARightOpensNoMoreThanTheRoleThatHasIt(t *testing.T) {
	want := map[sidecar.MemberRights][]RolePermission{
		sidecar.MemberRightRead:    {RolePermissionRead},
		sidecar.MemberRightPolicy:  {RolePermissionPolicy, RolePermissionOwnedTagKeys},
		sidecar.MemberRightDevices: {RolePermissionDevices},
		sidecar.MemberRightPeople:  {RolePermissionPeople},
		sidecar.MemberRightKeys:    {RolePermissionKeys, RolePermissionOwnedTagKeys},
		sidecar.MemberRightBilling: {RolePermissionBilling, RolePermissionTeamCharges},
	}
	all := sidecar.MemberRights(0)
	for _, right := range testMemberRights {
		all |= right
		access := NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: right | sidecar.MemberRightRead}
		for _, permission := range RolePermissions {
			opened := permission == RolePermissionRead || slices.Contains(want[right], permission) || NetworkMemberRoleMember.BuiltInPermits(permission)
			if access.Permits(permission) != opened {
				t.Errorf("a Member with %v may %s: %t, want %t", access.Rights.Names(), permission, !opened, opened)
			}
		}
	}
	connect.AssertEqual(t, all, sidecar.MemberRightsKnown)

	for _, role := range testBuiltInRoles {
		access := NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: sidecar.BuiltInRights(role.BridgeRole())}
		for _, permission := range RolePermissions {
			if access.Permits(permission) && !role.BuiltInPermits(permission) {
				t.Errorf("a Member with the rights of %s may %s, which %s may not", role, permission, role)
			}
		}
		for _, permission := range []RolePermission{RolePermissionOwner, RolePermissionMembers, RolePermissionAdmin} {
			if access.Permits(permission) {
				t.Errorf("rights alone open %s", permission)
			}
		}
	}
}

// Rights this build can't read, an unknown bit's or one without read, open nothing and are named as none, and the
// person counts as one whose removal takes an admin's signatures. A role this build doesn't know opens nothing with
// any right either.
func TestRightsThatCannotBeReadOpenNothing(t *testing.T) {
	for _, rights := range []sidecar.MemberRights{
		64, 64 | sidecar.MemberRightsKnown, sidecar.MemberRightKeys, sidecar.MemberRightBilling | sidecar.MemberRightPolicy, 1 << 31,
	} {
		access := NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: rights}
		for _, permission := range RolePermissions {
			if access.Permits(permission) != NetworkMemberRoleMember.BuiltInPermits(permission) {
				t.Errorf("rights %d open %s", uint32(rights), permission)
			}
		}
		connect.AssertEqual(t, access.RightNames(), []string{})
		connect.AssertEqual(t, access.HoldsRights(), true)
	}
	connect.AssertEqual(t, NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: 64 | sidecar.MemberRightRead}.Protected(), true)
	for _, role := range []NetworkMemberRole{"", "synthetic-later-role"} {
		access := NetworkMemberAccess{Role: role, Rights: sidecar.MemberRightsKnown}
		for _, permission := range RolePermissions {
			if access.Permits(permission) {
				t.Errorf("a %q with every right may %s", role, permission)
			}
		}
	}
}

// Whose removal takes an admin's signatures: the AdminSet's, and whoever holds policy, devices or people. Reading, keys
// and billing change nobody's access.
func TestWhoseRemovalTakesAnAdminsSignatures(t *testing.T) {
	for _, role := range testBuiltInRoles {
		connect.AssertEqual(t, NetworkMemberAccess{Role: role}.Protected(), role.AdminSet())
	}
	for _, right := range testMemberRights {
		access := NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: right | sidecar.MemberRightRead}
		connect.AssertEqual(t, access.Protected(), right == sidecar.MemberRightPolicy || right == sidecar.MemberRightDevices || right == sidecar.MemberRightPeople)
	}
}

// A scope cuts what a right opens as it cuts a role: a credential of a Member who holds every right reaches only what
// its scopes and the person's access both open.
func TestAScopeCutsTheRights(t *testing.T) {
	access := NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: sidecar.MemberRightsKnown}
	for _, scopes := range [][]string{
		nil, {}, {ApiKeyScopeAll}, {ApiKeyScopeDevicesCore}, {ApiKeyScopeAuthKeys}, {ApiKeyScopePolicyRead}, {ApiKeyScopeLogsRead}, {"not-a-scope"},
	} {
		for _, permission := range RolePermissions {
			if want := access.Permits(permission) && ScopesPermit(scopes, permission); AccessAndScopesPermit(access, scopes, permission) != want {
				t.Errorf("scopes %v reach %s: %t, want %t", scopes, permission, !want, want)
			}
		}
	}
	connect.AssertEqual(t, AccessAndScopesPermit(access, []string{ApiKeyScopePolicyRead}, RolePermissionKeys), false)
	connect.AssertEqual(t, AccessAndScopesPermit(access, []string{ApiKeyScopeAuthKeys}, RolePermissionKeys), true)
	connect.AssertEqual(t, AccessAndScopesPermit(NetworkMemberAccess{Role: NetworkMemberRoleMember}, []string{ApiKeyScopeAll}, RolePermissionKeys), false)
}

// As which role each may invite: an Owner as any, an Admin as any but Owner and Billing admin, whoever holds people
// alone as a Member, and nobody else.
func TestWhoMayInviteAsWhichRole(t *testing.T) {
	people := sidecar.MemberRightRead | sidecar.MemberRightPeople
	for _, invited := range testBuiltInRoles {
		for _, role := range testBuiltInRoles {
			want := role == NetworkMemberRoleOwner ||
				role == NetworkMemberRoleAdmin && invited != NetworkMemberRoleOwner && invited != NetworkMemberRoleBillingAdmin
			if (NetworkMemberAccess{Role: role}).InvitesAs(invited) != want {
				t.Errorf("a %s invites as %s: %t, want %t", role, invited, !want, want)
			}
			want = want || invited == NetworkMemberRoleMember
			if (NetworkMemberAccess{Role: role, Rights: people}).InvitesAs(invited) != want {
				t.Errorf("a %s with people invites as %s: %t, want %t", role, invited, !want, want)
			}
		}
		if (NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: sidecar.MemberRightsKnown &^ sidecar.MemberRightPeople}).InvitesAs(invited) {
			t.Errorf("a Member without people invites as %s", invited)
		}
	}
	connect.AssertEqual(t, NetworkMemberAccess{Role: NetworkMemberRoleOwner}.InvitesAs("synthetic-later-role"), false)
}

// The rights follow the log while the role stays: with keys the Member makes a tagged key that enrolls, approves an
// application and with people invites a Member. Without keys the key is refused, unspent, and the application ends,
// while the invite stands; without people the invite ends too. Given back, the key enrolls again, and what ended stays
// ended.
func TestARightTakenWhileTheRoleStaysEndsWhatItCarried(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRightsTeam(t)
		invites := self.invites()
		creator := invites.callerOf(self.creator)
		read, people, keys := sidecar.MemberRightRead, sidecar.MemberRightPeople, sidecar.MemberRightKeys
		tagged := &CreateAuthKeyArgs{Tags: []string{teamEnrollTagHex}, DurationSeconds: 3600, MaxUses: 10}
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		invite := &CreateNetworkMemberInviteArgs{Email: email, Role: NetworkMemberRoleMember, ExpireDays: 30}

		if result, err := CreateAuthKey(tagged, self.creatorSession); err == nil {
			t.Fatalf("a Member without rights made a tagged key: %+v", result)
		}
		if result, err := invites.invites.create(invite, creator); err == nil {
			t.Fatalf("a Member without rights invited a person: %+v", result)
		}

		self.setRights(t, read|people|keys, true)
		bearer, authKeyId := newTeamEnrollAuthKey(t, self.creatorSession, tagged)
		if _, err := self.enroll(t, bearer, nil); err != nil {
			t.Fatalf("the key of a Member with keys: %v", err)
		}
		testHoldOauthApplication(self.ctx, self.networkId, self.creatorUserId)
		connect.AssertEqual(t, testOauthApproverStands(self.ctx, self.networkId, self.creatorUserId), true)
		created, err := invites.invites.create(invite, creator)
		if err != nil || created.Error != nil {
			t.Fatalf("the invite of a Member with people: %v %+v", err, created)
		}
		applications := func() int {
			return len(ListOauthApplications(self.ctx, self.networkId, []server.Id{self.creatorUserId}, server.NowUtc()))
		}
		connect.AssertEqual(t, applications(), 1)

		self.setRights(t, read|people, true)
		_, err = self.enroll(t, bearer, nil)
		requireTeamEnrollRefusal(t, err, http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid)
		connect.AssertEqual(t, readTeamEnrollKeyUseCount(t, self.ctx, authKeyId), 1)
		connect.AssertEqual(t, applications(), 0)
		connect.AssertEqual(t, testOauthApproverStands(self.ctx, self.networkId, self.creatorUserId), false)
		connect.AssertEqual(t, invites.held(t, created), true)

		self.setRights(t, read, true)
		connect.AssertEqual(t, invites.held(t, created), false)
		invites.requireNoWayIn(t, "the right to invite was taken", created, person, networkInviteInvalidMessage)

		self.setRights(t, read|people|keys, true)
		if _, err := self.enroll(t, bearer, nil); err != nil {
			t.Fatalf("the key once keys was given back: %v", err)
		}
		connect.AssertEqual(t, applications(), 0)
		invites.requireNoWayIn(t, "the right to invite was given back", created, person, networkInviteInvalidMessage)

		self.setRights(t, 0, true)
		_, err = self.enroll(t, bearer, nil)
		requireTeamEnrollRefusal(t, err, http.StatusUnauthorized, NetworkEnrollCodeAuthKeyInvalid)
	})
}

// Before the database has heard that people was taken, an acceptance is held to the log's word already.
func TestAnInviteIsHeldToTheLogsWordOnItsMakersRights(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRightsTeam(t)
		invites := self.invites()
		self.setRights(t, sidecar.MemberRightRead|sidecar.MemberRightPeople, true)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		created, err := invites.invites.create(
			&CreateNetworkMemberInviteArgs{Email: email, Role: NetworkMemberRoleMember, ExpireDays: 30}, invites.callerOf(self.creator),
		)
		if err != nil || created.Error != nil {
			t.Fatalf("the invite: %v %+v", err, created)
		}
		self.setRights(t, 0, false)
		if access, _ := MemberRole(self.ctx, self.networkId, self.creator.MemberId); !access.Permits(RolePermissionPeople) {
			t.Fatal("the database took the right before the effects")
		}
		invites.requireNoWayIn(t, "people taken in the log alone", created, person, networkInviteInvalidMessage)
		self.applyEffects(t)
		connect.AssertEqual(t, invites.held(t, created), false)
	})
}

// Rights end with the membership, and until then a new base and a role signed later leave them as the log has them: an
// Admin who is made a Member keeps what an own role gives.
func TestRightsStayBesideARoleAndEndWithTheMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRightsTeam(t)
		rights := sidecar.MemberRightRead | sidecar.MemberRightKeys
		self.setRights(t, rights, true)
		self.foldBase(t, func(rows *bridge.ProjectionRows) {
			connect.AssertEqual(t, len(rows.RoleRights), 1)
		})
		access, ok := MemberRole(self.ctx, self.networkId, self.creator.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: rights}, true)
		self.setCreatorAdmin(t, true)
		access, ok = MemberRole(self.ctx, self.networkId, self.creator.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleAdmin, Rights: rights}, true)
		self.setCreatorAdmin(t, false)
		access, ok = MemberRole(self.ctx, self.networkId, self.creator.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: rights}, true)
		self.land(t, bridge.SignedType_SIGNED_MEMBER_REVOKE, &bridge.MemberRevoke{
			Header: self.world.Header(), MemberId: sidecar.Id(self.creator.MemberId).Bytes(),
		})
		_, ok = MemberRole(self.ctx, self.networkId, self.creator.MemberId)
		connect.AssertEqual(t, ok, false)
	})
}

// That a role follows a group, and that it no longer does, changes nobody's role or rights. Each stands in the team's
// admin events all the same, once and by the device that signed it, since people lose the role by themselves meanwhile.
func TestThatARoleFollowsAGroupIsInTheAdminEvents(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRightsTeam(t)
		rights := sidecar.MemberRightRead | sidecar.MemberRightKeys
		self.setRights(t, rights, true)
		before := len(testEffectsEvents(t, self.ctx, self.networkId))
		followedAt := uint64(0)
		for i, group := range []string{"group:books-0123456789ab@acme.example", ""} {
			self.land(t, bridge.SignedType_SIGNED_ROLE_FOLLOW, &bridge.RoleFollow{
				Header: self.world.Header(), RoleId: self.roleId.Bytes(), GroupSha256: sidecar.ConfigFollowGroupSha256(group), ReplacesAt: followedAt,
			})
			state, err := self.sequencer.CaughtUpState(self.ctx, self.networkId)
			if err != nil || state == nil || len(state.RoleFollows()) != 1 {
				t.Fatalf("the role's group %q did not land: %v", group, err)
			}
			followedAt = state.RoleFollows()[0].GetAt()
			events := testEffectsEvents(t, self.ctx, self.networkId)[before:]
			if len(events) != i+1 {
				t.Fatalf("%d admin events after the group %q, want %d", len(events), group, i+1)
			}
			if event := events[i]; event.Action != "config.role_follow" || event.ActorKind != AdminEventActorSidecar || event.ActorId == nil || event.TargetKind != AdminEventTargetNetwork {
				t.Errorf("the admin event of the group %q: %+v", group, event.AdminEvent)
			}
			access, ok := MemberRole(self.ctx, self.networkId, self.creator.MemberId)
			connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: rights}, true)
		}
	})
}

// A change of rights alone lets nobody in who waits for an admin's device; the role the log gives does.
func TestRightsAloneLetNoPendingMemberIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		waits := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleMember, true)
		mirror := func(roleSet bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(mirrorConfigMemberAccessesInTx(ctx, tx, teamId, map[server.Id]configMemberAccess{
					waits.MemberId: {role: bridge.MemberRole_MEMBER_ROLE_MEMBER, rights: sidecar.MemberRightRead, roleSet: roleSet},
				}))
			})
		}
		mirror(false)
		_, ok := MemberRole(ctx, teamId, waits.MemberId)
		connect.AssertEqual(t, ok, false)
		mirror(true)
		access, ok := MemberRole(ctx, teamId, waits.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleMember, Rights: sidecar.MemberRightRead}, true)
	})
}

// Before the team's log takes own roles' rights, a statement that gives some is refused and nobody gets any.
func TestNoRightsBeforeTheTeamsLogTakesThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := &rightsTeam{creatorRoleTeam: newCreatorRoleTeam(t), roleId: sidecar.NewId()}
		self.setCreatorAdmin(t, false)
		before, err := self.sequencer.Tip(self.ctx, self.networkId)
		connect.AssertEqual(t, err, nil)
		_, err = self.sequencer.AppendStatement(self.ctx, self.networkId, self.roleRights(t, sidecar.MemberRightRead))
		refusal := &ConfigLogError{}
		if !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden {
			t.Fatalf("rights in a log that doesn't take them: %v", err)
		}
		after, err := self.sequencer.Tip(self.ctx, self.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, proto.Equal(before, after), true)
		self.applyEffects(t)
		access, ok := MemberRole(self.ctx, self.networkId, self.creator.MemberId)
		connect.AssertEqual(t, ok && !access.HoldsRights(), true)
	})
}

// An Admin's device alone makes nobody an Owner, also while the team's readers would take it (owner decision 1315); the
// Owner's own device does.
func TestOnlyAnOwnersSignatureMakesAnOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newCreatorRoleTeam(t)
		third := addTestSignInMember(t, self.ctx, self.networkId, server.NewId(), NetworkMemberRoleMember, false)
		self.land(t, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			Header: self.world.Header(), MemberId: sidecar.Id(third.MemberId).Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		})
		adminKey, adminSidecarId := bridge.TestSigningKey(server.NewId().String()), sidecar.NewId()
		self.land(t, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header:            self.world.Header(),
			NetworkId:         sidecar.Id(self.networkId).Bytes(),
			SidecarId:         adminSidecarId.Bytes(),
			IdentityPublicKey: adminKey.PublicKey(),
			IdentityAlg:       "mldsa65-ed25519",
			MemberId:          sidecar.Id(self.creator.MemberId).Bytes(),
		})
		signAsAdmin := func(adminSet *protocol.AdminSet) []byte {
			body, err := proto.MarshalOptions{Deterministic: true}.Marshal(adminSet)
			if err != nil {
				t.Fatal(err)
			}
			purpose, _ := sidecar.ConfigStatementPurpose(bridge.SignedType_SIGNED_ADMIN_SET)
			signed, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
				Body: body, SignerId: adminSidecarId.Bytes(), Type: uint32(bridge.SignedType_SIGNED_ADMIN_SET),
				Signature: adminKey.Sign(purpose, bridge.SignedType_SIGNED_ADMIN_SET, body),
			})
			if err != nil {
				t.Fatal(err)
			}
			return signed
		}
		owner, admin, thirdId := sidecar.Id(self.owner.MemberId).Bytes(), sidecar.Id(self.creator.MemberId).Bytes(), sidecar.Id(third.MemberId).Bytes()
		roleOf := func(member *NetworkMember) NetworkMemberRole {
			access, _ := MemberRole(self.ctx, self.networkId, member.MemberId)
			return access.Role
		}

		// what an Admin's signature may do lands, so the refusal after it is the Owner rule's
		pin, err := self.sequencer.AppendStatement(self.ctx, self.networkId, signAsAdmin(&protocol.AdminSet{
			Header: self.world.Header(), Owners: [][]byte{owner}, Admins: [][]byte{admin}, ItAdmins: [][]byte{thirdId},
		}))
		if err != nil {
			t.Fatalf("an Admin's change of an IT admin: %v", err)
		}
		self.world.SetTip(pin)
		both := [][]byte{owner, thirdId}
		slices.SortFunc(both, slices.Compare)
		_, err = self.sequencer.AppendStatement(self.ctx, self.networkId, signAsAdmin(&protocol.AdminSet{
			Header: self.world.Header(), Owners: both, Admins: [][]byte{admin},
		}))
		if !errors.Is(err, sidecar.ErrConfigNeedsOwner) {
			t.Fatalf("an Admin's device made an Owner: %v", err)
		}
		_, err = self.sequencer.AppendStatement(self.ctx, self.networkId, signAsAdmin(&protocol.AdminSet{
			Header: self.world.Header(), Owners: [][]byte{thirdId}, Admins: [][]byte{admin},
		}))
		if !errors.Is(err, sidecar.ErrConfigNeedsOwner) {
			t.Fatalf("an Admin's device took the Owner's role: %v", err)
		}
		self.land(t, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{Header: self.world.Header(), Owners: both, Admins: [][]byte{admin}})
		connect.AssertEqual(t, roleOf(third), NetworkMemberRoleOwner)
		connect.AssertEqual(t, roleOf(self.owner), NetworkMemberRoleOwner)
	})
}

// The invites by role and right through the route's model: who holds people alone invites as a Member, an Admin neither
// an Owner nor a Billing admin, and nothing is made on a refusal.
func TestAnInviteAsARoleItsMakerMayNotGiveIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
		helper, _, helperCaller := self.member(t, "helper", NetworkMemberRoleMember)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				self.ctx, `UPDATE network_member SET rights = $2 WHERE member_id = $1`,
				helper.MemberId, int32(sidecar.MemberRightRead|sidecar.MemberRightPeople),
			))
		})
		for _, c := range []struct {
			name    string
			caller  *session.ClientSession
			role    NetworkMemberRole
			message string
		}{
			{name: "an Admin's as Owner", caller: adminCaller, role: NetworkMemberRoleOwner, message: networkInviteOwnersRoleMessage},
			{name: "an Admin's as Billing admin", caller: adminCaller, role: NetworkMemberRoleBillingAdmin, message: networkInviteOwnersRoleMessage},
			{name: "an Admin's as Admin", caller: adminCaller, role: NetworkMemberRoleAdmin},
			{name: "a helper's as Member", caller: helperCaller, role: NetworkMemberRoleMember},
			{name: "a helper's as Auditor", caller: helperCaller, role: NetworkMemberRoleAuditor, message: networkInviteMemberOnlyMessage},
			{name: "a helper's as Admin", caller: helperCaller, role: NetworkMemberRoleAdmin, message: networkInviteMemberOnlyMessage},
			{name: "an Owner's as Billing admin", caller: self.owner, role: NetworkMemberRoleBillingAdmin},
		} {
			email := strings.ReplaceAll(server.NewId().String(), "-", "") + "@example.com"
			result, err := self.invites.create(&CreateNetworkMemberInviteArgs{Email: email, Role: c.role, ExpireDays: 7}, c.caller)
			if c.message == "" {
				if err != nil || result.Error != nil || !self.held(t, result) {
					t.Errorf("%s: %v %+v", c.name, err, result)
				}
				continue
			}
			if err == nil || err.Error() != "403 "+c.message || result != nil {
				t.Errorf("%s: %v %+v", c.name, err, result)
			}
			server.Db(self.ctx, func(conn server.PgConn) {
				count := 0
				server.Raise(conn.QueryRow(self.ctx, `SELECT COUNT(*) FROM network_invite WHERE email = $1`, email).Scan(&count))
				connect.AssertEqual(t, count, 0)
			})
		}
	})
}

// A key's sealed name is kept as it came for whoever may revoke the key, in place of any earlier one: the person who made
// it and whoever holds keys. Anybody else hears of no such key, a longer one than the bound is refused, and an empty one
// takes it away.
func TestAnAuthKeysSealedNameIsKeptAsItCame(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newRightsTeam(t)
		callers := self.invites()
		other := callers.callerOf(addTestSignInMember(t, self.ctx, self.networkId, server.NewId(), NetworkMemberRoleMember, false))
		_, authKeyId := newTeamEnrollAuthKey(t, self.creatorSession, &CreateAuthKeyArgs{})
		sealedName := func() []byte {
			t.Helper()
			listed, err := GetNetworkAuthKeys(self.creatorSession)
			if err != nil || len(listed.AuthKeys) != 1 || listed.AuthKeys[0].AuthKeyId != authKeyId {
				t.Fatalf("the creator's keys: %v %+v", err, listed)
			}
			return listed.AuthKeys[0].SealedName
		}
		longest := make([]byte, DefaultNetworkAuthKeySettings().SealedNameMaxByteCount)
		longest[0], longest[len(longest)-1] = 0xff, 0x80
		connect.AssertEqual(t, len(sealedName()), 0)
		for _, c := range []struct {
			name    string
			caller  *session.ClientSession
			keyId   server.Id
			sealed  []byte
			message string
		}{
			{name: "the creator", caller: self.creatorSession, keyId: authKeyId, sealed: []byte("sealed one")},
			{name: "an Owner", caller: callers.owner, keyId: authKeyId, sealed: longest},
			{name: "another Member", caller: other, keyId: authKeyId, sealed: []byte("theirs"), message: "No such auth key."},
			{name: "no such key", caller: callers.owner, keyId: server.NewId(), sealed: []byte("none"), message: "No such auth key."},
			{name: "too long", caller: callers.owner, keyId: authKeyId, sealed: append(longest, 1), message: "An auth key's sealed name has at most 560 bytes."},
			{name: "taken away", caller: self.creatorSession, keyId: authKeyId, sealed: nil},
		} {
			before := sealedName()
			result, err := NameAuthKey(&NameAuthKeyArgs{AuthKeyId: c.keyId, SealedName: c.sealed}, c.caller)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if c.message == "" {
				if result.Error != nil || !slices.Equal(sealedName(), c.sealed) {
					t.Errorf("%s: %+v, the name is %q", c.name, result.Error, sealedName())
				}
			} else if result.Error == nil || result.Error.Message != c.message || !slices.Equal(sealedName(), before) {
				t.Errorf("%s: %+v, the name is %q", c.name, result.Error, sealedName())
			}
		}
	})
}
