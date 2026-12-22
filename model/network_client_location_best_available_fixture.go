package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Publishes clientIds, providers a test runs itself, as the only exits a
// best-available lookup finds, for tests in this package and others: healthy
// modern natives of both rank modes at the US location, which best available
// reads for a caller whose country is the US or unknown
// (network_client_location_best_available.go). The location is made when the
// test's database has none. Each provider keeps the network_client row and the
// connection its own connect made, and takes the connection facts of a
// reviewed subscriber beside it, as Testing_PublishModernRuleFixture's do.
//
// A lookup reads the pages for ttl; a second call replaces them.
func Testing_PublishBestAvailableExits(ctx context.Context, networkId server.Id, clientIds []server.Id, ttl time.Duration) server.Id {
	location := &Location{
		LocationType: LocationTypeCountry,
		Country:      "United States",
		CountryCode:  "us",
	}
	CreateLocation(ctx, location)
	resetCountryCodeLocationIds()

	scores := []*ClientScore{}
	for _, clientId := range clientIds {
		validUntil := server.NowUtc().Add(ttl)
		scores = append(scores, &ClientScore{
			EgressValidUntil:  &validUntil,
			PassesMinimums:    map[string]bool{RankModeQuality: true, RankModeSpeed: true},
			ClientId:          clientId,
			NetworkId:         networkId,
			IpFamilies:        ClientScoreIpFamilyV4,
			Online:            true,
			Modern:            true,
			ReliabilityWeight: 1,
			Scores:            map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			Tiers:             map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			ScaledWeights:     map[string]float32{RankModeQuality: 1, RankModeSpeed: 1},
		})
	}
	testingInsertSubscriberConnectionFacts(ctx, clientIds)
	testingPublishUnionLocation(ctx, location.CountryLocationId, scores, nil, ttl)
	return location.CountryLocationId
}
