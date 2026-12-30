//go:build sidecar_pending

package model

// The Pro days that a Team's period covers come after it (team_pro_days_model.go).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

const testingDay = 24 * time.Hour

// Adds a paid Pro period without grace.
func testingAddPaidPro(ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string, startTime time.Time, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            endTime,
			NetRevenue:         UsdToNanoCents(5),
			SubscriptionMarket: market,
			TransactionId:      transactionId,
			PaidEndTime:        &endTime,
		}))
	}, server.TxReadCommitted)
}

// Adds a Team's period as a card's credit writes it.
func testingAddTeamPeriod(ctx context.Context, networkId server.Id, market SubscriptionMarket, transactionId string, startTime time.Time, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeTeam,
			StartTime:          startTime,
			EndTime:            endTime,
			NetRevenue:         UsdToNanoCents(60),
			SubscriptionMarket: market,
			TransactionId:      transactionId,
		}))
	}, server.TxReadCommitted)
}

// The days added after a Team that didn't end, oldest first.
func testingTeamProDays(ctx context.Context, networkId server.Id, now time.Time) (spans []proSpan) {
	server.Tx(ctx, func(tx server.PgTx) {
		spans = []proSpan{}
		for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
			if isTeamProDays(row.transactionId) {
				spans = append(spans, proSpan{startTime: row.startTime.UTC(), endTime: row.endTime.UTC()})
			}
		}
	}, server.TxReadCommitted)
	return
}

// Refunds a Pro payment whole, as the App Store's and Stripe's refunds do.
func testingRefundPro(ctx context.Context, market SubscriptionMarket, transactionId string, now time.Time) (endedNetworkIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		endedNetworkIds = EndReconciledEntitlementForTransactionsInTx(tx, ctx, market, []string{transactionId}, now)
		endedNetworkIds = append(endedNetworkIds, RevokeStoreOverlapInTx(tx, ctx, market, transactionId, now)...)
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

func TestProSpans(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	span := func(fromDay int, toDay int) proSpan {
		return proSpan{startTime: start.AddDate(0, 0, fromDay), endTime: start.AddDate(0, 0, toDay)}
	}
	merged := mergeProSpans(span(20, 30), span(0, 5), span(3, 10), span(10, 12), span(15, 15))
	connect.AssertEqual(t, merged, []proSpan{span(0, 12), span(20, 30)})
	connect.AssertEqual(t, proSpansLength(merged), 22*testingDay)
	connect.AssertEqual(t, span(5, 40).without(merged), []proSpan{span(12, 20), span(30, 40)})
	connect.AssertEqual(t, len(span(21, 30).without(merged)), 0)
	connect.AssertEqual(t, span(13, 14).without(nil), []proSpan{span(13, 14)})
}

// Pro that was paid for starts after the end of a Team month bought by x402 over it, and after each
// further month's end when more of them follow, once.
func TestPaidProDaysStartAfterTheX402Team(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent")
		defer testingTeamX402AgentOnly(networkId)()

		now := server.NowUtc().Truncate(time.Microsecond)
		testingAddPaidPro(ctx, networkId, SubscriptionMarketSolana, "coin-pro", now, now.Add(10*testingDay))
		connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, now)), 0)

		for month := range 3 {
			_, end, err := testingGrantTeamX402Month(t, ctx, networkId, []string{"month-1", "month-2", "month-3"}[month], now)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, end, now.Add(time.Duration(month+1)*TeamX402PeriodDuration))
			want := []proSpan{{startTime: end, endTime: end.Add(10 * testingDay)}}
			connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), want)

			// the hourly run finds nothing to do
			settleTeamProDays(ctx, now.Add(time.Hour))
			connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), want)
		}

		// a seat's month covers no Pro
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, networkId, "seat", now), nil)
		connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, now)), 1)
	})
}

// The refund of another payment takes none of the days, whether they wait or run.
func TestAnotherRefundKeepsTheProDaysAfterATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		now := server.NowUtc().Truncate(time.Microsecond)

		for _, since := range []time.Duration{0, 40 * testingDay} {
			networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent")
			restore := testingTeamX402AgentOnly(networkId)
			start := now.Add(-since)
			// the names differ by network: a refund finds its payment by its id alone
			name := networkId.String()
			testingAddPaidPro(ctx, networkId, SubscriptionMarketSolana, "coin-"+name, start, start.Add(10*testingDay))
			_, end, err := testingGrantTeamX402Month(t, ctx, networkId, "month-"+name, start)
			connect.AssertEqual(t, err, nil)
			days := testingTeamProDays(ctx, networkId, now)
			connect.AssertEqual(t, len(days), 1)
			connect.AssertEqual(t, days[0].endTime.Sub(days[0].startTime), 10*testingDay)
			connect.AssertEqual(t, days[0].startTime.Before(end), false)

			// a card's Pro, bought after all that and refunded
			testingAddPaidPro(ctx, networkId, SubscriptionMarketStripe, "card-"+name, days[0].endTime, days[0].endTime.Add(30*testingDay))
			testingRefundPro(ctx, SubscriptionMarketStripe, "card-"+name, server.NowUtc())
			connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), days)

			// one over the same days: they are owed for the first payment still
			testingAddPaidPro(ctx, networkId, SubscriptionMarketStripe, "card-beside-"+name, start, start.Add(10*testingDay))
			testingRefundPro(ctx, SubscriptionMarketStripe, "card-beside-"+name, server.NowUtc())
			connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), days)
			restore()
		}
	})
}

// The refund of the Pro payment itself takes the days: those that wait, and those that run after the
// payment's own period and the Team are over. A chargeback that is won gives them back.
func TestTheProRefundTakesTheDaysAfterATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		now := server.NowUtc().Truncate(time.Microsecond)

		for _, since := range []time.Duration{testingDay, 40 * testingDay} {
			networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent")
			restore := testingTeamX402AgentOnly(networkId)
			start := now.Add(-since)
			invoiceId := "card-" + networkId.String()
			testingAddPaidPro(ctx, networkId, SubscriptionMarketStripe, invoiceId, start, start.Add(20*testingDay))
			_, _, err := testingGrantTeamX402Month(t, ctx, networkId, "month-"+networkId.String(), start)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, now)), 1)

			later := server.NowUtc()
			testingRefundPro(ctx, SubscriptionMarketStripe, invoiceId, later)
			connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, later)), 0)
			settleTeamProDays(ctx, later)
			connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, later)), 0)
			if since == testingDay {
				restore()
				continue
			}
			connect.AssertEqual(t, IsProNetworkFresh(ctx, networkId), false)

			server.Tx(ctx, func(tx server.PgTx) {
				GiveBackStoreOverlapAgainInTx(tx, ctx, networkId, SubscriptionMarketStripe, invoiceId, later)
			}, server.TxReadCommitted, server.OptNoRetry())
			days := testingTeamProDays(ctx, networkId, later)
			connect.AssertEqual(t, len(days), 1)
			length := days[0].endTime.Sub(days[0].startTime)
			connect.AssertEqual(t, 19*testingDay < length && length <= 20*testingDay, true)
			restore()
		}

		// a coin's operator refund leaves its own mark
		networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent")
		defer testingTeamX402AgentOnly(networkId)()
		testingAddPaidPro(ctx, networkId, SubscriptionMarketMonero, "coin-refunded", now, now.Add(10*testingDay))
		_, _, err := testingGrantTeamX402Month(t, ctx, networkId, "month-refunded", now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, now)), 1)
		later := now.Add(3 * testingDay)
		server.Tx(ctx, func(tx server.PgTx) {
			EndReconciledEntitlementForTransactionsInTx(tx, ctx, SubscriptionMarketMonero, []string{"coin-refunded"}, later)
			AddCryptoRefundMarkersInTx(tx, ctx, server.NewId(), SubscriptionMarketMonero, []string{"coin-refunded"}, nil, later)
		}, server.TxReadCommitted, server.OptNoRetry())
		connect.AssertEqual(t, len(testingTeamProDays(ctx, networkId, now)), 0)
	})
}

// A Team sold by card or by a store uses up none of a gift year either: each period's days come after
// the year, and a period that is refunded covers only the days that it ran.
func TestAGiftYearOutlastsACardTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		now := server.NowUtc().Truncate(time.Microsecond)
		networkId := testingCreateTeamNetwork(t, ctx)
		yearEnd := now.Add(365 * testingDay)
		testingAddPaidPro(ctx, networkId, SubscriptionMarketGift, server.NewId().String(), now, yearEnd)

		testingAddTeamPeriod(ctx, networkId, SubscriptionMarketStripe, "team-1", now, now.Add(30*testingDay))
		connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), []proSpan{
			{startTime: yearEnd, endTime: yearEnd.Add(30 * testingDay)},
		})
		testingAddTeamPeriod(ctx, networkId, SubscriptionMarketStripe, "team-2", now.Add(30*testingDay), now.Add(60*testingDay))
		connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), []proSpan{
			{startTime: yearEnd, endTime: yearEnd.Add(30 * testingDay)},
			{startTime: yearEnd.Add(30 * testingDay), endTime: yearEnd.Add(60 * testingDay)},
		})

		// the second period goes back after 5 days
		server.Tx(ctx, func(tx server.PgTx) {
			payment := &TeamCardPayment{
				InvoiceId: "team-2",
				NetworkId: networkId,
				StartTime: now.Add(30 * testingDay),
				EndTime:   now.Add(60 * testingDay),
			}
			payment.moveEndInTx(ctx, tx, now.Add(35*testingDay))
		}, server.TxReadCommitted, server.OptNoRetry())
		connect.AssertEqual(t, testingTeamProDays(ctx, networkId, now), []proSpan{
			{startTime: yearEnd, endTime: yearEnd.Add(30 * testingDay)},
			{startTime: yearEnd.Add(30 * testingDay), endTime: yearEnd.Add(35 * testingDay)},
		})
	})
}

// A plan that the Team replaced is paid back in money, so its days don't come again: the card's, whose
// rest Stripe credits, and a store's, which prorates its own.
func TestAReplacedProGivesNoDaysAfterTheTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		now := server.NowUtc().Truncate(time.Microsecond)

		cardNetworkId := testingCreateTeamNetwork(t, ctx)
		testingAddPaidPro(ctx, cardNetworkId, SubscriptionMarketStripe, "card-pro", now.Add(-10*testingDay), now.Add(20*testingDay))
		connect.AssertEqual(t, AddTeamProSubscriptionCreditInConn(nil, ctx, cardNetworkId, now), nil)
		testingAddTeamPeriod(ctx, cardNetworkId, SubscriptionMarketStripe, "card-team", now, now.Add(30*testingDay))
		connect.AssertEqual(t, len(testingTeamProDays(ctx, cardNetworkId, now)), 0)

		storeNetworkId := testingCreateTeamNetwork(t, ctx)
		testingAddPaidPro(ctx, storeNetworkId, SubscriptionMarketApple, "store-pro", now.Add(-10*testingDay), now.Add(20*testingDay))
		testingAddTeamPeriod(ctx, storeNetworkId, SubscriptionMarketApple, "store-team", now, now.Add(30*testingDay))
		connect.AssertEqual(t, len(testingTeamProDays(ctx, storeNetworkId, now)), 0)

		// the other store's plan renews on: its days do
		testingAddPaidPro(ctx, storeNetworkId, SubscriptionMarketStripe, "other-pro", now.Add(5*testingDay), now.Add(35*testingDay))
		connect.AssertEqual(t, testingTeamProDays(ctx, storeNetworkId, now), []proSpan{
			{startTime: now.Add(35 * testingDay), endTime: now.Add(60 * testingDay)},
		})
	})
}

// A Team's month whose refund the App Store took back covers Pro as before it, also once the next month
// has the seats. A refund after that one counts again.
func TestAStoreRefundTakenBackKeepsTheProDaysAfterATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		defer Testing_SetEscrowDrawOrder(true)()
		// a refund is on file at the computer's time, ten days into the first month
		now := server.NowUtc().Truncate(time.Microsecond)
		start, end := now.Add(-10*testingDay), now.Add(20*testingDay)

		for _, entry := range []struct {
			name          string
			creditedFirst bool
			refundedAgain bool
			days          int
		}{
			{"refunded and taken back", true, false, 30},
			{"refunded before its credit", false, false, 30},
			{"refunded twice", true, true, 10},
		} {
			networkId := testingCreateTeamNetwork(t, ctx)
			testingAddPaidPro(ctx, networkId, SubscriptionMarketSolana, "coin-"+networkId.String(), start, end)
			month := func(transactionId string, startTime time.Time) *TeamStorePeriod {
				return &TeamStorePeriod{
					NetworkId:       networkId,
					Market:          SubscriptionMarketApple,
					SubscriptionRef: "apple-" + networkId.String(),
					TransactionId:   transactionId + "-" + networkId.String(),
					ProductId:       "team.seats3.monthly",
					SeatCount:       3,
					StartTime:       startTime,
					EndTime:         startTime.Add(30 * testingDay),
					NetRevenue:      UsdToNanoCents(60),
					Renews:          true,
				}
			}
			first := month("team-1", start)
			requireDays := func(step string, startTime time.Time, days int) {
				t.Helper()
				spans := testingTeamProDays(ctx, networkId, now)
				if length := proSpansLength(spans).Round(time.Hour); length != time.Duration(days)*testingDay || !spans[0].startTime.Equal(startTime) {
					t.Fatalf("%s, %s: the Pro days after the team are %v, want %d from %s", entry.name, step, spans, days, startTime)
				}
			}
			credit := func(period *TeamStorePeriod) {
				t.Helper()
				credited, err := CreditTeamStorePeriod(ctx, period, period.StartTime)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, credited, true)
			}
			refund := func() {
				t.Helper()
				// its notice comes twice
				for _, added := range []bool{true, false} {
					connect.AssertEqual(t, AddTeamStoreRefundInConn(nil, ctx, first.Market, first.TransactionId, &networkId, "REFUND"), added)
					_, err := RefundTeamStoreTransaction(ctx, first.Market, first.TransactionId, now)
					connect.AssertEqual(t, err, nil)
				}
			}

			if entry.creditedFirst {
				credit(first)
				requireDays("credited", end, 30)
			}
			refund()
			if entry.creditedFirst {
				requireDays("refunded", end, 10)
			}
			for _, restored := range []bool{true, false} {
				again, err := RestoreTeamStorePeriodInConn(nil, ctx, first, now)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, again, restored)
				requireDays("taken back", end, 30)
			}
			if entry.refundedAgain {
				refund()
				requireDays("refunded again", end, 10)
			}

			second := month("team-2", end)
			credit(second)
			requireDays("the next month", second.EndTime, entry.days)
			settleTeamProDays(ctx, end.Add(time.Hour))
			requireDays("the hourly run", second.EndTime, entry.days)
		}
	})
}
