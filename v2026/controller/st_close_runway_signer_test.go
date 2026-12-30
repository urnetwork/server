package controller

// The signers' runway read from the gas journal and the chain, as a report on
// this process's settlement reads it.

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	stCloseRunwaySignerTestEpochTransactions = 4
	// signed for 0.05 TAO each, and paid 0.005
	stCloseRunwaySignerTestGasLimit    = 1_000_000
	stCloseRunwaySignerTestFeeCapWei   = 50_000_000_000
	stCloseRunwaySignerTestGasUsed     = 200_000
	stCloseRunwaySignerTestGasPriceWei = 25_000_000_000
)

// The report of a deposit signer that holds balanceWei and has sent four
// transactions in each of the trailing epochs, all final.
func stCloseRunwaySignerTestReport(t testing.TB, balanceWei *big.Int) *stCloseHorizonReport {
	t.Helper()
	ctx := t.Context()
	key, err := crypto.HexToECDSA(strings.Repeat("6", 64))
	if err != nil {
		t.Fatal(err)
	}
	cfg := stTransactionReconcileConfig()
	cfg.DepositKey = key
	from := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	fixture := &stTransactionReconcileRPC{t: t, finalizedBlock: 100, receipts: map[string]*types.Receipt{}, balanceWei: balanceWei}
	const block = 99
	for i := range stCloseRunwayBurnEpochs * stCloseRunwaySignerTestEpochTransactions {
		intent := model.ReserveStTransactionIntent(
			ctx, fmt.Sprintf("runway-%d", i), cfg.Profile, cfg.DeploymentId, cfg.DeploymentKey(), cfg.ChainId,
			"0x"+hex.EncodeToString(cfg.GenesisHash[:]), from, "0x"+strings.Repeat("3", 40), "0x"+strings.Repeat("4", 64), []byte{byte(i)}, uint64(i),
		)
		txHash := fmt.Sprintf("0x%064x", 0xfeed0000+i)
		tip, feeCap := "1", fmt.Sprint(stCloseRunwaySignerTestFeeCapWei)
		model.AddStTransactionAttempt(ctx, &model.StTransactionAttempt{
			IntentId: intent.IntentId, Attempt: 1, Kind: model.StTxAttemptExecution, TxHash: txHash,
			RawTransaction: []byte{byte(i)}, GasLimit: stCloseRunwaySignerTestGasLimit, GasTipCap: &tip, GasFeeCap: &feeCap,
		})
		model.MarkStTransactionBroadcast(ctx, intent.IntentId, 1)
		model.MarkStTransactionFinalized(ctx, intent.IntentId, 1, txHash, block, stTransactionReconcileBlockHash(block).Hex())
		fixture.receipts[txHash] = &types.Receipt{
			Type: types.DynamicFeeTxType, TxHash: common.HexToHash(txHash), BlockHash: stTransactionReconcileBlockHash(block),
			BlockNumber: big.NewInt(block), Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: stCloseRunwaySignerTestGasUsed,
			GasUsed: stCloseRunwaySignerTestGasUsed, EffectiveGasPrice: big.NewInt(stCloseRunwaySignerTestGasPriceWei), Logs: []*types.Log{},
		}
	}
	client, _ := newStTransactionReconcileClient(t, fixture, cfg)
	state := &StEpochState{Epoch: 7, PendingEpoch: 7, TEpochBlocks: 50_400}
	report, err := stCloseHorizonReadFrom(server.NowUtc().Add(time.Minute), &stCloseHorizonSources{
		runway: stCloseRunwaySourcesFor(ctx, client, cfg, state),
	})
	if _, ok := report.runway[StCloseRunwayDepositSignerTao]; !ok {
		t.Fatalf("the deposit signer has no runway: %v", err)
	}
	return report
}

// The root cause: a signer's burn counted each transaction at the highest fee it
// was signed for, many times what it paid, so a signer that could pay for many
// epochs read as fewer than the three that warn. The runway counts what the
// transactions paid, by their receipts.
func TestStCloseRunwaySignerPaysWhatItsTransactionsCost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		report := stCloseRunwaySignerTestReport(t, stCloseRunwayTestTao(0.5))
		// 0.5 TAO at four transactions of 0.005 TAO an epoch
		if epochs := report.runway[StCloseRunwayDepositSignerTao]; !stCloseRunwayTestNear(epochs, 25) {
			t.Fatalf("the deposit signer pays for %v epochs, want 25", epochs)
		}
	})
}
