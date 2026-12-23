package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The listing columns and genesis one connection stores.
func relistingTestListing(t testing.TB, ctx context.Context, connectionId server.Id) (cityLocationId server.Id, countryLocationId server.Id, genesisLocationId *server.Id, accuracyKm *float32) {
	t.Helper()
	found := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT city_location_id, country_location_id, genesis_location_id, accuracy_km FROM network_client_location WHERE connection_id = $1`,
			connectionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				found = true
				server.Raise(result.Scan(&cityLocationId, &countryLocationId, &genesisLocationId, &accuracyKm))
			}
		})
	})
	if !found {
		t.Fatalf("connection %s has no location", connectionId)
	}
	return
}

// A relisting lists a live connection that a connect listed at a derived city
// back at its lookup, keeping the lookup and its radius; listed at a probed
// place it clears both, as a probed listing stores them. A listing that a
// newer connect wrote after the relisting read it is never overwritten, and
// one already at the place is left as it is.
func TestRelistConnectionMovesOnlyTheListingItRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		derivedCity := egressTestCity(ctx, "Relisting Derived City", "Relisting Region", "Gabon", "ga")
		lookupCity := egressTestCity(ctx, "Relisting Lookup City", "Relisting Region", "Gabon", "ga")
		probedCity := egressTestCity(ctx, "Relisting Probed City", "Relisting Region", "Gabon", "ga")
		accuracyKm := float32(40)
		provider := egressTestConnect(ctx, t, derivedCity, egressTestFast, nil, &ConnectionLocationScores{
			ArinQualityVerified: true,
			AccuracyKm:          &accuracyKm,
			GenesisLocationId:   &lookupCity.LocationId,
		})

		listings := GetLiveConnectionListings(ctx, []server.Id{provider.clientId})
		connect.AssertEqual(t, len(listings), 1)
		listing := listings[0]
		connect.AssertEqual(t, listing.ConnectionId, provider.connectionId)
		connect.AssertEqual(t, listing.ClientId, provider.clientId)
		connect.AssertEqual(t, listing.CityLocationId, derivedCity.CityLocationId)
		connect.AssertEqual(t, listing.GenesisLocationId, lookupCity.LocationId)

		// back at the lookup, keeping it
		connect.AssertEqual(t, RelistConnection(ctx, listing, lookupCity.LocationId, true), true)
		cityLocationId, countryLocationId, genesisLocationId, storedAccuracyKm := relistingTestListing(t, ctx, provider.connectionId)
		connect.AssertEqual(t, cityLocationId, lookupCity.CityLocationId)
		connect.AssertEqual(t, countryLocationId, lookupCity.CountryLocationId)
		connect.AssertEqual(t, *genesisLocationId, lookupCity.LocationId)
		connect.AssertEqual(t, *storedAccuracyKm, accuracyKm)

		// the read is stale now: it named the derived city
		connect.AssertEqual(t, RelistConnection(ctx, listing, probedCity.LocationId, false), false)
		cityLocationId, _, _, _ = relistingTestListing(t, ctx, provider.connectionId)
		connect.AssertEqual(t, cityLocationId, lookupCity.CityLocationId)

		// a fresh read already at the place is left as it is
		listing = GetLiveConnectionListings(ctx, []server.Id{provider.clientId})[0]
		connect.AssertEqual(t, RelistConnection(ctx, listing, lookupCity.LocationId, true), false)

		// a connect that lists the connection again between the read and the
		// write wins
		stale := GetLiveConnectionListings(ctx, []server.Id{provider.clientId})[0]
		connect.AssertEqual(t, SetConnectionLocation(ctx, provider.connectionId, derivedCity.LocationId, &ConnectionLocationScores{
			ArinQualityVerified: true,
			AccuracyKm:          &accuracyKm,
			GenesisLocationId:   &lookupCity.LocationId,
		}), nil)
		connect.AssertEqual(t, RelistConnection(ctx, stale, probedCity.LocationId, false), false)
		cityLocationId, _, _, _ = relistingTestListing(t, ctx, provider.connectionId)
		connect.AssertEqual(t, cityLocationId, derivedCity.CityLocationId)

		// at a probed place, without the lookup
		listing = GetLiveConnectionListings(ctx, []server.Id{provider.clientId})[0]
		connect.AssertEqual(t, RelistConnection(ctx, listing, probedCity.LocationId, false), true)
		cityLocationId, _, genesisLocationId, storedAccuracyKm = relistingTestListing(t, ctx, provider.connectionId)
		connect.AssertEqual(t, cityLocationId, probedCity.CityLocationId)
		if genesisLocationId != nil || storedAccuracyKm != nil {
			t.Fatalf("a probed listing kept the lookup %v and radius %v", genesisLocationId, storedAccuracyKm)
		}
		// and, with no lookup stored, it is no longer a listing a relisting reads
		connect.AssertEqual(t, len(GetLiveConnectionListings(ctx, []server.Id{provider.clientId})), 0)

		// a disconnected connection is not live
		other := egressTestConnect(ctx, t, derivedCity, egressTestFast, nil, &ConnectionLocationScores{
			ArinQualityVerified: true,
			GenesisLocationId:   &lookupCity.LocationId,
		})
		otherListing := GetLiveConnectionListings(ctx, []server.Id{other.clientId})[0]
		connect.AssertEqual(t, DisconnectNetworkClient(ctx, other.connectionId), nil)
		connect.AssertEqual(t, len(GetLiveConnectionListings(ctx, []server.Id{other.clientId})), 0)
		connect.AssertEqual(t, RelistConnection(ctx, otherListing, lookupCity.LocationId, true), false)
	})
}
