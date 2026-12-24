package work

import (
	"cmp"
	"slices"

	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// The light-speed check of where providers are listed (connect/GEOMAP.md
// §5.9; owner 2026-12-21: flag and metric only). A round trip of r ms puts a
// provider within c·r/2 of the extender it pinged, LightBoundKmPerMs·r -- no
// path is faster than light in vacuum, and queues, detours and access delay
// only lengthen it. When every city of the country a provider is listed in
// is farther than that from the extender, past the extender's own genesis
// radius and LightBoundSlackKm (a provider may sit away from its country's
// nearest city), the listed country is impossible from that extender. It is
// flagged when at least LightBoundMinExtenders independent extenders rule it
// out -- extenders whose geneses are LightBoundIndependentKm apart, so one
// misplaced host, or several on one lookup's place, cannot flag alone -- and
// none of those extenders is suspect: an extender that rules out the listed
// country of at least LightBoundSuspectMinProviders providers, and of at
// least LightBoundSuspectShare of those that pinged it, is more likely
// misplaced itself than right about them all.
//
// A flag moves no provider and excludes none from anything: the derivation
// publishes as it would without it. It is recorded with the run, counted on
// the dashboard by listed country and the country of the provider's closest
// extender, and the flagged providers are kept for an operator to look at
// (model.SetDeriveLightBoundFlags). Acting on it is an owner decision.
//
// The round trip is each pair's term as the derivation aggregated it: the
// least of the pair's samples (solve.EdgeAggregateMin, the default), the one
// nearest the wire. Pure.

// The closest country of a flag whose closest extender's genesis names no
// country.
const deriveLightBoundUnknownCountry = "unknown"

// One provider the check flagged.
type deriveLightBoundFlag struct {
	nodeId string
	// lower case
	listedCountryCode  string
	closestCountryCode string
	// the independent extenders that rule the listed country out
	extenders int
	// the least round trip of all the provider's pings
	leastRttMs float64
}

// What one check found.
type deriveLightBound struct {
	// the providers with a listed country and a ping to an extender with a
	// genesis, which the check could test
	tested int
	// ordered by node id
	flags []*deriveLightBoundFlag
	// the extenders left out as suspect, ordered
	suspectExtenders []string
	// the flags by listed and closest country, most first, at most
	// LightBoundMaxLabelPairs pairs and the rest as other/other
	counts []model.DeriveLightBoundCount
}

// One provider's ping toward one extender, as the check reads it.
type deriveLightBoundPair struct {
	extenderNodeId string
	rttMs          float64
	// the extender is farther from every city of the listed country than
	// light reaches in the round trip
	falsified bool
}

// Checks every provider's listed country against its pings (see above).
// countryDistanceKm is the distance from a point to the nearest city of a
// country, false for a country with no city (geo.PlaceContainment).
func checkLightBound(
	terms []solve.Term,
	nodeKeys map[string]deriveNodeKey,
	geneses map[string]*deriveGenesis,
	countryDistanceKm func(p solve.LatLon, countryCode string) (float64, bool),
	jobSettings *DeriveLocationsSettings,
) *deriveLightBound {
	providerPairs := map[string][]deriveLightBoundPair{}
	providerListed := map[string]string{}
	// per extender, the providers it was pinged by and those it rules out;
	// one term per ordered pair, so each counts distinct providers
	extenderTested := map[string]int{}
	extenderFalsified := map[string]int{}
	for _, term := range terms {
		providerKey, ok := nodeKeys[term.Source]
		if !ok || providerKey.nodeKind != model.DerivedLocationNodeKindProvider {
			continue
		}
		extenderKey, ok := nodeKeys[term.Target]
		if !ok || extenderKey.nodeKind != model.DerivedLocationNodeKindExtender {
			continue
		}
		providerGenesis, ok := geneses[term.Source]
		if !ok {
			continue
		}
		extenderGenesis, ok := geneses[term.Target]
		if !ok {
			continue
		}
		listed, _, ok := providerGenesis.listingCountryCode(providerKey.nodeKind)
		if !ok || listed == "" {
			continue
		}
		pair := deriveLightBoundPair{
			extenderNodeId: term.Target,
			rttMs:          term.RttMs,
		}
		if distanceKm, ok := countryDistanceKm(extenderGenesis.position, listed); ok {
			reachKm := jobSettings.LightBoundKmPerMs*term.RttMs + extenderGenesis.radiusKm + jobSettings.LightBoundSlackKm
			pair.falsified = reachKm < distanceKm
		}
		providerListed[term.Source] = listed
		providerPairs[term.Source] = append(providerPairs[term.Source], pair)
		extenderTested[term.Target] += 1
		if pair.falsified {
			extenderFalsified[term.Target] += 1
		}
	}

	lightBound := &deriveLightBound{
		tested: len(providerPairs),
	}
	suspect := map[string]bool{}
	for extenderNodeId, falsified := range extenderFalsified {
		if jobSettings.LightBoundSuspectMinProviders <= falsified &&
			jobSettings.LightBoundSuspectShare*float64(extenderTested[extenderNodeId]) <= float64(falsified) {
			suspect[extenderNodeId] = true
			lightBound.suspectExtenders = append(lightBound.suspectExtenders, extenderNodeId)
		}
	}
	slices.Sort(lightBound.suspectExtenders)

	providerNodeIds := make([]string, 0, len(providerPairs))
	for nodeId := range providerPairs {
		providerNodeIds = append(providerNodeIds, nodeId)
	}
	slices.Sort(providerNodeIds)
	countKeys := map[[2]string]int{}
	for _, nodeId := range providerNodeIds {
		pairs := providerPairs[nodeId]
		// in extender order, so the independent ones counted and the closest
		// chosen between equal round trips do not depend on the term order
		slices.SortFunc(pairs, func(a deriveLightBoundPair, b deriveLightBoundPair) int {
			return cmp.Compare(a.extenderNodeId, b.extenderNodeId)
		})
		closest := pairs[0]
		independent := []solve.LatLon{}
		for _, pair := range pairs {
			if pair.rttMs < closest.rttMs {
				closest = pair
			}
			if !pair.falsified || suspect[pair.extenderNodeId] {
				continue
			}
			position := geneses[pair.extenderNodeId].position
			apart := true
			for _, other := range independent {
				if solve.DistanceKm(position, other) < jobSettings.LightBoundIndependentKm {
					apart = false
					break
				}
			}
			if apart {
				independent = append(independent, position)
			}
		}
		if len(independent) < max(1, jobSettings.LightBoundMinExtenders) {
			continue
		}
		closestCountryCode := geneses[closest.extenderNodeId].countryCode
		if closestCountryCode == "" {
			closestCountryCode = deriveLightBoundUnknownCountry
		}
		flag := &deriveLightBoundFlag{
			nodeId:             nodeId,
			listedCountryCode:  providerListed[nodeId],
			closestCountryCode: closestCountryCode,
			extenders:          len(independent),
			leastRttMs:         closest.rttMs,
		}
		lightBound.flags = append(lightBound.flags, flag)
		countKeys[[2]string{flag.listedCountryCode, flag.closestCountryCode}] += 1
	}

	// the pairs most flagged first, then by their names, so the bound keeps
	// the same pairs whatever order the map gives them in
	for key, count := range countKeys {
		lightBound.counts = append(lightBound.counts, model.DeriveLightBoundCount{
			Listed:  key[0],
			Closest: key[1],
			Count:   count,
		})
	}
	slices.SortFunc(lightBound.counts, func(a model.DeriveLightBoundCount, b model.DeriveLightBoundCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Listed, b.Listed); c != 0 {
			return c
		}
		return cmp.Compare(a.Closest, b.Closest)
	})
	if maxPairs := max(0, jobSettings.LightBoundMaxLabelPairs); maxPairs < len(lightBound.counts) {
		other := model.DeriveLightBoundCount{
			Listed:  model.DeriveLightBoundOtherLabel,
			Closest: model.DeriveLightBoundOtherLabel,
		}
		for _, count := range lightBound.counts[maxPairs:] {
			other.Count += count.Count
		}
		lightBound.counts = append(lightBound.counts[:maxPairs], other)
	}
	return lightBound
}

// The flags as the model stores them, for the providers whose node id parses.
func (self *deriveLightBound) modelFlags() []*model.DeriveLightBoundFlag {
	flags := make([]*model.DeriveLightBoundFlag, 0, len(self.flags))
	for _, flag := range self.flags {
		key, ok := deriveNodeKeyOf(flag.nodeId)
		if !ok {
			continue
		}
		flags = append(flags, &model.DeriveLightBoundFlag{
			ClientId:   key.id,
			Listed:     flag.listedCountryCode,
			Closest:    flag.closestCountryCode,
			Extenders:  flag.extenders,
			LeastRttMs: flag.leastRttMs,
		})
	}
	return flags
}
