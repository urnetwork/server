// The size of the pool a client score export published: counted by the export,
// and published with its supply by the one process that holds the newest.
package model

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The pool of an export is published with its supply, and not without one.
func TestClientScoreSupplyPublishesThePool(t *testing.T) {
	clock := newSupplyTestClock(time.Unix(1_800_000_000, 0))
	collector := supplyTestProcess(clock, "taskworker-a", &supplyTestLease{now: clock.now})
	measurement := supplyTestMeasurement(clock.now(), 5, "de")
	poolSeries := func() map[string]float64 {
		registry := prometheus.NewPedanticRegistry()
		registry.MustRegister(collector)
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		series := map[string]float64{}
		for _, family := range families {
			if family.GetName() == "urnetwork_client_score_pool_providers" {
				for _, metric := range family.Metric {
					if len(metric.Label) != 1 || metric.Label[0].GetName() != "state" {
						t.Fatalf("pool labels %v", metric.Label)
					}
					series[metric.Label[0].GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
		return series
	}
	collector.publish(t.Context(), measurement)
	if series := poolSeries(); len(series) != 0 {
		t.Errorf("an export without a pool published %v", series)
	}
	clock.advance(time.Minute)
	measurement = supplyTestMeasurement(clock.now(), 5, "de")
	measurement.pool = &clientScorePool{onlineCount: 84_204, reliabilityFailedCount: 8_306}
	collector.publish(t.Context(), measurement)
	if series := poolSeries(); fmt.Sprint(series) != fmt.Sprint(map[string]float64{"online": 84_204, "reliability_failed": 8_306}) {
		t.Errorf("the pool published %v", series)
	}
}

// The export counts its pool: the providers it put online, and those it left
// out for a reliability floor.
func TestUpdateClientScoresCountsItsPool(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Pool City", "Pool Region", "Pool Country", "zz")
		for providerIndex := range 5 {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, server.NowUtc(), 10, 0)
			hourWeight := 1.0
			if providerIndex < 2 {
				hourWeight = 0.5
			}
			egressTestReliability(ctx, provider.clientId, 0, 1, 1)
			egressTestReliability(ctx, provider.clientId, 1, hourWeight, hourWeight)
			egressTestReliability(ctx, provider.clientId, 2, 1, 1)
		}
		egressTestPasses(ctx, t)
		supply := clientScoreSupplyMetrics.current()
		if supply == nil || supply.pool == nil || *supply.pool != (clientScorePool{onlineCount: 3, reliabilityFailedCount: 2}) {
			t.Errorf("the export's pool is %+v, want 3 online and 2 failing a floor", supply)
		}
	})
}
