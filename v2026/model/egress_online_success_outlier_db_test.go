package model

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The URL-success rule's country guard against failing fleets (owner decision
// 2026-12-06), through the passes in the order the taskworker runs them,
// FindProviders2's Online answers, the location counts, the dashboard counts
// and provider status. A fleet here is one network's providers in one
// country. These tests use only names that predate the guard's outlier
// networks, so they run against the commit before them: the first and the
// third fail there, where a failing fleet holds its country exempt, and the
// second passes there as here, since a country where every network fails
// keeps its exemption. The one exception is egressTestPayoutRuleOff, which
// came later: the second and the third answer a fleet's providers together,
// which the payout rule would cut to one per network, so they turn it off.
// Drop that line to run them against the commit before the guard.

// Connects count providers in city on networkId, each with five URL runs in
// the general catalog: the first succeeded of them passed every run, and the
// rest failed every one. Each has a completed reliability check, its hour
// score, which serving needs once any provider has one.
func onlineOutlierTestConnect(
	ctx context.Context,
	t testing.TB,
	networkId server.Id,
	city *Location,
	count int,
	succeeded int,
) []*egressTestProvider {
	t.Helper()
	providers := []*egressTestProvider{}
	for index := range count {
		provider := egressTestConnectOn(ctx, t, networkId, city, egressTestFast, nil, nil)
		failed := 5
		if index < succeeded {
			failed = 0
		}
		egressTestHealth(ctx, provider.clientId, server.NowUtc(), 5, failed)
		egressTestReliability(ctx, provider.clientId, providerReliabilityWitnessLookbackIndex, 1, 1)
		providers = append(providers, provider)
	}
	return providers
}

// The provider's reliability over every lookback, as a steady provider's, which
// its status reads.
func onlineOutlierTestReliable(ctx context.Context, providers ...*egressTestProvider) {
	for _, provider := range providers {
		for lookbackIndex := range 3 {
			egressTestReliability(ctx, provider.clientId, lookbackIndex, 1, 1)
		}
	}
}

// One fleet whose twelve providers fail every URL run, among seventeen
// measured providers in its country, no longer holds the country exempt. Four
// providers that work, each on its own network, show the probe works there,
// so the guard leaves the fleet's network out of the country's share and
// decides on the rest (4 of 5): every provider there without a success, the
// fleet's and one of its own, leaves Online, the counts and the answers, and
// provider status says why. Before the guard read networks, 4 of 17 measured
// providers had a success, under the floor of 0.36, and the exemption kept all
// 13 that carry nothing in Online.
func TestOnlineUrlSuccessCountryGuardIgnoresOneFailingFleet(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		egressTestCountryFloorOff(t)
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		fleet := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 12, 0)
		working := []*egressTestProvider{}
		for range 4 {
			working = append(working, onlineOutlierTestConnect(ctx, t, server.NewId(), city, 1, 1)...)
		}
		dead := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 1, 0)
		onlineOutlierTestReliable(ctx, fleet[0], working[0])
		egressTestPasses(ctx, t)

		answer := egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeOnline, 20, false, server.NewId())
		assertOnlineSuccessTestAnswer(t, "us", answer, working, append(slices.Clone(fleet), dead...))
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 4)
		connect.AssertEqual(t, CountProviderEgress(ctx).ReasonCounts["no_success"], int64(13))
		connect.AssertEqual(t, GetClientProviderStatus(ctx, fleet[0].networkId, fleet[0].clientId).Reason, ProviderStatusReasonEgressNoSuccess)
		connect.AssertEqual(t, GetClientProviderStatus(ctx, working[0].networkId, working[0].clientId).Reason, ProviderStatusReasonNone)
	})
}

// A country where the probe itself fails keeps its exemption. In ru every
// network fails alike, a fleet of twelve as large as the one above among
// them: 3 of 28 measured providers have a success, on three networks, so no
// network is far below the rest and none is left out. In np a fleet of twelve
// fails beside two providers that work, on two networks: short of the
// three-network quorum, they do not decide that the fleet's failures are its
// own. Every provider of both countries stays in Online, the counts and the
// answers, as before the guard read networks.
func TestOnlineUrlSuccessCountryGuardKeepsACountryWhereEveryNetworkFails(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		egressTestCountryFloorOff(t)
		egressTestPayoutRuleOff(t)
		ruCity := egressTestCity(ctx, "Moscow", "Moscow", "Russia", "ru")
		npCity := egressTestCity(ctx, "Kathmandu", "Bagmati", "Nepal", "np")

		ruFleet := onlineOutlierTestConnect(ctx, t, server.NewId(), ruCity, 12, 0)
		ru := slices.Clone(ruFleet)
		ru = append(ru, onlineOutlierTestConnect(ctx, t, server.NewId(), ruCity, 10, 1)...)
		for index := range 6 {
			succeeded := 0
			if index < 2 {
				succeeded = 1
			}
			ru = append(ru, onlineOutlierTestConnect(ctx, t, server.NewId(), ruCity, 1, succeeded)...)
		}
		np := onlineOutlierTestConnect(ctx, t, server.NewId(), npCity, 12, 0)
		for range 2 {
			np = append(np, onlineOutlierTestConnect(ctx, t, server.NewId(), npCity, 1, 1)...)
		}
		onlineOutlierTestReliable(ctx, ruFleet[0], np[0])
		egressTestPasses(ctx, t)

		assertOnlineSuccessTestAnswer(t, "ru", egressTestFind(ctx, t, egressTestLocationSpec(ruCity), RankModeOnline, 40, false, server.NewId()), ru, nil)
		assertOnlineSuccessTestAnswer(t, "np", egressTestFind(ctx, t, egressTestLocationSpec(npCity), RankModeOnline, 20, false, server.NewId()), np, nil)
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, ruCity), 28)
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, npCity), 14)
		connect.AssertEqual(t, CountProviderEgress(ctx).ReasonCounts["no_success"], int64(0))
		connect.AssertEqual(t, GetClientProviderStatus(ctx, ruFleet[0].networkId, ruFleet[0].clientId).Reason, ProviderStatusReasonEgressFailing)
		connect.AssertEqual(t, GetClientProviderStatus(ctx, np[0].networkId, np[0].clientId).Reason, ProviderStatusReasonEgressFailing)
	})
}

// Mixed networks in one country: two fleets of fifteen that fail nearly every
// run, with one success between them; a network that works for 4 of its 10
// providers; a household of three that fails; and four providers that work,
// each on its own network. Either fleet judged with the other in the rest is
// not far below it (9 of 32), so the guard takes the worst first and leaves
// both out together, and the rest decides (8 of 17). It never leaves out the
// network that works for 4 of 10, nor the household, too small to judge, which
// stays in the share. The country is not exempt: every provider there without
// a success leaves Online, the counts and the answers, the fleets' one working
// provider stays, and provider status says why. Before the guard read
// networks, 9 of 47 kept the country exempt.
func TestOnlineUrlSuccessCountryGuardLeavesOutFailingFleetsTogether(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		egressTestCountryFloorOff(t)
		egressTestPayoutRuleOff(t)
		city := egressTestCity(ctx, "Hanoi", "Hanoi", "Vietnam", "vn")

		fleet := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 15, 0)
		otherFleet := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 15, 1)
		partial := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 10, 4)
		household := onlineOutlierTestConnect(ctx, t, server.NewId(), city, 3, 0)
		working := []*egressTestProvider{}
		for range 4 {
			working = append(working, onlineOutlierTestConnect(ctx, t, server.NewId(), city, 1, 1)...)
		}
		onlineOutlierTestReliable(ctx, fleet[0], otherFleet[1], partial[9], household[0], otherFleet[0])
		egressTestPasses(ctx, t)

		kept := append(append(otherFleet[:1:1], partial[:4]...), working...)
		out := append(append(append(slices.Clone(fleet), otherFleet[1:]...), partial[4:]...), household...)
		connect.AssertEqual(t, len(kept), 9)
		connect.AssertEqual(t, len(out), 38)
		answer := egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeOnline, 60, false, server.NewId())
		assertOnlineSuccessTestAnswer(t, "vn", answer, kept, out)
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 9)
		connect.AssertEqual(t, CountProviderEgress(ctx).ReasonCounts["no_success"], int64(38))
		for name, provider := range map[string]*egressTestProvider{
			"a provider of the fleet without a success":       fleet[0],
			"a provider of the other fleet without a success": otherFleet[1],
			"a provider of the partial network that fails":    partial[9],
			"a provider of the household":                     household[0],
		} {
			if reason := GetClientProviderStatus(ctx, provider.networkId, provider.clientId).Reason; reason != ProviderStatusReasonEgressNoSuccess {
				t.Errorf("%s: status %s, want %s", name, reason, ProviderStatusReasonEgressNoSuccess)
			}
		}
		connect.AssertEqual(t, GetClientProviderStatus(ctx, otherFleet[0].networkId, otherFleet[0].clientId).Reason, ProviderStatusReasonNone)
	})
}
