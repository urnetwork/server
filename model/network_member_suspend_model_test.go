//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Suspends the member as a person does, or as the identity provider with waits.
func suspendTestMember(t testing.TB, ctx context.Context, networkId server.Id, memberId server.Id, waits bool) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := SuspendNetworkMemberInTx(ctx, tx, &NetworkMemberSuspend{
			NetworkId: networkId, MemberId: memberId, Time: server.NowUtc(), RemovalWaits: waits,
			Event: testSuspensionEvent(networkId, memberId, AdminEventActionMemberSuspend),
		})
		server.Raise(err)
	})
}

func restoreTestMember(t testing.TB, ctx context.Context, networkId server.Id, memberId server.Id, byProvider bool) (restored bool) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		restored, err = RestoreNetworkMemberInTx(ctx, tx, networkId, memberId, byProvider,
			testSuspensionEvent(networkId, memberId, AdminEventActionMemberRestore))
		server.Raise(err)
	})
	return
}

func testSuspensionEvent(networkId server.Id, memberId server.Id, action string) *AdminEvent {
	event := newTestMemberRemovalEvent(networkId, memberId)
	event.Action = action
	return event
}

// A suspended member is still in the team with their role and reaches nothing:
// no sign-in, no key of theirs. Brought back, all of it works again. Who
// suspended decides who brings back: the provider leaves alone what a person
// did, and a person takes back both. A statement of the log that touches the
// member doesn't admit them again.
func TestASuspendedMemberReachesNothingUntilBroughtBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		memberId := team.creator.MemberId
		created := createTestAuthKey(t, team.creatorSession, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 3}, server.NowUtc())
		signIn := *team.creatorSession.ByJwt
		reaches := func() bool {
			member := GetNetworkMember(team.ctx, memberId)
			if member == nil || member.Role != NetworkMemberRoleAdmin {
				t.Fatalf("the member is %+v", member)
			}
			valid := session.ValidateByJwtState(team.ctx, &signIn, false) == nil
			if valid == member.Pending || valid != (ResolveNetworkSignIn(team.ctx, member.UserId, team.networkId, server.NowUtc()) != nil) {
				t.Fatalf("the sign-in stands %t for a member pending %t", valid, member.Pending)
			}
			return valid
		}
		if !reaches() {
			t.Fatal("the member reaches nothing to begin with")
		}

		suspendTestMember(t, team.ctx, team.networkId, memberId, true)
		if reaches() {
			t.Fatal("a suspended member still signs in")
		}
		if !testAuthKeyExists(t, team.ctx, *created.AuthKeyId) {
			t.Error("a suspension ended the member's key for good")
		}
		team.landSameAdmins(t)
		if reaches() {
			t.Fatal("a statement of the log admitted a suspended member")
		}
		suspendTestMember(t, team.ctx, team.networkId, memberId, false)
		if !restoreTestMember(t, team.ctx, team.networkId, memberId, true) || reaches() {
			t.Fatal("the provider brought back somebody whom a person suspended too")
		}
		if restoreTestMember(t, team.ctx, team.networkId, memberId, true) {
			t.Error("the provider brought them back a second time")
		}
		if !restoreTestMember(t, team.ctx, team.networkId, memberId, false) || !reaches() {
			t.Fatal("the member is not back")
		}
		suspendTestMember(t, team.ctx, team.networkId, memberId, true)
		if !restoreTestMember(t, team.ctx, team.networkId, memberId, false) || !reaches() {
			t.Fatal("a person didn't bring back whom the provider suspended")
		}

		// who isn't admitted yet reaches nothing that could end
		waiting := addTestSignInMember(t, team.ctx, team.networkId, server.NewId(), NetworkMemberRoleMember, true)
		server.Tx(team.ctx, func(tx server.PgTx) {
			for memberId, want := range map[server.Id]error{waiting.MemberId: ErrNetworkMemberNotAdmitted, server.NewId(): ErrNetworkMemberNotFound} {
				if _, err := SuspendNetworkMemberInTx(team.ctx, tx, &NetworkMemberSuspend{
					NetworkId: team.networkId, MemberId: memberId, Time: server.NowUtc(),
					Event: testSuspensionEvent(team.networkId, memberId, AdminEventActionMemberSuspend),
				}); !errors.Is(err, want) {
					t.Errorf("the suspension answered %v, want %v", err, want)
				}
			}
		})
	})
}

// Lands an AdminSet that names the same two, which applies every member's row
// again.
func (self *creatorRoleTeam) landSameAdmins(t testing.TB) {
	t.Helper()
	self.land(t, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
		Header: self.world.Header(),
		Owners: [][]byte{sidecar.Id(self.owner.MemberId).Bytes()},
		Admins: [][]byte{sidecar.Id(self.creator.MemberId).Bytes()},
	})
}

// A statement by a suspended member's device is refused at the server, as one
// with no authority, and changes nothing; the same statement is taken once the
// team brought them back.
func TestASuspendedMembersSignatureIsNotTaken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		team.sequencer.settings.SuspendedSignatures = checkConfigSuspendedSignatures
		signed := team.world.SignAsOwner(bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Header: team.world.Header(),
			Owners: [][]byte{sidecar.Id(team.owner.MemberId).Bytes()},
		})
		tip := func() uint64 {
			state, err := team.sequencer.CaughtUpState(team.ctx, team.networkId)
			if err != nil || state == nil {
				t.Fatalf("the tip state: %v", err)
			}
			return state.Pin().GetVersion()
		}
		before := tip()
		suspendTestMember(t, team.ctx, team.networkId, team.owner.MemberId, true)
		_, err := team.sequencer.AppendStatement(team.ctx, team.networkId, signed)
		refusal := &ConfigLogError{}
		if !errors.As(err, &refusal) || refusal.Status != 403 || tip() != before {
			t.Fatalf("a suspended member's statement answered %v at %d, before %d", err, tip(), before)
		}
		// another member's suspension refuses nobody else
		restoreTestMember(t, team.ctx, team.networkId, team.owner.MemberId, true)
		suspendTestMember(t, team.ctx, team.networkId, team.creator.MemberId, false)
		if _, err := team.sequencer.AppendStatement(team.ctx, team.networkId, signed); err != nil || tip() != before+1 {
			t.Fatalf("the statement of one who was brought back answered %v at %d", err, tip())
		}
	})
}

// A proposal that a suspended member signed doesn't activate while they are
// suspended: its task looks again later and activates it once they are back.
func TestAnActivationWaitsForItsSuspendedSigner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(testing.TB) {
		net := newTestConfigLogActivationNet(t)
		owner := net.Owner()
		key := net.ownerKey()
		suspended := true
		net.sequencer.settings.SuspendedSignatures = func(ctx context.Context, networkId server.Id, memberIds []sidecar.Id) error {
			if suspended && slices.Contains(memberIds, owner.MemberId) {
				return errConfigSuspendedSignature
			}
			return nil
		}
		// the proposal went in before the suspension
		suspended = false
		phone := net.Device("owner phone", owner.MemberId)
		phoneId := net.ProposeByRecovery(key, phone)
		due := net.mustSchedule(phoneId)
		suspended = true
		net.waitUntil(due)
		waits := net.run(phoneId)
		if waits.N != nil || waits.RunAt == nil || !waits.RunAt.Equal(net.Clock().Now().Add(net.settings.ActivationRecheckInterval)) || net.Admitted(phone) {
			t.Fatalf("a run while the signer is suspended: %+v", waits)
		}
		if _, err := net.sequencer.AppendTick(net.Context(), server.Id(net.NetworkId()), &bridge.ApiTick{ActivatedProposalIds: [][]byte{bytes.Clone(phoneId)}}); err == nil {
			t.Fatal("a tick activated what a suspended member signed")
		}
		suspended = false
		net.waitUntil(*waits.RunAt)
		if activated := net.run(phoneId); activated.N == nil || !net.Admitted(phone) {
			t.Fatalf("the run once the signer is back: %+v", activated)
		}
		net.CheckAgreement()
	})
}

// An end that the provider made waits while it would strand the team's admins
// and goes on by itself once it doesn't: with its MemberRevoke queued, and its
// event the provider's. Somebody brought back meanwhile stays.
func TestAWaitingRemovalGoesOnByItself(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		first, _ := joinTestTeamMember(t, team.ctx, team.networkId, server.NewId(), NetworkMemberRoleAdmin)
		second := team.creator
		signatures := &NetworkAdminSignatures{Needed: 2, MemberIds: []server.Id{team.owner.MemberId, first.MemberId, second.MemberId}}
		read := func(ctx context.Context, networkId server.Id) (*NetworkAdminSignatures, error) {
			return signatures, nil
		}
		pass := func() []server.Id {
			ended, err := EndWaitingNetworkMemberRemovals(team.ctx, team.networkId, read, server.NowUtc())
			if err != nil {
				t.Fatal(err)
			}
			return ended
		}

		denyTestMember(t, team.ctx, team.networkId, first.MemberId, newTestMemberRemovalEvent(team.networkId, first.MemberId))
		suspendTestMember(t, team.ctx, team.networkId, second.MemberId, true)
		if networkIds := ListNetworksWithWaitingMemberRemovals(team.ctx, nil, 10); !slices.Contains(networkIds, team.networkId) {
			t.Fatalf("the teams where an end waits: %v", networkIds)
		}
		if ended := pass(); len(ended) != 0 || GetNetworkMember(team.ctx, second.MemberId) == nil {
			t.Fatalf("an end that strands the team went on: %v", ended)
		}
		if _, err := EndWaitingNetworkMemberRemovals(team.ctx, team.networkId, func(context.Context, server.Id) (*NetworkAdminSignatures, error) {
			return nil, errors.New("synthetic")
		}, server.NowUtc()); err == nil || GetNetworkMember(team.ctx, second.MemberId) == nil {
			t.Fatalf("a log that did not read: %v", err)
		}

		// the others signed the first's end, which leaves two and one signature
		signatures = &NetworkAdminSignatures{Needed: 1, MemberIds: []server.Id{team.owner.MemberId, second.MemberId}}
		headSeq := testAdminEventHead(team.ctx, team.networkId)
		if ended := pass(); !slices.Equal(ended, []server.Id{second.MemberId}) || GetNetworkMember(team.ctx, second.MemberId) != nil {
			t.Fatalf("the end that waited did not go on: %v", ended)
		}
		events := testAdminEventsAfter(team.ctx, team.networkId, headSeq)
		if len(events) == 0 || events[len(events)-1].Action != AdminEventActionScimDeactivate || events[len(events)-1].ActorKind != AdminEventActorScim {
			t.Errorf("the end's events: %+v", events)
		}
		server.Tx(team.ctx, func(tx server.PgTx) {
			changes := GetNetworkScimChangesInTx(team.ctx, tx, team.networkId, server.NowUtc().Add(-DefaultNetworkScimSettings().ChangeRetention), NetworkScimChangeKindMemberRevoke)
			if len(changes) != 1 || changes[0].MemberId == nil || *changes[0].MemberId != second.MemberId {
				t.Errorf("the MemberRevoke queued: %+v", changes)
			}
		})
		if slices.Contains(ListNetworksWithWaitingMemberRemovals(team.ctx, nil, 1000), team.networkId) {
			t.Error("an end still waits")
		}

		third, _ := joinTestTeamMember(t, team.ctx, team.networkId, server.NewId(), NetworkMemberRoleAdmin)
		suspendTestMember(t, team.ctx, team.networkId, third.MemberId, true)
		restoreTestMember(t, team.ctx, team.networkId, third.MemberId, false)
		if ended := pass(); len(ended) != 0 || GetNetworkMember(team.ctx, third.MemberId) == nil {
			t.Fatalf("somebody brought back was removed: %v", ended)
		}
	})
}

// Of three admins at two signatures: with nobody gone nothing is told; once one
// is gone whose end nobody signed the others hear that one more loss would
// strand them, and once a second is gone that it has happened. A suspended
// admin still counts as one who can sign, and with the ends signed nothing is
// told any more.
func TestTheOthersHearOfAnEndThatIsOwed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		newKeyNoticeAccount(t, team.ctx, team.owner.UserId, newKeyNoticeEmail("owner"))
		first, _ := joinTestTeamMember(t, team.ctx, team.networkId, server.NewId(), NetworkMemberRoleAdmin)
		second := team.creator
		signatures := &NetworkAdminSignatures{Needed: 2, MemberIds: []server.Id{team.owner.MemberId, first.MemberId, second.MemberId}}
		told := func(want NetworkAdminsStanding, action string) {
			t.Helper()
			settleTestNotices(team.ctx, team.networkId)
			if result := noticeNetworkAdminsStanding(team.ctx, team.networkId, signatures, server.NowUtc()); result.Standing != want {
				t.Fatalf("the team stands %q, want %q", result.Standing, want)
			}
			notices := unsentTestNotices(t, team.ctx, team.networkId, SecurityNetworkAuthorityTemplateName)
			if action == "" {
				if len(notices) != 0 {
					t.Fatalf("%d notices with nothing owed", len(notices))
				}
				return
			}
			if len(notices) == 0 {
				t.Fatalf("nobody was told of %s", action)
			}
			for _, notice := range notices {
				if changes := notice.changes(t); len(changes) != 1 || changes[0]["action"] != action {
					t.Errorf("the notice says %v, want %s", changes, action)
				}
			}
		}

		told(NetworkAdminsStandingFine, "")
		suspendTestMember(t, team.ctx, team.networkId, second.MemberId, false)
		told(NetworkAdminsStandingFine, "")
		denyTestMember(t, team.ctx, team.networkId, first.MemberId, newTestMemberRemovalEvent(team.networkId, first.MemberId))
		told(NetworkAdminsStandingOneLeft, SecurityNetworkAuthorityAdminEndOwed)
		restoreTestMember(t, team.ctx, team.networkId, second.MemberId, false)
		told(NetworkAdminsStandingOneLeft, SecurityNetworkAuthorityAdminEndOwed)
		denyTestMember(t, team.ctx, team.networkId, second.MemberId, newTestMemberRemovalEvent(team.networkId, second.MemberId))
		told(NetworkAdminsStandingShort, SecurityNetworkAuthorityAdminsShort)
		signatures = &NetworkAdminSignatures{Needed: 1, MemberIds: []server.Id{team.owner.MemberId}}
		told(NetworkAdminsStandingFine, "")
		signatures = nil
		told(NetworkAdminsStandingFine, "")
	})
}
