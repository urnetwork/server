// A window that distinct payout parties cannot fill may hold a second exit of
// a party for the open slots the rule's draws left, and only then: a country
// of a few parties fills its windows, while one whose parties suffice keeps
// one exit a party exactly, and no window holds more than two exits of one.
package model

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One selector-mode answer through the rule alone, as findProviders2WithSelect
// draws it: the rule's draw at the request's discovery count, then, for the
// open slots the window still lacks, the window's shortfall from the same
// pool, and the rule over the finished answer.
func payoutShortfallTestAnswer(pool *payoutRuleTestPool, settings *EgressIndexSettings, args *FindProviders2Args, windowClientIds []server.Id) []server.Id {
	args.WindowDestinations = payoutRoundTestDestinations(windowClientIds)
	rule := newFindProviders2PayoutRule(context.Background(), settings, args, server.Id{}, map[server.Id]bool{})
	rule.enterLevel()
	candidates := maps.Clone(pool.clientScores)
	for _, clientId := range windowClientIds {
		delete(candidates, clientId)
	}
	count := findProviders2DiscoveryCount(args, settings)
	providers := []*FindProvidersProvider{}
	for _, clientId := range rule.draw(providers, candidates, count, pool.draw) {
		providers = append(providers, &FindProvidersProvider{ClientId: clientId})
	}
	if short := min(findProviders2WindowOpenCount(args), count) - len(providers); 0 < short {
		for _, clientId := range rule.drawShortfall(providers, candidates, short, pool.draw) {
			providers = append(providers, &FindProvidersProvider{ClientId: clientId})
		}
	}
	return egressTestIds(rule.limit(providers))
}

// A hosted window's main fill: four asked, the window's target and held count.
func payoutShortfallTestArgs(targetCount int, heldCount int) *FindProviders2Args {
	return &FindProviders2Args{Count: 4, Select: capabilityTestSelect("ipv4", "any", targetCount, heldCount, 0, 0)}
}

// The most exits of one network among the client ids.
func payoutShortfallTestMostOfANetwork(pool *payoutRuleTestPool, clientIds []server.Id) int {
	counts := map[server.Id]int{}
	most := 0
	for _, clientId := range clientIds {
		networkId := pool.clientScores[clientId].NetworkId
		counts[networkId] += 1
		most = max(most, counts[networkId])
	}
	return most
}

// A country of three parties, one of four exits and two of one, and a window
// of five that holds an exit of the large one. Every party once leaves the
// window two slots short, so the large party gives its second exit, and only
// one: on main, with no shortfall exit, the answer held the two small parties
// alone.
func TestFindProviders2PayoutRuleShortfallFillsASmallPartyPool(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	largeClientIds := pool.add(server.NewId(), 4)
	smallClientIds := slices.Concat(pool.add(server.NewId(), 1), pool.add(server.NewId(), 1))
	windowClientIds := []server.Id{largeClientIds[0]}

	off := DefaultEgressIndexSettings()
	off.PayoutGroupShortfallMaxCount = off.MaxProvidersPerPayoutGroup
	before := payoutShortfallTestAnswer(pool, off, payoutShortfallTestArgs(5, 1), windowClientIds)
	if !slices.Equal(before, smallClientIds) {
		t.Fatalf("with no shortfall exit the answer holds %d exits, want the 2 small parties'", len(before))
	}
	answer := payoutShortfallTestAnswer(pool, DefaultEgressIndexSettings(), payoutShortfallTestArgs(5, 1), windowClientIds)
	if want := append(slices.Clone(smallClientIds), largeClientIds[1]); !slices.Equal(answer, want) {
		t.Errorf("the answer holds %d exits, want the 2 small parties' and a second exit of the large one", len(answer))
	}
	if most := payoutShortfallTestMostOfANetwork(pool, slices.Concat(windowClientIds, answer)); most != 2 {
		t.Errorf("the window and the answer hold %d exits of one party, want 2", most)
	}
}

// Parties of three exits and of five, added smaller first, and one of one;
// the window holds an exit of each. One open slot takes the five-exit
// party's second exit, two take one of each of the two larger parties, the
// larger first.
func TestFindProviders2PayoutRuleShortfallTakesTheLargestPartyFirst(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	middleClientIds := pool.add(server.NewId(), 3)
	largeClientIds := pool.add(server.NewId(), 5)
	singleClientIds := pool.add(server.NewId(), 1)
	windowClientIds := []server.Id{middleClientIds[0], largeClientIds[0], singleClientIds[0]}
	settings := DefaultEgressIndexSettings()

	if answer := payoutShortfallTestAnswer(pool, settings, payoutShortfallTestArgs(4, 3), windowClientIds); !slices.Equal(answer, []server.Id{largeClientIds[1]}) {
		t.Errorf("one open slot answered %d exits, want the largest party's second", len(answer))
	}
	if answer := payoutShortfallTestAnswer(pool, settings, payoutShortfallTestArgs(5, 3), windowClientIds); !slices.Equal(answer, []server.Id{largeClientIds[1], middleClientIds[1]}) {
		t.Errorf("two open slots answered %d exits, want a second exit of each larger party, the largest first", len(answer))
	}
}

// One party of five exits. A window that holds two of them is answered none,
// however many slots it has open, and a window that holds one is answered one
// more, not one for each open slot.
func TestFindProviders2PayoutRuleShortfallHoldsAPartyToTwoSlots(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	clientIds := pool.add(server.NewId(), 5)
	settings := DefaultEgressIndexSettings()

	if answer := payoutShortfallTestAnswer(pool, settings, payoutShortfallTestArgs(5, 2), clientIds[:2]); len(answer) != 0 {
		t.Errorf("a window that holds two exits of the party was answered %d more, want none", len(answer))
	}
	answer := payoutShortfallTestAnswer(pool, settings, payoutShortfallTestArgs(5, 1), clientIds[:1])
	if !slices.Equal(answer, clientIds[1:2]) {
		t.Errorf("a window that holds one exit of the party was answered %d more, want 1", len(answer))
	}
}

// Twelve parties of two exits and a window of six that holds two of them:
// the parties cover the open slots, so the answer is the one the rule's draws
// give with no shortfall exit, every party once.
func TestFindProviders2PayoutRuleShortfallLeavesALargePartyPoolAsItWas(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	partyClientIds := [][]server.Id{}
	for range 12 {
		partyClientIds = append(partyClientIds, pool.add(server.NewId(), 2))
	}
	windowClientIds := []server.Id{partyClientIds[0][0], partyClientIds[1][0]}

	off := DefaultEgressIndexSettings()
	off.PayoutGroupShortfallMaxCount = off.MaxProvidersPerPayoutGroup
	before := payoutShortfallTestAnswer(pool, off, payoutShortfallTestArgs(6, 2), windowClientIds)
	answer := payoutShortfallTestAnswer(pool, DefaultEgressIndexSettings(), payoutShortfallTestArgs(6, 2), windowClientIds)
	if !slices.Equal(answer, before) {
		t.Errorf("the answer holds %d exits, want the %d of the draws with no shortfall exit", len(answer), len(before))
	}
	if len(answer) != 10 {
		t.Errorf("the answer holds %d exits, want one of each of the 10 parties the window does not hold", len(answer))
	}
	if most := payoutShortfallTestMostOfANetwork(pool, slices.Concat(windowClientIds, answer)); most != 1 {
		t.Errorf("the window and the answer hold %d exits of one party, want 1", most)
	}
}

// The window list bounds a party's slots of the window, so a request that
// names no window, and one that sends no target, is answered no second exit,
// however short.
func TestFindProviders2PayoutRuleShortfallNeedsTheWindowAndItsTarget(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	clientIds := pool.add(server.NewId(), 4)
	settings := DefaultEgressIndexSettings()

	if answer := payoutShortfallTestAnswer(pool, settings, payoutShortfallTestArgs(3, 0), nil); !slices.Equal(answer, clientIds[:1]) {
		t.Errorf("a request that names no window was answered %d exits, want the party's one", len(answer))
	}
	if answer := payoutShortfallTestAnswer(pool, settings, &FindProviders2Args{Count: 4}, clientIds[:1]); len(answer) != 0 {
		t.Errorf("a legacy request was answered %d exits of the party its window holds, want none", len(answer))
	}
	noTarget := &FindProviders2Args{Count: 4, Select: &FindProviders2Select{}}
	if answer := payoutShortfallTestAnswer(pool, settings, noTarget, clientIds[:1]); len(answer) != 0 {
		t.Errorf("a request that sends no target was answered %d exits of the party its window holds, want none", len(answer))
	}
}

// While reads fail, every exit an answer adds is grouped by its network and
// the unverified groups, so an answer adds at most one exit the rule could
// not read, and the shortfall adds none past it. A party of four exits and
// one of one, and a window of five that holds an exit of the large party:
// read, the answer holds the small party's exit and a second exit of the
// large party; unread, one exit.
func TestFindProviders2PayoutRuleShortfallKeepsTheUnverifiedCounts(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	largeClientIds := pool.add(server.NewId(), 4)
	smallClientIds := pool.add(server.NewId(), 1)
	payoutGroupCache.clear()
	t.Cleanup(payoutGroupCache.clear)

	read := payoutShortfallTestAnswer(pool, DefaultEgressIndexSettings(), payoutShortfallTestArgs(5, 1), largeClientIds[:1])
	if want := []server.Id{smallClientIds[0], largeClientIds[1]}; !slices.Equal(read, want) {
		t.Errorf("with its reads the answer holds %d exits, want the small party's and a second exit of the large one", len(read))
	}
	payoutGroupCache.clear()
	readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
		return nil, errors.New("payout groups unavailable")
	}
	if unread := payoutShortfallTestAnswer(pool, DefaultEgressIndexSettings(), payoutShortfallTestArgs(5, 1), largeClientIds[:1]); len(unread) != 1 {
		t.Errorf("while reads fail the answer holds %d exits, want the one the unverified group allows", len(unread))
	}
}

// The root cause, through the real score export. A city holds three parties:
// one of three dualproto exits and two of one. A hosted window of five that
// holds an exit of the large party asks a main fill. Every party once leaves
// it two slots short: on main the answer held the two small parties' exits
// alone. Now it also holds a second exit of the large party, and only one.
// A legacy request and a request that names no window keep one exit a party.
func TestFindProviders2ShortfallAnswersASecondExitWhereFewPartiesHoldACity(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		onlineTestFreshSubscriberCache(t)
		ctx := t.Context()
		city := egressTestCity(ctx, "Shortfall City", "Shortfall Region", "United States", "us")
		clientNetworkIds := map[server.Id]server.Id{}
		connectParty := func(networkId server.Id, n int) []server.Id {
			clientIds := []server.Id{}
			for range n {
				provider := egressTestConnectOn(ctx, t, networkId, city, egressTestFast, nil, nil)
				capabilityTestHealth(ctx, provider.clientId, 10, nil, capabilityTestPqPositive)
				clientNetworkIds[provider.clientId] = networkId
				clientIds = append(clientIds, provider.clientId)
			}
			return clientIds
		}
		largeNetworkId := server.NewId()
		largeClientIds := connectParty(largeNetworkId, 3)
		connectParty(server.NewId(), 1)
		connectParty(server.NewId(), 1)
		egressTestPasses(ctx, t)

		callerNetworkId := server.NewId()
		find := func(selectArgs *FindProviders2Select, windowClientIds []server.Id) []server.Id {
			destinations := payoutRoundTestDestinations(windowClientIds)
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(callerNetworkId, server.NewId(), "payout-shortfall-test", false, false))
			result, err := FindProviders2(&FindProviders2Args{
				Specs:               egressTestLocationSpec(city),
				Count:               4,
				RankMode:            RankModeQuality,
				ExcludeDestinations: destinations,
				WindowDestinations:  destinations,
				Select:              selectArgs,
			}, clientSession)
			if err != nil || result == nil {
				t.Fatalf("find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			return egressTestIds(result.Providers)
		}
		networkCounts := func(clientIds []server.Id) map[server.Id]int {
			counts := map[server.Id]int{}
			for _, clientId := range clientIds {
				counts[clientNetworkIds[clientId]] += 1
			}
			return counts
		}

		windowClientIds := largeClientIds[:1]
		answer := find(capabilityTestSelect("ipv4", "any", 5, 1, 0, 0), windowClientIds)
		if len(answer) != 3 {
			t.Errorf("the window's main fill answered %d exits, want the 2 small parties' and a second exit of the large one", len(answer))
		}
		for networkId, count := range networkCounts(slices.Concat(windowClientIds, answer)) {
			want := 1
			if networkId == largeNetworkId {
				want = 2
			}
			if count != want {
				t.Errorf("the window and its answer hold %d exits of a party, want %d", count, want)
			}
		}

		if answer := find(nil, windowClientIds); len(answer) != 2 || networkCounts(answer)[largeNetworkId] != 0 {
			t.Errorf("a legacy request was answered %d exits, %d of the large party, want the 2 small parties' alone", len(answer), networkCounts(answer)[largeNetworkId])
		}
		if answer := find(capabilityTestSelect("ipv4", "any", 5, 0, 0, 0), nil); len(answer) != 3 || networkCounts(answer)[largeNetworkId] != 1 {
			t.Errorf("a request that names no window was answered %d exits, %d of the large party, want one of each of the 3 parties", len(answer), networkCounts(answer)[largeNetworkId])
		}
	})
}

// A city of seven parties of two exits: a window of five that holds an exit
// of one of them asks for four more, and the six other parties cover them, so
// the answer holds one exit of each, as on main, and no second exit.
func TestFindProviders2ShortfallLeavesACityOfEnoughPartiesAtOneExitAParty(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		onlineTestFreshSubscriberCache(t)
		ctx := t.Context()
		city := egressTestCity(ctx, "Enough City", "Enough Region", "United States", "us")
		clientNetworkIds := map[server.Id]server.Id{}
		partyClientIds := [][]server.Id{}
		for range 7 {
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

		windowClientIds := partyClientIds[0][:1]
		destinations := payoutRoundTestDestinations(windowClientIds)
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-shortfall-test", false, false))
		result, err := FindProviders2(&FindProviders2Args{
			Specs:               egressTestLocationSpec(city),
			Count:               4,
			RankMode:            RankModeQuality,
			ExcludeDestinations: destinations,
			WindowDestinations:  destinations,
			Select:              capabilityTestSelect("ipv4", "any", 5, 1, 0, 0),
		}, clientSession)
		if err != nil || result == nil {
			t.Fatalf("find providers: %v", err)
		}
		assertEgressTestNoRepeats(t, result.Providers)
		networkCounts := map[server.Id]int{}
		for _, clientId := range slices.Concat(windowClientIds, egressTestIds(result.Providers)) {
			networkCounts[clientNetworkIds[clientId]] += 1
		}
		if len(result.Providers) != 6 {
			t.Errorf("the answer holds %d exits, want one of each of the 6 parties the window does not hold", len(result.Providers))
		}
		for _, count := range networkCounts {
			if count != 1 {
				t.Errorf("the window and its answer hold %d exits of a party, want 1", count)
			}
		}
	})
}
