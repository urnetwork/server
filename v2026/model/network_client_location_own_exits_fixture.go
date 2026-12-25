package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One target location for tests of the payout diversity rule's exemption of a
// verified caller's own exits (provider_payout_diversity.go), in this package
// and others: three modern exits of the caller's network and one modern exit
// of each of three other networks, natives of both rank modes, published with
// their network_client rows and connection facts as
// Testing_PublishModernRuleFixture publishes its providers.
type Testing_OwnExitsFixture struct {
	LocationId     server.Id
	OwnClientIds   []server.Id
	OtherClientIds []server.Id
}

// Publishes a new fixture for the caller's network, its pages for five minutes.
func Testing_PublishOwnExitsFixture(ctx context.Context, callerNetworkId server.Id) *Testing_OwnExitsFixture {
	score := func(networkId server.Id) *ClientScore {
		validUntil := server.NowUtc().Add(time.Hour)
		return &ClientScore{
			EgressValidUntil:  &validUntil,
			PassesMinimums:    map[string]bool{RankModeQuality: true, RankModeSpeed: true},
			ClientId:          server.NewId(),
			NetworkId:         networkId,
			IpFamilies:        ClientScoreIpFamilyV4,
			Online:            true,
			Modern:            true,
			ReliabilityWeight: 1,
			Scores:            map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			Tiers:             map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			ScaledWeights:     map[string]float32{RankModeQuality: 1, RankModeSpeed: 1},
		}
	}
	fixture := &Testing_OwnExitsFixture{LocationId: server.NewId()}
	scores := []*ClientScore{}
	for range 3 {
		own := score(callerNetworkId)
		fixture.OwnClientIds = append(fixture.OwnClientIds, own.ClientId)
		other := score(server.NewId())
		fixture.OtherClientIds = append(fixture.OtherClientIds, other.ClientId)
		scores = append(scores, own, other)
	}
	testingInsertSubscriberConnectionFacts(ctx, append(append([]server.Id{}, fixture.OwnClientIds...), fixture.OtherClientIds...))
	testingPublishUnionLocation(ctx, fixture.LocationId, scores, nil, 5*time.Minute)
	return fixture
}
