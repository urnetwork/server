// The provider capability census for the capability probes dashboard
// (grafana/dashboards/capability-probes.json): the connected, valid public
// providers by what the capability probe last read of them (capprobe). Every
// label is a bounded enum, and the key exchange groups are capped, so the
// series count does not grow with the fleet.
package controller

import (
	"context"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var statsProviderCapabilitiesGauge = newStatsGaugeVec(
	"provider_capabilities",
	"Connected valid public providers by the capability probe's end-to-end reading (post_quantum, classical, no_responder, no_evidence, stale_evidence) and window reading (resizable, fixed, unknown without fresh evidence)",
	"e2e", "window",
)

var statsProviderCapabilityAgeGauge = newStatsGaugeVec(
	"provider_capability_evidence_age",
	"Connected valid public providers by the age of their capability evidence: 1d, 3d, 7d, stale (seven days or older) or none",
	"age",
)

var statsProviderCapabilityKeyExchangeGauge = newStatsGaugeVec(
	"provider_capability_key_exchanges",
	"Connected valid public providers with fresh negotiated end-to-end sessions by key exchange group; the eight largest plus other",
	"key_exchange",
)

var statsProviderCapabilitiesObservedGauge = newStatsGauge(
	"provider_capabilities_observed_at_seconds",
	"Database snapshot time of the provider capability census",
)

// The census as the fleet shares it (stats_shared_read.go). JSON has no pair
// keys, so the pairs are e2e reading, then window reading.
type statsProviderCapabilities struct {
	E2eWindowCounts   map[string]map[string]int64
	AgeCounts         map[string]int64
	KeyExchangeCounts map[string]int64
	ObservedAt        time.Time
}

func newStatsProviderCapabilities(stats *model.ProviderCapabilityStats) statsProviderCapabilities {
	capabilities := statsProviderCapabilities{
		E2eWindowCounts:   map[string]map[string]int64{},
		AgeCounts:         stats.Ages,
		KeyExchangeCounts: stats.KeyExchanges,
		ObservedAt:        stats.ObservedAt,
	}
	for pair, count := range stats.Pairs {
		if capabilities.E2eWindowCounts[pair[0]] == nil {
			capabilities.E2eWindowCounts[pair[0]] = map[string]int64{}
		}
		capabilities.E2eWindowCounts[pair[0]][pair[1]] = count
	}
	return capabilities
}

func (self statsProviderCapabilities) stats() *model.ProviderCapabilityStats {
	stats := &model.ProviderCapabilityStats{
		Pairs:        map[[2]string]int64{},
		Ages:         self.AgeCounts,
		KeyExchanges: self.KeyExchangeCounts,
		ObservedAt:   self.ObservedAt,
	}
	for e2e, windowCounts := range self.E2eWindowCounts {
		for window, count := range windowCounts {
			stats.Pairs[[2]string{e2e, window}] = count
		}
	}
	return stats
}

var statsProviderCapabilitiesRead = newStatsSharedRead[statsProviderCapabilities]("provider_capabilities:v1")

func statsRefreshProviderCapabilities(ctx context.Context) {
	snapshot, err := statsProviderCapabilitiesRead.get(ctx, statsSharedReadFleetScope, func(ctx context.Context, _ time.Time) (statsProviderCapabilities, error) {
		stats, err := model.ReadProviderCapabilityStats(ctx)
		if err != nil {
			return statsProviderCapabilities{}, err
		}
		return newStatsProviderCapabilities(stats), nil
	})
	if err != nil && statsProviderCapabilitiesRead.holds(err) {
		return
	}
	var stats *model.ProviderCapabilityStats
	if err == nil {
		stats = snapshot.Value.stats()
	}
	statsPublishProviderCapabilities(
		statsProviderCapabilitiesGauge,
		statsProviderCapabilityAgeGauge,
		statsProviderCapabilityKeyExchangeGauge,
		statsProviderCapabilitiesObservedGauge,
		stats,
		err,
	)
}

// A failed read withdraws the whole census rather than leaving the last one
// standing as if it were current.
func statsPublishProviderCapabilities(
	pairs *statsGaugeVec,
	ages *statsGaugeVec,
	keyExchanges *statsGaugeVec,
	observed *statsGauge,
	stats *model.ProviderCapabilityStats,
	err error,
) {
	if err != nil || stats == nil {
		pairs.replace(nil)
		ages.replace(nil)
		keyExchanges.replace(nil)
		observed.unset()
		if err != nil {
			glog.Infof("[stats]provider capabilities unavailable: %v\n", err)
		}
		return
	}
	pairValues := make([]statsLabeledValue, 0, len(stats.Pairs))
	for pair, count := range stats.Pairs {
		pairValues = append(pairValues, statsLabeledValue{labelValues: []string{pair[0], pair[1]}, value: float64(count)})
	}
	pairs.replace(pairValues)
	ageValues := make([]statsLabeledValue, 0, len(stats.Ages))
	for age, count := range stats.Ages {
		ageValues = append(ageValues, statsLabeledValue{labelValues: []string{age}, value: float64(count)})
	}
	ages.replace(ageValues)
	keyExchangeValues := make([]statsLabeledValue, 0, len(stats.KeyExchanges))
	for keyExchange, count := range stats.KeyExchanges {
		keyExchangeValues = append(keyExchangeValues, statsLabeledValue{labelValues: []string{keyExchange}, value: float64(count)})
	}
	keyExchanges.replace(keyExchangeValues)
	observed.set(float64(stats.ObservedAt.UnixMicro()) / float64(time.Second/time.Microsecond))
}
