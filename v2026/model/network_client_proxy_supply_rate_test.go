package model

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The create rate and the creates that search the provider pool
// (network_client_proxy_limit.go). The search used to come before the count, so
// a create refused for its location's supply spent nothing: on Main on
// 2026-12-21 about 5,500 such refusals an hour, up to three searches each, were
// held to no limit. The tests in this file use only what the code before the
// fix had, so they build on it: the first two, and the country's, fail there.

// The cause, pinned: at a rate of 3 a minute, three unique-exit creates refused
// for supply spend the minute, and the fourth is refused by the rate, with no
// search. The next minute allows more. A refusal for supply never spends the
// active proxy cap.
func TestAuthNetworkClientUniqueExitWithoutSupplySpendsTheCreateRate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		defer Testing_SetProxyClientCreatesPerMinute(1, 3)()
		defer Testing_SetProxyClientLimits(1, 1)()
		now := time.Unix(1_762_380_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return now })()
		networkId, userSession := testUniqueExitProNetwork(ctx)

		for range 3 {
			connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, userSession, "")), true)
		}
		drawsBefore := draws.count()
		limited := testAuthUniqueExitProxy(t, userSession, "")
		connect.AssertEqual(t, limited.Error != nil, true)
		connect.AssertEqual(t, limited.Error.NoUniqueSupply, false)
		connect.AssertEqual(t, limited.Error.ClientLimitExceeded, true)
		connect.AssertEqual(t, limited.Error.UpgradeRequired, false)
		connect.AssertEqual(t, limited.Error.Message, "Your plan allows 3 new proxies a minute. Try again in a minute.")
		connect.AssertEqual(t, draws.count(), drawsBefore)

		// the next minute, with supply: the refusals left the cap of 1 free,
		// and the create that worked fills it
		now = now.Add(time.Minute)
		providers = testExitProviders(ctx, []string{"192.0.2.120", "192.0.2.121"}, 2)
		connect.AssertEqual(t, testAuthUniqueExitProxy(t, userSession, "").Error == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
		capped := testAuthUniqueExitProxy(t, userSession, "")
		connect.AssertEqual(t, capped.Error.ClientLimitExceeded, true)
		connect.AssertEqual(t, capped.Error.Message, proxyClientLimitMessage(1, true))
	})
}

// The same create without unique_exit: a residential lock where no residential
// exit is available searched before it was counted too.
func TestAuthNetworkClientExitClassWithoutSupplySpendsTheCreateRate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		searches := 0
		defer Testing_SetExitClassSupplySource(func(clientSession *session.ClientSession, specs []*ProviderSpec, exitClass string, strict bool) (bool, error) {
			searches += 1
			return false, nil
		})()
		defer Testing_SetProxyClientCreatesPerMinute(1, 2)()
		now := time.Unix(1_762_380_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return now })()
		_, userSession := testUniqueExitProNetwork(ctx)

		for range 2 {
			refused := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: ExitClassResidential})
			connect.AssertEqual(t, refused.Error.NoResidentialSupply, true)
		}
		limited := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: ExitClassResidential})
		connect.AssertEqual(t, limited.Error.NoResidentialSupply, false)
		connect.AssertEqual(t, limited.Error.ClientLimitExceeded, true)
		connect.AssertEqual(t, searches, 2)
	})
}

// A customer who tries four locations in a row, all without supply, is not held
// up at Pro's own rate: the fifth, with supply, is created in the same minute,
// and so are the rest of the 20 the minute allows.
func TestAuthNetworkClientFourRefusedLocationsLeaveRoomForTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		defer Testing_SetProxyClientCreatesPerMinute(5, 20)()
		now := time.Unix(1_762_380_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return now })()
		networkId, userSession := testUniqueExitProNetwork(ctx)

		for range 4 {
			connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, userSession, "")), true)
		}
		providers = testExitProviders(ctx, []string{"192.0.2.130"}, 2)
		connect.AssertEqual(t, testAuthUniqueExitProxy(t, userSession, "").Error == nil, true)
		for range 15 {
			connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		}
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 16)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error.ClientLimitExceeded, true)
	})
}

// A create that cannot be made as asked is refused before any search, and still
// spends no rate: a free network's unique-exit create, and a Pro network's bad
// option, leave the minute's one create for a proxy it can have.
func TestAuthNetworkClientRefusalsWithoutASearchSpendNoCreateRate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		defer Testing_SetProxyClientCreatesPerMinute(1, 1)()
		now := time.Unix(1_762_380_010, 0)
		defer Testing_SetProxyClientCreateNow(func() time.Time { return now })()

		_, freeSession := testUniqueExitNetwork(ctx)
		connect.AssertEqual(t, testAuthUniqueExitProxy(t, freeSession, "").Error.UpgradeRequired, true)
		connect.AssertEqual(t, testAuthConfiguredProxy(t, freeSession, &ProxyConfig{ExitClass: ExitClassResidential}).Error.UpgradeRequired, true)
		connect.AssertEqual(t, testAuthProxyClient(t, freeSession).Error == nil, true)

		_, proSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testAuthUniqueExitProxy(t, proSession, "sometimes").Error.ClientLimitExceeded, false)
		named := testAuthConfiguredProxy(t, proSession, &ProxyConfig{
			UniqueExit: true,
			InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: ProxyDeviceState{
				Location: UniqueExitPinnedLocation(server.NewId(), "us"),
			}},
		})
		connect.AssertEqual(t, named.Error.Message, errUniqueExitNamedProvider.Error())
		connect.AssertEqual(t, testAuthProxyClient(t, proSession).Error == nil, true)
	})
}

// Refused creates are counted by the country they asked for, so a shortage can
// be placed: a country's own location, best available, which is drawn in the
// US, and other for several countries at once. The label is never the network.
func TestUniqueExitWithoutSupplyIsCountedByCountry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		de, us := bestAvailableExitTestCountries(t, ctx)
		_, userSession := testUniqueExitProNetwork(ctx)
		refused := func(country string) float64 {
			return testutil.ToFloat64(proxyUniqueExitAllocations.WithLabelValues("no_supply", country))
		}

		cases := []struct {
			config  *ProxyConfig
			country string
		}{
			{config: &ProxyConfig{UniqueExit: true}, country: "us"},
			{
				config: &ProxyConfig{
					UniqueExit: true,
					InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: ProxyDeviceState{
						Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: sdk.RequireIdFromBytes(de.Bytes())}},
					}},
				},
				country: "de",
			},
			{config: &ProxyConfig{UniqueExit: true, ExitLocationIds: []server.Id{de, us}}, country: "other"},
		}
		for _, c := range cases {
			before := refused(c.country)
			connect.AssertEqual(t, testNoUniqueSupply(testAuthConfiguredProxy(t, userSession, c.config)), true)
			if got := refused(c.country) - before; got != 1 {
				t.Errorf("%s: counted %f refusals, want 1", c.country, got)
			}
		}
	})
}
