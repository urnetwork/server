//go:build sidecar_pending

package controller

// A Team's bought seats against a fake Stripe, on Postgres with MG6 (DESIGN.md 20.9; owner
// decisions 911, 922, 929, 930, 934): bought up front, added at once at the prorated price, removed
// with the next period, one change at a time, and what a waiting member gets of them.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Sets the clock of the seat changes and of the Stripe events.
func testSetTeamSeatsNow(now time.Time) func() {
	previous := teamSeatsNow
	teamSeatsNow = func() time.Time { return now }
	restoreEvents := testSetStripeDunningNow(now)
	return func() {
		teamSeatsNow = previous
		restoreEvents()
	}
}

// Adds a person with its own network and address to the team, as an admin's device admitted it.
func testAddTeamMember(t testing.TB, ctx context.Context, networkId server.Id, role model.NetworkMemberRole, index int) (memberId server.Id, email string) {
	t.Helper()
	userId := server.NewId()
	email = fmt.Sprintf("member-%d-%s@example.com", index, userId.String()[:8])
	model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
	server.Tx(ctx, func(tx server.PgTx) {
		member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: networkId, UserId: userId, Email: &email, Role: role})
		server.Raise(err)
		memberId = member.MemberId
	})
	return
}

// A person waiting for a seat, as a join with every seat taken leaves it.
func testSetTeamMemberWaiting(ctx context.Context, networkId server.Id, memberId server.Id, waitTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_member SET pending = true, seat_wait_time = $3 WHERE network_id = $1 AND member_id = $2`,
			networkId, memberId, waitTime.UTC(),
		))
	})
}

func testTeamMemberPending(ctx context.Context, memberId server.Id) bool {
	return model.GetNetworkMember(ctx, memberId).Pending
}

// The invoice of a period of bought seats.
func setTestSeatsInvoice(env *teamStripeTestEnv, invoiceId string, subscriptionId string, status string, reason string, year bool, base bool, furtherSeats int64, start time.Time, end time.Time) {
	seatsPriceId, seatPriceId := testTeamPriceSeatsMonth, testTeamPriceSeatMonth
	if year {
		seatsPriceId, seatPriceId = testTeamPriceSeatsYear, testTeamPriceSeatYear
	}
	total := int64(0)
	lines := []map[string]any{}
	add := func(priceId string, quantity int64) {
		amount := quantity * testTeamPriceCents[priceId]
		line := testTeamInvoiceLine(subscriptionId, priceId, amount, start, end)
		line["quantity"] = quantity
		lines = append(lines, line)
		total += amount
	}
	if base {
		add(seatsPriceId, 1)
	}
	if 0 < furtherSeats {
		add(seatPriceId, furtherSeats)
	}
	env.setInvoice(invoiceId, subscriptionId, status, reason, total, lines...)
}

type testPaidSeats struct {
	networkId      server.Id
	clientSession  *session.ClientSession
	subscriptionId string
	start          time.Time
	end            time.Time
}

// A Team whose seats Stripe bills, its first whole period paid.
func newTestPaidSeats(t testing.TB, ctx context.Context, env *teamStripeTestEnv, name string, year bool, furtherSeats int64) *testPaidSeats {
	t.Helper()
	team := &testPaidSeats{subscriptionId: "sub_synthetic_seats_" + name}
	team.networkId, team.clientSession = newTeamStripeTestNetwork(t, ctx)
	team.start = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	team.end = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if year {
		team.end = time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	}
	env.setSubscription(team.subscriptionId, team.networkId, true, "active")
	env.setSubscriptionSeats(team.subscriptionId, year, true, furtherSeats, team.start, team.end)
	setTestSeatsInvoice(env, "in_first_"+name, team.subscriptionId, "paid", "subscription_create", year, true, furtherSeats, team.start, team.end)
	defer testSetTeamSeatsNow(team.start.Add(time.Minute))()
	env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_first_"+name)
	return team
}

func (self *testPaidSeats) seats(ctx context.Context, now time.Time) *model.TeamSeats {
	return model.GetTeamSeats(ctx, self.networkId, now)
}

// The data the team's grants in window at now add up to.
func (self *testPaidSeats) data(ctx context.Context, now time.Time) (byteCount model.ByteCount) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(SUM(start_balance_byte_count), 0) FROM transfer_balance WHERE network_id = $1 AND grant_kind = $2 AND start_time <= $3 AND $3 < end_time`,
			self.networkId, string(model.GrantKindTeam), now.UTC(),
		).Scan(&byteCount))
	})
	return
}

func (self *testPaidSeats) quote(t testing.TB, seats int64) *TeamSeatsQuoteResult {
	t.Helper()
	result, err := TeamSeatsQuoteOf(&TeamSeatsQuoteArgs{Seats: seats}, self.clientSession)
	connect.AssertEqual(t, err, nil)
	return result
}

func (self *testPaidSeats) change(t testing.TB, quote *TeamSeatsQuote) *TeamSeatsResult {
	t.Helper()
	result, err := TeamSeatsChange(&TeamSeatsArgs{
		Seats: quote.Seats, FromSeats: quote.FromSeats, FromNextSeats: quote.FromNextSeats,
		AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: quote.ProrationTime,
	}, self.clientSession)
	connect.AssertEqual(t, err, nil)
	return result
}

// Requires the changes of the Team's seats in the network's admin log, oldest first, each once and as the act of the
// team's person.
func requireTeamSeatEvents(t testing.TB, ctx context.Context, team *testPaidSeats, actions ...string) {
	t.Helper()
	recorded := []string{}
	changes := map[server.Id]bool{}
	for _, event := range model.GetNetworkAdminEvents(ctx, team.networkId, 0, 1000) {
		if event.TargetKind != model.AdminEventTargetSeatChange {
			continue
		}
		if event.ActorKind != model.AdminEventActorUser || event.ActorId == nil || *event.ActorId != team.clientSession.ByJwt.UserId || event.TargetId == nil {
			t.Fatalf("a seat change's admin event: %+v", event)
		}
		recorded = append(recorded, event.Action)
		changes[*event.TargetId] = true
	}
	if !slices.Equal(recorded, actions) || len(changes) != len(actions) {
		t.Fatalf("the admin log has %v of %d seat changes, want %v", recorded, len(changes), actions)
	}
}

// PAY-6's story: three seats are taken, a fourth person joins and waits, an admin sees the price
// and adds a seat, Stripe charges the share of the period that is left, and the person is in. The
// seat adds its share of the month's data once, whatever Stripe redelivers.
func TestTeamSeatAddedAtOnceAdmitsWhoWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "story", false, 0)
		// half of November is left
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)

		for i := range 3 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}
		waitingId, _ := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 3)
		testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now.Add(-time.Hour))
		seats := team.seats(ctx, now)
		connect.AssertEqual(t, []int64{seats.Paid, seats.Used, seats.Waiting}, []int64{3, 3, 1})

		quoted := team.quote(t, 4)
		if quoted.Error != nil {
			t.Fatalf("the quote: %+v", quoted.Error)
		}
		// $10 for November, half of it left
		connect.AssertEqual(t, quoted.Quote.AmountNow, int64(500))
		connect.AssertEqual(t, quoted.Quote.Term, TeamTermMonth)
		connect.AssertEqual(t, quoted.Quote.RenewTime, team.end)
		connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), true)

		changed := team.change(t, quoted.Quote)
		if changed.Error != nil {
			t.Fatalf("the change: %+v", changed.Error)
		}
		connect.AssertEqual(t, []int64{changed.Seats, changed.NextSeats}, []int64{4, 4})
		connect.AssertEqual(t, changed.AdmittedCount, 1)
		connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), false)
		forms, charges, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, len(forms), 1)
		connect.AssertEqual(t, charges, []int64{500})
		connect.AssertEqual(t, furtherSeats, int64(1))
		connect.AssertEqual(t, forms[0].Get("payment_behavior"), "error_if_incomplete")
		// half a month's data of one more seat
		connect.AssertEqual(t, team.data(ctx, now), 35*model.Tib)

		// Stripe tells of it twice more, and the invoice of the change buys no period
		for range 2 {
			env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		}
		env.setInvoice("in_story_change", team.subscriptionId, "paid", "subscription_update", 500,
			testTeamInvoiceLine(team.subscriptionId, testTeamPriceSeatMonth, 500, now, team.end))
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_story_change")
		connect.AssertEqual(t, team.data(ctx, now), 35*model.Tib)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(4))
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)), 1)

		// the same click again finds other seats than it was made from
		again := team.change(t, quoted.Quote)
		connect.AssertEqual(t, again.Error.Code, TeamSeatsErrorCodeChanged)
		_, charges, _ = env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500})
		// one purchase, one event
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeats)
	})
}

// The money of a seat added inside a period is on file once an invoice, as a team_seat renewal over
// what was left of the period: also when Stripe sends the event again, or before the subscription's
// change, and when two seats are bought in one second. It gives no period and no data. Its refund,
// as that of the period's own invoice, ends its renewal once and leaves its revenue on file.
func TestTeamSeatRevenueIsOnFileOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "revenue", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		period := testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)
		connect.AssertEqual(t, len(period), 1)
		requireSeatRevenue := func(invoiceIds ...string) {
			t.Helper()
			renewals := testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeamSeat)
			connect.AssertEqual(t, len(renewals), len(invoiceIds))
			for i, renewal := range renewals {
				connect.AssertEqual(t, renewal.transactionId, invoiceIds[i])
				// $5 less the fees' 30 %
				connect.AssertEqual(t, renewal.netRevenue, model.UsdToNanoCents(3.5))
				connect.AssertEqual(t, renewal.startTime.Truncate(time.Second), now)
				connect.AssertEqual(t, renewal.endTime, team.end)
			}
			connect.AssertEqual(t, testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam), period)
		}
		seatLine := func(cents int64, quantity int64) map[string]any {
			line := testTeamInvoiceLine(team.subscriptionId, testTeamPriceSeatMonth, cents, now, team.end)
			line["quantity"] = quantity
			return line
		}

		// the invoice comes before the change it pays for, and twice
		env.setInvoice("in_revenue_one", team.subscriptionId, "paid", "subscription_update", 500, seatLine(500, 1))
		for range 2 {
			env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_revenue_one")
			requireSeatRevenue("in_revenue_one")
		}
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
		env.setSubscriptionSeats(team.subscriptionId, false, true, 1, team.start, team.end)
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(4))

		// a second seat in the same second, as Stripe prorates it, and the first event once more
		env.setInvoice("in_revenue_two", team.subscriptionId, "paid", "subscription_update", 500, seatLine(-500, 1), seatLine(1000, 2))
		for _, invoiceId := range []string{"in_revenue_two", "in_revenue_one", "in_revenue_two"} {
			env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", invoiceId)
		}
		requireSeatRevenue("in_revenue_one", "in_revenue_two")
		env.setSubscriptionSeats(team.subscriptionId, false, true, 2, team.start, team.end)
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(5))

		// metered usage alone is no seat's
		env.setInvoice("in_revenue_usage", team.subscriptionId, "paid", "subscription_cycle", 300,
			testTeamInvoiceLine(team.subscriptionId, testTeamPriceTransfer, 300, team.start, team.end))
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_revenue_usage")
		requireSeatRevenue("in_revenue_one", "in_revenue_two")

		// given back: on file for the network, once, the same for the period's invoice as for a seat's
		for _, refunded := range []struct {
			invoiceId string
			cents     int64
			seats     int64
		}{
			{"in_revenue_one", 500, 4},
			{"in_first_revenue", 1000, 1},
		} {
			env.setCharge(refunded.invoiceId, refunded.cents, refunded.cents)
			for range 2 {
				deliverTestTeamRefund(t, env, team, "charge.refunded", refunded.invoiceId, "re_"+refunded.invoiceId, refunded.cents)
			}
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionRefunded, "re_"+refunded.invoiceId), 1)
			connect.AssertEqual(t, team.seats(ctx, now).Paid, refunded.seats)
		}
		renewals := append(testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam), testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeamSeat)...)
		connect.AssertEqual(t, len(renewals), 3)
		for i, endTime := range []time.Time{now, now, team.end} {
			connect.AssertEqual(t, renewals[i].endTime, endTime)
		}
		connect.AssertEqual(t, renewals[0].netRevenue, period[0].netRevenue)
		connect.AssertEqual(t, renewals[1].netRevenue, model.UsdToNanoCents(3.5))
	})
}

// Two admins add a seat at the same moment: one is charged, the other is told to look again.
func TestTeamSeatChangesFromTwoAdminsChargeOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "two", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		first, second := team.quote(t, 4), team.quote(t, 4)

		var group sync.WaitGroup
		results := make([]*TeamSeatsResult, 2)
		for i, quote := range []*TeamSeatsQuote{first.Quote, second.Quote} {
			group.Add(1)
			go func() {
				defer group.Done()
				results[i], _ = TeamSeatsChange(&TeamSeatsArgs{
					Seats: quote.Seats, FromSeats: quote.FromSeats, FromNextSeats: quote.FromNextSeats,
					AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: quote.ProrationTime,
				}, team.clientSession)
			}()
		}
		group.Wait()
		made := 0
		for _, result := range results {
			switch {
			case result == nil:
				t.Fatal("a change answered nothing")
			case result.Error == nil:
				made++
			case result.Error.Code != TeamSeatsErrorCodeChanged && result.Error.Code != TeamSeatsErrorCodeBusy:
				t.Fatalf("the other change: %+v", result.Error)
			}
		}
		connect.AssertEqual(t, made, 1)
		_, charges, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500})
		connect.AssertEqual(t, furtherSeats, int64(1))
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(4))
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeats)
	})
}

// The person who added a seat, and the one who removed it, leaves while Stripe works on it. What Stripe
// did is the team's all the same: the seat lets in who waits for it, and then stops renewing, with no
// second request and no event.
func TestTeamSeatIsRecordedThoughItsPersonLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "left", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		for i := range 3 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}
		waitingId, _ := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 3)
		testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now.Add(-time.Hour))
		// the answer finds nobody, whatever it is
		leaving := func(quote *TeamSeatsQuote) {
			t.Helper()
			leavingCtx, leave := context.WithCancel(ctx)
			defer leave()
			env.stateLock.Lock()
			env.onNextUpdate = leave
			env.stateLock.Unlock()
			server.HandleError(func() {
				TeamSeatsChange(&TeamSeatsArgs{
					Seats: quote.Seats, FromSeats: quote.FromSeats, FromNextSeats: quote.FromNextSeats,
					AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: quote.ProrationTime,
				}, session.Testing_CreateClientSession(leavingCtx, team.clientSession.ByJwt))
			})
			if leavingCtx.Err() == nil {
				t.Fatal("the change never reached Stripe")
			}
		}
		finished := func() bool {
			return model.GetStaleTeamSeatChange(ctx, team.networkId, now.Add(24*time.Hour)) == nil
		}

		leaving(team.quote(t, 4).Quote)
		_, charges, _ := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500})
		connect.AssertEqual(t, finished(), true)
		seats := team.seats(ctx, now)
		connect.AssertEqual(t, []int64{seats.Paid, seats.Used, seats.Waiting}, []int64{4, 4, 0})
		connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), false)

		// a seat nobody holds, to stop renewing
		if added := team.change(t, team.quote(t, 5).Quote); added.Error != nil {
			t.Fatalf("the free seat: %+v", added.Error)
		}
		leaving(team.quote(t, 4).Quote)
		_, _, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, furtherSeats, int64(1))
		connect.AssertEqual(t, finished(), true)
		kept := team.quote(t, 5).Quote
		connect.AssertEqual(t, []int64{kept.FromSeats, kept.FromNextSeats, kept.AmountNow}, []int64{5, 4, 0})
	})
}

// The first further seat is not quoted at a Stripe price that is not pro.yml's.
func TestTeamSeatNotSoldAtAnotherPrice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "mispriced", false, 0)
		defer testSetTeamSeatsNow(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC))()
		previous := env.prices[testTeamPriceSeatMonth]
		env.setPrice(testTeamPriceSeatMonth, map[string]any{
			"billing_scheme": "per_unit", "unit_amount": 1500, "unit_amount_decimal": "1500",
			"recurring": map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
		})
		refused := team.quote(t, 4)
		if refused.Error == nil || refused.Error.Code != PurchaseErrorCodePlanUnavailable || refused.Quote != nil {
			t.Fatalf("a seat at another price: %+v", refused)
		}
		env.stateLock.Lock()
		env.prices[testTeamPriceSeatMonth] = previous
		env.stateLock.Unlock()
		if sold := team.quote(t, 4); sold.Error != nil {
			t.Fatalf("a seat at pro.yml's price: %+v", sold.Error)
		}
	})
}

// A refused card changes nothing; a lost answer is found again and charged once; an old quote, or
// one whose amount is not Stripe's, is refused before anything is asked.
func TestTeamSeatChangeFailures(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "failures", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		quote := team.quote(t, 4).Quote

		wrong := *quote
		wrong.AmountNow = 1
		connect.AssertEqual(t, team.change(t, &wrong).Error.Code, TeamSeatsErrorCodeQuoteExpired)
		old := *quote
		old.ProrationTime = now.Add(-time.Hour).Unix()
		connect.AssertEqual(t, team.change(t, &old).Error.Code, TeamSeatsErrorCodeQuoteExpired)

		env.stateLock.Lock()
		env.declineNextCharge = true
		env.stateLock.Unlock()
		connect.AssertEqual(t, team.change(t, quote).Error.Code, TeamSeatsErrorCodePaymentFailed)
		_, charges, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, len(charges), 0)
		connect.AssertEqual(t, furtherSeats, int64(0))
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		requireTeamSeatEvents(t, ctx, team)

		// Stripe made the change and its answer was lost: what Stripe holds is what the team has
		env.stateLock.Lock()
		env.loseNextUpdateResponse = true
		env.stateLock.Unlock()
		made := team.change(t, quote)
		if made.Error != nil {
			t.Fatalf("a change whose answer was lost: %+v", made.Error)
		}
		connect.AssertEqual(t, made.Seats, int64(4))
		_, charges, _ = env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500})
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeats)

		// a change left open by a crash holds the seats for two minutes, and is then finished
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, model.AddTeamSeatChangeInTx(ctx, tx, &model.TeamSeatChange{
				ChangeId: server.NewId(), NetworkId: team.networkId, SubscriptionRef: team.subscriptionId,
				FromSeatCount: 4, ToSeatCount: 5, UserId: team.clientSession.ByJwt.UserId, CreateTime: now,
			}), true)
		})
		next := team.quote(t, 5).Quote
		connect.AssertEqual(t, team.change(t, next).Error.Code, TeamSeatsErrorCodeBusy)
		restore := testSetTeamSeatsNow(now.Add(3 * time.Minute))
		later := team.change(t, team.quote(t, 5).Quote)
		restore()
		if later.Error != nil || later.Seats != 5 {
			t.Fatalf("a change after an abandoned one: %+v", later)
		}
		// the abandoned one never reached Stripe
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeats, model.AdminEventActionBillingSeats)

		// an open failed payment lets nobody add
		env.setSubscriptionStatus(team.subscriptionId, "past_due")
		setTestSeatsInvoice(env, "in_failures_open", team.subscriptionId, "open", "subscription_cycle", false, true, 2, team.end, team.end.AddDate(0, 1, 0))
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.payment_failed", "in_failures_open")
		connect.AssertEqual(t, team.quote(t, 6).Error.Code, TeamSeatsErrorCodePaymentDue)
	})
}

// A removed seat stays to the period's end with nothing given back, a seat added again before then
// costs nothing, and the next period has what is left. Never below the seats people hold nor the
// first price's.
func TestTeamSeatRemovedWithTheNextPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "removed", false, 3)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		for i := range 4 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}

		held := team.quote(t, 3)
		connect.AssertEqual(t, held.Error.Code, TeamSeatsErrorCodeInUse)
		connect.AssertEqual(t, held.Error.MinSeats, int64(4))
		least := team.quote(t, 2)
		connect.AssertEqual(t, least.Error.Code, TeamCheckoutErrorCodeSeatsTooFew)
		connect.AssertEqual(t, least.Error.MinSeats, int64(3))

		quoted := team.quote(t, 4)
		connect.AssertEqual(t, quoted.Quote.AmountNow, int64(0))
		removed := team.change(t, quoted.Quote)
		if removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		connect.AssertEqual(t, []int64{removed.Seats, removed.NextSeats}, []int64{6, 4})
		connect.AssertEqual(t, team.data(ctx, now), 60*model.Tib)

		// back to five: paid for already
		quoted = team.quote(t, 5)
		connect.AssertEqual(t, quoted.Quote.AmountNow, int64(0))
		back := team.change(t, quoted.Quote)
		connect.AssertEqual(t, []int64{back.Seats, back.NextSeats}, []int64{6, 5})
		// to seven: one past those paid for
		quoted = team.quote(t, 7)
		connect.AssertEqual(t, quoted.Quote.AmountNow, int64(500))
		more := team.change(t, quoted.Quote)
		if more.Error != nil {
			t.Fatalf("one seat past those paid for: %+v", more.Error)
		}
		connect.AssertEqual(t, []int64{more.Seats, more.NextSeats}, []int64{7, 7})
		_, charges, _ := env.seatUpdates(team.subscriptionId)
		total := int64(0)
		for _, charge := range charges {
			total += charge
		}
		connect.AssertEqual(t, total, int64(500))
		connect.AssertEqual(t, team.data(ctx, now), 65*model.Tib)

		// down to four again, and the month passes: December has four seats and their data
		if final := team.change(t, team.quote(t, 4).Quote); final.Error != nil {
			t.Fatalf("the last removal: %+v", final.Error)
		}
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats, model.AdminEventActionBillingSeats, model.AdminEventActionBillingSeatsRemove)
		december := team.end.Add(time.Hour)
		defer testSetTeamSeatsNow(december)()
		grants := model.AdvanceTeamSeatPeriods(ctx, december)
		connect.AssertEqual(t, len(grants), 1)
		connect.AssertEqual(t, team.seats(ctx, december).Paid, int64(4))
		connect.AssertEqual(t, len(model.AdvanceTeamSeatPeriods(ctx, december)), 0)
		// its invoice, paid three days later, grants nothing again
		setTestSeatsInvoice(env, "in_removed_december", team.subscriptionId, "paid", "subscription_cycle", false, true, 1, team.end, team.end.AddDate(0, 1, 0))
		env.setSubscriptionSeats(team.subscriptionId, false, true, 1, team.end, team.end.AddDate(0, 1, 0))
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_removed_december")
		inDecember := team.end.Add(48 * time.Hour)
		connect.AssertEqual(t, team.data(ctx, inDecember), 40*model.Tib)
		connect.AssertEqual(t, team.seats(ctx, inDecember).Paid, int64(4))
	})
}

// A removed seat takes nobody while it lasts. Kept again, which costs nothing, it lets in who waits.
func TestTeamSeatKeptAdmitsWhoWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "kept", false, 2)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		for i := range 4 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}
		if removed := team.change(t, team.quote(t, 4).Quote); removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		waitingId, _ := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 4)
		testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now.Add(-time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, len(model.AdmitWaitingTeamMembersInTx(ctx, tx, team.networkId, now)), 0)
		})
		connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), true)

		quoted := team.quote(t, 5)
		connect.AssertEqual(t, quoted.Quote.AmountNow, int64(0))
		kept := team.change(t, quoted.Quote)
		if kept.Error != nil {
			t.Fatalf("the seat that is kept: %+v", kept.Error)
		}
		connect.AssertEqual(t, []int64{kept.Seats, kept.NextSeats, int64(kept.AdmittedCount)}, []int64{5, 5, 1})
		connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), false)
		_, charges, _ := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{0, 0})
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats)
	})
}

// Seats that only Stripe's next invoice names are the next period's: their count, their data and their payment, once
// however often the invoice comes. One of the period before, paid late, moves nothing back.
func TestTeamSeatsRenewWithTheInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "renews", false, 0)
		december, january := team.end.Add(48*time.Hour), team.end.AddDate(0, 1, 0)
		defer testSetTeamSeatsNow(december)()
		requireDecember := func() {
			t.Helper()
			connect.AssertEqual(t, team.seats(ctx, december).Paid, int64(6))
			connect.AssertEqual(t, team.data(ctx, december), 60*model.Tib)
			kept := team.quote(t, 6).Quote
			connect.AssertEqual(t, []int64{kept.FromSeats, kept.FromNextSeats}, []int64{6, 6})
			connect.AssertEqual(t, kept.RenewTime, january)
		}
		env.setSubscriptionSeats(team.subscriptionId, false, true, 3, team.end, january)
		setTestSeatsInvoice(env, "in_renews_december", team.subscriptionId, "paid", "subscription_cycle", false, true, 3, team.end, january)
		for range 2 {
			env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_renews_december")
			requireDecember()
			renewals := testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)
			connect.AssertEqual(t, len(renewals), 2)
			connect.AssertEqual(t, renewals[1].transactionId, "in_renews_december")
			// $40 less the fees' 30 %
			connect.AssertEqual(t, renewals[1].netRevenue, model.UsdToNanoCents(28))
		}

		setTestSeatsInvoice(env, "in_renews_late", team.subscriptionId, "paid", "subscription_cycle", false, true, 1, team.start, team.end)
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_renews_late")
		requireDecember()
	})
}

// No seat is quoted or sold past the most a team can have, nor below the first ones; none to a network that is no team,
// to a Team that ops granted by hand, or to one whose plan has ended.
func TestTeamSeatsNotSold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "unsold", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		requireRefused := func(name string, buyer *testPaidSeats, seats int64, code string) {
			t.Helper()
			quoted := buyer.quote(t, seats)
			if quoted.Error == nil || quoted.Error.Code != code || quoted.Quote != nil {
				t.Fatalf("%s: the quote is %+v, want %s", name, quoted, code)
			}
			changed := buyer.change(t, &TeamSeatsQuote{Seats: seats, FromSeats: 3, FromNextSeats: 3, AmountNow: 500, Currency: "usd", ProrationTime: now.Unix()})
			if changed.Error == nil || changed.Error.Code != code {
				t.Fatalf("%s: the change is %+v, want %s", name, changed, code)
			}
		}
		requireRefused("more than a team can have", team, model.TeamSeatMaxCount()+1, TeamCheckoutErrorCodeSeatsTooMany)
		requireRefused("no seat at all", team, 0, TeamCheckoutErrorCodeSeatsTooFew)

		personalId, personalUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, personalId, "personal-"+personalId.String(), personalUserId)
		requireRefused("no team", &testPaidSeats{
			networkId:     personalId,
			clientSession: session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalId, UserId: personalUserId}),
		}, 4, TeamCheckoutErrorCodeNotTeam)

		granted := &testPaidSeats{}
		granted.networkId, granted.clientSession = newTeamStripeTestNetwork(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddTeamGrantInTx(ctx, tx, granted.networkId, team.start, team.end, 0)
			server.Raise(err)
		})
		requireRefused("granted by hand", granted, 4, TeamSeatsErrorCodeFixed)

		env.setSubscriptionStatus(team.subscriptionId, "canceled")
		env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(3))
		requireRefused("the plan has ended", team, 4, TeamSeatsErrorCodeCheckoutRequired)

		_, charges, _ := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, len(charges), 0)
		requireTeamSeatEvents(t, ctx, team)
	})
}

// Every further seat was removed, so Stripe holds no item of them, and then one more than those paid
// for is added: the quote and the charge are that one seat's. A refused card leaves the next period
// as it was, with the seats removed. Once the period has ended nothing comes back before the next one
// is opened here.
func TestTeamSeatAddedAfterEveryFurtherOneWasRemoved(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "all_removed", false, 2)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()

		removed := team.change(t, team.quote(t, 3).Quote)
		if removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		connect.AssertEqual(t, []int64{removed.Seats, removed.NextSeats}, []int64{5, 3})

		quote := team.quote(t, 6).Quote
		connect.AssertEqual(t, quote.AmountNow, int64(500))
		env.stateLock.Lock()
		env.declineNextCharge = true
		env.stateLock.Unlock()
		connect.AssertEqual(t, team.change(t, quote).Error.Code, TeamSeatsErrorCodePaymentFailed)
		_, _, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, furtherSeats, int64(0))
		again := team.quote(t, 6).Quote
		connect.AssertEqual(t, []int64{again.FromSeats, again.FromNextSeats, again.AmountNow}, []int64{5, 3, 500})

		restore := testSetTeamSeatsNow(team.end.Add(time.Minute))
		connect.AssertEqual(t, team.quote(t, 5).Error.Code, TeamSeatsErrorCodeBusy)
		connect.AssertEqual(t, team.quote(t, 6).Error.Code, TeamSeatsErrorCodeBusy)
		restore()

		added := team.change(t, again)
		if added.Error != nil {
			t.Fatalf("a seat past those paid for: %+v", added.Error)
		}
		connect.AssertEqual(t, []int64{added.Seats, added.NextSeats}, []int64{6, 6})
		_, charges, furtherSeats := env.seatUpdates(team.subscriptionId)
		total := int64(0)
		for _, charge := range charges {
			total += charge
		}
		connect.AssertEqual(t, total, int64(500))
		connect.AssertEqual(t, furtherSeats, int64(3))
	})
}

// A change that Stripe refuses for another reason than the card is answered as one that didn't go
// through, whether it adds or removes, and the next period stays as it was. A plan that ends with its
// period has no next seats, and still sells its first ones only together.
func TestTeamSeatChangeThatStripeDidNotMake(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "not_made", false, 2)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		refuseStep := func(step string) {
			env.stateLock.Lock()
			defer env.stateLock.Unlock()
			env.refuseUpdateStep = step
		}
		requireNext := func(nextSeats int64) {
			t.Helper()
			quote := team.quote(t, 5).Quote
			connect.AssertEqual(t, []int64{quote.FromSeats, quote.FromNextSeats}, []int64{5, nextSeats})
		}

		refuseStep("set")
		refused := team.change(t, team.quote(t, 4).Quote)
		if refused.Error == nil {
			t.Fatalf("a removal that Stripe refused was answered as made: %+v", refused)
		}
		connect.AssertEqual(t, refused.Error.Code, TeamSeatsErrorCodeChanged)
		requireNext(5)

		if removed := team.change(t, team.quote(t, 4).Quote); removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		refuseStep("add")
		refused = team.change(t, team.quote(t, 6).Quote)
		if refused.Error == nil {
			t.Fatalf("a seat that Stripe refused was answered as added: %+v", refused)
		}
		connect.AssertEqual(t, refused.Error.Code, TeamSeatsErrorCodeChanged)
		requireNext(4)
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove)

		env.stateLock.Lock()
		env.subscriptions[team.subscriptionId]["cancel_at_period_end"] = true
		env.stateLock.Unlock()
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		requireNext(0)
		few := team.quote(t, 2)
		if few.Error == nil {
			t.Fatalf("fewer than the first seats in a plan that ends: %+v", few.Quote)
		}
		connect.AssertEqual(t, few.Error.Code, TeamCheckoutErrorCodeSeatsTooFew)
		connect.AssertEqual(t, few.Error.MinSeats, int64(3))

		// in such a plan the log goes by the seats Stripe has: the removed one is kept, asked for once more
		// with nothing to do, and removed again
		for _, step := range []struct {
			seats   int64
			actions []string
		}{
			{5, []string{model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats}},
			{5, []string{model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats}},
			{4, []string{model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats, model.AdminEventActionBillingSeatsRemove}},
		} {
			if changed := team.change(t, team.quote(t, step.seats).Quote); changed.Error != nil {
				t.Fatalf("%d seats in a plan that ends: %+v", step.seats, changed.Error)
			}
			requireNext(0)
			requireTeamSeatEvents(t, ctx, team, step.actions...)
		}
	})
}

// Further seats that Stripe bills alone, every one removed: its subscription ends with the period and keeps
// their number. Kept again but refused by Stripe, they are neither answered nor logged as bought.
func TestTeamSeatsAloneAreKeptOnlyByStripe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := &testPaidSeats{
			subscriptionId: "sub_synthetic_seats_alone",
			start:          time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			end:            time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}
		team.networkId, team.clientSession = newTeamStripeTestNetwork(t, ctx)
		defer testSetTeamSeatsNow(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC))()
		env.setSubscription(team.subscriptionId, team.networkId, true, "active")
		env.setSubscriptionSeats(team.subscriptionId, false, false, 2, team.start, team.end)
		setTestSeatsInvoice(env, "in_first_alone", team.subscriptionId, "paid", "subscription_create", false, false, 2, team.start, team.end)
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_first_alone")

		removed := team.change(t, team.quote(t, 0).Quote)
		if removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		connect.AssertEqual(t, []int64{removed.Seats, removed.NextSeats}, []int64{2, 0})
		_, _, furtherSeats := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, furtherSeats, int64(2))
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove)

		env.stateLock.Lock()
		env.refuseUpdateStep = "set"
		env.stateLock.Unlock()
		refused := team.change(t, team.quote(t, 2).Quote)
		if refused.Error == nil {
			t.Fatalf("seats that Stripe did not keep were answered as kept: %+v", refused)
		}
		connect.AssertEqual(t, refused.Error.Code, TeamSeatsErrorCodeChanged)
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove)

		kept := team.change(t, team.quote(t, 2).Quote)
		if kept.Error != nil {
			t.Fatalf("the seats that are kept: %+v", kept.Error)
		}
		connect.AssertEqual(t, []int64{kept.Seats, kept.NextSeats}, []int64{2, 2})
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeatsRemove, model.AdminEventActionBillingSeats)
	})
}

// The first month of a year's renewal is opened before its invoice is paid, with that month's share
// of the last year's revenue, and the invoice changes nothing in it.
func TestTeamYearRenewalsFirstMonthHasItsRevenue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "year_renewed", true, 0)
		revenueAt := func(startTime time.Time) (netRevenue model.NanoCents) {
			t.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT subsidy_net_revenue_nano_cents FROM transfer_balance WHERE network_id = $1 AND grant_kind = $2 AND start_time = $3`,
					team.networkId, string(model.GrantKindTeam), startTime.UTC(),
				).Scan(&netRevenue))
			})
			return
		}
		first := revenueAt(team.start)
		if first <= 0 {
			t.Fatalf("the first year's first month has no revenue")
		}

		renewed := team.end.Add(5 * time.Minute)
		defer testSetTeamSeatsNow(renewed)()
		connect.AssertEqual(t, len(model.AdvanceTeamSeatPeriods(ctx, renewed)), 1)
		// both are 30 days of a year of 365, each to the nearest nano cent
		opened := revenueAt(team.end)
		if opened < first-1 || first+1 < opened {
			t.Fatalf("the renewal's first month has %d of the year's revenue, and the first year's had %d", opened, first)
		}

		yearAfter := team.end.AddDate(1, 0, 0)
		env.setSubscriptionSeats(team.subscriptionId, true, true, 0, team.end, yearAfter)
		setTestSeatsInvoice(env, "in_year_renewed_second", team.subscriptionId, "paid", "subscription_cycle", true, true, 0, team.end, yearAfter)
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_year_renewed_second")
		connect.AssertEqual(t, revenueAt(team.end), opened)
	})
}

// A year's seats are granted month by month, each once, with no meter's credit line; a seat added
// in the year is prorated over the year and joins each month after.
func TestTeamYearIsGrantedByTheMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "year", true, 0)
		november := team.start.Add(48 * time.Hour)
		connect.AssertEqual(t, team.data(ctx, november), 30*model.Tib)
		for _, balance := range testTeamBalances(t, ctx, team.networkId) {
			if balance.grantKind == string(model.GrantKindTeamCredit) {
				t.Fatal("a year's Team has a credit line that nothing meters")
			}
		}
		for month := 1; month < 12; month++ {
			now := team.start.AddDate(0, month, 2)
			connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, now)), 1)
			connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, now)), 0)
			connect.AssertEqual(t, team.data(ctx, now), 30*model.Tib)
			if month == 3 {
				restore := testSetTeamSeatsNow(now)
				quoted := team.quote(t, 4)
				if quoted.Error != nil || quoted.Quote.AmountNow <= 0 || 8000 <= quoted.Quote.AmountNow {
					t.Fatalf("a seat inside a year: %+v", quoted)
				}
				connect.AssertEqual(t, quoted.Quote.Term, TeamTermYear)
				if added := team.change(t, quoted.Quote); added.Error != nil {
					t.Fatalf("a seat inside a year: %+v", added.Error)
				}
				restore()
				break
			}
		}
		april := team.start.AddDate(0, 5, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, april)), 1)
		connect.AssertEqual(t, team.data(ctx, april), 40*model.Tib)
	})
}

// A Team made before seats were sold keeps its terms: no seat is counted or changed, and what it
// is offered is nothing.
func TestTeamOfBeforeKeepsItsTerms(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		periods := newTestTeamPeriods()
		networkId, clientSession, subscriptionId := newTestPaidTeam(t, ctx, env, periods, "of_before")
		team := &testPaidSeats{networkId: networkId, clientSession: clientSession, subscriptionId: subscriptionId}
		now := periods.firstStart.Add(time.Hour)
		defer testSetTeamSeatsNow(now)()

		connect.AssertEqual(t, team.seats(ctx, now).Fixed, true)
		connect.AssertEqual(t, team.quote(t, 6).Error.Code, TeamSeatsErrorCodeFixed)
		// Stripe's update events change nothing of it
		env.deliverSubscriptionUpdated(t, clientSession, subscriptionId)
		connect.AssertEqual(t, team.seats(ctx, now).Fixed, true)
		connect.AssertEqual(t, team.data(ctx, now), 10*model.Tib)
		billing, err := GetNetworkTeamBilling(clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, billing.Seats.Fixed, true)
	})
}

// What the page reads: nothing to buy without the prices, what bills a team and who waits with
// them, and, for a network that is no team yet, what can be bought and what becomes of its Pro.
func TestGetNetworkTeamBilling(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "billing", false, 1)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		read := func(clientSession *session.ClientSession) *NetworkTeamBillingResult {
			t.Helper()
			result, err := GetNetworkTeamBilling(clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		waitingId, email := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 0)
		testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now)

		result := read(team.clientSession)
		connect.AssertEqual(t, result.Team, true)
		connect.AssertEqual(t, len(result.Subscriptions), 1)
		connect.AssertEqual(t, *result.Subscriptions[0], NetworkTeamSubscription{
			Market: "stripe", Term: "month", Seats: 4, NextSeats: 4, Renews: true, EndTime: team.end, Metered: true,
		})
		connect.AssertEqual(t, []int64{result.Seats.Paid, result.Seats.Next, result.Seats.Waiting, result.Seats.Least}, []int64{4, 4, 1, 3})
		connect.AssertEqual(t, len(result.Seats.WaitingMembers), 1)
		connect.AssertEqual(t, *result.Seats.WaitingMembers[0].Email, email)
		connect.AssertEqual(t, len(result.Offer.Web), 2)
		connect.AssertEqual(t, *result.Offer.Web[0].TransferOverageUsdPerTib, 3.0)
		connect.AssertEqual(t, result.Offer.Web[1].TransferOverageUsdPerTib == nil, true)
		connect.AssertEqual(t, []float64{result.Offer.Web[1].FirstSeatsUsd, result.Offer.Web[1].SeatUsd}, []float64{80, 80})
		connect.AssertEqual(t, len(result.Offer.StoreProducts), 2)
		// 10 GB with us for each of the four seats, used or not
		connect.AssertEqual(t, []int64{result.SeatStorageByteCount, result.Seats.StorageByteCount}, []int64{10_000_000_000, 40_000_000_000})

		// a personal network
		personalId, personalUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, personalId, "personal-"+personalId.String(), personalUserId)
		personal := read(session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalId, UserId: personalUserId}))
		connect.AssertEqual(t, personal.Team, false)
		connect.AssertEqual(t, personal.Seats == nil, true)
		connect.AssertEqual(t, personal.Offer.FirstSeats, int64(3))
		connect.AssertEqual(t, personal.SeatStorageByteCount, int64(10_000_000_000))

		// no price ids: the web sells nothing, and with no price at all nothing does
		previous := stripeTeamPrices
		stripeTeamPrices = func() StripeTeamPrices { return StripeTeamPrices{} }
		connect.AssertEqual(t, len(read(team.clientSession).Offer.Web), 0)
		restore := model.Testing_SetTeamPrices(model.Testing_TeamPrices{IncludedSeats: 5, BaseUsd: 100, SeatUsd: 20})
		connect.AssertEqual(t, read(team.clientSession).Offer == nil, true)
		restore()
		stripeTeamPrices = previous
	})
}

// Only the person buys seats, whom the role gate let through: an API key of theirs, with every scope
// or of the time before scopes, what an auth code made from one signs in, a connected app's token and
// an identity with no command are refused at the read, the quote, the added and the removed seat. No
// charge is made, none is left open, and the person then makes the same change.
func TestTeamSeatsAreThePersonsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "person", false, 1)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		added, removed := team.quote(t, 5).Quote, team.quote(t, 3).Quote
		argsOf := func(quote *TeamSeatsQuote) *TeamSeatsArgs {
			return &TeamSeatsArgs{
				Seats: quote.Seats, FromSeats: quote.FromSeats, FromNextSeats: quote.FromNextSeats,
				AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: quote.ProrationTime,
			}
		}

		keyId := server.NewId()
		for _, credential := range []struct {
			name string
			set  func(clientSession *session.ClientSession)
		}{
			{"an API key of before scopes", func(clientSession *session.ClientSession) {
				clientSession.ApiKeyAuthenticated, clientSession.ApiKeyId = true, &keyId
			}},
			{"an API key with every scope", func(clientSession *session.ClientSession) {
				clientSession.ApiKeyAuthenticated, clientSession.ApiKeyId = true, &keyId
				clientSession.ApiKeyScopes = []string{model.ApiKeyScopeAll}
			}},
			{"a sign-in made from an API key", func(clientSession *session.ClientSession) {
				clientSession.ByJwt.ApiKeyId = &keyId
			}},
			{"a connected app's token", func(clientSession *session.ClientSession) {
				clientSession.UnsignedIdentity, clientSession.OauthClient = true, &session.OauthClientUse{}
			}},
			{"an identity with no command", func(clientSession *session.ClientSession) {
				clientSession.UnsignedIdentity = true
			}},
			{"a device's token", func(clientSession *session.ClientSession) {
				clientId := server.NewId()
				clientSession.ByJwt.ClientId = &clientId
			}},
		} {
			byJwt := *team.clientSession.ByJwt
			clientSession := session.Testing_CreateClientSession(ctx, &byJwt)
			credential.set(clientSession)
			for _, call := range []struct {
				name string
				run  func() error
			}{
				{"reads the seats", func() error { _, err := GetNetworkTeamBilling(clientSession); return err }},
				{"prices a seat", func() error {
					_, err := TeamSeatsQuoteOf(&TeamSeatsQuoteArgs{Seats: 5}, clientSession)
					return err
				}},
				{"adds a seat", func() error { _, err := TeamSeatsChange(argsOf(added), clientSession); return err }},
				{"removes a seat", func() error { _, err := TeamSeatsChange(argsOf(removed), clientSession); return err }},
			} {
				if err := call.run(); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
					t.Errorf("%s %s: %v", credential.name, call.name, err)
				}
			}
			clientSession.Cancel()
		}
		forms, charges, furtherSeats := env.seatUpdates(team.subscriptionId)
		if len(forms) != 0 || len(charges) != 0 || furtherSeats != 1 {
			t.Errorf("Stripe was asked for %v, charged %v and holds %d further seats", forms, charges, furtherSeats)
		}
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(4))
		requireTeamSeatEvents(t, ctx, team)

		if made := team.change(t, added); made.Error != nil || made.Seats != 5 {
			t.Fatalf("the person's own change: %+v", made)
		}
		requireTeamSeatEvents(t, ctx, team, model.AdminEventActionBillingSeats)
	})
}

// A one-command admin token (`ur admin team`): each of the four routes runs its command once, a
// replay answers the first answer and charges nothing, one whose first use has no answer says so,
// and a token without the all scope spends nothing.
func TestTeamPaymentsByAdminTokenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		for _, route := range []string{"GET /network/team-billing", "POST /network/team-checkout", "POST /network/team-seats-quote", "POST /network/team-seats"} {
			method, path, _ := strings.Cut(route, " ")
			connect.AssertEqual(t, session.AdminCommandRouteRegistered(method, path), true)
		}
		// a team is made by the owner's own signed-in act alone
		connect.AssertEqual(t, session.AdminCommandRouteRegistered("POST", "/network/team-create"), false)

		token := func(person *session.ClientSession, scopes ...string) *session.ClientSession {
			byJwt := *person.ByJwt
			tokenSession := session.Testing_CreateClientSession(ctx, &byJwt)
			t.Cleanup(tokenSession.Cancel)
			jti := server.NewId().String()
			memberId := byJwt.UserId
			if byJwt.MemberId != nil {
				memberId = *byJwt.MemberId
			}
			tokenSession.UnsignedIdentity = true
			tokenSession.AdminCommand = &session.AdminCommandUse{
				NetworkId: byJwt.NetworkId, MemberId: memberId, Jti: jti, Cmd: "cmd-" + jti, Scopes: scopes,
				ExpireTime: server.NowUtc().Add(time.Hour),
			}
			return tokenSession
		}
		spent := func(tokenSession *session.ClientSession) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM admin_token_use WHERE jti = $1`, tokenSession.AdminCommand.Jti).Scan(&count))
			})
			return
		}

		// a checkout: one session for one token, with what the person should read first
		_, buyer := newTeamStripeTestNetwork(t, ctx)
		buy := token(buyer, "all")
		bought, err := TeamCheckout(&TeamCheckoutArgs{Term: TeamTermMonth, Seats: 4}, buy)
		connect.AssertEqual(t, err, nil)
		if bought.Error != nil || bought.CheckoutUrl == "" || bought.Offer == nil || bought.Offer.FirstSeats != 3 || len(bought.Offer.Web) == 0 {
			t.Fatalf("the checkout: %+v", bought)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
		boughtAgain, err := TeamCheckout(&TeamCheckoutArgs{Term: TeamTermMonth, Seats: 4}, buy)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, boughtAgain, bought)
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)

		// a seat: one charge for one token
		team := newTestPaidSeats(t, ctx, env, "token", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		read, err := GetNetworkTeamBilling(token(team.clientSession, "all"))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []int64{read.Seats.Paid, read.Seats.Next}, []int64{3, 3})
		quoted, err := TeamSeatsQuoteOf(&TeamSeatsQuoteArgs{Seats: 4}, token(team.clientSession, "all"))
		connect.AssertEqual(t, err, nil)
		if quoted.Error != nil {
			t.Fatalf("the quote: %+v", quoted.Error)
		}
		args := &TeamSeatsArgs{
			Seats: 4, FromSeats: quoted.Quote.FromSeats, FromNextSeats: quoted.Quote.FromNextSeats,
			AmountNow: quoted.Quote.AmountNow, Currency: quoted.Quote.Currency, ProrationTime: quoted.Quote.ProrationTime,
		}

		narrow := token(team.clientSession, "auth_keys")
		if _, err := TeamSeatsChange(args, narrow); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Fatalf("a token without the all scope: %v", err)
		}
		connect.AssertEqual(t, spent(narrow), 0)
		unanswered := token(team.clientSession, "all")
		server.Tx(ctx, func(tx server.PgTx) {
			_, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, unanswered.AdminCommand, now)
			server.Raise(err)
			connect.AssertEqual(t, first, true)
		})
		if _, err := TeamSeatsChange(args, unanswered); err == nil || !strings.HasPrefix(err.Error(), "409 ") {
			t.Fatalf("a replay whose first use has no answer: %v", err)
		}
		_, charges, _ := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, len(charges), 0)

		// the same token twice at once: whoever is second waits for no charge of its own
		change := token(team.clientSession, "all")
		var group sync.WaitGroup
		for range 2 {
			group.Add(1)
			go func() {
				defer group.Done()
				if result, err := TeamSeatsChange(args, change); err != nil && !strings.HasPrefix(err.Error(), "409 ") || err == nil && (result.Error != nil || result.Seats != 4) {
					t.Errorf("one of two uses at once: %v %+v", err, result)
				}
			}()
		}
		group.Wait()
		changed, err := TeamSeatsChange(args, change)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []int64{changed.Seats, changed.NextSeats}, []int64{4, 4})
		_, charges, _ = env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500})
		connect.AssertEqual(t, team.seats(ctx, now).Paid, int64(4))
	})
}
