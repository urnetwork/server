package model

import (
	"bytes"
	"context"
	"encoding/gob"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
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
// the smallest, so an Online draw takes the Online member first.
type Testing_QualityPoolFixture struct {
	LocationId      server.Id
	QualityClientId server.Id
	SpeedClientId   server.Id
	OnlineClientId  server.Id
}

// Publishes a new fixture, its pages for five minutes, under subscriber policy
// two as the Quality guard reads it. The returned function restores the
// provider configuration.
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
	restore := server.Config.PushSimpleResource(providerConfigResourceName, encodedConfig)

	score := func(quality bool, speed bool, reliabilityWeight float64) *ClientScore {
		validUntil := server.NowUtc().Add(time.Hour)
		return &ClientScore{
			EgressValidUntil:  &validUntil,
			PassesMinimums:    map[string]bool{RankModeQuality: quality, RankModeSpeed: speed},
			ClientId:          server.NewId(),
			NetworkId:         server.NewId(),
			IpFamilies:        ClientScoreIpFamilyV4,
			Online:            true,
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

	// the connection facts of a reviewed subscriber, which the Quality guard
	// requires of a Quality native
	clientIds := []server.Id{quality.ClientId, speed.ClientId, online.ClientId}
	handlerId := CreateNetworkClientHandler(ctx)
	factLocationId := server.NewId()
	connectTime := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_connection
				(client_id, connection_id, connect_time, connection_host, connection_service, connection_block, handler_id)
			SELECT id, id, $3::timestamp, 'synthetic', 'synthetic', 'synthetic', $2::uuid
			FROM unnest($1::uuid[]) AS id
			ON CONFLICT (connection_id) DO NOTHING
		`, clientIds, handlerId, connectTime))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_location
				(client_id, connection_id, city_location_id, region_location_id, country_location_id, arin_quality_verified, arin_quality_write_token)
			SELECT id, id, $2::uuid, $2::uuid, $2::uuid, true, id
			FROM unnest($1::uuid[]) AS id
			ON CONFLICT (connection_id) DO NOTHING
		`, clientIds, factLocationId))
	})

	encode := func(value any) []byte {
		b := bytes.NewBuffer(nil)
		server.Raise(gob.NewEncoder(b).Encode(value))
		return b.Bytes()
	}
	// every caller country, and a caller with none
	callerLocationIds := []server.Id{{}}
	for _, countryLocationId := range countryCodeLocationIds() {
		callerLocationIds = append(callerLocationIds, countryLocationId)
	}
	facets := append(append([]ipFamilyFacet{}, ipFamilyFacets...), clientScoreCapabilityFacets...)
	ttl := 5 * time.Minute
	server.Redis(ctx, func(r server.RedisClient) {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, callerLocationId := range callerLocationIds {
				server.Raise(r.Set(ctx, clientScoreLocationCountsKey(false, rankMode, fixture.LocationId, callerLocationId), encode([]int{len(scores)}), ttl).Err())
				server.Raise(r.Set(ctx, clientScoreLocationSampleKey(false, rankMode, fixture.LocationId, callerLocationId, 0), encode(scores), ttl).Err())
				for _, facet := range facets {
					if facet != ipFamilyFacetV4Only {
						server.Raise(r.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, fixture.LocationId, callerLocationId, facet), encode([]int{}), ttl).Err())
						continue
					}
					server.Raise(r.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, fixture.LocationId, callerLocationId, facet), encode([]int{len(scores)}), ttl).Err())
					server.Raise(r.Set(ctx, clientScoreLocationFacetSampleKey(false, rankMode, fixture.LocationId, callerLocationId, facet, 0), encode(scores), ttl).Err())
				}
			}
		}
		server.Raise(r.SAdd(ctx, providerHardExclusionsKey, providerHardExclusionsReadyMember).Err())
	})
	return fixture, restore
}
