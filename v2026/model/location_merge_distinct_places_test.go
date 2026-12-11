package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The de-duplication and CreateLocation against real places that the place
// list lacks. A row the 2023 city list stored for such a place has no geoname
// id and no coordinate, and its name is often a letter or two from a place the
// list has: the name rule alone took Danbury (Essex) for Banbury and Sylva for
// Nytva (Perm Krai), merged them, and repointed their references
// (2026-12-09). Neither path may take a look-alike for a place.

// Real GeoLite2 entries (names, ids and coordinates of the 2026-12-08 build)
// for places whose look-alikes the name rule merged.
const lookAlikePlacesYaml = `
version: 1
source: test
build_epoch: 1
countries:
  gb: {name: United Kingdom, geoname_id: 2635167, continent_code: eu, continent: Europe}
  ru: {name: Russia, geoname_id: 2017370, continent_code: eu, continent: Europe}
places:
  gb:
    England:
      Banbury: {geoname_id: 2656406, region_geoname_id: 6269131, latitude: 52.0625, longitude: -1.3429, spread_km: 9.7, time_zone: Europe/London}
      Bicester: {geoname_id: 2655729, region_geoname_id: 6269131, latitude: 51.8951, longitude: -1.1585, spread_km: 0, time_zone: Europe/London}
  ru:
    Perm Krai:
      Kungur: {geoname_id: 539147, region_geoname_id: 511180, latitude: 57.4143, longitude: 56.9716, spread_km: 0, time_zone: Asia/Yekaterinburg}
      Nytva: {geoname_id: 516576, region_geoname_id: 511180, latitude: 57.9378, longitude: 55.3221, spread_km: 0, time_zone: Asia/Yekaterinburg}
`

// The list's Banbury, as a lookup names it.
func lookAlikeBanbury() *Location {
	return &Location{
		LocationType:     LocationTypeCity,
		City:             "Banbury",
		Region:           "England",
		Country:          "United Kingdom",
		CountryCode:      "gb",
		Latitude:         52.0625,
		Longitude:        -1.3429,
		CityGeonameId:    2656406,
		RegionGeonameId:  6269131,
		CountryGeonameId: 2635167,
	}
}

// The list's Nytva, as a lookup names it.
func lookAlikeNytva() *Location {
	return &Location{
		LocationType:     LocationTypeCity,
		City:             "Nytva",
		Region:           "Perm Krai",
		Country:          "Russia",
		CountryCode:      "ru",
		Latitude:         57.9378,
		Longitude:        55.3221,
		CityGeonameId:    516576,
		RegionGeonameId:  511180,
		CountryGeonameId: 2017370,
	}
}

// Stores a coordinate on a row written by insertTestLocation.
func setTestLocationCoordinate(ctx context.Context, locationId server.Id, latitude float64, longitude float64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`UPDATE location SET latitude = $2, longitude = $3 WHERE location_id = $1`,
			locationId,
			latitude,
			longitude,
		))
	})
}

// Danbury and Sylva, stored the way the 2023 city list stored them (no id, no
// coordinate) and again with their own coordinates, 140 and 85 km from the
// places they are a letter or two from, stay rows of their own: nothing merges
// into Banbury or Nytva, neither takes their geoname id, and the connection
// history that names them still does.
func TestDeduplicateLocationsKeepsLookAlikePlacesApart(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(lookAlikePlacesYaml)()

		banbury := lookAlikeBanbury()
		CreateLocation(ctx, banbury)
		nytva := lookAlikeNytva()
		CreateLocation(ctx, nytva)

		// one letter from Banbury
		danburyId := insertTestLocation(ctx, LocationTypeCity, "Danbury", "gb", banbury.CountryLocationId, &banbury.RegionLocationId, 0)
		// two letters from Nytva
		sylvaId := insertTestLocation(ctx, LocationTypeCity, "Sylva", "ru", nytva.CountryLocationId, &nytva.RegionLocationId, 0)
		// the same names with their own coordinates, under the same parents
		// with an uncommon spelling, so their full names differ
		danburyLookupId := insertTestLocation(ctx, LocationTypeCity, "DANBURY", "gb", banbury.CountryLocationId, &banbury.RegionLocationId, 0)
		setTestLocationCoordinate(ctx, danburyLookupId, 51.7176, 0.5713)
		sylvaLookupId := insertTestLocation(ctx, LocationTypeCity, "SYLVA", "ru", nytva.CountryLocationId, &nytva.RegionLocationId, 0)
		setTestLocationCoordinate(ctx, sylvaLookupId, 58.0333, 56.7667)

		clientId := server.NewId()
		connectionId := server.NewId()
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO network_client_location (connection_id, client_id, city_location_id, region_location_id, country_location_id)
				VALUES ($1, $2, $3, $4, $5)
			`, connectionId, clientId, danburyId, banbury.RegionLocationId, banbury.CountryLocationId))
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO network_client_location_reliability (client_id, update_block_number, city_location_id, region_location_id, country_location_id)
				VALUES ($1, 1, $2, $3, $4)
			`, clientId, danburyId, banbury.RegionLocationId, banbury.CountryLocationId))
		})

		deduplication, err := DeduplicateLocations(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, deduplication.CityGroupCount, 0)
		connect.AssertEqual(t, deduplication.CityMergedRowCount, 0)
		connect.AssertEqual(t, deduplication.RepointedReferenceCount, int64(0))

		for _, keptId := range []server.Id{danburyId, sylvaId, danburyLookupId, sylvaLookupId} {
			connect.AssertEqual(t, testLocationExists(ctx, keptId), true)
			connect.AssertEqual(t, storedGeonameId(ctx, keptId), uint32(0))
		}
		connect.AssertEqual(t, storedGeonameId(ctx, banbury.LocationId), uint32(2656406))
		connect.AssertEqual(t, storedGeonameId(ctx, nytva.LocationId), uint32(516576))

		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1 AND city_location_id = $2`, connectionId, danburyId), 1)
		connect.AssertEqual(t, testCountRows(ctx, `SELECT COUNT(*) FROM network_client_location_reliability WHERE client_id = $1 AND city_location_id = $2`, clientId, danburyId), 1)
	})
}

// A lookup of Banbury when no row carries its id adopts a stored row only
// when that row is Banbury: a stored Danbury, a letter away, without a
// coordinate, is another place, so the lookup creates Banbury's row and
// Danbury keeps its own, without Banbury's id.
func TestCreateLocationDoesNotAdoptALookAlikePlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer pushTestPlaces(lookAlikePlacesYaml)()

		// the region and country rows, by a lookup of another city of England
		bicester := &Location{
			LocationType:     LocationTypeCity,
			City:             "Bicester",
			Region:           "England",
			Country:          "United Kingdom",
			CountryCode:      "gb",
			Latitude:         51.8951,
			Longitude:        -1.1585,
			CityGeonameId:    2655729,
			RegionGeonameId:  6269131,
			CountryGeonameId: 2635167,
		}
		CreateLocation(ctx, bicester)
		danburyId := insertTestLocation(ctx, LocationTypeCity, "Danbury", "gb", bicester.CountryLocationId, &bicester.RegionLocationId, 0)

		banbury := lookAlikeBanbury()
		CreateLocation(ctx, banbury)
		if banbury.LocationId == danburyId {
			t.Fatalf("the lookup of Banbury adopted the row of Danbury")
		}
		connect.AssertEqual(t, storedGeonameId(ctx, banbury.LocationId), uint32(2656406))
		connect.AssertEqual(t, storedGeonameId(ctx, danburyId), uint32(0))
		connect.AssertEqual(t, GetLocation(ctx, danburyId).City, "Danbury")
	})
}
