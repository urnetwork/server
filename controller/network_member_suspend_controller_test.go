//go:build sidecar_pending

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// newMemberLeaveFixture's team, whose removals ask the same log as its leavings.
func newMemberSuspendFixture(t testing.TB, label string) (*memberLeaveFixture, *lastOwnerRoutePerson) {
	t.Helper()
	self, owner := newMemberLeaveFixture(t, context.Background(), label)
	self.removals = &networkMemberRemovals{
		now:         self.leavings.now,
		requireTier: func(ctx context.Context, networkId server.Id) error { return nil },
		adminSignatures: func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			if self.signaturesErr != nil {
				// as model.GetNetworkAdminSignatures: a log that didn't read says nothing
				return nil, self.signaturesErr
			}
			return self.signatures, nil
		},
	}
	return self, owner
}

func (self *memberLeaveFixture) remove(t testing.TB, caller *lastOwnerRoutePerson, target *lastOwnerRoutePerson) *RemoveNetworkMemberResult {
	t.Helper()
	result, err := self.removals.remove(signedRemoval(t, target.member.MemberId, caller.teamSession), caller.teamSession)
	if err != nil || result == nil {
		t.Fatalf("the removal answered %+v %v", result, err)
	}
	return result
}

// Suspends or brings back, and answers the refusal's code, "" for done.
func (self *memberLeaveFixture) setSuspended(t testing.TB, caller *lastOwnerRoutePerson, target *lastOwnerRoutePerson, suspended bool) (code string, message string) {
	t.Helper()
	act, kind := RestoreNetworkMember, testActRestore
	if suspended {
		act, kind = SuspendNetworkMember, testActSuspend
	}
	result, err := act(&SuspendNetworkMemberArgs{
		MemberId: target.member.MemberId, Statement: signedMemberAct(t, kind, target.member.MemberId, caller.teamSession),
	}, caller.teamSession)
	switch {
	case err != nil || result == nil:
		t.Fatalf("suspended %t answered %+v %v", suspended, result, err)
	case result.Error != nil:
		return result.Error.Code, result.Error.Message
	case result.Suspended != suspended || result.MemberId == nil || *result.MemberId != target.member.MemberId:
		t.Fatalf("suspended %t answered %+v", suspended, result)
	}
	return "", ""
}

func (self *memberLeaveFixture) signsIn(person *lastOwnerRoutePerson) bool {
	return session.ValidateByJwtState(self.ctx, person.teamSession.ByJwt, false) == nil
}

// Three admins at two signatures. The first is removed; the second's removal is refused while the first's end isn't
// signed, changes nothing and offers what can be done at once: end the access, with whose end to sign first. The
// access ends then, the place stays, and the team brings them back. With the first's end signed the second is removed,
// and an unread log holds the removal and never the access.
func TestMemberRemoveWaitsForTheSignaturesItNeeds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberSuspendFixture(t, "wait")
		self.pay(t)
		first := self.person(t, "wait-first", model.NetworkMemberRoleAdmin)
		second := self.person(t, "wait-second", model.NetworkMemberRoleAdmin)
		device := self.addClient(t, second.member, false)
		self.signedBy(2, owner, first, second)

		if result := self.remove(t, owner, first); result.Error != nil || self.in(first) {
			t.Fatalf("the first's removal: %+v", result.Error)
		}
		eventCount := len(self.eventActions())
		waits := self.remove(t, owner, second).Error
		if waits == nil || waits.Code != model.NetworkMemberEndAdminsUnsigned || !waits.CanSuspend ||
			!slices.Equal(waits.UnsignedMemberIds, []server.Id{first.member.MemberId}) || !strings.Contains(waits.Message, "end this person's access at once") {
			t.Fatalf("the second's removal answered %+v", waits)
		}
		if !self.in(second) || !self.signsIn(second) || len(self.eventActions()) != eventCount {
			t.Fatal("a refused removal changed the team")
		}

		if code, message := self.setSuspended(t, owner, second, true); code != "" || message != "" {
			t.Fatalf("the suspension: %s %s", code, message)
		}
		if self.signsIn(second) || model.ResolveNetworkSignIn(self.ctx, second.userId, self.teamNetworkId, server.NowUtc()) != nil {
			t.Fatal("a suspended person still signs in to the team")
		}
		if err := session.ValidateByJwtState(self.ctx, second.session.ByJwt, false); err != nil {
			t.Errorf("their own network: %v", err)
		}
		connect.AssertEqual(t, self.in(second) && self.clientActive(t, device), true)
		connect.AssertEqual(t, self.revOwed(t, second.member.MemberId), true)
		actions := self.eventActions()
		connect.AssertEqual(t, actions[len(actions)-1], model.AdminEventActionMemberSuspend)
		// once more says the same and records nothing
		self.setSuspended(t, owner, second, true)
		connect.AssertEqual(t, len(self.eventActions()), len(actions))
		if again := self.remove(t, owner, second).Error; again == nil || again.Code != model.NetworkMemberEndAdminsUnsigned || again.CanSuspend {
			t.Errorf("the removal of one suspended already answered %+v", again)
		}
		members, err := model.GetNetworkMembers(&model.GetNetworkMembersArgs{}, owner.teamSession)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range members.Members {
			if want := member.MemberId == second.member.MemberId; member.Suspended != want || member.Pending != want || member.RemovalWaits {
				t.Errorf("the list shows %+v", member)
			}
		}

		if code, message := self.setSuspended(t, owner, second, false); code != "" || message != "" || !self.signsIn(second) {
			t.Fatalf("bringing back: %s %s, signs in %t", code, message, self.signsIn(second))
		}
		actions = self.eventActions()
		connect.AssertEqual(t, actions[len(actions)-1], model.AdminEventActionMemberRestore)

		self.signaturesErr = errors.New("synthetic")
		if unread := self.remove(t, owner, second).Error; unread == nil || unread.Code != RemoveNetworkMemberLogUnreadCode || !unread.CanSuspend || !self.in(second) {
			t.Errorf("with a log that didn't read the removal answered %+v", unread)
		}
		self.signaturesErr = nil
		// two who must both sign, and nobody gone
		self.signedBy(2, owner, second)
		if few := self.remove(t, owner, second).Error; few == nil || few.Code != model.NetworkMemberEndTooFewAdmins || !few.CanSuspend || len(few.UnsignedMemberIds) != 0 {
			t.Errorf("with two who both sign the removal answered %+v", few)
		}
		// the first's end signed: one signature is enough, suspended or not
		self.signedBy(1, owner, second)
		self.setSuspended(t, owner, second, true)
		if result := self.remove(t, owner, second); result.Error != nil || self.in(second) {
			t.Fatalf("the second's removal: %+v", result.Error)
		}
	})
}

// Who suspends and whom: as the removal, never oneself nor the last Owner. An Admin suspends no Admin and brings back
// an Owner only while no live Owner is left.
func TestMemberSuspendRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberSuspendFixture(t, "suspend-who")
		admin := self.person(t, "suspend-who-admin", model.NetworkMemberRoleAdmin)
		otherAdmin := self.person(t, "suspend-who-other", model.NetworkMemberRoleAdmin)
		member := self.person(t, "suspend-who-member", model.NetworkMemberRoleMember)

		for name, act := range map[string]func(*SuspendNetworkMemberArgs, *session.ClientSession) (*SuspendNetworkMemberResult, error){
			"suspend": SuspendNetworkMember, "restore": RestoreNetworkMember,
		} {
			if result, err := act(&SuspendNetworkMemberArgs{MemberId: admin.member.MemberId}, member.teamSession); err == nil || !strings.HasPrefix(err.Error(), "403 ") || result != nil {
				t.Errorf("a Member's %s answered %+v %v", name, result, err)
			}
			apiKey := session.Testing_CreateClientSession(self.ctx, owner.teamSession.ByJwt)
			apiKey.ApiKeyAuthenticated = true
			if result, err := act(&SuspendNetworkMemberArgs{MemberId: member.member.MemberId}, apiKey); err == nil || !strings.HasPrefix(err.Error(), "403 ") || result != nil {
				t.Errorf("an API key's %s answered %+v %v", name, result, err)
			}
			apiKey.Cancel()
		}
		if _, message := self.setSuspended(t, admin, otherAdmin, true); message != networkMemberRemoveAdminSetMessage || !self.signsIn(otherAdmin) {
			t.Errorf("an Admin suspended an Admin: %q", message)
		}
		if code, _ := self.setSuspended(t, owner, owner, true); code != SuspendNetworkMemberSelfCode {
			t.Errorf("an Owner suspended themselves: %q", code)
		}
		if _, message := self.setSuspended(t, admin, owner, true); message != networkMemberRemoveAdminSetMessage || !self.signsIn(owner) {
			t.Errorf("an Admin suspended the Owner: %q", message)
		}
		if code, message := self.setSuspended(t, admin, member, true); code != "" || message != "" || self.signsIn(member) {
			t.Errorf("an Admin didn't suspend a Member: %q %q", code, message)
		}
		if code, message := self.setSuspended(t, admin, member, false); code != "" || message != "" || !self.signsIn(member) {
			t.Errorf("an Admin didn't bring back a Member: %q %q", code, message)
		}

		// the identity provider alone suspends the last Owner, whom an Admin
		// brings back then, and not the Admin whom that Owner suspended
		if code, message := self.setSuspended(t, owner, otherAdmin, true); code != "" || message != "" || self.signsIn(otherAdmin) {
			t.Errorf("the Owner didn't suspend an Admin: %q %q", code, message)
		}
		secondOwner := self.person(t, "suspend-who-second", model.NetworkMemberRoleOwner)
		self.setSuspended(t, owner, secondOwner, true)
		if _, message := self.setSuspended(t, admin, secondOwner, false); message != networkMemberRemoveAdminSetMessage {
			t.Errorf("an Admin brought back an Owner beside a live one: %q", message)
		}
		memberId := owner.member.MemberId
		server.Tx(self.ctx, func(tx server.PgTx) {
			_, err := model.SuspendNetworkMemberInTx(self.ctx, tx, &model.NetworkMemberSuspend{
				NetworkId: self.teamNetworkId, MemberId: memberId, Time: server.NowUtc(), RemovalWaits: true,
				Event: &model.AdminEvent{
					NetworkId: self.teamNetworkId, ActorKind: model.AdminEventActorScim, Action: model.AdminEventActionMemberSuspend,
					TargetKind: model.AdminEventTargetMember, TargetId: &memberId, Result: model.AdminEventResultOk,
				},
			})
			server.Raise(err)
		})
		if _, message := self.setSuspended(t, admin, otherAdmin, false); message != networkMemberRemoveAdminSetMessage || self.signsIn(otherAdmin) {
			t.Errorf("an Admin brought back an Admin while no Owner is left: %q", message)
		}
		if code, message := self.setSuspended(t, admin, owner, false); code != "" || message != "" || !self.signsIn(owner) {
			t.Errorf("an Admin didn't bring back the Owner of a team with none: %q %q", code, message)
		}
		if code, message := self.setSuspended(t, owner, otherAdmin, false); code != "" || message != "" || !self.signsIn(otherAdmin) {
			t.Errorf("the Owner didn't bring back an Admin: %q %q", code, message)
		}
	})
}

// What a person is told of their Teams before they delete their account, and what is so once they did. Of three admins
// at two signatures, the first's account is deleted and its end not signed: the second is told whose end still needs
// their signature, by a personal sign-in and by the Team's. Signed before they go, nothing is told. Gone without, the
// deletion goes on, the Team stands short, and an Owner still removes a Member and suspends one.
func TestAccountRemovalTellsOfTheEndsStillToSign(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberSuspendFixture(t, "goes")
		newNetworkRemoveStripeFake(t)
		first := self.person(t, "goes-first", model.NetworkMemberRoleAdmin)
		second := self.person(t, "goes-second", model.NetworkMemberRoleAdmin)
		member := self.person(t, "goes-member", model.NetworkMemberRoleMember)
		other := self.person(t, "goes-other", model.NetworkMemberRoleMember)
		read := func(clientSession *session.ClientSession) []*AccountRemovalTeam {
			t.Helper()
			result, err := accountRemovalTeams(clientSession, self.removals.adminSignatures)
			if err != nil || result == nil || result.Teams == nil {
				t.Fatalf("the teams: %+v %v", result, err)
			}
			return result.Teams
		}
		gone := func(person *lastOwnerRoutePerson) {
			t.Helper()
			if result, err := NetworkRemove(person.session); err != nil || result == nil || result.Error != nil || self.in(person) {
				t.Fatalf("the account's deletion answered %+v %v", result, err)
			}
		}
		standing := func() model.NetworkAdminsStanding {
			return model.GetNetworkAdminsStanding(self.ctx, self.teamNetworkId, self.signatures)
		}

		self.signedBy(2, owner, first, second)
		if teams := read(second.session); len(teams) != 0 {
			t.Fatalf("with everybody there: %+v", teams[0])
		}
		gone(first)
		connect.AssertEqual(t, standing(), model.NetworkAdminsStandingOneLeft)
		for name, clientSession := range map[string]*session.ClientSession{"their own network": second.session, "the Team": second.teamSession} {
			teams := read(clientSession)
			if len(teams) != 1 || teams[0].NetworkId != self.teamNetworkId || teams[0].NetworkName != self.teamName ||
				teams[0].Code != model.NetworkMemberEndAdminsUnsigned || !slices.Equal(teams[0].UnsignedMemberIds, []server.Id{first.member.MemberId}) {
				t.Errorf("signed in to %s they are told %+v", name, teams)
			}
		}
		if teams := read(member.session); len(teams) != 0 {
			t.Errorf("a Member is told of %+v", teams[0])
		}
		self.signaturesErr = errors.New("synthetic")
		if teams := read(second.session); len(teams) != 1 || teams[0].Code != RemoveNetworkMemberLogUnreadCode {
			t.Errorf("with a log that didn't read: %+v", teams)
		}
		self.signaturesErr = nil

		// signed before they go: the team comes down to one signature
		self.signedBy(1, owner, second)
		if teams := read(second.session); len(teams) != 0 {
			t.Errorf("with the end signed: %+v", teams[0])
		}
		connect.AssertEqual(t, standing(), model.NetworkAdminsStandingFine)

		// gone without signing
		self.signedBy(2, owner, first, second)
		gone(second)
		connect.AssertEqual(t, standing(), model.NetworkAdminsStandingShort)
		if !self.signsIn(owner) || !self.signsIn(member) || !self.signsIn(other) {
			t.Fatal("the deletion took somebody else's sign-in")
		}
		if result := self.remove(t, owner, member); result.Error != nil || self.in(member) {
			t.Errorf("the Owner no longer removes a Member: %+v", result.Error)
		}
		if code, message := self.setSuspended(t, owner, other, true); code != "" || message != "" || self.signsIn(other) {
			t.Errorf("the Owner no longer ends a Member's access: %q %q", code, message)
		}
	})
}
