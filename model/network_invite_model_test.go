//go:build sidecar_pending

package model

// §7.5's invitations (network_invite_model.go; TEAM-M6-04), which need MG6: an Owner's invite, its acceptance by the
// invited email's person, and every refusal the route owes, with the team tier stubbed on for the invites and a Team
// grant for the seats, which are counted by the tier the database holds.

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A team, its Owner's member credential, and the invites with the team tier on at a clock the test moves.
type inviteFixture struct {
	ctx           context.Context
	teamNetworkId server.Id
	ownerUserId   server.Id
	ownerMemberId server.Id
	owner         *session.ClientSession
	now           time.Time
	invites       *networkInvites
}

func newInviteFixture(t testing.TB) *inviteFixture {
	t.Helper()
	ctx := context.Background()
	_, restore := Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
	_, ownerUserId, _, personal := testTeamPersonalNetwork(t, ctx, "invite-owner")
	created := createTestTeam(t, testNetworkTeams(server.NowUtc), personal, testTeamName("invite-team"))
	self := &inviteFixture{
		ctx:           ctx,
		teamNetworkId: *created.NetworkId,
		ownerUserId:   ownerUserId,
		ownerMemberId: *created.MemberId,
		now:           server.NowUtc(),
	}
	testPutTeamTier(ctx, self.teamNetworkId, self.now)
	self.owner = session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId:   self.teamNetworkId,
		UserId:      ownerUserId,
		NetworkName: created.NetworkName,
		MemberId:    &self.ownerMemberId,
	})
	self.invites = &networkInvites{
		settings: DefaultNetworkInviteSettings(),
		now:      func() time.Time { return self.now },
		tierOf: func(ctx context.Context, networkId server.Id) NetworkTier {
			return NetworkTierTeam
		},
		// the team's log has not begun
		tipState: func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) { return nil, nil },
	}
	return self
}

// Invites email to the team as role, failing the test on a refusal.
func (self *inviteFixture) invite(t testing.TB, email string, role NetworkMemberRole) *CreateNetworkMemberInviteResult {
	t.Helper()
	result, err := self.invites.create(&CreateNetworkMemberInviteArgs{Email: email, Role: role, ExpireDays: 7}, self.owner)
	if err != nil || result.Error != nil || result.InviteId == nil || result.InviteBearer == "" {
		t.Fatalf("the invite: %v %+v", err, result.Error)
	}
	return result
}

// The invite's row: whether it is there, and its email and role.
func (self *inviteFixture) inviteRow(t testing.TB, inviteId server.Id) (found bool, email string, role string, tokenSha256 []byte) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `SELECT email, role, token_sha256 FROM network_invite WHERE invite_id = $1`, inviteId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&email, &role, &tokenSha256))
				found = true
			}
		})
	})
	return
}

// The team's admin event actions, in order.
func (self *inviteFixture) eventActions(t testing.TB) []string {
	t.Helper()
	actions := []string{}
	for _, event := range GetNetworkAdminEvents(self.ctx, self.teamNetworkId, 0, 100) {
		actions = append(actions, event.Action)
	}
	return actions
}

// An Owner invites an email as a role: the row holds the email lowercased and only the SHA-256 of the bearer's
// secret; the invited person accepts with its own sign-in and joins as a member, answered the invite's role for the
// admitting device; the invite is spent, and both steps are admin events.
func TestMemberInviteCreateAndAccept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, inviteeUserId, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")

		created := self.invite(t, "  "+strings.ToUpper(inviteeEmail)+" ", NetworkMemberRoleAdmin)
		found, email, role, tokenSha256 := self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, email, strings.ToLower(inviteeEmail))
		connect.AssertEqual(t, role, string(NetworkMemberRoleAdmin))
		inviteId, secret, ok := parseNetworkInviteBearer(created.InviteBearer)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, inviteId, *created.InviteId)
		secretSha256 := sha256.Sum256(secret)
		connect.AssertEqual(t, tokenSha256, secretSha256[:])
		connect.AssertEqual(t, created.ExpireTime.Sub(self.now.UTC().Truncate(time.Microsecond)), 7*24*time.Hour)
		connect.AssertEqual(t, strings.Contains(created.String()+created.GoString(), created.InviteBearer), false)

		accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
		connect.AssertEqual(t, err, nil)
		if accepted.Error != nil {
			t.Fatalf("the accept: %+v", accepted.Error)
		}
		connect.AssertEqual(t, *accepted.NetworkId, self.teamNetworkId)
		connect.AssertEqual(t, accepted.InvitedRole, NetworkMemberRoleAdmin)
		member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, inviteeUserId)
		connect.AssertEqual(t, member != nil, true)
		connect.AssertEqual(t, member.MemberId, *accepted.MemberId)
		// the role comes from the config repo, never the invite (TEAM-M6-03)
		connect.AssertEqual(t, member.Role, NetworkMemberRoleMember)
		connect.AssertEqual(t, member.Pending, false)
		// spent: it no longer holds the person's email
		_, email, _, _ = self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, email, "")
		connect.AssertEqual(t, accepted.AuthKey, "")

		actions := self.eventActions(t)
		connect.AssertEqual(t, actions[len(actions)-2:], []string{AdminEventActionMemberInviteCreate, AdminEventActionMemberAdd})

		// the same person again, after an answer they lost: the same membership, and no second event. Nobody else finds it
		again, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again, accepted)
		connect.AssertEqual(t, again.InvitedRole, NetworkMemberRoleAdmin)
		connect.AssertEqual(t, self.eventActions(t), actions)
		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")
		other, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, stranger)
		connect.AssertEqual(t, err, nil)
		if other.NetworkId != nil || other.Error == nil || other.Error.Message != networkInviteInvalidMessage {
			t.Fatalf("a spent invite answered another person: %+v", other.Error)
		}
		// nor does the person once they are out
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_member WHERE member_id = $1`, member.MemberId))
		})
		removed, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
		connect.AssertEqual(t, err, nil)
		if removed.NetworkId != nil || removed.Error == nil || removed.Error.Message != networkInviteInvalidMessage {
			t.Fatalf("a spent invite let a removed person back in: %+v", removed.Error)
		}
	})
}

// A person whose first IdP sign-in left them pending joins by the invite an admin device issues to their email (§7.6):
// the same membership, no longer pending, with its reauthentication deadline kept, which then signs in. The invite is
// spent, and a member who is in already is still refused.
func TestMemberInviteAdmitsAPendingMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, inviteeUserId, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		testWriteTeamDomain(self.ctx, self.teamNetworkId, NetworkSsoDomainOfEmail(inviteeEmail))
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(self.ctx, self.teamNetworkId), NetworkId: self.teamNetworkId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		settings := DefaultNetworkIdpSettings()
		login, err := func() (login *NetworkSsoLogin, err error) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				login, err = ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &NetworkOidcIdentity{Sub: "employee-7", Email: inviteeEmail, EmailVerified: true}, &inviteeUserId, self.now, settings)
			})
			return
		}()
		if err != nil || !login.Pending {
			t.Fatalf("the first IdP sign-in: %v %+v", err, login)
		}

		created := self.invite(t, inviteeEmail, NetworkMemberRoleAuditor)
		accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
		if err != nil || accepted.Error != nil {
			t.Fatalf("the pending person's accept: %v %+v", err, accepted.Error)
		}
		connect.AssertEqual(t, *accepted.MemberId, login.MemberId)
		connect.AssertEqual(t, accepted.InvitedRole, NetworkMemberRoleAuditor)
		member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, inviteeUserId)
		if member == nil || member.Pending || member.MemberId != login.MemberId || member.Role != NetworkMemberRoleMember {
			t.Fatalf("the admitted membership: %+v", member)
		}
		if member.ReauthDeadline == nil || !member.ReauthDeadline.After(self.now) || ResolveNetworkSignIn(self.ctx, inviteeUserId, self.teamNetworkId, self.now) == nil {
			t.Fatalf("the admitted member does not sign in within its window: %+v", member.ReauthDeadline)
		}
		// spent: the row stays for its person alone, without their address
		found, spentEmail, _, _ := self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, found, true)
		connect.AssertEqual(t, spentEmail, "")

		second := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		again, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: second.InviteBearer}, invitee)
		if err != nil || again.Error == nil || again.Error.Code != NetworkInviteCodeAlreadyMember || again.Error.Message != networkInviteAlreadyMemberMessage ||
			again.NetworkId == nil || *again.NetworkId != self.teamNetworkId || again.MemberId != nil || again.AuthKey != "" {
			t.Fatalf("a member who is in already: %v, the team %v, the member %v, %+v", err, again.NetworkId, again.MemberId, again.Error)
		}
	})
}

// The refusals: who may invite, the tier, the invite's fields; and at the accept, another email's person, a client
// token, an expired invite, a wrong secret, a malformed bearer and a person already a member. A refusal at the accept
// leaves the invite unspent but for the expired one, which is gone.
func TestMemberInviteRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, invitee := testTeamPersonalNetwork(t, self.ctx, "invitee")
		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")

		requireCreateRefused := func(name string, caller *session.ClientSession, args *CreateNetworkMemberInviteArgs, message string) {
			t.Helper()
			result, err := self.invites.create(args, caller)
			if message == "" {
				if err == nil {
					t.Fatalf("%s: answered %+v", name, result)
				}
				return
			}
			if err != nil || result.Error == nil || result.Error.Message != message {
				t.Fatalf("%s: %v %+v", name, err, result)
			}
		}
		args := func() *CreateNetworkMemberInviteArgs {
			return &CreateNetworkMemberInviteArgs{Email: inviteeEmail, Role: NetworkMemberRoleMember, ExpireDays: 7}
		}
		requireCreateRefused("by a stranger's credential", stranger, args(), "")
		clientId := server.NewId()
		ownerClient := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: self.teamNetworkId, UserId: self.ownerUserId, ClientId: &clientId, MemberId: &self.ownerMemberId})
		requireCreateRefused("by a client token", ownerClient, args(), "")
		noEmail := args()
		noEmail.Email = "no at sign"
		requireCreateRefused("with no email", self.owner, noEmail, networkInviteEmailMessage)
		noRole := args()
		noRole.Role = "chief"
		requireCreateRefused("with no role", self.owner, noRole, networkInviteRoleMessage)
		for _, days := range []int{0, 31} {
			tooLong := args()
			tooLong.ExpireDays = days
			requireCreateRefused("for an invalid life", self.owner, tooLong, "An invite lives 1 to 30 days.")
		}
		personalTier := *self.invites
		personalTier.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier {
			return NetworkTierFree
		}
		for _, caller := range []*session.ClientSession{self.owner, stranger} {
			result, err := personalTier.create(args(), caller)
			quota, ok := err.(*QuotaRefusalError)
			if result != nil || !ok || !quota.Refusal.Upgrade || quota.Refusal.LimitKey != TeamTierLimitKey {
				t.Fatalf("an invite outside the team tier: %v %v", result, err)
			}
		}

		requireAcceptRefused := func(name string, caller *session.ClientSession, bearer string, message string) {
			t.Helper()
			result, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: bearer}, caller)
			if message == "" {
				if err == nil {
					t.Fatalf("%s: answered %+v", name, result)
				}
				return
			}
			if err != nil || result.Error == nil || result.Error.Message != message {
				t.Fatalf("%s: %v %+v", name, err, result)
			}
			// only somebody who is in already is told which team it is
			if named := result.NetworkId != nil; named != (message == networkInviteAlreadyMemberMessage) || named && *result.NetworkId != self.teamNetworkId {
				t.Fatalf("%s: the refusal names the team %v", name, result.NetworkId)
			}
		}
		created := self.invite(t, inviteeEmail, NetworkMemberRoleMember)
		requireAcceptRefused("by another email's person", stranger, created.InviteBearer, networkInviteOtherEmailMessage)
		inviteeClientId := server.NewId()
		inviteeClient := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: invitee.ByJwt.NetworkId, UserId: invitee.ByJwt.UserId, ClientId: &inviteeClientId})
		requireAcceptRefused("by a client token", inviteeClient, created.InviteBearer, "")
		inviteId, _, _ := parseNetworkInviteBearer(created.InviteBearer)
		requireAcceptRefused("with a wrong secret", invitee, networkInviteBearer(inviteId, make([]byte, networkInviteSecretByteCount)), networkInviteInvalidMessage)
		requireAcceptRefused("a malformed bearer", invitee, "ur-invite-nothing", networkInviteInvalidMessage)
		found, _, _, _ := self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, found, true)

		// past its life an invite is refused and gone
		self.now = created.ExpireTime.Add(time.Second)
		requireAcceptRefused("expired", invitee, created.InviteBearer, networkInviteExpiredMessage)
		found, _, _, _ = self.inviteRow(t, *created.InviteId)
		connect.AssertEqual(t, found, false)
		self.now = server.NowUtc()

		// the team's own Owner is already a member: the invite is left unspent
		ownerEmail := ""
		server.Tx(self.ctx, func(tx server.PgTx) {
			if email := networkMemberEmailOfUserInTx(self.ctx, tx, self.ownerUserId); email != nil {
				ownerEmail = *email
			}
		})
		ownerPersonal := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: server.NewId(), UserId: self.ownerUserId})
		forOwner := self.invite(t, ownerEmail, NetworkMemberRoleMember)
		requireAcceptRefused("by a member", ownerPersonal, forOwner.InviteBearer, networkInviteAlreadyMemberMessage)
		found, _, _, _ = self.inviteRow(t, *forOwner.InviteId)
		connect.AssertEqual(t, found, true)
	})
}

// The invite uses the session's exact membership and checks its current state before writing.
func TestMemberInviteRequiresCurrentMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		personalNetworkId, adminUserId, _, _ := testTeamPersonalNetwork(t, self.ctx, "invite-admin")
		admin, caller := joinTestTeamMember(t, self.ctx, self.teamNetworkId, adminUserId, NetworkMemberRoleAdmin)
		args := &CreateNetworkMemberInviteArgs{Email: "invite-recipient@example.com", Role: NetworkMemberRoleMember, ExpireDays: 7}

		created, err := self.invites.create(args, caller)
		if err != nil || created == nil || created.Error != nil || created.InviteId == nil || created.InviteBearer == "" {
			t.Fatalf("the current Admin's invite: %v %v", err, created)
		}
		events := self.eventActions(t)
		if len(events) == 0 || events[len(events)-1] != AdminEventActionMemberInviteCreate {
			t.Fatal("the current Admin's invite recorded no admin event")
		}
		notices := unsentTestNotices(t, self.ctx, self.teamNetworkId, SecurityNetworkAuthorityTemplateName)
		if len(notices) == 0 {
			t.Fatal("the current Admin's invite owed no authority notice")
		}

		requireRefused := func(state string) {
			t.Helper()
			result, err := self.invites.create(args, caller)
			if result != nil || err == nil || err.Error() != "403 "+networkInviteRefusedMessage {
				t.Fatalf("%s: invite answered %v %v", state, result, err)
			}
		}
		caller.ByJwt.MemberId = nil
		requireRefused("missing member id")
		caller.ByJwt.MemberId = &self.ownerMemberId
		requireRefused("membership of another user")
		caller.ByJwt.MemberId = &admin.MemberId
		caller.ByJwt.NetworkId = personalNetworkId
		requireRefused("membership of another network")
		caller.ByJwt.NetworkId = self.teamNetworkId

		use := &session.AdminCommandUse{
			NetworkId:  self.teamNetworkId,
			MemberId:   admin.MemberId,
			Jti:        "invite-" + server.NewId().String(),
			Cmd:        "an invite command",
			Scopes:     []string{networkInviteAdminScope},
			ExpireTime: self.now.Add(time.Hour),
		}
		caller.AdminCommand = use
		caller.UnsignedIdentity = true
		reauthDeadline := self.now.Add(-time.Minute)
		for _, state := range []struct {
			name           string
			role           NetworkMemberRole
			pending        bool
			reauthDeadline *time.Time
		}{
			{name: "pending membership", role: NetworkMemberRoleAdmin, pending: true},
			{name: "reauthentication due", role: NetworkMemberRoleAdmin, reauthDeadline: &reauthDeadline},
			{name: "changed role", role: NetworkMemberRoleMember},
		} {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `
					UPDATE network_member SET role = $2, pending = $3, reauth_deadline = $4 WHERE member_id = $1
				`, admin.MemberId, string(state.role), state.pending, state.reauthDeadline))
			})
			requireRefused(state.name)
		}
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_member WHERE member_id = $1`, admin.MemberId))
		})
		requireRefused("removed membership")

		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_invite WHERE network_id IN ($1, $2)`, self.teamNetworkId, personalNetworkId), 1)
		connect.AssertEqual(t, self.eventActions(t), events)
		connect.AssertEqual(t, unsentTestNotices(t, self.ctx, self.teamNetworkId, SecurityNetworkAuthorityTemplateName), notices)
		connect.AssertEqual(t, testTeamCount(self.ctx, `SELECT COUNT(*) FROM admin_token_use WHERE jti = $1`, use.Jti), 0)
	})
}

// A valid invite holds the membership through its writes and releases it at commit.
func TestMemberInviteHoldsMembershipThroughWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		atNotice, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		pauseAtNotice := sync.OnceFunc(func() {
			close(atNotice)
			<-release
		})
		resume := sync.OnceFunc(func() { close(release) })
		inviteCtx := context.WithValue(ctx, securityNoticeFaultKey{}, func(notice string, _ string) {
			if notice == SecurityNoticeNetworkAuthority {
				pauseAtNotice()
			}
		})
		caller := session.Testing_CreateClientSession(inviteCtx, self.owner.ByJwt)
		defer caller.Cancel()
		var created *CreateNetworkMemberInviteResult
		var inviteErr error
		go func() {
			defer close(done)
			server.HandleError(func() {
				args := &CreateNetworkMemberInviteArgs{Email: "invite-recipient@example.com", Role: NetworkMemberRoleMember, ExpireDays: 7}
				created, inviteErr = self.invites.create(args, caller)
			}, func(err error) { inviteErr = err })
		}()
		defer func() {
			resume()
			cancel()
			<-done
		}()

		select {
		case <-atNotice:
		case <-done:
			t.Fatalf("the invite returned before owing a notice: %v %v", created, inviteErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		membershipAvailable := func() (available bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				result, err := tx.Query(ctx, `SELECT member_id FROM network_member WHERE member_id = $1 FOR NO KEY UPDATE SKIP LOCKED`, self.ownerMemberId)
				server.WithPgResult(result, err, func() { available = result.Next() })
			})
			return available
		}
		connect.AssertEqual(t, membershipAvailable(), false)
		resume()
		<-done
		if inviteErr != nil || created == nil || created.InviteId == nil || created.InviteBearer == "" {
			t.Fatalf("the invite did not commit: %v %v", created, inviteErr)
		}
		connect.AssertEqual(t, membershipAvailable(), true)
	})
}

// §22.5's §7 row: a one-command admin token's invite works once and answers a retry after a lost response with the
// stored result, so no second invite is made; its email and role are the ones it made (the token's cmd binds the body
// at the authenticator, oauth's admin_token.go). The stored result holds no bearer, so the retry answers the invite
// without one. A token without the all scope makes none.
func TestMemberInviteAdminTokenWorksOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		_, _, inviteeEmail, _ := testTeamPersonalNetwork(t, self.ctx, "invitee")
		use := &session.AdminCommandUse{
			NetworkId:  self.teamNetworkId,
			MemberId:   self.ownerMemberId,
			Jti:        "invite-" + server.NewId().String(),
			Cmd:        "a command digest",
			Scopes:     []string{networkInviteAdminScope},
			ExpireTime: self.now.Add(time.Hour),
		}
		tokenSession := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{
			NetworkId: self.teamNetworkId, UserId: self.ownerUserId, MemberId: &self.ownerMemberId,
		})
		tokenSession.AdminCommand = use
		tokenSession.UnsignedIdentity = true
		args := &CreateNetworkMemberInviteArgs{Email: inviteeEmail, Role: NetworkMemberRoleAuditor, ExpireDays: 3}

		first, err := self.invites.create(args, tokenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, first.Error == nil && first.InviteId != nil, true)
		retry, err := self.invites.create(args, tokenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *retry.InviteId, *first.InviteId)
		connect.AssertEqual(t, first.InviteBearer != "", true)
		connect.AssertEqual(t, retry.InviteBearer, "")
		var storedResult []byte
		server.Db(self.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(self.ctx, `SELECT result FROM admin_token_use WHERE jti = $1`, use.Jti).Scan(&storedResult))
		})
		connect.AssertEqual(t, strings.Contains(string(storedResult), first.InviteBearer), false)
		count := testTeamCount(self.ctx, `SELECT COUNT(*) FROM network_invite WHERE network_id = $1`, self.teamNetworkId)
		connect.AssertEqual(t, count, 1)
		_, email, role, _ := self.inviteRow(t, *first.InviteId)
		connect.AssertEqual(t, email, strings.ToLower(inviteeEmail))
		connect.AssertEqual(t, role, string(NetworkMemberRoleAuditor))

		narrow := *use
		narrow.Jti = "invite-" + server.NewId().String()
		narrow.Scopes = []string{"auth_keys"}
		tokenSession.AdminCommand = &narrow
		if _, err := self.invites.create(args, tokenSession); err == nil {
			t.Fatal("an admin token without the all scope made an invite")
		}
	})
}

// A person who came by the team's IdP waits for an admin, who lets them in with an invite to the address the IdP
// verified: that address counts as theirs for this team's invite, though their own account has another, and the
// membership that waited is the one they get. It counts for no other team, and for nobody else.
func TestAPersonWhoWaitsForAnAdminAcceptsTheirInvite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, other := newInviteFixture(t), newInviteFixture(t)
		testWriteTeamDomain(self.ctx, self.teamNetworkId, "company.example")
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(self.ctx, self.teamNetworkId), NetworkId: self.teamNetworkId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		join := func(name string) (userId server.Id, person *session.ClientSession, memberId server.Id) {
			t.Helper()
			_, userId, _, person = testTeamPersonalNetwork(t, self.ctx, name)
			server.Tx(self.ctx, func(tx server.PgTx) {
				login, err := ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &NetworkOidcIdentity{Sub: name, Email: name + "@Company.example", EmailVerified: true},
					&userId, self.now, DefaultNetworkIdpSettings())
				server.Raise(err)
				memberId = login.MemberId
			})
			if ResolveNetworkSignIn(self.ctx, userId, self.teamNetworkId, self.now) != nil {
				t.Fatal("a person who waits for an admin signed in")
			}
			return
		}
		accept := func(invited *CreateNetworkMemberInviteResult, person *session.ClientSession) *AcceptNetworkMemberInviteResult {
			t.Helper()
			result, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: invited.InviteBearer}, person)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		userId, person, memberId := join("employee")

		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")
		invited := self.invite(t, "employee@company.example", NetworkMemberRoleAdmin)
		if refused := accept(invited, stranger); refused.Error == nil || refused.Error.Message != networkInviteOtherEmailMessage {
			t.Fatalf("somebody else accepted: %+v", refused)
		}
		if refused := accept(other.invite(t, "employee@company.example", NetworkMemberRoleMember), person); refused.Error == nil || refused.Error.Message != networkInviteOtherEmailMessage {
			t.Fatalf("the IdP's address counted for another team: %+v", refused)
		}
		accepted := accept(invited, person)
		if accepted.Error != nil || *accepted.MemberId != memberId || accepted.InvitedRole != NetworkMemberRoleAdmin || accepted.WaitingForSeat {
			t.Fatalf("the invited person: %+v", accepted)
		}
		member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, userId)
		if member == nil || member.MemberId != memberId || member.Pending || member.Role != NetworkMemberRoleMember {
			t.Fatalf("the membership that waited: %+v", member)
		}
		if signIn := ResolveNetworkSignIn(self.ctx, userId, self.teamNetworkId, self.now); signIn == nil || *signIn.MemberId != memberId {
			t.Fatal("the invited person can't sign in to the team")
		}
		// they are in: the IdP's address is no longer a way to accept
		if refused := accept(self.invite(t, "employee@company.example", NetworkMemberRoleMember), person); refused.Error == nil {
			t.Fatalf("a member accepted once more: %+v", refused)
		}

		// where every seat is taken they still wait for theirs, and for nobody
		testPutTeamSeats(self.ctx, self.teamNetworkId, 2, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		secondUserId, second, _ := join("second")
		if waits := accept(self.invite(t, "second@company.example", NetworkMemberRoleMember), second); waits.Error != nil || !waits.WaitingForSeat {
			t.Fatalf("the person with no seat: %+v", waits)
		}
		if ResolveNetworkSignIn(self.ctx, secondUserId, self.teamNetworkId, self.now) != nil {
			t.Fatal("a person with no seat signed in")
		}
		connect.AssertEqual(t, testMessageCount(self.ctx, self.teamNetworkId, TeamSeatWaitTemplateName), 1)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_member WHERE member_id = $1`, memberId))
			AdmitWaitingTeamMembersInTx(self.ctx, tx, self.teamNetworkId, self.now)
		})
		if ResolveNetworkSignIn(self.ctx, secondUserId, self.teamNetworkId, self.now) == nil {
			t.Fatal("the person still waits, though a seat is free and an admin let them in")
		}
	})
}

// A member whom the team removed does not come in again by an invitation made before, whether the server denied them or an
// admin device's MemberRevoke landed with no denial before it: each that the person could still accept ends with the
// membership, one they opened as a member already among them. Another person's stands, and so does one made after the
// removal, by which the person joins under a new member_id.
func TestARemovalEndsTheInvitationsThePersonCouldStillAccept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		for _, removal := range []struct {
			name   string
			remove func(memberId server.Id)
		}{
			{name: "denied", remove: func(memberId server.Id) {
				denied := denyTestMember(t, self.ctx, self.teamNetworkId, memberId, newTestMemberRemovalEvent(self.teamNetworkId, memberId))
				connect.AssertEqual(t, len(denied.EndedInvites), 2)
			}},
			{name: "revoked", remove: func(memberId server.Id) {
				server.Tx(self.ctx, func(tx server.PgTx) {
					server.Raise(removeConfigMemberInTx(self.ctx, tx, self.teamNetworkId, memberId, server.NowUtc(), newTestMemberRemovalEvent(self.teamNetworkId, memberId)))
				})
			}},
		} {
			_, personUserId, personEmail, person := testTeamPersonalNetwork(t, self.ctx, "invite-"+removal.name)
			_, _, otherEmail, _ := testTeamPersonalNetwork(t, self.ctx, "invite-beside")
			accept := func(invite *CreateNetworkMemberInviteResult) *AcceptNetworkMemberInviteResult {
				accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: invite.InviteBearer}, person)
				if err != nil {
					t.Fatalf("%s: the accept: %v", removal.name, err)
				}
				return accepted
			}
			first := self.invite(t, personEmail, NetworkMemberRoleMember)
			sentTwice := self.invite(t, personEmail, NetworkMemberRoleMember)
			beside := self.invite(t, otherEmail, NetworkMemberRoleMember)
			joined := accept(first)
			if joined.Error != nil || joined.MemberId == nil {
				t.Fatalf("%s: the first join: %+v", removal.name, joined.Error)
			}
			// the join itself ends the person's others; these came while they were a member
			opened := self.invite(t, personEmail, NetworkMemberRoleMember)
			unopened := self.invite(t, personEmail, NetworkMemberRoleAdmin)
			if again := accept(opened); again.Error == nil || again.Error.Message != networkInviteAlreadyMemberMessage {
				t.Fatalf("%s: a member's accept of a second invitation: %+v", removal.name, again)
			}

			removal.remove(*joined.MemberId)
			for _, before := range []*CreateNetworkMemberInviteResult{first, sentTwice, opened, unopened} {
				if refused := accept(before); refused.Error == nil || refused.Error.Message != networkInviteInvalidMessage {
					t.Errorf("%s: an invitation made before the removal: %+v", removal.name, refused)
				}
				found, _, _, _ := self.inviteRow(t, *before.InviteId)
				connect.AssertEqual(t, found, false)
			}
			if member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, personUserId); member != nil {
				t.Fatalf("%s: the removed person is a member again: %+v", removal.name, member)
			}
			found, _, _, _ := self.inviteRow(t, *beside.InviteId)
			connect.AssertEqual(t, found, true)

			rejoined := accept(self.invite(t, personEmail, NetworkMemberRoleMember))
			if rejoined.Error != nil || rejoined.MemberId == nil || *rejoined.MemberId == *joined.MemberId {
				t.Fatalf("%s: the join by an invitation made after the removal: %+v", removal.name, rejoined)
			}
		}
	})
}
