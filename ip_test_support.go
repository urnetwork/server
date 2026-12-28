// Test support for a package whose config home has no GeoLite2 City database,
// or has ip overrides a test must not read.
package server

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"

	mmdb "github.com/oschwald/maxminddb-golang/v2"
)

// The newest build of an address database (mmdb/geolite2.mmdb, mmdb/places.yml)
// in the config checkout at configRoot, chosen by the rule the runtime chooses
// it by: the date's numbers, then the build number behind the plus, of which
// one day has several. A checkout without one skips the test. The config
// repository keeps only recent builds, so a test that names one build skips
// everywhere once that build is deleted.
func RequireNewestIpResourceForTest(t testing.TB, configRoot string, relPath string) string {
	t.Helper()
	paths, err := ResolveResourcePaths(configRoot, "", relPath)
	if errors.Is(err, ErrResourceNotFound) {
		t.Skipf("the config checkout has no build of it: %s", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return paths[0]
}

// Makes GetIpInfo read the GeoLite2 City database at path for the rest of a
// serial test, whatever the config home holds, and puts the process's reader
// back afterwards. The file is opened as the runtime opens the deployed one.
// Install it before anything that looks an address up starts. The stand-in
// stays open for the life of the process, so a lookup still in flight when
// the test ends reads a mapped file.
func UseIpDbFileForTest(t testing.TB, path string) {
	t.Helper()
	var db *mmdb.Reader
	var databaseType schemaType
	if r := HandleError(func() { db, databaseType = openIpDb(path) }); r != nil {
		t.Fatal(r)
	}
	previous := ipDb
	previousDeployed := ipDbDeployed
	ipDb = func() (*mmdb.Reader, schemaType) {
		return db, databaseType
	}
	ipDbDeployed = func() bool {
		return true
	}
	t.Cleanup(func() {
		ipDb = previous
		ipDbDeployed = previousDeployed
	})
}

// The ARIN pairs UseArinDatabaseForTest opened, by the path of the latest. A
// pair maps over a gigabyte, so the tests of one process share one.
var testArinDatabasePairs sync.Map

// Makes the ARIN lookups read the database at path, with the old one and the
// manifests beside it, for the rest of a serial test, whatever the config home
// holds, and puts the process's pair back afterwards. The files are opened as
// the runtime opens the deployed ones, and stay open for the life of the
// process, so a lookup still in flight when the test ends reads mapped files.
func UseArinDatabaseForTest(t testing.TB, path string) {
	t.Helper()
	opened, ok := testArinDatabasePairs.Load(path)
	if !ok {
		pair, err := openArinDatabasePair(path)
		if err != nil {
			t.Fatal(err)
		}
		opened, _ = testArinDatabasePairs.LoadOrStore(path, pair)
	}
	pair := opened.(*arinDatabasePair)
	previous := arinDbPair
	previousServing := arinServingPair.Load()
	arinDbPair = func() (*arinDatabasePair, error) {
		return pair, nil
	}
	arinServingPair.Store(pair)
	t.Cleanup(func() {
		arinDbPair = previous
		arinServingPair.Store(previousServing)
	})
}

// Makes every address lookup answer as a deployed process does, for the rest
// of a serial test: from the newest GeoLite2 City build and the newest ARIN
// pair of the config checkout at configRoot, with no ip_overrides subnet in
// front of them. For a test that asserts the geography of public addresses
// where its own config home has only the repository's empty stand-in, or none.
// A checkout without either database skips the test.
func UseNewestIpDatabasesForTest(t testing.TB, configRoot string) {
	t.Helper()
	// both before either stands in, so a skipped test changed nothing
	cityPath := RequireNewestIpResourceForTest(t, configRoot, GeoLite2CityResourcePath)
	arinPath := RequireNewestIpResourceForTest(t, configRoot, arinDatabaseResource)
	UseNoIpOverridesForTest(t)
	UseIpDbFileForTest(t, cityPath)
	UseArinDatabaseForTest(t, arinPath)
}

// Makes the process have no GeoLite2 City database for the rest of a serial
// test, as a process whose config home has none: IpInfoDatabaseDeployed
// answers false, and a lookup panics, as the runtime's does. Returns how many
// times a lookup read the missing database, so a test can assert that its
// caller did not try. Puts the process's reader back afterwards.
func UseNoIpDbForTest(t testing.TB) (reads func() int) {
	t.Helper()
	var readCount atomic.Int64
	previous := ipDb
	previousDeployed := ipDbDeployed
	ipDb = func() (*mmdb.Reader, schemaType) {
		readCount.Add(1)
		panic(fmt.Errorf("no GeoLite2 City database at %s (test)", GeoLite2CityResourcePath))
	}
	ipDbDeployed = func() bool {
		return false
	}
	t.Cleanup(func() {
		ipDb = previous
		ipDbDeployed = previousDeployed
	})
	return func() int {
		return int(readCount.Load())
	}
}

// Makes GetArinInfo read the ARIN database at path, with the old one beside it
// if there is one, for the rest of a serial test, and puts the process's pair
// back afterwards. It is opened as the runtime opens the deployed one, and
// stays open as in UseIpDbFileForTest.
func UseArinDbFileForTest(t testing.TB, path string) {
	t.Helper()
	pair, err := openArinDatabasePair(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := arinDbPair
	arinDbPair = func() (*arinDatabasePair, error) {
		return pair, nil
	}
	t.Cleanup(func() {
		arinDbPair = previous
	})
}

// Serves one exact address from a synthetic location for the rest of a
// serial test. Other addresses still consult the previous overrides.
func UseIpOverrideForTest(t testing.TB, addr netip.Addr, ipInfo IpInfo) {
	t.Helper()
	t.Setenv("URNETWORK_TEST_IP_OVERRIDE", "1")
	previous := ipOverrides
	override := &ipOverride{prefix: netip.PrefixFrom(addr, addr.BitLen()), ipInfo: ipInfo}
	ipOverrides = sync.OnceValue(func() []*ipOverride {
		return append([]*ipOverride{override}, previous()...)
	})
	t.Cleanup(func() {
		ipOverrides = previous
	})
}

// Makes no ip_overrides subnet answer for the rest of a test, and puts the
// process's overrides back afterwards. Each address is then looked up in the
// databases, as on a deployment without overrides, so a test that asserts how
// the deployed build leaves a loopback or documentation address does not read
// a portable fixture's override instead. Pair it with UseIpDbFileForTest where
// the config home may have no GeoLite2 database. The overrides belong to the
// process, so the test cannot be parallel: the marker set through t.Setenv
// makes the testing package refuse t.Parallel, before this call or after it.
func UseNoIpOverridesForTest(t testing.TB) {
	t.Helper()
	t.Setenv("URNETWORK_TEST_NO_IP_OVERRIDES", "1")
	previous := ipOverrides
	ipOverrides = func() []*ipOverride {
		return []*ipOverride{}
	}
	t.Cleanup(func() {
		ipOverrides = previous
	})
}
