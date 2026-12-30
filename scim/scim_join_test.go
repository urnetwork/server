//go:build sidecar_pending

package scim

// The id an IdP keeps of a person (§7.6; RFC 7643 §3.1): POST /Users of a person who is no member answers one, the IdP
// names the person by it for good, and so must the server after the person joined, however and whenever they did. Every
// test here deactivates by the id the provisioning answered, and reads the membership gone.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A person with their own network and sign-in, no member of the team yet.
type scimPerson struct {
	userId  server.Id
	email   string
	session *session.ClientSession
}

func (self *scimFixture) newPerson(t testing.TB, label string) *scimPerson {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	name := label + "-" + networkId.String()[28:]
	email := model.Testing_CreateNetwork(self.ctx, networkId, name, userId)
	return &scimPerson{
		userId:  userId,
		email:   normalizeScimEmail(email),
		session: session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name}),
	}
}

// The IdP provisions the person, and keeps the id it is answered.
func (self *scimFixture) provision(t testing.TB, person *scimPerson) server.Id {
	t.Helper()
	status, answer, _ := self.do(t, "POST", self.path("/Users"), map[string]any{
		"schemas": []string{schemaUser}, "userName": person.email, "emails": []map[string]any{{"value": person.email, "primary": true}},
	})
	id, _ := answer["id"].(string)
	scimUserId, err := server.ParseId(id)
	if status != http.StatusCreated || err != nil {
		t.Fatalf("the provisioning: %d %v", status, answer)
	}
	return scimUserId
}

// The Owner invites the person.
func (self *scimFixture) invite(t testing.TB, person *scimPerson, expireDays int) string {
	t.Helper()
	created, err := model.Testing_CreateNetworkMemberInvite(&model.CreateNetworkMemberInviteArgs{
		Email: person.email, Role: model.NetworkMemberRoleMember, ExpireDays: expireDays,
	}, self.ownerSession, self.clock, scimTestTeamTier)
	if err != nil || created.Error != nil || created.InviteBearer == "" {
		t.Fatalf("the invite: %v %+v", err, created)
	}
	return created.InviteBearer
}

// The person accepts it, and holds the membership answered.
func (self *scimFixture) accept(t testing.TB, person *scimPerson, inviteBearer string) *model.NetworkMember {
	t.Helper()
	accepted, err := model.Testing_AcceptNetworkMemberInvite(&model.AcceptNetworkMemberInviteArgs{InviteBearer: inviteBearer}, person.session, self.clock, scimTestTeamTier)
	if err != nil || accepted.Error != nil || accepted.MemberId == nil {
		t.Fatalf("the accept: %v %+v", err, accepted)
	}
	member := model.GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.userId)
	if member == nil || member.MemberId != *accepted.MemberId || member.Pending {
		t.Fatalf("the membership: %+v, answered %s", member, accepted.MemberId)
	}
	return member
}

// The IdP deactivates the person it knows by scimUserId: their membership and its client end at once, and the removal of
// memberId waits for a signature.
func (self *scimFixture) deactivate(t testing.TB, person *scimPerson, scimUserId server.Id, memberId server.Id, clientId server.Id) {
	t.Helper()
	status, answer, _ := self.do(t, "PATCH", self.path("/Users/"+scimUserId.String()), map[string]any{
		"schemas":    []string{schemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "value": map[string]any{"active": false}}},
	})
	if status != http.StatusOK || answer["active"] != false || answer["id"] != scimUserId.String() {
		t.Fatalf("the deactivation: %d %v", status, answer)
	}
	if member := model.GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.userId); member != nil {
		t.Fatalf("the IdP deactivated a person who is a member still: %+v", member)
	}
	connect.AssertEqual(t, self.clientActive(t, clientId), false)
	revoked := 0
	for _, change := range self.queued(t, model.NetworkScimChangeKindMemberRevoke) {
		if *change.MemberId == memberId {
			revoked += 1
		}
	}
	connect.AssertEqual(t, revoked, 1)
}

// The person the IdP provisioned joins by the Owner's invite: the membership has the id the IdP holds, reads as the same
// user, and that id's active=false ends it, and with it the invitation that was sent to them twice. The person asked in
// again after that has another id, as every join does.
func TestScimDeactivationEndsThePersonItProvisioned(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-join")
		person := self.newPerson(t, "scim-joiner")
		scimUserId := self.provision(t, person)
		inviteBearer := self.invite(t, person, 7)
		spare := self.invite(t, person, 7)
		self.advance(24 * time.Hour)
		member := self.accept(t, person, inviteBearer)
		connect.AssertEqual(t, member.MemberId, scimUserId)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindUserCreate)), 0)

		status, answer, _ := self.do(t, "GET", self.path("/Users/"+scimUserId.String()), nil)
		if status != http.StatusOK || answer["active"] != true || answer["userName"] != person.email {
			t.Fatalf("the provisioned person after the join: %d %v", status, answer)
		}
		status, answer, _ = self.do(t, "GET", self.path("/Users"), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		// the Owner and the person, once
		connect.AssertEqual(t, answer["totalResults"], float64(2))
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))

		// the IdP's word ended the invitation made before it; the Owner's word after it stands, and its membership is a new one
		if self.accepts(t, person, spare) {
			t.Fatal("a person the IdP ended came in again by an invitation made before")
		}
		again := self.accept(t, person, self.invite(t, person, 7))
		if again.MemberId == scimUserId {
			t.Fatal("a person who joins again has the id of the membership that ended")
		}
	})
}

// A member_id is one join's alone, or a person who joins again would revive the tokens of the membership that ended: the
// join takes the IdP's id off every other invitation to the person, the Owner's removal ends those as the IdP's does, and
// the person whom an invitation made after it lets in again has a new id.
func TestScimIdIsGivenToOneJoin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-once")
		person := self.newPerson(t, "scim-once-person")
		scimUserId := self.provision(t, person)
		inviteBearer := self.invite(t, person, 7)
		spare := self.invite(t, person, 7)
		member := self.accept(t, person, inviteBearer)
		connect.AssertEqual(t, member.MemberId, scimUserId)
		server.Tx(self.ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, len(model.GetNetworkScimUserInvitesInTx(self.ctx, tx, self.teamNetworkId, scimUserId, self.clock())), 0)
		})

		server.Tx(self.ctx, func(tx server.PgTx) {
			_, err := model.DenyNetworkMemberInTx(self.ctx, tx, &model.NetworkMemberDenial{
				NetworkId: self.teamNetworkId,
				MemberId:  member.MemberId,
				Time:      self.clock(),
				Event:     model.NewSessionAdminEvent(self.ownerSession, model.AdminEventActionMemberRemove, model.AdminEventTargetMember, &member.MemberId),
			})
			server.Raise(err)
		})
		refused, err := model.Testing_AcceptNetworkMemberInvite(&model.AcceptNetworkMemberInviteArgs{InviteBearer: spare}, person.session, self.clock, scimTestTeamTier)
		if err != nil || refused.Error == nil || model.GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.userId) != nil {
			t.Fatalf("an invitation sent before the Owner's removal lets the person in again: %v %+v", err, refused)
		}
		if again := self.accept(t, person, self.invite(t, person, 7)); again.MemberId == scimUserId {
			t.Fatal("a person who joins again has the id of the membership that the Owner ended")
		}
	})
}

// An invitation lives longer than the queue's 7 days: the join on the ninth day still has the id the IdP holds, whether
// the Owner invited the person before the IdP provisioned them or after.
func TestScimDeactivationEndsAPersonWhoJoinsAfterTheQueue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-late")
		late := self.newPerson(t, "scim-late-after")
		lateScimUserId := self.provision(t, late)
		lateBearer := self.invite(t, late, 30)
		early := self.newPerson(t, "scim-late-before")
		earlyBearer := self.invite(t, early, 30)
		earlyScimUserId := self.provision(t, early)

		self.forgetTheQueue()
		for _, joiner := range []struct {
			person       *scimPerson
			scimUserId   server.Id
			inviteBearer string
		}{
			{person: late, scimUserId: lateScimUserId, inviteBearer: lateBearer},
			{person: early, scimUserId: earlyScimUserId, inviteBearer: earlyBearer},
		} {
			member := self.accept(t, joiner.person, joiner.inviteBearer)
			connect.AssertEqual(t, member.MemberId, joiner.scimUserId)
			self.deactivate(t, joiner.person, joiner.scimUserId, member.MemberId, self.addClient(t, member))
		}
	})
}

// Signs the person in through the team's IdP for the first time, which leaves them pending.
func (self *scimFixture) signInThroughIdp(t testing.TB, person *scimPerson, emailVerified bool) *model.NetworkSsoLogin {
	t.Helper()
	login := self.idpSignIn(t, person, emailVerified)
	if !login.Pending {
		t.Fatalf("the first IdP sign-in: %+v", login)
	}
	return login
}

// A sign-in of the person through the team's IdP, with the email it asserts verified or not. The address is in a domain that
// the team holds verified, without which no identity that is nobody's yet signs in.
func (self *scimFixture) idpSignIn(t testing.TB, person *scimPerson, emailVerified bool) *model.NetworkSsoLogin {
	t.Helper()
	idp := &model.NetworkIdp{
		IdpId: server.NewId(), NetworkId: self.teamNetworkId, Issuer: "https://idp.example", ClientId: "synthetic-client", ClientAuth: model.NetworkIdpClientAuthPrivateKeyJwt,
	}
	var login *model.NetworkSsoLogin
	var err error
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
			idp.IdpId, idp.NetworkId, idp.Issuer, idp.ClientId, idp.ClientAuth))
		// a provider begins memberships for the addresses of a domain that the team proved
		server.RaisePgResult(tx.Exec(self.ctx, `
			INSERT INTO network_domain (network_id, domain, challenge, verify_time) VALUES ($1, $2, 'challenge', $3)
			ON CONFLICT (domain) WHERE verify_time IS NOT NULL DO UPDATE SET network_id = EXCLUDED.network_id
		`,
			idp.NetworkId, model.NetworkSsoDomainOfEmail(person.email), self.clock()))
		login, err = model.ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &model.NetworkOidcIdentity{Sub: "employee-7", Email: person.email, EmailVerified: emailVerified},
			&person.userId, self.clock(), model.DefaultNetworkIdpSettings())
	})
	if err != nil {
		t.Fatalf("the IdP sign-in: %v", err)
	}
	return login
}

// The provisioned person's first sign-in through the IdP leaves them pending under the id the IdP holds, and that id's
// active=false ends them, admitted by then.
func TestScimDeactivationEndsAPersonWhoSignedInThroughTheIdp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-jit")
		person := self.newPerson(t, "scim-jit-person")
		scimUserId := self.provision(t, person)
		login := self.signInThroughIdp(t, person, true)
		connect.AssertEqual(t, login.MemberId, scimUserId)
		member := self.accept(t, person, self.invite(t, person, 7))
		connect.AssertEqual(t, member.MemberId, scimUserId)
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))
	})
}

// The first IdP sign-in of a person whose provisioning the queue has forgotten, and whose invitation still waits, leaves
// them pending under the id the IdP holds.
func TestScimDeactivationEndsAPersonWhoSignedInThroughTheIdpAfterTheQueue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-jit-late")
		person := self.newPerson(t, "scim-jit-late-person")
		scimUserId := self.provision(t, person)
		inviteBearer := self.invite(t, person, 30)
		self.forgetTheQueue()
		login := self.signInThroughIdp(t, person, true)
		connect.AssertEqual(t, login.MemberId, scimUserId)
		member := self.accept(t, person, inviteBearer)
		connect.AssertEqual(t, member.MemberId, scimUserId)
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))
	})
}

// A person the Owner invites again once the queue has forgotten their provisioning joins by the new invitation under the
// id the first one kept.
func TestScimDeactivationEndsAPersonInvitedAgainAfterTheQueue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-again")
		person := self.newPerson(t, "scim-again-person")
		scimUserId := self.provision(t, person)
		self.invite(t, person, 30)
		self.forgetTheQueue()
		member := self.accept(t, person, self.invite(t, person, 7))
		connect.AssertEqual(t, member.MemberId, scimUserId)
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))
	})
}

// An invitation the Owner makes once the queue has forgotten the provisioning keeps the id that an older one to the address
// keeps: the IdP ends both before the person joins, and once the older one has expired they still join under that id.
func TestScimInvitationMadeAfterTheQueueKeepsTheId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-kept")
		ended := self.newPerson(t, "scim-kept-ended")
		endedScimUserId := self.provision(t, ended)
		older := self.invite(t, ended, 30)
		late := self.newPerson(t, "scim-kept-late")
		lateScimUserId := self.provision(t, late)
		self.invite(t, late, 10)
		self.forgetTheQueue()
		newer := self.invite(t, ended, 30)
		lateBearer := self.invite(t, late, 30)

		status, answer, _ := self.setActive(t, endedScimUserId, false)
		if status != http.StatusOK || answer["active"] != false {
			t.Fatalf("the deactivation: %d %v", status, answer)
		}
		for what, inviteBearer := range map[string]string{"older": older, "newer": newer} {
			if self.accepts(t, ended, inviteBearer) {
				t.Fatalf("the %s invitation let in a person the IdP ended before they joined", what)
			}
		}

		self.advance(2 * 24 * time.Hour)
		member := self.accept(t, late, lateBearer)
		connect.AssertEqual(t, member.MemberId, lateScimUserId)
		self.deactivate(t, late, lateScimUserId, member.MemberId, self.addClient(t, member))
	})
}

// A first IdP sign-in leaves the person pending while the Owner's invitation is on its way. The IdP that ends them then,
// by the id it holds or by the one its list shows, ends that invitation too, whether or not it vouched for the address;
// the Owner's invitation after that lets them in.
func TestScimDeactivationEndsTheInvitationAPendingPersonWaitsFor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, emailVerified := range []bool{true, false} {
			self := newScimFixture(t, "scim-waits")
			person := self.newPerson(t, fmt.Sprintf("scim-waits-%t", emailVerified))
			bystander := self.newPerson(t, fmt.Sprintf("scim-waits-%t-bystander", emailVerified))
			bystanderBearer := self.invite(t, bystander, 30)
			if emailVerified {
				self.provision(t, person)
			}
			inviteBearer := self.invite(t, person, 30)
			login := self.signInThroughIdp(t, person, emailVerified)

			status, answer, _ := self.setActive(t, login.MemberId, false)
			if status != http.StatusOK || answer["active"] != false {
				t.Fatalf("verified %t: the deactivation: %d %v", emailVerified, status, answer)
			}
			if self.accepts(t, person, inviteBearer) || model.GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.userId) != nil {
				t.Fatalf("verified %t: the person came in after the IdP ended them", emailVerified)
			}
			connect.AssertEqual(t, self.accepts(t, bystander, bystanderBearer), true)
			connect.AssertEqual(t, self.accepts(t, person, self.invite(t, person, 7)), true)
		}
	})
}

// Nine days pass, and the sweep has run: the queue holds no provisioning made before them.
func (self *scimFixture) forgetTheQueue() {
	self.advance(9 * 24 * time.Hour)
	model.RemoveExpiredNetworkScimChanges(self.ctx, self.clock().Add(-self.settings.Queue.ChangeRetention))
}

// Whether the invitation still lets the person in.
func (self *scimFixture) accepts(t testing.TB, person *scimPerson, inviteBearer string) bool {
	t.Helper()
	accepted, err := model.Testing_AcceptNetworkMemberInvite(&model.AcceptNetworkMemberInviteArgs{InviteBearer: inviteBearer}, person.session, self.clock, scimTestTeamTier)
	if err != nil {
		t.Fatal(err)
	}
	return accepted.Error == nil
}

// The IdP ends a person who was invited and has not joined, by active=false or a DELETE, while the queue holds their
// provisioning and after it has forgotten it: the id reads as the person until then, none of their invitations lets them
// in after, and another person's still does.
func TestScimDeactivationEndsAnInvitedPersonBeforeTheyJoin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, late := range []bool{false, true} {
			for _, method := range []string{"PATCH", "DELETE"} {
				self := newScimFixture(t, "scim-unjoined")
				// a name is told apart by its label within a minute
				label := fmt.Sprintf("scim-%s-%t", strings.ToLower(method), late)
				person := self.newPerson(t, label+"-person")
				before := self.invite(t, person, 30)
				scimUserId := self.provision(t, person)
				after := self.invite(t, person, 30)
				bystander := self.newPerson(t, label+"-bystander")
				self.provision(t, bystander)
				bystanderBearer := self.invite(t, bystander, 30)
				if late {
					self.forgetTheQueue()
				}

				user := self.path("/Users/" + scimUserId.String())
				status, answer, _ := self.do(t, "GET", user, nil)
				if status != http.StatusOK || answer["active"] != true || answer["userName"] != person.email || answer["id"] != scimUserId.String() {
					t.Fatalf("%s, late %t: the invited person reads %d %v", method, late, status, answer)
				}
				if method == "DELETE" {
					status, _, _ = self.do(t, method, user, nil)
					connect.AssertEqual(t, status, http.StatusNoContent)
				} else {
					status, answer, _ = self.do(t, method, user, map[string]any{
						"schemas":    []string{schemaPatchOp},
						"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
					})
					if status != http.StatusOK || answer["active"] != false || answer["id"] != scimUserId.String() {
						t.Fatalf("late %t: the deactivation: %d %v", late, status, answer)
					}
				}
				status, _, _ = self.do(t, "GET", user, nil)
				connect.AssertEqual(t, status, http.StatusNotFound)
				for _, inviteBearer := range []string{before, after} {
					if self.accepts(t, person, inviteBearer) {
						t.Fatalf("%s, late %t: the person joined after the IdP ended them", method, late)
					}
				}
				if member := model.GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.userId); member != nil {
					t.Fatalf("%s, late %t: %+v", method, late, member)
				}
				connect.AssertEqual(t, self.accepts(t, bystander, bystanderBearer), true)
				// the Owner's word after the IdP's: a new invitation lets the person in again
				connect.AssertEqual(t, self.accepts(t, person, self.invite(t, person, 7)), true)
			}
		}
	})
}

// A person admitted under another id than the IdP holds, whose provisioning the queue has forgotten: the join ended their
// other invitations, so the membership keeps the IdP's id. The person reads under it, and its active=false ends the
// membership.
func TestScimDeactivationEndsAMemberUnderAnotherIdAfterTheQueue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-apart-late")
		person := self.newPerson(t, "scim-apart-late-person")
		login := self.signInThroughIdp(t, person, false)
		scimUserId := self.provision(t, person)
		spare := self.invite(t, person, 30)
		member := self.accept(t, person, self.invite(t, person, 7))
		connect.AssertEqual(t, member.MemberId, login.MemberId)
		connect.AssertEqual(t, member.MemberId == scimUserId, false)
		self.forgetTheQueue()
		status, answer, _ := self.do(t, "GET", self.path("/Users/"+scimUserId.String()), nil)
		if status != http.StatusOK || answer["active"] != true || answer["userName"] != person.email || answer["id"] != scimUserId.String() {
			t.Fatalf("the member under the IdP's id: %d %v", status, answer)
		}
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))
		connect.AssertEqual(t, self.accepts(t, person, spare), false)
	})
}

// An IdP that vouches for no email makes a pending member the server cannot match to the person provisioned after: the
// provisioning has an id of its own, and its active=false ends the member the Owner admitted under the same address.
func TestScimDeactivationEndsAMemberUnderAnotherId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-apart")
		person := self.newPerson(t, "scim-apart-person")
		login := self.signInThroughIdp(t, person, false)
		scimUserId := self.provision(t, person)
		member := self.accept(t, person, self.invite(t, person, 7))
		connect.AssertEqual(t, member.MemberId, login.MemberId)
		connect.AssertEqual(t, member.MemberId == scimUserId, false)
		bystander := self.addMember(t, "bystander@example.com", model.NetworkMemberRoleMember)
		self.deactivate(t, person, scimUserId, member.MemberId, self.addClient(t, member))
		connect.AssertEqual(t, model.GetNetworkMember(context.Background(), bystander.MemberId) != nil, true)
	})
}

// The person under another address, a work address that their company's directory lists. Where signsIn is set they sign in
// with it too, beside the address of their own.
func (self *scimFixture) workAddress(t testing.TB, person *scimPerson, signsIn bool) *scimPerson {
	t.Helper()
	work := &scimPerson{userId: person.userId, email: "work-" + strings.ToLower(server.NewId().String()) + "@example.com", session: person.session}
	if signsIn {
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth) VALUES ($1, 'google', 'synthetic', $2)`,
				work.userId, work.email))
		})
	}
	return work
}

// The IdP provisions a person under their work address, and they are a member by an invitation to an address of their own,
// which it doesn't list. Where the server can tell that the two are one person, the id the IdP holds ends the membership,
// within the queue's 7 days and after them: they sign in with the work address too, provisioned before they joined or after,
// or they signed in through the IdP, which vouches for it.
func TestScimDeactivationEndsAPersonWhoJoinedByAnotherAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for i, tie := range []string{"signs in with it", "signs in with it, provisioned later", "the IdP vouches"} {
			for _, late := range []bool{false, true} {
				self := newScimFixture(t, "scim-other")
				person := self.newPerson(t, fmt.Sprintf("scim-other-%d-%t", i, late))
				work := self.workAddress(t, person, i < 2)
				var member *model.NetworkMember
				if i == 1 {
					member = self.accept(t, person, self.invite(t, person, 30))
				}
				scimUserId := self.provision(t, work)
				if i != 1 {
					member = self.accept(t, person, self.invite(t, person, 30))
				}
				connect.AssertEqual(t, member.MemberId == scimUserId, i == 0)
				if i == 2 {
					login := self.idpSignIn(t, work, true)
					connect.AssertEqual(t, login.MemberId, member.MemberId)
					connect.AssertEqual(t, login.Pending, false)
				}
				if late {
					self.forgetTheQueue()
				}
				clientId := self.addClient(t, member)
				t.Logf("%s, late %t", tie, late)
				self.deactivate(t, person, scimUserId, member.MemberId, clientId)
			}
		}
	})
}

// A person who signs in with the work address that the IdP provisioned and holds an open invitation to an address of their
// own: the IdP that ends them before they join ends that invitation too, and one made after it stands.
func TestScimDeactivationEndsAnInvitationToAnotherAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-other-open")
		person := self.newPerson(t, "scim-other-open-person")
		bystander := self.newPerson(t, "scim-other-open-bystander")
		bystanderBearer := self.invite(t, bystander, 30)
		scimUserId := self.provision(t, self.workAddress(t, person, true))
		inviteBearer := self.invite(t, person, 30)
		status, answer, _ := self.setActive(t, scimUserId, false)
		if status != http.StatusOK || answer["active"] != false {
			t.Fatalf("the deactivation: %d %v", status, answer)
		}
		connect.AssertEqual(t, self.accepts(t, person, inviteBearer), false)
		connect.AssertEqual(t, self.accepts(t, bystander, bystanderBearer), true)
		connect.AssertEqual(t, self.accepts(t, person, self.invite(t, person, 7)), true)
	})
}

// Whom nothing ties to the provisioning is another person to the server, which ends the provisioning alone. The IdP's list
// holds them as a user of their own, and by that id it ends them.
func TestScimDeactivationLeavesAMemberNothingTiesToThePerson(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-untied")
		person := self.newPerson(t, "scim-untied-person")
		scimUserId := self.provision(t, self.workAddress(t, person, false))
		member := self.accept(t, person, self.invite(t, person, 7))
		status, answer, _ := self.setActive(t, scimUserId, false)
		if status != http.StatusOK || answer["active"] != false {
			t.Fatalf("the deactivation: %d %v", status, answer)
		}
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) != nil, true)
		connect.AssertEqual(t, self.listed(t, fmt.Sprintf("userName eq %q", person.email)), []string{member.MemberId.String()})
		self.deactivate(t, person, member.MemberId, member.MemberId, self.addClient(t, member))
	})
}
