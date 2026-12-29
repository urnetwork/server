package model

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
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

// A unique exit held in a city that was just merged moves within the city: its
// proxy has the city's old id, and neither a process whose location directory
// is older than the merge nor one that has not loaded it yet knows the id. An
// exit that fails is replaced, a parked proxy that is used again gets one, a
// rotate finds another, and a new proxy opened by the old id gets its exit,
// also before the next score export, while the city's providers are listed
// under the old id alone. An id that names no place finds none, as before.
func TestAUniqueExitInACityMergedAMomentAgoMovesWithinTheCity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		// what the proxies below are opened with, before the merge
		var opened []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return opened })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()

		dorking, legacyCityId := testMergingDorking(ctx)
		addresses := []string{}
		for i := range 21 {
			addresses = append(addresses, fmt.Sprintf("198.51.100.%d", 60+i))
		}
		providers := testExitProviders(ctx, addresses, 2)
		// the first nine are the exits before the merge, and the city's others
		// are what a search in it finds
		scores := []*ClientScore{}
		clientIds := []server.Id{}
		for _, provider := range providers[9:] {
			score := testUniqueExitDrawScore()
			score.ClientId = provider.clientId
			scores = append(scores, score)
			clientIds = append(clientIds, provider.clientId)
		}
		testingInsertSubscriberConnectionFacts(ctx, clientIds)

		open := func(userSession *session.ClientSession, locationId server.Id) *AuthNetworkClientResult {
			result, err := AuthNetworkClient(
				&AuthNetworkClientArgs{
					Description: "unique exit",
					DeviceSpec:  "unique exit",
					ProxyConfig: &ProxyConfig{
						UniqueExit: true,
						InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: ProxyDeviceState{
							Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(locationId)}},
						}},
					},
				},
				userSession,
			)
			connect.AssertEqual(t, err, nil)
			return result
		}

		// the directory as it was loaded before the merge
		loadDirectoryBeforeMerge := func() {
			resetLocationDirectory()
			entries := map[server.Id]*locationDirectoryEntry{}
			for _, locationId := range []server.Id{legacyCityId, dorking.LocationId} {
				entries[locationId] = &locationDirectoryEntry{
					Name:              "Dorking",
					CountryCode:       "gb",
					LocationType:      LocationTypeCity,
					RegionLocationId:  &dorking.RegionLocationId,
					CountryLocationId: &dorking.CountryLocationId,
				}
			}
			setLocationDirectoryCache(ctx, entries, time.Hour)
			loadLocationDirectory()
		}
		publish := func(locationId server.Id, scores []*ClientScore) {
			testingPublishUnionLocation(ctx, locationId, scores, nil, 5*time.Minute)
		}
		directories := []struct {
			name string
			set  func()
			// what the last score export holds
			export func()
		}{
			{name: "not loaded yet", set: resetLocationDirectory, export: func() {
				// long after the merge: nothing is listed under the merged id
				publish(dorking.LocationId, scores)
			}},
			{name: "loaded before the merge", set: loadDirectoryBeforeMerge, export: func() {
				// the first one after the merge empties the merged id's list
				publish(dorking.LocationId, scores)
				publish(legacyCityId, nil)
			}},
			{name: "loaded before the merge, with no export since", set: loadDirectoryBeforeMerge, export: func() {
				publish(dorking.LocationId, nil)
				publish(legacyCityId, scores)
			}},
		}

		// before the merge: three proxies for each directory below, by the id the
		// merge takes away, and in a network of their own, since a network's
		// replacements in an hour are capped
		proxies := [][]server.Id{}
		userSessions := []*session.ClientSession{}
		for i := range directories {
			opened = providers[3*i : 3*i+3]
			_, userSession := testUniqueExitProNetwork(ctx)
			userSessions = append(userSessions, userSession)
			directoryProxies := []server.Id{}
			for range 3 {
				created := open(userSession, legacyCityId)
				if created.Error != nil {
					t.Fatalf("open a proxy before the merge: %s", created.Error.Message)
				}
				directoryProxies = append(directoryProxies, *created.ClientId)
			}
			proxies = append(proxies, directoryProxies)
		}

		deduplication, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deduplication.CityMergedRowCount, 1)
		connect.AssertEqual(t, testLocationExists(ctx, legacyCityId), false)
		// find-providers2's own draws
		defer Testing_SetUniqueExitCandidateSource(findProvidersUniqueExitCandidates)()

		now := server.NowUtc()
		grace := settings.ReplacementGrace + time.Second
		for i, directory := range directories {
			directory.export()
			userSession := userSessions[i]
			failed, parked, rotated := proxies[i][0], proxies[i][1], proxies[i][2]
			exitOf := func(proxyClientId server.Id) *proxyExitAssignment {
				return loadLiveProxyExitAssignment(ctx, proxyClientId)
			}
			failedExit, parkedExit, rotatedExit := exitOf(failed), exitOf(parked), exitOf(rotated)

			directory.set()
			result, err := RotateProxyExit(&RotateProxyExitArgs{ClientId: rotated}, userSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil || exitOf(rotated).ProviderClientId == rotatedExit.ProviderClientId {
				t.Errorf("directory %s: a rotate found no other exit in the city: %+v", directory.name, result.Error)
			}

			directory.set()
			if created := open(userSession, legacyCityId); created.Error != nil {
				t.Errorf("directory %s: a new proxy in the city was refused: %s", directory.name, created.Error.Message)
			}

			// two providers go offline: one of a proxy in use, whose exit the
			// sweep replaces, and one of a proxy nobody used for a day, which it
			// parks until the proxy's device asks
			testSetProxyUse(ctx, parked, now.Add(-settings.IdleParkAfter-time.Hour), nil)
			signals.set(map[server.Id]bool{failedExit.ProviderClientId: true, parkedExit.ProviderClientId: true}, nil)
			SweepProxyExits(ctx, now, settings, nil)
			directory.set()
			sweep := SweepProxyExits(ctx, now.Add(grace), settings, nil)
			connect.AssertEqual(t, sweep.ParkedCount, 1)
			if sweep.ReplacedCount != 1 || sweep.HeldCount != 0 {
				t.Errorf("directory %s: the sweep replaced %d exits and held %d, want its one replaced: the proxy is %s", directory.name, sweep.ReplacedCount, sweep.HeldCount, GetProxyExits(ctx, []server.Id{failed})[failed].State)
			}

			directory.set()
			unparked := AllocateParkedProxyExit(ctx, parked, now.Add(grace))
			if unparked == nil || unparked.ProviderClientId == parkedExit.ProviderClientId || unparked.State != proxyExitAssignmentPending {
				t.Errorf("directory %s: a parked proxy used again got no exit in the city: %+v", directory.name, unparked)
			}
		}

		// a provider that is listed under both ids is drawn once
		publish(dorking.LocationId, scores)
		loadDirectoryBeforeMerge()
		networkId, userSession := testUniqueExitProNetwork(ctx)
		drawn := map[server.Id]bool{}
		candidates, err := drawUniqueExitCandidates(ctx, userSession, networkId, []*ProviderSpec{{LocationId: &legacyCityId}}, nil, "", settings, now, 16)
		connect.AssertEqual(t, err, nil)
		for _, candidate := range candidates {
			drawn[candidate.ProviderClientId] = true
		}
		if len(candidates) == 0 || len(drawn) != len(candidates) {
			t.Errorf("a draw by both ids named %d providers in %d candidates", len(drawn), len(candidates))
		}

		// an id that never named a place still finds none
		if created := open(userSessions[0], server.NewId()); created.Error == nil || !created.Error.NoUniqueSupply {
			t.Errorf("a unique exit at an id that names no place: %+v", created.Error)
		}
	})
}

// A run that a version without the merged ids left stopped had deleted its
// merged rows without keeping their ids. The run that finishes it keeps them,
// so an app that still names one of those places finds it. A pair whose kept
// row is gone too leads nowhere, and is left as it is.
func TestAPlaceMergedByAnEarlierStoppedRunIsStillFound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		dorking, legacyCityId := testMergingDorking(ctx)
		goneCityId := server.NewId()
		againCityId := server.NewId()
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM location WHERE location_id = $1`, legacyCityId))
			// merged by a run that kept its ids, and its kept row merged since
			server.RaisePgResult(conn.Exec(
				ctx,
				`INSERT INTO location_merge (merged_id, location_id, merge_time) VALUES ($1, $2, $3)`,
				againCityId, dorking.LocationId, server.NowUtc(),
			))
		})
		settings := DefaultLocationDeduplicationSettings()
		memberIds := []server.Id{legacyCityId, againCityId}
		canonicalIds := []server.Id{dorking.LocationId, goneCityId}
		saveLocationWalkProgress(ctx, &locationWalkProgress{
			Digest:       locationMergeMappingDigest(LocationTypeCity, memberIds, canonicalIds),
			LocationType: LocationTypeCity,
			Pass:         locationWalkPassSweep,
			MemberIds:    memberIds,
			CanonicalIds: canonicalIds,
		}, settings)

		_, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		for name, mergedId := range map[string]server.Id{
			"merged by the stopped run": legacyCityId,
			"merged again since":        againCityId,
		} {
			if location := GetLocation(ctx, mergedId); location == nil || location.LocationId != dorking.LocationId {
				t.Errorf("the place %s names %+v, want the kept city", name, location)
			}
		}
	})
}

// A stopped run saves the rows it is about to delete, and a deletion that
// rolled back leaves its row there. The run that finishes the stopped one
// leaves that place alone: it is not recorded as merged, and is drawn as itself.
func TestAPlaceThatAStoppedRunDidNotDeleteStaysItself(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(testPlacesYaml)()
		dorking, legacyCityId := testMergingDorking(ctx)
		eastFinchley := &Location{
			LocationType:     LocationTypeCity,
			City:             "East Finchley",
			Region:           "England",
			Country:          "United Kingdom",
			CountryCode:      "gb",
			Latitude:         51.5967,
			Longitude:        -0.1593,
			CityGeonameId:    2650444,
			RegionGeonameId:  6269131,
			CountryGeonameId: 2635167,
		}
		CreateLocation(ctx, eastFinchley)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DELETE FROM location WHERE location_id = $1`, legacyCityId))
		})
		memberIds := []server.Id{eastFinchley.LocationId, legacyCityId}
		canonicalIds := []server.Id{dorking.LocationId, dorking.LocationId}
		saveLocationWalkProgress(ctx, &locationWalkProgress{
			Digest:       locationMergeMappingDigest(LocationTypeCity, memberIds, canonicalIds),
			LocationType: LocationTypeCity,
			Pass:         locationWalkPassSweep,
			MemberIds:    memberIds,
			CanonicalIds: canonicalIds,
		}, DefaultLocationDeduplicationSettings())

		_, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testLocationExists(ctx, eastFinchley.LocationId), true)
		specs := getKeptLocationSpecs(ctx, []*ProviderSpec{{LocationId: &eastFinchley.LocationId}, {LocationId: &legacyCityId}})
		if *specs[0].LocationId != eastFinchley.LocationId {
			t.Errorf("a place that still exists is drawn as %s, want itself", *specs[0].LocationId)
		}
		if *specs[1].LocationId != dorking.LocationId {
			t.Errorf("the place the stopped run deleted is drawn as %s, want the kept city", *specs[1].LocationId)
		}
	})
}
