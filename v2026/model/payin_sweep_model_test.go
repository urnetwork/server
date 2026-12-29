package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The sweep's state is saved at its version, one row per mode: a save at a
// stale version is refused, and the modes never share a row. Events read
// newest first, with their data.
func TestPayinSweepStateIsVersionedPerMode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		state, version := GetPayinSweepState(ctx, PayinSweepModeShadow)
		connect.AssertEqual(t, state == nil, true)
		connect.AssertEqual(t, version, uint64(0))

		next, ok := SavePayinSweepState(ctx, PayinSweepModeShadow, []byte(`{"a":1}`), 0)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, next, uint64(1))
		// a second first save loses
		_, ok = SavePayinSweepState(ctx, PayinSweepModeShadow, []byte(`{"a":2}`), 0)
		connect.AssertEqual(t, ok, false)
		next, ok = SavePayinSweepState(ctx, PayinSweepModeShadow, []byte(`{"a":2}`), 1)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, next, uint64(2))
		// a stale version loses
		_, ok = SavePayinSweepState(ctx, PayinSweepModeShadow, []byte(`{"a":3}`), 1)
		connect.AssertEqual(t, ok, false)
		state, version = GetPayinSweepState(ctx, PayinSweepModeShadow)
		connect.AssertEqual(t, string(state), `{"a":2}`)
		connect.AssertEqual(t, version, uint64(2))

		state, version = GetPayinSweepState(ctx, PayinSweepModeLive)
		connect.AssertEqual(t, state == nil, true)
		connect.AssertEqual(t, version, uint64(0))

		at := time.Date(2031, 1, 6, 0, 0, 0, 0, time.UTC)
		AddPayinSweepEvent(ctx, PayinSweepModeShadow, at, "batch", map[string]any{"coin": "btc", "shadow": true})
		AddPayinSweepEvent(ctx, PayinSweepModeShadow, at.Add(time.Minute), "slice_sold", map[string]any{"coin": "btc", "shadow": true})
		AddPayinSweepEvent(ctx, PayinSweepModeLive, at, "batch", map[string]any{"coin": "eth", "shadow": false})
		events := GetPayinSweepEvents(ctx, PayinSweepModeShadow, 10)
		connect.AssertEqual(t, len(events), 2)
		connect.AssertEqual(t, events[0].Kind, "slice_sold")
		connect.AssertEqual(t, events[1].Kind, "batch")
		connect.AssertEqual(t, events[1].Data["coin"], "btc")
		connect.AssertEqual(t, events[1].Data["shadow"], true)
		connect.AssertEqual(t, len(GetPayinSweepEvents(ctx, PayinSweepModeLive, 10)), 1)
	})
}

// The pay-ins the sweep takes in: credited receipts first seen in the window,
// summed per asset; a receipt not credited, or seen before the window, is not
// one.
func TestPayinCreditedTotalsSumsCreditedReceiptsInTheWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		start := time.Date(2031, 1, 6, 0, 0, 0, 0, time.UTC)
		add := func(asset string, txId string, atomic int64, usd float64, firstSeen time.Time, state string) {
			receipt := &CryptoPaymentReceipt{
				Asset: asset, TxId: txId, OutputKey: "0", Address: "address-example", AmountAtomic: atomic,
				Confirmations: 1, FirstSeenAt: firstSeen, State: state,
			}
			inserted, _ := UpsertCryptoPaymentReceiptInConn(nil, ctx, receipt)
			connect.AssertEqual(t, inserted, true)
			server.Tx(ctx, func(tx server.PgTx) {
				SetCryptoPaymentReceiptUsdValueInTx(tx, ctx, receipt.Key(), UsdToNanoCents(usd))
			})
		}
		add(CryptoAssetBtc, "payin-btc-1", 30_000_000, 15_000, start.Add(time.Hour), CryptoReceiptStateCredited)
		add(CryptoAssetBtc, "payin-btc-2", 10_000_000, 5_000, start.AddDate(0, 0, 8), CryptoReceiptStateCredited)
		add(CryptoAssetBtc, "payin-btc-before", 50_000_000, 25_000, start.Add(-time.Hour), CryptoReceiptStateCredited)
		add(CryptoAssetBtc, "payin-btc-review", 70_000_000, 35_000, start.Add(2*time.Hour), CryptoReceiptStateReview)
		add(CryptoAssetEth, "payin-eth-1", 2_000_000_000_000_000_000, 6_000, start.Add(time.Hour), CryptoReceiptStateCredited)

		totals := GetPayinCreditedTotals(ctx, []string{CryptoAssetBtc, CryptoAssetEth, CryptoAssetXmr}, start, time.Time{})
		connect.AssertEqual(t, totals[CryptoAssetBtc].AmountAtomic.String(), "40000000")
		connect.AssertEqual(t, totals[CryptoAssetBtc].UsdValueNanoCents.Int64(), UsdToNanoCents(20_000))
		connect.AssertEqual(t, totals[CryptoAssetBtc].Count, int64(2))
		connect.AssertEqual(t, totals[CryptoAssetEth].AmountAtomic.String(), "2000000000000000000")
		connect.AssertEqual(t, totals[CryptoAssetEth].Count, int64(1))
		// an asset with no pay-ins is in the answer at zero
		connect.AssertEqual(t, totals[CryptoAssetXmr].AmountAtomic.Sign(), 0)
		connect.AssertEqual(t, totals[CryptoAssetXmr].Count, int64(0))

		week := GetPayinCreditedTotals(ctx, []string{CryptoAssetBtc}, start, start.AddDate(0, 0, 7))
		connect.AssertEqual(t, week[CryptoAssetBtc].AmountAtomic.String(), "30000000")
		connect.AssertEqual(t, week[CryptoAssetBtc].UsdValueNanoCents.Int64(), UsdToNanoCents(15_000))
		connect.AssertEqual(t, week[CryptoAssetBtc].Count, int64(1))
	})
}

// USDC pay-ins are the credited USDC invoices: the rail records a USDC credit
// (the Helius webhook's, the reconcile's, an operator's) on its invoice and
// keeps no receipt of it. Each counts at its quoted amount, which its payment
// covered, and the USD value it was credited at, in the window of its credit.
// One not credited, or credited before the window, is not one; another coin's
// invoice counts only by its receipts, and a USDC receipt, which the rail
// never writes, would not count twice.
func TestPayinCreditedTotalsCountsCreditedUsdcInvoices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		start := time.Date(2031, 1, 6, 0, 0, 0, 0, time.UTC)
		invoice := func(asset string, key string, amountAtomic int64, priceUsd float64, credited bool, creditedAt time.Time) {
			intent := &CryptoPaymentIntent{
				IntentId:                 server.NewId(),
				StatusTokenHash:          []byte("synthetic-status-token-hash"),
				Asset:                    asset,
				Delivery:                 CryptoDeliveryCode,
				Item:                     "data_1tib",
				PriceUsdNanoCents:        UsdToNanoCents(priceUsd),
				RegularPriceUsdNanoCents: UsdToNanoCents(priceUsd),
				Address:                  "synthetic-address-" + key,
				AmountAtomic:             amountAtomic,
				RateUsd:                  1,
				QuotedAt:                 start,
				ExpiresAt:                start.Add(time.Hour),
				CreateTime:               start,
			}
			if asset == CryptoAssetUsdcSolana {
				intent.SolanaReference = &key
			}
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, CreateCryptoPaymentIntentInTx(tx, ctx, intent), true)
				if credited {
					connect.AssertEqual(t, MarkCryptoPaymentIntentCreditedInTx(tx, ctx, intent.IntentId, creditedAt, intent.PriceUsdNanoCents), true)
				}
			})
		}
		invoice(CryptoAssetUsdcSolana, "payin-usdc-1", 40_000_301, 40, true, start.Add(time.Hour))
		invoice(CryptoAssetUsdcSolana, "payin-usdc-2", 3_000_302, 3, true, start.AddDate(0, 0, 8))
		invoice(CryptoAssetUsdcSolana, "payin-usdc-open", 40_000_303, 40, false, time.Time{})
		invoice(CryptoAssetUsdcSolana, "payin-usdc-before", 40_000_304, 40, true, start.Add(-time.Hour))
		invoice(CryptoAssetXmr, "payin-xmr-1", 1_000_000_000_000, 150, true, start.Add(time.Hour))
		inserted, _ := UpsertCryptoPaymentReceiptInConn(nil, ctx, &CryptoPaymentReceipt{
			Asset: CryptoAssetUsdcSolana, TxId: "payin-usdc-receipt", OutputKey: "0", Address: "synthetic-address-receipt",
			AmountAtomic: 40_000_301, Confirmations: 1, FirstSeenAt: start.Add(time.Hour), State: CryptoReceiptStateCredited,
		})
		connect.AssertEqual(t, inserted, true)

		totals := GetPayinCreditedTotals(ctx, []string{CryptoAssetUsdcSolana, CryptoAssetXmr}, start, time.Time{})
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].AmountAtomic.String(), "43000603")
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].UsdValueNanoCents.Int64(), UsdToNanoCents(43))
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].Count, int64(2))
		connect.AssertEqual(t, totals[CryptoAssetXmr].Count, int64(0))

		week := GetPayinCreditedTotals(ctx, []string{CryptoAssetUsdcSolana}, start, start.AddDate(0, 0, 7))
		connect.AssertEqual(t, week[CryptoAssetUsdcSolana].AmountAtomic.String(), "40000301")
		connect.AssertEqual(t, week[CryptoAssetUsdcSolana].UsdValueNanoCents.Int64(), UsdToNanoCents(40))
		connect.AssertEqual(t, week[CryptoAssetUsdcSolana].Count, int64(1))
	})
}

// What a customer may ask back is not sold: nothing of a refunded invoice, in
// a coin or in USDC, and of an overpaid one only its amount, at that share of
// the credited value. A payment made in two transfers counts whole. Until this,
// every credited receipt was sold in full, refunded or overpaid.
func TestPayinCreditedTotalsLeavesRefundsAndSurplus(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		start := time.Date(2031, 1, 6, 0, 0, 0, 0, time.UTC)
		creditedAt := start.Add(time.Hour)
		invoice := func(asset string, key string, amountAtomic int64, priceUsd float64) server.Id {
			intent := &CryptoPaymentIntent{
				IntentId:                 server.NewId(),
				StatusTokenHash:          []byte("synthetic-status-token-hash-" + key),
				Asset:                    asset,
				Delivery:                 CryptoDeliveryCode,
				Item:                     "data_1tib",
				PriceUsdNanoCents:        UsdToNanoCents(priceUsd),
				RegularPriceUsdNanoCents: UsdToNanoCents(priceUsd),
				Address:                  "synthetic-address-" + key,
				AmountAtomic:             amountAtomic,
				RateUsd:                  1,
				QuotedAt:                 start,
				ExpiresAt:                start.Add(24 * time.Hour),
				CreateTime:               start,
			}
			if asset == CryptoAssetUsdcSolana {
				intent.SolanaReference = &key
			}
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, CreateCryptoPaymentIntentInTx(tx, ctx, intent), true)
				connect.AssertEqual(t, MarkCryptoPaymentIntentCreditedInTx(tx, ctx, intent.IntentId, creditedAt, intent.PriceUsdNanoCents), true)
			})
			return intent.IntentId
		}
		receive := func(intentId server.Id, key string, amountAtomic int64, usd float64) {
			receipt := &CryptoPaymentReceipt{
				Asset: CryptoAssetBtc, TxId: "payin-" + key, OutputKey: "0", IntentId: &intentId, Address: "synthetic-address-" + key,
				AmountAtomic: amountAtomic, Confirmations: 1, FirstSeenAt: creditedAt, State: CryptoReceiptStateCredited,
			}
			inserted, _ := UpsertCryptoPaymentReceiptInConn(nil, ctx, receipt)
			connect.AssertEqual(t, inserted, true)
			server.Tx(ctx, func(tx server.PgTx) {
				SetCryptoPaymentReceiptUsdValueInTx(tx, ctx, receipt.Key(), UsdToNanoCents(usd))
			})
		}
		refund := func(intentId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, MarkCryptoPaymentIntentRefundedInTx(tx, ctx, intentId, creditedAt.Add(time.Hour)), true)
			})
		}
		overpaid := invoice(CryptoAssetBtc, "overpaid", 100_000, 40)
		receive(overpaid, "overpaid", 125_000, 50)
		inTwo := invoice(CryptoAssetBtc, "in-two", 100_000, 40)
		receive(inTwo, "in-two-1", 60_000, 24)
		receive(inTwo, "in-two-2", 40_000, 16)
		refunded := invoice(CryptoAssetBtc, "refunded", 300_000, 120)
		receive(refunded, "refunded", 300_000, 120)
		invoice(CryptoAssetUsdcSolana, "usdc-kept", 40_000_301, 40)
		refundedUsdc := invoice(CryptoAssetUsdcSolana, "usdc-refunded", 3_000_302, 3)

		assets := []string{CryptoAssetBtc, CryptoAssetUsdcSolana}
		before := GetPayinCreditedTotals(ctx, assets, start, time.Time{})
		connect.AssertEqual(t, before[CryptoAssetBtc].AmountAtomic.String(), "500000")
		connect.AssertEqual(t, before[CryptoAssetUsdcSolana].AmountAtomic.String(), "43000603")

		refund(refunded)
		refund(refundedUsdc)
		totals := GetPayinCreditedTotals(ctx, assets, start, time.Time{})
		connect.AssertEqual(t, totals[CryptoAssetBtc].AmountAtomic.String(), "200000")
		connect.AssertEqual(t, totals[CryptoAssetBtc].UsdValueNanoCents.Int64(), UsdToNanoCents(80))
		connect.AssertEqual(t, totals[CryptoAssetBtc].Count, int64(3))
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].AmountAtomic.String(), "40000301")
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].Count, int64(1))
	})
}

// An invoice made before the start belongs to the time before it: its payment is
// no pay-in of the window however late it comes, not even after a new quote, in
// a coin or in USDC. The payment of one made at the start is.
func TestPayinCreditedTotalsLeavesInvoicesMadeBeforeTheStart(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		start := time.Date(2031, 1, 6, 0, 0, 0, 0, time.UTC)
		paidAt := start.Add(time.Hour)
		pay := func(asset string, key string, amountAtomic int64, madeAt time.Time) {
			intent := &CryptoPaymentIntent{
				IntentId:                 server.NewId(),
				StatusTokenHash:          []byte("synthetic-status-token-hash-" + key),
				Asset:                    asset,
				Delivery:                 CryptoDeliveryCode,
				Item:                     "data_1tib",
				PriceUsdNanoCents:        UsdToNanoCents(40),
				RegularPriceUsdNanoCents: UsdToNanoCents(40),
				Address:                  "synthetic-address-" + key,
				AmountAtomic:             amountAtomic,
				RateUsd:                  1,
				// quoted again after the start
				QuotedAt:   start.Add(time.Minute),
				ExpiresAt:  start.Add(2 * time.Hour),
				CreateTime: madeAt,
			}
			if asset == CryptoAssetUsdcSolana {
				intent.SolanaReference = &key
			}
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, CreateCryptoPaymentIntentInTx(tx, ctx, intent), true)
				connect.AssertEqual(t, MarkCryptoPaymentIntentCreditedInTx(tx, ctx, intent.IntentId, paidAt, intent.PriceUsdNanoCents), true)
			})
			if asset != CryptoAssetUsdcSolana {
				inserted, _ := UpsertCryptoPaymentReceiptInConn(nil, ctx, &CryptoPaymentReceipt{
					Asset: asset, TxId: "payin-" + key, OutputKey: "0", IntentId: &intent.IntentId, Address: intent.Address,
					AmountAtomic: amountAtomic, Confirmations: 1, FirstSeenAt: paidAt, State: CryptoReceiptStateCredited,
				})
				connect.AssertEqual(t, inserted, true)
			}
		}
		pay(CryptoAssetBtc, "btc-made-before", 300_000, start.Add(-time.Minute))
		pay(CryptoAssetBtc, "btc-made-at-start", 100_000, start)
		pay(CryptoAssetUsdcSolana, "usdc-made-before", 3_000_302, start.Add(-time.Minute))
		pay(CryptoAssetUsdcSolana, "usdc-made-at-start", 40_000_301, start)

		totals := GetPayinCreditedTotals(ctx, []string{CryptoAssetBtc, CryptoAssetUsdcSolana}, start, time.Time{})
		connect.AssertEqual(t, totals[CryptoAssetBtc].AmountAtomic.String(), "100000")
		connect.AssertEqual(t, totals[CryptoAssetBtc].Count, int64(1))
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].AmountAtomic.String(), "40000301")
		connect.AssertEqual(t, totals[CryptoAssetUsdcSolana].Count, int64(1))
	})
}
