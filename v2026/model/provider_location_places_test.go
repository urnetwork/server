package model

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A synthetic location directory: a country, one of its regions, and a city
// in that region.
type testingPlacesDirectory struct {
	directory         map[server.Id]*locationDirectoryEntry
	countryLocationId server.Id
	regionLocationId  server.Id
	cityLocationId    server.Id
}

func newTestingPlacesDirectory() *testingPlacesDirectory {
	countryLocationId := server.NewId()
	regionLocationId := server.NewId()
	cityLocationId := server.NewId()
	latitude := 39.5
	longitude := -98.25
	return &testingPlacesDirectory{
		directory: map[server.Id]*locationDirectoryEntry{
			countryLocationId: {
				Name:         "United States",
				CountryCode:  "us",
				LocationType: LocationTypeCountry,
			},
			regionLocationId: {
				Name:              "Synthetic Region",
				CountryCode:       "us",
				LocationType:      LocationTypeRegion,
				CountryLocationId: &countryLocationId,
			},
			cityLocationId: {
				Name:              "Synthetic City",
				CountryCode:       "us",
				LocationType:      LocationTypeCity,
				Latitude:          &latitude,
				Longitude:         &longitude,
				RegionLocationId:  &regionLocationId,
				CountryLocationId: &countryLocationId,
			},
		},
		countryLocationId: countryLocationId,
		regionLocationId:  regionLocationId,
		cityLocationId:    cityLocationId,
	}
}

// The provider the score names, as the find providers answer carries it.
func (self *testingPlacesDirectory) provider(t *testing.T, cityLocationId server.Id, regionLocationId server.Id) (*ProviderLocation, map[string]json.RawMessage) {
	t.Helper()
	countryLocationId := self.countryLocationId
	provider := findProvidersProviderFromClientScore(
		&ClientScore{
			ClientId:          server.NewId(),
			Tiers:             map[string]int{RankModeQuality: 0},
			CityLocationId:    &cityLocationId,
			RegionLocationId:  &regionLocationId,
			CountryLocationId: &countryLocationId,
		},
		RankModeQuality,
		self.directory,
		"",
	)
	if provider.Location == nil {
		t.Fatal("the provider has no location")
	}
	b, err := json.Marshal(provider.Location)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	return provider.Location, wire
}

// A provider located only to its country is stored with the country's id as
// its region and city too. Its answer names just the country, not "United
// States, United States, United States" (device finding, 2026-12-08), and it
// still plots at the country's centroid.
func TestFindProvidersProviderOfACountryNamesOnlyTheCountry(t *testing.T) {
	places := newTestingPlacesDirectory()
	location, wire := places.provider(t, places.countryLocationId, places.countryLocationId)
	if location.Country != "United States" || location.CountryCode != "us" ||
		location.CountryLocationId == nil || *location.CountryLocationId != places.countryLocationId {
		t.Fatalf("the country is %+v", location)
	}
	if location.Region != "" || location.RegionLocationId != nil || location.City != "" || location.CityLocationId != nil {
		t.Fatalf("the location names the country again as its region or city: %+v", location)
	}
	for _, key := range []string{"region", "region_location_id", "city", "city_location_id", "city_coordinates"} {
		if raw, ok := wire[key]; ok {
			t.Errorf("the answer carries %s %s", key, raw)
		}
	}
	lat, lon, ok := centroidFor("us", "")
	if !ok || location.RegionCoordinates == nil || *location.RegionCoordinates != (LocationCoordinates{Lat: lat, Lon: lon}) {
		t.Fatalf("the provider does not plot at its country's centroid: %+v", location.RegionCoordinates)
	}
}

// A provider located only to its region is stored with the country's id as
// its city. Its answer names its region and country, and no city.
func TestFindProvidersProviderOfARegionNamesNoCity(t *testing.T) {
	places := newTestingPlacesDirectory()
	location, wire := places.provider(t, places.countryLocationId, places.regionLocationId)
	if location.Region != "Synthetic Region" || location.RegionLocationId == nil || *location.RegionLocationId != places.regionLocationId {
		t.Fatalf("the region is %+v", location)
	}
	if location.City != "" || location.CityLocationId != nil || location.CityCoordinates != nil {
		t.Fatalf("the location names the country again as its city: %+v", location)
	}
	for _, key := range []string{"city", "city_location_id", "city_coordinates"} {
		if raw, ok := wire[key]; ok {
			t.Errorf("the answer carries %s %s", key, raw)
		}
	}
}

// A provider located to its city names its city, region and country, as
// before.
func TestFindProvidersProviderOfACityNamesEveryPlace(t *testing.T) {
	places := newTestingPlacesDirectory()
	location, _ := places.provider(t, places.cityLocationId, places.regionLocationId)
	if location.City != "Synthetic City" || location.CityLocationId == nil || *location.CityLocationId != places.cityLocationId ||
		location.Region != "Synthetic Region" || location.RegionLocationId == nil || *location.RegionLocationId != places.regionLocationId ||
		location.Country != "United States" {
		t.Fatalf("the city provider's location is %+v", location)
	}
	if location.CityCoordinates == nil || *location.CityCoordinates != (LocationCoordinates{Lat: 39.5, Lon: -98.25}) {
		t.Fatalf("the city coordinates are %+v", location.CityCoordinates)
	}
}
