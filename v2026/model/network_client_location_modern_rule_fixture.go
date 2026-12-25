package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One target location for tests of the modern rule
// (network_client_location_modern_rule.go), in this package and others: four
// v4-only providers, each in every rank mode's non-forced union pages, a
// modern and a non-modern one of each kind:
//   - a native of both Quality and Speed;
//   - an Online member that is neither.
//
// A lookup answers the two modern ones, the native at tier 0 and the Online
// member in the Online band; a request straight to FindProviders2 without
// require_modern_provider answers all four, the modern ones of each band
// first.
type Testing_ModernRuleFixture struct {
	LocationId              server.Id
	ModernNativeClientId    server.Id
	ModernOnlineClientId    server.Id
	NonModernNativeClientId server.Id
	NonModernOnlineClientId server.Id
}

// The fixture's modern providers.
func (self *Testing_ModernRuleFixture) ModernClientIds() []server.Id {
	return []server.Id{self.ModernNativeClientId, self.ModernOnlineClientId}
}

// The fixture's providers that are not modern.
func (self *Testing_ModernRuleFixture) NonModernClientIds() []server.Id {
	return []server.Id{self.NonModernNativeClientId, self.NonModernOnlineClientId}
}

// Publishes a new fixture, its pages for five minutes, with the connection
// facts a reviewed subscriber has, as Testing_PublishQualityPoolFixture does.
func Testing_PublishModernRuleFixture(ctx context.Context) *Testing_ModernRuleFixture {
	score := func(native bool, modern bool) *ClientScore {
		validUntil := server.NowUtc().Add(time.Hour)
		return &ClientScore{
			EgressValidUntil:  &validUntil,
			PassesMinimums:    map[string]bool{RankModeQuality: native, RankModeSpeed: native},
			ClientId:          server.NewId(),
			NetworkId:         server.NewId(),
			IpFamilies:        ClientScoreIpFamilyV4,
			Online:            true,
			Modern:            modern,
			ReliabilityWeight: 1,
			Scores:            map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			Tiers:             map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
			ScaledWeights:     map[string]float32{RankModeQuality: 1, RankModeSpeed: 1},
		}
	}
	modernNative := score(true, true)
	modernOnline := score(false, true)
	nonModernNative := score(true, false)
	nonModernOnline := score(false, false)
	fixture := &Testing_ModernRuleFixture{
		LocationId:              server.NewId(),
		ModernNativeClientId:    modernNative.ClientId,
		ModernOnlineClientId:    modernOnline.ClientId,
		NonModernNativeClientId: nonModernNative.ClientId,
		NonModernOnlineClientId: nonModernOnline.ClientId,
	}
	testingInsertSubscriberConnectionFacts(ctx, append(fixture.ModernClientIds(), fixture.NonModernClientIds()...))
	testingPublishUnionLocation(ctx, fixture.LocationId, []*ClientScore{modernNative, modernOnline}, []*ClientScore{nonModernNative, nonModernOnline}, 5*time.Minute)
	return fixture
}

// Creates a provider of networkId with both provide keys, as a named lookup
// reads one: measured modern, or measured negotiating a classical session
// with resizable windows, which is not modern. Returns its client id.
func Testing_CreateNamedProvider(ctx context.Context, networkId server.Id, modern bool) server.Id {
	clientId := server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "modern-rule-test", "test")
	SetProvide(ctx, clientId, map[ProvideMode][]byte{
		ProvideModePublic:  []byte("public-secret"),
		ProvideModeNetwork: []byte("network-secret"),
	})
	keyExchange := "X25519"
	if modern {
		keyExchange = "X25519MLKEM768"
	}
	server.Raise(RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{
		E2eNegotiated:             true,
		KeyExchange:               keyExchange,
		PostQuantum:               modern,
		WindowAdvertised:          true,
		MaxReceiveWindowByteCount: 4 * 1024 * 1024,
		ObservedAt:                server.NowUtc(),
	}))
	return clientId
}

// The network_client row of each score's provider, as every provider has
// one: its client id and the score's network, or a network of its own for a
// score that names none. The payout diversity rule reads an exit's party from
// this row (provider_payout_diversity.go), and holds an exit without one as
// unverified, of which an answer takes one and a window two.
func testingInsertNetworkClients(ctx context.Context, scores []*ClientScore) {
	if len(scores) == 0 {
		return
	}
	clientIds := make([]server.Id, 0, len(scores))
	networkIds := make([]server.Id, 0, len(scores))
	for _, score := range scores {
		networkId := score.NetworkId
		if networkId == (server.Id{}) {
			networkId = server.NewId()
		}
		clientIds = append(clientIds, score.ClientId)
		networkIds = append(networkIds, networkId)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client (client_id, network_id)
			SELECT client_id, network_id
			FROM unnest($1::uuid[], $2::uuid[]) AS provider (client_id, network_id)
			ON CONFLICT (client_id) DO NOTHING
		`, clientIds, networkIds))
	})
}

// The connection facts of a reviewed subscriber, which the Quality guard
// requires of a Quality native.
func testingInsertSubscriberConnectionFacts(ctx context.Context, clientIds []server.Id) {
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
}

// Writes one location's non-forced union pages for both rank modes and every
// caller country, as the score export's union reader reads them: the
// un-faceted set, and the v4-only family facet (every score is v4-only) with
// the other facets empty, each holding the modern scores' page first and then
// the others' page, an empty one left out. Each payload's modern partition
// document (FP2-MODERN.md) names the leading modern page by its checksum, so a
// request that requires modern providers reads it. With the hard-exclusion set
// ready, and each provider's network_client row (testingInsertNetworkClients).
func testingPublishUnionLocation(ctx context.Context, locationId server.Id, modernScores []*ClientScore, otherScores []*ClientScore, ttl time.Duration) {
	testingInsertNetworkClients(ctx, append(append([]*ClientScore{}, modernScores...), otherScores...))
	encode := func(value any) []byte {
		b := bytes.NewBuffer(nil)
		server.Raise(gob.NewEncoder(b).Encode(value))
		return b.Bytes()
	}
	pages := [][]byte{}
	counts := []int{}
	modernPageChecksums := [][sha256.Size]byte{}
	if 0 < len(modernScores) {
		page := encode(modernScores)
		pages = append(pages, page)
		counts = append(counts, len(modernScores))
		modernPageChecksums = append(modernPageChecksums, sha256.Sum256(page))
	}
	if 0 < len(otherScores) {
		pages = append(pages, encode(otherScores))
		counts = append(counts, len(otherScores))
	}
	countsBytes := encode(counts)
	emptyCountsBytes := encode([]int{})

	facets := append(append([]ipFamilyFacet{}, ipFamilyFacets...), clientScoreCapabilityFacets...)
	partition := clientScoreModernPartition{
		Generation: server.NewId().String(),
		Facets:     map[ipFamilyFacet]clientScoreModernPartitionFacet{},
	}
	for _, facet := range facets {
		if facet == ipFamilyFacetV4Only {
			partition.Facets[facet] = clientScoreModernPartitionFacet{
				CountsChecksum:      sha256.Sum256(countsBytes),
				ModernPageChecksums: modernPageChecksums,
			}
		} else {
			partition.Facets[facet] = clientScoreModernPartitionFacet{
				CountsChecksum: sha256.Sum256(emptyCountsBytes),
			}
		}
	}
	partitionBytes := encode(partition)

	// every caller country, and a caller with none
	callerLocationIds := []server.Id{{}}
	for _, countryLocationId := range countryCodeLocationIds() {
		callerLocationIds = append(callerLocationIds, countryLocationId)
	}
	server.Redis(ctx, func(r server.RedisClient) {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, callerLocationId := range callerLocationIds {
				server.Raise(r.Set(ctx, clientScoreLocationCountsKey(false, rankMode, locationId, callerLocationId), countsBytes, ttl).Err())
				for index, page := range pages {
					server.Raise(r.Set(ctx, clientScoreLocationSampleKey(false, rankMode, locationId, callerLocationId, index), page, ttl).Err())
				}
				for _, facet := range facets {
					if facet != ipFamilyFacetV4Only {
						server.Raise(r.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, locationId, callerLocationId, facet), emptyCountsBytes, ttl).Err())
						continue
					}
					server.Raise(r.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, locationId, callerLocationId, facet), countsBytes, ttl).Err())
					for index, page := range pages {
						server.Raise(r.Set(ctx, clientScoreLocationFacetSampleKey(false, rankMode, locationId, callerLocationId, facet, index), page, ttl).Err())
					}
				}
				server.Raise(r.Set(ctx, clientScoreLocationModernKey(false, rankMode, locationId, callerLocationId), partitionBytes, ttl).Err())
			}
		}
		server.Raise(r.SAdd(ctx, providerHardExclusionsKey, providerHardExclusionsReadyMember).Err())
	})
}
