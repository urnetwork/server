//go:build sidecar_pending

package model

// Invites that end before their time (network_invite_end.go), on Postgres with MG1 and MG6: nobody joins a team by an
// invite whose maker was removed or may invite nobody any more, nor comes back by an invite from before their own
// removal, also where the two happen at one moment or the removal has reached the log alone.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A member of the fixture's team with a role, and their team credential.
func (self *inviteFixture) member(t testing.TB, label string, role NetworkMemberRole) (member *NetworkMember, email string, caller *session.ClientSession) {
	t.Helper()
	_, userId, email, _ := testTeamPersonalNetwork(t, self.ctx, label)
	member = addTestSignInMember(t, self.ctx, self.teamNetworkId, userId, role, false)
	return member, strings.ToLower(email), self.callerOf(member)
}

// The member's team credential.
func (self *inviteFixture) callerOf(member *NetworkMember) *session.ClientSession {
	return session.Testing_CreateClientSession(self.ctx, &session.ByJwt{
		NetworkId: self.teamNetworkId, UserId: member.UserId, MemberId: &member.MemberId,
	})
}

// caller's invite of email for 30 days.
func (self *inviteFixture) inviteBy(t testing.TB, caller *session.ClientSession, email string) *CreateNetworkMemberInviteResult {
	t.Helper()
	result, err := self.invites.create(&CreateNetworkMemberInviteArgs{Email: email, Role: NetworkMemberRoleAdmin, ExpireDays: 30}, caller)
	if err != nil || result.Error != nil {
		t.Fatalf("the invite: %v %+v", err, result)
	}
	return result
}

func (self *inviteFixture) accept(created *CreateNetworkMemberInviteResult, person *session.ClientSession) (*AcceptNetworkMemberInviteResult, error) {
	return self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
}

// Fails unless the person is refused with message and is no member after it.
func (self *inviteFixture) requireNoWayIn(t testing.TB, name string, created *CreateNetworkMemberInviteResult, person *session.ClientSession, message string) {
	t.Helper()
	result, err := self.accept(created, person)
	if err != nil || result.Error == nil || result.Error.Message != message || result.MemberId != nil {
		t.Errorf("%s: %v %+v", name, err, result)
	}
	if member := GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.ByJwt.UserId); member != nil {
		t.Errorf("%s: the person is a member", name)
	}
}

// Whether the invite's row is there.
func (self *inviteFixture) held(t testing.TB, created *CreateNetworkMemberInviteResult) bool {
	t.Helper()
	found, _, _, _ := self.inviteRow(t, *created.InviteId)
	return found
}

// The two ways a membership ends: the log's removal and the server's denial.
func testInviteRemovals() map[string]func(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) error {
	return map[string]func(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) error{
		"signed": func(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) error {
			return removeConfigMemberInTx(ctx, tx, networkId, memberId, server.NowUtc(), newTestMemberRemovalEvent(networkId, memberId))
		},
		"denied": func(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) error {
			_, err := DenyNetworkMemberInTx(ctx, tx, &NetworkMemberDenial{
				NetworkId: networkId, MemberId: memberId, Time: server.NowUtc(), Event: newTestMemberRemovalEvent(networkId, memberId),
			})
			return err
		},
	}
}

// An admin who invited a second account of theirs, and their own address, comes back by neither once an Owner removed
// them. Another inviter's invites stand.
func TestARemovedAdminsInvitesLetNobodyIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for name, remove := range testInviteRemovals() {
			self := newInviteFixture(t)
			admin, adminEmail, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
			_, _, secondEmail, second := testTeamPersonalNetwork(t, self.ctx, "second")
			_, _, otherEmail, other := testTeamPersonalNetwork(t, self.ctx, "other")
			toSecond := self.inviteBy(t, adminCaller, secondEmail)
			toThemselves := self.inviteBy(t, adminCaller, adminEmail)
			byOwner := self.inviteBy(t, self.owner, otherEmail)
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(remove(self.ctx, tx, self.teamNetworkId, admin.MemberId))
			})
			connect.AssertEqual(t, self.held(t, toSecond), false)
			connect.AssertEqual(t, self.held(t, toThemselves), false)
			self.requireNoWayIn(t, name+": their second account", toSecond, second, networkInviteInvalidMessage)
			removed := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: server.NewId(), UserId: admin.UserId})
			self.requireNoWayIn(t, name+": themselves", toThemselves, removed, networkInviteInvalidMessage)
			if result, err := self.accept(byOwner, other); err != nil || result.Error != nil {
				t.Errorf("%s: the Owner's invite: %v %+v", name, err, result)
			}
		}
	})
}

// A person with several open invites, by several admins and to several addresses of theirs, is in by one: the others
// end then, and those made since end with their removal. One made after the removal lets them in again.
func TestARemovedPersonsOpenInvitesEndWithThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for name, remove := range testInviteRemovals() {
			self := newInviteFixture(t)
			_, _, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
			_, userId, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
			work := "work-" + userId.String() + "@example.com"
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					self.ctx,
					// a person has one address with a password, so a second one comes with another sign-in
					`INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth) VALUES ($1, $2, 'synthetic', $3)`,
					userId, string(SsoAuthTypeGoogle), strings.ToUpper(work[:1])+work[1:],
				))
			})
			first, second, toWork := self.inviteBy(t, self.owner, email), self.inviteBy(t, adminCaller, email), self.inviteBy(t, adminCaller, work)
			stranger := self.inviteBy(t, adminCaller, "stranger@example.com")
			joined, err := self.accept(first, person)
			if err != nil || joined.Error != nil {
				t.Fatalf("%s: the accept: %v %+v", name, err, joined)
			}
			connect.AssertEqual(t, self.held(t, first), true)
			connect.AssertEqual(t, self.held(t, second), false)
			connect.AssertEqual(t, self.held(t, toWork), false)

			again, againToWork := self.inviteBy(t, self.owner, email), self.inviteBy(t, adminCaller, work)
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(remove(self.ctx, tx, self.teamNetworkId, *joined.MemberId))
			})
			for label, created := range map[string]*CreateNetworkMemberInviteResult{
				"the one accepted": first, "the second": second, "the second address's": toWork,
				"one made while a member": again, "one made to the second address while a member": againToWork,
			} {
				connect.AssertEqual(t, self.held(t, created), false)
				self.requireNoWayIn(t, name+": "+label, created, person, networkInviteInvalidMessage)
			}
			connect.AssertEqual(t, self.held(t, stranger), true)
			if result, err := self.accept(self.inviteBy(t, self.owner, email), person); err != nil || result.Error != nil {
				t.Errorf("%s: an invite after the removal: %v %+v", name, err, result)
			}
		}
	})
}

// The invites follow the log: a role that invites nobody ends them, and before the database has heard of a removal or
// a role that a device signed, an acceptance already is refused. A log that doesn't read lets nobody in and spends
// nothing.
func TestAnInviteIsHeldToTheLogsWordOnItsMaker(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		self := &inviteFixture{
			ctx: team.ctx, teamNetworkId: team.networkId, ownerUserId: team.owner.UserId, ownerMemberId: team.owner.MemberId, now: server.NowUtc(),
		}
		tipState := team.sequencer.CaughtUpState
		self.invites = &networkInvites{
			settings: DefaultNetworkInviteSettings(),
			now:      func() time.Time { return self.now },
			tierOf:   func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam },
			tipState: func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
				return tipState(ctx, networkId)
			},
		}
		// lands a statement of the Owner's device and leaves its effects to a task that is late
		landAlone := func(signed []byte) {
			pin, err := team.sequencer.AppendStatement(team.ctx, team.networkId, signed)
			if err != nil {
				t.Fatal(err)
			}
			team.world.SetTip(pin)
		}
		applyEffects := func() {
			if _, err := ApplyConfigLogEffects(team.ctx, team.sequencer, team.networkId, DefaultConfigLogEffectsSettings()); err != nil {
				t.Fatal(err)
			}
		}
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		admin := self.callerOf(team.creator)

		created := self.inviteBy(t, admin, email)
		tipState = func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			return nil, errors.New("synthetic")
		}
		if result, err := self.accept(created, person); err == nil || !strings.HasPrefix(err.Error(), "503 ") || strings.Contains(err.Error(), "synthetic") {
			t.Errorf("a log that does not read: %v %+v", err, result)
		}
		connect.AssertEqual(t, self.held(t, created), true)
		tipState = team.sequencer.CaughtUpState

		// the role is lowered in the log alone, then in the database too, and given back
		landAlone(team.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Header: team.world.Header(), Owners: [][]byte{sidecar.Id(team.owner.MemberId).Bytes()},
		}))
		if access, ok := MemberRole(self.ctx, team.networkId, team.creator.MemberId); !ok || access.Role != NetworkMemberRoleAdmin {
			t.Fatalf("the database's role is %q (%t) before the effects", access.Role, ok)
		}
		self.requireNoWayIn(t, "a role lowered in the log alone", created, person, networkInviteInvalidMessage)
		applyEffects()
		connect.AssertEqual(t, self.held(t, created), false)
		self.requireNoWayIn(t, "a lowered role", created, person, networkInviteInvalidMessage)
		team.setCreatorAdmin(t, true)
		self.requireNoWayIn(t, "a role given back", created, person, networkInviteInvalidMessage)

		// an invite made with the role held again stands, until the log removes its maker
		created = self.inviteBy(t, admin, email)
		landAlone(team.world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_REVOKE, &bridge.MemberRevoke{
			Header: team.world.Header(), MemberId: sidecar.Id(team.creator.MemberId).Bytes(),
		}))
		if _, ok := MemberRole(self.ctx, team.networkId, team.creator.MemberId); !ok {
			t.Fatal("the database removed the member before the effects")
		}
		self.requireNoWayIn(t, "a removal in the log alone", created, person, networkInviteInvalidMessage)
		applyEffects()
		connect.AssertEqual(t, self.held(t, created), false)
		self.requireNoWayIn(t, "a removal", created, person, networkInviteInvalidMessage)
	})
}

// An inviter whose sign-in through the team's IdP ran out may invite nobody until they sign in again, and their invites
// wait for it. An invite that names no maker lets nobody in.
func TestAnInviteWaitsForItsMakersSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		admin, _, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")
		_, _, _, stranger := testTeamPersonalNetwork(t, self.ctx, "stranger")
		created := self.inviteBy(t, adminCaller, email)
		signedInUntil := func(deadline time.Time) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE member_id = $1`, admin.MemberId, deadline.UTC()))
			})
		}
		signedInUntil(self.now)
		self.requireNoWayIn(t, "the maker must sign in", created, person, networkInviteInviterSignInMessage)
		// only the person it is for hears anything of its maker
		self.requireNoWayIn(t, "another person", created, stranger, networkInviteOtherEmailMessage)
		signedInUntil(self.now.Add(time.Hour))
		if result, err := self.accept(created, person); err != nil || result.Error != nil {
			t.Errorf("the maker signed in: %v %+v", err, result)
		}

		_, _, nobodysEmail, nobodys := testTeamPersonalNetwork(t, self.ctx, "nobodys")
		unnamed := self.inviteBy(t, adminCaller, nobodysEmail)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_invite SET inviter_member_id = NULL WHERE invite_id = $1`, *unnamed.InviteId))
		})
		self.requireNoWayIn(t, "no maker", unnamed, nobodys, networkInviteInvalidMessage)
	})
}

// Waits until a transaction of the test's database waits for another's lock.
func requireInviteLockWait(t testing.TB, ctx context.Context) {
	t.Helper()
	deadline := time.Now().Add(testInviteLockWait)
	for time.Now().Before(deadline) {
		waiting := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_stat_activity
					WHERE datname = current_database() AND pid <> pg_backend_pid() AND 0 < cardinality(pg_blocking_pids(pid))
				)
			`).Scan(&waiting))
		})
		if waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("nothing waits")
}

// Under the bound a transaction waits for a lock (server.PgLockTimeout), past which it fails.
const testInviteLockWait = 1500 * time.Millisecond

// A removal and an acceptance at one moment are one after the other, whichever began first. The removal first: the
// acceptance that waited for it is refused. The acceptance first: the removal waits, and what it leaves is a member who
// joined before it and no invite. An invite that was being made while its maker was removed lets nobody in, though the
// removal's transaction, older than the invite, can't see its row.
func TestAnAcceptanceAndItsMakersRemovalComeOneAfterTheOther(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for name, remove := range testInviteRemovals() {
			self := newInviteFixture(t)
			ctx, cancel := context.WithTimeout(self.ctx, 30*time.Second)
			defer cancel()
			raised := func(run func()) (err error) {
				server.HandleError(run, func(raisedErr error) { err = raisedErr })
				return
			}
			_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "person")

			// the removal is done and not committed when the acceptance starts
			admin, _, adminCaller := self.member(t, "admin", NetworkMemberRoleAdmin)
			created := self.inviteBy(t, adminCaller, email)
			removed, commit, removal := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			// a transaction that conflicts runs again
			done := sync.OnceFunc(func() { close(removed) })
			go func() {
				removal <- raised(func() {
					server.Tx(ctx, func(tx server.PgTx) {
						server.Raise(remove(ctx, tx, self.teamNetworkId, admin.MemberId))
						done()
						<-commit
					})
				})
			}()
			select {
			case <-removed:
			case err := <-removal:
				t.Fatalf("%s: the removal ended before its commit: %v", name, err)
			}
			refused := make(chan struct{})
			go func() {
				defer close(refused)
				if err := raised(func() {
					self.requireNoWayIn(t, name+": the removal first", created, person, networkInviteInvalidMessage)
				}); err != nil {
					t.Errorf("%s: the acceptance: %v", name, err)
				}
			}()
			requireInviteLockWait(t, ctx)
			close(commit)
			if err := <-removal; err != nil {
				t.Fatalf("%s: the removal: %v", name, err)
			}
			<-refused

			// the acceptance holds its locks when the removal starts
			admin, _, adminCaller = self.member(t, "admin", NetworkMemberRoleAdmin)
			created = self.inviteBy(t, adminCaller, email)
			tierOf := self.invites.tierOf
			holding, release, accepted := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			hold := sync.OnceFunc(func() { close(holding) })
			accepting := *self.invites
			accepting.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier {
				hold()
				<-release
				return tierOf(ctx, networkId)
			}
			go func() {
				accepted <- raised(func() {
					result, err := accepting.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
					server.Raise(err)
					if result.Error != nil {
						server.Raise(errors.New(result.Error.Message))
					}
				})
			}()
			select {
			case <-holding:
			case err := <-accepted:
				t.Fatalf("%s: the acceptance ended before it held its locks: %v", name, err)
			}
			go func() {
				removal <- raised(func() {
					server.Tx(ctx, func(tx server.PgTx) { server.Raise(remove(ctx, tx, self.teamNetworkId, admin.MemberId)) })
				})
			}()
			requireInviteLockWait(t, ctx)
			close(release)
			if err := errors.Join(<-accepted, <-removal); err != nil {
				t.Fatalf("%s: the acceptance first: %v", name, err)
			}
			connect.AssertEqual(t, GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, person.ByJwt.UserId) != nil, true)

			// the invite is being made when the removal starts
			admin, _, adminCaller = self.member(t, "admin", NetworkMemberRoleAdmin)
			_, _, lateEmail, late := testTeamPersonalNetwork(t, self.ctx, "late")
			atNotice, finish, made := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			notice := sync.OnceFunc(func() { close(atNotice) })
			making := session.Testing_CreateClientSession(context.WithValue(ctx, securityNoticeFaultKey{}, func(kind string, _ string) {
				if kind == SecurityNoticeNetworkAuthority {
					notice()
					<-finish
				}
			}), adminCaller.ByJwt)
			go func() {
				made <- raised(func() {
					var err error
					created, err = self.invites.create(&CreateNetworkMemberInviteArgs{Email: lateEmail, Role: NetworkMemberRoleMember, ExpireDays: 30}, making)
					server.Raise(err)
				})
			}()
			select {
			case <-atNotice:
			case err := <-made:
				t.Fatalf("%s: the invite ended before its notice: %v", name, err)
			}
			go func() {
				removal <- raised(func() {
					server.Tx(ctx, func(tx server.PgTx) { server.Raise(remove(ctx, tx, self.teamNetworkId, admin.MemberId)) })
				})
			}()
			requireInviteLockWait(t, ctx)
			close(finish)
			if err := errors.Join(<-made, <-removal); err != nil {
				t.Fatalf("%s: the invite made meanwhile: %v", name, err)
			}
			self.requireNoWayIn(t, name+": the invite made meanwhile", created, late, networkInviteInvalidMessage)
			making.Cancel()
		}
	})
}
