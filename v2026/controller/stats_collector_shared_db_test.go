package controller

// Two collectors on one database and one Redis, as two taskworkers are.

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Counts the statements of the six fleet-wide reads, by the read.
type statsFleetReadTrace struct {
	stateLock sync.Mutex
	counts    map[string]int
}

// The read a statement belongs to, "" for any other statement. The two users
// counts are one statement with two start times.
func statsFleetReadOf(sql string) string {
	switch {
	case strings.TrimSpace(sql) == "SELECT COUNT(*) FROM network":
		return "networks"
	case strings.Contains(sql, "COUNT(DISTINCT network_client_location_reliability.city_location_id)"):
		return "providers by country"
	case strings.Contains(sql, "SELECT COUNT(client_id)") && strings.Contains(sql, "$1 <= contract_time") && !strings.Contains(sql, "create_time"):
		return "users of 24 hours and of the epoch"
	case strings.Contains(sql, "WITH clients AS MATERIALIZED") && strings.Contains(sql, "device.client_version"):
		return "device versions"
	case strings.Contains(sql, "AS window_reading"):
		return "provider capabilities"
	}
	return ""
}

func (self *statsFleetReadTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if read := statsFleetReadOf(data.SQL); read != "" {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.counts[read] += 1
	}
	return ctx
}

// Nothing to record after a statement.
func (self *statsFleetReadTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func (self *statsFleetReadTrace) snapshot() map[string]int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.counts)
}

// Every series the six reads feed, by name and labels.
func statsFleetReadSeries(t testing.TB) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	for _, collector := range []prometheus.Collector{
		statsTotalNetworksGauge.gauge,
		statsCountriesGauge.gauge,
		statsOnlineProvidersGauge.gauge,
		statsOnlineProvidersByCountryGauge.gauge,
		statsOnlineProvidersByIpFamilyGauge.gauge,
		statsProviderRegionsGauge.gauge,
		statsProviderCitiesGauge.gauge,
		statsUsers24hGauge.gauge,
		statsEpochUsersGauge.epoch.gauge,
		statsEpochUsersGauge.block.gauge,
		statsDeviceVersionsGauge.gauge,
		statsDeviceVersionsObservedGauge.gauge,
		statsProviderCapabilitiesGauge.gauge,
		statsProviderCapabilityAgeGauge.gauge,
		statsProviderCapabilityKeyExchangeGauge.gauge,
		statsProviderCapabilitiesObservedGauge.gauge,
	} {
		registry.MustRegister(collector)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.Metric {
			labels := []string{}
			for _, label := range metric.Label {
				labels = append(labels, label.GetName()+"="+label.GetValue())
			}
			series[fmt.Sprintf("%s{%s}", family.GetName(), strings.Join(labels, ","))] = metric.GetGauge().GetValue()
		}
	}
	return series
}

// Clears what the last collector exported, so the next one's series are its
// own.
func resetStatsFleetReadSeries() {
	for _, gauge := range []*statsGauge{
		statsTotalNetworksGauge,
		statsCountriesGauge,
		statsOnlineProvidersGauge,
		statsProviderRegionsGauge,
		statsProviderCitiesGauge,
		statsUsers24hGauge,
		statsEpochUsersGauge.epoch,
		statsEpochUsersGauge.block,
		statsDeviceVersionsObservedGauge,
		statsProviderCapabilitiesObservedGauge,
	} {
		gauge.set(-1)
	}
	for _, vec := range []*statsGaugeVec{
		statsOnlineProvidersByCountryGauge,
		statsOnlineProvidersByIpFamilyGauge,
		statsDeviceVersionsGauge,
		statsProviderCapabilitiesGauge,
		statsProviderCapabilityAgeGauge,
		statsProviderCapabilityKeyExchangeGauge,
	} {
		vec.replace(nil)
	}
}

// One network with one connected provider in the city, in use now.
func addStatsFleetProvider(ctx context.Context, city *model.Location, name string, version string) {
	networkId, clientId, deviceId := server.NewId(), server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "", "")
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE device SET client_version = $2 WHERE device_id = $1`, deviceId, version))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET contract_time = $2 WHERE client_id = $1`, clientId, now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, connection_host, connection_service, connection_block)
			VALUES ($1, $2, true, $3, 'connect.example', 'connect', 'test')
		`, clientId, server.NewId(), now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_location_reliability (
				client_id, network_id, update_block_number, city_location_id, region_location_id, country_location_id,
				client_address_hash_count, location_count, connected, ipv4_proven, ipv6_proven
			)
			VALUES ($1, $2, 1, $3, $4, $5, 1, 1, true, true, false)
		`, clientId, networkId, city.CityLocationId, city.RegionLocationId, city.CountryLocationId))
	})
	model.SetProvide(ctx, clientId, map[model.ProvideMode][]byte{
		model.ProvideModePublic: []byte("public-secret"),
	})
}

// Root cause: every collector made the same six database reads in each period
// and exported the same values. The first of two collectors now reads and the
// second exports the stored values, with the source reads' own times, although
// the database has changed in between. Before the change this failed with
// "networks: 2 reads for two collectors, want 1".
func TestStatsTwoCollectorsMakeOneReadEach(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sydney := &model.Location{
			LocationType: model.LocationTypeCity,
			City:         "Sydney",
			Region:       "New South Wales",
			Country:      "Australia",
			CountryCode:  "au",
		}
		model.CreateLocation(ctx, sydney)
		addStatsFleetProvider(ctx, sydney, "stats-fleet-one", "1.2.3")

		trace := &statsFleetReadTrace{counts: map[string]int{}}
		scope, err := server.NewTestPgQueryScope(ctx, trace)
		server.Raise(err)
		defer func() {
			server.Raise(scope.Close())
		}()

		window := newStatsEpochClock().window(time.Now())
		// a db tick of the collector loop
		collect := func() map[string]float64 {
			resetStatsFleetReadSeries()
			statsRefreshDeviceVersions(ctx)
			statsRefreshProviderCapabilities(ctx)
			statsRefreshDb(ctx, window)
			return statsFleetReadSeries(t)
		}

		first := collect()
		wantCounts := map[string]int{
			"networks":                           1,
			"providers by country":               1,
			"users of 24 hours and of the epoch": 2,
			"device versions":                    1,
			"provider capabilities":              1,
		}
		if counts := trace.snapshot(); !maps.Equal(counts, wantCounts) {
			t.Fatalf("one collector made the reads %v, want %v", counts, wantCounts)
		}
		// the values are the database's, not the reset
		for name, want := range map[string]float64{
			"urnetwork_stats_total_networks{}":   1,
			"urnetwork_stats_countries{}":        1,
			"urnetwork_stats_online_providers{}": 1,
			"urnetwork_stats_online_providers_by_country{country=Australia,country_code=AU}": 1,
			"urnetwork_stats_provider_regions{}":                                             1,
			"urnetwork_stats_provider_cities{}":                                              1,
			"urnetwork_stats_users_24h{}":                                                    1,
			"urnetwork_stats_epoch_users{}":                                                  1,
			"urnetwork_stats_device_versions{population=provider,version=1.2.3}":             1,
			"urnetwork_stats_provider_capabilities{e2e=no_evidence,window=unknown}":          1,
		} {
			if value, ok := first[name]; !ok || value != want {
				t.Fatalf("%s = %f (exported %t), want %f", name, value, ok, want)
			}
		}

		// a second reader would see another network, provider, user and version
		addStatsFleetProvider(ctx, sydney, "stats-fleet-two", "1.2.4")
		second := collect()
		counts := trace.snapshot()
		for name, want := range wantCounts {
			if counts[name] != want {
				t.Errorf("%s: %d reads for two collectors, want %d", name, counts[name], want)
			}
		}
		if !maps.Equal(first, second) {
			t.Errorf("the second collector exported\n%v\nwant the first one's\n%v", second, first)
		}
	})
}
