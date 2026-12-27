//go:build sidecar_pending

package model

// Which team an invite is for (network_invite_read.go), on Postgres with MG1 and MG6: the whole bearer opens it and nothing else does,
// every bearer that opens nothing gets one answer, and a read changes nothing.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func (self *inviteFixture) read(t testing.TB, bearer string) *ReadNetworkMemberInviteResult {
	t.Helper()
	result, err := self.invites.read(self.ctx, &ReadNetworkMemberInviteArgs{InviteBearer: bearer})
	if err != nil {
		t.Fatalf("the read: %v", err)
	}
	return result
}

func (self *inviteFixture) requireUnread(t testing.TB, name string, bearer string, code string) {
	t.Helper()
	result := self.read(t, bearer)
	if result.Error == nil || result.Error.Code != code || networkInviteCode(result.Error.Message) != code {
		t.Errorf("%s: %+v", name, result.Error)
	}
	// nothing beside the refusal
	result.Error = nil
	connect.AssertEqual(t, *result, ReadNetworkMemberInviteResult{})
}

// The team, the role, who invites and the end, before anybody signs in, and never whose invite it is.
func TestAnInviteSaysWhichTeamItIsFor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		const ownerEmail = "owner@example.com"
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET email = $1 WHERE member_id = $2`, ownerEmail, self.ownerMemberId))
		})
		created := self.invite(t, inviteeEmail, NetworkMemberRoleAdmin)
		result := self.read(t, created.InviteBearer)
		if result.Error != nil || result.ExpireTime == nil {
			t.Fatalf("the read: %+v", result)
		}
		connect.AssertEqual(t, result.NetworkName, self.owner.ByJwt.NetworkName)
		connect.AssertEqual(t, result.InvitedRole, NetworkMemberRoleAdmin)
		connect.AssertEqual(t, result.InviterEmail, ownerEmail)
		connect.AssertEqual(t, result.Accepted, false)
		if left := result.ExpireTime.Sub(self.now); left < 6*24*time.Hour || 8*24*time.Hour < left {
			t.Errorf("the end: %v", result.ExpireTime)
		}
		if strings.Contains(strings.ToLower(fmt.Sprintf("%+v", *result)), strings.ToLower(inviteeEmail)) {
			t.Error("the answer names whose invite it is")
		}

		// reading spent nothing
		if joined, err := self.accept(created, invitee); err != nil || joined.Error != nil {
			t.Fatalf("the accept: %v %+v", err, joined)
		}
		if again := self.read(t, created.InviteBearer); again.Error != nil || !again.Accepted {
			t.Errorf("the same invite after its person joined: %+v", again)
		}
	})
}

// A wrong secret, an unknown id, a cut bearer, one taken back, one whose maker is gone and one whose person was removed are told apart by
// nobody. An ended one says so to whoever has the whole bearer, and its row stays.
func TestAnInviteOpensToItsWholeBearerAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		admin, _, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		created := self.invite(t, email, NetworkMemberRoleMember)
		byAdmin := self.inviteBy(t, adminCaller, "other@example.com")
		_, secret, _ := parseNetworkInviteBearer(created.InviteBearer)
		wrong := append([]byte{}, secret...)
		wrong[0] ^= 1
		for name, bearer := range map[string]string{
			"none":           "",
			"a cut one":      created.InviteBearer[:len(created.InviteBearer)-1],
			"with a tail":    created.InviteBearer + "#ur-invite-join",
			"a wrong secret": networkInviteBearer(*created.InviteId, wrong),
			"an unknown id":  networkInviteBearer(server.NewId(), secret),
			"another's":      networkInviteBearer(*byAdmin.InviteId, secret),
		} {
			self.requireUnread(t, name, bearer, NetworkInviteCodeInvalid)
		}
		if result := self.read(t, byAdmin.InviteBearer); result.Error != nil {
			t.Fatalf("the admin's invite: %+v", result.Error)
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET role = $1 WHERE member_id = $2`, string(NetworkMemberRoleAuditor), admin.MemberId))
		})
		self.requireUnread(t, "its maker may invite nobody any more", byAdmin.InviteBearer, NetworkInviteCodeInvalid)

		if joined, err := self.accept(created, person); err != nil || joined.Error != nil {
			t.Fatalf("the accept: %v %+v", err, joined)
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_member WHERE network_id = $1 AND user_id = $2`, self.teamNetworkId, person.ByJwt.UserId))
		})
		self.requireUnread(t, "spent, and its person is gone", created.InviteBearer, NetworkInviteCodeInvalid)

		ended := self.invite(t, "late@example.com", NetworkMemberRoleMember)
		_, endedSecret, _ := parseNetworkInviteBearer(ended.InviteBearer)
		endedSecret[0] ^= 1
		self.now = self.now.Add(8 * 24 * time.Hour)
		self.requireUnread(t, "ended", ended.InviteBearer, NetworkInviteCodeExpired)
		self.requireUnread(t, "ended, with a wrong secret", networkInviteBearer(*ended.InviteId, endedSecret), NetworkInviteCodeInvalid)
		connect.AssertEqual(t, self.held(t, ended), true)
	})
}

// Every refusal of an accept has its code.
func TestEveryRefusalOfAnInviteHasACode(t *testing.T) {
	seen := map[string]bool{}
	for _, message := range []string{
		networkInviteInvalidMessage, networkInviteExpiredMessage, networkInviteOtherEmailMessage, networkInviteInviterSignInMessage,
		networkInviteAlreadyMemberMessage, networkInviteKeysUsedMessage,
	} {
		code := networkInviteCode(message)
		if code == "" || seen[code] {
			t.Errorf("%q: %q", message, code)
		}
		seen[code] = true
	}
}
