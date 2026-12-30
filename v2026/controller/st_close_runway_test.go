package controller

import (
	"context"
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	stCloseRunwayTestLamportsPerSol = 1_000_000_000
	stCloseRunwayTestMicroPerUsdc   = 1_000_000
	stCloseRunwayTestWeiPerTao      = 1_000_000_000_000_000_000
)

// The funder at mainnet's conversion defaults: conversion.min_sol 0.06 SOL and
// max_bridge_fee_sol 0.05 SOL.
func stCloseRunwayTestFunder(usdc float64, sol float64, alpha int64) *stCloseRunwayFunder {
	return &stCloseRunwayFunder{
		usdcMicro: uint64(math.Round(usdc * stCloseRunwayTestMicroPerUsdc)), lamports: uint64(math.Round(sol * stCloseRunwayTestLamportsPerSol)), alphaRao: stCloseHorizonTestAlpha(alpha),
		minSolLamports: 60_000_000, maxBridgeFeeLamports: 50_000_000,
	}
}

func stCloseRunwayTestTao(tao float64) *big.Int {
	wei, _ := new(big.Float).Mul(big.NewFloat(tao), big.NewFloat(stCloseRunwayTestWeiPerTao)).Int(nil)
	return wei
}

// $1.00 an alpha: a swap paid 2,000 USDC for 10 TAO ($200 a TAO), and the pool
// prices alpha at 0.005 TAO.
var (
	stCloseRunwayTestSwap     = &model.StDemandSwapPrice{USDCMicro: 2_000 * stCloseRunwayTestMicroPerUsdc, TaoRao: 10_000_000_000}
	stCloseRunwayTestPriceWei = big.NewInt(5_000_000_000_000_000)
)

func stCloseRunwayTestNear(got float64, want float64) bool {
	return math.Abs(got-want) < 1e-9
}

// USDC buys alpha at the newest swap's USDC per TAO and the pool's TAO per
// alpha now; with the alpha the wallet already holds, it pays deposits at the
// epoch cap.
func TestStCloseRunwayUsdcEpochs(t *testing.T) {
	epochCap := stCloseHorizonTestAlpha(3_000)
	// 12,000 USDC buys 12,000 alpha, with 3,000 held: five deposits
	epochs, err := stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(12_000, 0, 3_000), stCloseRunwayTestSwap, stCloseRunwayTestPriceWei, epochCap)
	if err != nil || !stCloseRunwayTestNear(epochs, 5) {
		t.Fatal(epochs, err)
	}
	// TAO at $300: the same USDC buys a third less
	dearer := &model.StDemandSwapPrice{USDCMicro: 3_000 * stCloseRunwayTestMicroPerUsdc, TaoRao: 10_000_000_000}
	if epochs, err = stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(12_000, 0, 0), dearer, stCloseRunwayTestPriceWei, epochCap); err != nil || !stCloseRunwayTestNear(epochs, 8_000.0/3_000) {
		t.Fatal(epochs, err)
	}
	// an empty wallet has no runway
	if epochs, err = stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(0, 0, 0), stCloseRunwayTestSwap, stCloseRunwayTestPriceWei, epochCap); err != nil || epochs != 0 {
		t.Fatal(epochs, err)
	}
	// no swap recorded, a zero price or a zero cap cannot be priced
	for name, args := range map[string]struct {
		swap  *model.StDemandSwapPrice
		price *big.Int
		cap   *big.Int
	}{
		"no swap":     {nil, stCloseRunwayTestPriceWei, epochCap},
		"zero price":  {stCloseRunwayTestSwap, big.NewInt(0), epochCap},
		"zero cap":    {stCloseRunwayTestSwap, stCloseRunwayTestPriceWei, big.NewInt(0)},
		"swap no tao": {&model.StDemandSwapPrice{USDCMicro: 1}, stCloseRunwayTestPriceWei, epochCap},
	} {
		if _, err := stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(12_000, 0, 0), args.swap, args.price, args.cap); err == nil {
			t.Errorf("%s: priced", name)
		}
	}
}

// SOL pays conversions: none starts below conversion.min_sol, and each spends a
// swap and a bridge send, the mean of the newest sends or, with none recorded,
// the most the funder lets one cost.
func TestStCloseRunwaySolEpochs(t *testing.T) {
	// no send recorded: 0.05 + 0.001 + 0.006 = 0.057 SOL a conversion
	if epochs := stCloseRunwaySolEpochs(stCloseRunwayTestFunder(0, 0.06+3*0.057, 0), nil); !stCloseRunwayTestNear(epochs, 4) {
		t.Fatal(epochs)
	}
	// sends of 0.01 and 0.02 SOL: 0.015 + 0.006 = 0.021 SOL a conversion
	if epochs := stCloseRunwaySolEpochs(stCloseRunwayTestFunder(0, 0.06+0.021, 0), []uint64{10_000_000, 20_000_000}); !stCloseRunwayTestNear(epochs, 2) {
		t.Fatal(epochs)
	}
	// at the floor one more conversion can start; below it none
	if epochs := stCloseRunwaySolEpochs(stCloseRunwayTestFunder(0, 0.06, 0), nil); !stCloseRunwayTestNear(epochs, 1) {
		t.Fatal(epochs)
	}
	if epochs := stCloseRunwaySolEpochs(stCloseRunwayTestFunder(0, 0.059, 0), nil); epochs != 0 {
		t.Fatal(epochs)
	}
}

// A signer's TAO pays the gas its transactions charged over the trailing epochs,
// per epoch; with nothing charged its runway is unbounded.
func TestStCloseRunwaySignerEpochs(t *testing.T) {
	// 0.8 TAO charged over 4 epochs is 0.2 an epoch: 1 TAO lasts 5
	if epochs, err := stCloseRunwaySignerEpochs(stCloseRunwayTestTao(1), stCloseRunwayTestTao(0.8)); err != nil || !stCloseRunwayTestNear(epochs, 5) {
		t.Fatal(epochs, err)
	}
	if epochs, err := stCloseRunwaySignerEpochs(stCloseRunwayTestTao(1), big.NewInt(0)); err != nil || !math.IsInf(epochs, 1) {
		t.Fatal(epochs, err)
	}
	if _, err := stCloseRunwaySignerEpochs(nil, big.NewInt(1)); err == nil {
		t.Fatal("an unread balance has a runway")
	}
}

// Owner decision D7 (coordinator 2026-12-15): pre-fund four epochs, warn below
// three epochs of runway and page below one and a half. A full four-epoch
// prefund at the price the cap was set at, $0.958 an alpha, reads at least four
// epochs on every wallet, so it is green; with the make-up reserve of one cap
// on top, the funder reads five.
func TestStCloseRunwayFullPrefundReadsGreen(t *testing.T) {
	const warnBelow = 3.0
	const prefundEpochs = 4
	// $0.958 an alpha: a swap paid 958 USDC for 4 TAO, and the pool prices
	// alpha at 0.004 TAO
	swap := &model.StDemandSwapPrice{USDCMicro: 958 * stCloseRunwayTestMicroPerUsdc, TaoRao: 4_000_000_000}
	price := big.NewInt(4_000_000_000_000_000)
	epochCap := stCloseHorizonTestAlpha(3_000)
	// about 11,500 USDC: 4 x 3,000 alpha x $0.958 = 11,496
	usdc := float64(prefundEpochs) * 3_000 * 0.958
	epochs, err := stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(usdc, 0, 0), swap, price, epochCap)
	if err != nil || epochs < prefundEpochs-1e-9 || epochs <= warnBelow {
		t.Fatalf("funder_usdc after a %d-epoch prefund: %v %v", prefundEpochs, epochs, err)
	}
	if withReserve, err := stCloseRunwayUsdcEpochs(stCloseRunwayTestFunder(usdc, 0, 3_000), swap, price, epochCap); err != nil || !stCloseRunwayTestNear(withReserve, epochs+1) {
		t.Fatalf("funder_usdc with the one-cap reserve: %v %v", withReserve, err)
	}
	// SOL for four conversions at the most each may cost, above the floor
	if epochs := stCloseRunwaySolEpochs(stCloseRunwayTestFunder(0, 0.06+prefundEpochs*0.057, 0), nil); epochs < prefundEpochs || epochs <= warnBelow {
		t.Fatalf("funder_sol after a %d-epoch prefund: %v", prefundEpochs, epochs)
	}
	// TAO for four epochs of the trailing burn
	burn := stCloseRunwayTestTao(0.25)
	charged := new(big.Int).Mul(burn, big.NewInt(stCloseRunwayBurnEpochs))
	if epochs, err := stCloseRunwaySignerEpochs(new(big.Int).Mul(burn, big.NewInt(prefundEpochs)), charged); err != nil || epochs < prefundEpochs || epochs <= warnBelow {
		t.Fatalf("signer TAO after a %d-epoch prefund: %v %v", prefundEpochs, epochs, err)
	}
}

func stCloseRunwayTestReport() *stCloseHorizonReport {
	return &stCloseHorizonReport{runway: map[string]float64{}, highestFeeRunway: map[string]float64{}}
}

// Each signer sent one transaction, signed for 1.6 TAO, that paid 0.4.
func stCloseRunwayTestSources(funder *stCloseRunwayFunder) *stCloseRunwaySources {
	root := common.HexToAddress("0x" + strings.Repeat("11", 20))
	deposit := common.HexToAddress("0x" + strings.Repeat("22", 20))
	return &stCloseRunwaySources{
		funder:        func() (*stCloseRunwayFunder, error) { return funder, nil },
		lastSwap:      func() (*model.StDemandSwapPrice, error) { return stCloseRunwayTestSwap, nil },
		alphaPriceWei: func() (*big.Int, error) { return stCloseRunwayTestPriceWei, nil },
		bridgeSpends:  func() ([]uint64, error) { return nil, nil },
		signers:       []stCloseRunwaySigner{{StCloseRunwayRootSignerTao, root}, {StCloseRunwayDepositSignerTao, deposit}},
		balanceWei: func(address common.Address) (*big.Int, error) {
			if address == root {
				return stCloseRunwayTestTao(1), nil
			}
			return stCloseRunwayTestTao(0.5), nil
		},
		transactionsSince: func(common.Address, time.Time) ([]model.StSignerTransactionGas, error) {
			return []model.StSignerTransactionGas{{HighestFeeWei: stCloseRunwayTestTao(1.6), TxHash: "0x01"}}, nil
		},
		paidFeeWei:    func(string) (*big.Int, error) { return stCloseRunwayTestTao(0.4), nil },
		epochDuration: 7 * 24 * time.Hour,
	}
}

// The report reads each wallet on its own: one that fails or panics is left
// out and the others are served; the signers' burn is read over the trailing
// stCloseRunwayBurnEpochs epochs.
func TestStCloseRunwayRead(t *testing.T) {
	now := time.Unix(1_797_000_000, 0).UTC()
	sources := stCloseRunwayTestSources(stCloseRunwayTestFunder(12_000, 0.06+0.057, 3_000))
	var since time.Time
	transactionsSince := sources.transactionsSince
	sources.transactionsSince = func(address common.Address, at time.Time) ([]model.StSignerTransactionGas, error) {
		since = at
		return transactionsSince(address, at)
	}
	report := stCloseRunwayTestReport()
	if err := stCloseRunwayRead(report, now, sources, stCloseHorizonTestAlpha(3_000)); err != nil {
		t.Fatal(err)
	}
	// 0.4 TAO over 4 epochs: 1 TAO is 10 epochs, 0.5 TAO 5
	want := map[string]float64{StCloseRunwayFunderUsdc: 5, StCloseRunwayFunderSol: 2, StCloseRunwayRootSignerTao: 10, StCloseRunwayDepositSignerTao: 5}
	for wallet, epochs := range want {
		if got, ok := report.runway[wallet]; !ok || !stCloseRunwayTestNear(got, epochs) {
			t.Errorf("%s: %v, want %v", wallet, got, epochs)
		}
	}
	// at the highest fees, 1.6 TAO over 4 epochs: 1 TAO is 2.5 epochs, 0.5 TAO
	// 1.25, and the funder has no such figure
	if len(report.highestFeeRunway) != 2 || !stCloseRunwayTestNear(report.highestFeeRunway[StCloseRunwayRootSignerTao], 2.5) || !stCloseRunwayTestNear(report.highestFeeRunway[StCloseRunwayDepositSignerTao], 1.25) {
		t.Errorf("at the highest fees: %v", report.highestFeeRunway)
	}
	if !since.Equal(now.Add(-4 * 7 * 24 * time.Hour)) {
		t.Errorf("burn read since %s", since)
	}

	// the epoch cap unread: no USDC runway, but SOL and the signers are served
	report = stCloseRunwayTestReport()
	err := stCloseRunwayRead(report, now, sources, nil)
	if err == nil || !strings.Contains(err.Error(), "funder_usdc") {
		t.Fatal(err)
	}
	if _, ok := report.runway[StCloseRunwayFunderUsdc]; ok || len(report.runway) != 3 {
		t.Fatalf("%v", report.runway)
	}

	// a funder that cannot be read, and a balance reader that panics for one
	// signer: only the deposit signer is served
	sources.funder = func() (*stCloseRunwayFunder, error) { return nil, errors.New("solana rpc unavailable") }
	balance := sources.balanceWei
	sources.balanceWei = func(address common.Address) (*big.Int, error) {
		if address == sources.signers[0].address {
			panic("rpc client panicked")
		}
		return balance(address)
	}
	report = stCloseRunwayTestReport()
	err = stCloseRunwayRead(report, now, sources, stCloseHorizonTestAlpha(3_000))
	if err == nil || !strings.Contains(err.Error(), "solana rpc unavailable") || !strings.Contains(err.Error(), "rpc client panicked") {
		t.Fatal(err)
	}
	if len(report.runway) != 1 || !stCloseRunwayTestNear(report.runway[StCloseRunwayDepositSignerTao], 5) {
		t.Fatalf("%v", report.runway)
	}

	// no funder configured: only the signers, and no error
	sources = stCloseRunwayTestSources(nil)
	report = stCloseRunwayTestReport()
	if err := stCloseRunwayRead(report, now, sources, stCloseHorizonTestAlpha(3_000)); err != nil || len(report.runway) != 2 {
		t.Fatalf("%v %v", report.runway, err)
	}
}

// Four epochs of four transactions, each signed for 0.05 TAO and paid 0.005. At
// 0.5 TAO a signer is covered on both figures. Below one epoch's highest fees
// only that figure says so: the balance still pays for many epochs.
func TestStCloseRunwaySignerCoversAnEpochsHighestFees(t *testing.T) {
	for _, c := range []struct {
		balance          float64
		epochs           float64
		highestFeeEpochs float64
	}{
		{0.5, 25, 2.5},
		{0.2, 10, 1},
		{0.19, 9.5, 0.95},
	} {
		sources := stCloseRunwayTestSources(nil)
		sources.signers = sources.signers[1:]
		sources.balanceWei = func(common.Address) (*big.Int, error) { return stCloseRunwayTestTao(c.balance), nil }
		sources.transactionsSince = func(common.Address, time.Time) ([]model.StSignerTransactionGas, error) {
			return slices.Repeat([]model.StSignerTransactionGas{{HighestFeeWei: stCloseRunwayTestTao(0.05), TxHash: "0x01"}}, 16), nil
		}
		sources.paidFeeWei = func(string) (*big.Int, error) { return stCloseRunwayTestTao(0.005), nil }
		report := stCloseRunwayTestReport()
		if err := stCloseRunwayRead(report, time.Unix(1_797_000_000, 0), sources, nil); err != nil {
			t.Fatal(err)
		}
		epochs, highestFeeEpochs := report.runway[StCloseRunwayDepositSignerTao], report.highestFeeRunway[StCloseRunwayDepositSignerTao]
		if !stCloseRunwayTestNear(epochs, c.epochs) || !stCloseRunwayTestNear(highestFeeEpochs, c.highestFeeEpochs) {
			t.Errorf("%v TAO: %v epochs, %v at the highest fees, want %v and %v", c.balance, epochs, highestFeeEpochs, c.epochs, c.highestFeeEpochs)
		}
	}
}

// A transaction costs its recorded fee, else its receipt's, else its highest:
// one that is not final has no receipt to read, and one whose receipt cannot be
// read is served at its highest fee with the error.
func TestStCloseRunwaySignerGas(t *testing.T) {
	wei := func(value int64) *big.Int { return big.NewInt(value) }
	reads := []string{}
	paid := func(txHash string) (*big.Int, error) {
		reads = append(reads, txHash)
		if txHash == "0x02" {
			return wei(20), nil
		}
		return nil, errors.New("no final receipt")
	}
	transactions := []model.StSignerTransactionGas{
		{RecordedFeeWei: wei(1), HighestFeeWei: wei(1000), TxHash: "0x01"},
		{HighestFeeWei: wei(1000), TxHash: "0x02"},
		{HighestFeeWei: wei(1000)},
	}
	cost, highest, err := stCloseRunwaySignerGas(transactions, paid)
	if err != nil || cost.Int64() != 1021 || highest.Int64() != 3000 || !slices.Equal(reads, []string{"0x02"}) {
		t.Fatalf("cost %v, highest %v, reads %v: %v", cost, highest, reads, err)
	}
	transactions = append(transactions, model.StSignerTransactionGas{HighestFeeWei: wei(1000), TxHash: "0x03"}, model.StSignerTransactionGas{HighestFeeWei: wei(1000), TxHash: "0x04"})
	cost, highest, err = stCloseRunwaySignerGas(transactions, paid)
	if cost.Int64() != 3021 || highest.Int64() != 5000 || err == nil || !strings.Contains(err.Error(), "2 of 5 transactions") || !strings.Contains(err.Error(), "no final receipt") {
		t.Fatalf("cost %v, highest %v: %v", cost, highest, err)
	}
	if cost, highest, err := stCloseRunwaySignerGas(nil, paid); err != nil || cost.Sign() != 0 || highest.Sign() != 0 {
		t.Fatalf("cost %v, highest %v without transactions: %v", cost, highest, err)
	}
}

// A process reads each receipt once, asks again for one it could not read, and
// gives a report's receipts one time limit together.
func TestStCloseRunwayPaidFeesAreReadOnce(t *testing.T) {
	fees := &stCloseRunwayPaidFees{txHashFeeWeis: map[string]*big.Int{}}
	readCounts := map[string]int{}
	deadlines := []time.Time{}
	unread := true
	read := func(ctx context.Context, txHash string) (*big.Int, error) {
		readCounts[txHash] += 1
		deadline, ok := ctx.Deadline()
		if !ok || stCloseRunwayReceiptsTimeout < time.Until(deadline) {
			t.Errorf("%s is read until %v", txHash, deadline)
		}
		deadlines = append(deadlines, deadline)
		if txHash == "0x02" && unread {
			return nil, errors.New("endpoint unavailable")
		}
		return big.NewInt(int64(len(txHash))), nil
	}
	report := fees.reader(t.Context(), read)
	for _, txHash := range []string{"0x01", "0x02", "0x01"} {
		if _, err := report(txHash); (err != nil) != (txHash == "0x02") {
			t.Fatalf("%s: %v", txHash, err)
		}
	}
	if len(deadlines) != 2 || !deadlines[0].Equal(deadlines[1]) {
		t.Errorf("one report reads until %v", deadlines)
	}
	unread = false
	report = fees.reader(t.Context(), read)
	for _, txHash := range []string{"0x01", "0x02", "0x02"} {
		if feeWei, err := report(txHash); err != nil || feeWei.Int64() != 4 {
			t.Fatalf("%s: %v %v", txHash, feeWei, err)
		}
	}
	if readCounts["0x01"] != 1 || readCounts["0x02"] != 2 {
		t.Errorf("reads: %v", readCounts)
	}
	// nothing is read once the report has ended, but a kept fee is served
	ended, end := context.WithCancel(t.Context())
	end()
	report = fees.reader(ended, read)
	if _, err := report("0x03"); err == nil || readCounts["0x03"] != 0 {
		t.Errorf("a receipt was read after the report: %v", err)
	}
	if feeWei, err := report("0x01"); err != nil || feeWei.Int64() != 4 {
		t.Errorf("a kept fee: %v %v", feeWei, err)
	}
}

// The fee is the gas used at the price paid. An endpoint that no longer has the
// receipt passes the read on, and with none that has it there is no fee.
func TestStCloseRunwayPaidFeeAsksTheNextEndpoint(t *testing.T) {
	txHash := "0x" + strings.Repeat("7", 64)
	receipt := &types.Receipt{
		Type: types.DynamicFeeTxType, TxHash: common.HexToHash(txHash), BlockHash: stTransactionReconcileBlockHash(99),
		BlockNumber: big.NewInt(99), Status: types.ReceiptStatusFailed, CumulativeGasUsed: 200_000, GasUsed: 200_000,
		EffectiveGasPrice: big.NewInt(25_000_000_000), Logs: []*types.Log{},
	}
	pruned, _ := newStTransactionReconcileClient(t, &stTransactionReconcileRPC{t: t, finalizedBlock: 100}, stTransactionReconcileConfig())
	archive, _ := newStTransactionReconcileClient(t, &stTransactionReconcileRPC{t: t, finalizedBlock: 100, receipts: map[string]*types.Receipt{txHash: receipt}}, stTransactionReconcileConfig())
	if feeWei, err := pruned.readTransactionPaidFeeWei(t.Context(), txHash); err == nil {
		t.Fatalf("a missing receipt has the fee %v", feeWei)
	}
	pruned.cfg.RpcUrls = append(pruned.cfg.RpcUrls, archive.cfg.RpcUrls...)
	maps.Copy(pruned.clients, archive.clients)
	if feeWei, err := pruned.readTransactionPaidFeeWei(t.Context(), txHash); err != nil || feeWei.Int64() != 5_000_000_000_000_000 {
		t.Fatalf("the next endpoint's fee: %v %v", feeWei, err)
	}
}

// Replaces the sources a report reads and its read timeout for one test.
func stCloseRunwayTestSourcesOf(t testing.TB, timeout time.Duration, sourcesOf func(ctx context.Context) *stCloseHorizonSources) {
	previousSourcesOf, previousTimeout := stCloseHorizonSourcesOf, stCloseHorizonReadTimeout
	Testing_ResetStCloseHorizonReports()
	stCloseHorizonSourcesOf = func(ctx context.Context, cfg *StConfig, state *StEpochState) *stCloseHorizonSources {
		return sourcesOf(ctx)
	}
	stCloseHorizonReadTimeout = timeout
	t.Cleanup(func() {
		Testing_ResetStCloseHorizonReports()
		stCloseHorizonSourcesOf, stCloseHorizonReadTimeout = previousSourcesOf, previousTimeout
	})
}

// The root cause of the isolation: the report read inside the sync turn, on the
// turn's own context, so a chain or Solana read that hung held the turn that
// schedules the close, the commit and the deposit, and past the task's time
// stopped them. Now the turn only starts the report: it returns at once while a
// read hangs, a second turn does not start another report beside it, and the
// hung read is cut at the report's own timeout with only its series left out.
func TestStCloseHorizonReportNeverHoldsTheSyncTurn(t *testing.T) {
	entered := make(chan struct{})
	var enteredOnce sync.Once
	release := make(chan struct{})
	var reads atomic.Int32
	stCloseRunwayTestSourcesOf(t, 300*time.Millisecond, func(ctx context.Context) *stCloseHorizonSources {
		reads.Add(1)
		runway := stCloseRunwayTestSources(nil)
		return &stCloseHorizonSources{
			// a policy reader that panics
			gasPolicy: func() *server.StOperatorGasPolicy { panic("st.yml reader panicked") },
			// a coordinator read that hangs until its context ends
			campaign: func() (*big.Int, *big.Int, *big.Int, error) {
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-ctx.Done():
					return nil, nil, nil, ctx.Err()
				case <-release:
					return nil, nil, nil, errors.New("released by the test")
				}
			},
			runway: runway,
		}
	})
	cfg := &StConfig{Enabled: true}
	state := &StEpochState{Epoch: 7, PendingEpoch: 7, TEpochBlocks: 50_400}
	now := time.Unix(1_797_000_000, 0).UTC()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		// the turn's context never ends while the turn runs
		stCloseHorizonMetrics(context.Background(), cfg, state, now)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		close(release)
		<-returned
		t.Fatal("the sync turn waited for a hung horizon read")
	}
	<-entered
	// a later turn while the report still reads starts no second report
	stCloseHorizonMetrics(context.Background(), cfg, state, now.Add(stCloseHorizonReportInterval))
	Testing_WaitStCloseHorizonReport()
	if reads.Load() != 1 {
		t.Fatalf("%d reports read", reads.Load())
	}
	// the hung read was cut at the report's timeout: the panicking and the hung
	// parts are left out, and the signers are served
	got := slices.DeleteFunc(stCloseHorizonTestGather(t, prometheus.DefaultGatherer, "urnetwork_st_close_"), func(series string) bool {
		return strings.HasPrefix(series, "urnetwork_st_close_horizon_sample_")
	})
	want := []string{
		"urnetwork_st_close_runway_epochs{wallet=deposit_signer_tao,} 5",
		"urnetwork_st_close_runway_epochs{wallet=root_signer_tao,} 10",
		"urnetwork_st_close_runway_highest_fee_epochs{wallet=deposit_signer_tao,} 1.25",
		"urnetwork_st_close_runway_highest_fee_epochs{wallet=root_signer_tao,} 2.5",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("served\n  %q\nwant\n  %q", got, want)
	}
	// the next report is due on the interval as usual
	stCloseHorizonMetrics(context.Background(), cfg, state, now.Add(stCloseHorizonReportInterval))
	Testing_WaitStCloseHorizonReport()
	if reads.Load() != 2 {
		t.Fatalf("%d reports read after the hung one", reads.Load())
	}
}

// At the turn's entry point: with a horizon read that hangs, StPublishStepMetrics
// still returns at once and the epoch step report it serves is still read.
func TestStCloseHorizonHungReadLeavesTheStepReport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		SetStClient(newStubStClient(&StEpochState{}))
		defer SetStClient(nil)
		release := make(chan struct{})
		stCloseRunwayTestSourcesOf(t, time.Minute, func(ctx context.Context) *stCloseHorizonSources {
			return &stCloseHorizonSources{
				campaign: func() (*big.Int, *big.Int, *big.Int, error) {
					<-release
					return nil, nil, nil, errors.New("released by the test")
				},
			}
		})
		state := &StEpochState{Epoch: 7, PendingEpoch: 7, EpochStartBlock: f.chain.end(6), TEpochBlocks: f.chain.epochBlocks, HeadBlock: f.chain.end(6) + 150, HeadBlockTime: server.NowUtc()}
		Testing_ResetStPublishStepReports()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			StPublishStepMetrics(f.ctx, state)
		}()
		select {
		case <-returned:
		case <-time.After(30 * time.Second):
			close(release)
			<-returned
			t.Fatal("StPublishStepMetrics waited for a hung horizon read")
		}
		stPublishStepReports.stateLock.Lock()
		stepReport := stPublishStepReports.report
		stPublishStepReports.stateLock.Unlock()
		close(release)
		Testing_WaitStCloseHorizonReport()
		if stepReport == nil {
			t.Fatal("the epoch step report was not read")
		}
	})
}
