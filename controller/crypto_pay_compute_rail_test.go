// The fake crypto rail (sidecar's computetest.FakeCryptoRail, INTEGRATION-SECOND-PASS.md section 4) is the coin side
// server's real Monero client reads, wire for wire: the client's digest, the wallet's network check, a subaddress issued
// and seen by the lookahead check, a payment in the pool then mined with its confirmations, the daemon's heights, a
// reorg that mines the payment again at a new height (the rail's second read of one invoice), and a payment orphaned
// out of the wallet, which the client reads as gone. What TIER-6 runs server's scanner and reconciler against.

package controller

import (
	"context"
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
