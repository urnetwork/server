// Best available (owner decision 2026-11-28, "Home country, US fallback").
//
// A best-available spec draws from the caller's own country first: the
// country the caller's address geolocates to, the one FindProviders2 already
// reads for the caller's location. When that country answers fewer discovered
// providers than the request's count (the count FindProviders2 already draws:
// at least 20 unless force_count), the US fills the rest, so a thin country
// still gets a full answer, and a country with no supply at all is answered by
// the US alone.
//
// The caller's country answers only its healthy providers of the requested
// capabilities: the requested mode's natives and the other mode's borrowed
// natives, each of which passes a mode's minimums, and in selector mode only
// from the pools of the requested protocol. Its Online fallback and, in
// selector mode, its tcp overflow wait behind the US fill. The fill is a
// second level of the request, as a location fallback level is, under every
// filter of the request; it draws every band, and never redraws a provider the
// first level answered. Its providers carry twice the backfill offset on their
// tiers (EgressIndexSettings.BackfillTierOffset, 11 by default), so with any
// client demerits:
//   - every provider of the caller's country ranks ahead of every fill
//     provider: the borrowed band ends at 3 + 11 + 7 = 21, below 22;
//   - every main-pool provider still ranks ahead of every overflow one
//     (FP2-PROTOCOL.md §6.6): the fill's Online band ends at 22 + 22 + 7 = 51,
//     below its overflow band's 22 + 33 = 55.
//
// A request keeps the answer it had before, the US alone at unchanged tiers,
// when:
//   - the caller is in the US;
//   - the caller has no country: an address geolocation does not place (the
//     in-process sessions of hosted proxy devices and of the unique-exit
//     sweeper are 0.0.0.0), or a country without a location;
//   - the caller's country is one that keeps the US: a country whose quality
//     probe turns UDP probes off for its national firewall (qualityprobe.yml
//     country_settings, udp_probes: false; cn, ir, ru and tm since
//     2026-11-11), the one list for both (owner decision 2026-11-28);
//   - that list cannot be read, which keeps every caller on the US.
//
// A strict request fills too: best available names no location to be strict
// about. Hosted proxies keep the US: their devices discover through an
// in-process session without an address, and a unique exit's draw reads the US
// itself (proxy_unique_exit_model.go), whoever's session triggers it.
package model

import (
	"maps"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// How a best-available request was answered, the values of
// urnetwork_findproviders2_best_available_total's route label.
const (
	// the caller's country answered every discovered provider
	findProviders2BestAvailableRouteHome = "home"
	// the caller's country answered some, and the US filled the rest
	findProviders2BestAvailableRouteHomeUsFill = "home_us_fill"
	// the caller's country answered none, and the US answered
	findProviders2BestAvailableRouteUsFill = "us_fill"
	// kept on the US: the caller is in the US
	findProviders2BestAvailableRouteUsCaller = "us_caller"
	// kept on the US: no country for the caller's address, or a country
	// without a location
	findProviders2BestAvailableRouteUsUnknownCountry = "us_unknown_country"
	// kept on the US: the caller's country turns UDP probes off
	findProviders2BestAvailableRouteUsCensored = "us_censored"
	// kept on the US: the list of those countries could not be read
	findProviders2BestAvailableRouteUsListUnreadable = "us_list_unreadable"
)

var findProviders2BestAvailableTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_best_available_total",
	Help: "FindProviders2 discovery requests with a best-available spec, by how they were answered: home (the caller's own country answered every discovered provider), home_us_fill (the caller's country answered some and the US filled the rest), us_fill (the caller's country answered none and the US answered), or kept on the US as before: us_caller (the caller is in the US), us_unknown_country (no country for the caller's address, or a country without a location), us_censored (a country whose quality probe turns UDP probes off, qualityprobe.yml country_settings) and us_list_unreadable (that list could not be read)",
}, []string{"route"})

// Every route is exported from the first scrape.
func init() {
	for _, route := range []string{
		findProviders2BestAvailableRouteHome,
		findProviders2BestAvailableRouteHomeUsFill,
		findProviders2BestAvailableRouteUsFill,
		findProviders2BestAvailableRouteUsCaller,
		findProviders2BestAvailableRouteUsUnknownCountry,
		findProviders2BestAvailableRouteUsCensored,
		findProviders2BestAvailableRouteUsListUnreadable,
	} {
		findProviders2BestAvailableTotal.WithLabelValues(route)
	}
	prometheus.MustRegister(findProviders2BestAvailableTotal)
}

// Where a best-available request from a caller in callerCountryCode draws
// first: the caller's country location, or the zero id and the route that
// says why the request keeps the US. usCountries reads the countries that
// keep the US, false when they cannot be read; it is read only for a caller
// that could otherwise draw from its own country.
func findProviders2BestAvailableHome(
	callerCountryCode string,
	countryLocationIds map[string]server.Id,
	usCountries func() (map[string]bool, bool),
) (homeLocationId server.Id, usRoute string) {
	countryCode := strings.ToLower(strings.TrimSpace(callerCountryCode))
	if countryCode == "" {
		return server.Id{}, findProviders2BestAvailableRouteUsUnknownCountry
	}
	if countryCode == "us" {
		return server.Id{}, findProviders2BestAvailableRouteUsCaller
	}
	homeLocationId, ok := countryLocationIds[countryCode]
	if !ok {
		return server.Id{}, findProviders2BestAvailableRouteUsUnknownCountry
	}
	countries, ok := usCountries()
	if !ok {
		return server.Id{}, findProviders2BestAvailableRouteUsListUnreadable
	}
	if countries[countryCode] {
		return server.Id{}, findProviders2BestAvailableRouteUsCensored
	}
	return homeLocationId, ""
}

// The best-available draw of one request: its first level, the caller's
// country in place of the US, and the US fill after it. Nil for a request
// without a best-available spec, and every method of a nil one leaves the
// request as it was. Owned by one request.
type findProviders2BestAvailable struct {
	// the US country location: the target of a request that keeps the US, and
	// of the fill
	usLocationId server.Id
	// whether another spec of the request names the US itself, which the
	// first level then reads beside the caller's country
	usNamed bool
	// the caller's country location the first level reads, the zero id when
	// the request keeps the US
	homeLocationId server.Id
	// why the request keeps the US, "" when it draws the caller's country
	// first
	usRoute string
	// whether the request is at its US fill level
	filling bool
	// the discovered providers the caller's country answered, once the fill
	// reads
	homeClientIds map[server.Id]bool
}

// The best-available draw of a request whose caller geolocates to
// callerCountryCode, or nil when no spec is best available or there is no
// US location to read, where a best-available spec reads nothing, as before.
func newFindProviders2BestAvailable(
	specs []*ProviderSpec,
	callerCountryCode string,
	countryLocationIds map[string]server.Id,
	usCountries func() (map[string]bool, bool),
) *findProviders2BestAvailable {
	bestAvailable := false
	for _, spec := range specs {
		if spec != nil && spec.BestAvailable {
			bestAvailable = true
		}
	}
	if !bestAvailable {
		return nil
	}
	usLocationId, ok := countryLocationIds["us"]
	if !ok {
		return nil
	}
	self := &findProviders2BestAvailable{
		usLocationId: usLocationId,
	}
	for _, spec := range specs {
		if spec != nil && spec.LocationId != nil && *spec.LocationId == usLocationId {
			self.usNamed = true
		}
	}
	self.homeLocationId, self.usRoute = findProviders2BestAvailableHome(callerCountryCode, countryLocationIds, usCountries)
	return self
}

// Whether the request draws its caller's country first.
func (self *findProviders2BestAvailable) homeFirst() bool {
	return self != nil && self.usRoute == ""
}

// The first level's targets: locationIds, with the caller's country in place
// of the US the best-available spec added, unless another spec names the US.
// A request that keeps the US reads locationIds as they are.
func (self *findProviders2BestAvailable) firstLocationIds(locationIds map[server.Id]bool) map[server.Id]bool {
	if !self.homeFirst() {
		return locationIds
	}
	firstLocationIds := maps.Clone(locationIds)
	if !self.usNamed {
		delete(firstLocationIds, self.usLocationId)
	}
	firstLocationIds[self.homeLocationId] = true
	return firstLocationIds
}

// Whether the level is the caller's country level, which leaves out its
// Online fallback and its overflow: the US fills its shortfall first.
func (self *findProviders2BestAvailable) homeLevel() bool {
	return self.homeFirst() && !self.filling
}

// What the level's providers add to their tiers: twice the backfill offset at
// the US fill, so it ranks after the caller's country, else nothing.
func (self *findProviders2BestAvailable) tierOffset(backfillTierOffset int) int {
	if self == nil || !self.filling {
		return 0
	}
	return 2 * backfillTierOffset
}

// The US fill's targets, once, when the caller's country level answered fewer
// than count discovered providers, levelClientIds. Its providers stay in the
// answer, and the fill draws only the rest.
func (self *findProviders2BestAvailable) fill(levelClientIds []server.Id, count int) (map[server.Id]bool, bool) {
	if !self.homeFirst() || self.filling || count <= len(levelClientIds) {
		return nil, false
	}
	self.filling = true
	self.homeClientIds = map[server.Id]bool{}
	for _, clientId := range levelClientIds {
		self.homeClientIds[clientId] = true
	}
	return map[server.Id]bool{self.usLocationId: true}, true
}

// How many of providers the caller's country answered before the fill: zero
// until the fill reads.
func (self *findProviders2BestAvailable) homeAnswered(providers []*FindProvidersProvider) int {
	if self == nil || len(self.homeClientIds) == 0 {
		return 0
	}
	answered := 0
	for _, provider := range providers {
		if self.homeClientIds[provider.ClientId] {
			answered++
		}
	}
	return answered
}

// The route of the answer, providers the request answers.
func (self *findProviders2BestAvailable) route(providers []*FindProvidersProvider) string {
	switch {
	case self.usRoute != "":
		return self.usRoute
	case !self.filling:
		return findProviders2BestAvailableRouteHome
	case 0 < self.homeAnswered(providers):
		return findProviders2BestAvailableRouteHomeUsFill
	default:
		return findProviders2BestAvailableRouteUsFill
	}
}

// Counts the answer once, providers the request answers.
func (self *findProviders2BestAvailable) record(providers []*FindProvidersProvider) {
	if self == nil {
		return
	}
	findProviders2BestAvailableTotal.WithLabelValues(self.route(providers)).Inc()
}

// The countries whose quality probe turns UDP probes off, as
// qualityprobe.yml country_settings spells them (udp_probes: false), read by
// the rules of the probe pool's parse (controller
// parseProviderEgressCountrySettings; the controller's
// TestBestAvailableUsCountriesAreTheUdpProbeSwitchCountries holds the two
// together): a key is an ISO 3166-1 alpha-2 code in either case, read as lower
// case; a key that is no two-letter code, or a code ISO 3166-1 does not
// assign, sets nothing; and of two spellings of one country the first in key
// order holds. An absent block is no country. The error is a file that is not
// yaml, or a block that is not a map of country settings.
func ProviderEgressUdpProbesOffCountriesFromYaml(unmarshal func(any) error) (map[string]bool, error) {
	document := struct {
		CountrySettings map[string]struct {
			UdpProbes *bool `yaml:"udp_probes"`
		} `yaml:"country_settings"`
	}{}
	if err := unmarshal(&document); err != nil {
		return nil, err
	}
	countries := map[string]bool{}
	seenCountries := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(document.CountrySettings)) {
		country := strings.ToLower(strings.TrimSpace(key))
		if len(country) != 2 || country[0] < 'a' || 'z' < country[0] || country[1] < 'a' || 'z' < country[1] {
			continue
		}
		if _, assigned := ISOCountryName(country); !assigned || seenCountries[country] {
			continue
		}
		seenCountries[country] = true
		if udpProbes := document.CountrySettings[key].UdpProbes; udpProbes != nil && !*udpProbes {
			countries[country] = true
		}
	}
	return countries, nil
}

// One qualityprobe.yml version's countries that keep best available on the
// US, or ok false when the version does not parse.
type bestAvailableUsCountriesLoad struct {
	countries map[string]bool
	ok        bool
}

// The parse of the current qualityprobe.yml, reused while its version is
// unchanged, so a request parses the catalog only when it changed.
var bestAvailableUsCountriesCache server.ResourceValueCache[server.ResourceVersion, bestAvailableUsCountriesLoad]

// The countries whose callers best available keeps on the US: those whose
// quality probe turns UDP probes off (ProviderEgressUdpProbesOffCountriesFromYaml),
// the one list for both (owner decision 2026-11-28). False when
// qualityprobe.yml cannot be read or parsed, which keeps every caller on the
// US: a country the list cannot name is never assumed open. A version that
// does not parse is logged once and not parsed again until it changes.
func bestAvailableUsCountries() (map[string]bool, bool) {
	resource, err := server.Config.SimpleResource(ProviderEgressSitesResourceName)
	if err != nil {
		return nil, false
	}
	load := bestAvailableUsCountriesCache.Get(resource.Version(), nil, func() (bestAvailableUsCountriesLoad, bool) {
		countries, err := ProviderEgressUdpProbesOffCountriesFromYaml(resource.UnmarshalYamlE)
		if err != nil {
			glog.Errorf("[nclm]best available keeps every caller on the US: %s country_settings cannot be read: %s\n", ProviderEgressSitesResourceName, err)
			return bestAvailableUsCountriesLoad{}, true
		}
		return bestAvailableUsCountriesLoad{countries: countries, ok: true}, true
	})
	return load.countries, load.ok
}
