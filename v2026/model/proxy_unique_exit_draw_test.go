package model

// What a residential-locked unique exit's draw reads from find-providers2
// (2026-12-13): it reaches the lock's rare Online-only members past the
// union's row allowance.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A modern Online member that is no mode's native, as the score export
// writes one.
func testUniqueExitDrawScore() *ClientScore {
	validUntil := server.NowUtc().Add(time.Hour)
	return &ClientScore{
		EgressValidUntil:  &validUntil,
		PassesMinimums:    map[string]bool{RankModeQuality: false, RankModeSpeed: false},
		ClientId:          server.NewId(),
		NetworkId:         server.NewId(),
		IpFamilies:        ClientScoreIpFamilyV4,
		Online:            true,
		Modern:            true,
		ReliabilityWeight: 1,
		Scores:            map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
		Tiers:             map[string]int{RankModeQuality: 0, RankModeSpeed: 0},
		ScaledWeights:     map[string]float32{RankModeQuality: 1, RankModeSpeed: 1},
	}
}

// testingPublishUnionLocation with every score modern and its pages as the
// score export writes them, each of at most ClientScoreSampleCount rows, in
// the given order: modernPages[i] is the i-th page.
func testPublishModernUnionPages(ctx context.Context, locationId server.Id, modernPages [][]*ClientScore, ttl time.Duration) {
	scores := []*ClientScore{}
	for _, page := range modernPages {
		if ClientScoreSampleCount < len(page) {
			panic("a page holds at most ClientScoreSampleCount rows")
		}
		scores = append(scores, page...)
	}
	testingInsertNetworkClients(ctx, scores)
	encode := func(value any) []byte {
		b := bytes.NewBuffer(nil)
		server.Raise(gob.NewEncoder(b).Encode(value))
		return b.Bytes()
	}
	pages := [][]byte{}
	counts := []int{}
	modernPageChecksums := [][sha256.Size]byte{}
	for _, page := range modernPages {
		encoded := encode(page)
		pages = append(pages, encoded)
		counts = append(counts, len(page))
		modernPageChecksums = append(modernPageChecksums, sha256.Sum256(encoded))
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
	callerLocationIds := []server.Id{{}}
	for _, countryLocationId := range countryCodeLocationIds() {
		callerLocationIds = append(callerLocationIds, countryLocationId)
	}
	server.Redis(ctx, func(r server.RedisClient) {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, callerLocationId := range callerLocationIds {
				pipe := r.Pipeline()
				pipe.Set(ctx, clientScoreLocationCountsKey(false, rankMode, locationId, callerLocationId), countsBytes, ttl)
				for index, page := range pages {
					pipe.Set(ctx, clientScoreLocationSampleKey(false, rankMode, locationId, callerLocationId, index), page, ttl)
				}
				for _, facet := range facets {
					if facet != ipFamilyFacetV4Only {
						pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, locationId, callerLocationId, facet), emptyCountsBytes, ttl)
						continue
					}
					pipe.Set(ctx, clientScoreLocationFacetCountsKey(false, rankMode, locationId, callerLocationId, facet), countsBytes, ttl)
					for index, page := range pages {
						pipe.Set(ctx, clientScoreLocationFacetSampleKey(false, rankMode, locationId, callerLocationId, facet, index), page, ttl)
					}
				}
				pipe.Set(ctx, clientScoreLocationModernKey(false, rankMode, locationId, callerLocationId), partitionBytes, ttl)
				_, err := pipe.Exec(ctx)
				server.Raise(err)
			}
		}
		server.Raise(r.SAdd(ctx, providerHardExclusionsKey, providerHardExclusionsReadyMember).Err())
	})
}

// F5, the draw's depth: a residential-locked draw must reach every member of
// its location the lock admits. 30 residential Online-only members sit one to
// a page among 20,170 others, in 101 pages of 200 rows; the draw of 128 the
// allocator makes returns all 30. Before the fix the lock was applied after
// the Online union's row allowance, about 2,500 rows for a draw of 128, so a
// draw read at most 13 of the 30 pages that hold one, and the rest of the
// location's residential supply was never offered.
func TestUniqueExitResidentialDrawReachesEveryAdmittedOnlineMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		residential := map[server.Id]bool{}
		pages := [][]*ClientScore{}
		for i := range 101 {
			page := []*ClientScore{}
			for j := range ClientScoreSampleCount {
				score := testUniqueExitDrawScore()
				if i < 30 && j == 0 {
					residential[score.ClientId] = true
				}
				page = append(page, score)
			}
			pages = append(pages, page)
		}
		testPublishModernUnionPages(ctx, locationId, pages, 5*time.Minute)
		defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
			admitted := map[server.Id]bool{}
			for _, clientId := range clientIds {
				if residential[clientId] {
					admitted[clientId] = true
				}
			}
			return admitted, nil
		})()

		settings := DefaultUniqueExitSettings()
		providers, err := findProvidersUniqueExitCandidates(
			modernRuleTestSession(ctx, server.NewId()),
			[]*ProviderSpec{{LocationId: &locationId}},
			nil,
			settings.CandidateCount,
			ExitClassResidential,
		)
		connect.AssertEqual(t, err, nil)
		answered := modernRuleTestAnswered(providers)
		if !maps.Equal(answered, residential) {
			t.Fatalf("the locked draw answered %d providers, %d of them residential, of the location's %d residential members", len(answered), len(slices.DeleteFunc(slices.Collect(maps.Keys(answered)), func(clientId server.Id) bool { return !residential[clientId] })), len(residential))
		}
	})
}
