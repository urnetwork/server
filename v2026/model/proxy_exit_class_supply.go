package model

// The residential lock's supply by class and region
// (HOSTED-PROXY-RESIDENTIAL-LOCK.md §5): how many distinct exits a locked
// unique-exit proxy could be given in each region, beside the exits of every
// other class there. The unique-exit sweep sets it with the country supply
// (setUniqueExitSupplyGauge), on any one taskworker replica, so its panels read
// only the replica whose snapshot is fresh.

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The classes of the supply gauge.
const (
	// a provider behind the key passes the residential lock
	UniqueExitSupplyClassResidential = "residential"
	// no provider behind the key passes it: hosting, unknown, risk, an
	// unclassified or stale egress, or a flagged connection
	UniqueExitSupplyClassOther = "other"
)

var (
	proxyUniqueExitSupplyClassKeys = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_class_keys",
		Help: "Distinct fresh provider egress keys by country, region and class: residential when a provider behind the key passes the residential lock, other otherwise. A region without a residential key is summed into its country's series with an empty region",
	}, []string{"country", "region", "class"})
	proxyUniqueExitSupplyClassSnapshot = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_class_snapshot_timestamp_seconds",
		Help: "Unix time this replica last set the unique-exit supply gauge by class and region",
	})
)

func init() {
	prometheus.MustRegister(
		proxyUniqueExitSupplyClassKeys,
		proxyUniqueExitSupplyClassSnapshot,
	)
}

// The distinct fresh egress keys of a country and region, and whether any
// provider behind each key passes the residential lock: a residential egress
// class observed since $2 over a connection whose rollup carries neither ARIN
// flag (residentialExitClientIdsSql). The rollup is read only for a
// residential egress, by its primary key, so the read stays one pass over the
// fresh egress rows. A region is the egress location's own region; a key
// whose location has none, or is not stored, has an empty region.
const uniqueExitSupplyClassSql = `
	SELECT
		keyed.country_code,
		keyed.region,
		keyed.residential,
		count(*)
	FROM (
		SELECT
			egress.country_code,
			COALESCE(region.location_name, '') AS region,
			egress.egress_key,
			bool_or(
				egress.egress_class = $3 AND
				$2 <= egress.egress_class_observed_at AND
				EXISTS (
					SELECT 1
					FROM network_client_location_reliability AS reliability
					WHERE
						reliability.client_id = egress.client_id AND
						NOT reliability.arin_risk AND
						NOT reliability.arin_non_quality
				)
			) AS residential
		FROM provider_egress_location AS egress
		LEFT JOIN location AS place ON
			place.location_id = egress.location_id
		LEFT JOIN location AS region ON
			region.location_id = place.region_location_id
		WHERE
			egress.egress_key IS NOT NULL AND
			$1 <= egress.egress_key_observed_at
		GROUP BY 1, 2, 3
	) AS keyed
	GROUP BY 1, 2, 3
`

// One row of the read: the keys of a country and region in one class.
type uniqueExitSupplyClassCount struct {
	countryCode string
	region      string
	residential bool
	keys        int
}

// One series of the gauge.
type uniqueExitSupplyClassSeries struct {
	country string
	region  string
	class   string
}

func readUniqueExitSupplyClassCounts(
	ctx context.Context,
	keyObservedSince time.Time,
	classObservedSince time.Time,
) []uniqueExitSupplyClassCount {
	counts := []uniqueExitSupplyClassCount{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			uniqueExitSupplyClassSql,
			keyObservedSince.UTC(),
			classObservedSince.UTC(),
			ProviderEgressClassResidential,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var count uniqueExitSupplyClassCount
				server.Raise(result.Scan(&count.countryCode, &count.region, &count.residential, &count.keys))
				counts = append(counts, count)
			}
		})
	}, server.OptReadOnly())
	return counts
}

// uniqueExitSupplyClassGauge folds the read into the gauge's series. A region
// with a residential key keeps its own series in both classes, the
// comparison the lock's customers need (a US state, say); every other region
// of a country is summed into the country's series with an empty region, so
// the gauge grows with the regions that have residential supply rather than
// with every region that has a provider.
func uniqueExitSupplyClassGauge(counts []uniqueExitSupplyClassCount) map[uniqueExitSupplyClassSeries]int {
	type place struct {
		countryCode string
		region      string
	}
	residentialPlaces := map[place]bool{}
	for _, count := range counts {
		if count.residential && 0 < count.keys {
			residentialPlaces[place{count.countryCode, count.region}] = true
		}
	}
	series := map[uniqueExitSupplyClassSeries]int{}
	for _, count := range counts {
		region := count.region
		if !residentialPlaces[place{count.countryCode, region}] {
			region = ""
		}
		class := UniqueExitSupplyClassOther
		if count.residential {
			class = UniqueExitSupplyClassResidential
		}
		series[uniqueExitSupplyClassSeries{country: count.countryCode, region: region, class: class}] += count.keys
	}
	return series
}

// setUniqueExitSupplyClassGauge reads and sets the gauge. Keys are fresh as
// the country supply counts them (UniqueExitSettings.EgressKeyMaxAge), and a
// class as the lock trusts it (ResidentialExitSettings.ClassMaxAge). A failed
// read leaves the last values and their snapshot time, which the panels then
// drop as stale.
func setUniqueExitSupplyClassGauge(ctx context.Context, now time.Time, settings *UniqueExitSettings) {
	server.HandleError(func() {
		counts := readUniqueExitSupplyClassCounts(
			ctx,
			now.Add(-settings.EgressKeyMaxAge),
			now.Add(-GetResidentialExitSettings().ClassMaxAge),
		)
		proxyUniqueExitSupplyClassKeys.Reset()
		for series, keys := range uniqueExitSupplyClassGauge(counts) {
			proxyUniqueExitSupplyClassKeys.WithLabelValues(series.country, series.region, series.class).Set(float64(keys))
		}
		proxyUniqueExitSupplyClassSnapshot.Set(float64(server.NowUtc().Unix()))
	})
}
