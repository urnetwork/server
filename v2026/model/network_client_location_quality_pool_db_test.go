package model

import (
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One answer of the fixture's location, as a caller in a new network asks:
// legacy mode, or selector mode as a hosted proxy's windows ask (ipv4 and
// dualproto).
func qualityPoolTestFind(t testing.TB, fixture *Testing_QualityPoolFixture, rankMode RankMode, count int, excluded bool, selected bool) []*FindProvidersProvider {
	t.Helper()
	args := &FindProviders2Args{
		Specs:              []*ProviderSpec{{LocationId: &fixture.LocationId}},
		RankMode:           rankMode,
		Count:              count,
		ForceCount:         true,
		ExcludeQualityPool: excluded,
	}
	if selected {
		ip, protocol, targetCount := ProviderCapabilityIpIpv4, ProviderCapabilityProtocolDualproto, count
		args.Select = &FindProviders2Select{Ip: &ip, Protocol: &protocol, TargetCount: &targetCount}
	}
	clientSession := testingCreateProviderSearchSession(t.Context(), session.NewByJwt(server.NewId(), server.NewId(), "quality-pool-test", false, false))
	result, err := FindProviders2(args, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Providers
}

// The answer's client ids and tiers, in its order.
func qualityPoolTestAnswer(providers []*FindProvidersProvider) ([]server.Id, []int) {
	clientIds, tiers := []server.Id{}, []int{}
	for _, provider := range providers {
		clientIds = append(clientIds, provider.ClientId)
		tiers = append(tiers, provider.Tier)
	}
	return clientIds, tiers
}

// A request that excludes the Quality pool (owner, 2026-12-09: "non-pro users
// only get speed pool") is answered from the Speed pool and then the Online
// union, in both modes: its quality request takes the Speed native first and
// never the Quality native in a native or borrowed band, and its speed request
// borrows no Quality native. The Quality native is still an online member,
// drawn in the Online band by its weight like any other. A request that keeps
// the pool, a UR Pro caller's, is answered exactly as before: Quality, then
// Speed at the backfill offset, then Online at twice it.
func TestFindProviders2WithoutTheQualityPoolFillsSpeedThenOnline(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture, restore := Testing_PublishQualityPoolFixture(t.Context())
		defer restore()
		offset := egressTestBackfillOffset()
		quality, speed, online := fixture.QualityClientId, fixture.SpeedClientId, fixture.OnlineClientId

		for _, selected := range []bool{false, true} {
			for _, c := range []struct {
				name     string
				rankMode RankMode
				excluded bool
				count    int
				wantIds  []server.Id
				wantTier []int
			}{
				// the Quality pool kept: today's order
				{name: "quality with the pool", rankMode: RankModeQuality, count: 3, wantIds: []server.Id{quality, speed, online}, wantTier: []int{0, offset, 2 * offset}},
				{name: "default with the pool", rankMode: "", count: 1, wantIds: []server.Id{quality}, wantTier: []int{0}},
				{name: "speed with the pool", rankMode: RankModeSpeed, count: 3, wantIds: []server.Id{speed, quality, online}, wantTier: []int{0, offset, 2 * offset}},
				// the Quality pool excluded: Speed, then Online
				{name: "quality without the pool", rankMode: RankModeQuality, excluded: true, count: 3, wantIds: []server.Id{speed, online, quality}, wantTier: []int{0, 2 * offset, 2 * offset}},
				{name: "default without the pool", rankMode: "", excluded: true, count: 1, wantIds: []server.Id{speed}, wantTier: []int{0}},
				{name: "speed without the pool", rankMode: RankModeSpeed, excluded: true, count: 3, wantIds: []server.Id{speed, online, quality}, wantTier: []int{0, 2 * offset, 2 * offset}},
				{name: "two without the pool", rankMode: RankModeQuality, excluded: true, count: 2, wantIds: []server.Id{speed, online}, wantTier: []int{0, 2 * offset}},
			} {
				providers := qualityPoolTestFind(t, fixture, c.rankMode, c.count, c.excluded, selected)
				clientIds, tiers := qualityPoolTestAnswer(providers)
				if !slices.Equal(clientIds, c.wantIds) || !slices.Equal(tiers, c.wantTier) {
					t.Fatalf("select=%t %s: answered %v at tiers %v, want %v at tiers %v (quality %s, speed %s, online %s)",
						selected, c.name, clientIds, tiers, c.wantIds, c.wantTier, quality, speed, online)
				}
			}
		}
	})
}
