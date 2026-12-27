package controller

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

func stCloseHorizonTestPolicy(validUntil time.Time) *server.StOperatorGasPolicy {
	return &server.StOperatorGasPolicy{
		ChainId:                     945,
		GenesisHash:                 "0x" + strings.Repeat("ab", 32),
		NoId:                        1,
		ValidUntil:                  validUntil.Unix(),
		MaximumLifetimeLiabilityWei: "50000000000000000000",
		MaximumLifetimeAttempts:     10_000,
	}
}

func stCloseHorizonTestAlpha(alpha int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(alpha), big.NewInt(1_000_000_000))
}

// Every series a registry serves, sorted, as name{labels} value.
func stCloseHorizonTestGather(t testing.TB, gatherer prometheus.Gatherer, prefix string) []string {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := []string{}
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), prefix) {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := ""
			for _, label := range metric.GetLabel() {
				labels += fmt.Sprintf("%s=%s,", label.GetName(), label.GetValue())
			}
			series = append(series, fmt.Sprintf("%s{%s} %v", family.GetName(), labels, metric.GetGauge().GetValue()))
		}
	}
	sort.Strings(series)
	return series
}

// The report: when the gas policy lapses, the unspent fraction of its lifetime
// caps, and the whole epoch-cap deposits the campaign cap still admits. Mainnet's
// shape on 2026-12-15: a campaign cap of 156,000 alpha with 3,000 reserved and a
// 3,000 alpha epoch cap covers 51 more epochs.
func TestStCloseHorizonReport(t *testing.T) {
	now := time.Unix(1_797_000_000, 0).UTC()
	until := now.Add(300 * 24 * time.Hour)
	sources := &stCloseHorizonSources{
		gasPolicy: func() *server.StOperatorGasPolicy { return stCloseHorizonTestPolicy(until) },
		gasUsed: func(*server.StOperatorGasPolicy) (*big.Int, uint64, error) {
			// 10 TAO of 50, 2,500 attempts of 10,000
			return new(big.Int).Mul(big.NewInt(10), big.NewInt(1_000_000_000_000_000_000)), 2_500, nil
		},
		campaign: func() (*big.Int, *big.Int, *big.Int, error) {
			return stCloseHorizonTestAlpha(3_000), stCloseHorizonTestAlpha(156_000), stCloseHorizonTestAlpha(3_000), nil
		},
	}
	report, err := stCloseHorizonReadFrom(now, sources)
	if err != nil {
		t.Fatal(err)
	}
	if !report.until[StCloseHorizonOperatorGasPolicy].Equal(until) || report.remaining[StCloseHorizonOperatorGasLifetimeLiability] != 0.8 ||
		report.remaining[StCloseHorizonOperatorGasLifetimeAttempts] != 0.75 || report.epochs[StCloseHorizonCampaignDepositCap] != 51 {
		t.Fatalf("%+v", report)
	}

	// spent caps report none left, never below zero
	sources.gasUsed = func(*server.StOperatorGasPolicy) (*big.Int, uint64, error) {
		return new(big.Int).Mul(big.NewInt(60), big.NewInt(1_000_000_000_000_000_000)), 12_000, nil
	}
	sources.campaign = func() (*big.Int, *big.Int, *big.Int, error) {
		return stCloseHorizonTestAlpha(157_000), stCloseHorizonTestAlpha(156_000), stCloseHorizonTestAlpha(3_000), nil
	}
	if report, err = stCloseHorizonReadFrom(now, sources); err != nil {
		t.Fatal(err)
	}
	if report.remaining[StCloseHorizonOperatorGasLifetimeLiability] != 0 || report.remaining[StCloseHorizonOperatorGasLifetimeAttempts] != 0 || report.epochs[StCloseHorizonCampaignDepositCap] != 0 {
		t.Fatalf("%+v", report)
	}

	// what cannot be read is left out, and the rest is still reported
	sources.gasUsed = func(*server.StOperatorGasPolicy) (*big.Int, uint64, error) {
		return nil, 0, errors.New("journal unavailable")
	}
	sources.campaign = func() (*big.Int, *big.Int, *big.Int, error) {
		return nil, nil, nil, errors.New("rpc unavailable")
	}
	report, err = stCloseHorizonReadFrom(now, sources)
	if err == nil || !strings.Contains(err.Error(), "journal unavailable") || !strings.Contains(err.Error(), "rpc unavailable") {
		t.Fatalf("error %v", err)
	}
	if !report.until[StCloseHorizonOperatorGasPolicy].Equal(until) || len(report.remaining) != 0 || len(report.epochs) != 0 {
		t.Fatalf("%+v", report)
	}

	// no policy, no coordinator reader: nothing to report, and no error
	report, err = stCloseHorizonReadFrom(now, &stCloseHorizonSources{gasPolicy: func() *server.StOperatorGasPolicy { return nil }})
	if err != nil || len(report.until) != 0 || len(report.remaining) != 0 || len(report.epochs) != 0 || len(report.runway) != 0 || len(report.highestFeeRunway) != 0 {
		t.Fatalf("%+v %v", report, err)
	}
}

// The collector serves the latest report whole, with authority labels only, and
// nothing before the first; a report is due at most every
// stCloseHorizonReportInterval.
func TestStCloseHorizonCollector(t *testing.T) {
	collector := &stCloseHorizonCollector{}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	if got := stCloseHorizonTestGather(t, registry, ""); len(got) != 0 {
		t.Fatalf("before a report: %q", got)
	}
	at := time.Unix(1_797_000_000, 0).UTC()
	collector.set(&stCloseHorizonReport{
		sampleTime: at,
		until:      map[string]time.Time{StCloseHorizonOperatorGasPolicy: time.Unix(1_822_953_600, 0)},
		remaining:  map[string]float64{StCloseHorizonOperatorGasLifetimeLiability: 0.8, StCloseHorizonOperatorGasLifetimeAttempts: 0.75},
		epochs:     map[string]float64{StCloseHorizonCampaignDepositCap: 51},
		runway:     map[string]float64{StCloseRunwayFunderUsdc: 4.25, StCloseRunwayRootSignerTao: math.Inf(1)},

		highestFeeRunway: map[string]float64{StCloseRunwayRootSignerTao: 1.5},
	})
	want := []string{
		"urnetwork_st_close_horizon_remaining_epochs{authority=campaign_deposit_cap,} 51",
		"urnetwork_st_close_horizon_remaining_ratio{authority=operator_gas_lifetime_attempts,} 0.75",
		"urnetwork_st_close_horizon_remaining_ratio{authority=operator_gas_lifetime_liability,} 0.8",
		"urnetwork_st_close_horizon_sample_timestamp_seconds{} 1.797e+09",
		"urnetwork_st_close_horizon_timestamp_seconds{authority=operator_gas_policy,} 1.8229536e+09",
		"urnetwork_st_close_runway_epochs{wallet=funder_usdc,} 4.25",
		"urnetwork_st_close_runway_epochs{wallet=root_signer_tao,} +Inf",
		"urnetwork_st_close_runway_highest_fee_epochs{wallet=root_signer_tao,} 1.5",
	}
	if got := stCloseHorizonTestGather(t, registry, ""); !slices.Equal(got, want) {
		t.Errorf("served\n  %q\nwant\n  %q", got, want)
	}
	begin := func(at time.Time) bool {
		done, ok := collector.begin(at)
		if ok {
			collector.end(done)
		}
		return ok
	}
	if !begin(at) || begin(at.Add(stCloseHorizonReportInterval-time.Second)) || !begin(at.Add(stCloseHorizonReportInterval)) {
		t.Error("reports are not spaced by stCloseHorizonReportInterval")
	}
	// while a report reads, no other starts, even when one is due
	done, ok := collector.begin(at.Add(2 * stCloseHorizonReportInterval))
	if !ok || begin(at.Add(3*stCloseHorizonReportInterval)) {
		t.Fatal("a second report started while one was reading")
	}
	collector.end(done)
	if !begin(at.Add(3 * stCloseHorizonReportInterval)) {
		t.Error("no report started after the reading one ended")
	}
}

// The root cause: the operator gas policy that every deposit, v2 close, commit
// and finalize signs under expires and spends its lifetime caps, and nothing
// reported either, so the close would stop the day it lapsed with no warning
// (sn EPOCH-CLOSE-AUTONOMY.md). A sync turn's step report call now also
// serves when the policy lapses and what its lifetime caps have left, read from
// st.yml and the gas journal.
func TestStCloseHorizonMetricsReadTheSettlement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		SetStClient(newStubStClient(&StEpochState{}))
		defer SetStClient(nil)
		until := time.Unix(1_822_953_600, 0).UTC()
		f.cfg.OperatorGasPolicy = stCloseHorizonTestPolicy(until)
		state := &StEpochState{Epoch: 7, PendingEpoch: 7, EpochStartBlock: f.chain.end(6), TEpochBlocks: f.chain.epochBlocks, HeadBlock: f.chain.end(6) + 150, HeadBlockTime: server.NowUtc()}

		Testing_ResetStPublishStepReports()
		Testing_ResetStCloseHorizonReports()
		StPublishStepMetrics(f.ctx, state)
		// the report reads beside the turn
		Testing_WaitStCloseHorizonReport()
		want := []string{
			"urnetwork_st_close_horizon_remaining_ratio{authority=operator_gas_lifetime_attempts,} 1",
			"urnetwork_st_close_horizon_remaining_ratio{authority=operator_gas_lifetime_liability,} 1",
			"urnetwork_st_close_horizon_timestamp_seconds{authority=operator_gas_policy,} 1.8229536e+09",
		}
		got := slices.DeleteFunc(stCloseHorizonTestGather(t, prometheus.DefaultGatherer, "urnetwork_st_close_horizon_"), func(series string) bool {
			return strings.HasPrefix(series, "urnetwork_st_close_horizon_sample_")
		})
		if !slices.Equal(got, want) {
			t.Fatalf("served\n  %q\nwant\n  %q", got, want)
		}
	})
}
