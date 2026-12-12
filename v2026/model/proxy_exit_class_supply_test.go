package model

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A region with a residential key keeps its own series in both classes; the
// other regions of a country are summed into the country's series with an
// empty region, so the gauge grows only with the regions that have
// residential supply.
func TestUniqueExitSupplyClassGaugeKeepsTheRegionsWithResidentialSupply(t *testing.T) {
	series := uniqueExitSupplyClassGauge([]uniqueExitSupplyClassCount{
		{countryCode: "us", region: "New York", residential: true, keys: 5},
		{countryCode: "us", region: "New York", residential: false, keys: 50},
		{countryCode: "us", region: "Alaska", residential: false, keys: 3},
		{countryCode: "us", region: "Hawaii", residential: false, keys: 2},
		{countryCode: "us", region: "", residential: false, keys: 4},
		{countryCode: "ca", region: "", residential: true, keys: 1},
		{countryCode: "de", region: "Berlin", residential: false, keys: 10},
	})
	connect.AssertEqual(t, series, map[uniqueExitSupplyClassSeries]int{
		{country: "us", region: "New York", class: UniqueExitSupplyClassResidential}: 5,
		{country: "us", region: "New York", class: UniqueExitSupplyClassOther}:       50,
		{country: "us", region: "", class: UniqueExitSupplyClassOther}:               9,
		{country: "ca", region: "", class: UniqueExitSupplyClassResidential}:         1,
		{country: "de", region: "", class: UniqueExitSupplyClassOther}:               10,
	})
	connect.AssertEqual(t, len(uniqueExitSupplyClassGauge(nil)), 0)
}

// The gauge as the sweep sets it from Main's rows: a key is residential when
// any provider behind it passes the lock (a fresh residential egress over a
// connection with neither ARIN flag), and counts once; a residential egress
// over a flagged connection, an unknown egress and a stale class are other; a
// region without a residential key is summed into its country's series.
func TestUniqueExitSupplyClassGaugeCountsKeysAsTheLockAdmits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		residentialSettings := DefaultResidentialExitSettings()
		residentialSettings.ClassMaxAge = time.Hour
		defer Testing_SetResidentialExitSettings(residentialSettings)()

		newYork := &Location{LocationType: LocationTypeCity, City: "Albany", Region: "New York", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, newYork)
		texas := &Location{LocationType: LocationTypeCity, City: "Austin", Region: "Texas", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, texas)
		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Land Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)

		now := server.NowUtc()
		provider := func(location *Location, address string, egressClass string, connectionNonQuality bool, classAge time.Duration) {
			clientId := server.NewId()
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  location.LocationId,
				CountryCode: location.CountryCode,
				ObservedAt:  now,
			})
			SetProviderEgressKeyAndClass(ctx, clientId, netip.MustParseAddr(address), egressClass, 1_764_000_000, now.Add(-classAge))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client_location_reliability (client_id, update_block_number, arin_risk, arin_non_quality)
						VALUES ($1, 1, false, $2)
					`,
					clientId,
					connectionNonQuality,
				))
			})
		}
		// New York: two residential keys, one of them shared with an
		// unknown egress; a residential egress behind a flagged connection;
		// a residential class past the lock's age
		provider(newYork, "198.51.100.60", ProviderEgressClassResidential, false, 0)
		provider(newYork, "198.51.100.61", ProviderEgressClassUnknown, false, 0)
		provider(newYork, "198.51.100.61", ProviderEgressClassResidential, false, 0)
		provider(newYork, "198.51.100.62", ProviderEgressClassResidential, true, 0)
		provider(newYork, "198.51.100.63", ProviderEgressClassResidential, false, 2*time.Hour)
		// Texas: no residential key
		provider(texas, "198.51.100.64", ProviderEgressClassUnknown, false, 0)
		provider(texas, "198.51.100.65", ProviderEgressClassExcluded, false, 0)
		// Berlin: no residential key; a key past the supply's age is not counted
		provider(berlin, "198.51.100.66", ProviderEgressClassRisk, false, 0)
		provider(berlin, "198.51.100.67", ProviderEgressClassResidential, false, 2*DefaultUniqueExitSettings().EgressKeyMaxAge)

		setUniqueExitSupplyClassGauge(ctx, now, DefaultUniqueExitSettings())
		value := func(country string, region string, class string) float64 {
			return testutil.ToFloat64(proxyUniqueExitSupplyClassKeys.WithLabelValues(country, region, class))
		}
		connect.AssertEqual(t, testutil.CollectAndCount(proxyUniqueExitSupplyClassKeys), 4)
		connect.AssertEqual(t, value("us", "New York", UniqueExitSupplyClassResidential), float64(2))
		connect.AssertEqual(t, value("us", "New York", UniqueExitSupplyClassOther), float64(2))
		connect.AssertEqual(t, value("us", "", UniqueExitSupplyClassOther), float64(2))
		connect.AssertEqual(t, value("de", "", UniqueExitSupplyClassOther), float64(1))
		connect.AssertEqual(t, now.Unix()-60 <= int64(testutil.ToFloat64(proxyUniqueExitSupplyClassSnapshot)), true)
	})
}
