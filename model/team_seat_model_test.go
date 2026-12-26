//go:build sidecar_pending

package model

// A Team's seats at the model (DESIGN.md 20.9; owner decisions 922, 929, 930, 934), on Postgres
// with MG6: who takes one, who waits for one, and what the tier reads of them. The subscriptions
// that buy them are controller/team_stripe_seats_db_test.go's and team_store_db_test.go's.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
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
		idp := &NetworkIdp{IdpId: server.NewId(), NetworkId: networkId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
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
