package model

import (
	"maps"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The country locations and the countries that keep the US, as the
// best-available tests read them: every countryCode is a lower-case code, as
// countryCodeLocationIds holds them.
type bestAvailableTestCountries struct {
	countryLocationIds map[string]server.Id
	usCountries        map[string]bool
	// whether the list of countries that keep the US can be read
	listReadable bool
	// how many times the list was read
	listReads int
}

func newBestAvailableTestCountries() *bestAvailableTestCountries {
	return &bestAvailableTestCountries{
		countryLocationIds: map[string]server.Id{
			"us": server.NewId(),
			"de": server.NewId(),
			"fr": server.NewId(),
			"cn": server.NewId(),
			"ir": server.NewId(),
			"ru": server.NewId(),
			"tm": server.NewId(),
		},
		// the probe's UDP switch, as config main sets it since 2026-11-11
		usCountries:  map[string]bool{"cn": true, "ir": true, "ru": true, "tm": true},
		listReadable: true,
	}
}

func (self *bestAvailableTestCountries) readUsCountries() (map[string]bool, bool) {
	self.listReads += 1
	if !self.listReadable {
		return nil, false
	}
	return self.usCountries, true
}

func (self *bestAvailableTestCountries) plan(callerCountryCode string, specs ...*ProviderSpec) *findProviders2BestAvailable {
	if len(specs) == 0 {
		specs = []*ProviderSpec{{BestAvailable: true}}
	}
	return newFindProviders2BestAvailable(specs, callerCountryCode, self.countryLocationIds, self.readUsCountries)
}

// The ids of n new providers.
func bestAvailableTestClientIds(n int) []server.Id {
	clientIds := make([]server.Id, 0, n)
	for range n {
		clientIds = append(clientIds, server.NewId())
	}
	return clientIds
}

// The answer of a level that answered clientIds, in order.
func bestAvailableTestProviders(clientIds ...[]server.Id) []*FindProvidersProvider {
	providers := []*FindProvidersProvider{}
	for _, ids := range clientIds {
		for _, clientId := range ids {
			providers = append(providers, &FindProvidersProvider{ClientId: clientId})
		}
	}
	return providers
}

// The root cause (android#212): best available always read the US, wherever
// its caller was. A caller in a country with supply reads its own country in
// place of the US, at unchanged tiers, and with enough healthy providers
// there the US never fills.
func TestBestAvailableReadsAWellServedCallersOwnCountry(t *testing.T) {
	countries := newBestAvailableTestCountries()
	us := countries.countryLocationIds["us"]
	de := countries.countryLocationIds["de"]
	for _, callerCountryCode := range []string{"de", "DE", " de "} {
		bestAvailable := countries.plan(callerCountryCode)
		connect.AssertEqual(t, bestAvailable.homeFirst(), true)
		connect.AssertEqual(t, bestAvailable.firstLocationIds(map[server.Id]bool{us: true}), map[server.Id]bool{de: true})
		// the caller's country waits for no Online provider of its own
		connect.AssertEqual(t, bestAvailable.homeLevel(), true)
		connect.AssertEqual(t, bestAvailable.tierOffset(11), 0)

		homeClientIds := bestAvailableTestClientIds(20)
		_, filled := bestAvailable.fill(homeClientIds, 20)
		connect.AssertEqual(t, filled, false)
		connect.AssertEqual(t, bestAvailable.route(bestAvailableTestProviders(homeClientIds)), findProviders2BestAvailableRouteHome)
	}
}

// A thin country answers what it has and the US fills the rest, once: the
// fill reads only the US, draws every band there, and ranks after every
// provider of the caller's country.
func TestBestAvailableFillsAThinCountryFromTheUs(t *testing.T) {
	countries := newBestAvailableTestCountries()
	us := countries.countryLocationIds["us"]
	bestAvailable := countries.plan("de")

	homeClientIds := bestAvailableTestClientIds(5)
	fillLocationIds, filled := bestAvailable.fill(homeClientIds, 20)
	connect.AssertEqual(t, filled, true)
	connect.AssertEqual(t, fillLocationIds, map[server.Id]bool{us: true})
	connect.AssertEqual(t, bestAvailable.homeLevel(), false)
	// twice the backfill offset: past the caller's country's borrowed band
	// with every client demerit
	connect.AssertEqual(t, bestAvailable.tierOffset(11), 22)
	connect.AssertEqual(t, ClientScoreCutoffTier+11+MaxClientTierDemerit < bestAvailable.tierOffset(11), true)

	// a level of the fill never fills again
	_, filledAgain := bestAvailable.fill(nil, 20)
	connect.AssertEqual(t, filledAgain, false)

	usClientIds := bestAvailableTestClientIds(15)
	providers := bestAvailableTestProviders(homeClientIds, usClientIds)
	connect.AssertEqual(t, bestAvailable.homeAnswered(providers), 5)
	connect.AssertEqual(t, bestAvailable.route(providers), findProviders2BestAvailableRouteHomeUsFill)

	// a country with no supply at all is answered by the US
	empty := countries.plan("fr")
	_, filled = empty.fill(nil, 20)
	connect.AssertEqual(t, filled, true)
	connect.AssertEqual(t, empty.route(bestAvailableTestProviders(usClientIds)), findProviders2BestAvailableRouteUsFill)

	// a request for none fills none
	none := countries.plan("de")
	_, filled = none.fill(nil, 0)
	connect.AssertEqual(t, filled, false)
}

// The censored countries, a caller in the US and a caller without a country
// keep the answer they had: the US alone, at unchanged tiers, with no fill.
func TestBestAvailableKeepsTheUsForCensoredUsAndUnknownCallers(t *testing.T) {
	for _, c := range []struct {
		callerCountryCode string
		route             string
		// whether the list of countries that keep the US is read
		listRead bool
	}{
		{callerCountryCode: "cn", route: findProviders2BestAvailableRouteUsCensored, listRead: true},
		{callerCountryCode: "ir", route: findProviders2BestAvailableRouteUsCensored, listRead: true},
		{callerCountryCode: "RU", route: findProviders2BestAvailableRouteUsCensored, listRead: true},
		{callerCountryCode: "tm", route: findProviders2BestAvailableRouteUsCensored, listRead: true},
		{callerCountryCode: "us", route: findProviders2BestAvailableRouteUsCaller},
		// an address geolocation does not place, as the in-process sessions
		// of hosted proxies (0.0.0.0) are
		{callerCountryCode: "", route: findProviders2BestAvailableRouteUsUnknownCountry},
		// a country no location names
		{callerCountryCode: "zz", route: findProviders2BestAvailableRouteUsUnknownCountry},
	} {
		countries := newBestAvailableTestCountries()
		us := countries.countryLocationIds["us"]
		bestAvailable := countries.plan(c.callerCountryCode)
		connect.AssertEqual(t, bestAvailable.homeFirst(), false)
		connect.AssertEqual(t, bestAvailable.firstLocationIds(map[server.Id]bool{us: true}), map[server.Id]bool{us: true})
		connect.AssertEqual(t, bestAvailable.homeLevel(), false)
		_, filled := bestAvailable.fill(nil, 20)
		connect.AssertEqual(t, filled, false)
		connect.AssertEqual(t, bestAvailable.tierOffset(11), 0)
		connect.AssertEqual(t, bestAvailable.route(nil), c.route)
		connect.AssertEqual(t, 0 < countries.listReads, c.listRead)
	}
}

// A list that cannot be read never opens a country: every caller keeps the
// US.
func TestBestAvailableKeepsEveryCallerOnTheUsWithoutTheList(t *testing.T) {
	countries := newBestAvailableTestCountries()
	countries.listReadable = false
	for _, callerCountryCode := range []string{"de", "cn"} {
		bestAvailable := countries.plan(callerCountryCode)
		connect.AssertEqual(t, bestAvailable.homeFirst(), false)
		connect.AssertEqual(t, bestAvailable.route(nil), findProviders2BestAvailableRouteUsListUnreadable)
	}
}

// Only a best-available spec changes the request, and only that spec's US:
// a spec that names the US is still read, beside the caller's country.
func TestBestAvailableReplacesOnlyItsOwnUs(t *testing.T) {
	countries := newBestAvailableTestCountries()
	us := countries.countryLocationIds["us"]
	de := countries.countryLocationIds["de"]
	fr := countries.countryLocationIds["fr"]

	connect.AssertEqual(t, countries.plan("de", &ProviderSpec{LocationId: &fr}) == nil, true)
	var none *findProviders2BestAvailable
	locationIds := map[server.Id]bool{fr: true}
	connect.AssertEqual(t, none.firstLocationIds(locationIds), locationIds)
	connect.AssertEqual(t, none.tierOffset(11), 0)
	connect.AssertEqual(t, none.homeAnswered(bestAvailableTestProviders(bestAvailableTestClientIds(2))), 0)
	none.record(nil)

	named := countries.plan("de", &ProviderSpec{BestAvailable: true}, &ProviderSpec{LocationId: &us})
	connect.AssertEqual(t, named.firstLocationIds(map[server.Id]bool{us: true}), map[server.Id]bool{us: true, de: true})

	mixed := countries.plan("de", &ProviderSpec{BestAvailable: true}, &ProviderSpec{LocationId: &fr})
	firstLocationIds := mixed.firstLocationIds(map[server.Id]bool{us: true, fr: true})
	connect.AssertEqual(t, firstLocationIds, map[server.Id]bool{de: true, fr: true})

	// without a US location best available reads nothing, as before
	noUs := maps.Clone(countries.countryLocationIds)
	delete(noUs, "us")
	connect.AssertEqual(t, newFindProviders2BestAvailable([]*ProviderSpec{{BestAvailable: true}}, "de", noUs, countries.readUsCountries) == nil, true)
}

// The list best available reads is the probe's UDP switch, by the rules the
// probe pool's parse applies to country_settings.
func TestProviderEgressUdpProbesOffCountriesReadsTheProbeSwitch(t *testing.T) {
	read := func(text string) (map[string]bool, error) {
		return ProviderEgressUdpProbesOffCountriesFromYaml(func(out any) error {
			return yaml.Unmarshal([]byte(text), out)
		})
	}

	countries, err := read(`schema_version: 1
country_settings:
  cn:
    udp_probes: false
  IR:
    udp_probes: false
  " Tm":
    udp_probes: false
  RU:
    udp_probes: false
  ru:
    udp_probes: true
  de:
    udp_probes: true
  fr: {}
  zz:
    udp_probes: false
  usa:
    udp_probes: false
`)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, countries, map[string]bool{"cn": true, "ir": true, "ru": true, "tm": true})

	countries, err = read("schema_version: 1\n")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, countries, map[string]bool{})

	_, err = read("country_settings: [cn]\n")
	connect.AssertEqual(t, err != nil, true)
	_, err = read("country_settings:\n  cn:\n    udp_probes: off-ish\n")
	connect.AssertEqual(t, err != nil, true)
}

// The configured list is parsed once per version of qualityprobe.yml, and a
// version that does not parse keeps every caller on the US.
func TestBestAvailableUsCountriesReadQualityprobeYml(t *testing.T) {
	pop := server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(`schema_version: 1
country_settings:
  cn:
    udp_probes: false
  ir:
    udp_probes: false
`))
	countries, ok := bestAvailableUsCountries()
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, countries, map[string]bool{"cn": true, "ir": true})
	pop()

	pop = server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte("country_settings: [cn]\n"))
	countries, ok = bestAvailableUsCountries()
	connect.AssertEqual(t, ok, false)
	connect.AssertEqual(t, len(countries), 0)
	pop()
}

// A unique exit's draw reads best available as the US, whoever's session
// triggers it: its create and its rotate run under the customer's session,
// the sweeper under one without an address.
func TestUniqueExitDrawReadsBestAvailableAsTheUs(t *testing.T) {
	us := server.NewId()
	fr := server.NewId()
	group := server.NewId()
	drawSpecs := uniqueExitDrawSpecs([]*ProviderSpec{
		{BestAvailable: true},
		{LocationId: &fr},
		{LocationGroupId: &group},
	}, &us)
	connect.AssertEqual(t, len(drawSpecs), 3)
	connect.AssertEqual(t, *drawSpecs[0], ProviderSpec{LocationId: &us})
	connect.AssertEqual(t, *drawSpecs[1], ProviderSpec{LocationId: &fr})
	connect.AssertEqual(t, *drawSpecs[2], ProviderSpec{LocationGroupId: &group})

	// without a US location the spec reads as it did
	kept := uniqueExitDrawSpecs([]*ProviderSpec{{BestAvailable: true}}, nil)
	connect.AssertEqual(t, *kept[0], ProviderSpec{BestAvailable: true})
}
