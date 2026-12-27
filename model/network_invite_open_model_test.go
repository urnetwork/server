//go:build sidecar_pending

package model

// A team's open invites and taking one back (network_invite_open_model.go), on Postgres with MG6: who sees which, who
// takes which back, what a link is worth afterwards, and an acceptance and a taking back that meet.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A member of the fixture's team as role, whom the team's own roles give rights beside it.
func (self *inviteFixture) memberWith(t testing.TB, label string, role NetworkMemberRole, rights sidecar.MemberRights) *session.ClientSession {
	t.Helper()
	member, _, caller := self.member(t, label, role)
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET rights = $2 WHERE member_id = $1`, member.MemberId, int64(rights)))
	})
	return caller
}

func (self *inviteFixture) takeBack(created *CreateNetworkMemberInviteResult, caller *session.ClientSession) (*RevokeNetworkMemberInviteResult, error) {
	return self.invites.revoke(&RevokeNetworkMemberInviteArgs{InviteId: *created.InviteId}, caller)
}

// Whoever may invite as a role sees the open invites to it and takes one back; nobody else learns of them. Neither the
// admin events, nor a printed invite, nor a refusal has an address.
func TestWhoSeesAndTakesBackOpenInvites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		people := self.memberWith(t, "people", NetworkMemberRoleMember, sidecar.MemberRightRead|sidecar.MemberRightPeople)
		apiKey := session.Testing_CreateClientSession(self.ctx, self.owner.ByJwt)
		apiKey.ApiKeyAuthenticated = true
		clientJwt := *self.owner.ByJwt
		clientId := server.NewId()
		clientJwt.ClientId = &clientId
		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")

		addresses := map[NetworkMemberRole]string{
			NetworkMemberRoleOwner: "owner@example.com", NetworkMemberRoleBillingAdmin: "billing@example.com",
			NetworkMemberRoleAdmin: "admin@example.com", NetworkMemberRoleMember: "member@example.com",
		}
		created := map[NetworkMemberRole]*CreateNetworkMemberInviteResult{}
		for role, address := range addresses {
			created[role] = self.invite(t, address, role)
		}
		for _, test := range []struct {
			name   string
			caller *session.ClientSession
			// the roles whose invites it sees and takes back
			roles []NetworkMemberRole
		}{
			{name: "an Owner", caller: self.owner, roles: []NetworkMemberRole{NetworkMemberRoleOwner, NetworkMemberRoleBillingAdmin, NetworkMemberRoleAdmin, NetworkMemberRoleMember}},
			{name: "an Admin", caller: self.memberWith(t, "admin", NetworkMemberRoleAdmin, 0), roles: []NetworkMemberRole{NetworkMemberRoleAdmin, NetworkMemberRoleMember}},
			{name: "the right to people", caller: people, roles: []NetworkMemberRole{NetworkMemberRoleMember}},
			{name: "a Member", caller: self.memberWith(t, "member", NetworkMemberRoleMember, 0)},
			{name: "a Billing admin", caller: self.memberWith(t, "billing", NetworkMemberRoleBillingAdmin, 0)},
			{name: "the right to devices", caller: self.memberWith(t, "devices", NetworkMemberRoleMember, sidecar.MemberRightRead|sidecar.MemberRightDevices)},
			{name: "an API key", caller: apiKey},
			{name: "a client", caller: session.Testing_CreateClientSession(self.ctx, &clientJwt)},
			{name: "another network's owner", caller: stranger},
		} {
			sees, wants := []string{}, []string{}
			for _, role := range test.roles {
				wants = append(wants, addresses[role])
			}
			result, err := self.invites.list(&GetNetworkMemberInvitesArgs{}, test.caller)
			if (err != nil) != (len(wants) == 0) || err != nil && !strings.HasPrefix(err.Error(), "403 ") {
				t.Errorf("%s lists: %v", test.name, err)
			}
			if err == nil {
				for _, invite := range result.Invites {
					sees = append(sees, invite.Email)
				}
			}
			slices.Sort(sees)
			slices.Sort(wants)
			if !slices.Equal(sees, wants) {
				t.Errorf("%s sees %v, want %v", test.name, sees, wants)
			}
			for role, invite := range created {
				events := len(self.eventActions(t))
				result, err := self.takeBack(invite, test.caller)
				if !slices.Contains(test.roles, role) {
					if err == nil || !strings.HasPrefix(err.Error(), "403 ") || strings.Contains(err.Error(), "@") || !self.held(t, invite) || len(self.eventActions(t)) != events {
						t.Errorf("%s takes back an invite as %s: %+v, %v", test.name, role, result, err)
					}
					continue
				}
				if err != nil || result.Error != nil || self.held(t, invite) {
					t.Errorf("%s takes back an invite as %s: %+v, %v", test.name, role, result, err)
				}
				if actions := self.eventActions(t); len(actions) != events+1 || actions[events] != AdminEventActionMemberInviteRevoke {
					t.Errorf("%s: the admin events %v", test.name, actions)
				}
				// a second time, as after an answer that was lost
				if again, err := self.takeBack(invite, test.caller); err != nil || again.Error == nil || again.Error.Code != NetworkInviteRevokeCodeNotOpen {
					t.Errorf("%s takes it back again: %+v, %v", test.name, again, err)
				}
				created[role] = self.invite(t, addresses[role], role)
			}
		}

		// what one invite says
		result, err := self.invites.list(&GetNetworkMemberInvitesArgs{}, people)
		if err != nil || len(result.Invites) != 1 {
			t.Fatalf("one invite: %+v, %v", result, err)
		}
		invite, made := result.Invites[0], created[NetworkMemberRoleMember]
		if invite.InviteId != *made.InviteId || invite.Role != NetworkMemberRoleMember || invite.InviterMemberId == nil || *invite.InviterMemberId != self.ownerMemberId ||
			!invite.ExpireTime.Equal(*made.ExpireTime) {
			t.Errorf("the invite: %+v", *invite)
		}
		if text := fmt.Sprintf("%v %+v %#v", invite, invite, invite); strings.Contains(text, "@") {
			t.Errorf("a printed invite: %s", text)
		}
		fields := map[string]json.RawMessage{}
		if encoded, err := json.Marshal(invite); err != nil || json.Unmarshal(encoded, &fields) != nil || len(fields) != 5 {
			t.Errorf("more than the id, the address, the role, the inviter and the end: %s, %v", encoded, err)
		}
	})
}

// A page ends at the limit and the next one goes on after it. An invite that ended or that was accepted is none of them.
func TestOpenInvitesArePagedAndOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		accepted := self.invite(t, email, NetworkMemberRoleMember)
		if result, err := self.accept(accepted, person); err != nil || result.Error != nil {
			t.Fatalf("the acceptance: %v %+v", err, result)
		}
		self.now = self.now.Add(-8 * 24 * time.Hour)
		ended := self.invite(t, "late@example.com", NetworkMemberRoleMember)
		self.now = self.now.Add(8 * 24 * time.Hour)
		want := []string{}
		for i := range 5 {
			want = append(want, fmt.Sprintf("person%d@example.com", i))
			self.invite(t, want[i], NetworkMemberRoleMember)
		}
		settings := *self.invites.settings
		settings.ReadLimit = 2
		self.invites.settings = &settings
		emails, args, pages := []string{}, &GetNetworkMemberInvitesArgs{}, 0
		for more := true; more; pages += 1 {
			result, err := self.invites.list(args, self.owner)
			if err != nil || len(result.Invites) == 0 || 2 < len(result.Invites) {
				t.Fatalf("page %d: %+v, %v", pages, result, err)
			}
			for _, invite := range result.Invites {
				emails = append(emails, invite.Email)
				args.After = &invite.InviteId
			}
			more = result.More
		}
		slices.Sort(emails)
		if pages != 3 || !slices.Equal(emails, want) {
			t.Errorf("%d pages: %v", pages, emails)
		}

		for name, test := range map[string]struct {
			invite *CreateNetworkMemberInviteResult
			code   string
		}{
			"an accepted invite": {accepted, NetworkInviteRevokeCodeAccepted},
			"an ended invite":    {ended, NetworkInviteRevokeCodeNotOpen},
		} {
			if result, err := self.takeBack(test.invite, self.owner); err != nil || result.Error == nil || result.Error.Code != test.code || strings.Contains(result.Error.Message, "@") {
				t.Errorf("%s: %+v, %v", name, result, err)
			}
		}
		if GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.ByJwt.UserId) == nil {
			t.Error("the person who accepted is in the team no more")
		}
		// another network's Owner takes back none of this one's
		other, open := newInviteFixture(t), self.invite(t, "open@example.com", NetworkMemberRoleMember)
		if result, err := other.takeBack(open, other.owner); err != nil || result.Error == nil || result.Error.Code != NetworkInviteRevokeCodeNotOpen || !self.held(t, open) {
			t.Errorf("another network's invite: %+v, %v", result, err)
		}
	})
}

// A taken back invite is refused at once, and so is its link that was opened before. Where the acceptance and the
// taking back meet, the one that has the invite first is whole and the other is told so.
func TestATakenBackInviteLetsNobodyIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		ctx, cancel := context.WithTimeout(self.ctx, 30*time.Second)
		defer cancel()
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")

		// the link was opened: the person holds it and hasn't accepted
		created := self.invite(t, email, NetworkMemberRoleAdmin)
		if result, err := self.takeBack(created, self.owner); err != nil || result.Error != nil {
			t.Fatalf("taken back: %+v, %v", result, err)
		}
		self.requireNoWayIn(t, "a taken back invite", created, person, networkInviteInvalidMessage)

		// the acceptance reads the invite and waits, since it is taken back and not committed yet
		created = self.invite(t, email, NetworkMemberRoleMember)
		held, commit, taken := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		// a transaction that conflicts runs again
		hold := sync.OnceFunc(func() { close(held) })
		go func() {
			var raised error
			server.HandleError(func() {
				server.Tx(ctx, func(tx server.PgTx) {
					networkInviteForUpdateInTx(ctx, tx, *created.InviteId)
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite WHERE invite_id = $1`, *created.InviteId))
					hold()
					<-commit
				})
			}, func(err error) { raised = err })
			taken <- raised
		}()
		select {
		case <-held:
		case err := <-taken:
			t.Fatalf("the taking back ended before its commit: %v", err)
		}
		refused := make(chan struct{})
		go func() {
			defer close(refused)
			self.requireNoWayIn(t, "taken back first", created, person, networkInviteInvalidMessage)
		}()
		requireInviteLockWait(t, ctx)
		close(commit)
		if err := <-taken; err != nil {
			t.Fatal(err)
		}
		<-refused

		// both at once: the person is in and the taking back is told so, or they are out and nothing of it stands
		for i := range 10 {
			_, _, email, person := testTeamPersonalNetwork(t, self.ctx, fmt.Sprintf("racer%d", i))
			created := self.invite(t, email, NetworkMemberRoleMember)
			var accepted *AcceptNetworkMemberInviteResult
			var revoked *RevokeNetworkMemberInviteResult
			var acceptErr, revokeErr error
			start, group := make(chan struct{}), sync.WaitGroup{}
			group.Go(func() {
				<-start
				accepted, acceptErr = self.accept(created, person)
			})
			group.Go(func() {
				<-start
				revoked, revokeErr = self.takeBack(created, self.owner)
			})
			close(start)
			group.Wait()
			if acceptErr != nil || revokeErr != nil {
				t.Fatalf("race %d: %v, %v", i, acceptErr, revokeErr)
			}
			in := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.ByJwt.UserId) != nil
			switch {
			case in && accepted.Error == nil && revoked.Error != nil && revoked.Error.Code == NetworkInviteRevokeCodeAccepted:
			case !in && accepted.Error != nil && accepted.Error.Message == networkInviteInvalidMessage && revoked.Error == nil && !self.held(t, created):
			default:
				t.Errorf("race %d: in the team %t, the acceptance %+v, the taking back %+v", i, in, accepted.Error, revoked.Error)
			}
		}
	})
}

// `ur admin members`'s token reads one page or takes one invite back, once; its replay answers the same and does
// nothing. A token without the whole scope does neither, and a refused one stays unspent.
func TestOpenInvitesByACommand(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		first, second := self.invite(t, "first@example.com", NetworkMemberRoleMember), self.invite(t, "second@example.com", NetworkMemberRoleMember)
		command := func(caller *session.ClientSession, scope string) *session.ClientSession {
			clientSession := session.Testing_CreateClientSession(self.ctx, caller.ByJwt)
			clientSession.UnsignedIdentity = true
			clientSession.AdminCommand = &session.AdminCommandUse{
				NetworkId: self.teamNetworkId, MemberId: *caller.ByJwt.MemberId, Jti: "open-" + server.NewId().String(), Cmd: "a command digest",
				Scopes: []string{scope}, ExpireTime: self.now.Add(time.Hour),
			}
			return clientSession
		}
		read, take := command(self.owner, networkInviteAdminScope), command(self.owner, networkInviteAdminScope)
		for _, name := range []string{"first", "again"} {
			page, err := self.invites.list(&GetNetworkMemberInvitesArgs{After: first.InviteId}, read)
			if err != nil || len(page.Invites) != 1 || page.Invites[0].InviteId != *second.InviteId {
				t.Errorf("a page by a command, %s: %+v, %v", name, page, err)
			}
			if result, err := self.takeBack(second, take); err != nil || result.Error != nil || self.held(t, second) {
				t.Errorf("taken back by a command, %s: %+v, %v", name, result, err)
			}
		}
		if result, err := self.takeBack(first, command(self.owner, "auth_keys")); err == nil || result != nil {
			t.Errorf("another scope: %+v, %v", result, err)
		}
		refused := command(self.memberWith(t, "member", NetworkMemberRoleMember, 0), networkInviteAdminScope)
		if result, err := self.takeBack(first, refused); err == nil || result != nil || testInviteUseCount(t, self, refused) != 0 {
			t.Errorf("a Member's command: %+v, %v", result, err)
		}
		if !self.held(t, first) {
			t.Error("the first invite is gone")
		}

		for body, ok := range map[string]bool{
			``: true, `{}`: true, `{"after":"` + first.InviteId.String() + `"}`: true,
			`{"after":""}`: false, `{"email":"first@example.com"}`: false, `[]`: false,
		} {
			if _, err := NetworkMemberInvitesCommandArgs([]byte(body)); (err == nil) != ok || err != nil && strings.Contains(err.Error(), "@") {
				t.Errorf("%q: %v", body, err)
			}
		}
	})
}
