//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-1's purchase in Monero, through an invoice, a scan and a reorganization of the chain.

package sidecare2e

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/taskworker/work"
)

// Monero alone is sold, as config/main's crypto_pay.yml sells it, on the stand-in's network.
const userPay1CoinPolicy = `
crypto_pay:
  assets:
    xmr:
      enabled: true
      network: stagenet
      credit_confirmations: 1
      final_confirmations: 10
      reorg_window_blocks: 10
      rate_sources: [kraken, coingecko]
  address_pool_target: 2
`

const (
	userPay1CoinUsd = 200
	// $5 at $200 a coin and the quote's half percent
	userPay1CoinAmount      = "0.025125"
	userPay1CoinAtomicUnits = 1_000_000_000_000
)

// Gives this build Dana's purchase in Monero. See the file's comment.
func init() {
	newUserPay1Coin = func(t *testing.T) func(context.Context, *computeLedgerStripeFixture, *sidecar.ComputeClient, *sidecar.ComputeClient, func() *sidecar.ComputeInvoice) {
		t.Cleanup(server.Config.PushSimpleResource("crypto_pay.yml", []byte(userPay1CoinPolicy)))
		return payUserPay1Coin
	}
}

// Dana takes an invoice in Monero and pays it once from her own wallet. The taskworker's scan credits it at its first
// confirmation, and reads it again after a reorg mines it a second time.
func payUserPay1Coin(ctx context.Context, world *computeLedgerStripeFixture, dana, cleo *sidecar.ComputeClient, take func() *sidecar.ComputeInvoice) {
	t := world.t
	t.Helper()
	rail := computetest.NewFakeCryptoRail(nil, sidecar.RealClock{})
	defer rail.Close()
	defer server.Vault.PushSimpleResource("monero.yml", []byte(rail.VaultYaml()))()
	rates := computetest.NewFakeCryptoRates(map[string]float64{"XMR": userPay1CoinUsd}, sidecar.RealClock{})
	defer rates.Close()
	restoreRates, err := controller.Testing_UseLoopbackCryptoRates(rates.Url())
	if err != nil {
		t.Fatal(err)
	}
	defer restoreRates()

	worker := session.NewLocalClientSession(ctx, "", nil)
	defer worker.Cancel()
	scan := func(step string, credited int) {
		t.Helper()
		result, err := work.CryptoPaymentScan(&work.CryptoPaymentScanArgs{Asset: model.CryptoAssetXmr}, worker)
		if err != nil || !result.Configured || result.Error != "" || result.CreditErrored != 0 || result.Reviewed != 0 || result.Orphaned != 0 ||
			result.Credited != credited {
			t.Fatalf("the scan %s: %+v, %v; want %d credited", step, result, err, credited)
		}
	}
	refill, err := work.CryptoAddressRefill(&work.CryptoAddressRefillArgs{Asset: model.CryptoAssetXmr}, worker)
	if err != nil || !refill.Configured || refill.Error != "" || refill.Added != 2 {
		t.Fatalf("fill the pool of Monero addresses: %+v, %v", refill, err)
	}
	scan("before any payment", 0)

	refused := &sidecar.SidecarApiError{}
	if invoice, err := cleo.Invoice(ctx, userPay1CoinCredits, model.CryptoAssetXmr); !errors.As(err, &refused) || refused.Code != sidecar.ComputeRefusalMayNotBuy {
		t.Fatalf("a Member asked for the Team's invoice: %+v, %v", invoice, err)
	}
	before, err := dana.Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	invoice := take()
	if invoice.Network != "monero" || invoice.Amount != userPay1CoinAmount || invoice.Memo != "" || !invoice.ExpiresAt.After(server.NowUtc()) {
		t.Fatalf("the invoice for $%d at $%d a coin: %+v", userPay1CoinCredits, userPay1CoinUsd, invoice)
	}
	coins, ok := new(big.Rat).SetString(invoice.Amount)
	if !ok {
		t.Fatalf("the invoice's amount: %q", invoice.Amount)
	}
	atomic := coins.Mul(coins, new(big.Rat).SetInt64(userPay1CoinAtomicUnits))
	if !atomic.IsInt() {
		t.Fatalf("the invoice's amount is finer than the coin: %q", invoice.Amount)
	}
	txId, err := rail.Pay(invoice.Address, atomic.Num().Uint64())
	if err != nil {
		t.Fatalf("pay the invoice's address: %v", err)
	}

	month := world.clock.Now().UTC().Format("2006-01")
	check := func(step string, want int64) {
		t.Helper()
		balance, err := dana.Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != before.BalanceNanoUsd+want {
			t.Fatalf("the balance %s: %+v, %v; want %d more than %d", step, balance, err, want, before.BalanceNanoUsd)
		}
		statement, err := dana.Statement(ctx, month)
		if err != nil {
			t.Fatal(err)
		}
		var credited int64
		for _, lot := range statement.Lots {
			if lot.Market == sidecar.ComputeMarketCrypto {
				if lot.Kind != sidecar.ComputeLotKindPurchase || lot.RemainingNanoUsd != lot.AmountNanoUsd || lot.ReversedTime != nil || lot.AmountNanoUsd != want {
					t.Fatalf("the invoice's lot %s: %+v", step, lot)
				}
				credited += lot.AmountNanoUsd
			}
		}
		if credited != want {
			t.Fatalf("the statement %s lists %d by crypto, want %d", step, credited, want)
		}
	}
	scan("with the payment unconfirmed", 0)
	check("before the payment confirms", 0)
	rail.Mine(1)
	scan("at the first confirmation", 1)
	check("once the payment confirms", userPay1CoinCredits*computeLedgerCredit)
	if err := rail.Reorg(txId); err != nil {
		t.Fatal(err)
	}
	rail.Mine(10)
	scan("of the payment mined a second time", 0)
	check("after the chain mined the payment again", userPay1CoinCredits*computeLedgerCredit)
	if err := errors.Join(rail.Unscripted(), rates.Unscripted()); err != nil {
		t.Fatal(err)
	}
}
