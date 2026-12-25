package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tests of the ids of merged location rows: a place that a user picked before
// its rows were merged is still that place after.

// Dorking as the place list has it, with its rows, and a row of it from the old
// sources that the next de-duplication merges into it.
func testMergingDorking(ctx context.Context) (dorking *Location, legacyCityId server.Id) {
	dorking = &Location{
		LocationType:     LocationTypeCity,
		City:             "Dorking",
		Region:           "England",
		Country:          "United Kingdom",
		CountryCode:      "gb",
		Latitude:         51.2344,
		Longitude:        -0.3336,
		CityGeonameId:    2651095,
		RegionGeonameId:  6269131,
		CountryGeonameId: 2635167,
	}
	CreateLocation(ctx, dorking)
	legacyCityId = insertTestLocation(ctx, LocationTypeCity, "DORKING", "gb", dorking.CountryLocationId, &dorking.RegionLocationId, 0)
	return
}

// Merges the kept Dorking into a new row of it, and returns that row.
func testMergeDorkingAgain(ctx context.Context, t testing.TB, dorking *Location) server.Id {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `UPDATE location SET geoname_id = NULL WHERE location_id = $1`, dorking.LocationId))
	})
	keptCityId := insertTestLocation(ctx, LocationTypeCity, "dorking", "gb", dorking.CountryLocationId, &dorking.RegionLocationId, 2651095)
	deduplication, err := DeduplicateLocations(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, deduplication.CityMergedRowCount, 1)
	connect.AssertEqual(t, testLocationExists(ctx, dorking.LocationId), false)
	return keptCityId
}

// A provider that is connected in the city and healthy.
func testProviderInCity(ctx context.Context, t testing.TB, cityId server.Id) server.Id {
	t.Helper()
	clientId := server.NewId()
	Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
	connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.1:0", CreateNetworkClientHandler(ctx))
	connect.AssertEqual(t, err, nil)
	err = SetConnectionLocation(ctx, connectionId, cityId, &ConnectionLocationScores{ArinQualityVerified: true})
	connect.AssertEqual(t, err, nil)
	SetProvide(ctx, clientId, map[ProvideMode][]byte{
		ProvideModePublic: []byte("public-secret"),
	})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, $2, $3)`,
			connectionId, 30, 1,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, $2, $3)`,
			connectionId, 100*1024*1024, 1,
		))
	})
	testing_setProviderEgressHealthy(ctx, clientId)
	return clientId
}

// The providers that a search in the location finds, in the mode of the select.
func testFindInLocation(ctx context.Context, t testing.TB, locationId server.Id, findProviders2Select *FindProviders2Select) []server.Id {
	t.Helper()
	requestedId := locationId
	args := &FindProviders2Args{
		Specs:  []*ProviderSpec{{LocationId: &requestedId}},
		Count:  10,
		Select: findProviders2Select,
	}
	result, err := FindProviders2(args, testingCreateProviderSearchSession(
		ctx,
		session.NewByJwt(server.NewId(), server.NewId(), "merged-location-test", false, false),
	))
	connect.AssertEqual(t, err, nil)
	// the request itself is left as the client sent it
	connect.AssertEqual(t, requestedId, locationId)
	connect.AssertEqual(t, *args.Specs[0].LocationId, locationId)
	return egressTestIds(result.Providers)
}

// A connect to a city or a region by the id it had before its rows were merged
// finds the providers of the row that was kept, also when that row was merged
// in turn. An id that was never a location's finds none.
func TestAPlacePickedBeforeItsRowsWereMergedFindsItsProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()

		dorking, legacyCityId := testMergingDorking(ctx)
		legacyRegionId := insertTestLocation(ctx, LocationTypeRegion, "ENGLAND", "gb", dorking.CountryLocationId, nil, 0)

		// one provider, connected in the city by its old row
		clientId := testProviderInCity(ctx, t, legacyCityId)

		deduplication, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deduplication.CityMergedRowCount, 1)
		connect.AssertEqual(t, deduplication.RegionMergedRowCount, 1)
		connect.AssertEqual(t, testLocationExists(ctx, legacyCityId), false)
		connect.AssertEqual(t, testLocationExists(ctx, legacyRegionId), false)
		keptCityId := testMergeDorkingAgain(ctx, t, dorking)

		UpdateClientLocationReliabilities(ctx, server.NowUtc().Add(-time.Hour), server.NowUtc())
		err = UpdateClientScores(ctx, time.Hour, 1)
		connect.AssertEqual(t, err, nil)
		loadLocationDirectory()

		check := func() {
			t.Helper()
			for _, findProviders2Select := range []*FindProviders2Select{nil, capabilityTestSelect("ipv4", "any", 10, 0, 0, 0)} {
				for name, locationId := range map[string]server.Id{
					"the kept city":         keptCityId,
					"the city merged once":  dorking.LocationId,
					"the city merged twice": legacyCityId,
					"the kept region":       dorking.RegionLocationId,
					"the merged region":     legacyRegionId,
				} {
					if clientIds := testFindInLocation(ctx, t, locationId, findProviders2Select); len(clientIds) != 1 || clientIds[0] != clientId {
						t.Errorf("%s (select %t) found %d providers, want its one", name, findProviders2Select != nil, len(clientIds))
					}
				}
				if clientIds := testFindInLocation(ctx, t, server.NewId(), findProviders2Select); len(clientIds) != 0 {
					t.Errorf("an id that names no place (select %t) found %d providers", findProviders2Select != nil, len(clientIds))
				}
			}
		}
		check()

		// a process that loads the directory that another one shared
		resetLocationDirectory()
		loadLocationDirectory()
		check()

		// each id leads to the kept row in one step
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM location_merge`), 3)
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM location_merge WHERE merged_id = ANY($1) AND location_id = $2`, []server.Id{legacyCityId, dorking.LocationId}, keptCityId), 2)
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM location_merge WHERE merged_id = $1 AND location_id = $2`, legacyRegionId, dorking.RegionLocationId), 1)
	})
}

// A service that runs before the table's migration answers as the one before it:
// a place finds its providers, an id without a row names no place, and the
// de-duplication refuses and leaves every row.
func TestPlacesAreFoundBeforeTheMergedIdsMigration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DROP TABLE location_merge`))
		})

		dorking, legacyCityId := testMergingDorking(ctx)
		clientId := testProviderInCity(ctx, t, dorking.LocationId)
		_, err := DeduplicateLocations(ctx)
		if err == nil || !strings.Contains(err.Error(), "location_merge.location_id") {
			t.Fatalf("a merge that cannot keep its ids was not refused: %v", err)
		}
		connect.AssertEqual(t, testLocationExists(ctx, legacyCityId), true)

		UpdateClientLocationReliabilities(ctx, server.NowUtc().Add(-time.Hour), server.NowUtc())
		err = UpdateClientScores(ctx, time.Hour, 1)
		connect.AssertEqual(t, err, nil)
		loadLocationDirectory()
		for _, findProviders2Select := range []*FindProviders2Select{nil, capabilityTestSelect("ipv4", "any", 10, 0, 0, 0)} {
			connect.AssertEqual(t, testFindInLocation(ctx, t, dorking.LocationId, findProviders2Select), []server.Id{clientId})
			connect.AssertEqual(t, testFindInLocation(ctx, t, dorking.RegionLocationId, findProviders2Select), []server.Id{clientId})
			connect.AssertEqual(t, len(testFindInLocation(ctx, t, server.NewId(), findProviders2Select)), 0)
		}
		connect.AssertEqual(t, GetLocation(ctx, dorking.LocationId) != nil, true)
		connect.AssertEqual(t, GetLocation(ctx, server.NewId()) == nil, true)
	})
}

// A device that holds a unique exit in a city keeps it when the city's rows are
// merged, whether its user's pick is the old id or the kept one, and a new
// device gets one there by the old id.
func TestAPlacePickedBeforeItsRowsWereMergedKeepsItsUniqueExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"198.51.100.40", "198.51.100.41", "198.51.100.42"}, 2)
		networkId, _ := testUniqueExitProNetwork(ctx)
		_, deviceSession := testClientExitDevice(ctx, networkId)

		dorking, legacyCityId := testMergingDorking(ctx)
		first, err := SetClientExit(&ClientExitArgs{LocationId: &legacyCityId}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, first.Error == nil, true)

		_, err = DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testLocationExists(ctx, legacyCityId), false)

		for _, locationId := range []server.Id{legacyCityId, dorking.LocationId} {
			again, err := SetClientExit(&ClientExitArgs{LocationId: &locationId}, deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, again.Error == nil, true)
			connect.AssertEqual(t, again.Exit.ExitId, first.Exit.ExitId)
		}

		_, newDeviceSession := testClientExitDevice(ctx, networkId)
		created, err := SetClientExit(&ClientExitArgs{LocationId: &legacyCityId}, newDeviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, *created.Exit.LocationId, dorking.LocationId)

		// a hosted proxy's places: one place under both its ids is one place
		specs, err := UniqueExitLocationSpecs(ctx, []server.Id{legacyCityId, dorking.LocationId}, GetUniqueExitSettings())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(specs), 1)
		connect.AssertEqual(t, *specs[0].LocationId, dorking.LocationId)

		// an id that names no place is refused as before
		unknownId := server.NewId()
		_, err = SetClientExit(&ClientExitArgs{LocationId: &unknownId}, deviceSession)
		connect.AssertEqual(t, err != nil, true)
		_, err = UniqueExitLocationSpecs(ctx, []server.Id{unknownId}, GetUniqueExitSettings())
		connect.AssertEqual(t, err != nil, true)
	})
}

// The carriers of a city are listed by the id it had before its rows were
// merged as by the kept one, and an id that names no place lists none.
func TestAPlacePickedBeforeItsRowsWereMergedListsItsCarriers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		settings := DefaultProviderCarrierSettings()
		settings.MinListedProviders = 1
		defer Testing_SetProviderCarrierSettings(settings)()
		now := server.NowUtc()

		dorking, legacyCityId := testMergingDorking(ctx)
		_, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testLocationExists(ctx, legacyCityId), false)

		places := &testCarrierPlaces{city: dorking.LocationId, region: dorking.RegionLocationId, country: dorking.CountryLocationId}
		clientId := places.insertProvider(ctx, now, "198.51.100.50", &ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Cellular", Mobile: true}, time.Minute, true, ProvideModePublic)
		server.Raise(RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{
			E2eNegotiated:             true,
			KeyExchange:               "X25519MLKEM768",
			PostQuantum:               true,
			WindowAdvertised:          true,
			MaxReceiveWindowByteCount: 4 * 1024 * 1024,
			ObservedAt:                now.Add(-time.Minute),
		}))
		loadLocationDirectory()

		listed := func(locationId server.Id) int {
			result, err := FindProviderCarriers(&FindProviderCarriersArgs{LocationId: &locationId}, &session.ClientSession{Ctx: ctx})
			connect.AssertEqual(t, err, nil)
			return len(result.Carriers)
		}
		connect.AssertEqual(t, listed(dorking.LocationId), 1)
		connect.AssertEqual(t, listed(legacyCityId), 1)
		connect.AssertEqual(t, listed(server.NewId()), 0)
	})
}

// An agent key that allows a region or a city still allows it when its rows are
// merged, by the old id and by the kept one, and allows no other place.
func TestAnAgentKeysPlaceIsStillAllowedAfterItsRowsWereMerged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		dorking, legacyCityId := testMergingDorking(ctx)
		legacyRegionId := insertTestLocation(ctx, LocationTypeRegion, "ENGLAND", "gb", dorking.CountryLocationId, nil, 0)
		amsterdam := &Location{LocationType: LocationTypeCity, City: "Amsterdam", Region: "North Holland", Country: "The Netherlands", CountryCode: "nl"}
		CreateLocation(ctx, amsterdam)
		deduplication, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deduplication.CityMergedRowCount, 1)
		connect.AssertEqual(t, deduplication.RegionMergedRowCount, 1)

		at := func(locationId server.Id) *sdk.ConnectLocation {
			return &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(locationId)}}
		}
		for _, allowedId := range []server.Id{legacyRegionId, legacyCityId, dorking.RegionLocationId, dorking.LocationId} {
			policy := &AgentKeyPolicy{Locations: []string{allowedId.String()}}
			connect.AssertEqual(t, agentKeyLocationAllowed(ctx, policy, at(dorking.LocationId)), true)
			connect.AssertEqual(t, agentKeyLocationAllowed(ctx, policy, at(legacyCityId)), true)
			connect.AssertEqual(t, agentKeyLocationAllowed(ctx, policy, at(amsterdam.LocationId)), false)
			connect.AssertEqual(t, agentKeyLocationAllowed(ctx, policy, at(server.NewId())), false)
		}
		// an id that names no place allows none
		unknown := &AgentKeyPolicy{Locations: []string{server.NewId().String()}}
		connect.AssertEqual(t, agentKeyLocationAllowed(ctx, unknown, at(dorking.LocationId)), false)
	})
}
