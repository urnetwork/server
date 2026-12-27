// Private version distributions for the providers dashboard.
package controller

import (
	"context"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var statsDeviceVersionsGauge = newStatsGaugeVec(
	"device_versions",
	"Connected top-level clients by population and reported device app version; top 50 plus unknown and other",
	"population", "version",
)

var statsDeviceVersionsObservedGauge = newStatsGauge(
	"device_versions_observed_at_seconds",
	"Database snapshot time of the connected device version distribution",
)

// The distribution as the fleet shares it (stats_shared_read.go), with the
// database's own snapshot time.
type statsDeviceVersions struct {
	Counts     []model.DeviceVersionCount
	ObservedAt time.Time
}

var statsDeviceVersionsRead = newStatsSharedRead[statsDeviceVersions]("device_versions:v1")

func statsRefreshDeviceVersions(ctx context.Context) {
	snapshot, err := statsDeviceVersionsRead.get(ctx, statsSharedReadFleetScope, func(ctx context.Context, _ time.Time) (versions statsDeviceVersions, err error) {
		versions.Counts, versions.ObservedAt, err = model.ReadDeviceVersionStats(ctx)
		return
	})
	if err != nil {
		if !statsDeviceVersionsRead.holds(err) {
			statsPublishDeviceVersions(statsDeviceVersionsGauge, statsDeviceVersionsObservedGauge, nil, time.Time{}, err)
		}
		return
	}
	statsPublishDeviceVersions(statsDeviceVersionsGauge, statsDeviceVersionsObservedGauge, snapshot.Value.Counts, snapshot.Value.ObservedAt, nil)
}

func statsPublishDeviceVersions(versions *statsGaugeVec, observed *statsGauge, counts []model.DeviceVersionCount, observedAt time.Time, err error) {
	if err != nil {
		versions.replace(nil)
		observed.unset()
		glog.Infof("[stats]device versions unavailable: %v\n", err)
		return
	}
	values := make([]statsLabeledValue, 0, len(counts))
	for _, count := range counts {
		values = append(values, statsLabeledValue{labelValues: []string{count.Population, count.Version}, value: float64(count.Count)})
	}
	versions.replace(values)
	observed.set(float64(observedAt.UnixMicro()) / 1e6)
}
