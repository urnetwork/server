// The fake crypto rail (sidecar's computetest.FakeCryptoRail, INTEGRATION-SECOND-PASS.md section 4) is the coin side
// server's real Monero client reads, wire for wire: the client's digest, the wallet's network check, a subaddress issued
// and seen by the lookahead check, a payment in the pool then mined with its confirmations, the daemon's heights, a
// reorg that mines the payment again at a new height (the rail's second read of one invoice), and a payment orphaned
// out of the wallet, which the client reads as gone. What TIER-6 runs server's scanner and reconciler against.

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Use the Monero client against the local wallet to check the invoice flow.
func TestCryptoComputeRailServesTheMoneroClient(t *testing.T) {
	rail := computetest.NewFakeCryptoRail(nil, sidecartest.NewFakeClock(server.NowUtc()))
	defer rail.Close()
	settings := rail.Settings()
	wallet := newMoneroWallet(&cryptoWalletSettings{
		Asset:          model.CryptoAssetXmr,
		WalletRpcUrl:   rail.WalletRpcUrl(),
		WalletRpcUser:  settings.User,
		WalletRpcPass:  settings.Password,
		PrimaryAddress: rail.PrimaryAddress(),
		WalletPassword: "synthetic-wallet-file-password",
		NodeRpcUrl:     rail.NodeRpcUrl(),
		NodeRpcUser:    settings.User,
		NodeRpcPass:    settings.Password,
	}, &CryptoPayAssetConfig{Network: cryptoNetworkStagenet})
	ctx := context.Background()

	connect.AssertEqual(t, wallet.CheckNetwork(ctx), nil)
	address, index, err := wallet.NewAddress(ctx, "synthetic-pool")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, index, uint64(1))
	connect.AssertEqual(t, wallet.EnsureLookahead(ctx, index, address), nil)

	txId, err := rail.Pay(address, 41_000_000_000)
	connect.AssertEqual(t, err, nil)
	receipts, walletHeight, err := wallet.IncomingSince(ctx, 0)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, walletHeight, uint64(999))
	connect.AssertEqual(t, len(receipts), 1)
	connect.AssertEqual(t, receipts[0].TxId, txId)
	connect.AssertEqual(t, receipts[0].BlockHeight, uint64(0))
	connect.AssertEqual(t, *receipts[0].AddressIndex, index)
	connect.AssertEqual(t, receipts[0].AmountAtomic, uint64(41_000_000_000))

	rail.Mine(1)
	receipts, walletHeight, err = wallet.IncomingSince(ctx, 1000)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, walletHeight, uint64(1000))
	connect.AssertEqual(t, len(receipts), 1)
	connect.AssertEqual(t, receipts[0].BlockHeight, uint64(1000))
	connect.AssertEqual(t, receipts[0].Confirmations, uint64(1))
	nodeWallet, node, network, err := wallet.Heights(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, [3]uint64{nodeWallet, node, network}, [3]uint64{1000, 1000, 1000})

	// a reorg: back to the pool, then mined again higher, where a scanner from past the old block reads it again
	connect.AssertEqual(t, rail.Reorg(txId), nil)
	rail.Mine(3)
	receipts, _, err = wallet.IncomingSince(ctx, 1001)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(receipts), 1)
	connect.AssertEqual(t, receipts[0].BlockHeight, uint64(1001))
	connect.AssertEqual(t, receipts[0].Confirmations, uint64(3))
	again, found, err := wallet.Transaction(ctx, txId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, found, true)
	connect.AssertEqual(t, len(again), 1)

	// orphaned: the wallet no longer has it
	rail.Mine(20)
	connect.AssertEqual(t, rail.Orphan(txId), nil)
	_, found, err = wallet.Transaction(ctx, txId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, found, false)
	receipts, _, err = wallet.IncomingSince(ctx, 0)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(receipts), 0)
}

// Zcash's two daemons to the real client: a unified address of the network, issued once and derived again at its index,
// a payment unmined, mined to its credit depth, read a second time at a new height after a reorg, and gone once orphaned.
func TestCryptoComputeRailServesTheZcashClient(t *testing.T) {
	rail := computetest.NewFakeZcashRail(nil, sidecartest.NewFakeClock(server.NowUtc()))
	defer rail.Close()
	t.Cleanup(server.Vault.PushSimpleResource("zcash.yml", []byte(rail.VaultYaml())))
	settings, err := cryptoWalletSettingsFromVault(model.CryptoAssetZec)
	connect.AssertEqual(t, err, nil)
	wallet := newZcashWallet(settings, &CryptoPayAssetConfig{Network: cryptoNetworkTestnet})
	ctx := context.Background()

	connect.AssertEqual(t, wallet.CheckNetwork(ctx), nil)
	address, index, err := wallet.NewAddress(ctx, "synthetic-pool")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, wallet.CheckAddress(ctx, index, address), nil)
	txId, err := rail.Pay(address, 199_000_000)
	connect.AssertEqual(t, err, nil)
	receipts, _, err := wallet.IncomingSince(ctx, 0)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(receipts), 1)
	connect.AssertEqual(t, receipts[0].BlockHeight, uint64(0))
	connect.AssertEqual(t, receipts[0].AmountAtomic, uint64(199_000_000))
	connect.AssertEqual(t, *receipts[0].AddressIndex, index)

	rail.Mine(10)
	receipts, walletHeight, err := wallet.IncomingSince(ctx, 2001)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, walletHeight, uint64(2010))
	connect.AssertEqual(t, len(receipts), 1)
	connect.AssertEqual(t, receipts[0].Confirmations, uint64(10))
	connect.AssertEqual(t, rail.Reorg(txId), nil)
	rail.Mine(10)
	again, found, err := wallet.Transaction(ctx, txId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, found, true)
	connect.AssertEqual(t, again[0].BlockHeight, uint64(2011))
	connect.AssertEqual(t, again[0].AmountAtomic, uint64(199_000_000))
	connect.AssertEqual(t, again[0].OutputKey, receipts[0].OutputKey)
	zecdHeight, node, network, err := wallet.Heights(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, [3]uint64{zecdHeight, node, network}, [3]uint64{2020, 2020, 2020})
	connect.AssertEqual(t, rail.Orphan(txId), nil)
	_, found, err = wallet.Transaction(ctx, txId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, found, false)
	connect.AssertEqual(t, rail.Unscripted(), nil)
}

// The rates' pages as the real sources' readers parse them.
func TestCryptoComputeRailServesTheRates(t *testing.T) {
	rates := computetest.NewFakeCryptoRates(map[string]float64{"XMR": 200}, sidecartest.NewFakeClock(server.NowUtc()))
	defer rates.Close()
	kraken, coingecko := cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl
	cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl = rates.Url(), rates.Url()
	defer func() { cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl = kraken, coingecko }()
	for _, fetch := range []cryptoRateFetch{krakenFetchRate, coingeckoFetchRate} {
		usd, _, err := fetch(context.Background(), model.CryptoAssetXmr)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, usd, 200.0)
	}
	connect.AssertEqual(t, rates.Unscripted(), nil)
}

// A USDC delivery reads as the webhook's transaction: the invoice's recipient, reference and amount.
func TestCryptoComputeRailDeliversUsdc(t *testing.T) {
	rail := computetest.NewFakeUsdcRail(computetest.DefaultFakeUsdcRailSettings(solanaUsdcMint), sidecartest.NewFakeClock(server.NowUtc()))
	t.Cleanup(server.Vault.PushSimpleResource("helius.yml", []byte(rail.VaultYaml())))
	received := []*SolanaTransaction{}
	webhook := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := VerifyHeliusBody(nil, request)
		if err != nil {
			t.Error(err)
			return
		}
		transactions := []*SolanaTransaction{}
		if err := json.NewDecoder(body).Decode(&transactions); err != nil {
			t.Error(err)
		}
		received = append(received, transactions...)
	}))
	defer webhook.Close()
	signature, err := rail.Pay(solanaPaymentRecipient(), "synthetic-reference", 25_000_000)
	connect.AssertEqual(t, err, nil)
	for range 2 {
		status, err := rail.Deliver(context.Background(), nil, webhook.URL, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status, http.StatusOK)
	}
	connect.AssertEqual(t, len(received), 2)
	connect.AssertEqual(t, received[1].Signature, signature)
	connect.AssertEqual(t, received[1].TokenTransfers[0].Mint, solanaUsdcMint)
	connect.AssertEqual(t, received[1].TokenTransfers[0].ToUserAccount, solanaPaymentRecipient())
	connect.AssertEqual(t, received[1].TokenTransfers[0].TokenAmount, 25.0)
	connect.AssertEqual(t, received[1].AccountData[2].Account, "synthetic-reference")
}
