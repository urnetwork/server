package controller

// st_close_horizon_metrics.go — how long each standing authority the settlement
// close depends on still holds, and how long each wallet it spends from still
// pays, so that each one warns and pages weeks before it lapses, with no
// configuration (sn EPOCH-CLOSE-AUTONOMY.md; owner rule 2026-12-15: every epoch
// closes itself, with no deploy, configuration or vault change per epoch).
//
// Each authority below is renewed by a person every so many epochs, and when it
// lapses the close stops with no other warning:
//   - the operator gas policy (st.yml operator_gas_policy), signed by an
//     independent approver: past its valid_until_unix, or with its lifetime
//     liability or attempt cap spent, operatorGasAdmission refuses every new
//     signature of the deposit and root keys, so the deposit, the v2 close,
//     commit and finalize all stop;
//   - the coordinator's campaign deposit cap, the lifetime limit on every
//     deposit ever made, raised only by the governance Safe's schedulePolicy: a
//     deposit past it reverts, and the pool has no weight for that epoch.
//
// The report reads the policy from st.yml, what its lifetime caps have charged
// from the gas journal, and the caps from the coordinator at a finalized block.
// It serves when the policy lapses, the unspent fraction of each lifetime cap,
// and how many more epochs the campaign cap covers at the epoch cap in force. It
// also serves each spending wallet's runway (st_close_runway.go). An authority
// or wallet that cannot be read this time is left out of the report and logged
// at Error; the others are still served. Authority and wallet names only: no
// address, key or hash in a label.
//
// The report runs beside the sync turn, never in it: the turn only starts it,
// and it reads on its own context, bounded by stCloseHorizonReadTimeout, at most
// one at a time in a process. A read that hangs, fails or panics therefore
// cannot delay or stop the turn that schedules the close, the commit and the
// deposit.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The authorities a report names.
const (
	// when the operator gas policy's signing interval ends
	StCloseHorizonOperatorGasPolicy = "operator_gas_policy"
	// the operator gas policy's lifetime liability and attempt caps
	StCloseHorizonOperatorGasLifetimeLiability = "operator_gas_lifetime_liability"
	StCloseHorizonOperatorGasLifetimeAttempts  = "operator_gas_lifetime_attempts"
	// the coordinator's lifetime limit on all deposits
	StCloseHorizonCampaignDepositCap = "campaign_deposit_cap"
)

// The horizons move by days, so a report every ten minutes is plenty, and it
// costs a few small journal reads, a few chain reads, the receipts of the
// transactions since the last one and the funder's status.
const stCloseHorizonReportInterval = 10 * time.Minute

// How long one report may read. Each chain read is bounded on its own as well.
// A report that runs out of time serves what it read; the next one is due on
// the interval as usual.
var stCloseHorizonReadTimeout = 3 * time.Minute

var (
	stCloseHorizonUntilDesc = prometheus.NewDesc(
		"urnetwork_st_close_horizon_timestamp_seconds",
		"When a standing authority the settlement close depends on lapses, by authority: operator_gas_policy, the end of the operator gas policy's signing interval (st.yml operator_gas_policy valid_until_unix), after which no deposit, v2 close, commit or finalize can be signed until an independent approver signs a new revision.",
		[]string{"authority"},
		nil,
	)
	stCloseHorizonRemainingDesc = prometheus.NewDesc(
		"urnetwork_st_close_horizon_remaining_ratio",
		"The unspent fraction, from 1 down to 0, of a lifetime cap the settlement close depends on, by authority: operator_gas_lifetime_liability and operator_gas_lifetime_attempts, the operator gas policy's lifetime liability and signing count. At 0 no deposit, v2 close, commit or finalize can be signed until an independent approver raises the cap.",
		[]string{"authority"},
		nil,
	)
	stCloseHorizonEpochsDesc = prometheus.NewDesc(
		"urnetwork_st_close_horizon_remaining_epochs",
		"How many more epochs a cumulative cap the settlement close depends on covers, by authority: campaign_deposit_cap, the coordinator's lifetime deposit limit less what is reserved, in whole deposits at the coordinator's epoch deposit cap in force. A deposit past it reverts, so the pool has no weight that epoch, until the governance Safe raises it with schedulePolicy.",
		[]string{"authority"},
		nil,
	)
	stCloseRunwayEpochsDesc = prometheus.NewDesc(
		"urnetwork_st_close_runway_epochs",
		"How many more epochs a wallet the settlement close spends from can pay for at the current burn, by wallet: funder_usdc, the funder's USDC (at the newest swap's TAO price and the pool's alpha price now) with the alpha its wallet holds, in deposits at the coordinator's epoch deposit cap; funder_sol, the funder's SOL in conversions, none of which starts below conversion.min_sol; root_signer_tao and deposit_signer_tao, each signer's TAO against the gas its transactions cost over the trailing 4 epochs, by their receipts (+Inf when they cost none). When one runs dry the deposit is refused or the signer signs nothing until the owner refills it.",
		[]string{"wallet"},
		nil,
	)
	stCloseHighestFeeRunwayEpochsDesc = prometheus.NewDesc(
		"urnetwork_st_close_runway_highest_fee_epochs",
		"How many epochs a signer's TAO covers at the highest fees its transactions could charge, by wallet: root_signer_tao and deposit_signer_tao, over the trailing 4 epochs (+Inf when there were none). A transaction costs far less, but it is sent only while the balance covers its highest fee: below 1 the signer may be unable to send an epoch's transactions, whatever urnetwork_st_close_runway_epochs says.",
		[]string{"wallet"},
		nil,
	)
	stCloseHorizonSampleDesc = prometheus.NewDesc(
		"urnetwork_st_close_horizon_sample_timestamp_seconds",
		"When this process last reported the close horizons and runways. Each process serves its last report, so readers take the newest sample's series; a process that has not reported has none.",
		nil,
		nil,
	)
)

// What a report reads.
type stCloseHorizonSources struct {
	// the operator gas policy in force, nil when none is configured
	gasPolicy func() *server.StOperatorGasPolicy
	// what the policy's lifetime caps have charged: liability in wei, and attempts
	gasUsed func(policy *server.StOperatorGasPolicy) (*big.Int, uint64, error)
	// the coordinator's campaign reserve, campaign cap and epoch cap in force
	campaign func() (reserved *big.Int, campaignCap *big.Int, epochCap *big.Int, err error)
	// the wallets the close spends from (st_close_runway.go); nil for none
	runway *stCloseRunwaySources
}

type stCloseHorizonReport struct {
	sampleTime time.Time
	until      map[string]time.Time
	remaining  map[string]float64
	epochs     map[string]float64
	// epochs of runway, by wallet
	runway map[string]float64
	// epochs a signer's balance covers at the highest fees, by wallet
	highestFeeRunway map[string]float64
}

// Runs one part of a report with a panic in it as its error, so that a reader
// that panics leaves only its own series out.
func stCloseHorizonContain(read func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic: %v", recovered)
		}
	}()
	return read()
}

// Reads a report at now. Each authority and wallet is read on its own: one that
// fails or panics is left out and its error returned with the rest of the report.
func stCloseHorizonReadFrom(now time.Time, sources *stCloseHorizonSources) (*stCloseHorizonReport, error) {
	report := &stCloseHorizonReport{sampleTime: now, until: map[string]time.Time{}, remaining: map[string]float64{}, epochs: map[string]float64{}, runway: map[string]float64{}, highestFeeRunway: map[string]float64{}}
	var errs []error
	if sources.gasPolicy != nil {
		if err := stCloseHorizonContain(func() error {
			policy := sources.gasPolicy()
			if policy == nil {
				return nil
			}
			report.until[StCloseHorizonOperatorGasPolicy] = time.Unix(policy.ValidUntil, 0).UTC()
			return stCloseHorizonGasLifetime(report, policy, sources.gasUsed)
		}); err != nil {
			errs = append(errs, fmt.Errorf("operator gas lifetime: %w", err))
		}
	}
	var epochCapRao *big.Int
	if sources.campaign != nil {
		if err := stCloseHorizonContain(func() error {
			reserved, campaignCap, epochCap, err := sources.campaign()
			if err != nil {
				return err
			}
			if err := stCloseHorizonCampaign(report, reserved, campaignCap, epochCap); err != nil {
				return err
			}
			epochCapRao = epochCap
			return nil
		}); err != nil {
			errs = append(errs, fmt.Errorf("campaign deposit cap: %w", err))
		}
	}
	if sources.runway != nil {
		if err := stCloseRunwayRead(report, now, sources.runway, epochCapRao); err != nil {
			errs = append(errs, fmt.Errorf("runway: %w", err))
		}
	}
	return report, errors.Join(errs...)
}

// The unspent fraction of each lifetime cap: none left once the charges reach
// the cap.
func stCloseHorizonGasLifetime(report *stCloseHorizonReport, policy *server.StOperatorGasPolicy, gasUsed func(*server.StOperatorGasPolicy) (*big.Int, uint64, error)) error {
	limit, err := server.StOperatorGasQuantity(policy.MaximumLifetimeLiabilityWei)
	if err != nil {
		return err
	}
	if policy.MaximumLifetimeAttempts == 0 {
		return errors.New("the policy has no lifetime attempt cap")
	}
	liability, attempts, err := gasUsed(policy)
	if err != nil {
		return err
	}
	unspent := new(big.Rat).SetFrac(new(big.Int).Sub(limit, liability), limit)
	if unspent.Sign() < 0 {
		unspent.SetInt64(0)
	}
	fraction, _ := unspent.Float64()
	report.remaining[StCloseHorizonOperatorGasLifetimeLiability] = fraction
	report.remaining[StCloseHorizonOperatorGasLifetimeAttempts] = float64(policy.MaximumLifetimeAttempts-min(attempts, policy.MaximumLifetimeAttempts)) / float64(policy.MaximumLifetimeAttempts)
	return nil
}

// Whole deposits at the epoch cap the campaign cap still admits.
func stCloseHorizonCampaign(report *stCloseHorizonReport, reserved *big.Int, campaignCap *big.Int, epochCap *big.Int) error {
	if reserved == nil || campaignCap == nil || epochCap == nil || reserved.Sign() < 0 || epochCap.Sign() <= 0 {
		return errors.New("the coordinator's caps are unreadable or its epoch cap is zero")
	}
	left := new(big.Int).Sub(campaignCap, reserved)
	if left.Sign() < 0 {
		left.SetInt64(0)
	}
	epochs, _ := new(big.Rat).SetInt(new(big.Int).Quo(left, epochCap)).Float64()
	report.epochs[StCloseHorizonCampaignDepositCap] = epochs
	return nil
}

// The report's sources on this process's settlement: st.yml's policy, the gas
// journal, the coordinator at a finalized block for the epoch the sync turn's
// clock is in, and the wallets the close spends from.
func stCloseHorizonSourcesFor(ctx context.Context, cfg *StConfig, state *StEpochState) *stCloseHorizonSources {
	sources := &stCloseHorizonSources{
		gasPolicy: func() *server.StOperatorGasPolicy {
			return cfg.OperatorGasPolicy.Clone()
		},
		gasUsed: func(policy *server.StOperatorGasPolicy) (*big.Int, uint64, error) {
			return model.StOperatorGasLifetimeUsed(ctx, policy)
		},
	}
	if client, ok := stClient().(*CoreStClient); ok && client != nil && client.coordinator != nil {
		current := max(state.Epoch, state.PendingEpoch)
		sources.campaign = func() (*big.Int, *big.Int, *big.Int, error) {
			reserved, err := stViewAt(client, ctx, cfg.ContractAddress, client.coordinator.PackCampaignReserved(), client.coordinator.UnpackCampaignReserved)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("campaignReserved(): %w", err)
			}
			policy, err := stViewAt(client, ctx, cfg.ContractAddress, client.coordinator.PackPolicyAt(new(big.Int).SetUint64(current)), client.coordinator.UnpackPolicyAt)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("policyAt(): %w", err)
			}
			return reserved, policy.CampaignDepositCapRao, policy.EpochDepositCapRao, nil
		}
		sources.runway = stCloseRunwaySourcesFor(ctx, client, cfg, state)
	}
	return sources
}

// The wallets' sources: the funder's status and its recorded swaps and bridge
// sends, the pool's alpha price, and each signer's balance and gas journal.
func stCloseRunwaySourcesFor(ctx context.Context, client *CoreStClient, cfg *StConfig, state *StEpochState) *stCloseRunwaySources {
	blockSeconds := cfg.BlockSeconds
	if blockSeconds <= 0 {
		blockSeconds = stDefaultBlockSeconds
	}
	sources := &stCloseRunwaySources{
		epochDuration: time.Duration(state.TEpochBlocks) * time.Duration(blockSeconds) * time.Second,
		balanceWei: func(address common.Address) (*big.Int, error) {
			var balance *big.Int
			err := client.eachRpc(ctx, func(ctx context.Context, rpc *ethclient.Client) error {
				callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
				defer cancel()
				value, err := rpc.BalanceAt(callCtx, address, nil)
				if err != nil {
					return err
				}
				balance = value
				return nil
			})
			return balance, err
		},
		transactionsSince: func(address common.Address, since time.Time) ([]model.StSignerTransactionGas, error) {
			return model.StSignerTransactionGasSince(ctx, cfg.ChainId, address.Hex(), since)
		},
		paidFeeWei: stCloseRunwayPaid.reader(ctx, client.readTransactionPaidFeeWei),
	}
	if cfg.RootKey != nil {
		sources.signers = append(sources.signers, stCloseRunwaySigner{wallet: StCloseRunwayRootSignerTao, address: crypto.PubkeyToAddress(cfg.RootKey.PublicKey)})
	}
	if cfg.DepositKey != nil {
		sources.signers = append(sources.signers, stCloseRunwaySigner{wallet: StCloseRunwayDepositSignerTao, address: crypto.PubkeyToAddress(cfg.DepositKey.PublicKey)})
	}
	// A deployment with no demand.yml has no funder; one whose demand.yml could
	// not be read is reported as an error.
	if wallets, err := stDemandConfig(); err != nil || wallets != nil {
		deploymentKey := cfg.DeploymentKey()
		sources.funder = func() (*stCloseRunwayFunder, error) {
			wallets, err := stDemandConfig()
			if err != nil || wallets == nil {
				return nil, err
			}
			funder, err := client.demandFunder()
			if err != nil || funder == nil {
				return nil, err
			}
			status, err := funder.Status(ctx)
			if err != nil {
				return nil, err
			}
			alpha, ok := new(big.Int).SetString(status.AlphaRao, 10)
			if !ok {
				return nil, errors.New("the alpha wallet's holding does not parse")
			}
			return &stCloseRunwayFunder{
				usdcMicro: status.USDCMicro, lamports: status.Lamports, alphaRao: alpha,
				minSolLamports: wallets.Conversion.MinSOLLamports, maxBridgeFeeLamports: wallets.Conversion.MaxBridgeFeeLamports,
			}, nil
		}
		sources.lastSwap = func() (*model.StDemandSwapPrice, error) {
			return model.GetStDemandLastSwap(ctx, deploymentKey), nil
		}
		sources.alphaPriceWei = func() (*big.Int, error) {
			call := make([]byte, 36)
			copy(call[:4], snClaimRelayGetAlphaPriceSelector)
			new(big.Int).SetUint64(cfg.Netuid).FillBytes(call[4:])
			return stViewAt(client, ctx, snClaimRelayAlphaPrecompile, call, func(word []byte) (*big.Int, error) {
				if len(word) != 32 {
					return nil, fmt.Errorf("getAlphaPrice returned %d bytes", len(word))
				}
				return new(big.Int).SetBytes(word), nil
			})
		}
		sources.bridgeSpends = func() ([]uint64, error) {
			return model.GetStDemandBridgeSpends(ctx, deploymentKey, stCloseRunwayBridgeSamples), nil
		}
	}
	return sources
}

// Serves the latest report. A report replaces the last one whole.
type stCloseHorizonCollector struct {
	stateLock  sync.Mutex
	report     *stCloseHorizonReport
	reportTime time.Time
	// a report is reading
	reading bool
	// closed when the reading report ends; nil while none reads
	done chan struct{}
}

var stCloseHorizonReports = &stCloseHorizonCollector{}

// The sources a report reads; tests replace it.
var stCloseHorizonSourcesOf = stCloseHorizonSourcesFor

func init() {
	prometheus.MustRegister(stCloseHorizonReports)
}

// Starts a report of the close horizons on a sync turn, at most every
// stCloseHorizonReportInterval in this process and never while the last one is
// still reading, and returns at once. The report reads on its own context,
// cut at stCloseHorizonReadTimeout, which keeps ctx's values but not its
// cancellation or deadline: the turn never waits for it, and it never takes
// the turn's time. What fails is logged at Error, and the rest is served.
func stCloseHorizonMetrics(ctx context.Context, cfg *StConfig, state *StEpochState, now time.Time) {
	if cfg == nil || !cfg.Enabled || state == nil {
		return
	}
	done, ok := stCloseHorizonReports.begin(now)
	if !ok {
		return
	}
	turnState := *state
	go func() {
		defer stCloseHorizonReports.end(done)
		server.HandleError(func() {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stCloseHorizonReadTimeout)
			defer cancel()
			report, err := stCloseHorizonReadFrom(now, stCloseHorizonSourcesOf(readCtx, cfg, &turnState))
			if err != nil {
				glog.Errorf("[st]close horizons were not all reported: %s\n", stScrubEndpoints(err.Error()))
			}
			stCloseHorizonReports.set(report)
		})
	}()
}

// Testing_ResetStCloseHorizonReports waits for a report that is reading, then
// forgets this process's last report, so the next sync turn reports at once.
func Testing_ResetStCloseHorizonReports() {
	Testing_WaitStCloseHorizonReport()
	stCloseHorizonReports.stateLock.Lock()
	defer stCloseHorizonReports.stateLock.Unlock()
	stCloseHorizonReports.report, stCloseHorizonReports.reportTime = nil, time.Time{}
}

// Testing_WaitStCloseHorizonReport waits until no report is reading.
func Testing_WaitStCloseHorizonReport() {
	stCloseHorizonReports.stateLock.Lock()
	done := stCloseHorizonReports.done
	stCloseHorizonReports.stateLock.Unlock()
	if done != nil {
		<-done
	}
}

// Reports whether a report is due at now and none is reading, and if so takes
// it, with the channel its end closes.
func (self *stCloseHorizonCollector) begin(now time.Time) (chan struct{}, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.reading || !self.reportTime.IsZero() && now.Sub(self.reportTime) < stCloseHorizonReportInterval {
		return nil, false
	}
	self.reportTime, self.reading, self.done = now, true, make(chan struct{})
	return self.done, true
}

// Ends the reading report.
func (self *stCloseHorizonCollector) end(done chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.done == done {
		self.reading, self.done = false, nil
	}
	close(done)
}

func (self *stCloseHorizonCollector) set(report *stCloseHorizonReport) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.report = report
}

func (self *stCloseHorizonCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- stCloseHorizonUntilDesc
	descs <- stCloseHorizonRemainingDesc
	descs <- stCloseHorizonEpochsDesc
	descs <- stCloseRunwayEpochsDesc
	descs <- stCloseHighestFeeRunwayEpochsDesc
	descs <- stCloseHorizonSampleDesc
}

func (self *stCloseHorizonCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	report := self.report
	self.stateLock.Unlock()
	if report == nil {
		return
	}
	for authority, until := range report.until {
		metrics <- prometheus.MustNewConstMetric(stCloseHorizonUntilDesc, prometheus.GaugeValue, stLedgerV2Timestamp(until), authority)
	}
	for authority, remaining := range report.remaining {
		metrics <- prometheus.MustNewConstMetric(stCloseHorizonRemainingDesc, prometheus.GaugeValue, remaining, authority)
	}
	for authority, epochs := range report.epochs {
		metrics <- prometheus.MustNewConstMetric(stCloseHorizonEpochsDesc, prometheus.GaugeValue, epochs, authority)
	}
	for wallet, epochs := range report.runway {
		metrics <- prometheus.MustNewConstMetric(stCloseRunwayEpochsDesc, prometheus.GaugeValue, epochs, wallet)
	}
	for wallet, epochs := range report.highestFeeRunway {
		metrics <- prometheus.MustNewConstMetric(stCloseHighestFeeRunwayEpochsDesc, prometheus.GaugeValue, epochs, wallet)
	}
	metrics <- prometheus.MustNewConstMetric(stCloseHorizonSampleDesc, prometheus.GaugeValue, stLedgerV2Timestamp(report.sampleTime))
}
