//go:build sidecar_pending

package model

// Bought seats (team_seat_model.go; DESIGN.md 20.9; owner decision 929; PAY-6), which need MG6: who holds a seat, whom a
// full Team keeps waiting and who is let in when one is bought or freed.

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A Team of the invites' fixture on a live Stripe subscription that includes three seats.
type teamSeatFixture struct {
	*inviteFixture
	subscriptionId string
	periodEndTime  time.Time
}

// The Team a day into its period, which ends in 20 days, its Owner in the first seat.
func newTeamSeatFixture(t testing.TB) *teamSeatFixture {
	t.Helper()
	self := &teamSeatFixture{inviteFixture: newInviteFixture(t)}
	t.Cleanup(Testing_SetTeamPrices(Testing_TeamPrices{BaseUsd: 10, SeatUsd: 10, IncludedSeats: 3}))
	self.now = self.now.UTC().Truncate(time.Microsecond)
	start := self.now.Add(-24 * time.Hour)
	self.periodEndTime = self.now.AddDate(0, 0, 20)
	self.subscriptionId = testingAddTeamSubscription(t, self.ctx, self.teamNetworkId, self.periodEndTime, start)
	return self
}

// Stripe's reading of quantity further seats, in this period.
func (self *teamSeatFixture) reading(quantity int64) *TeamSeatReading {
	return &TeamSeatReading{
		NetworkId: self.teamNetworkId, SubscriptionId: self.subscriptionId, ItemId: "si_synthetic", Quantity: quantity, PeriodEndTime: self.periodEndTime,
	}
}

// The Team's seats now.
func (self *teamSeatFixture) seats() *TeamSeats {
	return GetTeamSeats(self.ctx, self.teamNetworkId, self.now)
}

// Invites a new person as role and accepts for them.
func (self *teamSeatFixture) join(t testing.TB, label string, role NetworkMemberRole) *AcceptNetworkMemberInviteResult {
	t.Helper()
	_, _, email, invitee := testTeamPersonalNetwork(t, self.ctx, label)
	created := self.invite(t, email, role)
	accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, invitee)
	if err != nil || accepted.Error != nil {
		t.Fatalf("%s's accept: %v %+v", label, err, accepted)
	}
	connect.AssertEqual(t, created.SeatsFull, accepted.WaitingForSeat)
	if accepted.WaitingForSeat {
		// roles, and never a person
		connect.AssertEqual(t, created.ApproverRoles, []NetworkMemberRole{NetworkMemberRoleOwner, NetworkMemberRoleBillingAdmin})
		connect.AssertEqual(t, accepted.ApproverRoles, created.ApproverRoles)
	}
	return accepted
}

// Whether the member still waits for an admission or a seat.
func (self *teamSeatFixture) pending(t testing.TB, memberId server.Id) (pending bool) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT pending FROM network_member WHERE member_id = $1`, memberId).Scan(&pending))
	})
	return
}

// The Owner takes the member out of the Team.
func (self *teamSeatFixture) remove(t testing.TB, memberId server.Id) {
	t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		_, err := DenyNetworkMemberInTx(self.ctx, tx, &NetworkMemberDenial{
			NetworkId: self.teamNetworkId, MemberId: memberId, Time: self.now,
			Event: NewSessionAdminEvent(self.owner, AdminEventActionMemberRemove, AdminEventTargetMember, &memberId),
		})
		server.Raise(err)
	})
}

// An order of a quote of count further seats over the held ones, as the route makes it.
func (self *teamSeatFixture) quote(t testing.TB, count int64) *TeamSeatOrder {
	t.Helper()
	held := GetTeamSeatSubscription(self.ctx, self.teamNetworkId, self.subscriptionId)
	order := &TeamSeatOrder{
		OrderId: server.NewId(), NetworkId: self.teamNetworkId, SubscriptionId: self.subscriptionId, QuoteUserId: self.ownerUserId,
		FromSeatCount: held.RenewSeatCount, ToSeatCount: held.RenewSeatCount + count, PaidSeatCount: held.SeatCount, AmountCents: 667 * count,
		ProrationTime: self.now, PeriodEndTime: held.PeriodEndTime, State: TeamSeatOrderQuoted, CreateTime: self.now,
	}
	AddTeamSeatQuote(self.ctx, order, 24*time.Hour)
	return order
}

// The Owner approves the quote, 15 minutes after it at the latest.
func (self *teamSeatFixture) begin(orderId server.Id) (*TeamSeatOrder, error) {
	return BeginTeamSeatOrder(self.ctx, self.teamNetworkId, orderId, self.ownerUserId, 15*time.Minute, self.now)
}

// Three seats are included. The fourth and fifth people join and wait, reaching nothing, and are let in oldest first:
// one by a bought seat, one by a seat another person leaves. An Auditor and a Billing admin take none.
func TestTeamSeatJoinsWaitAndAreLetInOldestFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		second := self.join(t, "second", NetworkMemberRoleAdmin)
		connect.AssertEqual(t, second.WaitingForSeat, false)
		connect.AssertEqual(t, self.join(t, "auditor", NetworkMemberRoleAuditor).WaitingForSeat, false)
		connect.AssertEqual(t, self.join(t, "third", NetworkMemberRoleMember).WaitingForSeat, false)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 3, UsedCount: 3})

		fourth := self.join(t, "fourth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fourth.WaitingForSeat, true)
		self.now = self.now.Add(time.Minute)
		fifth := self.join(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fifth.WaitingForSeat, true)
		connect.AssertEqual(t, self.join(t, "payer", NetworkMemberRoleBillingAdmin).WaitingForSeat, false)
		// a waiting member holds no seat and signs in to nothing of the Team
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))
		connect.AssertEqual(t, self.pending(t, *fourth.MemberId), true)
		connect.AssertEqual(t, len(SettleTeamSeats(self.ctx, self.teamNetworkId, self.now)), 0)

		// an Owner or an Admin reads who waits, a Billing admin how many
		settings := DefaultTeamSeatSettings()
		state := GetTeamSeatsState(self.ctx, &TeamSeatCaller{NetworkId: self.teamNetworkId, Members: true}, settings, self.now)
		connect.AssertEqual(t, []int64{state.Paid, state.Renews, state.Used, state.Included, state.Further, state.WaitingCount}, []int64{3, 3, 3, 3, 0, 2})
		connect.AssertEqual(t, len(state.Waiting), 2)
		connect.AssertEqual(t, state.Waiting[0].MemberId, *fourth.MemberId)
		connect.AssertEqual(t, *state.Waiting[0].InviterUserId, self.ownerUserId)
		connect.AssertEqual(t, state.Waiting[0].NeedsAdmission, false)
		connect.AssertEqual(t, state.Waiting[1].MemberId, *fifth.MemberId)
		state = GetTeamSeatsState(self.ctx, &TeamSeatCaller{NetworkId: self.teamNetworkId, Billing: true}, settings, self.now)
		connect.AssertEqual(t, state.WaitingCount, int64(2))
		connect.AssertEqual(t, len(state.Waiting), 0)
		settings.WaitReadLimit = 1
		state = GetTeamSeatsState(self.ctx, &TeamSeatCaller{NetworkId: self.teamNetworkId, Members: true}, settings, self.now)
		connect.AssertEqual(t, len(state.Waiting), 1)
		connect.AssertEqual(t, state.MoreWaiting, true)

		letInMemberIds := RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		connect.AssertEqual(t, letInMemberIds, []server.Id{*fourth.MemberId})
		connect.AssertEqual(t, self.pending(t, *fourth.MemberId), false)
		connect.AssertEqual(t, self.pending(t, *fifth.MemberId), true)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 3, FurtherCount: 1, FurtherRenewCount: 1, UsedCount: 4})

		self.remove(t, *second.MemberId)
		connect.AssertEqual(t, self.pending(t, *fifth.MemberId), false)
		connect.AssertEqual(t, self.seats().UsedCount, int64(4))

		// a person who stops waiting leaves nothing behind
		sixth := self.join(t, "sixth", NetworkMemberRoleMember)
		connect.AssertEqual(t, sixth.WaitingForSeat, true)
		self.remove(t, *sixth.MemberId)
		state = GetTeamSeatsState(self.ctx, &TeamSeatCaller{NetworkId: self.teamNetworkId, Members: true}, settings, self.now)
		connect.AssertEqual(t, state.WaitingCount, int64(0))
	})
}

// Six people accept at once with one seat free: one takes it and five wait.
func TestTeamSeatLastSeatHasOneTaker(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		self.join(t, "second", NetworkMemberRoleMember)
		const count = 6
		args := make([]*AcceptNetworkMemberInviteArgs, count)
		callers := make([]*session.ClientSession, count)
		for i := range count {
			_, _, email, invitee := testTeamPersonalNetwork(t, self.ctx, fmt.Sprintf("racer%d", i))
			args[i], callers[i] = &AcceptNetworkMemberInviteArgs{InviteBearer: self.invite(t, email, NetworkMemberRoleMember).InviteBearer}, invitee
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
			connect.AssertEqual(t, self.pending(t, *result.MemberId), result.WaitingForSeat)
			if !result.WaitingForSeat {
				seated += 1
			}
		}
		connect.AssertEqual(t, seated, 1)
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))
	})
}

// A role the config repo signs is mirrored whatever the seats: an Admin made an Auditor frees a seat, which lets in who
// waits, and the same person made an Admin again takes one, so the next join waits.
func TestTeamSeatSignedRoles(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		second := self.join(t, "second", NetworkMemberRoleAdmin)
		self.join(t, "third", NetworkMemberRoleMember)
		fourth := self.join(t, "fourth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fourth.WaitingForSeat, true)
		mirror := func(role bridge.MemberRole) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.Raise(mirrorConfigMemberRolesInTx(self.ctx, tx, self.teamNetworkId, map[server.Id]bridge.MemberRole{*second.MemberId: role}))
			})
		}
		mirror(bridge.MemberRole_MEMBER_ROLE_AUDITOR)
		connect.AssertEqual(t, self.pending(t, *fourth.MemberId), false)
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))

		mirror(bridge.MemberRole_MEMBER_ROLE_ADMIN)
		connect.AssertEqual(t, self.seats().UsedCount, int64(4))
		// one bought seat covers what is held, and none is free yet
		RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		connect.AssertEqual(t, self.join(t, "fifth", NetworkMemberRoleMember).WaitingForSeat, true)
	})
}

// A first sign-in through the identity provider that finds every seat taken is shown as a wait. A bought seat ends the
// wait and still admits nobody: the person waits for an admin's invitation (§7.6), which takes the seat.
func TestTeamSeatIdpSignInWaitsForBoth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		self.join(t, "second", NetworkMemberRoleMember)
		self.join(t, "third", NetworkMemberRoleMember)
		_, userId, email, person := testTeamPersonalNetwork(t, self.ctx, "employee")
		idp := &NetworkIdp{IdpId: testSsoRequiredIdp(self.ctx, self.teamNetworkId), NetworkId: self.teamNetworkId, Issuer: "https://idp.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthClientSecret}
		var login *NetworkSsoLogin
		server.Tx(self.ctx, func(tx server.PgTx) {
			var err error
			login, err = ResolveNetworkSsoLoginInTx(self.ctx, tx, idp, &NetworkOidcIdentity{Sub: "employee-7", Email: email, EmailVerified: true}, &userId, self.now, DefaultNetworkIdpSettings())
			server.Raise(err)
		})
		connect.AssertEqual(t, login.Pending, true)
		caller := &TeamSeatCaller{NetworkId: self.teamNetworkId, Members: true}
		state := GetTeamSeatsState(self.ctx, caller, DefaultTeamSeatSettings(), self.now)
		connect.AssertEqual(t, len(state.Waiting), 1)
		connect.AssertEqual(t, state.Waiting[0].MemberId, login.MemberId)
		connect.AssertEqual(t, state.Waiting[0].NeedsAdmission, true)
		connect.AssertEqual(t, state.Waiting[0].InviterUserId == nil, true)

		connect.AssertEqual(t, len(RecordTeamSeatReading(self.ctx, self.reading(1), self.now)), 0)
		connect.AssertEqual(t, self.pending(t, login.MemberId), true)
		connect.AssertEqual(t, GetTeamSeatsState(self.ctx, caller, DefaultTeamSeatSettings(), self.now).WaitingCount, int64(0))

		created := self.invite(t, email, NetworkMemberRoleMember)
		connect.AssertEqual(t, created.SeatsFull, false)
		accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, person)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *accepted.MemberId, login.MemberId)
		connect.AssertEqual(t, accepted.WaitingForSeat, false)
		connect.AssertEqual(t, self.pending(t, login.MemberId), false)
	})
}

// An order is approved once: it goes stale when the seats or its time pass, waits its turn behind another at Stripe,
// and ends by what Stripe holds, whichever answer brings it, with one admin event.
func TestTeamSeatOrders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		RecordTeamSeatReading(self.ctx, self.reading(0), self.now)
		_, err := self.begin(server.NewId())
		connect.AssertEqual(t, err, ErrTeamSeatOrderNotFound)

		late := self.quote(t, 1)
		started := self.now
		self.now = started.Add(15 * time.Minute)
		_, err = self.begin(late.OrderId)
		connect.AssertEqual(t, err, ErrTeamSeatOrderStale)
		self.now = started

		first, second := self.quote(t, 1), self.quote(t, 2)
		order, err := self.begin(first.OrderId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, order.State, TeamSeatOrderPending)
		_, err = self.begin(second.OrderId)
		connect.AssertEqual(t, errors.Is(err, ErrTeamSeatOrderBusy), true)
		// asked again while Stripe has it: the same order, and no second one
		order, err = self.begin(first.OrderId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, order.State, TeamSeatOrderPending)
		// a reading of the old quantity does not end it
		RecordTeamSeatReading(self.ctx, self.reading(0), self.now)
		connect.AssertEqual(t, GetPendingTeamSeatOrder(self.ctx, self.teamNetworkId).OrderId, first.OrderId)
		for range 2 {
			RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		}
		connect.AssertEqual(t, GetPendingTeamSeatOrder(self.ctx, self.teamNetworkId) == nil, true)
		order, err = self.begin(first.OrderId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, order.State, TeamSeatOrderDone)
		// the other quote was for the seats before it
		_, err = self.begin(second.OrderId)
		connect.AssertEqual(t, err, ErrTeamSeatOrderStale)

		declined, err := self.begin(self.quote(t, 1).OrderId)
		connect.AssertEqual(t, err, nil)
		DeclineTeamSeatOrder(self.ctx, declined, self.now)
		order, err = self.begin(declined.OrderId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, order.State, TeamSeatOrderDeclined)
		connect.AssertEqual(t, self.seats().FurtherCount, int64(1))

		bought := 0
		for _, action := range self.eventActions(t) {
			if action == AdminEventActionBillingSeats {
				bought += 1
			}
		}
		connect.AssertEqual(t, bought, 1)
	})
}

// Removed seats stop renewing and stay paid to the period's end, take no join, and come back at no charge until then; a
// seat somebody holds is never removed. The next period starts with the quantity that renewed, and an older reading
// changes nothing.
func TestTeamSeatRemovalAndRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		RecordTeamSeatReading(self.ctx, self.reading(3), self.now)
		for _, label := range []string{"second", "third", "fourth"} {
			connect.AssertEqual(t, self.join(t, label, NetworkMemberRoleMember).WaitingForSeat, false)
		}
		remove := func(count int64, renews int64) (*TeamSeats, *TeamSeatOrder) {
			return BeginTeamSeatRemoval(self.ctx, self.teamNetworkId, self.subscriptionId, self.ownerUserId, count, renews, self.now)
		}
		// four of six are held: three cannot go, and a stale reading removes nothing
		seats, order := remove(3, 6)
		connect.AssertEqual(t, order == nil, true)
		connect.AssertEqual(t, seats.RenewCount(), int64(6))
		_, order = remove(1, 5)
		connect.AssertEqual(t, order == nil, true)

		_, order = remove(2, 6)
		connect.AssertEqual(t, order.Removes(), true)
		// Stripe still reads three: nothing removed comes back
		RecordTeamSeatReading(self.ctx, self.reading(3), self.now)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 3, FurtherCount: 3, FurtherRenewCount: 1, UsedCount: 4})
		_, err := self.begin(order.OrderId)
		connect.AssertEqual(t, err, ErrTeamSeatOrderNotFound)
		RecordTeamSeatReading(self.ctx, self.reading(1), self.now)
		connect.AssertEqual(t, GetPendingTeamSeatOrder(self.ctx, self.teamNetworkId) == nil, true)
		actions := self.eventActions(t)
		connect.AssertEqual(t, actions[len(actions)-1], AdminEventActionBillingSeatsRemove)
		// paid for six, but the two that go take nobody
		connect.AssertEqual(t, self.seats().PaidCount(), int64(6))
		waiting := self.join(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, waiting.WaitingForSeat, true)

		// kept: no new charge, and the join is let in
		keep := self.quote(t, 1)
		connect.AssertEqual(t, keep.Keeps(), true)
		connect.AssertEqual(t, self.quote(t, 3).Keeps(), false)
		_, err = self.begin(keep.OrderId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, RecordTeamSeatReading(self.ctx, self.reading(2), self.now), []server.Id{*waiting.MemberId})

		// the next period is paid for the two that renewed; the last period's reading comes late
		older := self.reading(3)
		next := self.reading(2)
		next.PeriodEndTime = self.periodEndTime.AddDate(0, 1, 0)
		RecordTeamSeatReading(self.ctx, next, self.now)
		RecordTeamSeatReading(self.ctx, older, self.now)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 3, FurtherCount: 2, FurtherRenewCount: 2, UsedCount: 5})

		// the subscription ends: its further seats are paid to the period's end and none renews
		server.Tx(self.ctx, func(tx server.PgTx) {
			EndTeamSubscriptionInTx(self.ctx, tx, self.teamNetworkId, self.subscriptionId, self.now)
		})
		connect.AssertEqual(t, self.seats().FurtherCount, int64(2))
		connect.AssertEqual(t, self.seats().FurtherRenewCount, int64(0))
		self.now = next.PeriodEndTime
		connect.AssertEqual(t, self.seats().FurtherCount, int64(0))
	})
}

// A Team no market bills is held to no seats, and each store's base counts while its period lasts.
func TestTeamSeatsOfOtherMarkets(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := &teamSeatFixture{inviteFixture: newInviteFixture(t)}
		defer Testing_SetTeamPrices(Testing_TeamPrices{BaseUsd: 10, SeatUsd: 10, IncludedSeats: 3})()
		for _, label := range []string{"second", "third", "fourth", "fifth"} {
			connect.AssertEqual(t, self.join(t, label, NetworkMemberRoleMember).WaitingForSeat, false)
		}
		connect.AssertEqual(t, *self.seats(), TeamSeats{UsedCount: 5})
		connect.AssertEqual(t, self.seats().Open(), true)

		renew := func(subscriptionType SubscriptionType, market SubscriptionMarket, end time.Time) {
			server.Raise(AddSubscriptionRenewal(self.ctx, &SubscriptionRenewal{
				NetworkId: self.teamNetworkId, SubscriptionType: subscriptionType, StartTime: self.now.Add(-time.Hour), EndTime: end,
				SubscriptionMarket: market, TransactionId: server.NewId().String(),
			}))
		}
		// each store's base is three seats, while its period lasts
		renew(SubscriptionTypeTeam, SubscriptionMarketApple, self.now.Add(time.Hour))
		connect.AssertEqual(t, self.seats().PaidCount(), int64(3))
		connect.AssertEqual(t, self.join(t, "sixth", NetworkMemberRoleMember).WaitingForSeat, true)
		renew(SubscriptionTypeTeam, SubscriptionMarketGoogle, self.now.Add(time.Hour))
		connect.AssertEqual(t, len(SettleTeamSeats(self.ctx, self.teamNetworkId, self.now)), 1)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 6, UsedCount: 6})
	})
}

// A Team that stopped paying is not one ops granted: it keeps its people and holds no paid seat, so whoever waits still
// waits and the next person joins them, until a base is paid again or ops grants one by hand.
func TestTeamSeatsAfterEverySubscriptionLapsed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		renew := func(market SubscriptionMarket, end time.Time) {
			server.Raise(AddSubscriptionRenewal(self.ctx, &SubscriptionRenewal{
				NetworkId: self.teamNetworkId, SubscriptionType: SubscriptionTypeTeam, StartTime: self.now.Add(-time.Hour), EndTime: end,
				SubscriptionMarket: market, TransactionId: server.NewId().String(),
			}))
		}
		self.join(t, "second", NetworkMemberRoleMember)
		self.join(t, "third", NetworkMemberRoleMember)
		waiting := []server.Id{*self.join(t, "fourth", NetworkMemberRoleMember).MemberId}
		server.Tx(self.ctx, func(tx server.PgTx) {
			ended, _ := EndTeamSubscriptionInTx(self.ctx, tx, self.teamNetworkId, self.subscriptionId, self.now)
			connect.AssertEqual(t, ended, true)
		})
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, UsedCount: 3})
		connect.AssertEqual(t, len(SettleTeamSeats(self.ctx, self.teamNetworkId, self.now)), 0)
		self.now = self.now.Add(time.Minute)
		// the tier's grace is still running, so the invitation is taken, and its seat is not there
		fifth := self.join(t, "fifth", NetworkMemberRoleMember)
		connect.AssertEqual(t, fifth.WaitingForSeat, true)
		connect.AssertEqual(t, self.join(t, "auditor", NetworkMemberRoleAuditor).WaitingForSeat, false)

		// paid again: the included seats are the three held ones
		renew(SubscriptionMarketApple, self.now.Add(time.Hour))
		connect.AssertEqual(t, len(SettleTeamSeats(self.ctx, self.teamNetworkId, self.now)), 0)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, IncludedCount: 3, UsedCount: 3})
		self.now = self.now.Add(time.Hour)
		connect.AssertEqual(t, *self.seats(), TeamSeats{Bounded: true, UsedCount: 3})

		// ops invoices the Team from now on
		renew(SubscriptionMarketManual, self.now.Add(24*time.Hour))
		connect.AssertEqual(t, SettleTeamSeats(self.ctx, self.teamNetworkId, self.now), append(waiting, *fifth.MemberId))
		connect.AssertEqual(t, *self.seats(), TeamSeats{UsedCount: 5})
		self.now = self.now.Add(24 * time.Hour)
		connect.AssertEqual(t, self.seats().Open(), false)

		// an environment that includes no seats sells none, and holds a Team to no number
		defer Testing_SetTeamPrices(Testing_TeamPrices{BaseUsd: 10, SeatUsd: 10})()
		connect.AssertEqual(t, self.seats().Open(), true)
	})
}

// A person who waits and is then invited in a role that takes no seat, or once a seat is free, is let in and waits no
// more: the page would else ask for a seat nobody needs.
func TestTeamSeatWaitEndsWithALaterInvitation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		self.join(t, "second", NetworkMemberRoleMember)
		self.join(t, "third", NetworkMemberRoleMember)
		_, _, email, person := testTeamPersonalNetwork(t, self.ctx, "fourth")
		accept := func(role NetworkMemberRole) *AcceptNetworkMemberInviteResult {
			t.Helper()
			accepted, err := self.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: self.invite(t, email, role).InviteBearer}, person)
			if err != nil || accepted.Error != nil {
				t.Fatalf("the accept as %s: %v %+v", role, err, accepted)
			}
			return accepted
		}
		waitingCount := func() int64 {
			return GetTeamSeatsState(self.ctx, &TeamSeatCaller{NetworkId: self.teamNetworkId}, DefaultTeamSeatSettings(), self.now).WaitingCount
		}
		connect.AssertEqual(t, accept(NetworkMemberRoleMember).WaitingForSeat, true)
		connect.AssertEqual(t, waitingCount(), int64(1))
		accepted := accept(NetworkMemberRoleAuditor)
		connect.AssertEqual(t, accepted.WaitingForSeat, false)
		connect.AssertEqual(t, self.pending(t, *accepted.MemberId), false)
		connect.AssertEqual(t, waitingCount(), int64(0))
		connect.AssertEqual(t, self.seats().UsedCount, int64(3))
	})
}

// A subscription that sells further seats alone stands beside the base's: a seat is bought on the base's while that is
// live and removed where that many renew. Each paid period of it keeps the Team once, with data only where no base is
// paid, and a period begun keeps it a day at a time until its invoice is paid, never one Stripe holds unpaid.
func TestTeamSeatsSoldAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTeamSeatFixture(t)
		const aloneId = "sub_synthetic_alone"
		alone := func(quantity int64, periodEndTime time.Time, current bool) *TeamSeatReading {
			return &TeamSeatReading{
				NetworkId: self.teamNetworkId, SubscriptionId: aloneId, ItemId: "si_alone", Quantity: quantity,
				PeriodEndTime: periodEndTime, SeatsOnly: true, Current: current,
			}
		}
		reconcile := func(reading *TeamSeatReading) {
			t.Helper()
			connect.AssertEqual(t, ReconcileTeamSeatsInConn(nil, self.ctx, reading, time.Minute, self.now), false)
		}
		contract := func(removeSeatCount int64) string {
			if held := GetTeamSeatContract(self.ctx, self.teamNetworkId, removeSeatCount); held != nil {
				return held.SubscriptionId
			}
			return ""
		}
		keep := func(start time.Time, end time.Time) (kept bool) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				kept = KeepTeamOnSeatsInTx(self.ctx, tx, self.teamNetworkId, aloneId, start, end, 100, self.now)
			})
			return
		}
		// the grants its seats kept the Team by: the data and the end of each
		type grant struct {
			data    bool
			endTime time.Time
		}
		grants := func() (held []grant) {
			server.Db(self.ctx, func(conn server.PgConn) {
				rows, err := conn.Query(self.ctx, `
					SELECT 0 < start_balance_byte_count, end_time FROM transfer_balance
					WHERE network_id = $1 AND starts_with(purchase_token, $2) ORDER BY end_time
				`, self.teamNetworkId, teamSeatsGrantTokenPrefix(aloneId))
				server.WithPgResult(rows, err, func() {
					for rows.Next() {
						var one grant
						server.Raise(rows.Scan(&one.data, &one.endTime))
						held = append(held, one)
					}
				})
			})
			return
		}

		reconcile(self.reading(1))
		end := self.periodEndTime
		reconcile(alone(3, end, true))
		// no payment of it kept the Team yet, so a reading alone does not
		connect.AssertEqual(t, len(grants()), 0)
		connect.AssertEqual(t, self.seats().FurtherCount, int64(4))
		connect.AssertEqual(t, []string{contract(0), contract(1), contract(3), contract(4)},
			[]string{self.subscriptionId, self.subscriptionId, aloneId, self.subscriptionId})
		connect.AssertEqual(t, []bool{keep(self.now, end), keep(self.now, end)}, []bool{true, false})
		connect.AssertEqual(t, grants(), []grant{{false, end.Add(ProGrantGrace)}})

		server.Tx(self.ctx, func(tx server.PgTx) {
			ended, _ := EndTeamSubscriptionInTx(self.ctx, tx, self.teamNetworkId, self.subscriptionId, self.now)
			connect.AssertEqual(t, ended, true)
		})
		connect.AssertEqual(t, contract(0), aloneId)

		// the next period begins, its invoice still to come
		next := end.AddDate(0, 1, 0)
		self.now = end.Add(time.Hour)
		reconcile(alone(3, next, true))
		connect.AssertEqual(t, len(grants()), 1)
		self.now = end.Add(13 * time.Hour)
		reconcile(alone(3, next, false))
		connect.AssertEqual(t, len(grants()), 1)
		for range 2 {
			reconcile(alone(3, next, true))
		}
		connect.AssertEqual(t, grants()[1:], []grant{{false, self.now.Add(ProGrantGrace)}})
		connect.AssertEqual(t, keep(end, next), true)
		connect.AssertEqual(t, grants()[2:], []grant{{true, next.Add(ProGrantGrace)}})

		// every seat removed: the subscription stands at $0, and once its paid period ends it keeps no Team
		self.now = next.Add(ProGrantGrace - time.Hour)
		reconcile(alone(0, next.AddDate(0, 1, 0), true))
		connect.AssertEqual(t, len(grants()), 3)
		reconcile(alone(1, next.AddDate(0, 1, 0), true))
		connect.AssertEqual(t, len(grants()), 4)

		server.Tx(self.ctx, func(tx server.PgTx) {
			EndTeamSubscriptionInTx(self.ctx, tx, self.teamNetworkId, aloneId, self.now)
		})
		connect.AssertEqual(t, contract(0), "")
		// a late reading does not bring it back
		reconcile(alone(5, next, true))
		connect.AssertEqual(t, self.seats().FurtherRenewCount, int64(0))
	})
}
