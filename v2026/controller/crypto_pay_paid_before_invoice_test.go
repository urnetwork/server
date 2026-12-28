package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The bound of an ETH or SOL payment to its invoice: a payment whose chain
// time is more than the tolerance before the invoice was made is not the
// invoice's; one within the tolerance, or after, is; a payment with no chain
// time, to an address no invoice was given, or of a coin whose reader never
// reports one from before its invoice (the block readers, the wallet
// daemons) is not judged. The scan's DB tests
// (TestCryptoEthereumPaymentFromBeforeTheInvoiceIsNotItsPayment,
// TestCryptoSolanaPaymentFromBeforeTheInvoiceIsNotItsPayment) read it
// through the readers.
func TestCryptoPaidBeforeInvoiceBound(t *testing.T) {
	made := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	index := uint64(7)
	intents := map[int64]*model.CryptoPaymentIntent{
		7: {IntentId: server.NewId(), CreateTime: made},
	}
	cases := []struct {
		asset     string
		timestamp time.Time
		index     *uint64
		before    bool
	}{
		{asset: model.CryptoAssetEth, timestamp: made.Add(-cryptoPaidBeforeInvoiceTolerance - time.Second), index: &index, before: true},
		{asset: model.CryptoAssetSol, timestamp: made.Add(-30 * 24 * time.Hour), index: &index, before: true},
		{asset: model.CryptoAssetEth, timestamp: made.Add(-cryptoPaidBeforeInvoiceTolerance), index: &index, before: false},
		{asset: model.CryptoAssetSol, timestamp: made.Add(-time.Minute), index: &index, before: false},
		{asset: model.CryptoAssetEth, timestamp: made.Add(time.Minute), index: &index, before: false},
		{asset: model.CryptoAssetSol, timestamp: time.Time{}, index: &index, before: false},
		{asset: model.CryptoAssetEth, timestamp: made.Add(-30 * 24 * time.Hour), index: nil, before: false},
		{asset: model.CryptoAssetBtc, timestamp: made.Add(-30 * 24 * time.Hour), index: &index, before: false},
		{asset: model.CryptoAssetXmr, timestamp: made.Add(-30 * 24 * time.Hour), index: &index, before: false},
	}
	for _, c := range cases {
		receipt := &cryptoWalletReceipt{TxId: "synthetic", AddressIndex: c.index, Timestamp: c.timestamp}
		if got := cryptoPaidBeforeInvoice(c.asset, receipt, intents); got != c.before {
			t.Errorf("%s paid at %s to index %v of an invoice made at %s: before = %t, want %t", c.asset, c.timestamp, c.index, made, got, c.before)
		}
	}
	other := uint64(8)
	if cryptoPaidBeforeInvoice(model.CryptoAssetEth, &cryptoWalletReceipt{AddressIndex: &other, Timestamp: made.Add(-30 * 24 * time.Hour)}, intents) {
		t.Error("a payment to an address no invoice was given was judged against an invoice")
	}
}
