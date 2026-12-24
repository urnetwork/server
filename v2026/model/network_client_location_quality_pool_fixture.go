package model

import (
	"context"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
)

// One target location for tests of the Quality pool rule
// (network_client_location_quality_pool.go), in this package and others. The
// non-forced union pages of both rank modes, un-faceted for a
// request without select and in the v4-only facet for one with it, hold three
// v4-only providers, each with the connection facts the Quality guard reads:
//   - a Quality native that is not a Speed native;
//   - a Speed native that is not a Quality native;
//   - an Online member that is neither.
//
// The Online member has the largest reliability weight and the Quality native
// the smallest, so an Online draw takes the Online member first. All three are
// modern, on a modern page, so a lookup, which requires modern providers
// (FindProviders2ForLookup), answers them as a request without the
// requirement does.
type Testing_QualityPoolFixture struct {
	LocationId      server.Id
	QualityClientId server.Id
	SpeedClientId   server.Id
	OnlineClientId  server.Id
}

// Publishes a new fixture, its pages for five minutes, under subscriber policy
// two as the Quality guard reads it and with the guard's budget for tests, so
// a slow database cannot turn a member away. The returned function restores
// the provider configuration and the budget.
func Testing_PublishQualityPoolFixture(ctx context.Context) (*Testing_QualityPoolFixture, func()) {
	config := map[string]any{}
	if resource, err := server.Config.SimpleResource(providerConfigResourceName); err == nil && resource != nil {
		if parsed, err := resource.ParseE(); err == nil && parsed != nil {
			config = parsed
		}
	}
	config["subscriber_quality_policy_version"] = 2
	encodedConfig, err := yaml.Marshal(config)
	server.Raise(err)
	restoreConfig := server.Config.PushSimpleResource(providerConfigResourceName, encodedConfig)
	restoreTimeout := Testing_SetProviderQualityValidationTimeout(testingProviderQualityValidationTimeout)
	restore := func() {
		restoreTimeout()
		restoreConfig()
	}

	score := func(quality bool, speed bool, reliabilityWeight float64) *ClientScore {
		validUntil := server.NowUtc().Add(time.Hour)
		return &ClientScore{
			EgressValidUntil:  &validUntil,
			PassesMinimums:    map[string]bool{RankModeQuality: quality, RankModeSpeed: speed},
			ClientId:          server.NewId(),
			NetworkId:         server.NewId(),
			IpFamilies:        ClientScoreIpFamilyV4,
			Online:            true,
			Modern:            true,
			ReliabilityWeight: reliabilityWeight,
			Scores:            map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			Tiers:             map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			ScaledWeights:     map[string]float32{RankModeQuality: 1, RankModeSpeed: 1},
		}
	}
	quality := score(true, false, 1)
	speed := score(false, true, 2)
	online := score(false, false, 3)
	scores := []*ClientScore{quality, speed, online}
	fixture := &Testing_QualityPoolFixture{
		LocationId:      server.NewId(),
		QualityClientId: quality.ClientId,
		SpeedClientId:   speed.ClientId,
		OnlineClientId:  online.ClientId,
	}
	testingInsertSubscriberConnectionFacts(ctx, []server.Id{quality.ClientId, speed.ClientId, online.ClientId})
	testingPublishUnionLocation(ctx, fixture.LocationId, scores, nil, 5*time.Minute)
	return fixture, restore
}
