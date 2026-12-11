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
