package model

// A unique exit's draw over named locations never climbs out of them through
// find-providers2's location fallback (2026-12-13).

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// F6: a unique exit's draw over named states answers only from them. A list
// of states the score export published without an admitted provider, one of
// them with none in all its cities, gets no exit, never one from their
// country, which find-providers2's location fallback would answer an ordinary
// client from: an exit pinned there would carry the proxy's traffic from
// outside every state it named. A state with supply answers its own.
func TestUniqueExitDrawNeverLeavesItsNamedLocations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		entries := map[server.Id]*locationDirectoryEntry{}
		usId := testing_addFallbackPlace(entries, LocationTypeCountry, "us", nil, nil)
		stateA := testing_addFallbackPlace(entries, LocationTypeRegion, "us", nil, &usId)
		stateB := testing_addFallbackPlace(entries, LocationTypeRegion, "us", nil, &usId)
		stateC := testing_addFallbackPlace(entries, LocationTypeRegion, "us", nil, &usId)
		cityC1 := testing_addFallbackPlace(entries, LocationTypeCity, "us", &stateC, &usId)
		setLocationDirectoryCache(ctx, entries, time.Minute)
		loadLocationDirectory()

		inA, elsewhere := testUniqueExitDrawScore(), testUniqueExitDrawScore()
		testingInsertSubscriberConnectionFacts(ctx, []server.Id{inA.ClientId, elsewhere.ClientId})
		testingPublishUnionLocation(ctx, usId, []*ClientScore{inA, elsewhere}, nil, 5*time.Minute)
		testingPublishUnionLocation(ctx, stateA, []*ClientScore{inA}, nil, 5*time.Minute)
		for _, locationId := range []server.Id{stateB, stateC, cityC1} {
			testingPublishUnionLocation(ctx, locationId, nil, nil, 5*time.Minute)
		}
		clientSession := modernRuleTestSession(ctx, server.NewId())
		draw := func(locationIds ...server.Id) map[server.Id]bool {
			specs := []*ProviderSpec{}
			for _, locationId := range locationIds {
				specs = append(specs, &ProviderSpec{LocationId: &locationId})
			}
			providers, err := findProvidersUniqueExitCandidates(clientSession, specs, nil, 10, "")
			connect.AssertEqual(t, err, nil)
			return modernRuleTestAnswered(providers)
		}

		connect.AssertEqual(t, draw(stateA), modernRuleTestSet(inA.ClientId))
		connect.AssertEqual(t, draw(stateB, stateC), map[server.Id]bool{})
		connect.AssertEqual(t, draw(cityC1), map[server.Id]bool{})
	})
}
