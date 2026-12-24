// A window spreads a client's flows across exits so that no one party sees
// them all. Exits that pay out to one party are that party, so FindProviders2
// answers at most one exit of a payout group across the window destinations
// the request sends and the answer itself.
package model

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One online provider of a network: its client row and its cached score.
func payoutDiversityTestProvider(ctx context.Context, networkId server.Id) *ClientScore {
	score := onlineBackfillScore(true, 1)
	score.NetworkId = networkId
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id) VALUES ($1, $2)`, score.ClientId, networkId))
	})
	return score
}

// Sets a network's subnet claim wallet to a synthetic coldkey.
func payoutDiversityTestColdkey(ctx context.Context, networkId server.Id, coldkey byte) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO st_wallet (network_id, coldkey_ss58, coldkey_pubkey) VALUES ($1, $2, $3)`,
			networkId,
			fmt.Sprintf("synthetic-coldkey-%02x", coldkey),
			bytes.Repeat([]byte{coldkey}, 32),
		))
	})
}

// Turns the payout rule off in provider.yml until the test ends, for a test
// of another rule that answers more than one exit of a network.
func egressTestPayoutRuleOff(t testing.TB) {
	t.Helper()
	egressTestIndexSetting(t, "max_providers_per_payout_group", 0)
}

// Selects a synthetic payout address for a network, as USDC payouts left it.
func payoutDiversityTestPayoutAddress(ctx context.Context, networkId server.Id, address string) {
	walletId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO account_wallet (wallet_id, network_id, wallet_type, blockchain, wallet_address, active, default_token_type)
			VALUES ($1, $2, $3, 'MATIC', $4, true, 'USDC')
			`,
			walletId,
			networkId,
			WalletTypeExternal,
			address,
		))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO payout_wallet (network_id, wallet_id) VALUES ($1, $2)`, networkId, walletId))
	})
}

// Publishes the scores as the location's one Quality page and no Speed page,
// as the score export would. Every score is online with the same weight, so a
// request for twenty draws every one the rule leaves.
func writePayoutDiversityTestPool(ctx context.Context, t testing.TB, locationId server.Id, scores []*ClientScore) {
	t.Helper()
	writeSubscriberFactsForScores(ctx, scores)
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.Pipeline()
		for _, mode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, caller := range countryCodeLocationIds() {
				pipe.Set(ctx, clientScoreLocationAliasKey(false, mode, locationId, caller), clientScoreAliasBaselineValue, time.Minute)
			}
			counts := []int{}
			if mode == RankModeQuality {
				counts = append(counts, len(scores))
				pipe.Set(ctx, clientScoreLocationFacetSampleKey(false, mode, locationId, server.Id{}, ipFamilyFacetV4Only, 0), gobEncodeForTest(t, scores), time.Minute)
			}
			pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, mode, locationId, server.Id{}, ipFamilyFacetV4Only), gobEncodeForTest(t, counts), time.Minute)
			pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, mode, locationId, server.Id{}, ipFamilyFacetDualstack), gobEncodeForTest(t, []int{}), time.Minute)
		}
		pipe.SAdd(ctx, providerHardExclusionsKey, providerHardExclusionsReadyMember)
		_, err := pipe.Exec(ctx)
		server.Raise(err)
	})
}

// Five parties hold the location's exits: a fleet of four in one network, two
// networks with one subnet claim wallet, two networks with one payout address
// (in two letter cases), one network alone, and the network of the provider
// the caller's window already holds, with a second provider. The answer keeps
// one exit of each of the first four parties and none of the window's.
func TestFindProviders2AnswersOneProviderPerPayoutGroup(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()

		partyClientIds := map[string]map[server.Id]bool{}
		scores := []*ClientScore{}
		add := func(party string, networkId server.Id) *ClientScore {
			score := payoutDiversityTestProvider(ctx, networkId)
			if partyClientIds[party] == nil {
				partyClientIds[party] = map[server.Id]bool{}
			}
			partyClientIds[party][score.ClientId] = true
			scores = append(scores, score)
			return score
		}

		fleetNetworkId := server.NewId()
		for range 4 {
			add("fleet", fleetNetworkId)
		}
		for range 2 {
			networkId := server.NewId()
			payoutDiversityTestColdkey(ctx, networkId, 0x5a)
			add("coldkey", networkId)
		}
		for _, address := range []string{
			"0x5A5A5a5a5A5a5A5a5a5A5a5a5A5a5a5A5A5A5a5A",
			"0x5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a",
		} {
			networkId := server.NewId()
			payoutDiversityTestPayoutAddress(ctx, networkId, address)
			add("address", networkId)
		}
		add("solo", server.NewId())
		windowNetworkId := server.NewId()
		windowScore := add("window", windowNetworkId)
		add("window", windowNetworkId)
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		args := &FindProviders2Args{
			Specs: []*ProviderSpec{{LocationId: &locationId}},
			// the caller's window already holds this exit, which connect
			// also excludes
			ExcludeDestinations: [][]server.Id{{windowScore.ClientId}},
			WindowDestinations:  [][]server.Id{{windowScore.ClientId}},
		}
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-diversity-test", false, false))
		result, err := FindProviders2(args, clientSession)
		if err != nil || result == nil {
			t.Fatalf("find providers: %v", err)
		}
		assertEgressTestNoRepeats(t, result.Providers)

		answered := map[string]int{}
		for _, provider := range result.Providers {
			for party, clientIds := range partyClientIds {
				if clientIds[provider.ClientId] {
					answered[party] += 1
				}
			}
		}
		for _, party := range []string{"fleet", "coldkey", "address", "solo"} {
			if answered[party] != 1 {
				t.Errorf("the answer holds %d exits of the %s party, want 1", answered[party], party)
			}
		}
		if answered["window"] != 0 {
			t.Errorf("the answer holds %d exits of the party the window already holds, want 0", answered["window"])
		}
		if len(result.Providers) != 4 {
			t.Errorf("the answer holds %d exits, want one of each of the 4 other parties", len(result.Providers))
		}
	})
}

// Connects a dual-stack exit of the network at the city, with ten passing
// runs and a positive post-quantum outcome: a provider of the selector's
// first class.
func payoutDiversityTestSelectProvider(ctx context.Context, t testing.TB, networkId server.Id, city *Location) server.Id {
	t.Helper()
	provider := egressTestConnectOn(ctx, t, networkId, city, egressTestFast, nil, nil)
	handlerId := CreateNetworkClientHandler(ctx)
	n := egressTestIpCount.Add(1)
	connectionId, _, _, _, err := ConnectNetworkClientWithIpFamily(ctx, provider.clientId, fmt.Sprintf("[2001:db8::%x]:1", n), handlerId, 6)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, city.LocationId, &ConnectionLocationScores{ArinQualityVerified: true}), nil)
	capabilityTestHealth(ctx, provider.clientId, 10, nil, capabilityTestPqPositive)
	return provider.clientId
}

// Selector mode keeps the same rule, through the real score export: a fleet
// of three passing dual-stack exits in one network and two exits of their own
// answer a window of three one exit of the fleet, and none once the window
// holds one and the two others cover its open slots. A window of ten that
// holds one, which the three parties cannot fill, is answered the fleet's
// second exit as well, and never a third (the window's shortfall).
func TestFindProviders2SelectModeAnswersOneProviderPerPayoutGroup(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		onlineTestFreshSubscriberCache(t)
		ctx := t.Context()
		city := egressTestCity(ctx, "Payout City", "Payout Region", "United States", "us")
		fleetNetworkId := server.NewId()
		fleetClientIds := []server.Id{}
		for range 3 {
			fleetClientIds = append(fleetClientIds, payoutDiversityTestSelectProvider(ctx, t, fleetNetworkId, city))
		}
		otherClientIds := map[server.Id]bool{}
		for range 2 {
			otherClientIds[payoutDiversityTestSelectProvider(ctx, t, server.NewId(), city)] = true
		}
		egressTestPasses(ctx, t)

		find := func(targetCount int, heldCount int, windowDestinations [][]server.Id) (fleetCount int, otherCount int) {
			clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-diversity-select-test", false, false))
			result, err := FindProviders2(&FindProviders2Args{
				Specs:               egressTestLocationSpec(city),
				Count:               10,
				ForceCount:          true,
				RankMode:            RankModeQuality,
				ExcludeDestinations: windowDestinations,
				WindowDestinations:  windowDestinations,
				Select:              capabilityTestSelect("dualstack", "dualproto", targetCount, heldCount, 1, 0),
			}, clientSession)
			if err != nil || result == nil || result.Select == nil {
				t.Fatalf("selector-mode find providers: %v", err)
			}
			assertEgressTestNoRepeats(t, result.Providers)
			for _, provider := range result.Providers {
				if slices.Contains(fleetClientIds, provider.ClientId) {
					fleetCount += 1
				}
				if otherClientIds[provider.ClientId] {
					otherCount += 1
				}
			}
			return
		}
		if fleetCount, otherCount := find(3, 0, nil); fleetCount != 1 || otherCount != 2 {
			t.Errorf("a selector-mode answer holds %d exits of the fleet and %d of the others, want 1 and 2", fleetCount, otherCount)
		}
		if fleetCount, otherCount := find(3, 1, [][]server.Id{{fleetClientIds[0]}}); fleetCount != 0 || otherCount != 2 {
			t.Errorf("with a fleet exit in the window, a selector-mode answer holds %d exits of the fleet and %d of the others, want 0 and 2", fleetCount, otherCount)
		}
		if fleetCount, otherCount := find(10, 1, [][]server.Id{{fleetClientIds[0]}}); fleetCount != 1 || otherCount != 2 {
			t.Errorf("with a fleet exit in a window of ten, a selector-mode answer holds %d exits of the fleet and %d of the others, want 1 and 2", fleetCount, otherCount)
		}
	})
}

// The rule's arithmetic on one answer, without a database: each party keeps
// at most the limit across the window and the answer, a named provider is
// always answered and counts toward its groups, the caller's own exits
// neither count nor drop, and an exit without a known group stands alone.
func TestLimitProvidersPerPayoutGroupCountsWindowAndAnswer(t *testing.T) {
	callerNetworkId := server.NewId()
	fleetNetworkId := server.NewId()
	windowNetworkId := server.NewId()
	clientPayoutGroups := map[server.Id]providerPayoutGroup{}
	member := func(networkId server.Id, extraKeys ...string) server.Id {
		clientId := server.NewId()
		clientPayoutGroups[clientId] = providerPayoutGroup{
			networkId: networkId,
			keys:      append([]string{"network:" + networkId.String()}, extraKeys...),
		}
		return clientId
	}
	fleet1, fleet2 := member(fleetNetworkId), member(fleetNetworkId)
	named := member(fleetNetworkId)
	coldkey1 := member(server.NewId(), "coldkey:5a5a")
	coldkey2 := member(server.NewId(), "coldkey:5a5a")
	address1 := member(server.NewId(), payoutAddressGroupKey("0x5A5A5a5a5A5a5A5a5a5A5a5a5A5a5a5A5A5A5a5A"))
	address2 := member(server.NewId(), payoutAddressGroupKey("0x5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a"))
	solo := member(server.NewId())
	windowExit, windowSibling := member(windowNetworkId), member(windowNetworkId)
	own1, own2 := member(callerNetworkId), member(callerNetworkId)
	ownInWindow := member(callerNetworkId)
	unknown := server.NewId()

	answer := []server.Id{fleet1, fleet2, coldkey1, coldkey2, address1, address2, solo, windowSibling, own1, own2, named, unknown}
	providers := []*FindProvidersProvider{}
	for _, clientId := range answer {
		providers = append(providers, &FindProvidersProvider{ClientId: clientId})
	}
	keptIds := func(kept []*FindProvidersProvider) []server.Id {
		clientIds := []server.Id{}
		for _, provider := range kept {
			clientIds = append(clientIds, provider.ClientId)
		}
		return clientIds
	}
	window := []server.Id{windowExit, ownInWindow}
	namedClientIds := map[server.Id]bool{named: true}

	for _, c := range []struct {
		maxPerGroup int
		want        []server.Id
	}{
		{maxPerGroup: 1, want: []server.Id{fleet1, coldkey1, address1, solo, own1, own2, named, unknown}},
		{maxPerGroup: 2, want: answer},
	} {
		settings := DefaultEgressIndexSettings()
		settings.MaxProvidersPerPayoutGroup = c.maxPerGroup
		kept, dropped := limitProvidersPerPayoutGroup(providers, namedClientIds, window, callerNetworkId, clientPayoutGroups, settings)
		if got := keptIds(kept); !slices.Equal(got, c.want) {
			t.Errorf("limit %d kept %v, want %v", c.maxPerGroup, got, c.want)
		}
		if dropped != len(answer)-len(c.want) {
			t.Errorf("limit %d dropped %d, want %d", c.maxPerGroup, dropped, len(answer)-len(c.want))
		}
	}
}

// Zero max_providers_per_payout_group in provider.yml is the rule's kill
// switch: off, the pool of the one-per-party test answers every exit, its
// window's party's included.
func TestFindProviders2PayoutRuleOffAnswersEveryExit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestPayoutRuleOff(t)

		locationId := server.NewId()
		fleetNetworkId := server.NewId()
		scores := []*ClientScore{}
		for range 4 {
			scores = append(scores, payoutDiversityTestProvider(ctx, fleetNetworkId))
		}
		windowScore := payoutDiversityTestProvider(ctx, fleetNetworkId)
		scores = append(scores, windowScore)
		writePayoutDiversityTestPool(ctx, t, locationId, scores)

		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-diversity-off-test", false, false))
		result, err := FindProviders2(&FindProviders2Args{
			Specs:               []*ProviderSpec{{LocationId: &locationId}},
			ExcludeDestinations: [][]server.Id{{windowScore.ClientId}},
			WindowDestinations:  [][]server.Id{{windowScore.ClientId}},
		}, clientSession)
		if err != nil || result == nil {
			t.Fatalf("find providers: %v", err)
		}
		if len(result.Providers) != 4 {
			t.Errorf("with the rule off the answer holds %d exits of the fleet, want all 4", len(result.Providers))
		}
	})
}
