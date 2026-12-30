package model

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
)

// A device finds providers by the connect location id alone, so every location
// a proxy is given or keeps has one. No database: the countries are the
// test's.
func TestProxyLocationWithACountryCodeIsThatCountry(t *testing.T) {
	ctx := context.Background()
	germany := &connectCountry{LocationId: server.NewId(), Country: "Germany", CountryCode: "de"}
	previous := countryCodeConnectCountries
	countryCodeConnectCountries = func(context.Context) map[string]*connectCountry {
		return map[string]*connectCountry{"de": germany}
	}
	defer func() { countryCodeConnectCountries = previous }()
	at := func(countryCode string, location *sdk.ConnectLocation) *ProxyConfig {
		return &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{
			CountryCode:      countryCode,
			ProxyDeviceState: ProxyDeviceState{Location: location},
		}}
	}
	inGermany := func(name string, location *sdk.ConnectLocation) {
		t.Helper()
		if location == nil || location.ConnectLocationId == nil || location.ConnectLocationId.LocationId == nil {
			t.Fatalf("%s: a device can't connect to %+v", name, location)
		}
		connect.AssertEqual(t, *location.ConnectLocationId, sdk.ConnectLocationId{LocationId: server.ToSdkId(germany.LocationId)})
		connect.AssertEqual(t, location.CountryCode, "de")
	}

	for name, location := range map[string]*sdk.ConnectLocation{
		"a country code":                    {CountryCode: "DE", Stable: true, StrongPrivacy: true},
		"a country":                         {LocationType: sdk.LocationTypeCountry, Country: "Germany", CountryCode: "de", Stable: true, StrongPrivacy: true},
		"a country code and an empty place": {ConnectLocationId: &sdk.ConnectLocationId{}, CountryCode: "de", Stable: true, StrongPrivacy: true},
	} {
		place := proxyConfigLocation(ctx, at("", location))
		inGermany(name, place)
		connect.AssertEqual(t, place.Stable && place.StrongPrivacy, true)

		// one stored as it came reads back as the same place
		stored := &ProxyDeviceConfig{InitialDeviceState: &ProxyDeviceState{Location: location}}
		stored.normalizeStoredLocation(ctx)
		inGermany(name+", stored", stored.InitialDeviceState.Location)
	}
	// a location that names nothing leaves the country code beside it
	inGermany("a country code beside", proxyConfigLocation(ctx, at("de", &sdk.ConnectLocation{Stable: true})))

	for name, proxyConfig := range map[string]*ProxyConfig{
		"no such country":              at("", &sdk.ConnectLocation{CountryCode: "uk"}),
		"no such country, one beside":  at("de", &sdk.ConnectLocation{CountryCode: "uk"}),
		"a city without its id":        at("", &sdk.ConnectLocation{City: "Berlin", CountryCode: "de"}),
		"a city type without its id":   at("", &sdk.ConnectLocation{LocationType: sdk.LocationTypeCity, CountryCode: "de"}),
		"a region type without its id": at("de", &sdk.ConnectLocation{LocationType: sdk.LocationTypeRegion, CountryCode: "de"}),
		"a name alone":                 at("", &sdk.ConnectLocation{Name: "Germany"}),
		"an empty place":               at("", &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{}}),
		"nothing":                      at("", nil),
	} {
		if place := proxyConfigLocation(ctx, proxyConfig); place != nil {
			t.Errorf("%s: the location is %+v, want none", name, place)
		}
	}

	// a location with an id is used as it is given, whatever stands beside it
	given := &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}, CountryCode: "de"}
	connect.AssertEqual(t, proxyConfigLocation(ctx, at("de", given)) == given, true)
}

// A read that panics is not kept: the next call reads again.
func TestOnceReadKeepsTheFirstReadThatSucceeds(t *testing.T) {
	ctx := context.Background()
	reads := 0
	read := onceRead(func(context.Context) int {
		reads += 1
		if reads == 1 {
			panic("no database")
		}
		return reads
	})
	func() {
		defer func() { connect.AssertEqual(t, recover(), any("no database")) }()
		read(ctx)
	}()
	connect.AssertEqual(t, read(ctx), 2)
	connect.AssertEqual(t, read(ctx), 2)
}

// A stored location whose place can't be read right now fails the read of the
// config, and the next read has the place. The config is never read back with
// a location its device can't connect to.
func TestStoredProxyLocationIsReadAgainAfterAFailedRead(t *testing.T) {
	ctx := context.Background()
	germany := &connectCountry{LocationId: server.NewId(), Country: "Germany", CountryCode: "de"}
	reads := 0
	previous := countryCodeConnectCountries
	countryCodeConnectCountries = onceRead(func(context.Context) map[string]*connectCountry {
		reads += 1
		if reads == 1 {
			panic("no database")
		}
		return map[string]*connectCountry{"de": germany}
	})
	defer func() { countryCodeConnectCountries = previous }()
	stored := &ProxyDeviceConfig{InitialDeviceState: &ProxyDeviceState{Location: &sdk.ConnectLocation{CountryCode: "de"}}}
	func() {
		defer func() { connect.AssertEqual(t, recover(), any("no database")) }()
		stored.normalizeStoredLocation(ctx)
	}()
	stored.normalizeStoredLocation(ctx)
	connect.AssertEqual(t, *stored.InitialDeviceState.Location.ConnectLocationId, sdk.ConnectLocationId{LocationId: server.ToSdkId(germany.LocationId)})
}

// On the database: a proxy created to stay in its location reads back so, from
// the mirror and from the row, and one created without the field does not, its
// stored settings unchanged by it.
func TestProxyKeepsItsStrictLocation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		_, userSession := authClientTestNetwork(ctx, "test")
		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)

		for _, body := range []struct {
			field  string
			strict bool
		}{
			{field: "", strict: false},
			{field: `,"strict_location":false`, strict: false},
			{field: `,"strict_location":true`, strict: true},
		} {
			args := &AuthNetworkClientArgs{}
			err := json.Unmarshal([]byte(`{"description":"proxy","device_spec":"proxy","proxy_config":{"initial_device_state":{"location":{"connect_location_id":{"location_id":"`+berlin.LocationId.String()+`"}}`+body.field+`}}}`), args)
			connect.AssertEqual(t, err, nil)
			result, err := AuthNetworkClient(args, userSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("%q is refused: %s", body.field, result.Error.Message)
			}
			config := GetProxyDeviceConfig(ctx, result.ProxyConfigResult.ProxyId)
			connect.AssertEqual(t, config.InitialDeviceState.StrictLocation, body.strict)
			row := GetProxyDeviceConfigForClient(ctx, config.ClientId, config.InstanceId)
			connect.AssertEqual(t, row.InitialDeviceState.StrictLocation, body.strict)
			configJson, err := json.Marshal(row)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, strings.Contains(string(configJson), "strict_location"), body.strict)
		}
	})
}

// On the database: a proxy is created at the place its location names, and one
// that was stored with a location without an id reads back at it, from the
// mirror and from the row.
func TestProxyIsStoredAndReadAtThePlaceItsLocationNames(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		_, userSession := authClientTestNetwork(ctx, "test")
		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)

		for _, c := range []struct {
			location   *sdk.ConnectLocation
			locationId server.Id
		}{
			{&sdk.ConnectLocation{CountryCode: "DE"}, berlin.CountryLocationId},
			{&sdk.ConnectLocation{CountryLocationId: server.ToSdkId(berlin.CountryLocationId)}, berlin.CountryLocationId},
			{&sdk.ConnectLocation{
				LocationType:      sdk.LocationTypeRegion,
				RegionLocationId:  server.ToSdkId(berlin.RegionLocationId),
				CountryLocationId: server.ToSdkId(berlin.CountryLocationId),
			}, berlin.RegionLocationId},
			{&sdk.ConnectLocation{
				City:              "Berlin",
				CityLocationId:    server.ToSdkId(berlin.LocationId),
				CountryLocationId: server.ToSdkId(berlin.CountryLocationId),
			}, berlin.LocationId},
		} {
			isAt := func(name string, config *ProxyDeviceConfig) {
				if config == nil || config.InitialDeviceState.Location == nil || config.InitialDeviceState.Location.ConnectLocationId == nil {
					t.Fatalf("%s: %+v has no place a device connects to", name, c.location)
				}
				connect.AssertEqual(
					t,
					*config.InitialDeviceState.Location.ConnectLocationId,
					sdk.ConnectLocationId{LocationId: server.ToSdkId(c.locationId)},
				)
			}
			result, err := AuthNetworkClient(&AuthNetworkClientArgs{
				Description: "proxy",
				DeviceSpec:  "proxy",
				ProxyConfig: &ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{
					ProxyDeviceState: ProxyDeviceState{Location: c.location},
				}},
			}, userSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("%+v is refused: %s", c.location, result.Error.Message)
			}
			proxyId := result.ProxyConfigResult.ProxyId
			config := GetProxyDeviceConfig(ctx, proxyId)
			isAt("created", config)

			// as it was stored before
			config.InitialDeviceState.Location = c.location
			configJson, err := json.Marshal(config)
			connect.AssertEqual(t, err, nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE proxy_device_config SET config_json = $2 WHERE proxy_id = $1`,
					proxyId,
					string(configJson),
				))
			})
			connect.AssertEqual(t, setProxyDeviceConfigMirror(ctx, proxyId, configJson, server.NowUtc()), true)
			isAt("the mirror", GetProxyDeviceConfig(ctx, proxyId))
			isAt("the row", GetProxyDeviceConfigForClient(ctx, config.ClientId, config.InstanceId))
		}
	})
}
