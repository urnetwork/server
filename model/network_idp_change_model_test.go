//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A team with an Owner, a second Owner, an Admin and members, and two IdPs, the
// first of which it uses.
type idpChangeFixture struct {
	ctx           context.Context
	networkId     server.Id
	owner         *session.ClientSession
	first, second *NetworkIdp
}

func newIdpChangeFixture(t testing.TB) *idpChangeFixture {
	t.Helper()
	ctx := t.Context()
	networkId, owner := newTestIdpTeam(t, ctx)
	t.Cleanup(Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{5}, 32)))
	testWriteTeamDomain(ctx, networkId, "team.example")
	self := &idpChangeFixture{ctx: ctx, networkId: networkId, owner: owner}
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
		_, err := ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &NetworkOidcIdentity{Sub: userId.String(), Email: "person@team.example", EmailVerified: true}, &userId, at, DefaultNetworkIdpSettings())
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
	case refusal != "" && (result.Error == nil || result.Error.Message != refusal || result.Idp != nil):
		t.Fatalf("%s: %+v, want the refusal %q", what, result, refusal)
	}
}

// An Owner renews an IdP's secret, requires the IdP once they signed in through
// it, and removes it. The team's page names the one its sign-ins go to. Whom only
// the removed one signed in stays in if they were in, and out if they were out;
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
		if used := usedOf(renewed.Idp); !slices.Equal(used, []server.Id{self.first.IdpId}) || len(renewed.Idp.Providers) != 2 {
			t.Fatalf("the used IdPs are %v of %d", used, len(renewed.Idp.Providers))
		}
		if at := NetworkSsoIdpOfEmail(ctx, "person@team.example"); at == nil || *at != self.first.IdpId {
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
		self.signIn(self.first, ownerUserId, now.Add(-8*24*time.Hour))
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
		if member := GetNetworkMemberOfUser(ctx, self.networkId, inUserId); !self.isIn(inUserId) || member.ReauthDeadline != nil {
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
	repairs.tipState = func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) { return nil, nil }
	return repairs
}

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
		tipState := repairs.tipState
		repairs.tipState = func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			return nil, errors.New("the log does not read")
		}
		if _, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: NetworkTeamRepairRead}, ctx); err == nil || !strings.HasPrefix(err.Error(), "503 ") {
			t.Fatalf("a repair with no log: %v", err)
		}
		if repair, err := repairs.give(ctx, self.networkId, ownerUserId); err == nil || repair != nil {
			t.Fatalf("a repair was given with no log: %v", err)
		}
		// a log that has begun and names the member as nobody
		repairs.tipState = func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			return &sidecar.ConfigState{}, nil
		}
		if given(ownerUserId) {
			t.Fatal("a repair was given to an Owner whom the log does not name")
		}
		if result, err := repairs.repair(&NetworkTeamRepairArgs{Token: repair.Token, Action: NetworkTeamRepairRead}, ctx); err != nil || result.Error == nil || result.Error.Code != NetworkTeamRepairErrorExpired {
			t.Fatalf("a repair of an Owner whom the log does not name: %v %+v", err, result)
		}
		repairs.tipState = tipState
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
		if read := run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRead}, ""); len(read.Idp.Providers) != 2 || !read.Idp.SsoRequired || len(read.Done) != 0 {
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
		if err != nil || strings.Contains(string(wire), lateMemberId.String()) || strings.Contains(string(wire), "late") || strings.Contains(string(wire), "team.example") {
			t.Fatalf("the repair's answer tells of the team's people: %s", wire)
		}
		run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairRemove, IdpId: &self.second.IdpId}, NetworkTeamRepairErrorUsed)
		if done := run(&NetworkTeamRepairArgs{Token: token, Action: NetworkTeamRepairNotRequire}, "").Done; len(done) != 3 {
			t.Fatalf("done %v", done)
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
		defer Testing_SetNetworkTeamRepairTipState(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) { return nil, nil })()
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
