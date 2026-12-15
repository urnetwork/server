package controller

// st_close_horizon_metrics.go — how long each standing authority the settlement
// close depends on still holds, so that each one pages weeks before it lapses,
// with no configuration (factury sn25/EPOCH-CLOSE-AUTONOMY.md; owner rule
// 2026-12-15: every epoch closes itself, with no deploy, configuration or vault
// change per epoch).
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
// and how many more epochs the campaign cap covers at the epoch cap in force. An
// authority that cannot be read this time is left out of the report and logged
// at Error; the others are still served. Authority names only: no address, key
// or hash in a label.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
// costs one small journal sum and two coordinator reads.
const stCloseHorizonReportInterval = 10 * time.Minute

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
	stCloseHorizonSampleDesc = prometheus.NewDesc(
		"urnetwork_st_close_horizon_sample_timestamp_seconds",
		"When this process last reported the close horizons. Each process serves its last report, so readers take the newest sample's series; a process that has not reported has none.",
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
}

type stCloseHorizonReport struct {
	sampleTime time.Time
	until      map[string]time.Time
	remaining  map[string]float64
	epochs     map[string]float64
}

// Reads a report at now. Each authority is read on its own: one that fails is
// left out and its error returned with the rest of the report.
func stCloseHorizonReadFrom(now time.Time, sources *stCloseHorizonSources) (*stCloseHorizonReport, error) {
	report := &stCloseHorizonReport{sampleTime: now, until: map[string]time.Time{}, remaining: map[string]float64{}, epochs: map[string]float64{}}
	var errs []error
	if policy := sources.gasPolicy(); policy != nil {
		report.until[StCloseHorizonOperatorGasPolicy] = time.Unix(policy.ValidUntil, 0).UTC()
		if err := stCloseHorizonGasLifetime(report, policy, sources.gasUsed); err != nil {
			errs = append(errs, fmt.Errorf("operator gas lifetime: %w", err))
		}
	}
	if sources.campaign != nil {
		reserved, campaignCap, epochCap, err := sources.campaign()
		if err == nil {
			err = stCloseHorizonCampaign(report, reserved, campaignCap, epochCap)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("campaign deposit cap: %w", err))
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
// journal, and the coordinator at a finalized block for the epoch the sync
// turn's clock is in.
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
	}
	return sources
}

// Serves the latest report. A report replaces the last one whole.
type stCloseHorizonCollector struct {
	stateLock  sync.Mutex
	report     *stCloseHorizonReport
	reportTime time.Time
}

var stCloseHorizonReports = &stCloseHorizonCollector{}

func init() {
	prometheus.MustRegister(stCloseHorizonReports)
}

// Reports the close horizons on a sync turn, at most every
// stCloseHorizonReportInterval in this process. It never stops the turn: what
// fails is logged at Error, and the rest is served.
func stCloseHorizonMetrics(ctx context.Context, cfg *StConfig, state *StEpochState, now time.Time) {
	if cfg == nil || !cfg.Enabled || state == nil || !stCloseHorizonReports.begin(now) {
		return
	}
	server.HandleError(func() {
		report, err := stCloseHorizonReadFrom(now, stCloseHorizonSourcesFor(ctx, cfg, state))
		if err != nil {
			glog.Errorf("[st]close horizons were not all reported: %s\n", stScrubEndpoints(err.Error()))
		}
		stCloseHorizonReports.set(report)
	})
}

// Testing_ResetStCloseHorizonReports forgets this process's last report, so the
// next sync turn reports at once.
func Testing_ResetStCloseHorizonReports() {
	stCloseHorizonReports.stateLock.Lock()
	defer stCloseHorizonReports.stateLock.Unlock()
	stCloseHorizonReports.report, stCloseHorizonReports.reportTime = nil, time.Time{}
}

// Reports whether a report is due at now, and if so takes it.
func (self *stCloseHorizonCollector) begin(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.reportTime.IsZero() && now.Sub(self.reportTime) < stCloseHorizonReportInterval {
		return false
	}
	self.reportTime = now
	return true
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
	metrics <- prometheus.MustNewConstMetric(stCloseHorizonSampleDesc, prometheus.GaugeValue, stLedgerV2Timestamp(report.sampleTime))
}
