package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Where a provider's connections are listed, by country, against where its
// traffic exits (owner decision 2026-12-18): (a) a probe that observes the
// exit in another country re-locates the live connections listed elsewhere,
// and (d) a derived (ping-solved) place that crosses a country border is
// listed only when a fresh probe agrees.

// The provider's control address, which the lookup places in a synthetic
// city in the United States.
const exitCountryTestControlIp = "198.51.100.61"

// The exit address a probe observes, which the lookup places in a synthetic
// city in Canada, within the city-confident radius.
const exitCountryTestExitIp = "203.0.113.61"

// Places the two reserved addresses for the rest of the test. The test cannot
// be parallel.
func useExitCountryTestGeography(t testing.TB) {
	t.Helper()
	server.UseIpOverrideForTest(t, netip.MustParseAddr(exitCountryTestControlIp), server.IpInfo{
		City:             "Exit Country Lookup City",
		Region:           "Exit Country Lookup Region",
		Country:          "United States",
		CountryCode:      "us",
		Latitude:         40.5,
		Longitude:        -90.5,
		AccuracyRadiusKm: 10,
	})
	server.UseIpOverrideForTest(t, netip.MustParseAddr(exitCountryTestExitIp), server.IpInfo{
		City:             "Exit Country Probe City",
		Region:           "Exit Country Probe Region",
		Country:          "Canada",
		CountryCode:      "ca",
		Latitude:         49.5,
		Longitude:        -97.5,
		AccuracyRadiusKm: 10,
	})
}

// The lookup of the control address, its location row created.
func exitCountryTestLookup(t testing.TB, ctx context.Context) *model.Location {
	t.Helper()
	lookup, _, err := GetLocationForIp(ctx, exitCountryTestControlIp)
	connect.AssertEqual(t, err, nil)
	// the fixture is only meaningful while the address resolves
	connect.AssertEqual(t, lookup.CountryCode, "us")
	model.CreateLocation(ctx, lookup)
	return lookup
}

// The ARIN facts a connection's row holds, which a relocation keeps.
func exitCountryTestArinFacts(t testing.TB, ctx context.Context, connectionId server.Id) string {
	t.Helper()
	var facts string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT concat_ws(',', arin_risk, arin_non_quality, arin_quality_verified, arin_database_build_epoch, net_type_foreign)
			FROM network_client_location
			WHERE connection_id = $1
			`,
			connectionId,
		).Scan(&facts))
	})
	return facts
}

// A provider connected and listed from its control address in the United
// States, whose exit a probe then observes in Canada: the live connection is
// listed in Canada at once, at the probe's city, as a probed connection is
// stored (no genesis, no radius), its ARIN facts kept; a closed connection of
// the client keeps its listing; the move is counted. Before the fix the probe
// changed only the probe row, and the connection stayed listed, and answered,
// in the United States until it reconnected.
func TestSubmitProviderEgressLocationRelocatesALiveConnectionListedInAnotherCountry(t *testing.T) {
	useExitCountryTestGeography(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		lookup := exitCountryTestLookup(t, ctx)

		clientId, connectionId := testDerivedConnection(t, ctx, exitCountryTestControlIp)
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)
		before := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, before.countryLocationId, lookup.CountryLocationId)
		arinFacts := exitCountryTestArinFacts(t, ctx, connectionId)

		// an earlier connection of the client, closed
		handlerId := model.CreateNetworkClientHandler(ctx)
		closedConnectionId, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, exitCountryTestControlIp+":0", handlerId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, SetConnectionLocation(ctx, closedConnectionId, exitCountryTestControlIp), nil)
		connect.AssertEqual(t, model.DisconnectNetworkClient(ctx, closedConnectionId), nil)

		relocations := providerConnectionRelocations.WithLabelValues("us", "ca", "stable")
		relocationsBefore := testutil.ToFloat64(relocations)

		result, err := SubmitProviderEgressLocation(ctx, &SubmitProviderEgressLocationArgs{
			ClientId:   clientId,
			ExitIp:     exitCountryTestExitIp,
			ObservedAt: server.NowUtc(),
		})
		connect.AssertEqual(t, err, nil)
		probed := model.GetLocation(ctx, result.LocationId)
		if probed == nil {
			t.Fatal("the probe's place was not stored")
		}
		connect.AssertEqual(t, probed.CountryCode, "ca")

		after := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, after.countryLocationId, probed.CountryLocationId)
		connect.AssertEqual(t, after.regionLocationId, probed.RegionLocationId)
		connect.AssertEqual(t, after.cityLocationId, probed.CityLocationId)
		if after.genesisLocationId != nil || after.accuracyKm != nil {
			t.Fatalf("the relocated connection stored a genesis %v, radius %v; a probed place has neither", after.genesisLocationId, after.accuracyKm)
		}
		connect.AssertEqual(t, exitCountryTestArinFacts(t, ctx, connectionId), arinFacts)

		closed := readTestConnectionLocation(t, ctx, closedConnectionId)
		connect.AssertEqual(t, closed.countryLocationId, lookup.CountryLocationId)

		connect.AssertEqual(t, testutil.ToFloat64(relocations), relocationsBefore+1)

		// a second probe in the same country moves nothing more
		_, err = SubmitProviderEgressLocation(ctx, &SubmitProviderEgressLocationArgs{
			ClientId:   clientId,
			ExitIp:     exitCountryTestExitIp,
			ObservedAt: server.NowUtc(),
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testutil.ToFloat64(relocations), relocationsBefore+1)
	})
}

// A probe that observes the exit in the country the connection is listed in
// leaves the listing as it is, a finer city included: a probe corrects the
// country and never coarsens a place in the same one.
func TestSubmitProviderEgressLocationKeepsAListingInTheProbesCountry(t *testing.T) {
	useExitCountryTestGeography(t)
	// the exit, too, in the lookup's country, at its region only
	server.UseIpOverrideForTest(t, netip.MustParseAddr(exitCountryTestExitIp), server.IpInfo{
		Region:           "Exit Country Other Region",
		Country:          "United States",
		CountryCode:      "us",
		AccuracyRadiusKm: 500,
	})

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		lookup := exitCountryTestLookup(t, ctx)

		clientId, connectionId := testDerivedConnection(t, ctx, exitCountryTestControlIp)
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)

		_, err := SubmitProviderEgressLocation(ctx, &SubmitProviderEgressLocationArgs{
			ClientId:   clientId,
			ExitIp:     exitCountryTestExitIp,
			ObservedAt: server.NowUtc(),
		})
		connect.AssertEqual(t, err, nil)

		stored := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, stored.cityLocationId, lookup.CityLocationId)
		connect.AssertEqual(t, stored.countryLocationId, lookup.CountryLocationId)
	})
}

// A derived place in another country than the lookup, with no fresh probe to
// agree, is refused: the connection is listed at the lookup, the place its
// address states, and the refusal is counted. Before the fix any published
// derivation was listed, and unprobed fits with residuals of thousands of
// kilometres listed whole fleets across a border.
func TestSetConnectionLocationRefusesAnUnprobedDerivedCrossing(t *testing.T) {
	useExitCountryTestGeography(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		lookup := exitCountryTestLookup(t, ctx)
		derived := testDerivedCity(ctx, "Exit Country Derived City", "Exit Country Derived Region", "Mexico", "mx")

		clientId, connectionId := testDerivedConnection(t, ctx, exitCountryTestControlIp)
		model.ReplaceDerivedLocations(ctx, []*model.DerivedLocation{
			testDerivedRow(model.DerivedLocationNodeKindProvider, clientId, derived),
		})
		refusals := connectionDerivedLocationRefusals.WithLabelValues(derivedLocationRefusalUnprobedCrossing)
		refusalsBefore := testutil.ToFloat64(refusals)

		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)
		stored := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, stored.countryLocationId, lookup.CountryLocationId)
		connect.AssertEqual(t, stored.cityLocationId, lookup.CityLocationId)
		connect.AssertEqual(t, testutil.ToFloat64(refusals), refusalsBefore+1)
	})
}

// A derived place in another country than a fresh probe observed the exit in
// is refused: the probe lists the connection. A derived place in the probe's
// country is listed, though it crosses the lookup's: the probe agrees.
func TestSetConnectionLocationListsADerivedCrossingOnlyWhereAProbeAgrees(t *testing.T) {
	useExitCountryTestGeography(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		exitCountryTestLookup(t, ctx)
		mexico := testDerivedCity(ctx, "Exit Country Derived City", "Exit Country Derived Region", "Mexico", "mx")
		canada := testDerivedCity(ctx, "Exit Country Derived Canada City", "Exit Country Derived Canada Region", "Canada", "ca")
		probeCity := testDerivedCity(ctx, "Exit Country Probe City", "Exit Country Probe Region", "Canada", "ca")

		clientId, connectionId := testDerivedConnection(t, ctx, exitCountryTestControlIp)
		model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
			ClientId:      clientId,
			LocationId:    probeCity.LocationId,
			CountryCode:   "ca",
			CityConfident: true,
			ObservedAt:    server.NowUtc(),
		})

		model.ReplaceDerivedLocations(ctx, []*model.DerivedLocation{
			testDerivedRow(model.DerivedLocationNodeKindProvider, clientId, mexico),
		})
		refusals := connectionDerivedLocationRefusals.WithLabelValues(derivedLocationRefusalProbeDisagrees)
		refusalsBefore := testutil.ToFloat64(refusals)
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)
		stored := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, stored.cityLocationId, probeCity.CityLocationId)
		connect.AssertEqual(t, testutil.ToFloat64(refusals), refusalsBefore+1)

		model.ReplaceDerivedLocations(ctx, []*model.DerivedLocation{
			testDerivedRow(model.DerivedLocationNodeKindProvider, clientId, canada),
		})
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)
		stored = readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, stored.cityLocationId, canada.CityLocationId)
		connect.AssertEqual(t, stored.countryLocationId, canada.CountryLocationId)
		connect.AssertEqual(t, testutil.ToFloat64(refusals), refusalsBefore+1)
	})
}

// A derived place in the lookup's country is listed with no probe, as before:
// the rule refuses only a crossing.
func TestSetConnectionLocationListsAnUnprobedDerivedPlaceInTheLookupsCountry(t *testing.T) {
	useExitCountryTestGeography(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		lookup := exitCountryTestLookup(t, ctx)
		derived := testDerivedCity(ctx, "Exit Country Derived Us City", "Exit Country Derived Us Region", "United States", "us")

		clientId, connectionId := testDerivedConnection(t, ctx, exitCountryTestControlIp)
		model.ReplaceDerivedLocations(ctx, []*model.DerivedLocation{
			testDerivedRow(model.DerivedLocationNodeKindProvider, clientId, derived),
		})
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, exitCountryTestControlIp), nil)
		stored := readTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, stored.cityLocationId, derived.CityLocationId)
		if stored.genesisLocationId == nil || *stored.genesisLocationId != lookup.LocationId {
			t.Fatalf("the genesis stored as %v, want the lookup %s", stored.genesisLocationId, lookup.LocationId)
		}
	})
}
