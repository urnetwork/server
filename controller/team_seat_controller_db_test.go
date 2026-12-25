//go:build sidecar_pending

package controller

// Buying, keeping and removing a Team's further seats against a fake Stripe (team_seat_controller.go; DESIGN.md 20.9;
// owner decision 929; PAY-6), on Postgres with MG6.

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A paid Team in the middle of its second period, with five included seats, two held: an Owner's and an Admin's; its
// Billing admin holds none.
type testSeatTeam struct {
	env            *teamStripeTestEnv
	periods        *testTeamPeriods
	networkId      server.Id
	subscriptionId string
	owner          *session.ClientSession
	admin          *session.ClientSession
	payer          *session.ClientSession
}

// The Team, its second month paid, and its three people signed in.
func newTestSeatTeam(t testing.TB, ctx context.Context, name string) *testSeatTeam {
	t.Helper()
	env := newTeamStripeTestEnv(t)
	t.Cleanup(model.Testing_SetEscrowDrawOrder(true))
	self := &testSeatTeam{env: env, periods: newTestTeamPeriods()}
	networkId, clientSession, subscriptionId := newTestPaidTeam(t, ctx, env, self.periods, name)
	self.networkId, self.subscriptionId = networkId, subscriptionId
	env.seats.setItems(subscriptionId, self.periods.anchor, self.periods.secondEnd, 0)
	env.setInvoice("in_synthetic_second_"+name, subscriptionId, "paid", "subscription_cycle", 10000,
		testTeamInvoiceLine(subscriptionId, testTeamPriceBase, 10000, self.periods.anchor, self.periods.secondEnd))
	env.deliverInvoiceEvent(t, clientSession, "invoice.paid", "in_synthetic_second_"+name)
	self.owner = self.member(t, ctx, model.NetworkMemberRoleOwner)
	self.admin = self.member(t, ctx, model.NetworkMemberRoleAdmin)
	self.payer = self.member(t, ctx, model.NetworkMemberRoleBillingAdmin)
	return self
}

// A new person of the Team in the role, signed in to it.
func (self *testSeatTeam) member(t testing.TB, ctx context.Context, role model.NetworkMemberRole) *session.ClientSession {
	t.Helper()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.networkId, UserId: userId, Role: role})
		server.Raise(err)
	})
	signIn := model.ResolveNetworkSignIn(ctx, userId, self.networkId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		t.Fatalf("no sign-in for the %s", role)
	}
	return session.Testing_CreateClientSession(ctx, model.NewNetworkSignInByJwt(signIn, false))
}

// Invites a new person as a Member and accepts for them.
func (self *testSeatTeam) join(t testing.TB, ctx context.Context, label string) *model.AcceptNetworkMemberInviteResult {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	email := model.Testing_CreateNetwork(ctx, networkId, label+"-"+userId.String(), userId)
	created, err := model.CreateNetworkMemberInvite(&model.CreateNetworkMemberInviteArgs{Email: email, Role: model.NetworkMemberRoleMember, ExpireDays: 7}, self.owner)
	if err != nil || created.Error != nil {
		t.Fatalf("%s's invite: %v %+v", label, err, created)
	}
	accepted, err := model.AcceptNetworkMemberInvite(&model.AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer},
		session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}))
	if err != nil || accepted.Error != nil {
		t.Fatalf("%s's accept: %v %+v", label, err, accepted)
	}
	return accepted
}

// GET /network/team-seats, which must answer.
func (self *testSeatTeam) seats(t testing.TB, clientSession *session.ClientSession) *GetNetworkTeamSeatsResult {
	t.Helper()
	result, err := GetNetworkTeamSeats(clientSession)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// POST /network/team-seat-quote, which must quote count seats.
func (self *testSeatTeam) quote(t testing.TB, clientSession *session.ClientSession, count int64) *QuoteTeamSeatsResult {
	t.Helper()
	result, err := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: count}, clientSession)
	if err != nil || result.Error != nil {
		t.Fatalf("the quote of %d: %v %+v", count, err, result)
	}
	return result
}

// POST /network/team-seat-approve, whose answer may be a refusal.
func (self *testSeatTeam) approve(t testing.TB, clientSession *session.ClientSession, orderId server.Id) *ApproveTeamSeatsResult {
	t.Helper()
	result, err := ApproveTeamSeats(&ApproveTeamSeatsArgs{OrderId: orderId}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Runs the seat routes' clock from now.
func testSetTeamSeatNow(t testing.TB, now func() time.Time) {
	previous := teamSeatNow
	teamSeatNow = now
	t.Cleanup(func() { teamSeatNow = previous })
}

// Fails the case where refusal is not code with words for the person.
func requireTeamSeatError(t testing.TB, refusal *TeamSeatError, code string) {
	t.Helper()
	if refusal == nil || refusal.Code != code || refusal.Message == "" {
		t.Fatalf("the refusal is %+v, want %s", refusal, code)
	}
}

// The sixth person of a five-seat Team waits. The Owner and the Admin read who, the Billing admin how many and nobody
// else anything; only the Owner and the Billing admin are quoted a price or approve it. The approval charges the quote
// once, prorated to the period's end, and lets the person in, whatever is sent again.
func TestTeamSeatIsBoughtOnceAndLetsTheWaitingPersonIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "bought")
		for _, label := range []string{"third", "fourth", "fifth"} {
			connect.AssertEqual(t, self.join(t, ctx, label).WaitingForSeat, false)
		}
		sixth := self.join(t, ctx, "sixth")
		connect.AssertEqual(t, sixth.WaitingForSeat, true)
		connect.AssertEqual(t, sixth.ApproverRoles, []model.NetworkMemberRole{model.NetworkMemberRoleOwner, model.NetworkMemberRoleBillingAdmin})

		for _, reader := range []struct {
			session    *session.ClientSession
			mayApprove bool
			names      bool
		}{{self.owner, true, true}, {self.admin, false, true}, {self.payer, true, false}} {
			read := self.seats(t, reader.session)
			connect.AssertEqual(t, []int64{read.Seats.Paid, read.Seats.Used, read.Seats.WaitingCount}, []int64{5, 5, 1})
			connect.AssertEqual(t, read.SeatUsd, 20.0)
			connect.AssertEqual(t, read.Sold, true)
			connect.AssertEqual(t, read.MayApprove, reader.mayApprove)
			connect.AssertEqual(t, len(read.Seats.Waiting) == 1 && read.Seats.Waiting[0].Email != nil, reader.names)
		}
		auditor := self.member(t, ctx, model.NetworkMemberRoleAuditor)
		apiKey := session.Testing_CreateClientSession(ctx, self.owner.ByJwt)
		apiKey.ApiKeyAuthenticated = true
		for _, refused := range []*session.ClientSession{auditor, apiKey} {
			_, err := GetNetworkTeamSeats(refused)
			connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
		}
		for _, refused := range []*session.ClientSession{self.admin, auditor, apiKey} {
			_, quoteErr := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: 1}, refused)
			_, approveErr := ApproveTeamSeats(&ApproveTeamSeatsArgs{OrderId: server.NewId()}, refused)
			_, removeErr := RemoveTeamSeats(&RemoveTeamSeatsArgs{Seats: 1, Renews: 5}, refused)
			for _, err := range []error{quoteErr, approveErr, removeErr} {
				connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
			}
		}

		quote := self.quote(t, self.payer, 1)
		connect.AssertEqual(t, quote.RenewCents, int64(testTeamSeatCents))
		connect.AssertEqual(t, quote.PeriodEndTime.Equal(self.periods.secondEnd), true)
		connect.AssertEqual(t, 0 < quote.AmountCents && quote.AmountCents <= testTeamSeatCents, true)
		forms, _ := self.env.seats.applied()
		connect.AssertEqual(t, len(forms), 0)
		connect.AssertEqual(t, self.seats(t, self.owner).Seats.Paid, int64(5))

		// the quote is the Team's, not the asker's: the Owner approves the Billing admin's
		approved := self.approve(t, self.owner, *quote.OrderId)
		connect.AssertEqual(t, approved.Error == nil, true)
		connect.AssertEqual(t, approved.Paid, true)
		connect.AssertEqual(t, approved.LetInCount, 1)
		connect.AssertEqual(t, []int64{approved.Seats.Paid, approved.Seats.Used, approved.Seats.WaitingCount}, []int64{6, 6, 0})
		again := self.approve(t, self.payer, *quote.OrderId)
		connect.AssertEqual(t, again.Paid, true)
		forms, charges := self.env.seats.applied()
		connect.AssertEqual(t, charges, []int64{quote.AmountCents})
		form := forms[0]
		connect.AssertEqual(t, form.Get("items[0][price]"), testTeamPriceSeats)
		connect.AssertEqual(t, form.Get("items[0][quantity]"), "1")
		connect.AssertEqual(t, form.Get("proration_behavior"), "always_invoice")
		connect.AssertEqual(t, form.Get("payment_behavior"), "error_if_incomplete")
		prorationTime, err := strconv.ParseInt(form.Get("proration_date"), 10, 64)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testTeamSeatProration(1, self.periods.anchor.Unix(), self.periods.secondEnd.Unix(), prorationTime), quote.AmountCents)

		// Stripe's own invoice of it is the seat's revenue, once, and no period of the Team
		self.env.seats.invoiceAdded(t, self.subscriptionId, "in_synthetic_seat", 1, quote.AmountCents, time.Unix(prorationTime, 0), self.periods.secondEnd)
		for range 2 {
			self.env.deliverInvoiceEvent(t, self.owner, "invoice.paid", "in_synthetic_seat")
		}
		renewals := testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeamSeat)
		connect.AssertEqual(t, len(renewals), 1)
		connect.AssertEqual(t, renewals[0].netRevenue, model.UsdToNanoCents(0.7*float64(quote.AmountCents)/100))
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 2)
		connect.AssertEqual(t, self.seats(t, self.owner).Seats.Paid, int64(6))

		// the seventh's seat changes the item the subscription has
		connect.AssertEqual(t, self.join(t, ctx, "seventh").WaitingForSeat, true)
		connect.AssertEqual(t, self.approve(t, self.owner, *self.quote(t, self.owner, 1).OrderId).LetInCount, 1)
		forms, _ = self.env.seats.applied()
		connect.AssertEqual(t, forms[1].Get("items[0][id]"), "si_seats_"+self.subscriptionId)
		connect.AssertEqual(t, forms[1].Get("items[0][quantity]"), "2")

		// bought in the same second as the first, it is revenue of its own
		self.env.seats.invoiceAdded(t, self.subscriptionId, "in_synthetic_seat_again", 1, quote.AmountCents, time.Unix(prorationTime, 0), self.periods.secondEnd)
		self.env.deliverInvoiceEvent(t, self.owner, "invoice.paid", "in_synthetic_seat_again")
		renewals = testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeamSeat)
		connect.AssertEqual(t, len(renewals), 2)
		connect.AssertEqual(t, renewals[0].netRevenue+renewals[1].netRevenue, 2*model.UsdToNanoCents(0.7*float64(quote.AmountCents)/100))
	})
}

// A refused card adds no seat and no charge, and its order is over. An approval whose answer was lost is sent again and
// charges once. One that never arrived keeps other purchases out until it is sent again or its time passes.
func TestTeamSeatApprovalsThatFail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "failures")
		now := server.NowUtc()
		testSetTeamSeatNow(t, func() time.Time { return now })

		declined := self.quote(t, self.owner, 1)
		self.env.seats.setPlan(fakeStripeSeatDeclines)
		for range 2 {
			requireTeamSeatError(t, self.approve(t, self.owner, *declined.OrderId).Error, PurchaseErrorCodeCardDeclined)
		}
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(0))
		connect.AssertEqual(t, self.seats(t, self.owner).Seats.Paid, int64(5))

		lost, other := self.quote(t, self.owner, 1), self.quote(t, self.payer, 2)
		self.env.seats.setPlan(fakeStripeSeatLosesAnswer)
		requireTeamSeatError(t, self.approve(t, self.owner, *lost.OrderId).Error, PurchaseErrorCodeStartFailed)
		requireTeamSeatError(t, self.approve(t, self.payer, *other.OrderId).Error, TeamSeatErrorCodeBusy)
		connect.AssertEqual(t, self.approve(t, self.owner, *lost.OrderId).Paid, true)
		_, charges := self.env.seats.applied()
		connect.AssertEqual(t, charges, []int64{lost.AmountCents})
		requireTeamSeatError(t, self.approve(t, self.payer, *other.OrderId).Error, TeamSeatErrorCodeChanged)

		// the answer is lost and nobody asks again: the invoice's event gives the seat
		silent := self.quote(t, self.owner, 1)
		self.env.seats.setPlan(fakeStripeSeatLosesAnswer)
		requireTeamSeatError(t, self.approve(t, self.owner, *silent.OrderId).Error, PurchaseErrorCodeStartFailed)
		self.env.seats.invoiceAdded(t, self.subscriptionId, "in_synthetic_silent", 2, silent.AmountCents, now, self.periods.secondEnd)
		self.env.deliverInvoiceEvent(t, self.owner, "invoice.paid", "in_synthetic_silent")
		connect.AssertEqual(t, model.GetPendingTeamSeatOrder(ctx, self.networkId) == nil, true)
		connect.AssertEqual(t, self.seats(t, self.owner).Seats.Paid, int64(7))

		unsent := self.quote(t, self.owner, 1)
		self.env.seats.setPlan(fakeStripeSeatUnavailable)
		requireTeamSeatError(t, self.approve(t, self.owner, *unsent.OrderId).Error, PurchaseErrorCodeStartFailed)
		busy, err := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: 1}, self.payer)
		connect.AssertEqual(t, err, nil)
		requireTeamSeatError(t, busy.Error, TeamSeatErrorCodeBusy)
		// asked again so late that its write could outlast the order, it is not sent
		settings := DefaultTeamSeatControllerSettings()
		now = now.Add(settings.PendingTimeout - settings.StripeTimeout)
		requireTeamSeatError(t, self.approve(t, self.owner, *unsent.OrderId).Error, PurchaseErrorCodeStartFailed)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(2))
		now = now.Add(settings.StripeTimeout)
		next := self.quote(t, self.payer, 1)
		requireTeamSeatError(t, self.approve(t, self.owner, *unsent.OrderId).Error, PurchaseErrorCodeCardDeclined)
		connect.AssertEqual(t, self.approve(t, self.payer, *next.OrderId).Paid, true)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(3))
		requireTeamSeatError(t, self.approve(t, self.owner, server.NewId()).Error, TeamSeatErrorCodeNoQuote)

		expired := self.quote(t, self.owner, 1)
		now = now.Add(model.DefaultTeamSeatSettings().QuoteTimeout)
		requireTeamSeatError(t, self.approve(t, self.owner, *expired.OrderId).Error, TeamSeatErrorCodeChanged)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(3))
	})
}

// The person who approved a seat, and the one who removed it, leaves while Stripe works on it. What Stripe did is the
// Team's all the same: the seat lets in who waits for it, and then stops renewing, with no second request and no event.
func TestTeamSeatIsRecordedThoughItsPersonLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "left")
		for _, label := range []string{"third", "fourth", "fifth"} {
			self.join(t, ctx, label)
		}
		connect.AssertEqual(t, self.join(t, ctx, "sixth").WaitingForSeat, true)
		// the answer finds nobody, whatever it is
		leaving := func(send func(leavingSession *session.ClientSession)) {
			t.Helper()
			leavingCtx, leave := context.WithCancel(ctx)
			defer leave()
			self.env.seats.setPersonLeaves(leave)
			server.HandleError(func() { send(session.Testing_CreateClientSession(leavingCtx, self.owner.ByJwt)) })
			if leavingCtx.Err() == nil {
				t.Fatal("the request never reached Stripe")
			}
		}

		quote := self.quote(t, self.owner, 1)
		leaving(func(leavingSession *session.ClientSession) {
			ApproveTeamSeats(&ApproveTeamSeatsArgs{OrderId: *quote.OrderId}, leavingSession)
		})
		_, charges := self.env.seats.applied()
		connect.AssertEqual(t, charges, []int64{quote.AmountCents})
		connect.AssertEqual(t, model.GetPendingTeamSeatOrder(ctx, self.networkId) == nil, true)
		seats := self.seats(t, self.owner).Seats
		connect.AssertEqual(t, []int64{seats.Paid, seats.Renews, seats.Used, seats.WaitingCount}, []int64{6, 6, 6, 0})

		// a seat nobody holds, to stop renewing
		connect.AssertEqual(t, self.approve(t, self.owner, *self.quote(t, self.owner, 1).OrderId).Paid, true)
		leaving(func(leavingSession *session.ClientSession) {
			RemoveTeamSeats(&RemoveTeamSeatsArgs{Seats: 1, Renews: 7}, leavingSession)
		})
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(1))
		connect.AssertEqual(t, model.GetPendingTeamSeatOrder(ctx, self.networkId) == nil, true)
		seats = self.seats(t, self.owner).Seats
		connect.AssertEqual(t, []int64{seats.Paid, seats.Renews, seats.Used}, []int64{7, 6, 6})
	})
}

// The Owner and the Billing admin each read a price for one seat and approve at once: one seat is bought and charged,
// and the other is told that the seats changed or are being bought.
func TestTeamSeatTwoApproversBuyOneSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "race")
		sessions := []*session.ClientSession{self.owner, self.payer}
		orderIds := []server.Id{*self.quote(t, self.owner, 1).OrderId, *self.quote(t, self.payer, 1).OrderId}
		results := make([]*ApproveTeamSeatsResult, len(sessions))
		errs := make([]error, len(sessions))
		var group sync.WaitGroup
		for i := range sessions {
			group.Add(1)
			go func() {
				defer group.Done()
				server.HandleError(func() {
					results[i], errs[i] = ApproveTeamSeats(&ApproveTeamSeatsArgs{OrderId: orderIds[i]}, sessions[i])
				}, func(err error) { errs[i] = err })
			}()
		}
		group.Wait()
		paid := 0
		for i, result := range results {
			connect.AssertEqual(t, errs[i], nil)
			if result.Paid {
				paid += 1
			} else {
				connect.AssertEqual(t, result.Error.Code == TeamSeatErrorCodeBusy || result.Error.Code == TeamSeatErrorCodeChanged, true)
			}
		}
		connect.AssertEqual(t, paid, 1)
		_, charges := self.env.seats.applied()
		connect.AssertEqual(t, len(charges), 1)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(1))
	})
}

// A seat somebody holds is not removed. A free one stops renewing, stays paid with no refund and no charge, and is kept
// again at no charge until the period ends; an order may not mix kept seats with new ones.
func TestTeamSeatRemovedStaysPaidAndIsKeptFree(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "removed")
		connect.AssertEqual(t, self.approve(t, self.owner, *self.quote(t, self.owner, 2).OrderId).Paid, true)
		for _, label := range []string{"third", "fourth", "fifth", "sixth"} {
			connect.AssertEqual(t, self.join(t, ctx, label).WaitingForSeat, false)
		}
		remove := func(seats int64, renews int64) *RemoveTeamSeatsResult {
			t.Helper()
			result, err := RemoveTeamSeats(&RemoveTeamSeatsArgs{Seats: seats, Renews: renews}, self.owner)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		held := remove(2, 7).Error
		requireTeamSeatError(t, held, TeamSeatErrorCodeHeld)
		// the limit's own sentence (DESIGN 20.7)
		connect.AssertEqual(t, strings.Contains(held.Message, "7"), true)
		requireTeamSeatError(t, remove(1, 6).Error, TeamSeatErrorCodeChanged)
		requireTeamSeatError(t, remove(3, 7).Error, PurchaseErrorCodeInvalidRequest)
		requireTeamSeatError(t, remove(0, 7).Error, PurchaseErrorCodeInvalidRequest)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(2))

		removed := remove(1, 7)
		connect.AssertEqual(t, removed.Removed, true)
		connect.AssertEqual(t, []int64{removed.Seats.Paid, removed.Seats.Renews, removed.Seats.Used}, []int64{7, 6, 6})
		connect.AssertEqual(t, removed.Seats.PeriodEndTime.Equal(self.periods.secondEnd), true)
		connect.AssertEqual(t, self.env.seats.quantity(self.subscriptionId), int64(1))
		forms, charges := self.env.seats.applied()
		connect.AssertEqual(t, charges[1], int64(0))
		connect.AssertEqual(t, forms[1].Get("proration_behavior"), "none")

		connect.AssertEqual(t, self.join(t, ctx, "seventh").WaitingForSeat, true)
		mixed, err := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: 2}, self.owner)
		connect.AssertEqual(t, err, nil)
		requireTeamSeatError(t, mixed.Error, TeamSeatErrorCodeKeepFirst)
		keep := self.quote(t, self.owner, 1)
		connect.AssertEqual(t, keep.AmountCents, int64(0))
		connect.AssertEqual(t, keep.RenewCents, int64(testTeamSeatCents))
		kept := self.approve(t, self.owner, *keep.OrderId)
		connect.AssertEqual(t, []int64{int64(kept.LetInCount), kept.Seats.Paid, kept.Seats.Renews}, []int64{1, 7, 7})
		_, charges = self.env.seats.applied()
		connect.AssertEqual(t, charges[2], int64(0))
	})
}

// The next period starts with the seats that renewed, read from Stripe with its invoice.
func TestTeamSeatsRenewWithTheInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "renews")
		self.env.seats.setItems(self.subscriptionId, self.periods.anchor, self.periods.secondEnd, 3)
		line := testTeamInvoiceLine(self.subscriptionId, testTeamPriceSeats, 3*testTeamSeatCents, self.periods.anchor, self.periods.secondEnd)
		line["quantity"] = 3
		self.env.setInvoice("in_synthetic_renews", self.subscriptionId, "paid", "subscription_cycle", 16000, line,
			testTeamInvoiceLine(self.subscriptionId, testTeamPriceBase, 10000, self.periods.anchor, self.periods.secondEnd))
		self.env.deliverInvoiceEvent(t, self.owner, "invoice.paid", "in_synthetic_renews")
		seats := self.seats(t, self.owner).Seats
		connect.AssertEqual(t, []int64{seats.Included, seats.Further, seats.Paid, seats.Renews}, []int64{5, 3, 8, 8})
	})
}

// No seat is priced where it could not be sold: a Team granted by hand, one whose last invoice is unpaid, a Stripe price
// that is not pro.yml's, and a count out of bounds.
func TestTeamSeatsNotSold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestSeatTeam(t, ctx, "unsold")
		refusal := func(count int64) *TeamSeatError {
			t.Helper()
			result, err := QuoteTeamSeats(&QuoteTeamSeatsArgs{Seats: count}, self.owner)
			if err != nil {
				t.Fatal(err)
			}
			return result.Error
		}
		requireTeamSeatError(t, refusal(0), PurchaseErrorCodeInvalidRequest)
		requireTeamSeatError(t, refusal(model.DefaultTeamSeatSettings().OrderSeatMaxCount+1), PurchaseErrorCodeInvalidRequest)

		previous := self.env.prices[testTeamPriceSeats]
		self.env.setPrice(testTeamPriceSeats, map[string]any{
			"billing_scheme": "per_unit", "unit_amount": 1500, "unit_amount_decimal": "1500",
			"recurring": map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
		})
		requireTeamSeatError(t, refusal(1), PurchaseErrorCodePlanUnavailable)
		self.env.prices[testTeamPriceSeats] = previous

		self.env.setSubscriptionStatus(self.subscriptionId, "past_due")
		requireTeamSeatError(t, refusal(1), TeamSeatErrorCodePaymentDue)
		self.env.setSubscriptionStatus(self.subscriptionId, "active")
		connect.AssertEqual(t, refusal(1) == nil, true)

		server.Tx(ctx, func(tx server.PgTx) {
			model.EndTeamSubscriptionInTx(ctx, tx, self.networkId, self.subscriptionId, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
		requireTeamSeatError(t, refusal(1), TeamSeatErrorCodeNotSold)
		connect.AssertEqual(t, self.seats(t, self.owner).Sold, false)

		// outside the team tier the read is refused with the tier
		personalId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, personalId, "personal-"+userId.String(), userId)
		_, err := GetNetworkTeamSeats(session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalId, UserId: userId}))
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, strings.HasPrefix(err.Error(), strconv.Itoa(http.StatusPaymentRequired)), true)
	})
}
