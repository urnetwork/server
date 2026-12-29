package model

// The modern rule (network_client_location_modern_rule.go) on the lookups
// made in this package, the draws for a hosted proxy's exits, on named
// providers, and beside the probe that makes providers modern.

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/session"
)

// A caller in a new network, with an address, as the draws' callers are.
func modernRuleTestSession(ctx context.Context, networkId server.Id) *session.ClientSession {
	return testingCreateProviderSearchSession(ctx, session.NewByJwt(networkId, server.NewId(), "modern-rule-test", false, false))
}

// The client ids of an answer, as a set.
func modernRuleTestAnswered(providers []*FindProvidersProvider) map[server.Id]bool {
	clientIds := map[server.Id]bool{}
	for _, provider := range providers {
		clientIds[provider.ClientId] = true
	}
	return clientIds
}

// The client ids, as a set.
func modernRuleTestSet(clientIds ...server.Id) map[server.Id]bool {
	set := map[server.Id]bool{}
	for _, clientId := range clientIds {
		set[clientId] = true
	}
	return set
}

// The draws for a hosted proxy's exits take modern providers only: the
// unique-exit draw (also the taskworker's exit sweep's) answers the modern
// native and the modern Online member and neither provider that is not
// modern, and the residential lock's supply check finds no supply where only
// providers that are not modern are residential. Before the rule both took
// the providers that are not modern after the modern ones.
func TestHostedExitDrawsTakeOnlyModernProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := Testing_PublishModernRuleFixture(ctx)
		specs := []*ProviderSpec{{LocationId: &fixture.LocationId}}

		providers, err := findProvidersUniqueExitCandidates(modernRuleTestSession(ctx, server.NewId()), specs, nil, 10, "")
		connect.AssertEqual(t, err, nil)
		if answered := modernRuleTestAnswered(providers); !maps.Equal(answered, modernRuleTestSet(fixture.ModernClientIds()...)) {
			t.Fatalf("the unique-exit draw answered %v, want the modern providers %v (not modern: %v)", answered, fixture.ModernClientIds(), fixture.NonModernClientIds())
		}

		// the residential lock admits only what admitted holds
		admitted := map[server.Id]bool{}
		defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
			residentialClientIds := map[server.Id]bool{}
			for _, clientId := range clientIds {
				if admitted[clientId] {
					residentialClientIds[clientId] = true
				}
			}
			return residentialClientIds, nil
		})()
		for _, clientId := range fixture.NonModernClientIds() {
			admitted[clientId] = true
		}
		supply, err := findProvidersExitClassSupply(modernRuleTestSession(ctx, server.NewId()), specs, ExitClassResidential, false)
		connect.AssertEqual(t, err, nil)
		if supply {
			t.Fatal("the residential supply check counted residential providers that are not modern")
		}
		admitted[fixture.ModernNativeClientId] = true
		supply, err = findProvidersExitClassSupply(modernRuleTestSession(ctx, server.NewId()), specs, ExitClassResidential, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, supply, true)
	})
}

// A provider named by client id, as a Fixed IP redial or a recent exit names
// its exit, is answered by a lookup only when modern: one measured classical
// and one never measured are refused, a modern one is answered, alone and
// beside a discovery spec. The caller's own device is answered whatever its
// evidence (owner, 2026-11-24). A request straight to FindProviders2 without
// require_modern_provider still answers every one of them.
func TestModernRuleRefusesNamedProvidersThatAreNotModern(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Modern Rule City", "Modern Rule Region", "United States", "us")
		callerNetworkId := server.NewId()
		modern := egressTestConnect(ctx, t, city, egressTestFast, nil, nil).clientId
		modernTestMeasure(ctx, modern, true, true)
		classical := egressTestConnect(ctx, t, city, egressTestFast, nil, nil).clientId
		modernTestMeasure(ctx, classical, false, true)
		unmeasured := egressTestConnect(ctx, t, city, egressTestFast, nil, nil).clientId
		own := egressTestConnectOn(ctx, t, callerNetworkId, city, egressTestFast, nil, nil).clientId
		modernTestMeasure(ctx, own, false, true)
		clientIds := []server.Id{modern, classical, unmeasured, own}

		for _, c := range []struct {
			name      string
			networkId server.Id
			want      map[server.Id]bool
		}{
			{name: "another network", networkId: server.NewId(), want: modernRuleTestSet(modern)},
			{name: "the own network", networkId: callerNetworkId, want: modernRuleTestSet(modern, own)},
		} {
			clientSession := modernRuleTestSession(ctx, c.networkId)
			for _, clientId := range clientIds {
				for _, specs := range [][]*ProviderSpec{
					{{ClientId: &clientId}},
					{{ClientId: &clientId}, {LocationId: &city.LocationId}},
				} {
					result, err := FindProviders2(FindProviders2ForLookup(&FindProviders2Args{Specs: specs, RankMode: RankModeSpeed}, clientSession, FindProviders2LookupApp), clientSession)
					connect.AssertEqual(t, err, nil)
					if answered := modernTestAnswered(result.Providers, clientId); answered != c.want[clientId] {
						t.Errorf("%s, %d specs: named provider answered=%t, want %t", c.name, len(specs), answered, c.want[clientId])
					}
				}
				// without the rule, the capability-blind answer
				result, err := FindProviders2(&FindProviders2Args{Specs: []*ProviderSpec{{ClientId: &clientId}}, RankMode: RankModeSpeed}, clientSession)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, modernTestAnswered(result.Providers, clientId), true)
			}
		}
	})
}

// The probe that makes a provider modern is not a lookup, so the rule never
// cuts it off. A provider whose last measurement was classical and one never
// measured are refused by every lookup, and still claimed by the URL probe's
// due queue, and their turns still ask for a post-quantum session. Once the
// one that updates is measured modern by a turn, through the ingest's own
// path, a lookup answers it again; the other stays refused.
func TestModernRuleLeavesTheProbeMeasuringProvidersThatAreNotModern(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Modern Probe City", "Modern Probe Region", "Synthetic Country", "zz")
		classical := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil).clientId
		unmeasured := egressTestConnect(ctx, t, city, egressTestUnsampled, nil, nil).clientId
		testingInsertProviderReliabilityWitness(ctx, classical, unmeasured)
		now := server.NowUtc()
		UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		// its last post-quantum turn, five hours ago, negotiated a classical
		// session: evidence of the last seven days that is not modern
		settings := DefaultProviderUrlProbePostQuantumSettings()
		modernTestMeasureAt(ctx, classical, false, true, now.Add(-settings.RefreshAge-time.Hour))

		clientSession := modernRuleTestSession(ctx, server.NewId())
		lookup := func() map[server.Id]bool {
			result, err := FindProviders2(FindProviders2ForLookup(&FindProviders2Args{
				Specs:    []*ProviderSpec{{ClientId: &classical}, {ClientId: &unmeasured}},
				Count:    2,
				RankMode: RankModeSpeed,
			}, clientSession, FindProviders2LookupApp), clientSession)
			connect.AssertEqual(t, err, nil)
			return modernRuleTestAnswered(result.Providers)
		}
		if answered := lookup(); len(answered) != 0 {
			t.Fatalf("a lookup answered %v, providers that are not modern", answered)
		}

		// the due queue claims both, and both turns ask for a session
		now = server.NowUtc().Add(time.Second).Truncate(time.Microsecond)
		due := ClaimProviderUrlProbeDue(ctx, now, 10, 0, 1)
		claimed := []server.Id{}
		for _, provider := range due {
			claimed = append(claimed, provider.ClientId)
		}
		slices.SortFunc(claimed, server.Id.Cmp)
		want := []server.Id{classical, unmeasured}
		slices.SortFunc(want, server.Id.Cmp)
		if !slices.Equal(claimed, want) {
			t.Fatalf("the due queue claimed %v, want %v", claimed, want)
		}
		settings.TurnStride = 1
		markProviderUrlProbePostQuantumTurns(ctx, now, due, settings)
		for _, provider := range due {
			if !provider.PostQuantum {
				t.Fatalf("the turn of %s asks for no post-quantum session", provider.ClientId)
			}
		}

		// the classical provider updates, and its turn measures it modern
		measuredAt := server.NowUtc().Truncate(time.Microsecond)
		stored := StoreProviderEgressHealth(ctx, fp2EvidenceTestOutcome(classical, measuredAt, egresshealth.UrlProbeH3UdpPassed, egresshealth.UrlProbeIpv6TcpPassed, "", "", &fp2EvidenceTestPositive))
		connect.AssertEqual(t, stored.Stored, true)
		if answered := lookup(); !maps.Equal(answered, modernRuleTestSet(classical)) {
			t.Fatalf("after its modern turn a lookup answered %v, want %s alone", answered, classical)
		}
	})
}
