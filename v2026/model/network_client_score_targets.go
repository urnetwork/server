// The pure middle of UpdateClientScores: staged source rows become per-target
// provider maps, each target gets its cache key family, and a target's
// providers encode into its export payload. The source queries, common gates
// and Redis writes stay in UpdateClientScores.
package model

import (
	mathrand "math/rand/v2"

	"github.com/urnetwork/server/v2026"
)

// What the rules of connect/GEOMAP.md §10.3 read about a provider from its
// rollup row, the same in both pool queries.
type clientScoreEgress struct {
	egressIndex   *int
	egressQuality *bool
	// the country of the rollup's location, which the country gate
	// compares with a fresh probe's
	publishedCountryCode *string
}

// One provider/lookback row of either score source query, staged until the
// common gates of the whole cohort are loaded. A location row carries its
// city, region and country ids; a group row carries the distinct groups of
// those three levels.
type clientScoreSourceRow struct {
	score                       *ClientScore
	cityId, regionId, countryId *server.Id
	reputationFailedNames       string
	egress                      *clientScoreEgress
	locationGroup               bool
	locationGroupIds            []server.Id
	// the provider joins no target, so that no search answers it, and is decided and
	// published as any other for a request that names it
	namedOnly bool
}

// The provider maps of one score export, keyed by target and then client.
type clientScoreTargetMaps struct {
	locationClientScores      map[server.Id]map[server.Id]*ClientScore
	locationGroupClientScores map[server.Id]map[server.Id]*ClientScore
	// the rollup of every admitted provider, decided once per provider
	clientIdEgresses map[server.Id]*clientScoreEgress
	// the families of the same providers, the same in every row of one
	clientIdIpFamilies map[server.Id]uint8
	// providers a current hard egress failure keeps out of every target
	hardExcludedClientIds map[server.Id]bool
}

// Moves each staged row into its targets' provider maps, merging a provider's
// lookback rows into one top-level score per target. A provider with a
// current hard egress failure joins no target, nor does one its rows leave to
// requests that name it (namedOnly), but the targets its rows name are still
// created, and every known location group is a target even when no
// row names it. The export then writes an encoded-empty payload for a target
// without admitted providers, so a reader can tell "no providers" from "never
// written" (cache_empty, not cache_missing), and a target that lost its last
// admitted provider stops serving its previous payload instead of keeping it
// until the cache ttl. A location no row names at all is not a target here;
// the export clears one the previous export wrote through the target manifest
// (departedTargets). Rows are cleared as they are consumed so their staging
// references are released early.
func newClientScoreTargetMaps(
	rows []clientScoreSourceRow,
	knownLocationGroupIds []server.Id,
	hardExcluded func(clientId server.Id) bool,
) *clientScoreTargetMaps {
	self := &clientScoreTargetMaps{
		locationClientScores:      map[server.Id]map[server.Id]*ClientScore{},
		locationGroupClientScores: map[server.Id]map[server.Id]*ClientScore{},
		clientIdEgresses:          map[server.Id]*clientScoreEgress{},
		clientIdIpFamilies:        map[server.Id]uint8{},
		hardExcludedClientIds:     map[server.Id]bool{},
	}
	for _, locationGroupId := range knownLocationGroupIds {
		self.locationGroupClientScores[locationGroupId] = map[server.Id]*ClientScore{}
	}

	addClientScore := func(lookbackClientScore *ClientScore, reputationFailedNames string, m map[server.Id]*ClientScore) *ClientScore {
		clientScore, ok := m[lookbackClientScore.ClientId]
		if !ok {
			clientScore = &ClientScore{
				ClientId:              lookbackClientScore.ClientId,
				NetworkId:             lookbackClientScore.NetworkId,
				NetworkOnly:           lookbackClientScore.NetworkOnly,
				ReputationFailedNames: reputationFailedNames,
				IpFamilies:            lookbackClientScore.IpFamilies,
				LookbackClientScores:  map[int]*ClientScore{},
			}
			m[lookbackClientScore.ClientId] = clientScore
		}
		clientScore.LookbackClientScores[lookbackClientScore.LookbackIndex] = lookbackClientScore
		return clientScore
	}

	for i, row := range rows {
		// Release staging references as each row is moved into its target maps.
		rows[i] = clientScoreSourceRow{}
		lookbackClientScore, reputationFailedNames, egress := row.score, row.reputationFailedNames, row.egress
		excluded := hardExcluded(lookbackClientScore.ClientId)
		if excluded {
			self.hardExcludedClientIds[lookbackClientScore.ClientId] = true
		} else {
			self.clientIdEgresses[lookbackClientScore.ClientId] = egress
			self.clientIdIpFamilies[lookbackClientScore.ClientId] = lookbackClientScore.IpFamilies
		}
		joins := !excluded && !row.namedOnly
		if !row.locationGroup {
			cityLocationId, regionLocationId, countryLocationId := row.cityId, row.regionId, row.countryId

			// top-level only; the lookback copies stay nil (see `ClientScore`)
			setLocationIds := func(clientScore *ClientScore) {
				clientScore.CityLocationId = cityLocationId
				clientScore.RegionLocationId = regionLocationId
				clientScore.CountryLocationId = countryLocationId
			}

			// once per distinct location id: a country-only client stores
			// its country id in all three columns (see
			// SetConnectionLocation), and a client belongs in a location's
			// pool once. The per-location map is keyed by client id so a
			// repeat is already absorbed, but going through the set makes
			// the intent explicit and keeps this loop in step with the
			// counting loop in UpdateClientLocations.
			for _, locationId := range distinctIds(
				cityLocationId,
				regionLocationId,
				countryLocationId,
			) {
				clientScores, ok := self.locationClientScores[locationId]
				if !ok {
					clientScores = map[server.Id]*ClientScore{}
					self.locationClientScores[locationId] = clientScores
				}
				if joins {
					setLocationIds(addClientScore(lookbackClientScore, reputationFailedNames, clientScores))
				}
			}
		} else {
			// One provider/lookback row carries every distinct group at
			// its three location levels, including country-only clients.
			for _, locationGroupId := range row.locationGroupIds {
				clientScores, ok := self.locationGroupClientScores[locationGroupId]
				if !ok {
					clientScores = map[server.Id]*ClientScore{}
					self.locationGroupClientScores[locationGroupId] = clientScores
				}
				if joins {
					addClientScore(lookbackClientScore, reputationFailedNames, clientScores)
				}
			}
		}
	}
	return self
}

// One target of the export and its admitted providers, possibly none.
type clientScoreTarget struct {
	id            server.Id
	locationGroup bool
	clientScores  map[server.Id]*ClientScore
}

// Every location and location-group target of the maps, in map order.
func (self *clientScoreTargetMaps) targets() []clientScoreTarget {
	targets := make([]clientScoreTarget, 0, len(self.locationClientScores)+len(self.locationGroupClientScores))
	for locationId, clientScores := range self.locationClientScores {
		targets = append(targets, clientScoreTarget{id: locationId, clientScores: clientScores})
	}
	for locationGroupId, clientScores := range self.locationGroupClientScores {
		targets = append(targets, clientScoreTarget{
			id:            locationGroupId,
			locationGroup: true,
			clientScores:  clientScores,
		})
	}
	return targets
}

// The cache key family of one target in one export mode, for any caller
// location. These are the same key builders the readers use.
func newClientScoreTargetKeys(forceMinimum bool, rankMode RankMode, target clientScoreTarget) clientScoreTargetKeys {
	if target.locationGroup {
		return clientScoreTargetKeys{
			counts: func(callerId server.Id) string {
				return clientScoreLocationGroupCountsKey(forceMinimum, rankMode, target.id, callerId)
			},
			filter: func(callerId server.Id) string {
				return clientScoreLocationGroupFilterKey(forceMinimum, rankMode, target.id, callerId)
			},
			sample: func(callerId server.Id, sampleIndex int) string {
				return clientScoreLocationGroupSampleKey(forceMinimum, rankMode, target.id, callerId, sampleIndex)
			},
			alias: func(callerId server.Id) string {
				return clientScoreLocationGroupAliasKey(forceMinimum, rankMode, target.id, callerId)
			},
			facetCounts: func(callerId server.Id, facet ipFamilyFacet) string {
				return clientScoreLocationGroupFacetCountsKey(forceMinimum, rankMode, target.id, callerId, facet)
			},
			facetSample: func(callerId server.Id, facet ipFamilyFacet, sampleIndex int) string {
				return clientScoreLocationGroupFacetSampleKey(forceMinimum, rankMode, target.id, callerId, facet, sampleIndex)
			},
			modern: func(callerId server.Id) string {
				return clientScoreLocationGroupModernKey(forceMinimum, rankMode, target.id, callerId)
			},
		}
	}
	return clientScoreTargetKeys{
		counts: func(callerId server.Id) string {
			return clientScoreLocationCountsKey(forceMinimum, rankMode, target.id, callerId)
		},
		filter: func(callerId server.Id) string {
			return clientScoreLocationFilterKey(forceMinimum, rankMode, target.id, callerId)
		},
		sample: func(callerId server.Id, sampleIndex int) string {
			return clientScoreLocationSampleKey(forceMinimum, rankMode, target.id, callerId, sampleIndex)
		},
		alias: func(callerId server.Id) string {
			return clientScoreLocationAliasKey(forceMinimum, rankMode, target.id, callerId)
		},
		facetCounts: func(callerId server.Id, facet ipFamilyFacet) string {
			return clientScoreLocationFacetCountsKey(forceMinimum, rankMode, target.id, callerId, facet)
		},
		facetSample: func(callerId server.Id, facet ipFamilyFacet, sampleIndex int) string {
			return clientScoreLocationFacetSampleKey(forceMinimum, rankMode, target.id, callerId, facet, sampleIndex)
		},
		modern: func(callerId server.Id) string {
			return clientScoreLocationModernKey(forceMinimum, rankMode, target.id, callerId)
		},
	}
}

// Shuffles and buckets one list of scores into ClientScoreSampleCount-sized
// samples. Encode on demand so 48 parallel caller-location exporters retain
// at most one sample each, rather than every encoded sample for their current
// provider location. The returned bytes move directly into the 512-item/8MiB
// streaming writer and are cleared after the synchronous Exec.
func splitClientScoreSamples(clientScores []*ClientScore, format clientScorePageFormat, pieces *clientScorePagePieces) (countsBytes []byte, counts []int, encodeSample func(int) []byte) {
	counts, encodeSample = pageClientScoreSamples(clientScores, format, pieces)
	countsBytes = encodeClientScoreGobValue(updateClientScoresPhaseMetrics, counts)
	return
}

// Splits one facet's scores modern first (network_client_score_modern.go):
// the modern providers shuffled and paged, then the others, so every page
// holds one class and the leading modernPageCount pages are the modern ones.
// The counts document lists the page sizes in that order, in the format
// readers before the partition read. The pages are gob.
func splitClientScoreSamplesModernFirst(clientScores []*ClientScore) clientScoreFacetPayload {
	return splitClientScoreSamplesModernFirstInFormat(clientScores, clientScorePageFormatGob, nil)
}

// splitClientScoreSamplesModernFirst with its pages in format, typed scores
// copied from pieces (clientScorePagePieces; nil encodes each in its page).
func splitClientScoreSamplesModernFirstInFormat(clientScores []*ClientScore, format clientScorePageFormat, pieces *clientScorePagePieces) clientScoreFacetPayload {
	modernClientScores := make([]*ClientScore, 0, len(clientScores))
	otherClientScores := make([]*ClientScore, 0, len(clientScores))
	for _, clientScore := range clientScores {
		if clientScore.Modern {
			modernClientScores = append(modernClientScores, clientScore)
		} else {
			otherClientScores = append(otherClientScores, clientScore)
		}
	}
	modernCounts, encodeModernSample := pageClientScoreSamples(modernClientScores, format, pieces)
	otherCounts, encodeOtherSample := pageClientScoreSamples(otherClientScores, format, pieces)
	counts := append(modernCounts, otherCounts...)
	modernPageCount := len(modernCounts)
	return clientScoreFacetPayload{
		countsBytes: encodeClientScoreGobValue(updateClientScoresPhaseMetrics, counts),
		counts:      counts,
		encodeSample: func(i int) []byte {
			if i < modernPageCount {
				return encodeModernSample(i)
			}
			return encodeOtherSample(i - modernPageCount)
		},
		modernPageCount: modernPageCount,
	}
}

// Shuffles one list of scores and buckets it into balanced samples of at most
// ClientScoreSampleCount, encoding each on demand in format, typed scores
// copied from pieces (nil encodes each in its page).
func pageClientScoreSamples(clientScores []*ClientScore, format clientScorePageFormat, pieces *clientScorePagePieces) (counts []int, encodeSample func(int) []byte) {
	mathrand.Shuffle(len(clientScores), func(i int, j int) {
		clientScores[i], clientScores[j] = clientScores[j], clientScores[i]
	})

	n := (len(clientScores) + ClientScoreSampleCount - 1) / ClientScoreSampleCount

	counts = make([]int, n)
	clientsPerSample := 0
	if 0 < n {
		clientsPerSample = (len(clientScores) + n - 1) / n
		for i := range n {
			i0 := i * clientsPerSample
			i1 := min((i+1)*clientsPerSample, len(clientScores))
			counts[i] = i1 - i0
		}
	}
	encodeSample = func(i int) []byte {
		i0 := i * clientsPerSample
		i1 := min((i+1)*clientsPerSample, len(clientScores))
		return encodeClientScorePageWithPieces(updateClientScoresPhaseMetrics, format, clientScores[i0:i1], pieces)
	}
	return
}

// Encodes one target's providers for one export mode: the un-faceted union,
// every family facet, the native facets of a non-forced mode, and the public
// ClientFilter. A non-forced mode also gets every capability facet, union
// and native, from the classified copies of the downgraded providers
// (FP2-PROTOCOL.md §4.4); the filter does not count them. The pages are gob.
func exportClientScores(forceMinimum bool, rankMode RankMode, s map[server.Id]*ClientScore) clientScoreExportPayload {
	return exportClientScoresInFormat(forceMinimum, rankMode, s, clientScorePageFormatGob)
}

// exportClientScores with its pages in format
// (network_client_score_page_codec.go). The counts, filter and partition
// documents stay gob in either format.
func exportClientScoresInFormat(forceMinimum bool, rankMode RankMode, s map[server.Id]*ClientScore, format clientScorePageFormat) clientScoreExportPayload {
	return exportClientScoresWithPieces(forceMinimum, rankMode, s, format, nil)
}

// exportClientScoresInFormat with the typed scores copied from pieces, the
// encoded scores of the current target visit (clientScorePagePieces). A nil
// pieces encodes every score in each of its pages.
func exportClientScoresWithPieces(forceMinimum bool, rankMode RankMode, s map[server.Id]*ClientScore, format clientScorePageFormat, pieces *clientScorePagePieces) clientScoreExportPayload {
	mapSpan := updateClientScoresPhaseMetrics.start(updateClientScoresPhaseTargetMap)
	defer mapSpan.finish()
	clientScores := []*ClientScore{}
	facetClientScores := map[ipFamilyFacet][]*ClientScore{}
	nativeFacetClientScores := map[ipFamilyFacet][]*ClientScore{}
	capabilityFacetClientScores := map[ipFamilyFacet][]*ClientScore{}
	nativeCapabilityFacetClientScores := map[ipFamilyFacet][]*ClientScore{}
	publicCount := 0
	publicNetReliabilityWeight := float64(0)
	publicModernCount := 0
	publicModernNetReliabilityWeight := float64(0)
	for _, clientScore := range s {
		if classified := clientScore.capabilityCopy; !forceMinimum && classified != nil {
			if facet, ok := clientScoreCapabilityFacetOf(classified.capabilityClass()); ok {
				if classified.PassesMinimums[rankMode] {
					nativeCapabilityFacetClientScores[facet] = append(nativeCapabilityFacetClientScores[facet], classified)
				}
				if classified.PassesMinimums[rankMode] || classified.Online {
					capabilityFacetClientScores[facet] = append(capabilityFacetClientScores[facet], classified)
				}
			}
		}
		if !forceMinimum && clientScore.PassesMinimums[rankMode] {
			facet := clientScore.ipFamilyFacet()
			nativeFacetClientScores[facet] = append(nativeFacetClientScores[facet], clientScore)
		}
		// an online provider sits in both modes' samples, native to
		// neither: FindProviders2 borrows from it last
		if clientScore.PassesMinimums[rankMode] || clientScore.Online || forceMinimum {
			clientScores = append(clientScores, clientScore)
			facet := clientScore.ipFamilyFacet()
			facetClientScores[facet] = append(facetClientScores[facet], clientScore)
			if !clientScore.NetworkOnly {
				publicCount += 1
				publicNetReliabilityWeight += clientScore.ReliabilityWeight
				if clientScore.Modern {
					publicModernCount += 1
					publicModernNetReliabilityWeight += clientScore.ReliabilityWeight
				}
			}
		}
	}

	// the samples above carry Network-only providers too -- FindProviders2
	// filters them per request against the caller's network -- but the
	// ClientFilter does not. It is read only by loadLocationSupplies, which
	// decides whether the location lists publish a location to every user,
	// and its `Stable` flag. That is a public surface, so like the provider
	// count in UpdateClientLocations it counts only providers a stranger can
	// reach: a location whose only supply is network-only is not stable, and
	// with zero public providers it reports no providers at all. The modern
	// count is the same population's modern providers, the only supply the
	// lists publish (locationSupply.listed).
	filter := &ClientFilter{
		Count:                      publicCount,
		NetReliabilityWeight:       publicNetReliabilityWeight,
		ModernCount:                publicModernCount,
		ModernNetReliabilityWeight: publicModernNetReliabilityWeight,
		ModernCounted:              true,
	}

	payload := clientScoreExportPayload{
		facets: map[ipFamilyFacet]clientScoreFacetPayload{},
	}
	updateClientScoresPhaseMetrics.addWork(updateClientScoresPhaseTargetMap, len(s), 0)
	mapSpan.finish()
	payload.countsBytes, payload.counts, payload.encodeSample = splitClientScoreSamples(clientScores, format, pieces)
	// the facets, native and union, are partitioned modern first; the
	// un-faceted union is read only from exporters that predate the facets
	if !forceMinimum {
		payload.nativeFacets = map[ipFamilyFacet]clientScoreFacetPayload{}
		for _, facet := range ipFamilyFacets {
			payload.nativeFacets[facet] = splitClientScoreSamplesModernFirstInFormat(nativeFacetClientScores[facet], format, pieces)
		}
	}
	// every facet, an empty one included: see the key layout comment
	for _, facet := range ipFamilyFacets {
		payload.facets[facet] = splitClientScoreSamplesModernFirstInFormat(facetClientScores[facet], format, pieces)
	}
	if !forceMinimum {
		payload.capabilityFacets = map[ipFamilyFacet]clientScoreFacetPayload{}
		payload.nativeCapabilityFacets = map[ipFamilyFacet]clientScoreFacetPayload{}
		for _, facet := range clientScoreCapabilityFacets {
			payload.capabilityFacets[facet] = splitClientScoreSamplesModernFirstInFormat(capabilityFacetClientScores[facet], format, pieces)
			payload.nativeCapabilityFacets[facet] = splitClientScoreSamplesModernFirstInFormat(nativeCapabilityFacetClientScores[facet], format, pieces)
		}
	}

	payload.filterBytes = encodeClientScoreGobValue(updateClientScoresPhaseMetrics, filter)

	return payload
}
