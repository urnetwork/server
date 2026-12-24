// The payout diversity rule keeps each draw, so a level it leaves short can
// still climb or fill, and the answer's metrics count what the rule kept.
package model

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The request modes a level test runs in: legacy, and the two selector shapes
// the best-available tests use (bestAvailableTestForcedArgs).
var payoutLevelTestModes = []string{bestAvailableTestLegacyMode, bestAvailableTestSelectorAnyMode, bestAvailableTestSelectorDefaultMode}

// An Online request for exactly count providers of specs, in mode.
func payoutLevelTestArgs(specs []*ProviderSpec, count int, mode string) *FindProviders2Args {
	args := bestAvailableTestForcedArgs(count, mode)
	args.Specs = specs
	args.ForceMinimum = false
	args.RankMode = RankModeOnline
	return args
}

// Connects one provider of networkId at the location from a documentation
// address, with a day of passing reliability, as the best-available fixture
// connects its providers.
func payoutLevelTestConnect(ctx context.Context, t testing.TB, handlerId server.Id, index int, networkId server.Id, location *Location) server.Id {
	t.Helper()
	clientId := server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
	connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, fmt.Sprintf("192.0.2.%d:0", index), handlerId)
	connect.AssertEqual(t, err, nil)
	SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
	err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{ArinQualityVerified: true})
	connect.AssertEqual(t, err, nil)
	AddClientReliabilityStats(ctx, networkId, clientId, [32]byte{}, server.NowUtc(), &ClientReliabilityStats{
		ConnectionEstablishedCount: 1,
		ProvideEnabledCount:        1,
		ReceiveMessageCount:        1,
		ReceiveByteCount:           1024,
		SendMessageCount:           1,
		SendByteCount:              1024,
	})
	return clientId
}

// The root cause: the rule cut the finished answer, after the US fill had
// judged the caller's country full and after the metrics counted it. One
// operator network owns Germany's four exits, and the US has four exits of
// four networks. A pick of Germany answers one exit and counts one; a German
// caller's best available answers one German exit, the US fills the other
// three, and the answer counts four as a home and US fill. In every mode.
func TestFindProviders2AnswersPastAnOperatorThatOwnsACountry(t *testing.T) {
	server.UseIpDbFileForTest(t, writeBestAvailableTestGeoDatabase(t))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"}
		CreateLocation(ctx, berlin)
		paloAlto := &Location{LocationType: LocationTypeCity, City: "Palo Alto", Region: "California", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, paloAlto)
		handlerId := CreateNetworkClientHandler(ctx)
		operatorNetworkId := server.NewId()
		deClientIds := map[server.Id]bool{}
		usClientIds := map[server.Id]bool{}
		for i := range 4 {
			deClientIds[payoutLevelTestConnect(ctx, t, handlerId, 1+i, operatorNetworkId, berlin)] = true
			usClientIds[payoutLevelTestConnect(ctx, t, handlerId, 11+i, server.NewId(), paloAlto)] = true
		}
		// up to now: the hour lookback of a score an hour from now would begin at
		// this minute, and leave out a provider recorded before the minute turned
		UpdateClientReliabilityScores(ctx, server.NowUtc(), true)
		allClientIds := slices.Collect(maps.Keys(deClientIds))
		allClientIds = append(allClientIds, slices.Collect(maps.Keys(usClientIds))...)
		testing_providerReliabilityPasses(ctx, allClientIds...)
		connect.AssertEqual(t, UpdateClientScores(ctx, 5*time.Minute, 1), nil)

		caller := func() *session.ClientSession {
			clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-level-test", false, false))
			clientSession.ClientAddress = bestAvailableTestDeCaller
			return clientSession
		}
		find := func(args *FindProviders2Args) (deCount int, usCount int, answeredCount float64) {
			answered := findProviders2AnsweredProviders.WithLabelValues(RankModeOnline)
			before := testutil.ToFloat64(answered)
			result, err := FindProviders2(args, caller())
			connect.AssertEqual(t, err, nil)
			assertEgressTestNoRepeats(t, result.Providers)
			for _, provider := range result.Providers {
				if deClientIds[provider.ClientId] {
					deCount += 1
				}
				if usClientIds[provider.ClientId] {
					usCount += 1
				}
			}
			return deCount, usCount, testutil.ToFloat64(answered) - before
		}

		de := countryCodeLocationIds()["de"]
		for _, mode := range payoutLevelTestModes {
			deCount, usCount, answeredCount := find(payoutLevelTestArgs([]*ProviderSpec{{LocationId: &de}}, 4, mode))
			if deCount != 1 || usCount != 0 || answeredCount != 1 {
				t.Errorf("%s: a pick of Germany answered %d German and %d US exits and counted %g, want 1, 0 and 1", mode, deCount, usCount, answeredCount)
			}

			homeUsFill := findProviders2BestAvailableTotal.WithLabelValues(findProviders2BestAvailableRouteHomeUsFill)
			homeUsFillBefore := testutil.ToFloat64(homeUsFill)
			deCount, usCount, answeredCount = find(payoutLevelTestArgs([]*ProviderSpec{{BestAvailable: true}}, 4, mode))
			if deCount != 1 || usCount != 3 || answeredCount != 4 {
				t.Errorf("%s: best available answered %d German and %d US exits and counted %g, want 1, 3 and 4", mode, deCount, usCount, answeredCount)
			}
			if routed := testutil.ToFloat64(homeUsFill) - homeUsFillBefore; routed != 1 {
				t.Errorf("%s: best available counted %g home and US fill answers, want 1", mode, routed)
			}
		}
	})
}

// The root cause, for a city: the city's draw answered every exit of the one
// operator that owns the city, so the level was full and did not climb, and
// the rule then cut the answer to one. Four exits of one operator network are
// a city's, and four of four networks are another city's in its region: the
// city answers one exit, and the region three more, each marked region. In
// every mode.
func TestFindProviders2ClimbsPastAnOperatorThatOwnsACity(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Payout City", "Payout Region", "United States", "us")
		town := egressTestCity(ctx, "Payout Town", "Payout Region", "United States", "us")
		handlerId := CreateNetworkClientHandler(ctx)
		operatorNetworkId := server.NewId()
		cityClientIds := map[server.Id]bool{}
		townClientIds := map[server.Id]bool{}
		for i := range 4 {
			cityClientIds[payoutLevelTestConnect(ctx, t, handlerId, 21+i, operatorNetworkId, city)] = true
			townClientIds[payoutLevelTestConnect(ctx, t, handlerId, 31+i, server.NewId(), town)] = true
		}
		// up to now: the hour lookback of a score an hour from now would begin at
		// this minute, and leave out a provider recorded before the minute turned
		UpdateClientReliabilityScores(ctx, server.NowUtc(), true)
		allClientIds := slices.Collect(maps.Keys(cityClientIds))
		allClientIds = append(allClientIds, slices.Collect(maps.Keys(townClientIds))...)
		testing_providerReliabilityPasses(ctx, allClientIds...)
		egressTestPasses(ctx, t)
		// the directory the climb reads each place's parents from, now
		loadLocationDirectory()

		for _, mode := range payoutLevelTestModes {
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-climb-test", false, false))
			result, err := FindProviders2(payoutLevelTestArgs(egressTestLocationSpec(city), 4, mode), clientSession)
			connect.AssertEqual(t, err, nil)
			assertEgressTestNoRepeats(t, result.Providers)
			cityCount, townCount := 0, 0
			for _, provider := range result.Providers {
				switch {
				case cityClientIds[provider.ClientId] && provider.Match == "":
					cityCount += 1
				case townClientIds[provider.ClientId] && provider.Match == LocationTypeRegion:
					townCount += 1
				}
			}
			if cityCount != 1 || townCount != 3 || len(result.Providers) != 4 {
				t.Errorf("%s: the city answered %d exits of its own and %d of its region, of %d, want 1 and 3 of 4", mode, cityCount, townCount, len(result.Providers))
			}
		}
	})
}
