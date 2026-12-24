// A discovery round of a window that asks for any protocol (connect
// discoverDestinationsWithCapabilities): its udp fill, a need fill for the one
// exit that carries udp the window lacks, then its main fill, which names the
// udp fill's answer as its window's. The payout diversity rule counts the
// round's earlier answers, so a block of twenty for the udp fill took one exit
// of every party the window did not hold and left the main fill none.
package model

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The destinations of a window's exits, one hop each.
func payoutRoundTestDestinations(clientIds []server.Id) [][]server.Id {
	destinations := [][]server.Id{}
	for _, clientId := range clientIds {
		destinations = append(destinations, []server.Id{clientId})
	}
	return destinations
}

// The root cause, through the real score export. Four parties of two
// dualproto exits each hold a city, and a quality window of two holds an exit
// of the first. Its round's udp fill asks one exit, its whole target, holding
// none; the main fill asks a block of four for the window's target of two
// with one held, naming the window's exit and the udp fill's answer. A block
// for the udp fill answered one exit of each of the three other parties and
// the main fill none. The udp fill is now answered one exit and the main fill
// the other two parties', and no party holds a second exit of the round.
func TestFindProviders2NeedFillLeavesTheRoundsMainFillItsParties(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		onlineTestFreshSubscriberCache(t)
		ctx := t.Context()
		city := egressTestCity(ctx, "Round City", "Round Region", "United States", "us")
		clientNetworkIds := map[server.Id]server.Id{}
		partyClientIds := [][]server.Id{}
		for range 4 {
			networkId := server.NewId()
			clientIds := []server.Id{}
			for range 2 {
				provider := egressTestConnectOn(ctx, t, networkId, city, egressTestFast, nil, nil)
				capabilityTestHealth(ctx, provider.clientId, 10, nil, capabilityTestPqPositive)
				clientNetworkIds[provider.clientId] = networkId
				clientIds = append(clientIds, provider.clientId)
			}
			partyClientIds = append(partyClientIds, clientIds)
		}
		egressTestPasses(ctx, t)

		callerNetworkId := server.NewId()
		find := func(count int, selectArgs *FindProviders2Select, windowClientIds []server.Id) []server.Id {
			destinations := payoutRoundTestDestinations(windowClientIds)
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(callerNetworkId, server.NewId(), "payout-round-test", false, false))
			result, err := FindProviders2(&FindProviders2Args{
				Specs:               egressTestLocationSpec(city),
				Count:               count,
				RankMode:            RankModeQuality,
				ExcludeDestinations: destinations,
				WindowDestinations:  destinations,
				Select:              selectArgs,
			}, clientSession)
			if err != nil || result == nil || result.Select == nil {
				t.Fatalf("selector-mode find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			return egressTestIds(result.Providers)
		}
		windowClientIds := []server.Id{partyClientIds[0][0]}
		udpClientIds := find(1, capabilityTestSelect("ipv4", "dualproto", 1, 0, 0, 0), windowClientIds)
		mainClientIds := find(4, capabilityTestSelect("ipv4", "any", 2, 1, 0, 0), slices.Concat(windowClientIds, udpClientIds))

		if len(udpClientIds) != 1 {
			t.Errorf("the udp fill answered %d exits, want its count of 1", len(udpClientIds))
		}
		if len(mainClientIds) != 2 {
			t.Errorf("the main fill answered %d exits, want one of each of the 2 parties the window and the udp fill do not hold", len(mainClientIds))
		}
		networkCounts := map[server.Id]int{}
		for _, clientId := range slices.Concat(windowClientIds, udpClientIds, mainClientIds) {
			networkCounts[clientNetworkIds[clientId]] += 1
		}
		for networkId, count := range networkCounts {
			if 1 < count {
				t.Errorf("the window and its round hold %d exits of party %s, want at most 1", count, networkId)
			}
		}
		if len(networkCounts) != 4 {
			t.Errorf("the window and its round hold exits of %d parties, want all 4", len(networkCounts))
		}
	})
}

// The count each request shape draws: a legacy request, a selector request
// that sends no target, and a main fill at least the block; a forced count
// and a need fill, which asks for its whole target holding none, their own.
func TestFindProviders2DiscoveryCountAnswersANeedFillItsOwnCount(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	ip, dualproto, anyProtocol := "ipv4", "dualproto", "any"
	target := func(n int) *int { return &n }
	for _, c := range []struct {
		name  string
		args  *FindProviders2Args
		count int
	}{
		{name: "legacy", args: &FindProviders2Args{Count: 4}, count: 20},
		{name: "legacy forced", args: &FindProviders2Args{Count: 4, ForceCount: true}, count: 4},
		{name: "udp fill", args: &FindProviders2Args{Count: 1, Select: capabilityTestSelect(ip, dualproto, 1, 0, 0, 0)}, count: 1},
		{name: "udp fill with no held count", args: &FindProviders2Args{Count: 1, Select: &FindProviders2Select{Ip: &ip, Protocol: &dualproto, TargetCount: target(1)}}, count: 1},
		{name: "main fill", args: &FindProviders2Args{Count: 4, Select: capabilityTestSelect(ip, anyProtocol, 2, 1, 0, 0)}, count: 20},
		{name: "main fill of an empty window", args: &FindProviders2Args{Count: 4, Select: capabilityTestSelect(ip, anyProtocol, 2, 0, 0, 0)}, count: 20},
		{name: "a target the window holds part of", args: &FindProviders2Args{Count: 1, Select: capabilityTestSelect(ip, dualproto, 1, 1, 0, 0)}, count: 20},
		{name: "no target", args: &FindProviders2Args{Count: 1, Select: &FindProviders2Select{Ip: &ip, Protocol: &dualproto}}, count: 20},
		{name: "no count", args: &FindProviders2Args{Count: 0, Select: capabilityTestSelect(ip, dualproto, 1, 0, 0, 0)}, count: 20},
	} {
		if count := findProviders2DiscoveryCount(c.args, settings); count != c.count {
			t.Errorf("%s: draws %d, want %d", c.name, count, c.count)
		}
	}
}

// The same round through the rule alone, without a database: five parties of
// two exits, a window that holds one party's exit, and a draw that takes the
// pool in order. The udp fill's count leaves the main fill the three parties
// neither holds, each once.
func TestFindProviders2PayoutRuleRoundServesBothFills(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	partyClientIds := [][]server.Id{}
	for range 5 {
		partyClientIds = append(partyClientIds, pool.add(server.NewId(), 2))
	}
	settings := DefaultEgressIndexSettings()
	ask := func(args *FindProviders2Args, windowClientIds []server.Id) []server.Id {
		args.WindowDestinations = payoutRoundTestDestinations(windowClientIds)
		rule := newFindProviders2PayoutRule(context.Background(), settings, args, server.Id{}, map[server.Id]bool{})
		rule.enterLevel()
		candidates := maps.Clone(pool.clientScores)
		for _, clientId := range windowClientIds {
			delete(candidates, clientId)
		}
		return rule.draw(nil, candidates, findProviders2DiscoveryCount(args, settings), pool.draw)
	}
	windowClientIds := []server.Id{partyClientIds[0][0]}
	udpClientIds := ask(&FindProviders2Args{Count: 1, Select: capabilityTestSelect("ipv4", "dualproto", 1, 0, 0, 0)}, windowClientIds)
	mainClientIds := ask(&FindProviders2Args{Count: 4, Select: capabilityTestSelect("ipv4", "any", 2, 1, 0, 0)}, slices.Concat(windowClientIds, udpClientIds))
	if want := []server.Id{partyClientIds[1][0]}; !slices.Equal(udpClientIds, want) {
		t.Errorf("the udp fill drew %d exits, want the next party's first", len(udpClientIds))
	}
	if want := []server.Id{partyClientIds[2][0], partyClientIds[3][0], partyClientIds[4][0]}; !slices.Equal(mainClientIds, want) {
		t.Errorf("the main fill drew %d exits, want the first of each of the 3 parties the round does not hold", len(mainClientIds))
	}
}
