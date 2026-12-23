package controller

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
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
		chargedSinceWei: func(common.Address, time.Time) (*big.Int, error) { return stCloseRunwayTestTao(0.4), nil },
		epochDuration:   7 * 24 * time.Hour,
	}
}

// The report reads each wallet on its own: one that fails or panics is left
// out and the others are served; the signers' burn is read over the trailing
// stCloseRunwayBurnEpochs epochs.
func TestStCloseRunwayRead(t *testing.T) {
	now := time.Unix(1_797_000_000, 0).UTC()
	sources := stCloseRunwayTestSources(stCloseRunwayTestFunder(12_000, 0.06+0.057, 3_000))
	var since time.Time
	charged := sources.chargedSinceWei
	sources.chargedSinceWei = func(address common.Address, at time.Time) (*big.Int, error) {
		since = at
		return charged(address, at)
	}
	report := &stCloseHorizonReport{runway: map[string]float64{}}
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
	if !since.Equal(now.Add(-4 * 7 * 24 * time.Hour)) {
		t.Errorf("burn read since %s", since)
	}

	// the epoch cap unread: no USDC runway, but SOL and the signers are served
	report = &stCloseHorizonReport{runway: map[string]float64{}}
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
	report = &stCloseHorizonReport{runway: map[string]float64{}}
	err = stCloseRunwayRead(report, now, sources, stCloseHorizonTestAlpha(3_000))
	if err == nil || !strings.Contains(err.Error(), "solana rpc unavailable") || !strings.Contains(err.Error(), "rpc client panicked") {
		t.Fatal(err)
	}
	if len(report.runway) != 1 || !stCloseRunwayTestNear(report.runway[StCloseRunwayDepositSignerTao], 5) {
		t.Fatalf("%v", report.runway)
	}

	// no funder configured: only the signers, and no error
	sources = stCloseRunwayTestSources(nil)
	report = &stCloseHorizonReport{runway: map[string]float64{}}
	if err := stCloseRunwayRead(report, now, sources, stCloseHorizonTestAlpha(3_000)); err != nil || len(report.runway) != 2 {
		t.Fatalf("%v %v", report.runway, err)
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
