package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestNewMyInfo(t *testing.T) {
	location := &model.Location{
		LocationType:  model.LocationTypeCity,
		City:          "Kamakura",
		Region:        "Kanagawa",
		Country:       "Japan",
		CountryCode:   "jp",
		Continent:     "Asia",
		ContinentCode: "as",
		Latitude:      35.3192,
		Longitude:     139.5467,
		Timezone:      "Asia/Tokyo",
	}

	// the address is only a label here: NewMyInfo looks nothing up
	myInfo, err := NewMyInfo("192.0.2.1", location)
	connect.AssertEqual(t, err, nil)

	connect.AssertEqual(t, myInfo.IP, "192.0.2.1")
	connect.AssertEqual(t, myInfo.Location.City, "Kamakura")
	connect.AssertEqual(t, myInfo.Location.Region, "Kanagawa")
	connect.AssertEqual(t, myInfo.Location.Country.Code, "jp")
	connect.AssertEqual(t, myInfo.Location.Country.Name, "Japan")
	connect.AssertEqual(t, myInfo.Location.Continent.Code, "as")
	connect.AssertEqual(t, myInfo.Location.Continent.Name, "Asia")
	connect.AssertEqual(t, myInfo.Location.Timezone, "Asia/Tokyo")
	connect.AssertEqual(t, myInfo.Location.Coordinates.Latitude, 35.3192)
	connect.AssertEqual(t, myInfo.Location.Coordinates.Longitude, 139.5467)
}

// the wire format is fixed by the api spec (MyIPInfoResult in
// connect/api/bringyour.yml): renaming the Go types must not change the json.
// It carries only what GeoLite2 backs (connect/GEOMAP.md §3.3): no privacy
// verdicts, and no flag or landmarks.
func TestMyIpInfoResultJson(t *testing.T) {
	location := &model.Location{
		LocationType:     model.LocationTypeCity,
		City:             "Kamakura",
		Region:           "Kanagawa",
		Country:          "Japan",
		CountryCode:      "jp",
		Continent:        "Asia",
		ContinentCode:    "as",
		Latitude:         35.3192,
		Longitude:        139.5467,
		Timezone:         "Asia/Tokyo",
		CityGeonameId:    1860672,
		RegionGeonameId:  1860291,
		CountryGeonameId: 1861060,
	}

	myInfo, err := NewMyInfo("192.0.2.1", location)
	connect.AssertEqual(t, err, nil)

	result := &MyIpInfoResult{
		Info:               myInfo,
		ConnectedToNetwork: true,
	}
	resultJson, err := json.Marshal(result)
	connect.AssertEqual(t, err, nil)

	expectedJson := `{"info":{"ip":"192.0.2.1","location":{"coordinates":{"lat":35.3192,"lon":139.5467},"city":"Kamakura","region":"Kanagawa","country":{"code":"jp","name":"Japan"},"continent":{"code":"as","name":"Asia"},"timezone":"Asia/Tokyo"}},"connected_to_network":true}`
	connect.AssertEqual(t, string(resultJson), expectedJson)
	assertMyIpInfoJsonShape(t, resultJson)

	// a country-level answer (GeoLite2 has no city or subdivision for the
	// address) drops city and region, and keeps the coordinates, continent
	// and timezone the database still has
	myInfo, err = NewMyInfo("198.51.100.1", &model.Location{
		LocationType:     model.LocationTypeCountry,
		Country:          "United States",
		CountryCode:      "us",
		Continent:        "North America",
		ContinentCode:    "na",
		Latitude:         37.751,
		Longitude:        -97.822,
		Timezone:         "America/Chicago",
		CountryGeonameId: 6252001,
	})
	connect.AssertEqual(t, err, nil)
	resultJson, err = json.Marshal(&MyIpInfoResult{
		Info:               myInfo,
		ConnectedToNetwork: false,
	})
	connect.AssertEqual(t, err, nil)

	expectedJson = `{"info":{"ip":"198.51.100.1","location":{"coordinates":{"lat":37.751,"lon":-97.822},"country":{"code":"us","name":"United States"},"continent":{"code":"na","name":"North America"},"timezone":"America/Chicago"}},"connected_to_network":false}`
	connect.AssertEqual(t, string(resultJson), expectedJson)
	assertMyIpInfoJsonShape(t, resultJson)
}

// Checks the keys of a /my-ip-info body, whatever the values: exactly `info`
// and `connected_to_network`, no `privacy` or `landmarks` at any level, no
// country flag, and a location carrying coordinates, a country, a continent
// and a timezone.
func assertMyIpInfoJsonShape(t testing.TB, resultJson []byte) {
	t.Helper()
	var result map[string]any
	connect.AssertEqual(t, json.Unmarshal(resultJson, &result), nil)
	keys := func(v any) []string {
		obj, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("expected a json object, got %v", v)
		}
		return slices.Sorted(maps.Keys(obj))
	}
	connect.AssertEqual(t, keys(result), []string{"connected_to_network", "info"})

	info := result["info"].(map[string]any)
	// `asn` is there exactly when GeoLite2 ASN knows the ip (lag.dev/PLAN.md A3)
	if asn, ok := info["asn"]; ok {
		connect.AssertEqual(t, keys(info), []string{"asn", "ip", "location"})
		connect.AssertEqual(t, keys(asn), []string{"number", "organization"})
	} else {
		connect.AssertEqual(t, keys(info), []string{"ip", "location"})
	}

	location := info["location"].(map[string]any)
	for _, key := range []string{"coordinates", "country", "continent", "timezone"} {
		if _, ok := location[key]; !ok {
			t.Fatalf("location has no %s: %s", key, resultJson)
		}
	}
	connect.AssertEqual(t, keys(location["coordinates"]), []string{"lat", "lon"})
	connect.AssertEqual(t, keys(location["country"]), []string{"code", "name"})
	connect.AssertEqual(t, keys(location["continent"]), []string{"code", "name"})
	for _, removed := range []string{`"privacy"`, `"landmarks"`, `"flag_url"`} {
		if strings.Contains(string(resultJson), removed) {
			t.Fatalf("the result still has %s: %s", removed, resultJson)
		}
	}
}

// The repository's synthetic GeoLite2 City database, which knows no address
// (local/testdata/config/local/mmdb/README.md).
var syntheticGeoLite2Database = filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb")

// Reads the deployed GeoLite2 City database for the rest of a test that asserts
// the geography it gives a public address: the newest build of the config
// checkout. Skips the test when there is none: the portable fixture has no
// GeoLite2 database, and the repository's synthetic one places no address. The
// network's registration, which a connection's location reads too, comes from an
// ARIN database without records. The test cannot be parallel.
func requireGeoLite2Database(t testing.TB) {
	t.Helper()
	server.UseIpDbFileForTest(t, server.Testing_ConfigCheckoutMmdb(t, "geolite2.mmdb"))

	writer, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "urnetwork arindb", RecordSize: 24})
	if err != nil {
		t.Fatal(err)
	}
	var arinDatabase bytes.Buffer
	if _, err := writer.WriteTo(&arinDatabase); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "arin.mmdb")
	if err := os.WriteFile(path, arinDatabase.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	server.UseArinDbFileForTest(t, path)
}

// Makes every address resolve to no location for the rest of the test, as the
// deployed GeoLite2 build leaves a loopback or documentation address: no ip
// override answers (the portable fixture places those subnets at zz), and the
// lookup reads the repository's synthetic empty database, which knows no
// address. The test cannot be parallel.
func useGeolocationThatPlacesNothing(t testing.TB) {
	t.Helper()
	server.UseNoIpOverridesForTest(t)
	server.UseIpDbFileForTest(t, syntheticGeoLite2Database)
}

// No GeoLite2 test can take this test binary down on a config home without
// the GeoLite2 database, as the portable fixture's is. A lookup outside a
// TestEnv panics past the test that made it and ends the process, so every
// test that asserts the deployed build's geography skips first. A fresh
// process of this binary runs each of them on an empty config home, in a module
// with no config checkout beside it: the ones whose first statement requires the
// database, and the three that ended the process before they did. Each must
// skip.
func TestGeoLite2TestsSkipWithoutTheDatabase(t *testing.T) {
	testNames := []string{
		"TestGetLocationForIpCarriesTheAccuracyRadius",
		"TestResolveProviderEgressExitLooksUpGeoLite2",
		"TestExtenderHintPlacesTheCallerAddress",
	}
	requiring := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\) \{\n(?:\t//[^\n]*\n)*\trequireGeoLite2Database\(t\)\n`)
	paths, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range requiring.FindAllStringSubmatch(string(source), -1) {
			if !slices.Contains(testNames, match[1]) {
				testNames = append(testNames, match[1])
			}
		}
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^("+strings.Join(testNames, "|")+")$", "-test.count=1", "-test.v")
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.Contains([]string{"WARP_CONFIG_HOME", "URNETWORK_TEST_CONFIG_DIR", "URNETWORK_CONFIG_ROOT"}, name) {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "WARP_CONFIG_HOME="+t.TempDir())
	command.Dir = filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(command.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(command.Dir, "go.mod"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the GeoLite2 tests on a config home without the database: %v\n%s", err, output)
	}
	for _, testName := range testNames {
		if !strings.Contains(string(output), "--- SKIP: "+testName+" (") {
			t.Errorf("%s did not skip without the GeoLite2 database", testName)
		}
	}
}

func TestGetMyIpInfo(t *testing.T) {
	// a public address, so this reads the GeoLite2 database, which the
	// portable fixture does not have
	requireGeoLite2Database(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// a cable network's address in Montreal, whose record is the same in
		// every GeoLite2 build of config (server/ip_geolite2_test.go pins it).
		// An address that builds move, as a hosting network's, is located only
		// to its country in some of them, with no region to assert
		clientIp := "24.48.0.1"
		clientSession := session.NewLocalClientSession(ctx, clientIp+":12345", nil)

		result, err := GetMyIpInfo(clientSession)
		connect.AssertEqual(t, err, nil)

		connect.AssertEqual(t, result.Info.IP, clientIp)
		connect.AssertEqual(t, result.Info.Location.Country.Code, "ca")
		connect.AssertEqual(t, result.Info.Location.Country.Name, "Canada")
		connect.AssertEqual(t, result.Info.Location.Continent.Code, "na")
		connect.AssertEqual(t, result.Info.Location.Continent.Name, "North America")
		connect.AssertEqual(t, result.Info.Location.Region, "Quebec")
		connect.AssertEqual(t, result.Info.Location.City, "Montreal")
		connect.AssertEqual(t, result.Info.Location.Timezone, "America/Toronto")
		connect.AssertEqual(t, result.Info.Location.Coordinates.Latitude, 45.6085)
		connect.AssertEqual(t, result.Info.Location.Coordinates.Longitude, -73.5493)
		connect.AssertEqual(t, result.ConnectedToNetwork, false)

		resultJson, err := json.Marshal(result)
		connect.AssertEqual(t, err, nil)
		assertMyIpInfoJsonShape(t, resultJson)

		// connect a client from the same ip that does not provide: connected
		// means a provider's exit address (owner, 2026-12-10), so the ip is
		// not connected
		handlerId := model.CreateNetworkClientHandler(ctx)
		clientId := server.NewId()
		_, _, _, _, err = model.ConnectNetworkClient(ctx, clientId, clientIp+":5555", handlerId)
		connect.AssertEqual(t, err, nil)

		result, err = GetMyIpInfo(clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.ConnectedToNetwork, false)

		// the client provides to the public: the ip is now an exit of the
		// network
		model.SetProvide(ctx, clientId, map[model.ProvideMode][]byte{model.ProvideModePublic: bytes.Repeat([]byte{1}, 32)})
		result, err = GetMyIpInfo(clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.ConnectedToNetwork, true)

		// a client address that does not parse to an ip is an error
		badSession := session.NewLocalClientSession(ctx, "not-an-ip:80", nil)
		_, err = GetMyIpInfo(badSession)
		connect.AssertNotEqual(t, err, nil)
	})
}

func TestParseCoordinates(t *testing.T) {
	c, err := ParseCoordinates("45.8399,-119.7006")
	connect.AssertEqual(t, nil, err)

	if d := math.Abs(45.8399 - c.Latitude); 1e-8 < d {
		t.Fatalf("%f<>%f", 45.8399, c.Latitude)
	}
	if d := math.Abs(-119.7006 - c.Longitude); 1e-8 < d {
		t.Fatalf("%f<>%f", -119.7006, c.Longitude)
	}
}
