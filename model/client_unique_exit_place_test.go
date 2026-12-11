package model

// A device's unique-exit row that kept its caller's country, as the release
// before kept best available (owner, 2026-12-10: a client that does not
// provide keeps no location), is rewritten after the deploy to best available
// placed by its exit's country (ReplaceKeptExitCountries): the row keeps no
// country, and the device reads its exit, rotates it and sets it against the
// kept country as before, until its next set rewrites the row; a row whose
// exit is in another country is placed by the exit's, and one whose exit names
// no country is best available alone (owner decision 25, 2026-12-11). Needs
// the test database (server.DefaultTestEnv).

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

// A caller the test geolocation places in the US.
const keptExitCountryTestUsCaller = "203.0.113.91"

// Whether the device's row is placed by its exit's country.
func keptExitCountryTestMarked(t testing.TB, ctx context.Context, clientId server.Id) (marked bool) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT specs_in_exit_country FROM proxy_unique_exit WHERE proxy_client_id = $1`, clientId).Scan(&marked))
	})
	return
}

func TestKeptExitCountryIsReplacedAndServedFromTheExit(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
	server.UseIpOverrideForTest(t, netip.MustParseAddr(keptExitCountryTestUsCaller), server.IpInfo{Country: "United States", CountryCode: "us"})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		de, _ := bestAvailableExitTestCountries(t, ctx)
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &bestAvailableExitTestDraws{}
		defer Testing_SetUniqueExitCandidateSource(draws.source(func() []*testExitProvider { return providers }))()
		now := server.NowUtc().Truncate(time.Minute).Add(time.Minute)
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return now })()
		providers = bestAvailableExitTestProviders(ctx, "de", "198.51.100.70", "198.51.100.71", "198.51.100.72", "198.51.100.73")
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
		germany := []*ProviderSpec{{LocationId: &de}}
		bestAvailable := []*ProviderSpec{{BestAvailable: true}}

		// the row the release before kept for a caller in Germany who asked
		// best available: the same as a pick of Germany
		set, err := SetClientExit(&ClientExitArgs{LocationId: &de}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		connect.AssertEqual(t, set.Exit.CountryCode, "de")
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), germany)

		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(1))
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), true)
		// once is enough
		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(0))

		// the device reads its exit as it did, placed in Germany
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit.ExitId, set.Exit.ExitId)
		connect.AssertEqual(t, read.Exit.LocationId != nil && *read.Exit.LocationId == de, true)

		// a rotate from the US draws in Germany, as the kept country did, not
		// in the caller's country
		deviceSession.ClientAddress = keptExitCountryTestUsCaller + ":443"
		rotated, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rotated.Error == nil, true)
		connect.AssertEqual(t, rotated.Exit.ExitId != set.Exit.ExitId, true)
		connect.AssertEqual(t, draws.last(t), germany)
		connect.AssertEqual(t, rotated.Exit.LocationId != nil && *rotated.Exit.LocationId == de, true)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), true)

		// a set of Germany keeps the exit, as it did the kept country, and the
		// row keeps the pick from now on
		now = now.Add(time.Second)
		picked, err := SetClientExit(&ClientExitArgs{LocationId: &de}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, picked.Error == nil, true)
		connect.AssertEqual(t, picked.Exit.ExitId, rotated.Exit.ExitId)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), germany)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), false)
	})
}

// A device's row that kept a country its live exit is not in is placed by
// the exit's country too, so no row keeps a caller's country (owner decision
// 25, 2026-12-11): the device reads its exit in the exit's country, rotates
// there rather than in the kept country or its caller's, and a set of that
// country keeps the exit. A device that picked the kept country is served
// alike, as the rows cannot be told apart: accepted.
func TestKeptExitCountryElsewhereIsPlacedByItsExit(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		de, us := bestAvailableExitTestCountries(t, ctx)
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &bestAvailableExitTestDraws{}
		defer Testing_SetUniqueExitCandidateSource(draws.source(func() []*testExitProvider { return providers }))()
		now := server.NowUtc().Truncate(time.Minute).Add(time.Minute)
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return now })()
		providers = bestAvailableExitTestProviders(ctx, "us", "198.51.100.90", "198.51.100.91", "198.51.100.92", "198.51.100.93")
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
		unitedStates := []*ProviderSpec{{LocationId: &us}}
		bestAvailable := []*ProviderSpec{{BestAvailable: true}}

		// the row the release before kept for a caller in Germany, with its
		// exit in the US
		set, err := SetClientExit(&ClientExitArgs{LocationId: &us}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		connect.AssertEqual(t, set.Exit.CountryCode, "us")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_unique_exit SET specs_json = $2 WHERE proxy_client_id = $1`, clientId, `[{"location_id":"`+de.String()+`"}]`))
		})

		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(1))
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), true)
		// once is enough
		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(0))

		// the device reads its exit as it was, placed in the US
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit.ExitId, set.Exit.ExitId)
		connect.AssertEqual(t, read.Exit.LocationId != nil && *read.Exit.LocationId == us, true)

		// a rotate from Germany draws in the US
		rotated, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rotated.Error == nil, true)
		connect.AssertEqual(t, rotated.Exit.ExitId != set.Exit.ExitId, true)
		connect.AssertEqual(t, draws.last(t), unitedStates)
		connect.AssertEqual(t, rotated.Exit.LocationId != nil && *rotated.Exit.LocationId == us, true)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), true)

		// a set of the US keeps the exit, and the row keeps the pick from now
		// on
		now = now.Add(time.Second)
		picked, err := SetClientExit(&ClientExitArgs{LocationId: &us}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, picked.Error == nil, true)
		connect.AssertEqual(t, picked.Exit.ExitId, rotated.Exit.ExitId)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), unitedStates)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), false)
	})
}

// A device's row that kept a country whose live exit's assignment names no
// country with a location becomes best available alone, as a new row is, so
// it keeps no caller's country either (owner decision 25, 2026-12-11): the
// device reads its exit as it was, with no place, and a set of best available
// keeps it.
func TestKeptExitCountryOfAnExitWithNoCountryIsBestAvailable(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		de, _ := bestAvailableExitTestCountries(t, ctx)
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		now := server.NowUtc().Truncate(time.Minute).Add(time.Minute)
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return now })()
		providers = bestAvailableExitTestProviders(ctx, "de", "198.51.100.95", "198.51.100.96", "198.51.100.97")
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
		bestAvailable := []*ProviderSpec{{BestAvailable: true}}

		// the row the release before kept for a caller in Germany, with a
		// live exit whose assignment names no country
		set, err := SetClientExit(&ClientExitArgs{LocationId: &de}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_exit_assignment SET country_code = '' WHERE proxy_client_id = $1 AND state IN ('pending', 'active', 'replacing')`, clientId))
		})

		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(1))
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), false)
		// once is enough
		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(0))

		// the device reads its exit as it was, with no place: best available
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit.ExitId, set.Exit.ExitId)
		connect.AssertEqual(t, read.Exit.LocationId == nil, true)

		// a set of best available keeps the exit, as for a new row
		now = now.Add(time.Second)
		picked, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, picked.Error == nil, true)
		connect.AssertEqual(t, picked.Exit.ExitId, set.Exit.ExitId)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, clientId), false)
	})
}

// Only a device's row that kept a single country is rewritten: a hosted
// proxy's pick, a device's city and a device's best available are left as
// they are, and a row without a live exit becomes best available alone.
func TestKeptExitCountryRewriteLeavesOtherRows(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		de, _ := bestAvailableExitTestCountries(t, ctx)
		hamburg := &Location{LocationType: LocationTypeCity, City: "Hamburg", Region: "Hamburg", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, hamburg)
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		now := server.NowUtc().Truncate(time.Minute).Add(time.Minute)
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return now })()
		providers = bestAvailableExitTestProviders(ctx, "de", "198.51.100.80", "198.51.100.81", "198.51.100.82", "198.51.100.83", "198.51.100.84")
		networkId, _ := testUniqueExitProNetwork(ctx)
		germany := []*ProviderSpec{{LocationId: &de}}
		bestAvailable := []*ProviderSpec{{BestAvailable: true}}
		device := func(args *ClientExitArgs) server.Id {
			clientId, deviceSession := testClientExitDevice(ctx, networkId)
			deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
			set, err := SetClientExit(args, deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, set.Error == nil, true)
			return clientId
		}
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}

		city := device(&ClientExitArgs{LocationId: &hamburg.CityLocationId})
		best := device(&ClientExitArgs{})
		// a device whose exit was released: nothing reads its row before
		// its next set
		released := device(&ClientExitArgs{LocationId: &de})
		exec(`UPDATE proxy_exit_assignment SET state = 'released', released_at = $2, release_reason = 'test' WHERE proxy_client_id = $1 AND state IN ('pending', 'active', 'replacing')`, released, server.NowUtc())
		// a hosted proxy's pick of Germany, with its exit there
		hosted := device(&ClientExitArgs{LocationId: &de})
		exec(`INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`, server.NewId(), hosted, server.NewId())

		connect.AssertEqual(t, ReplaceKeptExitCountries(ctx), int64(1))
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, released), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, released), false)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, city), []*ProviderSpec{{LocationId: &hamburg.CityLocationId}})
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, best), bestAvailable)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, best), false)
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, hosted), germany)
		connect.AssertEqual(t, keptExitCountryTestMarked(t, ctx, hosted), false)
	})
}
