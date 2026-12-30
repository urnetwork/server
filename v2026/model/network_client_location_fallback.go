// The location fallback of FindProviders2 (owner decisions 2026-10-31 and
// 2026-12-29).
//
// A city target the score export published without an admitted provider is
// answered from its region, then from its country if the region has none
// either; a region target from its country. So is a target that holds
// providers of which none can serve the request. The request climbs while
// every target it has read was published empty, which is the cache_empty
// boundary of the selection observation (targetsWithoutSupply), lost every
// candidate to the request's ExcludeClientIds (targetsExcluded), or had every
// candidate refused by one rule or another (targetsUnusable), such as a target
// whose providers are all older than the modern rule every lookup carries. A
// target with a candidate of ExcludeDestinations is not climbed past, since the
// asking window may hold that exit, whatever rule refused it, nor is one with
// missing, partial or unread cache evidence. A level never leaves the target's country.
//
// Each level is one more attempt over the same request, so the request's IP
// family, rank mode, exclusions, network-only access, capability filters,
// caps and counts all hold there. A provider a level answers carries the
// level as its FindProvidersProvider.Match; the request's own targets answer
// without one, so an answer that did not climb is unchanged on the wire. A
// strict request, the client's opt-out of every climb, or
// egress_index.location_fallback false in provider.yml, keeps the exact
// answer.
//
// The parents come from the location directory, which holds every location a
// connected provider names: a target the directory does not hold, or holds
// without its parents, does not climb.
package model

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// FindProviders2 answers to a request that left its city or region targets
// for the level above them, by the request's target kind, the level that
// answered it, or none when no level had a provider for the request, and why
// it first left them. Every label is a fixed vocabulary, never a target
// identity. A strict request does not climb and is not counted. The outcome
// counters count the same answers by their final size, so a climbed answer
// with providers is not an empty one there.
var findProviders2LocationFallbackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_location_fallback_total",
	Help: "FindProviders2 answers that left their city or region targets for the level above, by requested target kind, the level that answered (region, country, or none when no level had a provider for the request) and why the targets were left (no_supply: published without an admitted provider; excluded: the request's exclude_client_ids removed every one; unusable: no provider there can serve the request; short: the payout rule left the answer short)",
}, []string{"target_kind", "level", "cause"})

// The level label of an answer no level had a provider for.
const findProviders2LocationFallbackNone = "none"

// The cause labels: why a request left its own targets.
const (
	findProviders2LocationFallbackNoSupply = "no_supply"
	findProviders2LocationFallbackExcluded = "excluded"
	findProviders2LocationFallbackUnusable = "unusable"
	findProviders2LocationFallbackShort    = "short"
)

var findProviders2LocationFallbackCauses = []string{findProviders2LocationFallbackNoSupply, findProviders2LocationFallbackExcluded, findProviders2LocationFallbackUnusable, findProviders2LocationFallbackShort}

func init() {
	prometheus.MustRegister(findProviders2LocationFallbackTotal)
	// the series a dashboard reads exist from the first scrape
	for _, cause := range findProviders2LocationFallbackCauses {
		for _, level := range []string{LocationTypeRegion, LocationTypeCountry, findProviders2LocationFallbackNone} {
			findProviders2LocationFallbackTotal.WithLabelValues(LocationTypeCity, level, cause)
		}
		for _, level := range []string{LocationTypeCountry, findProviders2LocationFallbackNone} {
			findProviders2LocationFallbackTotal.WithLabelValues(LocationTypeRegion, level, cause)
		}
	}
}

// One level of a request's location fallback: the targets it reads and the
// match its providers carry.
type findProviders2FallbackLevel struct {
	match       LocationType
	locationIds map[server.Id]bool
}

// The levels one request climbs, nearest first. Owned by one request.
type findProviders2LocationFallback struct {
	// whether the request names a city or region target the directory holds
	climbable bool
	levels    []*findProviders2FallbackLevel
	// why the request first left its own targets
	cause string
}

// The fallback of a request's location targets: the regions of its city
// targets, then the countries of its city and region targets. A parent is
// taken only when the directory types it as that level, in the target's own
// country. A level leaves out the targets the request or a nearer level
// already reads, which were read without an answer, and an empty level is left
// out. Country, group and best-available targets have no level above them.
func newFindProviders2LocationFallback(
	locationIds map[server.Id]bool,
	directory map[server.Id]*locationDirectoryEntry,
	cause string,
) *findProviders2LocationFallback {
	self := &findProviders2LocationFallback{cause: cause}
	// a parent the request does not already read
	addParent := func(entry *locationDirectoryEntry, parentLocationId *server.Id, parentLocationType LocationType, levelLocationIds map[server.Id]bool) {
		if parentLocationId == nil || locationIds[*parentLocationId] {
			return
		}
		parentEntry := directory[*parentLocationId]
		if parentEntry == nil || parentEntry.LocationType != parentLocationType || parentEntry.CountryCode != entry.CountryCode {
			return
		}
		levelLocationIds[*parentLocationId] = true
	}
	regionLocationIds := map[server.Id]bool{}
	countryLocationIds := map[server.Id]bool{}
	for locationId := range locationIds {
		entry := directory[locationId]
		if entry == nil || (entry.LocationType != LocationTypeCity && entry.LocationType != LocationTypeRegion) {
			continue
		}
		self.climbable = true
		if entry.LocationType == LocationTypeCity {
			addParent(entry, entry.RegionLocationId, LocationTypeRegion, regionLocationIds)
		}
		addParent(entry, entry.CountryLocationId, LocationTypeCountry, countryLocationIds)
	}
	for _, level := range []*findProviders2FallbackLevel{
		{match: LocationTypeRegion, locationIds: regionLocationIds},
		{match: LocationTypeCountry, locationIds: countryLocationIds},
	} {
		if 0 < len(level.locationIds) {
			self.levels = append(self.levels, level)
		}
	}
	return self
}

// The next level to read, nearest first, or false when none is left.
func (self *findProviders2LocationFallback) nextLevel() (*findProviders2FallbackLevel, bool) {
	if len(self.levels) == 0 {
		return nil, false
	}
	level := self.levels[0]
	self.levels = self.levels[1:]
	return level, true
}

// Counts the request's answer once, when its targets could climb. match is
// the level of the attempt that answered, and answered whether its discovery
// found a provider.
func (self *findProviders2LocationFallback) record(targetKind string, match LocationType, answered bool) {
	if !self.climbable {
		return
	}
	level := findProviders2LocationFallbackNone
	if answered && match != "" {
		level = match
	}
	findProviders2LocationFallbackTotal.WithLabelValues(targetKind, level, self.cause).Inc()
}
