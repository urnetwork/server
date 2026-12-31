package controller

// st_close_runway.go — how many more epochs each wallet the settlement close
// spends from can pay for at the current burn, so that a refill is announced
// epochs ahead instead of found when a deposit or a signature fails (sn
// EPOCH-CLOSE-AUTONOMY.md A5, A6; owner decision D7: pre-fund four epochs,
// warn below three epochs of runway, page below one and a half).
//
// The wallets:
//   - funder_usdc: the funder's USDC on Solana together with the alpha its
//     alpha wallet already holds on the deposit hotkey, in deposits at the
//     coordinator's epoch deposit cap in force. USDC counts at the newest
//     swap's price of TAO and the pool's alpha price now. A short wallet
//     refuses the deposit, and the pool has no weight that epoch.
//   - funder_sol: the funder's SOL, in conversions: each pays its swap and its
//     bridge send from it, and none starts below conversion.min_sol. A
//     conversion is at most one an epoch.
//   - root_signer_tao and deposit_signer_tao: the native TAO each signer holds
//     against the gas its own transactions cost over the trailing
//     stCloseRunwayBurnEpochs epochs: the fee recorded for each, else the fee
//     its receipt shows, else the highest it may charge.
//
// A signer's transaction costs far less than the highest fee it is signed for,
// but it is sent only while the balance covers that highest fee. So each signer
// also has the epochs its TAO covers at the highest fees alone. Below one it may
// be unable to send an epoch's transactions, however long it could pay for them:
// no close, commit or finalize, or no deposit.
//
// Wallet names only in labels: no address or amount.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/urnetwork/server/v2026/model"
)

// The wallets a runway report names.
const (
	StCloseRunwayFunderUsdc       = "funder_usdc"
	StCloseRunwayFunderSol        = "funder_sol"
	StCloseRunwayRootSignerTao    = "root_signer_tao"
	StCloseRunwayDepositSignerTao = "deposit_signer_tao"
)

const (
	// A signer's burn is the gas of its transactions over this many trailing
	// epochs, per epoch: long enough to hold a close, a commit, a finalize and
	// a deposit of every epoch, and the conversions between them.
	stCloseRunwayBurnEpochs = 4
	// What one swap may spend in SOL, and one bridge send beyond LayerZero's
	// fee: the funder's own limits (sn demand/funder.go maxSwapLamports and
	// bridgeTxLamports).
	stCloseRunwaySwapLamports     = 6_000_000
	stCloseRunwayBridgeTxLamports = 1_000_000
	// A conversion's SOL is the mean of this many newest bridge sends' spend,
	// plus a swap.
	stCloseRunwayBridgeSamples = 8

	// How long one report may read receipts in all, and how long one endpoint
	// may hold one of them.
	stCloseRunwayReceiptsTimeout       = 30 * time.Second
	stCloseRunwayReceiptAttemptTimeout = 5 * time.Second
)

// The funder's two wallets as a runway reads them.
type stCloseRunwayFunder struct {
	usdcMicro uint64
	lamports  uint64
	// what the alpha wallet holds on the deposit hotkey
	alphaRao *big.Int
	// conversion.min_sol and conversion.max_bridge_fee_sol
	minSolLamports       uint64
	maxBridgeFeeLamports uint64
}

// A signer whose TAO the close spends.
type stCloseRunwaySigner struct {
	wallet  string
	address common.Address
}

// What a runway report reads. A nil reader leaves its wallets out.
type stCloseRunwaySources struct {
	// the funder's wallets; nil, nil when this deployment has none
	funder func() (*stCloseRunwayFunder, error)
	// the funder's newest swap that received TAO; nil, nil when none is recorded
	lastSwap func() (*model.StDemandSwapPrice, error)
	// the pool's alpha price now, in wei of TAO per alpha
	alphaPriceWei func() (*big.Int, error)
	// what the newest bridge sends spent, in lamports, newest first
	bridgeSpends func() ([]uint64, error)

	signers []stCloseRunwaySigner
	// a signer's native balance, in wei
	balanceWei func(common.Address) (*big.Int, error)
	// the gas of a signer's transactions since a time
	transactionsSince func(common.Address, time.Time) ([]model.StSignerTransactionGas, error)
	// the fee a final transaction paid, in wei
	paidFeeWei func(txHash string) (*big.Int, error)
	// how long an epoch runs
	epochDuration time.Duration
}

// Reads every wallet's runway into report. epochCapRao is the coordinator's
// epoch deposit cap in force, nil when it could not be read. A wallet that
// cannot be read, or whose reader panics, is left out and its error returned
// with the others. A signer with unread receipts is served, with their error.
func stCloseRunwayRead(report *stCloseHorizonReport, now time.Time, sources *stCloseRunwaySources, epochCapRao *big.Int) error {
	if sources == nil {
		return nil
	}
	var errs []error
	if sources.funder != nil {
		if err := stCloseHorizonContain(func() error { return stCloseRunwayReadFunder(report, sources, epochCapRao) }); err != nil {
			errs = append(errs, err)
		}
	}
	for _, signer := range sources.signers {
		if err := stCloseHorizonContain(func() error { return stCloseRunwayReadSigner(report, now, sources, signer) }); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", signer.wallet, err))
		}
	}
	return errors.Join(errs...)
}

func stCloseRunwayReadFunder(report *stCloseHorizonReport, sources *stCloseRunwaySources, epochCapRao *big.Int) error {
	funder, err := sources.funder()
	if err != nil {
		return fmt.Errorf("funder wallets: %w", err)
	}
	if funder == nil {
		return nil
	}
	var errs []error
	if epochCapRao == nil {
		errs = append(errs, errors.New("funder_usdc: the coordinator's epoch deposit cap is unread"))
	} else if err := func() error {
		if sources.lastSwap == nil || sources.alphaPriceWei == nil {
			return errors.New("no price reader")
		}
		swap, err := sources.lastSwap()
		if err != nil {
			return err
		}
		price, err := sources.alphaPriceWei()
		if err != nil {
			return fmt.Errorf("alpha price: %w", err)
		}
		epochs, err := stCloseRunwayUsdcEpochs(funder, swap, price, epochCapRao)
		if err != nil {
			return err
		}
		report.runway[StCloseRunwayFunderUsdc] = epochs
		return nil
	}(); err != nil {
		errs = append(errs, fmt.Errorf("funder_usdc: %w", err))
	}
	var spends []uint64
	if sources.bridgeSpends != nil {
		if spends, err = sources.bridgeSpends(); err != nil {
			errs = append(errs, fmt.Errorf("funder_sol: bridge spends: %w", err))
			spends = nil
		}
	}
	report.runway[StCloseRunwayFunderSol] = stCloseRunwaySolEpochs(funder, spends)
	return errors.Join(errs...)
}

// The deposits at the epoch cap that the alpha the wallet holds and the alpha
// its USDC buys pay for. USDC buys alpha at the newest swap's USDC per TAO and
// the pool's TAO per alpha now.
func stCloseRunwayUsdcEpochs(funder *stCloseRunwayFunder, swap *model.StDemandSwapPrice, alphaPriceWei *big.Int, epochCapRao *big.Int) (float64, error) {
	if epochCapRao == nil || epochCapRao.Sign() <= 0 {
		return 0, errors.New("the epoch deposit cap is zero")
	}
	if funder.alphaRao == nil || funder.alphaRao.Sign() < 0 {
		return 0, errors.New("the alpha wallet's holding is unreadable")
	}
	if swap == nil || swap.USDCMicro == 0 || swap.TaoRao == 0 {
		return 0, errors.New("no swap is recorded, so USDC has no price")
	}
	if alphaPriceWei == nil || alphaPriceWei.Sign() <= 0 {
		return 0, errors.New("the alpha price is zero")
	}
	// alpha rao the USDC buys = usdc micro / (usdc micro per tao rao × tao rao per alpha rao)
	//   = usdc micro × tao rao(swap) × 10^18 / (usdc micro(swap) × wei per alpha)
	bought := new(big.Rat).SetFrac(
		new(big.Int).Mul(new(big.Int).Mul(new(big.Int).SetUint64(funder.usdcMicro), new(big.Int).SetUint64(swap.TaoRao)), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
		new(big.Int).Mul(new(big.Int).SetUint64(swap.USDCMicro), alphaPriceWei),
	)
	total := new(big.Rat).Add(bought, new(big.Rat).SetInt(funder.alphaRao))
	epochs, _ := new(big.Rat).Quo(total, new(big.Rat).SetInt(epochCapRao)).Float64()
	return epochs, nil
}

// The conversions the SOL pays for: none starts below conversion.min_sol, and
// each spends a swap and a bridge send, the mean of the newest sends' spend or,
// with none recorded, the most the funder lets one cost.
func stCloseRunwaySolEpochs(funder *stCloseRunwayFunder, bridgeSpends []uint64) float64 {
	bridge := float64(funder.maxBridgeFeeLamports + stCloseRunwayBridgeTxLamports)
	if len(bridgeSpends) > 0 {
		var sum float64
		for _, spend := range bridgeSpends {
			sum += float64(spend)
		}
		bridge = sum / float64(len(bridgeSpends))
	}
	perConversion := bridge + stCloseRunwaySwapLamports
	if funder.lamports < funder.minSolLamports {
		return 0
	}
	return float64(funder.lamports-funder.minSolLamports)/perConversion + 1
}

func stCloseRunwayReadSigner(report *stCloseHorizonReport, now time.Time, sources *stCloseRunwaySources, signer stCloseRunwaySigner) error {
	if sources.balanceWei == nil || sources.transactionsSince == nil || sources.paidFeeWei == nil || sources.epochDuration <= 0 {
		return errors.New("no balance or gas reader")
	}
	balance, err := sources.balanceWei(signer.address)
	if err != nil {
		return fmt.Errorf("balance: %w", err)
	}
	transactions, err := sources.transactionsSince(signer.address, now.Add(-stCloseRunwayBurnEpochs*sources.epochDuration))
	if err != nil {
		return fmt.Errorf("transactions: %w", err)
	}
	cost, highest, unreadErr := stCloseRunwaySignerGas(transactions, sources.paidFeeWei)
	epochs, err := stCloseRunwaySignerEpochs(balance, cost)
	if err != nil {
		return err
	}
	highestFeeEpochs, err := stCloseRunwaySignerEpochs(balance, highest)
	if err != nil {
		return err
	}
	report.runway[signer.wallet] = epochs
	report.highestFeeRunway[signer.wallet] = highestFeeEpochs
	return unreadErr
}

// What a signer's transactions cost together, and the highest they could charge
// together. One with no recorded fee whose receipt cannot be read, or that is
// not final, costs its highest fee; the error counts the unread receipts.
func stCloseRunwaySignerGas(transactions []model.StSignerTransactionGas, paidFeeWei func(txHash string) (*big.Int, error)) (cost *big.Int, highest *big.Int, unreadErr error) {
	cost, highest = new(big.Int), new(big.Int)
	unreadCount := 0
	var firstErr error
	for _, transaction := range transactions {
		highest.Add(highest, transaction.HighestFeeWei)
		feeWei := transaction.HighestFeeWei
		if transaction.RecordedFeeWei != nil {
			feeWei = transaction.RecordedFeeWei
		} else if transaction.TxHash != "" {
			paidWei, err := paidFeeWei(transaction.TxHash)
			if err == nil {
				feeWei = paidWei
			} else {
				unreadCount += 1
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		cost.Add(cost, feeWei)
	}
	if 0 < unreadCount {
		unreadErr = fmt.Errorf("%d of %d transactions count at their highest fee, their receipts are unread, the first: %w", unreadCount, len(transactions), firstErr)
	}
	return
}

// The epochs a signer's balance pays for at the gas its transactions charged
// over the trailing stCloseRunwayBurnEpochs epochs; unbounded when they charged
// nothing.
func stCloseRunwaySignerEpochs(balanceWei *big.Int, chargedWei *big.Int) (float64, error) {
	if balanceWei == nil || balanceWei.Sign() < 0 || chargedWei == nil || chargedWei.Sign() < 0 {
		return 0, errors.New("the balance or the gas charged is unreadable")
	}
	if chargedWei.Sign() == 0 {
		return math.Inf(1), nil
	}
	epochs, _ := new(big.Rat).SetFrac(new(big.Int).Mul(balanceWei, big.NewInt(stCloseRunwayBurnEpochs)), chargedWei).Float64()
	return epochs, nil
}

// The fees this process has read from the receipts of final transactions. Such a
// fee never changes, so each receipt is read once. The signers add a few
// transactions an epoch, so none is dropped.
type stCloseRunwayPaidFees struct {
	stateLock     sync.Mutex
	txHashFeeWeis map[string]*big.Int
}

var stCloseRunwayPaid = &stCloseRunwayPaidFees{txHashFeeWeis: map[string]*big.Int{}}

// The paid fees for one report: kept ones at once, the others through read,
// which has stCloseRunwayReceiptsTimeout in all from the first of them on. The
// report calls it from one goroutine.
func (self *stCloseRunwayPaidFees) reader(ctx context.Context, read func(ctx context.Context, txHash string) (*big.Int, error)) func(txHash string) (*big.Int, error) {
	var deadline time.Time
	return func(txHash string) (*big.Int, error) {
		if feeWei := self.get(txHash); feeWei != nil {
			return feeWei, nil
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(stCloseRunwayReceiptsTimeout)
		}
		readCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		if err := readCtx.Err(); err != nil {
			return nil, err
		}
		feeWei, err := read(readCtx, txHash)
		if err != nil {
			return nil, err
		}
		self.set(txHash, feeWei)
		return feeWei, nil
	}
}

func (self *stCloseRunwayPaidFees) get(txHash string) *big.Int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.txHashFeeWeis[txHash]
}

func (self *stCloseRunwayPaidFees) set(txHash string, feeWei *big.Int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.txHashFeeWeis[txHash] = feeWei
}

// The fee a final transaction paid, from its receipt: the gas it used at the
// price it paid. Each endpoint is asked in order, because one may keep no
// receipts that old.
func (self *CoreStClient) readTransactionPaidFeeWei(ctx context.Context, txHash string) (feeWei *big.Int, resultErr error) {
	resultErr = self.eachRpcUrlsWithin(ctx, self.cfg.RpcUrls, stCloseRunwayReceiptAttemptTimeout, func(ctx context.Context, client *ethclient.Client) error {
		observation, err := self.readTransactionReceipt(ctx, client, common.HexToHash(txHash))
		if err != nil {
			return err
		}
		if observation.receipt == nil || observation.finalized == nil || observation.orphaned || observation.receipt.EffectiveGasPrice == nil {
			return errors.New("no final receipt with a price")
		}
		feeWei = new(big.Int).Mul(new(big.Int).SetUint64(observation.receipt.GasUsed), observation.receipt.EffectiveGasPrice)
		return nil
	})
	return
}
