package model

// A device's best-available unique exit keeps no place of its caller (owner,
// 2026-12-10: a client that does not provide keeps no location). A set and a
// rotate, which the device asks, draw it in the caller's own country, read
// from the live session, and keep it as best available; the sweeper, which no
// caller asks, redraws it in the country of the exit it replaces, a
// provider's place, not the US its own session would read.

import (
	"context"
	"encoding/json"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A caller the test geolocation places in Germany.
const bestAvailableExitTestDeCaller = "203.0.113.90"

// The country locations the tests draw in, Germany's and the US's, each with
// a city of its own.
func bestAvailableExitTestCountries(t testing.TB, ctx context.Context) (de server.Id, us server.Id) {
	t.Helper()
	CreateLocation(ctx, &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"})
	CreateLocation(ctx, &Location{LocationType: LocationTypeCity, City: "Palo Alto", Region: "California", Country: "United States", CountryCode: "us"})
	resetCountryCodeLocationIds()
	countries := countryCodeLocationIds()
	de, us = countries["de"], countries["us"]
	if de == (server.Id{}) || us == (server.Id{}) {
		t.Fatal("no country locations for Germany and the US")
	}
	return
}

// Providers whose exits are in the country, one per address, each probed
// twice with it.
func bestAvailableExitTestProviders(ctx context.Context, countryCode string, addresses ...string) []*testExitProvider {
	now := server.NowUtc()
	providers := []*testExitProvider{}
	for _, address := range addresses {
		provider := &testExitProvider{clientId: server.NewId(), ip: netip.MustParseAddr(address)}
		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:    provider.clientId,
			LocationId:  server.NewId(),
			CountryCode: countryCode,
			ObservedAt:  now,
		})
		for i := range 2 {
			SetProviderEgressKey(ctx, provider.clientId, provider.ip, now.Add(time.Duration(i-2)*time.Minute))
		}
		providers = append(providers, provider)
	}
	return providers
}

// The specs each draw asked the candidate source, in order.
type bestAvailableExitTestDraws struct {
	mutex sync.Mutex
	specs [][]*ProviderSpec
}

// testExitSource, recording the specs of each draw.
func (self *bestAvailableExitTestDraws) source(providers func() []*testExitProvider) UniqueExitCandidateSource {
	answer := testExitSource(providers)
	return func(clientSession *session.ClientSession, specs []*ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*FindProvidersProvider, error) {
		self.mutex.Lock()
		self.specs = append(self.specs, specs)
		self.mutex.Unlock()
		return answer(clientSession, specs, excludeClientIds, count, exitClass)
	}
}

func (self *bestAvailableExitTestDraws) last(t testing.TB) []*ProviderSpec {
	t.Helper()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if len(self.specs) == 0 {
		t.Fatal("no draw")
	}
	return self.specs[len(self.specs)-1]
}

// The specs the device's unique-exit row keeps.
func bestAvailableExitTestKeptSpecs(t testing.TB, ctx context.Context, clientId server.Id) []*ProviderSpec {
	t.Helper()
	var specsJson string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT specs_json FROM proxy_unique_exit WHERE proxy_client_id = $1`, clientId).Scan(&specsJson))
	})
	specs := []*ProviderSpec{}
	if err := json.Unmarshal([]byte(specsJson), &specs); err != nil {
		t.Fatalf("kept specs %q: %s", specsJson, err)
	}
	return specs
}

// A set from a caller in Germany draws in Germany and keeps best available:
// the row and the exit the device reads name no place of the caller. The same
// set keeps the exit, and a rotate draws in Germany again and keeps best
// available.
func TestDeviceBestAvailableExitKeepsNoPlaceOfTheCaller(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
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
		providers = bestAvailableExitTestProviders(ctx, "de", "198.51.100.60", "198.51.100.61", "198.51.100.62")
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
		bestAvailable := []*ProviderSpec{{BestAvailable: true}}

		set, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		connect.AssertEqual(t, draws.last(t), []*ProviderSpec{{LocationId: &de}})
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
		connect.AssertEqual(t, set.Exit.LocationId == nil && set.Exit.LocationGroupId == nil, true)
		connect.AssertEqual(t, set.Exit.CountryCode, "de")

		// the same set: the same exit
		now = now.Add(time.Second)
		again, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Error == nil, true)
		connect.AssertEqual(t, again.Exit.ExitId, set.Exit.ExitId)

		rotated, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rotated.Error == nil, true)
		connect.AssertEqual(t, rotated.Exit.ExitId != set.Exit.ExitId, true)
		connect.AssertEqual(t, draws.last(t), []*ProviderSpec{{LocationId: &de}})
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), bestAvailable)
	})
}

// The sweeper moves a best-available exit in Germany to another in Germany:
// its session, which no geolocation places, would read best available as the
// US, so it draws in the country of the exit it replaces.
func TestSweepRedrawsABestAvailableExitInItsCountry(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(bestAvailableExitTestDeCaller), server.IpInfo{Country: "Germany", CountryCode: "de"})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		de, _ := bestAvailableExitTestCountries(t, ctx)
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &bestAvailableExitTestDraws{}
		defer Testing_SetUniqueExitCandidateSource(draws.source(func() []*testExitProvider { return providers }))()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = bestAvailableExitTestProviders(ctx, "de", "198.51.100.63", "198.51.100.64", "198.51.100.65")
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		deviceSession.ClientAddress = bestAvailableExitTestDeCaller + ":443"
		settings := GetUniqueExitSettings()

		set, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		connect.AssertEqual(t, set.Exit.CountryCode, "de")
		pinned := set.Exit.ProviderClientId
		// the row keeps best available, as a set keeps it, whatever this
		// set kept
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE proxy_unique_exit SET specs_json = $2 WHERE proxy_client_id = $1`,
				clientId,
				`[{"best_available":true}]`,
			))
		})

		t0 := server.NowUtc()
		signals.set(map[server.Id]bool{pinned: true}, map[server.Id]bool{})
		SweepProxyExits(ctx, t0, settings, nil)
		SweepProxyExits(ctx, t0.Add(settings.ReplacementGrace), settings, nil)
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit.ProviderClientId != pinned, true)
		connect.AssertEqual(t, read.Exit.CountryCode, "de")
		connect.AssertEqual(t, draws.last(t), []*ProviderSpec{{LocationId: &de}})
		connect.AssertEqual(t, bestAvailableExitTestKeptSpecs(t, ctx, clientId), []*ProviderSpec{{BestAvailable: true}})
	})
}
