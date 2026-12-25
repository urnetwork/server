//go:build sidecar_pending

package scim

// The id an IdP keeps of a person (§7.6; RFC 7643 §3.1): POST /Users of a person who is no member answers one, the IdP
// names the person by it for good, and so must the server after the person joined, however and whenever they did. Every
// test here deactivates by the id the provisioning answered, and reads the membership gone.

import (
	"context"
	"net/http"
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
	name := label + "-" + networkId.String()[:8]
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
// user, and that id's active=false ends it. The person asked in again has another id, as every join does.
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

		// an invitation is an Owner's word on the address, so it stands; its membership is a new one
		again := self.accept(t, person, spare)
		if again.MemberId == scimUserId {
			t.Fatal("a person who joins again has the id of the membership that ended")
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

		self.advance(9 * 24 * time.Hour)
		model.RemoveExpiredNetworkScimChanges(self.ctx, self.clock().Add(-self.settings.Queue.ChangeRetention))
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

// Signs the person in through the team's IdP for the first time, with the email it asserts verified or not.
func (self *scimFixture) signInThroughIdp(t testing.TB, person *scimPerson, emailVerified bool) *model.NetworkSsoLogin {
	t.Helper()
	idp := &model.NetworkIdp{
		IdpId: server.NewId(), NetworkId: self.teamNetworkId, Issuer: "https://idp.example", ClientId: "synthetic-client", ClientAuth: model.NetworkIdpClientAuthPrivateKeyJwt,
	}
	var login *model.NetworkSsoLogin
	var err error
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
			idp.IdpId, idp.NetworkId, idp.Issuer, idp.ClientId, idp.ClientAuth))
		login, err = model.ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &model.NetworkOidcIdentity{Sub: "employee-7", Email: person.email, EmailVerified: emailVerified},
			&person.userId, self.clock(), model.DefaultNetworkIdpSettings())
	})
	if err != nil || !login.Pending {
		t.Fatalf("the first IdP sign-in: %v %+v", err, login)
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
