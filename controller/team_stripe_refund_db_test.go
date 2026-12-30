//go:build sidecar_pending

package controller

// A Team's card payment that goes back, by a refund or by a bank's chargeback, and a chargeback won back later, against
// the fake Stripe on Postgres with MG6 (owner decision 1603; DESIGN.md 20.9): what each payment paid for ends at once
// and once, nothing else does, and what a won chargeback had taken comes back. A plan of which nothing is left is
// canceled at Stripe, too (owner decision 1627; refundCancelTestRun is in stripe_refund_cancel_db_test.go).

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Buys the Team's seats up to seats at now, whose own invoice is paid. Returns what it charged, in cents.
func buyTestTeamSeats(t testing.TB, env *teamStripeTestEnv, team *testPaidSeats, now time.Time, year bool, seats int64, invoiceId string) (cents int64) {
	t.Helper()
	defer testSetTeamSeatsNow(now)()
	quoted := team.quote(t, seats)
	if quoted.Error != nil {
		t.Fatalf("the price of %d seats: %+v", seats, quoted.Error)
	}
	added := team.change(t, quoted.Quote)
	if added.Error != nil {
		t.Fatalf("%d seats: %+v", seats, added.Error)
	}
	cents = quoted.Quote.AmountNow
	priceId := testTeamPriceSeatMonth
	if year {
		priceId = testTeamPriceSeatYear
	}
	line := testTeamInvoiceLine(team.subscriptionId, priceId, cents, now, team.end)
	line["quantity"] = seats - quoted.Quote.FromSeats
	env.setInvoice(invoiceId, team.subscriptionId, "paid", "subscription_update", cents, line)
	env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", invoiceId)
	return cents
}

func deliverTestTeamReversal(t testing.TB, team *testPaidSeats, eventType string, object map[string]any) {
	t.Helper()
	result, err := StripeWebhook(stripeWebhookEvent(t, eventType, object), team.clientSession)
	if err != nil || result == nil {
		t.Fatalf("%s: %+v %v", eventType, result, err)
	}
}

// Delivers the refund of the invoice's charge as charge.refunded or refund.created tells of it.
func deliverTestTeamRefund(t testing.TB, env *teamStripeTestEnv, team *testPaidSeats, eventType string, invoiceId string, refundId string, cents int64) {
	t.Helper()
	refund := map[string]any{"id": refundId, "object": "refund", "charge": "ch_" + invoiceId, "amount": cents, "status": "succeeded"}
	object := refund
	if eventType == "charge.refunded" {
		env.stateLock.Lock()
		object = maps.Clone(env.charges["ch_"+invoiceId])
		env.stateLock.Unlock()
		object["refunds"] = map[string]any{"data": []any{refund}}
	}
	deliverTestTeamReversal(t, team, eventType, object)
}

// Delivers an event of the dispute as the fake holds it, twice.
func deliverTestTeamDispute(t testing.TB, env *teamStripeTestEnv, team *testPaidSeats, eventType string, disputeId string) {
	t.Helper()
	var object map[string]any
	env.stateLock.Lock()
	for _, dispute := range env.disputes {
		if dispute["id"] == disputeId {
			object = maps.Clone(dispute)
		}
	}
	env.stateLock.Unlock()
	if object == nil {
		t.Fatalf("no dispute %s", disputeId)
	}
	for range 2 {
		deliverTestTeamReversal(t, team, eventType, object)
	}
}

// Requires the Team's paid seats and its data at now.
func requireTestPaidSeats(t testing.TB, ctx context.Context, team *testPaidSeats, now time.Time, seats int64, byteCount model.ByteCount) {
	t.Helper()
	if paid, data := team.seats(ctx, now).Paid, team.data(ctx, now); paid != seats || data != byteCount {
		t.Fatalf("%d seats with %d bytes at %s, want %d with %d", paid, data, now.Format(time.RFC3339), seats, byteCount)
	}
}

// Requires that the invoice's renewal ends at endTime.
func requireTestPaymentEnd(t testing.TB, ctx context.Context, team *testPaidSeats, subscriptionType string, invoiceId string, endTime time.Time) {
	t.Helper()
	found := 0
	for _, renewal := range testTeamRenewals(t, ctx, team.networkId, subscriptionType) {
		if renewal.transactionId == invoiceId {
			found += 1
			connect.AssertEqual(t, renewal.endTime, endTime)
		}
	}
	connect.AssertEqual(t, found, 1)
}

// The Team's credit lines in window at now.
func testTeamCreditLineCount(t testing.TB, ctx context.Context, team *testPaidSeats, now time.Time) (count int) {
	t.Helper()
	for _, balance := range testTeamBalances(t, ctx, team.networkId) {
		if balance.grantKind == string(model.GrantKindTeamCredit) && !now.Before(balance.startTime) && now.Before(balance.endTime) {
			count += 1
		}
	}
	return
}

// Leaves byteCount of the Team's grant that started at startTime, as its use does.
func testSetTeamDataLeft(ctx context.Context, team *testPaidSeats, startTime time.Time, byteCount model.ByteCount) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE transfer_balance SET balance_byte_count = $4 WHERE network_id = $1 AND grant_kind = $2 AND start_time = $3`,
			team.networkId, string(model.GrantKindTeam), startTime.UTC(), byteCount,
		))
	})
}

func testCountStripeEvents(t testing.TB, ctx context.Context, action string, evidence string) int {
	t.Helper()
	return countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, action, evidence)
}

// Requires that the end of the plan whose last payment is the invoice's isn't taken for one that the Team chose: what is
// stored stays 90 days.
func requireTestTeamPaymentReversed(t testing.TB, ctx context.Context, team *testPaidSeats, invoiceId string) {
	t.Helper()
	reason, err := readRenewalEndReason(ctx, team.networkId, &model.ActiveSubscriptionRenewal{Market: model.SubscriptionMarketStripe, TransactionId: invoiceId})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, reason, MarketEndReasonPaymentReversed)
	kind, _ := model.DowngradeGraceKindOfEndReason(model.DefaultDowngradeGraceSettings(), string(reason))
	connect.AssertEqual(t, kind, model.NetworkDowngradeGraceKindLapse)
}

// The first plan's payment: part of it back, or a bank's inquiry, ends nothing. The rest of it back ends the seats,
// their data and the credit line at once, however often Stripe says so, and has the subscription canceled once. Nobody is
// removed, and what Stripe bills until then brings nothing back but by an invoice that is paid.
func TestTeamFirstPaymentRefundEndsThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "refund_first", false, 1)
		const invoiceId = "in_first_refund_first"
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		for i := range 2 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}
		revenue := testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)[0].netRevenue

		env.setCharge(invoiceId, 2000, 1000)
		deliverTestTeamRefund(t, env, team, "charge.refunded", invoiceId, "re_first_half", 1000)
		deliverTestTeamRefund(t, env, team, "refund.created", invoiceId, "re_first_half", 1000)
		env.setDispute(invoiceId, "dp_first_inquiry", "warning_needs_response")
		deliverTestTeamDispute(t, env, team, "charge.dispute.created", "dp_first_inquiry")
		requireTestPaidSeats(t, ctx, team, now, 4, 40*model.Tib)
		requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, team.end)
		connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, now), 1)
		connect.AssertEqual(t, model.CardPaymentTakenBack(ctx, team.networkId, invoiceId), false)
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), 0)

		env.setCharge(invoiceId, 2000, 2000)
		for _, eventType := range []string{"charge.refunded", "refund.created", "charge.refunded"} {
			deliverTestTeamRefund(t, env, team, eventType, invoiceId, "re_first_rest", 1000)
			requireTestPaidSeats(t, ctx, team, now, 0, 0)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, now)
			connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, now), 0)
		}
		connect.AssertEqual(t, testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)[0].netRevenue, revenue)
		connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionRefunded, "re_first_rest"), 1)
		connect.AssertEqual(t, team.seats(ctx, now).Used, int64(2))
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), 1)

		// a cancellation that comes with the refund is no downgrade that was chosen: what is stored stays 90 days
		requireTestTeamPaymentReversed(t, ctx, team, invoiceId)

		// Stripe bills on until it is canceled there: no seat comes back for nothing, now or with the next month
		refused := team.quote(t, 5)
		if refused.Error == nil {
			t.Fatalf("a seat was offered beside a plan that ended: %+v", refused.Quote)
		}
		connect.AssertEqual(t, refused.Error.Code, TeamSeatsErrorCodeCheckoutRequired)
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		requireTestPaidSeats(t, ctx, team, now, 0, 0)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, now)), 0)
		december := team.end.Add(time.Hour)
		connect.AssertEqual(t, len(model.AdvanceTeamSeatPeriods(ctx, december)), 0)
		requireTestPaidSeats(t, ctx, team, december, 0, 0)

		// an invoice that Stripe took before the cancellation starts the plan again: it was paid
		defer testSetTeamSeatsNow(december)()
		env.setSubscriptionSeats(team.subscriptionId, false, true, 1, team.end, team.end.AddDate(0, 1, 0))
		setTestSeatsInvoice(env, "in_refund_first_december", team.subscriptionId, "paid", "subscription_cycle", false, true, 1, team.end, team.end.AddDate(0, 1, 0))
		for range 2 {
			env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_refund_first_december")
			requireTestPaidSeats(t, ctx, team, december, 4, 40*model.Tib)
			connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, december), 1)
		}
		connect.AssertEqual(t, team.seats(ctx, december).Used, int64(2))

		// and it is the last: the seats stay to its end
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
		connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
		env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
		requireTestPaidSeats(t, ctx, team, december, 4, 40*model.Tib)
		requireTestPaidSeats(t, ctx, team, team.end.AddDate(0, 1, 2), 0, 0)
		requireTestTeamPaymentReversed(t, ctx, team, "in_refund_first_december")
	})
}

// A renewal's payment ends the period it paid for, and the subscription. That of the period before, refunded as late,
// ends neither. The charge names no invoice, as Stripe's newer versions send it.
func TestTeamRenewalRefundEndsItsPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "refund_renewal", false, 0)
		december, january := team.end.AddDate(0, 0, 9), team.end.AddDate(0, 1, 0)
		defer testSetTeamSeatsNow(december)()
		env.setSubscriptionSeats(team.subscriptionId, false, true, 0, team.end, january)
		setTestSeatsInvoice(env, "in_refund_renewal_december", team.subscriptionId, "paid", "subscription_cycle", false, true, 0, team.end, january)
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_refund_renewal_december")
		requireTestPaidSeats(t, ctx, team, december, 3, 30*model.Tib)

		for _, refunded := range []struct {
			invoiceId string
			seats     int64
			endTime   time.Time
			canceled  int
		}{
			{"in_first_refund_renewal", 3, team.end, 0},
			{"in_refund_renewal_december", 0, december, 1},
		} {
			env.setCharge(refunded.invoiceId, 1000, 1000)
			env.unnameChargeInvoice(refunded.invoiceId)
			for _, eventType := range []string{"refund.created", "charge.refunded"} {
				deliverTestTeamRefund(t, env, team, eventType, refunded.invoiceId, "re_"+refunded.invoiceId, 1000)
				requireTestPaidSeats(t, ctx, team, december, refunded.seats, model.ByteCount(refunded.seats)*10*model.Tib)
				requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, refunded.invoiceId, refunded.endTime)
			}
			connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionRefunded, "re_"+refunded.invoiceId), 1)
			connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), refunded.canceled)
		}
		requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, "in_first_refund_renewal", team.end)
	})
}

// A seat bought inside a month: its refund ends that seat and its data alone. It costs nothing more while Stripe bills it,
// so it isn't given back either; once it is removed there it can be bought again, at its price.
func TestTeamAddedSeatRefundEndsThatSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "refund_added", false, 0)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		const invoiceId = "in_refund_added_one"
		connect.AssertEqual(t, buyTestTeamSeats(t, env, team, now, false, 4, invoiceId), int64(500))
		requireTestPaidSeats(t, ctx, team, now, 4, 35*model.Tib)

		env.setCharge(invoiceId, 500, 500)
		for _, eventType := range []string{"charge.refunded", "refund.created"} {
			deliverTestTeamRefund(t, env, team, eventType, invoiceId, "re_refund_added", 500)
			requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeamSeat, invoiceId, now)
		}
		requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, "in_first_refund_added", team.end)
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), 0)
		connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, now), 1)

		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		asked := team.quote(t, 4)
		if asked.Error != nil {
			t.Fatalf("the seats that Stripe bills: %+v", asked.Error)
		}
		connect.AssertEqual(t, []int64{asked.Quote.FromSeats, asked.Quote.FromNextSeats, asked.Quote.AmountNow}, []int64{3, 4, 0})
		if same := team.change(t, asked.Quote); same.Error != nil {
			t.Fatalf("the seats that Stripe bills: %+v", same.Error)
		}
		requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)

		if removed := team.change(t, team.quote(t, 3).Quote); removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)
		connect.AssertEqual(t, buyTestTeamSeats(t, env, team, now, false, 4, "in_refund_added_again"), int64(500))
		requireTestPaidSeats(t, ctx, team, now, 4, 35*model.Tib)
		_, charges, _ := env.seatUpdates(team.subscriptionId)
		connect.AssertEqual(t, charges, []int64{500, 0, 500})
	})
}

// A seat bought inside a year, refunded two months later: the running month keeps the other seats' part of what is
// left, and the months to come are theirs alone.
func TestTeamAddedSeatRefundInsideAYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "refund_year", true, 0)
		const invoiceId = "in_refund_year_added"
		december := team.start.AddDate(0, 1, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, december)), 1)
		cents := buyTestTeamSeats(t, env, team, december, true, 4, invoiceId)

		january := team.start.AddDate(0, 2, 9)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, january)), 1)
		requireTestPaidSeats(t, ctx, team, january, 4, 40*model.Tib)
		testSetTeamDataLeft(ctx, team, team.start.AddDate(0, 2, 0), 35*model.Tib)

		defer testSetTeamSeatsNow(january)()
		env.setCharge(invoiceId, cents, cents)
		for _, eventType := range []string{"charge.refunded", "refund.created"} {
			deliverTestTeamRefund(t, env, team, eventType, invoiceId, "re_refund_year", cents)
			requireTestPaidSeats(t, ctx, team, january, 3, 25*model.Tib)
		}
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, january)), 0)
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		february := team.start.AddDate(0, 3, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, february)), 1)
		requireTestPaidSeats(t, ctx, team, february, 3, 30*model.Tib)
	})
}

// The period's payment goes back while that of a seat bought inside it stands: the subscription is canceled, so that
// Stripe charges no next period, and the seat stays with its data to the end of the period it was paid for. No credit line
// does. The plan can be bought again meanwhile, and a refund of the seat ends it, too.
func TestTeamPeriodRefundKeepsASeatPaidApart(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "refund_period", false, 0)
		bought := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		buyTestTeamSeats(t, env, team, bought, false, 4, "in_refund_period_added")
		now := bought.AddDate(0, 0, 4)
		defer testSetTeamSeatsNow(now)()

		env.setCharge("in_first_refund_period", 1000, 1000)
		env.setCharge("in_refund_period_added", 500, 500)
		for range 2 {
			deliverTestTeamRefund(t, env, team, "charge.refunded", "in_first_refund_period", "re_refund_period", 1000)
			requireTestPaidSeats(t, ctx, team, now, 1, 5*model.Tib)
			connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, now), 0)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, "in_first_refund_period", now)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeamSeat, "in_refund_period_added", team.end)
		}
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		requireTestPaidSeats(t, ctx, team, now, 1, 5*model.Tib)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
		connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
		for range 2 {
			env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
			for _, at := range []time.Time{now, team.end.Add(-time.Minute)} {
				requireTestPaidSeats(t, ctx, team, at, 1, 5*model.Tib)
			}
			requireTestPaidSeats(t, ctx, team, team.end.AddDate(0, 0, 2), 0, 0)
		}
		billing, err := GetNetworkTeamBilling(team.clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(billing.Subscriptions), 1)
		connect.AssertEqual(t, *billing.Subscriptions[0], NetworkTeamSubscription{
			Market: "stripe", Term: "month", Seats: 1, NextSeats: 0, Renews: false, EndTime: team.end, Ended: true, Metered: true,
		})

		deliverTestTeamRefund(t, env, team, "charge.refunded", "in_refund_period_added", "re_refund_period_added", 500)
		requireTestPaidSeats(t, ctx, team, now, 0, 0)
		requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeamSeat, "in_refund_period_added", now)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
		connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
		connect.AssertEqual(t, model.CardPaymentTakenBack(ctx, team.networkId, "in_first_refund_period"), true)
	})
}

// Seats that Stripe sold beside a store's plan are a subscription of their own: a part of the money ends none of them,
// their refund ends them and cancels it, and the store's plan stays.
func TestTeamSeatsAloneRefundCancelsTheirSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := &testPaidSeats{
			subscriptionId: "sub_synthetic_refund_alone",
			start:          time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			end:            time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}
		team.networkId, team.clientSession = newTeamStripeTestNetwork(t, ctx)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		env.setSubscription(team.subscriptionId, team.networkId, true, "active")
		env.setSubscriptionSeats(team.subscriptionId, false, false, 2, team.start, team.end)
		setTestSeatsInvoice(env, "in_refund_alone", team.subscriptionId, "paid", "subscription_create", false, false, 2, team.start, team.end)
		credited, err := model.CreditTeamStorePeriod(ctx, &model.TeamStorePeriod{
			NetworkId: team.networkId, Market: model.SubscriptionMarketGoogle, SubscriptionRef: "play_synthetic_refund_alone",
			TransactionId: "order_synthetic_refund_alone", ProductId: testTeamStoreMonth, SeatCount: 3,
			StartTime: team.start, EndTime: team.end, NetRevenue: model.UsdToNanoCents(20), Renews: true,
		}, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)
		env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_refund_alone")
		requireTestPaidSeats(t, ctx, team, now, 5, 50*model.Tib)

		env.setCharge("in_refund_alone", 2000, 500)
		deliverTestTeamRefund(t, env, team, "charge.refunded", "in_refund_alone", "re_refund_alone_part", 500)
		requireTestPaidSeats(t, ctx, team, now, 5, 50*model.Tib)
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), 0)

		env.setCharge("in_refund_alone", 2000, 2000)
		deliverTestTeamRefund(t, env, team, "charge.refunded", "in_refund_alone", "re_refund_alone", 1500)
		requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
		connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
		env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
		requireTestPaidSeats(t, ctx, team, now, 3, 30*model.Tib)
		billing, err := GetNetworkTeamBilling(team.clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(billing.Subscriptions), 1)
		connect.AssertEqual(t, *billing.Subscriptions[0], NetworkTeamSubscription{
			Market: "google", Term: "month", Seats: 3, NextSeats: 3, Renews: true, EndTime: team.end,
		})
	})
}

// An invoice whose payment went back before its event came is credited nothing, however often it comes, and the Pro
// that the Team was to replace stays.
func TestTeamPaymentRefundedBeforeItsCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := &testPaidSeats{
			subscriptionId: "sub_synthetic_refund_early",
			start:          time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			end:            time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}
		team.networkId, team.clientSession = newTeamStripeTestNetwork(t, ctx)
		now := team.start.Add(time.Hour)
		defer testSetTeamSeatsNow(now)()
		const pro, invoiceId = "sub_synthetic_refund_early_pro", "in_refund_early"
		env.setSubscription(pro, team.networkId, false, "active")
		env.setSubscription(team.subscriptionId, team.networkId, true, "active")
		env.setSubscriptionSeats(team.subscriptionId, false, true, 0, team.start, team.end)
		env.setSubscriptionProCredit(team.subscriptionId, pro)
		setTestSeatsInvoice(env, invoiceId, team.subscriptionId, "paid", "subscription_create", false, true, 0, team.start, team.end)
		env.setCharge(invoiceId, 1000, 1000)

		deliverTestTeamRefund(t, env, team, "refund.created", invoiceId, "re_refund_early", 1000)
		for range 2 {
			env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", invoiceId)
			requireTestPaidSeats(t, ctx, team, now, 0, 0)
		}
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, team.networkId, model.SubscriptionTypeTeam)), 0)
		connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionCreditWithheld, invoiceId), 1)
		connect.AssertEqual(t, env.confirmedCancellations()[pro], 0)
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, team.networkId)), 0)
	})
}

// A chargeback ends the plan when the bank takes the money, once for its two events, and cancels its subscription. Won,
// it gives back the seats, what was left of their data and the time paid for, once, and lets in who waits, whether Stripe
// has taken the cancellation by then or not. The plan doesn't renew, and can be bought again. A refund after that ends it.
func TestTeamChargebackWonBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		for _, c := range []struct {
			name          string
			canceledFirst bool
		}{
			{"canceled_won", true},
			{"won_canceled", false},
		} {
			team := newTestPaidSeats(t, ctx, env, c.name, false, 0)
			invoiceId, disputeId := "in_first_"+c.name, "dp_synthetic_"+c.name
			now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
			restore := testSetTeamSeatsNow(now)
			testSetTeamDataLeft(ctx, team, team.start, 18*model.Tib)

			env.setCharge(invoiceId, 1000, 0)
			env.unnameChargeInvoice(invoiceId)
			env.setDispute(invoiceId, disputeId, "needs_response")
			for _, eventType := range []string{"charge.dispute.created", "charge.dispute.funds_withdrawn"} {
				deliverTestTeamDispute(t, env, team, eventType, disputeId)
				requireTestPaidSeats(t, ctx, team, now, 0, 0)
				requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, now)
				connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, now), 0)
			}
			connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionDisputed, disputeId), 1)
			connect.AssertEqual(t, model.CardPaymentTakenBack(ctx, team.networkId, invoiceId), true)
			waitingId, _ := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 0)
			testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now)

			cancel := func() {
				t.Helper()
				env.stateLock.Lock()
				env.rejectNextCancellation = true
				env.stateLock.Unlock()
				if err := refundCancelTestRun(t, ctx, team.networkId); err == nil {
					t.Fatalf("a refused cancellation was taken for done")
				}
				connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
				env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
			}
			if c.canceledFirst {
				cancel()
			}
			restore()

			won := now.AddDate(0, 0, 4)
			restore = testSetTeamSeatsNow(won)
			restoreCheckout := testSetTeamCheckoutNow(won)
			env.setDispute(invoiceId, disputeId, "won")
			deliverTestTeamDispute(t, env, team, "charge.dispute.closed", disputeId)
			// ended is whether Stripe has ended the subscription, from when on it sells the plan again
			requireWon := func(ended bool) {
				t.Helper()
				requireTestPaidSeats(t, ctx, team, won, 3, 18*model.Tib)
				requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, team.end)
				// transfer past the pool would be billed later
				connect.AssertEqual(t, testTeamCreditLineCount(t, ctx, team, won), 0)
				billing, err := GetNetworkTeamBilling(team.clientSession)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, len(billing.Subscriptions), 1)
				connect.AssertEqual(t, *billing.Subscriptions[0], NetworkTeamSubscription{
					Market: "stripe", Term: "month", Seats: 3, NextSeats: 0, Renews: false, EndTime: team.end, Ended: ended, Metered: true,
				})
				connect.AssertEqual(t, billing.hasFirstSeats(), !ended)
				connect.AssertEqual(t, billing.Offer != nil && 0 < len(billing.Offer.Web), true)
			}
			requireWon(c.canceledFirst)
			connect.AssertEqual(t, testTeamMemberPending(ctx, waitingId), false)
			connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionDisputeWon, disputeId), 1)
			if !c.canceledFirst {
				env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
				requireWon(false)
				cancel()
				requireWon(true)
			}
			connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
			connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionSubscriptionCanceled, team.subscriptionId), 1)
			// it ends with the paid time because we canceled it, which nobody of the Team chose
			requireTestTeamPaymentReversed(t, ctx, team, invoiceId)
			again, err := TeamCheckout(&TeamCheckoutArgs{}, team.clientSession)
			if err != nil || again.Error != nil || again.SessionId == "" {
				t.Fatalf("the plan can't be bought again: %+v %v", again, err)
			}
			// Stripe's late word of the dispute's start takes nothing again
			env.setDispute(invoiceId, disputeId, "needs_response")
			deliverTestTeamDispute(t, env, team, "charge.dispute.funds_withdrawn", disputeId)
			requireWon(true)

			env.setCharge(invoiceId, 1000, 1000)
			env.unnameChargeInvoice(invoiceId)
			deliverTestTeamRefund(t, env, team, "refund.created", invoiceId, "re_after_"+c.name, 1000)
			requireTestPaidSeats(t, ctx, team, won, 0, 0)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, won)
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
			connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
			restoreCheckout()
			restore()
		}
	})
}

// A lost chargeback gives nothing back, and one won after the time it paid for doesn't either.
func TestTeamChargebackLostOrWonTooLate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		for _, c := range []struct {
			name   string
			status string
			closed time.Time
			events int
		}{
			{"lost", "lost", now.AddDate(0, 0, 4), 0},
			{"won_late", "won", now.AddDate(0, 0, 19), 1},
		} {
			team := newTestPaidSeats(t, ctx, env, c.name, false, 0)
			invoiceId, disputeId := "in_first_"+c.name, "dp_synthetic_"+c.name
			restore := testSetTeamSeatsNow(now)
			env.setCharge(invoiceId, 1000, 0)
			env.setDispute(invoiceId, disputeId, "needs_response")
			deliverTestTeamDispute(t, env, team, "charge.dispute.created", disputeId)
			restore()
			restore = testSetTeamSeatsNow(c.closed)
			env.setDispute(invoiceId, disputeId, c.status)
			deliverTestTeamDispute(t, env, team, "charge.dispute.closed", disputeId)
			restore()
			requireTestPaidSeats(t, ctx, team, c.closed, 0, 0)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, now)
			connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionDisputeWon, disputeId), c.events)
		}
	})
}

// A year's chargeback won in another month, its subscription ended by then: nothing was granted between, the month that
// runs has the seats' whole data, and the rest of the paid year is granted as before.
func TestTeamYearChargebackWonInAnotherMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "won_year", true, 0)
		const invoiceId, disputeId = "in_first_won_year", "dp_synthetic_won_year"
		disputed := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		restore := testSetTeamSeatsNow(disputed)
		env.setCharge(invoiceId, 8000, 0)
		env.setDispute(invoiceId, disputeId, "needs_response")
		deliverTestTeamDispute(t, env, team, "charge.dispute.created", disputeId)
		restore()

		december := team.start.AddDate(0, 1, 2)
		restore = testSetTeamSeatsNow(december)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, december)), 0)
		env.setSubscriptionStatus(team.subscriptionId, "canceled")
		env.deliverSubscriptionDeleted(t, team.clientSession, team.subscriptionId)
		requireTestPaidSeats(t, ctx, team, december, 0, 0)
		restore()

		won := team.start.AddDate(0, 2, 9)
		defer testSetTeamSeatsNow(won)()
		env.setDispute(invoiceId, disputeId, "won")
		deliverTestTeamDispute(t, env, team, "charge.dispute.closed", disputeId)
		requireTestPaidSeats(t, ctx, team, won, 3, 30*model.Tib)
		requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceId, team.end)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, won)), 0)
		february := team.start.AddDate(0, 3, 2)
		connect.AssertEqual(t, len(model.GrantDueTeamSeatMonths(ctx, february)), 1)
		requireTestPaidSeats(t, ctx, team, february, 3, 30*model.Tib)
		// it renews no more
		after := team.end.AddDate(0, 0, 2)
		connect.AssertEqual(t, len(model.AdvanceTeamSeatPeriods(ctx, after)), 0)
		requireTestPaidSeats(t, ctx, team, after, 0, 0)
	})
}

// The plan's payment and that of a seat bought inside it are both charged back, and won in either order: each gives back
// its own seats and data, and neither those of the other.
func TestTeamTwoChargebacksWonInEitherOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		for _, c := range []struct {
			name  string
			order []int
			seats int64
			data  model.ByteCount
		}{
			{"won_period_first", []int{0, 1}, 3, 30 * model.Tib},
			{"won_seat_first", []int{1, 0}, 1, 5 * model.Tib},
		} {
			team := newTestPaidSeats(t, ctx, env, c.name, false, 0)
			invoiceIds := []string{"in_first_" + c.name, "in_added_" + c.name}
			buyTestTeamSeats(t, env, team, now, false, 4, invoiceIds[1])
			for i, cents := range []int64{1000, 500} {
				env.setCharge(invoiceIds[i], cents, 0)
				env.setDispute(invoiceIds[i], "dp_"+invoiceIds[i], "needs_response")
				deliverTestTeamDispute(t, env, team, "charge.dispute.created", "dp_"+invoiceIds[i])
			}
			requireTestPaidSeats(t, ctx, team, now, 0, 0)

			won := func(i int) {
				t.Helper()
				env.setDispute(invoiceIds[i], "dp_"+invoiceIds[i], "won")
				deliverTestTeamDispute(t, env, team, "charge.dispute.closed", "dp_"+invoiceIds[i])
			}
			won(c.order[0])
			requireTestPaidSeats(t, ctx, team, now, c.seats, c.data)
			env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
			requireTestPaidSeats(t, ctx, team, now, c.seats, c.data)
			won(c.order[1])
			requireTestPaidSeats(t, ctx, team, now, 4, 35*model.Tib)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeam, invoiceIds[0], team.end)
			requireTestPaymentEnd(t, ctx, team, model.SubscriptionTypeTeamSeat, invoiceIds[1], team.end)
		}
	})
}

// A Team whose period runs now, by this process's own clock, as the reconciliation reads it.
func newTestRunningPaidSeats(t testing.TB, ctx context.Context, env *teamStripeTestEnv, name string) *testPaidSeats {
	t.Helper()
	now := server.NowUtc()
	team := &testPaidSeats{subscriptionId: "sub_synthetic_running_" + name}
	team.networkId, team.clientSession = newTeamStripeTestNetwork(t, ctx)
	team.start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	team.end = testTeamMonthAfter(team.start)
	env.setSubscription(team.subscriptionId, team.networkId, true, "active")
	env.setSubscriptionSeats(team.subscriptionId, false, true, 0, team.start, team.end)
	setTestSeatsInvoice(env, "in_running_"+name, team.subscriptionId, "paid", "subscription_create", false, true, 0, team.start, team.end)
	env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", "in_running_"+name)
	requireTestPaidSeats(t, ctx, team, server.NowUtc(), 3, 30*model.Tib)
	return team
}

// One real run of the reconciliation, of Stripe alone.
func runTestTeamReconciliation(t testing.TB, ctx context.Context) {
	t.Helper()
	result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}})
	if err != nil || result == nil {
		t.Fatalf("the reconciliation: %+v %v", result, err)
	}
}

// A refund and a chargeback whose events never came: the reconciliation ends what they paid for, once, also when the
// refund's event comes after it, and gives back what the chargeback took once it finds it won.
func TestTeamPaymentReversalsFoundByTheReconciliation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		refunded := newTestRunningPaidSeats(t, ctx, env, "refunded")
		disputed := newTestRunningPaidSeats(t, ctx, env, "disputed")
		const refundedInvoiceId, disputedInvoiceId = "in_running_refunded", "in_running_disputed"
		const refundId, disputeId = "re_running", "dp_running"
		defer disableAllReconcileStores(t)()
		stripeReconcileHasCredentials = func() bool { return true }

		env.setCharge(refundedInvoiceId, 1000, 1000)
		env.addRefund(refundedInvoiceId, refundId, 1000)
		env.setCharge(disputedInvoiceId, 1000, 0)
		env.unnameChargeInvoice(disputedInvoiceId)
		env.setDispute(disputedInvoiceId, disputeId, "needs_response")
		// both invoices still read as paid at Stripe
		env.stateLock.Lock()
		env.listedPaidInvoiceIds = []string{refundedInvoiceId, disputedInvoiceId}
		env.stateLock.Unlock()
		for range 2 {
			runTestTeamReconciliation(t, ctx)
			for _, team := range []*testPaidSeats{refunded, disputed} {
				requireTestPaidSeats(t, ctx, team, server.NowUtc(), 0, 0)
			}
		}
		for _, eventType := range []string{"charge.refunded", "refund.created"} {
			deliverTestTeamRefund(t, env, refunded, eventType, refundedInvoiceId, refundId, 1000)
		}
		connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionRefunded, refundId), 1)
		connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionDisputed, disputeId), 1)
		for _, team := range []*testPaidSeats{refunded, disputed} {
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, team.networkId), nil)
			connect.AssertEqual(t, env.confirmedCancellations()[team.subscriptionId], 1)
		}

		env.setDispute(disputedInvoiceId, disputeId, "won")
		for range 2 {
			runTestTeamReconciliation(t, ctx)
			requireTestPaidSeats(t, ctx, disputed, server.NowUtc(), 3, 30*model.Tib)
			requireTestPaidSeats(t, ctx, refunded, server.NowUtc(), 0, 0)
		}
		requireTestPaymentEnd(t, ctx, disputed, model.SubscriptionTypeTeam, disputedInvoiceId, disputed.end)
		connect.AssertEqual(t, testCountStripeEvents(t, ctx, model.PaymentReconcileActionDisputeWon, disputeId), 1)
	})
}

// A plan that is cancelled, filled up and renewed at Stripe after all has no more people than seats: the seat removed
// before the cancellation takes nobody, and no fewer can be left than people hold.
func TestTeamCancelledPlanRenewedHasSeatsForAll(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		team := newTestPaidSeats(t, ctx, env, "renewed_after_all", false, 2)
		now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
		defer testSetTeamSeatsNow(now)()
		cancel := func(cancelled bool) {
			t.Helper()
			env.stateLock.Lock()
			env.subscriptions[team.subscriptionId]["cancel_at_period_end"] = cancelled
			env.stateLock.Unlock()
			env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		}
		if removed := team.change(t, team.quote(t, 4).Quote); removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}
		cancel(true)
		for i := range 4 {
			testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, i)
		}
		waitingId, _ := testAddTeamMember(t, ctx, team.networkId, model.NetworkMemberRoleMember, 4)
		testSetTeamMemberWaiting(ctx, team.networkId, waitingId, now)
		requireSeats := func(want model.TeamSeats) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, len(model.AdmitWaitingTeamMembersInTx(ctx, tx, team.networkId, now)), 0)
			})
			connect.AssertEqual(t, *team.seats(ctx, now), want)
		}
		requireSeats(model.TeamSeats{Paid: 5, Leaving: 1, Used: 4, Waiting: 1})
		few := team.quote(t, 3)
		if few.Error == nil {
			t.Fatalf("fewer seats than people in a plan that ends: %+v", few.Quote)
		}
		connect.AssertEqual(t, few.Error.Code, TeamSeatsErrorCodeInUse)
		connect.AssertEqual(t, few.Error.MinSeats, int64(4))
		connect.AssertEqual(t, team.quote(t, 4).Quote.FromNextSeats, int64(0))

		cancel(false)
		requireSeats(model.TeamSeats{Paid: 5, Leaving: 1, Used: 4, Waiting: 1})
		connect.AssertEqual(t, team.quote(t, 4).Quote.FromNextSeats, int64(4))
		december := team.end.Add(time.Hour)
		connect.AssertEqual(t, len(model.AdvanceTeamSeatPeriods(ctx, december)), 1)
		connect.AssertEqual(t, *team.seats(ctx, december), model.TeamSeats{Paid: 4, Used: 4, Waiting: 1})
	})
}

// ----- the compute credit that a Team's invoice billed -----

// A Team whose invoice of the fake market billed its seats and one block of compute credit, credited here and paid by
// the charge chargeId.
type testTeamComputeInvoice struct {
	*testPaidSeats
	market    *testComputePaygoMarket
	invoiceId string
	intentId  string
}

func newTestTeamComputeInvoice(t testing.TB, env *teamStripeTestEnv, chargeId string) *testTeamComputeInvoice {
	t.Helper()
	market := newTestComputePaygoMarket(t, 3, 0, computetest.FakeStripeCardSucceeds)
	market.step()
	market.clock.Advance(market.account.PeriodEnd().Sub(market.clock.Now()))
	if _, err := market.account.Renew(); err != nil {
		t.Fatal(err)
	}
	market.deliver("invoice.paid", false)
	if bound, paid := market.blocks(); bound != 1 || paid != 1 || market.balance() != market.settings.PaygoBlockNanoUsd {
		t.Fatalf("%d blocks bound and %d paid, the balance %d", bound, paid, market.balance())
	}
	previousProcess := computeStripeProcess
	computeStripeProcess = func() *ComputeServerStripe { return market.instance }
	t.Cleanup(func() { computeStripeProcess = previousProcess })

	self := &testTeamComputeInvoice{market: market, invoiceId: market.account.Invoices()[0].Id}
	client, err := market.instance.client()
	if err == nil {
		self.intentId, err = market.instance.invoiceIntent(market.ctx, client, self.invoiceId)
	}
	if err != nil || self.intentId == "" {
		t.Fatalf("the invoice's payment: %q %v", self.intentId, err)
	}
	now := server.NowUtc()
	_, clientSession := newTeamStripeTestNetwork(t, market.ctx)
	team := &testPaidSeats{networkId: market.networkId, clientSession: clientSession, subscriptionId: market.account.Subscription()}
	team.start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	team.end = testTeamMonthAfter(team.start)
	server.Tx(market.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(market.ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, team.networkId))
	})
	env.setSubscription(team.subscriptionId, team.networkId, true, "active")
	env.setSubscriptionSeats(team.subscriptionId, false, true, 0, team.start, team.end)
	setTestSeatsInvoice(env, self.invoiceId, team.subscriptionId, "paid", "subscription_cycle", false, true, 0, team.start, team.end)
	env.deliverInvoiceEvent(t, team.clientSession, "invoice.paid", self.invoiceId)
	env.stateLock.Lock()
	env.charges[chargeId] = map[string]any{
		"id": chargeId, "object": "charge", "invoice": self.invoiceId, "payment_intent": self.intentId, "amount": 1500, "amount_refunded": 1500, "captured": true,
	}
	env.stateLock.Unlock()
	self.testPaidSeats = team
	requireTestPaidSeats(t, market.ctx, team, server.NowUtc(), 3, 30*model.Tib)
	return self
}

// Requires that the seats and the credit are gone, so that compute is suspended until there is credit again
// (DESIGN-COMPUTE 9.9), and whether it waits for a person's review too, as it does after a chargeback.
func (self *testTeamComputeInvoice) requireEnded(t testing.TB, review bool) {
	t.Helper()
	requireTestPaidSeats(t, self.market.ctx, self.testPaidSeats, server.NowUtc(), 0, 0)
	connect.AssertEqual(t, self.market.balance(), int64(0))
	state, err := sidecarcontroller.ComputeAccountStateOf(self.market.instance.deps.Env(), self.market.ctx, self.networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, state, sidecarmodel.ComputeAccountStateSuspended)
	suspended, err := sidecarcontroller.ComputeChargebackSuspended(self.market.instance.deps.Env(), self.market.ctx, self.networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, suspended, review)
}

// The refund of an invoice that billed seats and compute credit ends both, by refund.created alone, twice, and with the
// reconciliation after it.
func TestTeamRefundReversesItsComputeCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		const chargeId, refundId = "ch_compute_refund", "re_compute_refund"
		team := newTestTeamComputeInvoice(t, env, chargeId)
		refund := map[string]any{"id": refundId, "object": "refund", "charge": chargeId, "payment_intent": team.intentId, "amount": 1500, "status": "succeeded"}
		for range 2 {
			deliverTestTeamReversal(t, team.testPaidSeats, "refund.created", refund)
			team.requireEnded(t, false)
		}
		env.stateLock.Lock()
		env.refunds = append(env.refunds, refund)
		env.stateLock.Unlock()
		defer disableAllReconcileStores(t)()
		stripeReconcileHasCredentials = func() bool { return true }
		runTestTeamReconciliation(t, team.market.ctx)
		team.requireEnded(t, false)
		connect.AssertEqual(t, testCountStripeEvents(t, team.market.ctx, model.PaymentReconcileActionRefunded, refundId), 1)
	})
}

// A Team refunded so isn't suspended for a review: compute credit it gets later can be used at once.
func TestTeamRefundLeavesLaterComputeCreditUsable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		const chargeId = "ch_compute_refund_later"
		team := newTestTeamComputeInvoice(t, env, chargeId)
		deliverTestTeamReversal(t, team.testPaidSeats, "refund.created", map[string]any{
			"id": "re_compute_refund_later", "object": "refund", "charge": chargeId, "payment_intent": team.intentId, "amount": 1500, "status": "succeeded",
		})
		team.requireEnded(t, false)
		market := team.market
		computeEnv := market.instance.deps.Env()
		suspended, err := sidecarcontroller.ComputeChargebackSuspended(computeEnv, market.ctx, team.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, suspended, false)
		credited, err := sidecarcontroller.ComputeCreditLot(computeEnv, market.ctx, market.instance.deps.Ledger, &sidecarcontroller.ComputeCreditRequest{
			NetworkId: team.networkId, Kind: sidecarmodel.ComputeLotKindPurchase, Market: sidecarmodel.ComputeMarketStripe,
			MarketRef: "pi_compute_refund_later", AmountNanoUsd: 25 * sidecarmodel.ComputeCreditNanoUsd,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited.Credited, true)
		connect.AssertEqual(t, market.balance(), 25*sidecarmodel.ComputeCreditNanoUsd)
		state, err := sidecarcontroller.ComputeAccountStateOf(computeEnv, market.ctx, team.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, state, sidecarmodel.ComputeAccountStateActive)
	})
}

// The same refund with no event at all: the reconciliation ends the seats and the credit once its run is over.
func TestTeamComputeCreditRefundFoundByTheReconciliation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		const chargeId, refundId = "ch_compute_found", "re_compute_found"
		team := newTestTeamComputeInvoice(t, env, chargeId)
		env.stateLock.Lock()
		env.refunds = append(env.refunds, map[string]any{"id": refundId, "object": "refund", "charge": chargeId, "amount": 1500, "status": "succeeded"})
		env.stateLock.Unlock()
		defer disableAllReconcileStores(t)()
		stripeReconcileHasCredentials = func() bool { return true }
		for range 2 {
			runTestTeamReconciliation(t, team.market.ctx)
			team.requireEnded(t, false)
		}
		connect.AssertEqual(t, testCountStripeEvents(t, team.market.ctx, model.PaymentReconcileActionRefunded, refundId), 1)
	})
}

// A chargeback of such an invoice suspends compute too. Won, it gives the seats back at once and the credit only after a
// person's review, which the alarm asks for once.
func TestTeamChargebackOfComputeCreditWonBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		const chargeId = "ch_compute_dispute"
		team := newTestTeamComputeInvoice(t, env, chargeId)
		market := team.market
		disputeId, err := market.stripe.Dispute(team.intentId, "fraudulent")
		if err != nil {
			t.Fatal(err)
		}
		deliver := func(eventType string) {
			t.Helper()
			notice := market.stripe.Events().Last(eventType)
			if notice == nil {
				t.Fatalf("the market made no %s", eventType)
			}
			event := &StripeWebhookArgs{}
			if err := json.Unmarshal(notice.Body, event); err != nil {
				t.Fatal(err)
			}
			dispute := map[string]any{}
			if err := json.Unmarshal(event.Data.Object, &dispute); err != nil {
				t.Fatal(err)
			}
			// the market's own charge, as this server's Stripe reads it
			env.stateLock.Lock()
			charge := maps.Clone(env.charges[chargeId])
			charge["id"], charge["amount_refunded"] = dispute["charge"], 0
			env.charges[dispute["charge"].(string)] = charge
			env.stateLock.Unlock()
			for range 2 {
				deliverTestTeamReversal(t, team.testPaidSeats, eventType, dispute)
			}
		}
		for _, eventType := range []string{"charge.dispute.created", "charge.dispute.funds_withdrawn"} {
			deliver(eventType)
			team.requireEnded(t, true)
		}

		metrics, err := market.instance.deps.Env().Metrics()
		if err != nil {
			t.Fatal(err)
		}
		alarms := func() float64 {
			return metrics.(*sidecartest.FakeMetrics).Value("urnetwork_compute_alarms_total", ComputeAlarmPurchaseDisputeWon)
		}
		connect.AssertEqual(t, alarms(), float64(0))
		if err := market.stripe.CloseDispute(disputeId, true); err != nil {
			t.Fatal(err)
		}
		deliver("charge.dispute.closed")
		requireTestPaidSeats(t, market.ctx, team.testPaidSeats, server.NowUtc(), 3, 30*model.Tib)
		connect.AssertEqual(t, market.balance(), int64(0))
		connect.AssertEqual(t, alarms(), float64(1))
	})
}
