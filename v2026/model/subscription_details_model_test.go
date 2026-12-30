package model

// Database-backed: a store's last renewal row, whatever its window, beside the
// rows that cover now. Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestGetLastSubscriptionRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "lastrenewal", userId)

		now := server.NowUtc()
		day := 24 * time.Hour
		renewal := func(market SubscriptionMarket, startOffsetDays int, endOffsetDays int, transactionId string) {
			err := AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          now.Add(time.Duration(startOffsetDays) * day),
				EndTime:            now.Add(time.Duration(endOffsetDays) * day),
				NetRevenue:         NanoCents(0),
				SubscriptionMarket: market,
				TransactionId:      transactionId,
			})
			if err != nil {
				t.Fatal(err)
			}
		}

		if last := GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe); last != nil {
			t.Fatalf("no stripe window yet: %+v", last)
		}

		// two paid stripe years, both over: the later one names the subscription
		renewal(SubscriptionMarketStripe, -740, -370, "in_first_year")
		renewal(SubscriptionMarketStripe, -370, -5, "in_second_year")
		// another store's window that ends later is not stripe's
		renewal(SubscriptionMarketApple, -10, 20, "2000000555")

		last := GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe)
		if last == nil || last.Market != SubscriptionMarketStripe || last.TransactionId != "in_second_year" {
			t.Fatalf("expected the stripe window that ended last, got %+v", last)
		}
		if !last.EndTime.Before(now) {
			t.Fatalf("the last stripe window is over: %+v", last)
		}
		// while no stripe row covers now
		for _, active := range GetActiveSubscriptionRenewals(ctx, networkId, SubscriptionTypeSupporter) {
			if active.Market == SubscriptionMarketStripe {
				t.Fatalf("no stripe window covers now: %+v", active)
			}
		}

		// a store that never billed the network
		if last := GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketGoogle); last != nil {
			t.Fatalf("google never billed the network: %+v", last)
		}

		// a card plan that waits for the App Store's days to end is open, not active
		renewal(SubscriptionMarketStripe, 20, 50, "in_waiting")
		handles := func(renewals []*ActiveSubscriptionRenewal) (handles []string) {
			for _, renewal := range renewals {
				handles = append(handles, renewal.TransactionId)
			}
			return
		}
		connect.AssertEqual(t, handles(GetActiveSubscriptionRenewals(ctx, networkId, SubscriptionTypeSupporter)), []string{"2000000555"})
		connect.AssertEqual(t, handles(GetOpenSubscriptionRenewals(ctx, networkId, SubscriptionTypeSupporter, now)), []string{"2000000555", "in_waiting"})

		// a failed renewal of the first card plan, paid after the waiting one was:
		// its days come last, and the waiting plan still is the one that goes on
		renewal(SubscriptionMarketStripe, 50, 80, "in_late")
		connect.AssertEqual(t, GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe).TransactionId, "in_late")
		server.Tx(ctx, func(tx server.PgTx) {
			RecordStripeInvoicePaymentFailureInTx(ctx, tx, &StripeInvoicePaymentFailure{InvoiceId: "in_late", NetworkId: networkId, AttemptCount: 1}, now)
			connect.AssertEqual(t, StripeInvoicePaymentFailedInTx(tx, ctx, "in_late"), true)
			connect.AssertEqual(t, StripeInvoicePaymentFailedInTx(tx, ctx, "in_waiting"), false)
		})
		connect.AssertEqual(t, GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe).TransactionId, "in_waiting")
		connect.AssertEqual(t, GetLastEndedSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe, now).TransactionId, "in_second_year")

		// one that was refunded while it waited ended before its start
		renewal(SubscriptionMarketStripe, 80, -1, "in_late_refunded")
		server.Tx(ctx, func(tx server.PgTx) {
			RecordStripeInvoicePaymentFailureInTx(ctx, tx, &StripeInvoicePaymentFailure{InvoiceId: "in_late_refunded", NetworkId: networkId, AttemptCount: 1}, now)
			for besideTransactionId, transactionId := range map[string]string{"in_late": "in_waiting", "in_later": "in_waiting", "in_waiting": "in_late"} {
				connect.AssertEqual(t, GetGoingOnTransactionInTx(tx, ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe, besideTransactionId, now), transactionId)
			}
			connect.AssertEqual(t, GetGoingOnTransactionInTx(tx, ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketApple, "2000000555", now), "")
		})
		connect.AssertEqual(t, GetLastSubscriptionRenewal(ctx, networkId, SubscriptionTypeSupporter, SubscriptionMarketStripe).TransactionId, "in_waiting")
	})
}
