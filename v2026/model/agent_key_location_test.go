package model

// Where an agent key's proxy may be opened, without a database.

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
)

// Sets the countries a country code names, until the returned call.
func agentKeyTestCountries(countryCodes ...string) (countryIds map[string]server.Id, restore func()) {
	countryIds = map[string]server.Id{}
	countries := map[string]*connectCountry{}
	for _, countryCode := range countryCodes {
		countryIds[countryCode] = server.NewId()
		countries[countryCode] = &connectCountry{
			LocationId:  countryIds[countryCode],
			Country:     "country " + countryCode,
			CountryCode: countryCode,
		}
	}
	previous := countryCodeConnectCountries
	countryCodeConnectCountries = func(context.Context) map[string]*connectCountry { return countries }
	return countryIds, func() { countryCodeConnectCountries = previous }
}

func agentKeyTestCountryCodeConfig(countryCode string) *ProxyConfig {
	return &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{CountryCode: countryCode}}
}

func agentKeyTestLocation(connectLocationId *sdk.ConnectLocationId) *sdk.ConnectLocation {
	return &sdk.ConnectLocation{ConnectLocationId: connectLocationId}
}

// A location a key can be checked at names a location id and nothing else: a
// group, a device or the best available beside the id is another place.
func TestAgentKeyLocationNamesOneLocationIdOnly(t *testing.T) {
	locationId := server.NewId()
	sdkLocationId, otherId := server.ToSdkId(locationId), server.ToSdkId(server.NewId())

	named, ok := onlyLocationId(agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: sdkLocationId}))
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, named, locationId)

	networkPeer := agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: sdkLocationId})
	networkPeer.NetworkPeer = true
	for _, location := range []*sdk.ConnectLocation{
		nil,
		{},
		networkPeer,
		agentKeyTestLocation(&sdk.ConnectLocationId{}),
		agentKeyTestLocation(&sdk.ConnectLocationId{BestAvailable: true}),
		agentKeyTestLocation(&sdk.ConnectLocationId{ClientId: otherId}),
		agentKeyTestLocation(&sdk.ConnectLocationId{LocationGroupId: otherId}),
		agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: sdkLocationId, BestAvailable: true}),
		agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: sdkLocationId, ClientId: otherId}),
		agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: sdkLocationId, LocationGroupId: otherId}),
	} {
		_, ok := onlyLocationId(location)
		connect.AssertEqual(t, ok, false)
	}
}

// A request's country code is resolved to its location before the key is
// checked, in either case. The request's own location goes first.
func TestAgentKeyProxyLocationResolvesTheCountryCode(t *testing.T) {
	countryIds, restore := agentKeyTestCountries("de", "us")
	defer restore()
	policy := &AgentKeyPolicy{Locations: []string{"de", "us"}}

	for _, countryCode := range []string{"de", "DE"} {
		location := agentKeyProxyLocation(t.Context(), policy, agentKeyTestCountryCodeConfig(countryCode))
		named, ok := onlyLocationId(location)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, named, countryIds["de"])
	}

	given := agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: server.ToSdkId(countryIds["us"])})
	proxyConfig := agentKeyTestCountryCodeConfig("de")
	proxyConfig.InitialDeviceState.Location = given
	connect.AssertEqual(t, agentKeyProxyLocation(t.Context(), policy, proxyConfig) == given, true)
}

// A request that names no location is opened at the key's only location. A key
// with several, or with none, has no default, and a country code that names no
// country is not replaced by one.
func TestAgentKeyProxyLocationDefaultsToTheOnlyLocation(t *testing.T) {
	countryIds, restore := agentKeyTestCountries("de", "us")
	defer restore()
	onlyGermany := &AgentKeyPolicy{Locations: []string{"de"}}

	for _, proxyConfig := range []*ProxyConfig{{}, agentKeyTestCountryCodeConfig("")} {
		named, ok := onlyLocationId(agentKeyProxyLocation(t.Context(), onlyGermany, proxyConfig))
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, named, countryIds["de"])

		for _, policy := range []*AgentKeyPolicy{nil, {}, {Locations: []string{"de", "us"}}, {Locations: []string{"zz"}}} {
			connect.AssertEqual(t, agentKeyProxyLocation(t.Context(), policy, proxyConfig) == nil, true)
		}
	}
	connect.AssertEqual(t, agentKeyProxyLocation(t.Context(), onlyGermany, agentKeyTestCountryCodeConfig("zz")) == nil, true)
	connect.AssertEqual(t, agentKeyProxyLocation(t.Context(), onlyGermany, nil) == nil, true)
}

// Every place a proxy may leave from is checked: its location, each location a
// unique exit is drawn from, and a fixed IP's backup.
func TestAgentKeyProxyPlacesHoldEveryPlace(t *testing.T) {
	locationId, exitLocationId, backupId := server.NewId(), server.NewId(), server.NewId()
	location := agentKeyTestLocation(&sdk.ConnectLocationId{LocationId: server.ToSdkId(locationId)})
	places := func(backup *sdk.FixedIpBackupSpec) []*sdk.ConnectLocation {
		return agentKeyProxyPlaces(&ProxyConfig{
			InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: ProxyDeviceState{
				PerformanceProfile: &sdk.PerformanceProfile{FixedIpBackup: backup},
			}},
			ExitLocationIds: []server.Id{exitLocationId},
		}, location)
	}

	withoutBackup := places(nil)
	connect.AssertEqual(t, len(withoutBackup), 2)
	for i, placeId := range []server.Id{locationId, exitLocationId} {
		named, ok := onlyLocationId(withoutBackup[i])
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, named, placeId)
	}

	withBackup := places(&sdk.FixedIpBackupSpec{LocationId: backupId.String()})
	connect.AssertEqual(t, len(withBackup), 3)
	named, ok := onlyLocationId(withBackup[2])
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, named, backupId)

	for _, backup := range []*sdk.FixedIpBackupSpec{
		{},
		{ClientId: backupId.String()},
		{LocationGroupId: backupId.String()},
		{LocationId: "not an id"},
		{LocationId: backupId.String(), ClientId: backupId.String()},
	} {
		withBackup := places(backup)
		connect.AssertEqual(t, len(withBackup), 3)
		_, ok := onlyLocationId(withBackup[2])
		connect.AssertEqual(t, ok, false)
	}
}

// A stored city is a location a key can be checked at, by its own name.
func TestConnectLocationOfLocationNamesTheLocation(t *testing.T) {
	city := &Location{
		LocationType:      LocationTypeCity,
		City:              "Berlin",
		Region:            "Land Berlin",
		Country:           "Germany",
		CountryCode:       "de",
		LocationId:        server.NewId(),
		RegionLocationId:  server.NewId(),
		CountryLocationId: server.NewId(),
	}
	city.CityLocationId = city.LocationId
	location := connectLocationOfLocation(city)
	named, ok := onlyLocationId(location)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, named, city.LocationId)
	connect.AssertEqual(t, location.Name, "Berlin")
	connect.AssertEqual(t, location.CountryCode, "de")
	connect.AssertEqual(t, location.CountryLocationId.String(), city.CountryLocationId.String())
}
