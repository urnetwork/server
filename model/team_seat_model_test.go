//go:build sidecar_pending

package model

// A Team's seats at the model (DESIGN.md 20.9; owner decisions 922, 929, 930, 934), on Postgres
// with MG6: who takes one, who waits for one, and what the tier reads of them. The subscriptions
// that buy them are controller/team_stripe_seats_db_test.go's and team_store_db_test.go's.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func testPutTeamSeats(ctx context.Context, networkId server.Id, seatCount int64, start time.Time, end time.Time) *TeamSeat {
	seat := &TeamSeat{
		Market: SubscriptionMarketStripe, SubscriptionRef: "sub_synthetic_" + networkId.String(), NetworkId: networkId,
		BaseSeatCount: 3, SeatCount: seatCount, NextSeatCount: seatCount, Renews: true,
		StartTime: start, PeriodStartTime: start, PeriodEndTime: end,
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(PutTeamSeatInTx(ctx, tx, seat))
	})
	return seat
}

// A paid Team grant in its window from a day before now, for a year: the tier the seats are counted by. With no
// team_seat row it is a Team of before seats were sold, where nobody waits.
func testPutTeamTier(ctx context.Context, networkId server.Id, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		insertTeamGrantBalanceInTx(ctx, tx, server.NewId(), networkId, now.UTC().Add(-24*time.Hour), now.UTC().AddDate(1, 0, 0), Gib, 0)
	})
	UpdateProNetwork(ctx, networkId)
}

func testMessageCount(ctx context.Context, networkId server.Id, templateName string) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`, networkId, templateName).Scan(&count))
	})
	return
}

// Who joins while every seat is taken waits with no access, whoever joins into a role that takes
// none does not, the money's contacts are told once, and a seat that becomes free goes to the one
// who has waited longest. A Team sold before the seats were holds nobody back.
func TestJoinWaitsWhileEverySeatIsTaken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		join := func(name string, role NetworkMemberRole) (*AcceptNetworkMemberInviteResult, *NetworkMember) {
			t.Helper()
			_, userId, email, person := testTeamPersonalNetwork(t, self.ctx, name)
			created := self.invite(t, email, role)
			accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
			if err != nil || accepted.Error != nil {
				t.Fatalf("%s joins: %v %+v", name, err, accepted.Error)
			}
			return accepted, GetNetworkMemberOfUser(self.ctx, self.teamNetworkId, userId)
		}
		admit := func() (admitted []*AdmittedTeamMember) {
			t.Helper()
			server.Tx(self.ctx, func(tx server.PgTx) {
				admitted = AdmitWaitingTeamMembersInTx(self.ctx, tx, self.teamNetworkId, self.now)
			})
			return
		}

		// no seats row: as before
		accepted, member := join("of-before", NetworkMemberRoleMember)
		connect.AssertEqual(t, accepted.WaitingForSeat, false)
		connect.AssertEqual(t, member.Pending, false)

		// three seats: the Owner, the member of before and one more
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		accepted, _ = join("third", NetworkMemberRoleMember)
		connect.AssertEqual(t, accepted.WaitingForSeat, false)
		first, firstMember := join("fourth", NetworkMemberRoleAdmin)
		connect.AssertEqual(t, first.WaitingForSeat, true)
		connect.AssertEqual(t, firstMember.Pending, true)
		self.now = self.now.Add(time.Minute)
		second, secondMember := join("fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, second.WaitingForSeat, true)
		connect.AssertEqual(t, secondMember.Pending, true)
		// an Auditor and a Billing admin take none, so they never wait
		for _, role := range []NetworkMemberRole{NetworkMemberRoleAuditor, NetworkMemberRoleBillingAdmin} {
			accepted, member = join(string(role), role)
			connect.AssertEqual(t, accepted.WaitingForSeat, false)
			connect.AssertEqual(t, member.Pending, false)
		}
		seats := GetTeamSeats(self.ctx, self.teamNetworkId, self.now)
		connect.AssertEqual(t, *seats, TeamSeats{Paid: 3, Used: 3, Waiting: 2})
		connect.AssertEqual(t, testMessageCount(self.ctx, self.teamNetworkId, TeamSeatWaitTemplateName), 2)
		connect.AssertEqual(t, ListTeamsWithWaitingMembers(self.ctx, nil, 10), []server.Id{self.teamNetworkId})
		connect.AssertEqual(t, len(admit()), 0)

		// the member list tells a wait for a seat from a wait for an admin
		teams := testNetworkTeams(func() time.Time { return self.now })
		teams.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam }
		listed, err := teams.getMembers(&GetNetworkMembersArgs{}, self.owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(listed.Members), 7)
		for _, member := range listed.Members {
			waits := member.MemberId == *first.MemberId || member.MemberId == *second.MemberId
			connect.AssertEqual(t, []bool{member.Pending, member.WaitingForSeat}, []bool{waits, waits})
		}

		// one leaves: the longest wait first
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_member WHERE network_id = $1 AND member_id <> $2 AND seat_wait_time IS NULL AND COALESCE(invited_role, role) = 'member' AND member_id = (SELECT MIN(member_id::text)::uuid FROM network_member WHERE network_id = $1 AND member_id <> $2 AND seat_wait_time IS NULL AND COALESCE(invited_role, role) = 'member')`, self.teamNetworkId, self.ownerMemberId))
		})
		admitted := admit()
		connect.AssertEqual(t, len(admitted), 1)
		connect.AssertEqual(t, admitted[0].MemberId, *first.MemberId)
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *first.MemberId).Pending, false)
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *second.MemberId).Pending, true)
		connect.AssertEqual(t, testMessageCount(self.ctx, self.teamNetworkId, TeamSeatReadyTemplateName), 1)
		connect.AssertEqual(t, len(admit()), 0)

		// a seat bought: the other
		testPutTeamSeats(self.ctx, self.teamNetworkId, 4, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, len(admit()), 1)
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *second.MemberId).Pending, false)
		connect.AssertEqual(t, len(ListTeamsWithWaitingMembers(self.ctx, nil, 10)), 0)
	})
}

// Two people who accept at the same moment, one seat left: one is in and one waits.
func TestTwoJoinsForTheLastSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 2, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		var group sync.WaitGroup
		waiting := make([]bool, 2)
		for i, name := range []string{"left", "right"} {
			_, _, email, person := testTeamPersonalNetwork(t, self.ctx, name)
			created := self.invite(t, email, NetworkMemberRoleMember)
			group.Add(1)
			go func() {
				defer group.Done()
				accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
				if err != nil || accepted.Error != nil {
					t.Errorf("%s joins: %v %+v", name, err, accepted)
					return
				}
				waiting[i] = accepted.WaitingForSeat
			}()
		}
		group.Wait()
		connect.AssertEqual(t, waiting[0] != waiting[1], true)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 2, Used: 2, Waiting: 1})
	})
}

// The tier's cache carries the paid seats, so a seat added is a pool grown at the next read, in
// every process, and a plan with none paid reads Community.
func TestTeamTierReadsThePaidSeats(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		skipWithoutProYml(t)
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		self := newInviteFixture(t)
		defer func(previous []string) { Pro().Team.SeatQuotas = previous }(Pro().Team.SeatQuotas)
		Pro().Team.SeatQuotas = []string{"data", "dns_entries"}
		now := server.NowUtc()
		seat := testPutTeamSeats(ctx, self.teamNetworkId, 3, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			_, _, err := GrantTeamSeatMonthInTx(ctx, tx, seat, 0, now)
			server.Raise(err)
		})
		UpdateProNetwork(ctx, self.teamNetworkId)
		pro := Pro().TierFor(NetworkTierPro).Sidecar.Limit("dns_entries")
		limit := func() int64 {
			return NetworkSidecarLimits(ctx, self.teamNetworkId).Limit("dns_entries")
		}
		connect.AssertEqual(t, NetworkTierOf(ctx, self.teamNetworkId), NetworkTierTeam)
		connect.AssertEqual(t, limit(), pro*3)
		testPutTeamSeats(ctx, self.teamNetworkId, 7, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		UpdateProNetwork(ctx, self.teamNetworkId)
		connect.AssertEqual(t, limit(), pro*7)
	})
}

// Who comes by the team's IdP waits for a seat too, and stays pending for an admin's admission when
// the seat comes, whichever of the two is first.
func TestIdpJoinWaitsForASeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _ := newTestIdpTeam(t, ctx)
		now := server.NowUtc()
		testPutTeamSeats(ctx, networkId, 1, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		testWriteTeamDomain(ctx, networkId, "team.example")
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(ctx, networkId), NetworkId: networkId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		join := func(sub string) server.Id {
			t.Helper()
			userId := server.NewId()
			Testing_CreateNetwork(ctx, server.NewId(), sub, userId)
			var err error
			server.Tx(ctx, func(tx server.PgTx) {
				_, err = ResolveNetworkSsoLoginInTx(ctx, tx, idp, &NetworkOidcIdentity{Sub: sub, Email: sub + "@team.example", EmailVerified: true}, &userId, now, DefaultNetworkIdpSettings())
			})
			connect.AssertEqual(t, err, nil)
			return userId
		}
		admit := func() []*AdmittedTeamMember {
			var admitted []*AdmittedTeamMember
			server.Tx(ctx, func(tx server.PgTx) {
				admitted = AdmitWaitingTeamMembersInTx(ctx, tx, networkId, now)
			})
			return admitted
		}
		first, second := join("employee-1"), join("employee-2")
		connect.AssertEqual(t, *GetTeamSeats(ctx, networkId, now), TeamSeats{Paid: 1, Used: 1, Waiting: 2})
		connect.AssertEqual(t, testMessageCount(ctx, networkId, TeamSeatWaitTemplateName), 2)

		// an admin's device admits the second while it waits, as the log says: it still waits for its seat, and is in as
		// soon as that comes
		secondMemberId := GetNetworkMemberOfUser(ctx, networkId, second).MemberId
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(mirrorConfigMemberAccessesInTx(ctx, tx, networkId, map[server.Id]configMemberAccess{secondMemberId: {role: bridge.MemberRole_MEMBER_ROLE_MEMBER, roleSet: true}}))
		})
		connect.AssertEqual(t, *GetTeamSeats(ctx, networkId, now), TeamSeats{Paid: 1, Used: 1, Waiting: 2})
		connect.AssertEqual(t, GetNetworkMemberOfUser(ctx, networkId, second).Pending, true)
		testPutTeamSeats(ctx, networkId, 3, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		connect.AssertEqual(t, len(admit()), 2)
		connect.AssertEqual(t, *GetTeamSeats(ctx, networkId, now), TeamSeats{Paid: 3, Used: 3})
		connect.AssertEqual(t, GetNetworkMemberOfUser(ctx, networkId, first).Pending, true)
		connect.AssertEqual(t, GetNetworkMemberOfUser(ctx, networkId, second).Pending, false)
	})
}

// A Team that a store bills is deleted only once the store was asked, as a Pro is, and its seats go
// with it.
func TestDeletedTeamAsksTheStoreThatBillsIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer testingSetTeamProConfig()()
		self := newInviteFixture(t)
		now := server.NowUtc()
		credit := func(market SubscriptionMarket, subscriptionRef string, purchaseToken string, transactionId string) {
			t.Helper()
			credited, err := CreditTeamStorePeriod(self.ctx, &TeamStorePeriod{
				NetworkId: self.teamNetworkId, Market: market, SubscriptionRef: subscriptionRef, PurchaseToken: purchaseToken,
				TransactionId: transactionId, ProductId: "team.seats3.monthly", SeatCount: 3,
				StartTime: now.Add(-time.Hour), EndTime: now.Add(30 * 24 * time.Hour), Renews: true,
			}, now)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)
		}
		credit(SubscriptionMarketApple, "apple_synthetic", "", "apple_synthetic")
		credit(SubscriptionMarketGoogle, "play_synthetic_sha256", "play_synthetic_token", "GPA.synthetic")
		snapshot := GetRemoveNetworkStoreSnapshot(self.ctx, self.teamNetworkId)
		connect.AssertEqual(t, snapshot.AppleTransactionIds, []string{"apple_synthetic"})
		connect.AssertEqual(t, snapshot.PlayPurchaseTokens, []string{"play_synthetic_token"})

		// no store was asked
		if removed, _ := RemoveNetwork(self.ctx, self.teamNetworkId, nil); removed || GetNetworkTeam(self.ctx, self.teamNetworkId) == nil {
			t.Fatal("a Team went while a store may still bill it")
		}
		removal := RemoveNetworkWithStoreSnapshot(self.ctx, self.teamNetworkId, nil, snapshot)
		connect.AssertEqual(t, removal.Outcome, RemoveNetworkRemoved)
		for _, table := range []string{"team_seat", "team_seat_grant", "team_seat_change"} {
			if count := testTeamCount(self.ctx, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, self.teamNetworkId); count != 0 {
				t.Fatalf("%s holds %d rows of the deleted Team", table, count)
			}
		}
	})
}

// Invites a new person as role and accepts for them. The invite's creation says what the accept finds: whether they
// wait, and then the roles that may add a seat, never a person.
func (self *inviteFixture) joinForSeat(t testing.TB, label string, role NetworkMemberRole) *AcceptNetworkMemberInviteResult {
	t.Helper()
	_, _, email, person := testTeamPersonalNetwork(t, self.ctx, label)
	created := self.invite(t, email, role)
	accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
	if err != nil || accepted.Error != nil {
		t.Fatalf("%s's accept: %v %+v", label, err, accepted)
	}
	connect.AssertEqual(t, created.SeatsFull, accepted.WaitingForSeat)
	if accepted.WaitingForSeat {
		connect.AssertEqual(t, created.ApproverRoles, []NetworkMemberRole{NetworkMemberRoleOwner, NetworkMemberRoleBillingAdmin})
		connect.AssertEqual(t, accepted.ApproverRoles, created.ApproverRoles)
	}
	return accepted
}

func (self *inviteFixture) admitWaiting() (memberIds []server.Id) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		memberIds = []server.Id{}
		for _, admitted := range AdmitWaitingTeamMembersInTx(self.ctx, tx, self.teamNetworkId, self.now) {
			memberIds = append(memberIds, admitted.MemberId)
		}
	})
	return
}

func (self *inviteFixture) removeMember(memberId server.Id) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		_, err := DenyNetworkMemberInTx(self.ctx, tx, &NetworkMemberDenial{
			NetworkId: self.teamNetworkId, MemberId: memberId, Time: self.now,
			Event: NewSessionAdminEvent(self.owner, AdminEventActionMemberRemove, AdminEventTargetMember, &memberId),
		})
		server.Raise(err)
	})
}

// Three seats are paid. The fourth and fifth people wait, and are let in oldest first: one by a bought seat, one by the
// seat of a person who is removed, in the removal itself. Who is removed while they wait leaves nothing behind.
func TestWaitingJoinsAreLetInOldestFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		pending := func(joined *AcceptNetworkMemberInviteResult) bool {
			return GetNetworkMember(self.ctx, *joined.MemberId).Pending
		}
		second := self.joinForSeat(t, "second", NetworkMemberRoleAdmin)
		connect.AssertEqual(t, self.joinForSeat(t, "auditor", NetworkMemberRoleAuditor).WaitingForSeat, false)
		connect.AssertEqual(t, self.joinForSeat(t, "third", NetworkMemberRoleMember).WaitingForSeat, false)
		fourth := self.joinForSeat(t, "fourth", NetworkMemberRoleMember)
		self.now = self.now.Add(time.Minute)
		fifth := self.joinForSeat(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, []bool{second.WaitingForSeat, fourth.WaitingForSeat, fifth.WaitingForSeat}, []bool{false, true, true})
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 3, Waiting: 2})
		connect.AssertEqual(t, len(self.admitWaiting()), 0)

		testPutTeamSeats(self.ctx, self.teamNetworkId, 4, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, self.admitWaiting(), []server.Id{*fourth.MemberId})
		connect.AssertEqual(t, []bool{pending(fourth), pending(fifth)}, []bool{false, true})

		self.removeMember(*second.MemberId)
		connect.AssertEqual(t, pending(fifth), false)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 4, Used: 4})

		sixth := self.joinForSeat(t, "sixth", NetworkMemberRoleMember)
		connect.AssertEqual(t, sixth.WaitingForSeat, true)
		self.removeMember(*sixth.MemberId)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 4, Used: 4})
	})
}

// Six people accept at once with one seat free: one takes it and five wait.
func TestLastSeatHasOneTaker(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		self.joinForSeat(t, "second", NetworkMemberRoleMember)
		const count = 6
		args := make([]*AcceptNetworkMemberInviteArgs, count)
		callers := make([]*session.ClientSession, count)
		for i := range count {
			_, _, email, person := testTeamPersonalNetwork(t, self.ctx, fmt.Sprintf("racer%d", i))
			args[i], callers[i] = &AcceptNetworkMemberInviteArgs{InviteBearer: self.invite(t, email, NetworkMemberRoleMember).InviteBearer}, person
		}
		results := make([]*AcceptNetworkMemberInviteResult, count)
		errs := make([]error, count)
		var group sync.WaitGroup
		for i := range count {
			group.Add(1)
			go func() {
				defer group.Done()
				server.HandleError(func() {
					results[i], errs[i] = self.invites.accept(args[i], callers[i])
				}, func(err error) { errs[i] = err })
			}()
		}
		group.Wait()
		seated := 0
		for i, result := range results {
			if errs[i] != nil || result.Error != nil {
				t.Fatalf("accept %d: %v %+v", i, errs[i], result)
			}
			connect.AssertEqual(t, GetNetworkMember(self.ctx, *result.MemberId).Pending, result.WaitingForSeat)
			if !result.WaitingForSeat {
				seated += 1
			}
		}
		connect.AssertEqual(t, seated, 1)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 3, Waiting: 5})
	})
}

// A role the config repo signs is mirrored whatever the seats: an Admin made an Auditor frees a seat, which goes to who
// waits, and the same person made an Admin again takes one, so a bought seat only covers what is held.
func TestSignedRolesTakeAndFreeSeats(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		second := self.joinForSeat(t, "second", NetworkMemberRoleAdmin)
		self.joinForSeat(t, "third", NetworkMemberRoleMember)
		fourth := self.joinForSeat(t, "fourth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fourth.WaitingForSeat, true)
		mirror := func(role bridge.MemberRole) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(mirrorConfigMemberAccessesInTx(self.ctx, tx, self.teamNetworkId, map[server.Id]configMemberAccess{*second.MemberId: {role: role, roleSet: true}}))
			})
			self.admitWaiting()
		}
		mirror(bridge.MemberRole_MEMBER_ROLE_AUDITOR)
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *fourth.MemberId).Pending, false)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 3})

		mirror(bridge.MemberRole_MEMBER_ROLE_ADMIN)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 4})
		testPutTeamSeats(self.ctx, self.teamNetworkId, 4, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, self.joinForSeat(t, "fifth", NetworkMemberRoleMember).WaitingForSeat, true)
	})
}

// A Team that stopped paying keeps its people and has no paid seat: who waits still waits and the next person joins
// them, though a role that takes no seat is let in, until it is paid again and a seat is free.
func TestTeamThatStoppedPayingGivesNoSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		self.joinForSeat(t, "second", NetworkMemberRoleMember)
		self.joinForSeat(t, "third", NetworkMemberRoleMember)
		fourth := self.joinForSeat(t, "fourth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fourth.WaitingForSeat, true)

		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE team_seat SET end_time = $2, renews = false WHERE network_id = $1`, self.teamNetworkId, self.now.UTC()))
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1 AND $2 < end_time`, self.teamNetworkId, self.now.UTC()))
		})
		UpdateProNetwork(self.ctx, self.teamNetworkId)
		self.now = self.now.Add(time.Minute)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Used: 3, Waiting: 1})
		connect.AssertEqual(t, len(self.admitWaiting()), 0)
		fifth := self.joinForSeat(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fifth.WaitingForSeat, true)
		connect.AssertEqual(t, self.joinForSeat(t, "auditor", NetworkMemberRoleAuditor).WaitingForSeat, false)

		// paid again with the seats that are held, then with one more
		testPutTeamTier(self.ctx, self.teamNetworkId, self.now)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, len(self.admitWaiting()), 0)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 4, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, self.admitWaiting(), []server.Id{*fourth.MemberId})
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 4, Used: 4, Waiting: 1})
	})
}

// A removed seat stays paid to the period's end and takes nobody, since no one pays for it after that; kept again, it
// takes who waits. Seats alone that end do the same. A plan that ends whole holds nobody back until it does, but on a seat
// removed before: renewed at Stripe after all, it would have more people than seats.
func TestRemovedSeatTakesNoJoin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		put := func(change func(seat *TeamSeat)) {
			seat := testPutTeamSeats(self.ctx, self.teamNetworkId, 6, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
			change(seat)
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(PutTeamSeatInTx(self.ctx, tx, seat))
			})
		}
		requireSeats := func(want TeamSeats) {
			t.Helper()
			connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), want)
		}
		put(func(seat *TeamSeat) { seat.NextSeatCount = 4 })
		for _, label := range []string{"second", "third", "fourth"} {
			connect.AssertEqual(t, self.joinForSeat(t, label, NetworkMemberRoleMember).WaitingForSeat, false)
		}
		fifth := self.joinForSeat(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fifth.WaitingForSeat, true)
		requireSeats(TeamSeats{Paid: 6, Leaving: 2, Used: 4, Waiting: 1})
		connect.AssertEqual(t, len(self.admitWaiting()), 0)

		put(func(seat *TeamSeat) { seat.NextSeatCount = 5 })
		connect.AssertEqual(t, self.admitWaiting(), []server.Id{*fifth.MemberId})
		requireSeats(TeamSeats{Paid: 6, Leaving: 1, Used: 5})

		// further seats alone, every one of them removed
		put(func(seat *TeamSeat) { seat.BaseSeatCount, seat.NextSeatCount, seat.Renews = 0, 0, false })
		sixth := self.joinForSeat(t, "sixth", NetworkMemberRoleMember)
		connect.AssertEqual(t, sixth.WaitingForSeat, true)
		connect.AssertEqual(t, len(self.admitWaiting()), 0)

		// the plan itself ends with its period
		put(func(seat *TeamSeat) { seat.NextSeatCount, seat.Renews = 5, false })
		connect.AssertEqual(t, len(self.admitWaiting()), 0)
		requireSeats(TeamSeats{Paid: 6, Leaving: 1, Used: 5, Waiting: 1})
		put(func(seat *TeamSeat) { seat.Renews = false })
		connect.AssertEqual(t, self.admitWaiting(), []server.Id{*sixth.MemberId})
		requireSeats(TeamSeats{Paid: 6, Used: 6})
	})
}

// A person who waits and is then invited in a role that takes no seat is let in and waits no more: the page would else
// ask for a seat nobody needs. One who is suspended stays out, whatever invite they accept.
func TestWaitEndsWithALaterInvitation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newInviteFixture(t)
		testPutTeamSeats(self.ctx, self.teamNetworkId, 3, self.now.Add(-time.Hour), self.now.Add(30*24*time.Hour))
		self.joinForSeat(t, "second", NetworkMemberRoleMember)
		self.joinForSeat(t, "third", NetworkMemberRoleMember)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "fourth")
		accept := func(role NetworkMemberRole) *AcceptNetworkMemberInviteResult {
			t.Helper()
			accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: self.invite(t, email, role).InviteBearer}, person)
			if err != nil {
				t.Fatalf("the accept as %s: %v", role, err)
			}
			return accepted
		}
		first := accept(NetworkMemberRoleMember)
		connect.AssertEqual(t, first.WaitingForSeat, true)
		// the same role again changes nothing: they keep their place
		connect.AssertEqual(t, accept(NetworkMemberRoleMember).WaitingForSeat, true)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 3, Waiting: 1})
		accepted := accept(NetworkMemberRoleAuditor)
		if accepted.Error != nil || accepted.WaitingForSeat || *accepted.MemberId != *first.MemberId {
			t.Fatalf("the accept as an Auditor: %+v %+v", accepted, accepted.Error)
		}
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *accepted.MemberId).Pending, false)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 3, Used: 3})

		server.Tx(self.ctx, func(tx server.PgTx) {
			_, err := SuspendNetworkMemberInTx(self.ctx, tx, &NetworkMemberSuspend{
				NetworkId: self.teamNetworkId, MemberId: *accepted.MemberId, Time: self.now,
				Event: NewSessionAdminEvent(self.owner, AdminEventActionMemberSuspend, AdminEventTargetMember, accepted.MemberId),
			})
			server.Raise(err)
		})
		if back := accept(NetworkMemberRoleMember); back.Error == nil || back.Error.Message != networkInviteAlreadyMemberMessage || back.NetworkId != nil {
			t.Fatalf("a suspended person's accept, which names no team: %+v, the team %v", back, back.NetworkId)
		}
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *accepted.MemberId).Pending, true)
	})
}

// Each store's seats count while its paid period lasts, and with the other's.
func TestSeatsOfTwoStoresCountTogether(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer testingSetTeamProConfig()()
		self := newInviteFixture(t)
		credit := func(market SubscriptionMarket, end time.Time) {
			t.Helper()
			ref := string(market) + "_synthetic"
			_, err := CreditTeamStorePeriod(self.ctx, &TeamStorePeriod{
				NetworkId: self.teamNetworkId, Market: market, SubscriptionRef: ref, TransactionId: ref,
				ProductId: "team.seats3.monthly", SeatCount: 3, StartTime: self.now.Add(-time.Hour), EndTime: end, Renews: true,
			}, self.now)
			connect.AssertEqual(t, err, nil)
		}
		credit(SubscriptionMarketApple, self.now.Add(24*time.Hour))
		self.joinForSeat(t, "second", NetworkMemberRoleMember)
		self.joinForSeat(t, "third", NetworkMemberRoleMember)
		fourth := self.joinForSeat(t, "fourth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fourth.WaitingForSeat, true)
		credit(SubscriptionMarketGoogle, self.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, GetNetworkMember(self.ctx, *fourth.MemberId).Pending, false)
		connect.AssertEqual(t, *GetTeamSeats(self.ctx, self.teamNetworkId, self.now), TeamSeats{Paid: 6, Used: 4})
		later := self.now.Add(24*time.Hour + TeamStoreSeatGrace)
		connect.AssertEqual(t, GetTeamSeats(self.ctx, self.teamNetworkId, later).Paid, int64(3))
	})
}
