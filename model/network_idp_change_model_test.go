//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A team with an Owner, a second Owner, an Admin and members, and two IdPs, the
// first of which it uses.
type idpChangeFixture struct {
	ctx       context.Context
	networkId server.Id
	// the domain the team holds verified, its own: no two teams hold one (§7.6)
	domain        string
	owner         *session.ClientSession
	first, second *NetworkIdp
}

func newIdpChangeFixture(t testing.TB) *idpChangeFixture {
	t.Helper()
	ctx := t.Context()
	networkId, owner := newTestIdpTeam(t, ctx)
	t.Cleanup(Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{5}, 32)))
	self := &idpChangeFixture{ctx: ctx, networkId: networkId, domain: "team-" + networkId.String() + ".example", owner: owner}
	testWriteTeamDomain(ctx, networkId, self.domain)
	add := func(issuer string) *NetworkIdp {
		created, err := CreateNetworkIdp(&CreateNetworkIdpArgs{Issuer: issuer, ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret, ClientSecret: "first-secret"}, owner)
		if err != nil || created.Error != nil {
			t.Fatalf("the IdP: %v %+v", err, created)
		}
		return GetNetworkIdp(ctx, *created.IdpId)
	}
	self.first, self.second = add("https://first.example"), add("https://second.example")
	return self
}

func (self *idpChangeFixture) person(t testing.TB, role NetworkMemberRole) (userId server.Id, memberId server.Id, clientSession *session.ClientSession) {
	t.Helper()
	userId = server.NewId()
	Testing_CreateNetwork(self.ctx, server.NewId(), "person-"+userId.String(), userId)
	memberId = addTestSignInMember(t, self.ctx, self.networkId, userId, role, false).MemberId
	byJwt := session.NewByJwt(self.networkId, userId, "team", false, false)
	byJwt.MemberId = &memberId
	clientSession = session.NewLocalClientSession(self.ctx, "192.0.2.11:1", byJwt)
	t.Cleanup(clientSession.Cancel)
	return
}

// Signs the user in through the IdP at a time, linking them.
func (self *idpChangeFixture) signIn(idp *NetworkIdp, userId server.Id, at time.Time) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		_, err := ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &NetworkOidcIdentity{Sub: userId.String(), Email: "person@" + self.domain, EmailVerified: true}, &userId, at, DefaultNetworkIdpSettings())
		server.Raise(err)
	})
}

func (self *idpChangeFixture) isIn(userId server.Id) bool {
	return ResolveNetworkSignIn(self.ctx, userId, self.networkId, server.NowUtc()) != nil
}

func (self *idpChangeFixture) actions() (actions []string) {
	for _, event := range GetNetworkAdminEvents(self.ctx, self.networkId, 0, 100) {
		actions = append(actions, event.Action)
	}
	return
}

func requireIdpChange(t testing.TB, what string, result *NetworkIdpChangeResult, err error, refusal string) {
	t.Helper()
	switch {
	case err != nil:
		t.Fatalf("%s: %v", what, err)
	case refusal == "" && (result.Error != nil || result.Idp == nil):
		t.Fatalf("%s: %+v", what, result.Error)
	case refusal != "" && (result.Error == nil || result.Error.Message != refusal || result.Error.Code == "" || result.Idp != nil):
		t.Fatalf("%s: %+v, want the refusal %q", what, result, refusal)
	}
}

// An Owner renews an IdP's secret, requires the IdP once they signed in through
// it, and removes it. The team's page names the one its sign-ins go to. Whom only
// the removed one signed in stays in to their deadline if they were in, since the
// team has another, and out if they were out;
// an Admin lets the ones they choose in again, and never an Owner.
func TestAnOwnerChangesTheTeamsProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		usedOf := func(idp *NetworkTeamIdpState) (used []server.Id) {
			for _, provider := range idp.Providers {
				if provider.Used {
					used = append(used, provider.IdpId)
				}
			}
			return
		}

		renewed, err := SetNetworkIdpSecret(&NetworkIdpSecretArgs{IdpId: self.first.IdpId, ClientSecret: "second-secret"}, self.owner)
		requireIdpChange(t, "a new secret", renewed, err, "")
		if secret, err := GetNetworkIdp(ctx, self.first.IdpId).ClientSecret(); err != nil || secret != "second-secret" {
			t.Fatalf("the IdP's secret after the change: %v", err)
		}
		if secret, err := GetNetworkIdp(ctx, self.second.IdpId).ClientSecret(); err != nil || secret != "first-secret" {
			t.Fatalf("the other IdP's secret changed: %v", err)
		}
		if renewed.Idp.AccessDays != 7 {
			t.Fatalf("a sign-in through the IdP gives %d days", renewed.Idp.AccessDays)
		}
		if used := usedOf(renewed.Idp); !slices.Equal(used, []server.Id{self.first.IdpId}) || len(renewed.Idp.Providers) != 2 {
			t.Fatalf("the used IdPs are %v of %d", used, len(renewed.Idp.Providers))
		}
		if at := NetworkSsoIdpOfEmail(ctx, "person@"+self.domain); at == nil || *at != self.first.IdpId {
			t.Fatal("the team's sign-ins go to another IdP than its page says")
		}
		if wire, err := json.Marshal(renewed); err != nil || strings.Contains(string(wire), "secret\":") || strings.Contains(string(wire), "ciphertext") {
			t.Fatalf("the answer holds a secret: %v", err)
		}
		otherTeam := newIdpChangeFixture(t)
		for what, idpId := range map[string]server.Id{"an unknown IdP": server.NewId(), "another team's IdP": otherTeam.first.IdpId} {
			result, err := SetNetworkIdpSecret(&NetworkIdpSecretArgs{IdpId: idpId, ClientSecret: "x"}, self.owner)
			requireIdpChange(t, what, result, err, networkIdpGoneMessage)
			result, err = RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: idpId}, self.owner)
			requireIdpChange(t, what, result, err, networkIdpGoneMessage)
		}

		// required: not by an Owner who never came through it, nor through the one
		// the team does not use, nor one whose sign-in there is a window ago
		ownerUserId := self.owner.ByJwt.UserId
		require := func(refusal string) {
			t.Helper()
			result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: true}, self.owner)
			requireIdpChange(t, "require the IdP", result, err, refusal)
			if team := GetNetworkTeam(ctx, self.networkId); team.SsoRequired != (refusal == "") {
				t.Fatalf("required = %t", team.SsoRequired)
			}
		}
		require(networkIdpOwnSignInMessage)
		self.signIn(self.second, ownerUserId, now)
		require(networkIdpOwnSignInMessage)
		self.signIn(self.first, ownerUserId, now)
		require("")

		adminUserId, _, admin := self.person(t, NetworkMemberRoleAdmin)
		for what, change := range map[string]func() error{
			"secret": func() error {
				_, err := SetNetworkIdpSecret(&NetworkIdpSecretArgs{IdpId: self.first.IdpId, ClientSecret: "x"}, admin)
				return err
			},
			"remove": func() error {
				_, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.first.IdpId}, admin)
				return err
			},
			"required": func() error { _, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{}, admin); return err },
		} {
			if err := change(); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Fatalf("an Admin's %s: %v", what, err)
			}
		}

		inUserId, _, _ := self.person(t, NetworkMemberRoleMember)
		lateUserId, lateMemberId, _ := self.person(t, NetworkMemberRoleMember)
		otherLateUserId, otherLateMemberId, _ := self.person(t, NetworkMemberRoleMember)
		bothUserId, bothMemberId, _ := self.person(t, NetworkMemberRoleMember)
		lateOwnerUserId, lateOwnerMemberId, _ := self.person(t, NetworkMemberRoleOwner)
		self.signIn(self.first, inUserId, now.Add(-24*time.Hour))
		self.signIn(self.first, lateUserId, now.Add(-10*24*time.Hour))
		self.signIn(self.first, otherLateUserId, now.Add(-9*24*time.Hour))
		self.signIn(self.first, lateOwnerUserId, now.Add(-10*24*time.Hour))
		self.signIn(self.second, bothUserId, now.Add(-10*24*time.Hour))

		removed, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.first.IdpId}, self.owner)
		requireIdpChange(t, "remove the IdP", removed, err, "")
		if used := usedOf(removed.Idp); !slices.Equal(used, []server.Id{self.second.IdpId}) || !removed.Idp.SsoRequired {
			t.Fatalf("after the first IdP: %+v", removed.Idp)
		}
		if member := GetNetworkMemberOfUser(ctx, self.networkId, inUserId); !self.isIn(inUserId) || member.ReauthDeadline == nil {
			t.Fatalf("a member who was in: %+v", member)
		}
		if _, linked := testIdpIdentityUser(ctx, self.first.IdpId, inUserId.String()); linked {
			t.Fatal("an identity of the removed IdP is still linked")
		}
		lateIds := []server.Id{}
		for _, late := range removed.LateMembers {
			lateIds = append(lateIds, late.MemberId)
			if late.ReauthDeadline.After(now) {
				t.Fatalf("late member %+v", late)
			}
		}
		if !slices.Contains(lateIds, lateMemberId) || !slices.Contains(lateIds, otherLateMemberId) || !slices.Contains(lateIds, lateOwnerMemberId) || len(lateIds) != 3 {
			t.Fatalf("the late members are %v", lateIds)
		}
		for _, userId := range []server.Id{lateUserId, otherLateUserId, lateOwnerUserId, bothUserId} {
			if self.isIn(userId) {
				t.Fatal("a member came back because an IdP went")
			}
		}

		// they stay on the team's page until somebody lets them in
		settings, err := GetNetworkTeamSettings(admin)
		if err != nil || len(settings.LateMembers) != 3 || settings.LateMembers[0].ReauthDeadline.After(settings.LateMembers[2].ReauthDeadline) {
			t.Fatalf("the team's page: %v %+v", err, settings)
		}

		// one act of an Admin's: the ones named, and only whom they could invite
		readmit := func(caller *session.ClientSession, memberIds ...server.Id) []server.Id {
			t.Helper()
			result, err := ReadmitNetworkMembers(&NetworkMemberReadmitArgs{MemberIds: memberIds}, caller)
			if err != nil || result.Error != nil {
				t.Fatalf("readmit: %v %+v", err, result)
			}
			return result.MemberIds
		}
		if got := readmit(admin, lateMemberId, lateOwnerMemberId, bothMemberId, server.NewId()); !slices.Equal(got, []server.Id{lateMemberId}) {
			t.Fatalf("an Admin let in %v", got)
		}
		if !self.isIn(lateUserId) || self.isIn(otherLateUserId) || self.isIn(lateOwnerUserId) || self.isIn(bothUserId) {
			t.Fatal("the wrong members are in")
		}
		connect.AssertEqual(t, readmit(self.owner, lateOwnerMemberId), []server.Id{lateOwnerMemberId})
		connect.AssertEqual(t, len(readmit(self.owner, lateMemberId)), 0)
		_, _, member := self.person(t, NetworkMemberRoleMember)
		if _, err := ReadmitNetworkMembers(&NetworkMemberReadmitArgs{MemberIds: []server.Id{otherLateMemberId}}, member); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a Member let somebody in: %v", err)
		}

		// the last IdP takes the requirement with it
		last, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.second.IdpId}, self.owner)
		requireIdpChange(t, "remove the last IdP", last, err, "")
		if last.Idp.Connected || last.Idp.SsoRequired || GetNetworkTeam(ctx, self.networkId).SsoRequired || self.isIn(bothUserId) {
			t.Fatalf("after the last IdP: %+v", last.Idp)
		}
		if member := GetNetworkMemberOfUser(ctx, self.networkId, inUserId); !self.isIn(inUserId) || member.ReauthDeadline != nil {
			t.Fatalf("a member who was in, with no IdP left: %+v", member)
		}
		result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: true}, self.owner)
		requireIdpChange(t, "require no IdP", result, err, networkIdpNoneMessage)
		if !self.isIn(adminUserId) {
			t.Fatal("a member who never came through an IdP is out")
		}

		actions := self.actions()
		for action, count := range map[string]int{
			AdminEventActionIdpSecret: 1, AdminEventActionIdpRemove: 2, AdminEventActionSsoRequiredOn: 1, AdminEventActionSsoRequiredOff: 1, AdminEventActionMemberReadmit: 2,
		} {
			got := 0
			for _, event := range actions {
				if event == action {
					got += 1
				}
			}
			if got != count {
				t.Errorf("%d %s events, want %d of %v", got, action, count, actions)
			}
		}
	})
}

func testIdpIdentityUser(ctx context.Context, idpId server.Id, sub string) (userId server.Id, linked bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		userId, linked = IdpIdentityUserInTx(ctx, tx, idpId, sub)
	})
	return
}

func testNetworkTeamRepairs(now *time.Time) *networkTeamRepairs {
	repairs := newNetworkTeamRepairs()
	repairs.now = func() time.Time { return *now }
	// the team's log has not begun
	repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) { return nil, nil }
	return repairs
}

// A log at position 0 whose Owners about whom nothing is open are these.
type testTeamLog map[server.Id]bool

func (self testTeamLog) OwnerStands(memberId sidecar.Id, timeMs int64) bool {
	return self[server.Id(memberId)]
}

func (self testTeamLog) Pin() *bridge.AuthPin { return &bridge.AuthPin{} }

// A repair is a live Owner's alone, while the team keeps them out: no Admin's, no
// demoted or pending Owner's, no stranger's, nobody's whose log does not read,
// and none for an Owner who gets in.
func TestATeamsRepairIsALiveOwnersAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		repairs := testNetworkTeamRepairs(&now)
		ownerUserId := self.owner.ByJwt.UserId
		given := func(userId server.Id) bool {
			t.Helper()
			repair, err := repairs.give(ctx, self.networkId, userId)
			if err != nil {
				t.Fatal(err)
			}
			return repair != nil
		}
		if given(ownerUserId) {
			t.Fatal("an Owner who gets in was given a repair")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, self.networkId))
		})
		before := len(self.actions())
		if !given(ownerUserId) {
			t.Fatal("the Owner was given no repair")
		}
		if actions := self.actions(); len(actions) != before+1 || actions[before] != AdminEventActionIdpRepair {
			t.Fatalf("the repair's events: %v", actions)
		}
		notices := unsentTestNotices(t, ctx, self.networkId, SecurityNetworkAuthorityTemplateName)
		told := slices.ContainsFunc(notices, func(notice *testOutboxNotice) bool {
			return slices.ContainsFunc(notice.changes(t), func(change map[string]any) bool { return change["action"] == SecurityNetworkAuthorityIdpRepair })
		})
		if !told {
			t.Fatal("the team's Owners and Admins were not told of the repair")
		}

		for role := range networkMemberRoleBridgeRoles {
			userId, _, _ := self.person(t, role)
			if got := given(userId); got != (role == NetworkMemberRoleOwner) {
				t.Errorf("a %s was given a repair = %t", role, got)
			}
		}
		pendingUserId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "pending-owner", pendingUserId)
		addTestSignInMember(t, ctx, self.networkId, pendingUserId, NetworkMemberRoleOwner, true)
		strangerUserId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "stranger", strangerUserId)
		if given(pendingUserId) || given(strangerUserId) {
			t.Error("a pending Owner or a stranger was given a repair")
		}

		// a demotion after it was given ends it, as the log's not reading refuses it
		demotedUserId, demotedMemberId, _ := self.person(t, NetworkMemberRoleOwner)
		repair, err := repairs.give(ctx, self.networkId, demotedUserId)
		if err != nil || repair == nil {
			t.Fatal(err)
		}
		tipLog := repairs.tipLog
		repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) {
			return nil, errors.New("the log does not read")
		}
		if _, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: NetworkTeamRepairRead}, ctx); err == nil || !strings.HasPrefix(err.Error(), "503 ") {
			t.Fatalf("a repair with no log: %v", err)
		}
		if repair, err := repairs.give(ctx, self.networkId, ownerUserId); err == nil || repair != nil {
			t.Fatalf("a repair was given with no log: %v", err)
		}
		// a log that has begun and names the member as nobody
		repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) {
			return testTeamLog{}, nil
		}
		if given(ownerUserId) {
			t.Fatal("a repair was given to an Owner whom the log does not name")
		}
		if result, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: NetworkTeamRepairRead}, ctx); err != nil || result.Error == nil || result.Error.Code != NetworkTeamRepairErrorExpired {
			t.Fatalf("a repair of an Owner whom the log does not name: %v %+v", err, result)
		}
		repairs.tipLog = tipLog
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, demotedMemberId, string(NetworkMemberRoleAdmin)))
		})
		for _, action := range []string{NetworkTeamRepairRead, NetworkTeamRepairNotRequire} {
			result, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: action}, ctx)
			if err != nil || result.Error == nil || result.Error.Code != NetworkTeamRepairErrorExpired || result.Idp != nil {
				t.Fatalf("a demoted Owner's %s: %v %+v", action, err, result)
			}
		}
		if !GetNetworkTeam(ctx, self.networkId).SsoRequired {
			t.Fatal("a demoted Owner ended the requirement")
		}
	})
}

// A repair reads the IdPs, and does each change once, for ten minutes: a second
// one, another word and a late one do nothing. After a removal its Owner signs in
// in full, though their own last sign-in through the IdP is long ago, and the
// answer names none of those who stay outside.
func TestATeamsRepairDoesEachChangeOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		repairs := testNetworkTeamRepairs(&now)
		ownerUserId := self.owner.ByJwt.UserId
		lateUserId, lateMemberId, _ := self.person(t, NetworkMemberRoleMember)
		self.signIn(self.first, ownerUserId, now.Add(-10*24*time.Hour))
		self.signIn(self.first, lateUserId, now.Add(-10*24*time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, self.networkId))
		})
		give := func() string {
			t.Helper()
			repair, err := repairs.give(ctx, self.networkId, ownerUserId)
			if err != nil || repair == nil || repair.NetworkId != self.networkId || repair.ExpireTime.Sub(now) != 10*time.Minute {
				t.Fatalf("the repair: %v %+v", err, repair)
			}
			return repair.Token
		}
		run := func(args *NetworkTeamRepairArgs, code string) *NetworkTeamRepairResult {
			t.Helper()
			result, err := repairs.repair(args, ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Error; (got == nil) != (code == "") || got != nil && (got.Code != code || result.Idp != nil) {
				t.Fatalf("%s answered %+v, want %q", args.Action, got, code)
			}
			return result
		}
		token := give()
		if read := run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRead}, ""); len(read.Idp.Providers) != 2 || !read.Idp.SsoRequired || len(read.Done) != 0 ||
			!slices.Equal(read.Open, []string{NetworkTeamRepairSecret, NetworkTeamRepairRemove, NetworkTeamRepairNotRequire}) {
			t.Fatalf("read %+v", read)
		}
		secret := &NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairSecret, IdpId: &self.first.IdpId, ClientSecret: "renewed"}
		if done := run(secret, "").Done; !slices.Equal(done, []string{NetworkTeamRepairSecret}) {
			t.Fatalf("done %v", done)
		}
		again := *secret
		again.ClientSecret = "once-more"
		run(&again, NetworkTeamRepairErrorUsed)
		if held, err := GetNetworkIdp(ctx, self.first.IdpId).ClientSecret(); err != nil || held != "renewed" {
			t.Fatalf("the secret after two repairs: %v", err)
		}
		// an IdP that is not the team's spends nothing
		otherTeam := newIdpChangeFixture(t)
		run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRemove, IdpId: &otherTeam.first.IdpId}, NetworkTeamRepairErrorRefused)

		removed := run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRemove, IdpId: &self.first.IdpId}, "")
		wire, err := json.Marshal(removed)
		if err != nil || strings.Contains(string(wire), lateMemberId.String()) || strings.Contains(string(wire), "late") || strings.Contains(string(wire), self.domain) {
			t.Fatalf("the repair's answer tells of the team's people: %s", wire)
		}
		run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRemove, IdpId: &self.second.IdpId}, NetworkTeamRepairErrorUsed)
		if ended := run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairNotRequire}, ""); len(ended.Done) != 3 || len(ended.Open) != 0 {
			t.Fatalf("done %v, open %v", ended.Done, ended.Open)
		}
		if !self.isIn(ownerUserId) || self.isIn(lateUserId) {
			t.Fatalf("after the removal the Owner is in = %t, the late member = %t", self.isIn(ownerUserId), self.isIn(lateUserId))
		}
		if _, _, err := MintNetworkSignIn(ctx, ownerUserId, self.networkId, "password", false); err != nil {
			t.Fatalf("the Owner's full sign-in after the repair: %v", err)
		}

		for _, other := range []string{"", "x", token[1:], "A" + token[1:]} {
			if other != token {
				run(&NetworkTeamRepairArgs{Token: other, Action: NetworkTeamRepairRead}, NetworkTeamRepairErrorExpired)
			}
		}
		now = now.Add(10*time.Minute - time.Second)
		run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRead}, "")
		now = now.Add(time.Second)
		run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRead}, NetworkTeamRepairErrorExpired)
	})
}

// The first Owner of a team that was their own network signs in there with their
// own password: refused while the team takes its IdP alone, with a repair beside
// the refusal, which is no session. Every other member of it is refused alone.
func TestAnOwnersOwnSignInIsRefusedWithARepair(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		defer testing_SetNetworkTeamRepairTipLog(func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) { return nil, nil })()
		network := newTestConvertNetwork(t, ctx, "repair-login")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		signIn := func() (string, error) {
			return session.MintNetworkSession(ctx, session.NewByJwt(network.networkId, network.userId, network.name, false, false), "password")
		}
		if signed, err := signIn(); err != nil || signed == "" {
			t.Fatalf("the Owner's sign-in: %v", err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, network.networkId))
		})
		signed, err := signIn()
		var offered *TeamRepairOfferedError
		if signed != "" || !session.IsTeamSsoRequired(err) || !errors.As(err, &offered) || offered.Repair == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("the Owner's own sign-in: %v", err)
		}
		body, err := json.Marshal(offered.HttpErrorResultBody())
		if err != nil || !strings.Contains(string(body), `"code":"team_sso_required"`) || !strings.Contains(string(body), offered.Repair.Token) {
			t.Fatalf("the refusal's body: %s", body)
		}
		if _, err := session.ParseByJwt(ctx, offered.Repair.Token); err == nil {
			t.Fatal("the repair reads as a token of the server's")
		}
		// one whose window ended is refused the same way, though nothing is required
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = false WHERE network_id = $1`, network.networkId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE network_id = $1`, network.networkId, server.NowUtc().Add(-time.Hour)))
		})
		if signed, err := signIn(); signed != "" || !errors.As(err, &offered) {
			t.Fatalf("the Owner's sign-in past their window: %v", err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE network_id = $1`, network.networkId, string(NetworkMemberRoleAdmin)))
		})
		offered = nil
		if signed, err := signIn(); signed != "" || err == nil || errors.As(err, &offered) {
			t.Fatalf("a former Owner's sign-in: %v", err)
		}
	})
}

// A company takes an Owner out by deactivating them at its provider, which ends
// their window (owner decision 1453). They keep their own password, and the
// repair they get then renews a secret and nothing more while another Owner of the
// team can sign in: it neither removes the IdP nor ends the requirement, and lets
// them in to nothing. Once the other's window ends, or the log is deciding about
// the other, it does both.
func TestATeamsRepairLeavesRemovalToAnotherOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, required := range []bool{true, false} {
			for _, end := range []string{"the other's window ends", "the log is deciding about the other", "the other's membership is pending", "the other is an Admin now"} {
				self := newIdpChangeFixture(t)
				ctx, now := self.ctx, server.NowUtc()
				repairs := testNetworkTeamRepairs(&now)
				ownerUserId := self.owner.ByJwt.UserId
				ownerMemberId := GetNetworkMemberOfUser(ctx, self.networkId, ownerUserId).MemberId
				otherUserId, otherMemberId, _ := self.person(t, NetworkMemberRoleOwner)
				// a member who is in counts for nothing
				memberUserId, _, _ := self.person(t, NetworkMemberRoleAdmin)
				self.signIn(self.first, ownerUserId, now.Add(-8*24*time.Hour))
				self.signIn(self.first, memberUserId, now)
				if required {
					self.signIn(self.first, otherUserId, now)
				}
				set := func(sql string, args ...any) {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, sql, args...))
					})
				}
				set(`UPDATE network_team SET sso_required = $2 WHERE network_id = $1`, self.networkId, required)
				log := testTeamLog{ownerMemberId: true, otherMemberId: true}
				repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) { return log, nil }
				deadline := *GetNetworkMemberOfUser(ctx, self.networkId, ownerUserId).ReauthDeadline

				repair, err := repairs.give(ctx, self.networkId, ownerUserId)
				if err != nil || repair == nil {
					t.Fatalf("the repair: %v", err)
				}
				run := func(action string, idpId *server.Id) *NetworkTeamRepairResult {
					t.Helper()
					args := &NetworkTeamRepairArgs{Token: repair.Token, Action: action, IdpId: idpId}
					if action == NetworkTeamRepairSecret {
						args.ClientSecret = "renewed"
					}
					result, err := repairs.repair(args, ctx)
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				if read := run(NetworkTeamRepairRead, nil); !slices.Equal(read.Open, []string{NetworkTeamRepairSecret}) {
					t.Fatalf("required %t: open while another Owner can sign in: %v", required, read.Open)
				}
				before := self.actions()
				refused := map[string]*server.Id{NetworkTeamRepairRemove: &self.first.IdpId}
				if required {
					refused[NetworkTeamRepairNotRequire] = nil
				}
				for action, idpId := range refused {
					if result := run(action, idpId); result.Error == nil || result.Error.Code != NetworkTeamRepairErrorOtherOwner || result.Idp != nil {
						t.Fatalf("required %t: %s while another Owner can sign in: %+v", required, action, result)
					}
				}
				owner := GetNetworkMemberOfUser(ctx, self.networkId, ownerUserId)
				if !slices.Equal(self.actions(), before) || GetNetworkIdp(ctx, self.first.IdpId) == nil || GetNetworkTeam(ctx, self.networkId).SsoRequired != required ||
					owner.ReauthDeadline == nil || !owner.ReauthDeadline.Equal(deadline) || self.isIn(ownerUserId) {
					t.Fatalf("required %t: a refused repair changed something: %+v", required, owner)
				}
				if result := run(NetworkTeamRepairSecret, &self.first.IdpId); result.Error != nil || !slices.Equal(result.Done, []string{NetworkTeamRepairSecret}) || self.isIn(ownerUserId) {
					t.Fatalf("required %t: a new secret: %+v", required, result)
				}

				switch end {
				case "the other's window ends":
					set(`UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, otherMemberId, now)
				case "the log is deciding about the other":
					delete(log, otherMemberId)
				case "the other's membership is pending":
					set(`UPDATE network_member SET pending = true WHERE member_id = $1`, otherMemberId)
				case "the other is an Admin now":
					set(`UPDATE network_member SET role = $2 WHERE member_id = $1`, otherMemberId, string(NetworkMemberRoleAdmin))
				}
				want := []string{NetworkTeamRepairRemove}
				if required {
					want = append(want, NetworkTeamRepairNotRequire)
				}
				if read := run(NetworkTeamRepairRead, nil); !slices.Equal(read.Open, want) {
					t.Fatalf("required %t, %s: open %v, want %v", required, end, read.Open, want)
				}
				if required {
					if result := run(NetworkTeamRepairNotRequire, nil); result.Error != nil || GetNetworkTeam(ctx, self.networkId).SsoRequired {
						t.Fatalf("%s: the requirement's end: %+v", end, result)
					}
				}
				if result := run(NetworkTeamRepairRemove, &self.first.IdpId); result.Error != nil || !self.isIn(ownerUserId) {
					t.Fatalf("required %t, %s: the removal: %+v", required, end, result)
				}
			}
		}
	})
}

// An Owner whose window ended while the provider was broken ends the requirement
// with their repair, and signs in their own way then: their own window goes with
// it, theirs alone, once, in the log and told to the others. While another Owner
// can sign in, who may come back between the page and the act, nothing is lifted.
// A window still ahead stays, and so does everybody's where a full sign-in ends
// the requirement.
func TestARepairThatEndsTheRequirementLetsItsOwnerBackIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		type stand struct {
			self          *idpChangeFixture
			now           *time.Time
			repairs       *networkTeamRepairs
			ownerUserId   server.Id
			ownerMemberId server.Id
			otherUserId   server.Id
			otherMemberId server.Id
			lateUserId    server.Id
		}
		newStand := func(ownerWindow time.Duration) *stand {
			self := newIdpChangeFixture(t)
			now := server.NowUtc()
			at := &stand{self: self, now: &now, repairs: testNetworkTeamRepairs(&now), ownerUserId: self.owner.ByJwt.UserId}
			at.ownerMemberId = GetNetworkMemberOfUser(self.ctx, self.networkId, at.ownerUserId).MemberId
			at.otherUserId, at.otherMemberId, _ = self.person(t, NetworkMemberRoleOwner)
			at.lateUserId, _, _ = self.person(t, NetworkMemberRoleMember)
			self.signIn(self.first, at.ownerUserId, now.Add(-ownerWindow))
			self.signIn(self.first, at.otherUserId, now.Add(-9*24*time.Hour))
			self.signIn(self.first, at.lateUserId, now.Add(-9*24*time.Hour))
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, self.networkId))
			})
			log := testTeamLog{at.ownerMemberId: true, at.otherMemberId: true}
			at.repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) { return log, nil }
			return at
		}
		give := func(at *stand) string {
			t.Helper()
			repair, err := at.repairs.give(at.self.ctx, at.self.networkId, at.ownerUserId)
			if err != nil || repair == nil {
				t.Fatalf("the repair: %v", err)
			}
			return repair.Token
		}
		notRequire := func(at *stand, token string) *NetworkTeamRepairResult {
			t.Helper()
			result, err := at.repairs.repair(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairNotRequire}, at.self.ctx)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		deadlineOf := func(at *stand, userId server.Id) *time.Time {
			return GetNetworkMemberOfUser(at.self.ctx, at.self.networkId, userId).ReauthDeadline
		}

		// the other came back after the page was read: refused, and nothing is lifted
		at := newStand(8 * 24 * time.Hour)
		ctx, networkId := at.self.ctx, at.self.networkId
		token := give(at)
		at.self.signIn(at.self.first, at.otherUserId, *at.now)
		if result := notRequire(at, token); result.Error == nil || result.Error.Code != NetworkTeamRepairErrorOtherOwner {
			t.Fatalf("while another Owner can sign in: %+v", result)
		}
		if deadlineOf(at, at.ownerUserId) == nil || at.self.isIn(at.ownerUserId) || !GetNetworkTeam(ctx, networkId).SsoRequired || testAdminEventCount(ctx, networkId, AdminEventActionMemberReadmit) != 0 {
			t.Fatal("a refused repair let its Owner in")
		}

		// the other's window ends again
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, at.otherMemberId, *at.now))
		})
		if result := notRequire(at, token); result.Error != nil || result.Idp.SsoRequired {
			t.Fatalf("the requirement's end: %+v", result)
		}
		if !at.self.isIn(at.ownerUserId) || deadlineOf(at, at.ownerUserId) != nil {
			t.Fatal("the Owner who repaired it is still refused in their own way")
		}
		if _, _, err := MintNetworkSignIn(ctx, at.ownerUserId, networkId, "password", false); err != nil {
			t.Fatalf("the Owner's full sign-in after the repair: %v", err)
		}
		if at.self.isIn(at.otherUserId) || at.self.isIn(at.lateUserId) || deadlineOf(at, at.otherUserId) == nil || deadlineOf(at, at.lateUserId) == nil {
			t.Fatal("somebody else came back with the Owner who repaired it")
		}
		connect.AssertEqual(t, testAdminEventCount(ctx, networkId, AdminEventActionSsoRequiredOff), 1)
		readmits := 0
		for _, event := range GetNetworkAdminEvents(ctx, networkId, 0, 100) {
			if event.Action == AdminEventActionMemberReadmit {
				readmits += 1
				if event.TargetId == nil || *event.TargetId != at.ownerMemberId || event.ActorId == nil || *event.ActorId != at.ownerUserId {
					t.Fatalf("the log's event is of another: %+v", event)
				}
			}
		}
		connect.AssertEqual(t, readmits, 1)
		told := map[string]bool{}
		for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
			for _, change := range notice.changes(t) {
				action, _ := change["action"].(string)
				told[action] = true
			}
		}
		if !told[SecurityNetworkAuthorityMemberReadmit] || !told[SecurityNetworkAuthoritySsoNotRequired] {
			t.Fatalf("the others were told of %v", told)
		}
		// once: a window that ends later stays ended for the same repair
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, at.ownerMemberId, *at.now))
		})
		notRequire(at, token)
		if at.self.isIn(at.ownerUserId) || testAdminEventCount(ctx, networkId, AdminEventActionMemberReadmit) != 1 {
			t.Fatal("one repair let its Owner in twice")
		}

		// a window still ahead is no ended access
		ahead := newStand(24 * time.Hour)
		before := *deadlineOf(ahead, ahead.ownerUserId)
		if result := notRequire(ahead, give(ahead)); result.Error != nil {
			t.Fatalf("with a window ahead: %+v", result.Error)
		}
		if after := deadlineOf(ahead, ahead.ownerUserId); after == nil || !after.Equal(before) || testAdminEventCount(ahead.self.ctx, ahead.self.networkId, AdminEventActionMemberReadmit) != 0 {
			t.Fatalf("a window ahead became %v", after)
		}

		// a full sign-in's end of the requirement lets nobody in
		full := newStand(24 * time.Hour)
		result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: false}, full.self.owner)
		requireIdpChange(t, "no longer required", result, err, "")
		if full.self.isIn(full.otherUserId) || full.self.isIn(full.lateUserId) || testAdminEventCount(full.self.ctx, full.self.networkId, AdminEventActionMemberReadmit) != 0 {
			t.Fatal("the end of the requirement let somebody in")
		}
	})
}

// The log went on after a repair read it: it reads the log again, and gives up
// where that never catches up.
func TestATeamsRepairReadsALogThatWentOnAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		repairs := testNetworkTeamRepairs(&now)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, self.networkId))
		})
		repair, err := repairs.give(ctx, self.networkId, self.owner.ByJwt.UserId)
		if err != nil || repair == nil {
			t.Fatalf("the repair: %v", err)
		}
		if _, err := AdvanceNetworkAclHead(ctx, self.networkId, 1, bytes.Repeat([]byte{1}, 32), false); err != nil {
			t.Fatal(err)
		}
		reads := 0
		repairs.tipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) {
			reads += 1
			return nil, nil
		}
		if _, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: NetworkTeamRepairNotRequire}, ctx); err == nil || !strings.HasPrefix(err.Error(), "503 ") || reads != networkTeamRepairLogReads {
			t.Fatalf("a repair by an old log, read %d times: %v", reads, err)
		}
		if !GetNetworkTeam(ctx, self.networkId).SsoRequired {
			t.Fatal("a repair by an old log changed the team")
		}
	})
}

// An Owner's access may end while their session is open: from that moment none of
// the provider's changes is theirs, though they are an Owner still.
func TestAnOwnerPastTheirDeadlineChangesNoProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx := self.ctx
		lateUserId, lateMemberId, _ := self.person(t, NetworkMemberRoleMember)
		self.signIn(self.first, lateUserId, server.NowUtc().Add(-10*24*time.Hour))
		changes := map[string]func() error{
			"secret": func() error {
				_, err := SetNetworkIdpSecret(&NetworkIdpSecretArgs{IdpId: self.first.IdpId, ClientSecret: "x"}, self.owner)
				return err
			},
			"remove": func() error {
				_, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.first.IdpId}, self.owner)
				return err
			},
			"required": func() error {
				_, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: false}, self.owner)
				return err
			},
			"readmit": func() error {
				_, err := ReadmitNetworkMembers(&NetworkMemberReadmitArgs{MemberIds: []server.Id{lateMemberId}}, self.owner)
				return err
			},
		}
		self.signIn(self.first, self.owner.ByJwt.UserId, server.NowUtc().Add(-8*24*time.Hour))
		before := self.actions()
		for what, change := range changes {
			if err := change(); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Errorf("%s by an Owner past their deadline: %v", what, err)
			}
		}
		if secret, err := GetNetworkIdp(ctx, self.first.IdpId).ClientSecret(); err != nil || secret != "first-secret" || !slices.Equal(self.actions(), before) || self.isIn(lateUserId) {
			t.Fatalf("an Owner past their deadline changed something: %v", err)
		}
		// and they are again once they signed in through it
		self.signIn(self.first, self.owner.ByJwt.UserId, server.NowUtc())
		for _, what := range []string{"readmit", "required", "secret", "remove"} {
			if err := changes[what](); err != nil {
				t.Errorf("%s by a live Owner: %v", what, err)
			}
		}
	})
}

// A sign-in by an address's code is refused and offered a repair like the others,
// and the repair spends the code: the same one gives no second.
func TestAnOwnersCodeIsRefusedWithOneRepair(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		defer testing_SetNetworkTeamRepairTipLog(func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) { return nil, nil })()
		network := newTestConvertNetwork(t, ctx, "repair-code")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		verify := func(code string) (*AuthVerifyResult, error) {
			return AuthVerify(AuthVerifyArgs{UserAuth: network.userAuth, VerifyCode: code}, clientSession)
		}
		newCode := func() string {
			t.Helper()
			code, err := AuthVerifyCreateCode(AuthVerifyCreateCodeArgs{UserAuth: network.userAuth}, clientSession)
			if err != nil || code.VerifyCode == nil {
				t.Fatalf("a code: %v", err)
			}
			return *code.VerifyCode
		}
		for _, sql := range []string{
			`UPDATE network_team SET sso_required = true WHERE network_id = $1`,
			// past their window, with nothing required
			`UPDATE network_team SET sso_required = false WHERE network_id = $1`,
		} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, network.networkId))
				if strings.Contains(sql, "false") {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE network_id = $1`, network.networkId, server.NowUtc().Add(-time.Hour)))
				}
			})
			code := newCode()
			result, err := verify(code)
			var offered *TeamRepairOfferedError
			if result != nil || !session.IsTeamSsoRequired(err) || !errors.As(err, &offered) || offered.Repair == nil {
				t.Fatalf("the Owner's code: %v", err)
			}
			if result, err := verify(code); err != nil || result == nil || result.Error == nil || result.Network != nil {
				t.Fatalf("the same code again: %v %+v", err, result)
			}
		}
		// nobody else's code buys one, or is spent
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, network.networkId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2, reauth_deadline = NULL WHERE network_id = $1`, network.networkId, string(NetworkMemberRoleAdmin)))
		})
		code := newCode()
		for range 2 {
			var offered *TeamRepairOfferedError
			if result, err := verify(code); result != nil || !session.IsTeamSsoRequired(err) || errors.As(err, &offered) {
				t.Fatalf("a former Owner's code: %v", err)
			}
		}
	})
}

// Each of the three changes, and the read that shows the IdPs, runs once by a
// command that its Owner agreed to: a replay answers the first and changes
// nothing, whatever changed since. A command that is refused at the door spends
// nothing: another scope's, an Admin's, one of an Owner past their deadline, and
// one whose secret is not the one that was agreed to.
func TestAnOwnersCommandChangesTheProvidersOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		command := func(caller *session.ClientSession, jti string) *session.ClientSession {
			return testAdminCommandSession(t, ctx, caller, []string{"all"}, jti)
		}
		newJti := func() string { return server.NewId().String() }
		newSecret := func(text string) *sidecar.AdminCommandSecret {
			secret, err := sidecar.NewAdminCommandSecret(rand.Reader, []byte(text))
			if err != nil {
				t.Fatal(err)
			}
			return secret
		}
		requireSecret := func(what string, want string) {
			t.Helper()
			if secret, err := GetNetworkIdp(ctx, self.first.IdpId).ClientSecret(); err != nil || secret != want {
				t.Fatalf("%s: the IdP's secret is not %q: %v", what, want, err)
			}
		}
		requireUnspent := func(what string, jti string) {
			t.Helper()
			if _, found := testAdminTokenUseResult(ctx, jti); found {
				t.Fatalf("%s spent the command", what)
			}
		}

		// who may not: nothing changes, and nothing is spent
		_, _, admin := self.person(t, NetworkMemberRoleAdmin)
		_, _, member := self.person(t, NetworkMemberRoleMember)
		lateOwnerUserId, _, lateOwner := self.person(t, NetworkMemberRoleOwner)
		self.signIn(self.second, lateOwnerUserId, now.Add(-10*24*time.Hour))
		agreed, another := newSecret("second-secret"), newSecret("third-secret")
		secretArgs := func() *NetworkIdpSecretArgs {
			return &NetworkIdpSecretArgs{IdpId: self.first.IdpId, ClientSecretCommitment: agreed.Commitment(), HeaderSecret: agreed.Header()}
		}
		changes := map[string]func(caller *session.ClientSession) error{
			"secret": func(caller *session.ClientSession) error {
				_, err := SetNetworkIdpSecret(secretArgs(), caller)
				return err
			},
			"remove": func(caller *session.ClientSession) error {
				_, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.first.IdpId}, caller)
				return err
			},
			"required": func(caller *session.ClientSession) error {
				_, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{}, caller)
				return err
			},
		}
		for what, change := range changes {
			for who, caller := range map[string]func(jti string) *session.ClientSession{
				"an Admin":                     func(jti string) *session.ClientSession { return command(admin, jti) },
				"a Member":                     func(jti string) *session.ClientSession { return command(member, jti) },
				"an Owner past their deadline": func(jti string) *session.ClientSession { return command(lateOwner, jti) },
				"an Owner's other scope": func(jti string) *session.ClientSession {
					return testAdminCommandSession(t, ctx, self.owner, []string{"auth_keys"}, jti)
				},
				"a token of another member": func(jti string) *session.ClientSession {
					other := command(self.owner, jti)
					other.AdminCommand.MemberId = server.NewId()
					return other
				},
			} {
				jti := newJti()
				if err := change(caller(jti)); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
					t.Fatalf("%s's %s: %v", who, what, err)
				}
				requireUnspent(who+"'s "+what, jti)
			}
		}
		// an agent, a program or a script holds the Owner's key or token, and no command that they agreed to
		ofOwner := func(change func(program *session.ClientSession)) *session.ClientSession {
			byJwt := *self.owner.ByJwt
			program := session.Testing_CreateClientSession(ctx, &byJwt)
			t.Cleanup(program.Cancel)
			change(program)
			return program
		}
		clientId := server.NewId()
		for who, program := range map[string]*session.ClientSession{
			"an API key":            ofOwner(func(program *session.ClientSession) { program.ApiKeyAuthenticated = true }),
			"a device or a sidecar": ofOwner(func(program *session.ClientSession) { program.ByJwt.ClientId = &clientId }),
			"an unsigned identity":  ofOwner(func(program *session.ClientSession) { program.UnsignedIdentity = true }),
			"an OAuth client's token": ofOwner(func(program *session.ClientSession) {
				program.UnsignedIdentity = true
				program.OauthClient = &session.OauthClientUse{NetworkId: self.networkId, Scopes: []string{"all"}}
			}),
		} {
			for what, change := range changes {
				if err := change(program); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
					t.Fatalf("%s: %s: %v", who, what, err)
				}
			}
			if _, err := GetNetworkTeamSettings(program); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Fatalf("%s reads the team's settings: %v", who, err)
			}
		}
		requireSecret("after the refusals", "first-secret")

		// the secret: the one that was agreed to, from its header alone
		jti := newJti()
		for what, args := range map[string]*NetworkIdpSecretArgs{
			"another secret":       {IdpId: self.first.IdpId, ClientSecretCommitment: agreed.Commitment(), HeaderSecret: another.Header()},
			"no secret":            {IdpId: self.first.IdpId, ClientSecretCommitment: agreed.Commitment()},
			"no commitment":        {IdpId: self.first.IdpId, HeaderSecret: agreed.Header()},
			"a secret in the body": {IdpId: self.first.IdpId, ClientSecret: "second-secret", ClientSecretCommitment: agreed.Commitment(), HeaderSecret: agreed.Header()},
		} {
			result, err := SetNetworkIdpSecret(args, command(self.owner, jti))
			if err != nil || result.Error == nil || result.Error.Message != networkIdpSecretNotAgreedMessage || result.Idp != nil {
				t.Fatalf("%s: %v %+v", what, err, result)
			}
		}
		requireUnspent("a secret that was not agreed to", jti)
		requireSecret("after secrets that were not agreed to", "first-secret")
		renewed, err := SetNetworkIdpSecret(secretArgs(), command(self.owner, jti))
		requireIdpChange(t, "the agreed secret", renewed, err, "")
		requireSecret("the agreed one", "second-secret")
		if stored, _ := testAdminTokenUseResult(ctx, jti); bytes.Contains(stored, []byte("second-secret")) || bytes.Contains(stored, []byte(agreed.Header())) {
			t.Fatal("the use's kept answer holds the secret")
		}
		later, err := SetNetworkIdpSecret(&NetworkIdpSecretArgs{IdpId: self.first.IdpId, ClientSecret: "later-secret"}, self.owner)
		requireIdpChange(t, "a later secret", later, err, "")
		replayed, err := SetNetworkIdpSecret(secretArgs(), command(self.owner, jti))
		requireIdpChange(t, "the command again", replayed, err, "")
		requireSecret("the command again", "later-secret")

		// required: a refusal is the command's answer too, which a sign-in after it does not change
		refusedJti, onJti, offJti := newJti(), newJti(), newJti()
		require := func(jti string, required bool, refusal string, holds bool) {
			t.Helper()
			result, err := SetNetworkSsoRequired(&NetworkSsoRequiredArgs{Required: required}, command(self.owner, jti))
			requireIdpChange(t, "required", result, err, refusal)
			if team := GetNetworkTeam(ctx, self.networkId); team.SsoRequired != holds {
				t.Fatalf("required = %t, want %t", team.SsoRequired, holds)
			}
		}
		require(refusedJti, true, networkIdpOwnSignInMessage, false)
		self.signIn(self.first, self.owner.ByJwt.UserId, now)
		require(refusedJti, true, networkIdpOwnSignInMessage, false)
		require(onJti, true, "", true)
		require(offJti, false, "", false)
		require(onJti, true, "", false)

		// the read: an Owner's and an Admin's, as the first one found it
		readJti := newJti()
		read := func(caller *session.ClientSession, jti string) int {
			t.Helper()
			settings, err := GetNetworkTeamSettings(command(caller, jti))
			if err != nil {
				t.Fatalf("the read: %v", err)
			}
			return len(settings.Idp.Providers)
		}
		connect.AssertEqual(t, read(admin, newJti()), 2)
		connect.AssertEqual(t, read(self.owner, readJti), 2)
		memberJti := newJti()
		if _, err := GetNetworkTeamSettings(command(member, memberJti)); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a Member's read: %v", err)
		}
		requireUnspent("a Member's read", memberJti)
		if _, err := GetNetworkTeamSettings(testAdminCommandSession(t, ctx, self.owner, []string{"policy:read"}, newJti())); err == nil {
			t.Fatal("a command of another scope read the team's settings")
		}

		// removed once: the same command leaves the other IdP alone
		removeJti := newJti()
		for range 2 {
			removed, err := RemoveNetworkIdp(&NetworkIdpRemoveArgs{IdpId: self.first.IdpId}, command(self.owner, removeJti))
			requireIdpChange(t, "remove the IdP", removed, err, "")
			if len(removed.Idp.Providers) != 1 || removed.Idp.Providers[0].IdpId != self.second.IdpId || len(removed.LateMembers) != 0 {
				t.Fatalf("after the removal: %+v", removed.Idp)
			}
		}
		connect.AssertEqual(t, read(self.owner, readJti), 2)
		connect.AssertEqual(t, read(self.owner, newJti()), 1)

		for action, count := range map[string]int{
			AdminEventActionIdpSecret: 2, AdminEventActionIdpRemove: 1, AdminEventActionSsoRequiredOn: 1, AdminEventActionSsoRequiredOff: 1,
		} {
			connect.AssertEqual(t, testAdminEventCount(ctx, self.networkId, action), count)
		}

		// and the team's other Owners and Admins are told of each
		told := map[string]bool{}
		for _, notice := range unsentTestNotices(t, ctx, self.networkId, SecurityNetworkAuthorityTemplateName) {
			for _, change := range notice.changes(t) {
				action, _ := change["action"].(string)
				told[action] = true
			}
		}
		for _, action := range []string{SecurityNetworkAuthorityIdpSecret, SecurityNetworkAuthorityIdpRemoved, SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoNotRequired} {
			if !told[action] {
				t.Errorf("nobody was told of %s: %v", action, told)
			}
		}

		// letting people in again and the account's reads are still the person's alone
		if _, err := ReadmitNetworkMembers(&NetworkMemberReadmitArgs{MemberIds: []server.Id{server.NewId()}}, command(self.owner, newJti())); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a command lets people in again: %v", err)
		}
		if _, err := GetAccountNetworks(command(self.owner, newJti())); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a command reads the account's networks: %v", err)
		}
	})
}

// A consent shows a command's body as it is, so each of these routes takes a body
// that says what runs and nothing beside it, and never a secret.
func TestTheProvidersCommandsSayWhatTheyDo(t *testing.T) {
	idpId, commitment, secret := server.NewId().String(), strings.Repeat("0a", 32), "synthetic-idp-secret-4f1e"
	for _, test := range []struct {
		path string
		body string
		ok   bool
	}{
		{"/network/idp-secret", `{"client_secret_commitment":"` + commitment + `","idp_id":"` + idpId + `"}`, true},
		{"/network/idp-secret", `{"client_secret":"` + secret + `","idp_id":"` + idpId + `"}`, false},
		{"/network/idp-secret", `{"client_secret_commitment":"` + secret + `","idp_id":"` + idpId + `"}`, false},
		{"/network/idp-secret", `{"client_secret":"` + secret + `","client_secret_commitment":"` + commitment + `","idp_id":"` + idpId + `"}`, false},
		{"/network/idp-secret", `{"client_secret_commitment":"` + commitment + `"}`, false},
		{"/network/idp-secret", `{"Client_Secret":"` + secret + `","idp_id":"` + idpId + `"}`, false},
		{"/network/idp-remove", `{"idp_id":"` + idpId + `"}`, true},
		{"/network/idp-remove", `{"IDP_ID":"` + idpId + `"}`, false},
		{"/network/idp-remove", `{"idp_id":"` + server.Id{}.String() + `"}`, false},
		{"/network/idp-remove", `{"idp_id":null}`, false},
		{"/network/idp-remove", `{"idp_id":"` + idpId + `","note":"x"}`, false},
		{"/network/idp-remove", `{"idp_id":"` + idpId + `","plan":true}`, true},
		{"/network/idp-remove", `{"idp_id":"` + idpId + `","plan":false}`, false},
		{"/network/idp-remove", `{"plan":true}`, false},
		{"/network/idp-remove", ``, false},
		{"/network/idp-key", `{"next":false}`, true},
		{"/network/idp-key", `{"next":true}`, true},
		{"/network/idp-key", `{"Next":true}`, false},
		{"/network/idp-key", `{"next":true,"private_key":"` + secret + `"}`, false},
		{"/network/idp-key", `{}`, false},
		{"/network/idp-key-use", `{"key_id":"` + idpId + `"}`, true},
		{"/network/idp-key-use", `{"key_id":"` + server.Id{}.String() + `"}`, false},
		{"/network/idp-key-use", `{"key_id":null}`, false},
		{"/network/idp-key-use", ``, false},
		{"/network/sso-required", `{"required":true}`, true},
		{"/network/sso-required", `{"required":false}`, true},
		{"/network/sso-required", `{"Required":false,"required":true}`, false},
		{"/network/sso-required", `{"required":null}`, false},
		{"/network/sso-required", `{"required":"false"}`, false},
		{"/network/sso-required", `{}`, false},
		{"/network/sso-required", ``, false},
		{"/network/sso-required", `[]`, false},
	} {
		if !session.AdminCommandRouteRegistered("POST", test.path) {
			t.Fatalf("%s takes no command", test.path)
		}
		err := session.CheckAdminCommandBody("POST", test.path, []byte(test.body))
		if (err == nil) != test.ok {
			t.Errorf("%s with %s: %v", test.path, test.body, err)
		}
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the refusal names the secret: %v", test.path, err)
		}
	}
	if err := session.CheckAdminCommandBody("GET", "/network/team-settings", []byte(`{"after":"x"}`)); err == nil {
		t.Error("the read takes a body that it doesn't use")
	}
	if session.AdminCommandRouteRegistered("POST", "/network/member-readmit") || session.AdminCommandRouteRegistered("GET", "/account/networks") {
		t.Error("a command reaches a route that is the person's own")
	}
}
