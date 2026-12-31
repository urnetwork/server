package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The real country against the database: the verdicts, the regular task and a new
// connection. What the searches make of it is TestCountryVerdictMovesAndDropsAProvider.

// Checks the field of the provider's live connections, nil for none, and that the marks
// of their addresses are still there.
func realCountryTestFields(ctx context.Context, t testing.TB, clientId server.Id, want ...*Location) {
	t.Helper()
	fields := []server.Id{}
	unset := 0
	server.Db(ctx, func(conn server.PgConn) {
		// a closed connection's location stays until the sweep
		result, err := conn.Query(ctx, `
			SELECT real_country_location_id, arin_quality_verified
			FROM network_client_location
			INNER JOIN network_client_connection USING (connection_id)
			WHERE network_client_location.client_id = $1 AND network_client_connection.connected
		`, clientId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var realCountryLocationId *server.Id
				var verified bool
				server.Raise(result.Scan(&realCountryLocationId, &verified))
				if !verified {
					t.Errorf("the write cleared the marks of the connection's address")
				}
				if realCountryLocationId == nil {
					unset += 1
				} else {
					fields = append(fields, *realCountryLocationId)
				}
			}
		})
	})
	wantFields := []server.Id{}
	wantUnset := 0
	for _, location := range want {
		if location == nil {
			wantUnset += 1
		} else {
			wantFields = append(wantFields, location.CountryLocationId)
		}
	}
	connect.AssertEqual(t, fields, wantFields)
	connect.AssertEqual(t, unset, wantUnset)
}

// Another live connection of the provider from one address, listed in the city.
func realCountryTestConnect(ctx context.Context, t testing.TB, clientId server.Id, city *Location) server.Id {
	t.Helper()
	connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.30:0", CreateNetworkClientHandler(ctx))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, city.LocationId, &ConnectionLocationScores{ArinQualityVerified: true}), nil)
	return connectionId
}

// The task sets the field only where a verdict that acts names another country for the
// one the connection is listed in, with the marks of the address kept, once, and clears
// it when the verdict ends, expires, or the rule is turned off.
func TestRealCountryIsSetByConfirmedPingsAlone(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, real := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		connected := func() server.Id { return egressTestConnect(ctx, t, listed, egressTestFast, nil, nil).clientId }
		moved, dropped, elsewhere, plain := connected(), connected(), connected(), connected()
		verdicts := []*ProviderCountryVerdict{
			countryVerdictTestVerdict(moved, "qm", "qn", 0),
			countryVerdictTestVerdict(dropped, "qm", "", 0),
			countryVerdictTestVerdict(elsewhere, "qo", "qn", 0),
		}
		SetProviderCountryVerdicts(ctx, verdicts)
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Located: 1, Set: 1})
		realCountryTestFields(ctx, t, moved, real)
		for _, clientId := range []server.Id{dropped, elsewhere, plain} {
			realCountryTestFields(ctx, t, clientId, nil)
		}
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Located: 1})

		for name, end := range map[string]func(){
			"ended": func() { SetProviderCountryVerdicts(ctx, verdicts[1:]) },
			"expired": func() {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_country_verdict SET expire_time = $1`, server.NowUtc().Add(-time.Second)))
				})
			},
		} {
			end()
			if changes := *SetProviderRealCountries(ctx); changes != (ProviderRealCountryChanges{Cleared: 1}) {
				t.Errorf("%s: %+v", name, changes)
			}
			realCountryTestFields(ctx, t, moved, nil)
			SetProviderCountryVerdicts(ctx, verdicts)
			connect.AssertEqual(t, SetProviderRealCountries(ctx).Set, 1)
		}

		egressTestIndexSetting(t, "country_verdicts_per_round", 0)
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Cleared: 1})
		realCountryTestFields(ctx, t, moved, nil)
		realCountryTestConnect(ctx, t, moved, listed)
		realCountryTestFields(ctx, t, moved, nil, nil)
	})
}

// A provider that connects again in the country its verdict is about has its real country
// before the next run, and in another country it has none. Two live connections, one of
// them without the field, are one provider at one place: valid, and listed in its real
// country.
func TestRealCountryIsThereWhenAProviderConnectsAgain(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, real := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		clientId := egressTestConnect(ctx, t, listed, egressTestFast, nil, nil).clientId
		disconnect := func() {
			connectionIds := []server.Id{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT connection_id FROM network_client_connection WHERE client_id = $1`, clientId)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var connectionId server.Id
						server.Raise(result.Scan(&connectionId))
						connectionIds = append(connectionIds, connectionId)
					}
				})
			})
			for _, connectionId := range connectionIds {
				connect.AssertEqual(t, DisconnectNetworkClient(ctx, connectionId), nil)
			}
		}
		disconnect()
		realCountryTestConnect(ctx, t, clientId, listed)
		realCountryTestFields(ctx, t, clientId, nil)
		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{countryVerdictTestVerdict(clientId, "qm", "qn", 0)})
		realCountryTestConnect(ctx, t, clientId, listed)
		realCountryTestFields(ctx, t, clientId, real, nil)

		rolledUp := func() {
			t.Helper()
			now := server.NowUtc()
			UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
			var valid bool
			var countryLocationId, connectionCountryLocationId server.Id
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT valid, country_location_id, connection_country_location_id FROM network_client_location_reliability WHERE client_id = $1`, clientId).Scan(&valid, &countryLocationId, &connectionCountryLocationId))
			})
			connect.AssertEqual(t, valid, true)
			connect.AssertEqual(t, countryLocationId, real.CountryLocationId)
			connect.AssertEqual(t, connectionCountryLocationId, listed.CountryLocationId)
		}
		rolledUp()
		// the next run sets the other one: one provider still
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Located: 1, Set: 1})
		realCountryTestFields(ctx, t, clientId, real, real)
		rolledUp()

		disconnect()
		realCountryTestConnect(ctx, t, clientId, real)
		realCountryTestFields(ctx, t, clientId, nil)
		// nor is it counted for the locations its closed connections left
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{})
	})
}

// A country whose only provider has another real country offers nobody and is in no
// count, and is back with the first provider in it.
func TestRealCountryLeavesAnEmptyCountryAndItComesBack(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, real := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		moved := countryReserveTestConnect(ctx, t, listed, egressTestFast, 1, 1)
		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{countryVerdictTestVerdict(moved, "qm", "qn", 0)})
		connect.AssertEqual(t, SetProviderRealCountries(ctx).Set, 1)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, listed.CountryLocationId)
		countryVerdictTestServes(ctx, t, real.CountryLocationId, moved)

		first := countryReserveTestConnect(ctx, t, listed, egressTestFast, 1, 1)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, listed.CountryLocationId, first)
		countryVerdictTestServes(ctx, t, real.CountryLocationId, moved)
	})
}

// The points stay with the country the connection is listed in: the window scores of the
// provider's network, and the weights that the block points and the country multipliers
// read, name that one while the rollup lists the provider in its real country.
func TestRealCountryLeavesThePointsInTheConnectionsCountry(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, real := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		networkId, clientId := server.NewId(), server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{countryVerdictTestVerdict(clientId, "qm", "qn", 0)})
		connectionId, _, _, clientAddressHash, err := ConnectNetworkClient(ctx, clientId, "192.0.2.31:0", CreateNetworkClientHandler(ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, listed.LocationId, &ConnectionLocationScores{ArinQualityVerified: true}), nil)
		realCountryTestFields(ctx, t, clientId, real)

		blockCount := 4
		startTime := server.NowUtc()
		for i := range blockCount {
			AddClientReliabilityStats(ctx, networkId, clientId, clientAddressHash, startTime.Add(time.Duration(i)*ReliabilityBlockDuration), &ClientReliabilityStats{
				ConnectionEstablishedCount: 1, ProvideEnabledCount: 1, ReceiveMessageCount: 1, ReceiveByteCount: 1024, SendMessageCount: 1, SendByteCount: 1024,
			})
		}
		endTime := startTime.Add(time.Duration(blockCount) * ReliabilityBlockDuration)
		UpdateClientReliabilityScores(ctx, endTime, true)
		UpdateNetworkReliabilityWindowScores(ctx, endTime, false)

		countryLocationIds := func(query string, id server.Id) []server.Id {
			countryLocationIds := []server.Id{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, query, id)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var countryLocationId server.Id
						server.Raise(result.Scan(&countryLocationId))
						countryLocationIds = append(countryLocationIds, countryLocationId)
					}
				})
			})
			return countryLocationIds
		}
		connect.AssertEqual(t, countryLocationIds(`SELECT country_location_id FROM network_client_location_reliability WHERE client_id = $1`, clientId), []server.Id{real.CountryLocationId})
		connect.AssertEqual(t, countryLocationIds(`SELECT country_location_id FROM network_connection_reliability_window_score WHERE network_id = $1`, networkId), []server.Id{listed.CountryLocationId})

		blockNumber := func(blockTime time.Time) int64 {
			return blockTime.UTC().UnixMilli() / int64(ReliabilityBlockDuration/time.Millisecond)
		}
		weights, err := readReliabilityWindowWeights(ctx, blockNumber(startTime), blockNumber(endTime)+1, []int64{}, int64(blockCount))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(weights), 1)
		connect.AssertEqual(t, weights[0].key, reliabilityWindowKey{networkId: networkId, countryLocationId: listed.CountryLocationId, hasCountry: true})
	})
}
