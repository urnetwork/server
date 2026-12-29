package controller

// A card plan that renews over days the network has already: days given back
// (days_given_back_db_test.go) or a gift year. Against the test database and a
// synthetic Stripe.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Days beside a card plan that renews twice, each time for 30 days, from today on.
type cardRenewalOverlapTestCase struct {
	name string
	// adds the days beside the card plan
	add func(networkId server.Id, at func(days int) time.Time)
	// each renewal's revenue
	revenue model.NanoCents
	// the days the network has paid for end so many days from today after the first
	// renewal, and after the second
	ends []int
}

// cardRenewalOverlapTestRun credits a card month that ends today, adds each case's
// days, and renews the month twice, each renewal reported twice.
func cardRenewalOverlapTestRun(t testing.TB, ctx context.Context, cases []cardRenewalOverlapTestCase) {
	t.Helper()
	now := server.NowUtc().Truncate(time.Second)
	at := func(days int) time.Time { return now.Add(time.Duration(days) * runningPlanTestDay) }
	for _, entry := range cases {
		networkId := secondSubscriptionTestNetwork(t, ctx)
		credited, err := secondSubscriptionTestCredit(ctx, networkId, "in_first_"+networkId.String(), stripeInvoiceBillingReasonSubscriptionCreate, at(-30), at(0), model.UsdToNanoCents(5))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		entry.add(networkId, at)

		for i, end := range entry.ends {
			invoiceId := "in_renewal_" + server.NewId().String()
			start, paidEnd := at(30*i), at(30*(i+1))
			for _, first := range []bool{true, false} {
				credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeBillingReasonSubscriptionCycle, start, paidEnd, entry.revenue)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, credited, first)
				requirePaidUntil(t, ctx, entry.name, networkId, at(end))
			}
			// the renewal itself is where Stripe bills it
			paidAheadTestTerm(t, ctx, networkId, invoiceId, start, paidEnd)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	}
}

// A card plan renews where its period before ended, over the days that wait there:
// each renewal adds the days it covered of them after everything the network has
// paid for, once however often Stripe reports it. An invoice of nothing adds
// nothing, and neither does a renewal over a free gift. Before, the days under a
// renewal were lost.
func TestCardRenewalOverDaysGivenBackAddsThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		paid := model.UsdToNanoCents(5)
		givenBack := func(from int, to int) func(networkId server.Id, at func(days int) time.Time) {
			return func(networkId server.Id, at func(days int) time.Time) {
				daysGivenBackTestAdd(t, ctx, networkId, at(from), at(to))
			}
		}
		cardRenewalOverlapTestRun(t, ctx, []cardRenewalOverlapTestCase{
			{"days given back", givenBack(0, 90), paid, []int{120, 150}},
			{"days given back that start on the way", givenBack(10, 100), paid, []int{120, 150}},
			{"days given back, for invoices of nothing", givenBack(0, 90), 0, []int{90, 90}},
			{"a free gift", func(networkId server.Id, at func(days int) time.Time) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketManual, at(0), at(90), SubscriptionGracePeriod, 0)
			}, paid, []int{30, 60}},
			{"nothing", func(networkId server.Id, at func(days int) time.Time) {}, paid, []int{30, 60}},
		})
	})
}

// A gift year beside a card plan that renews keeps its days: each renewal adds the
// ones it covered after the year, whether the year waited or was in use. Before, the
// card plan used the year up unseen.
func TestCardRenewalOverAGiftYearAddsItsDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		paid := model.UsdToNanoCents(5)
		gift := func(from int, to int) func(networkId server.Id, at func(days int) time.Time) {
			return func(networkId server.Id, at func(days int) time.Time) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketGift, at(from), at(to), 0, 0)
			}
		}
		cardRenewalOverlapTestRun(t, ctx, []cardRenewalOverlapTestCase{
			{"a gift year that starts now", gift(0, 365), paid, []int{395, 425}},
			{"a gift year in use", gift(-200, 165), paid, []int{195, 225}},
			{"a gift year that waits for the card's grace", gift(30, 395), paid, []int{395, 425}},
		})
	})
}

// cardRenewalOverlapTestFixture is a card period that renewed from `start` to
// `paidEnd` over 90 days given back from `start`, with its charge, as Stripe's API
// reads them.
func cardRenewalOverlapTestFixture(t testing.TB, ctx context.Context, env *stripeRefundTestEnv, name string, start time.Time, paidEnd time.Time) *stripeDisputeWonFixture {
	t.Helper()
	givenEnd := start.Add(90 * runningPlanTestDay)
	fixture := stripeDisputeTestFixture(t, ctx, env, name, stripeBillingReasonSubscriptionCycle, start, paidEnd, func(networkId server.Id) {
		daysGivenBackTestAdd(t, ctx, networkId, start, givenEnd)
	})
	requirePaidUntil(t, ctx, name+" credited", fixture.networkId, givenEnd.Add(paidEnd.Sub(start)))
	return fixture
}

// stripeDisputeTestFixture is a card period from `start` to `paidEnd`, with its charge,
// as Stripe's API reads them, credited to a new network after `add` added what the
// network has beside it.
func stripeDisputeTestFixture(
	t testing.TB,
	ctx context.Context,
	env *stripeRefundTestEnv,
	name string,
	billingReason string,
	start time.Time,
	paidEnd time.Time,
	add func(networkId server.Id),
) *stripeDisputeWonFixture {
	t.Helper()
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	fixture := &stripeDisputeWonFixture{
		ctx:       ctx,
		env:       env,
		networkId: networkId,
		invoiceId: "in_" + name,
		chargeId:  "ch_" + name,
		disputeId: "du_" + name,
		startTime: start,
		periodEnd: paidEnd,
	}
	add(networkId)
	credited, err := secondSubscriptionTestCredit(ctx, networkId, fixture.invoiceId, billingReason, start, paidEnd, model.UsdToNanoCents(28))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
	env.charges[fixture.chargeId] = map[string]any{
		"id":              fixture.chargeId,
		"invoice":         fixture.invoiceId,
		"amount":          4000,
		"amount_refunded": 0,
	}
	fixture.setSubscriptionStatus("active")
	return fixture
}

// The periods a refund or a dispute finds: one that runs, one that is over in its
// grace, and one whose grace is over too.
var cardRenewalOverlapTestPeriods = []struct {
	name  string
	start int
}{
	{"running", -1},
	{"ingrace", -35},
	{"over", -65},
}

// A refunded renewal's added days go again with it, once however often the refund
// is reported, for a period that is over too; the days given back before stay. A
// partial refund takes nothing, and neither does one whose period a goodwill marker
// keeps.
func TestCardRenewalRefundTakesItsAddedDaysBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		for _, period := range cardRenewalOverlapTestPeriods {
			start := now.Add(time.Duration(period.start) * runningPlanTestDay)
			name := "cardoverlaprefund" + period.name
			fixture := cardRenewalOverlapTestFixture(t, ctx, env, name, start, start.Add(30*runningPlanTestDay))
			givenEnd := start.Add(90 * runningPlanTestDay)
			for _, refund := range []struct {
				id     string
				amount int
				total  int
				end    time.Time
			}{
				{"re_part_" + name, 1000, 1000, givenEnd.Add(30 * runningPlanTestDay)},
				{"re_rest_" + name, 3000, 4000, givenEnd},
				{"re_rest_" + name, 3000, 4000, givenEnd},
			} {
				_, err := StripeWebhook(stripeWebhookEvent(t, "charge.refunded", map[string]any{
					"id":              fixture.chargeId,
					"invoice":         fixture.invoiceId,
					"amount":          4000,
					"amount_refunded": refund.total,
					"refunds": map[string]any{
						"data": []map[string]any{{"id": refund.id, "charge": fixture.chargeId, "amount": refund.amount}},
					},
				}), reconcileTestSession(t, ctx))
				connect.AssertEqual(t, err, nil)
				requirePaidUntil(t, ctx, name+" "+refund.id, fixture.networkId, refund.end)
			}
			connect.AssertEqual(t, activeRenewalCount(t, ctx, fixture.networkId, model.SubscriptionMarketStripe), 0)

			kept := cardRenewalOverlapTestFixture(t, ctx, env, name+"kept", start, start.Add(30*runningPlanTestDay))
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(model.AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &model.PaymentGoodwill{
					Store:         model.SubscriptionMarketStripe,
					NetworkId:     kept.networkId,
					TransactionId: kept.invoiceId,
					Until:         now.Add(60 * runningPlanTestDay),
					Reason:        "synthetic goodwill",
				}))
			})
			_, err := StripeWebhook(stripeWebhookEvent(t, "charge.refunded", map[string]any{
				"id":              kept.chargeId,
				"invoice":         kept.invoiceId,
				"amount":          4000,
				"amount_refunded": 4000,
				"refunds": map[string]any{
					"data": []map[string]any{{"id": "re_kept_" + name, "charge": kept.chargeId, "amount": 4000}},
				},
			}), reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			requirePaidUntil(t, ctx, name+" kept", kept.networkId, givenEnd.Add(30*runningPlanTestDay))
		}
	})
}

// A dispute takes a renewal's added days, and a won one gives them again, once, for
// a period that is over too, also when the customer cancelled since. A lost one gives
// nothing, and neither does a won one whose period runs without its subscription: that
// period doesn't come back.
func TestCardRenewalDisputeMovesItsAddedDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		for _, period := range cardRenewalOverlapTestPeriods {
			start := now.Add(time.Duration(period.start) * runningPlanTestDay)
			givenEnd := start.Add(90 * runningPlanTestDay)
			added := givenEnd.Add(30 * runningPlanTestDay)
			addedAfterCancel := added
			if period.name == "running" {
				addedAfterCancel = givenEnd
			}
			for _, outcome := range []struct {
				status       string
				subscription string
				end          time.Time
				wonEvents    int
			}{
				{"lost", "active", givenEnd, 0},
				{stripeDisputeStatusWon, "active", added, 1},
				{stripeDisputeStatusWon, "canceled", addedAfterCancel, 1},
			} {
				name := "cardoverlapdispute" + period.name + outcome.status + outcome.subscription
				fixture := cardRenewalOverlapTestFixture(t, ctx, env, name, start, start.Add(30*runningPlanTestDay))
				for range 2 {
					fixture.deliver(t, "charge.dispute.created", "needs_response")
					requirePaidUntil(t, ctx, name+" disputed", fixture.networkId, givenEnd)
				}
				fixture.setSubscriptionStatus(outcome.subscription)
				for range 2 {
					fixture.deliver(t, "charge.dispute.closed", outcome.status)
					requirePaidUntil(t, ctx, name+" closed", fixture.networkId, outcome.end)
				}
				connect.AssertEqual(t, fixture.wonEvents(t), outcome.wonEvents)
			}
		}
	})
}

// A month that renewed over days given back becomes a year on its tenth day. The
// year's price is less by the month's unused days, so of the days the month added,
// only those it used stay: the year starts after them, as the preview says. All of
// them would be the unused days twice, and none the used ones lost. Days given back
// later, behind the month's, move up with it, in the preview too.
func TestPlanChangeKeepsTheUsedDaysOfARenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		at := func(days int) time.Time { return now.Add(time.Duration(days) * runningPlanTestDay) }

		for _, later := range []int{0, 30} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "changeoverlap"+server.NewId().String())
			subId, _ := fake.sellMonth(t, clientSession, at(-40), at(-10), nil)
			daysGivenBackTestAdd(t, ctx, networkId, at(-10), at(80))
			fake.setField(subId, "items", map[string]any{"data": []map[string]any{{
				"id":                   "si_synthetic",
				"current_period_start": at(-10).Unix(),
				"current_period_end":   at(20).Unix(),
				"price":                map[string]any{"id": "price_monthly", "product": "prod_pro", "unit_amount": int64(500), "currency": "usd", "recurring": map[string]any{"interval": "month"}},
			}}})
			_, err := stripeHandleInvoicePaid(fake.bill("in_renewal_"+networkId.String(), subId, stripeBillingReasonSubscriptionCycle, 500, at(-10), at(20)), clientSession)
			connect.AssertEqual(t, err, nil)
			requirePaidUntil(t, ctx, "the renewal", networkId, at(110))
			if 0 < later {
				daysGivenBackTestAdd(t, ctx, networkId, at(110), at(110+later))
			}

			preview := planChangeTestPreview(t, clientSession)
			connect.AssertEqual(t, preview.Error, (*StripePlanChangeError)(nil))
			connect.AssertEqual(t, *preview.AmountDue, planChangeTestUsd(4000-333))
			used := preview.ProrationTime.Sub(at(-10))
			addedEnd := at(80).Add(used)
			start := addedEnd.Add(time.Duration(later) * runningPlanTestDay)
			connect.AssertEqual(t, preview.EndTime.Equal(start.Add(365*runningPlanTestDay)), true)
			connect.AssertEqual(t, planChangeTestConfirm(t, clientSession, preview).Status, StripePlanChangeStatusChanged)
			paidAheadTestTerm(t, ctx, networkId, fmt.Sprintf("in_change_%d_%s", fake.count, subId), start, start.Add(365*runningPlanTestDay))
			requirePaidUntil(t, ctx, "the year", networkId, start.Add(365*runningPlanTestDay))
			windows := makeGoodSlideTestManualWindows(ctx, networkId)
			if len(windows) < 2 || !windows[1][0].Equal(at(80)) || !windows[1][1].Equal(addedEnd) {
				t.Fatalf("the days added are %v, want %s to %s", windows, at(80), addedEnd)
			}
			if 0 < later && (len(windows) != 3 || !windows[2][0].Equal(addedEnd) || !windows[2][1].Equal(start)) {
				t.Fatalf("the days given back later are %v, want %s to %s", windows, addedEnd, start)
			}
		}
	})
}
