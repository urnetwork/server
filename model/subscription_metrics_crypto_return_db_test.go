package model

// Database-backed tests of what the crypto returns (owner decision 3,
// 2026-12-10) take out of the subscriptions snapshot: a window or a data
// balance a crypto refund covers counts no revenue and no fulfilment, whether
// the refund ended it or it was over already, and a payment the owner sent
// back by hand counts as uncredited no more. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A crypto window a refund covers counts no revenue: its refunded_renewal
// marker names it by its market and its transaction id, the marker the refund
// writes (AddCryptoRefundMarkersInTx), and a window a refund did not cut, such
// as one a goodwill marker keeps running, used to count as paid. A window the
// marker does not name, in another market or under another transaction id,
// still counts.
func TestSubscriptionMetricsRevenueLeavesOutRefundedCryptoWindows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().UTC().Truncate(time.Second)
		day := 24 * time.Hour
		year := 365 * day
		f := &subscriptionMetricsRevenueFixture{t: t, ctx: ctx, now: now}

		// a Monero year paid 10 days ago and refunded, its window still
		// running
		refunded := f.network()
		refundedTransactionId := server.NewId().String()
		f.term(refunded, SubscriptionMarketMonero, refundedTransactionId, now.Add(-10*day), year, UsdToNanoCents(40))
		// a Zcash year paid 8 days ago, the same transaction id in another
		// market, and a Monero year of another transaction: both paid
		zcash := f.network()
		f.term(zcash, SubscriptionMarketZcash, refundedTransactionId, now.Add(-8*day), year, UsdToNanoCents(40))
		monero := f.network()
		f.term(monero, SubscriptionMarketMonero, server.NewId().String(), now.Add(-6*day), year, UsdToNanoCents(40))

		server.Tx(ctx, func(tx server.PgTx) {
			AddCryptoRefundMarkersInTx(tx, ctx, server.NewId(), SubscriptionMarketMonero, []string{refundedTransactionId}, nil, server.NowUtc())
		})

		settings := subscriptionMetricsRevenueTestSettings()
		settings.StripeTrialCardGateTime = subscriptionMetricsTestTime(now)
		snapshot := LoadSubscriptionMetricsSnapshotWithSettings(ctx, now, settings)
		if !snapshot.RevenueLoaded {
			t.Fatal("the revenue step did not load")
		}
		forecast := func(store string) float64 {
			return snapshot.NewForecastRevenueUsd[SubscriptionMetricsStoreWindow{Store: store, Window: SubscriptionMetricsWindow30Days}]
		}
		subscriptionMetricsWantUsd(t, forecast(SubscriptionMarketMonero), 40, "monero new forecast 30d (the refunded year counts nothing)")
		subscriptionMetricsWantUsd(t, forecast(SubscriptionMarketZcash), 40, "zcash new forecast 30d")
		subscriptionMetricsWantUsd(t, forecast(SubscriptionMetricsStoreDeduplicated), 80, "deduplicated new forecast 30d")
	})
}

// A data pack a crypto refund covers is no fulfilment, in every window and all
// time: a pack's own balance with its refunded_balance marker, a code voided
// by a refund (its cancel_time), and a redeemed code whose balance the marker
// names. They all used to count. A pack no refund covers still counts.
func TestSubscriptionMetricsDataPacksLeaveOutRefundedPacks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)

		pack := func(byteCount ByteCount) *TransferBalance {
			return &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(-2 * time.Hour),
				EndTime:               now.Add(30 * 24 * time.Hour),
				StartBalanceByteCount: byteCount,
				BalanceByteCount:      byteCount,
				NetRevenue:            UsdToNanoCents(3),
				Pro:                   false,
			}
		}
		kept := pack(Tib)
		refunded := pack(2 * Tib)
		redeemed := pack(4 * Tib)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, balance := range []*TransferBalance{kept, refunded, redeemed} {
				AddTransferBalanceInTx(ctx, tx, balance)
			}
			code := func(byteCount ByteCount, secret string, purchaseEventId string, redeemBalanceId *server.Id, cancelTime *time.Time) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO transfer_balance_code (
						balance_code_id, create_time, start_time, end_time,
						balance_byte_count, net_revenue_nano_cents,
						balance_code_secret, purchase_event_id, purchase_record,
						purchase_email, redeem_time, redeem_balance_id, cancel_time
					) VALUES ($1, $2, $2, $3, $4, $5, $6, $7, '{}', '', NULL, $8, $9)`,
					server.NewId(), now.Add(-3*time.Hour), now.Add(30*24*time.Hour), byteCount,
					UsdToNanoCents(3), secret, purchaseEventId, redeemBalanceId, cancelTime,
				))
			}
			cancelTime := now.Add(-time.Hour)
			code(8*Tib, "synthetic-return-code-kept", "crypto/"+server.NewId().String(), nil, nil)
			code(16*Tib, "synthetic-return-code-voided", "crypto/"+server.NewId().String(), nil, &cancelTime)
			code(4*Tib, "synthetic-return-code-redeemed", "crypto/"+server.NewId().String(), &redeemed.BalanceId, nil)
			AddCryptoRefundMarkersInTx(tx, ctx, server.NewId(), SubscriptionMarketMonero, nil, []server.Id{refunded.BalanceId, redeemed.BalanceId}, server.NowUtc())
		})

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)
		packKey := func(source string, window string) SubscriptionMetricsDataPackWindow {
			return SubscriptionMetricsDataPackWindow{Source: source, Window: window}
		}
		for _, window := range []string{SubscriptionMetricsWindow24Hours, SubscriptionMetricsWindowAll} {
			connect.AssertEqual(t, snapshot.DataPackFulfillments[packKey(SubscriptionMetricsDataPackBalanceCode, window)], int64(1))
			connect.AssertEqual(t, snapshot.DataPackFulfillments[packKey(SubscriptionMetricsDataPackDirect, window)], int64(1))
			connect.AssertEqual(t, snapshot.DataPackFulfillments[packKey(SubscriptionMetricsDataPackDeduplicated, window)], int64(2))
			connect.AssertEqual(t, snapshot.DataPackBytes[packKey(SubscriptionMetricsDataPackDeduplicated, window)], int64(9*Tib))
		}
	})
}

// A payment the owner sent back by hand counts as uncredited no more: a USDC
// payment recorded unfulfilled that moved to the returned reason, and a held
// receipt that moved to returned. A webhook redelivery of the USDC payment
// does not record it again, and the scanner seeing the receipt again keeps it
// returned. The payments not returned still count.
func TestSubscriptionMetricsUncreditedLeavesOutReturnedPayments(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		transactionTime := now.Add(-2 * time.Hour)
		record := func(signature string) *UnfulfilledSolanaPayment {
			payment := &UnfulfilledSolanaPayment{
				TxSignature:     signature,
				Reason:          SolanaUnfulfilledReasonNoIntent,
				TokenAmountUsd:  40,
				TransactionTime: &transactionTime,
			}
			connect.AssertEqual(t, RecordUnfulfilledSolanaPayment(ctx, payment), nil)
			return payment
		}
		returnedPayment := record("synthetic-returned-usdc-signature")
		record("synthetic-held-usdc-signature")

		receipt := func(txId string) *CryptoPaymentReceipt {
			addressIndex := int64(7)
			inserted, stored := UpsertCryptoPaymentReceiptInConn(nil, ctx, &CryptoPaymentReceipt{
				Asset:         CryptoAssetZec,
				TxId:          txId,
				OutputKey:     "0",
				Address:       "synthetic-address",
				AddressIndex:  &addressIndex,
				AmountAtomic:  1000,
				Confirmations: 4,
				FirstSeenAt:   now.Add(-3 * time.Hour),
				State:         CryptoReceiptStateReview,
				ReviewReason:  CryptoReviewReasonUnknownAddress,
			})
			connect.AssertEqual(t, inserted, true)
			return stored
		}
		returnedReceipt := receipt("synthetic-returned-zec-tx")
		receipt("synthetic-held-zec-tx")

		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, MarkUnfulfilledSolanaPaymentReturnedInTx(tx, ctx, returnedPayment.TxSignature, SolanaUnfulfilledReasonNoIntent), true)
			connect.AssertEqual(t, MarkCryptoPaymentReceiptReturnedInTx(tx, ctx, returnedReceipt.Key(), CryptoReceiptStateReview, now), true)
		})
		// a redelivery, and the scanner seeing the receipt again
		connect.AssertEqual(t, RecordUnfulfilledSolanaPayment(ctx, returnedPayment), nil)
		seenAgain := *returnedReceipt
		seenAgain.State = CryptoReceiptStateConfirmed
		seenAgain.ReviewReason = ""
		seenAgain.Confirmations = 12
		_, stored := UpsertCryptoPaymentReceiptInConn(nil, ctx, &seenAgain)
		connect.AssertEqual(t, stored.State, CryptoReceiptStateReturned)
		again, err := GetUnfulfilledSolanaPayment(ctx, returnedPayment.TxSignature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Reason, SolanaUnfulfilledReasonReturned)

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)
		connect.AssertEqual(t, snapshot.UncreditedPayments, map[string]int64{
			CryptoAssetUsdcSolana: 1,
			CryptoAssetZec:        1,
		})
	})
}
