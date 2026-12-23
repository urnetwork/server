// The A/B's comparison of its arms (subnet_latency_split_ab.go), from the
// newest drained block as stored: in each arm, the shared subnets' reliability
// as the rows carry it (the stored latency share in the treated arm, 1/k in the
// control), how many providers effectively hold it, the reliability-weighted
// latency and URL success of their providers, and the providers carrying more
// than their measured throughput. The stop rules compare the arms
// (grafana/dashboards/taskworker.json and the warp alert rules). Computed with
// the shadow (subnet_latency_shadow.go) and published with it.
package model

import (
	"math"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// One arm's figures.
type subnetLatencyArm struct {
	sharedSubnets int
	providers     int
	// Σ over shared subnets of 1 / Σ stored share²
	effectiveProviders float64
	// stored-share-weighted latency sums and weights, by signal
	latencySums    map[string]float64
	latencyWeights map[string]float64
	// stored-share-weighted URL success ratio sum and weight
	successSum    float64
	successWeight float64
	// providers whose block load passed their measured throughput
	overCapacity int
}

func newSubnetLatencyArm() *subnetLatencyArm {
	return &subnetLatencyArm{
		latencySums:    map[string]float64{},
		latencyWeights: map[string]float64{},
	}
}

// The arms of a block as stored.
func newSubnetLatencyArms(
	blockNumber int64,
	rows []subnetLatencyBlockRow,
	urlTcpMillis map[server.Id]float64,
	okCounts map[server.Id]int64,
	totalCounts map[server.Id]int64,
	settings *SubnetLatencySplitSettings,
) map[string]*subnetLatencyArm {
	arms := map[string]*subnetLatencyArm{
		subnetLatencySplitArmTreated: newSubnetLatencyArm(),
		subnetLatencySplitArmControl: newSubnetLatencyArm(),
	}
	blockTime := reliabilityBlockTime(blockNumber)
	keys, subnetRows := subnetLatencySubnetRows(rows)
	for _, key := range keys {
		keyRows := subnetRows[key]
		if len(keyRows) < 2 {
			continue
		}
		arm := arms[subnetLatencySplitArm([]byte(key), blockTime)]
		members := subnetLatencySplitMembers(keyRows, urlTcpMillis, ReliabilityBlockDuration)
		// the latencies by the signal each member is compared by, as the
		// split compares them
		split := newSubnetLatencySplit(members, settings)
		k := float64(len(keyRows))
		squares := float64(0)
		for i, row := range keyRows {
			share := 1 / k
			if row.storedSharePpb != nil {
				share = float64(*row.storedSharePpb) / float64(subnetLatencyShareScale)
			}
			squares += share * share
			if latencyMillis := split.latencyMillis[i]; !math.IsNaN(latencyMillis) {
				arm.latencySums[split.memberSignals[i]] += share * latencyMillis
				arm.latencyWeights[split.memberSignals[i]] += share
			}
			if total := totalCounts[row.clientId]; 0 < total {
				arm.successSum += share * float64(okCounts[row.clientId]) / float64(total)
				arm.successWeight += share
			}
			if member := members[i]; 0 < member.capacityBytesPerSecond && member.capacityBytesPerSecond < member.loadBytesPerSecond {
				arm.overCapacity += 1
			}
		}
		arm.sharedSubnets += 1
		arm.providers += len(keyRows)
		if 0 < squares {
			arm.effectiveProviders += 1 / squares
		}
	}
	return arms
}

var (
	subnetLatencyArmProvidersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_split_arm_providers",
		"Providers of the shared subnets of each arm of the latency split test in the newest drained block: treated (reliability as the stored latency split) and control (1/k)",
		[]string{"arm"}, nil,
	)
	subnetLatencyArmEffectiveProvidersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_split_arm_effective_providers",
		"Effective providers holding each arm's shared subnets' reliability as stored (the sum over subnets of 1 / sum of squared shares)",
		[]string{"arm"}, nil,
	)
	subnetLatencyArmLatencyDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_split_arm_latency_ms",
		"Reliability-weighted latency of each arm's providers as stored, in ms, by the signal each is compared by; the treated arm should be lower",
		[]string{"arm", "signal"}, nil,
	)
	subnetLatencyArmUrlSuccessDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_split_arm_url_success_ratio",
		"Reliability-weighted URL probe success ratio of each arm's providers as stored, over the last hour; a stop rule fires when the treated arm falls 5 points below the control",
		[]string{"arm"}, nil,
	)
	subnetLatencyArmOverCapacityDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_split_arm_over_capacity_providers",
		"Providers of each arm's shared subnets whose block load passed their measured throughput; a stop rule compares the arms' shares of them",
		[]string{"arm"}, nil,
	)
)

// The arms' figures, for the shadow collector.
func collectSubnetLatencyArms(ch chan<- prometheus.Metric, arms map[string]*subnetLatencyArm) {
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	for _, armName := range []string{subnetLatencySplitArmTreated, subnetLatencySplitArmControl} {
		arm := arms[armName]
		if arm == nil {
			continue
		}
		gauge(subnetLatencyArmProvidersDesc, float64(arm.providers), armName)
		gauge(subnetLatencyArmEffectiveProvidersDesc, arm.effectiveProviders, armName)
		for _, signal := range []string{SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt} {
			if 0 < arm.latencyWeights[signal] {
				gauge(subnetLatencyArmLatencyDesc, arm.latencySums[signal]/arm.latencyWeights[signal], armName, signal)
			}
		}
		if 0 < arm.successWeight {
			gauge(subnetLatencyArmUrlSuccessDesc, arm.successSum/arm.successWeight, armName)
		}
		gauge(subnetLatencyArmOverCapacityDesc, float64(arm.overCapacity), armName)
	}
}

// The descriptions of the arms' figures, for the shadow collector.
func describeSubnetLatencyArms(ch chan<- *prometheus.Desc) {
	ch <- subnetLatencyArmProvidersDesc
	ch <- subnetLatencyArmEffectiveProvidersDesc
	ch <- subnetLatencyArmLatencyDesc
	ch <- subnetLatencyArmUrlSuccessDesc
	ch <- subnetLatencyArmOverCapacityDesc
}
