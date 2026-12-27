// A country's list takes a share of its providers' normal URL turns, half unless
// the country sets another, and never a post-quantum turn.
package egresshealth

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The hosts and sources of one URL turn per seed, drawn from one general and
// one country site.
func countryShareTestDraws(t *testing.T, turns int, options Options) (hosts map[string]int, sources map[string]int) {
	t.Helper()
	hosts, sources = map[string]int{}, map[string]int{}
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		hosts[request.URL.Hostname()]++
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("synthetic error")), Header: http.Header{}}, nil
	})}
	options.UrlProbe = true
	options.Destinations = []Destination{{Name: "synthetic-general", Url: "https://general.example/", Class: ClassSite}}
	options.CountryDestinations = []Destination{{Name: "synthetic-country", Url: "https://country.example/", Class: ClassSite}}
	for seed := range turns {
		options.Rand = rand.New(rand.NewPCG(uint64(seed), 0))
		result, err := Check(context.Background(), client, options)
		if err != nil {
			t.Fatal(err)
		}
		sources[result.UrlSource]++
	}
	return hosts, sources
}

// The country list takes its share of the turns, not half of them; an unset
// share, or one that is no share, is the default. Before shares, every listed
// country's providers drew half of their turns from its list.
func TestUrlProbeDrawsTheCountryListByItsShare(t *testing.T) {
	const turns = 4000
	for _, c := range []struct{ share, want float64 }{
		{share: 0.2, want: 0.2}, {share: 0.35, want: 0.35}, {share: 0, want: DefaultCountryTurnShare}, {share: 0.8, want: DefaultCountryTurnShare}, {share: -1, want: DefaultCountryTurnShare},
	} {
		hosts, sources := countryShareTestDraws(t, turns, Options{CountryTurnShare: c.share})
		// 0.035 is over four standard deviations of any of these shares
		if got := float64(hosts["country.example"]) / turns; got < c.want-0.035 || c.want+0.035 < got {
			t.Errorf("share %v: the country list took %.3f of the turns, want about %.2f", c.share, got, c.want)
		}
		if sources["country"] != hosts["country.example"] || sources["general"] != hosts["general.example"] || len(sources) != 2 {
			t.Errorf("share %v: sources %v for hosts %v", c.share, sources, hosts)
		}
	}
}

// A post-quantum turn draws the general list whatever the share, and says so:
// a country site on probation is not scored, so its post-quantum result would
// be lost. Before, a share of these turns drew the country list.
func TestUrlProbePostQuantumTurnAlwaysDrawsTheGeneralList(t *testing.T) {
	observer := &e2eTestObserver{sealWait: time.Second, evidence: &UrlProbeE2eEvidence{Pq: UrlProbePqUnmeasured, Window: UrlProbeWindowFixed}}
	hosts, sources := countryShareTestDraws(t, 100, Options{CountryTurnShare: 0.5, E2e: observer})
	if hosts["country.example"] != 0 || hosts["general.example"] != 100 || sources[UrlSourceGeneralPostQuantum] != 100 {
		t.Fatalf("post-quantum turns loaded %v from %v, want the general site alone", hosts, sources)
	}
}

// The pool answers a country's list and share from either field and in any
// spelling. A pool of a server that predates shares, all of whose lists are in
// Countries, answers what it always did.
func TestPoolCountryListOfEitherField(t *testing.T) {
	general := []Destination{{Name: "synthetic-general", Url: "https://general.example/", Class: ClassSite}}
	site := func(country string) []Destination {
		return []Destination{{Name: country + "-site", Url: "https://" + country + "-site.example/", Class: ClassSite}}
	}
	pool := &Pool{
		Destinations: general,
		Countries:    map[string][]Destination{"de": site("de")},
		CountryLists: map[string]CountryList{"us": {TurnShare: 0.2, Destinations: site("us")}},
	}
	if err := ValidatePool(pool); err != nil {
		t.Fatal(err)
	}
	older := &Pool{Destinations: general, Countries: map[string][]Destination{"de": site("de")}}
	for _, c := range []struct {
		pool    *Pool
		country string
		name    string
		share   float64
	}{
		{pool, "us", "us-site", 0.2}, {pool, " US ", "us-site", 0.2}, {pool, "DE", "de-site", DefaultCountryTurnShare}, {pool, "fr", "", DefaultCountryTurnShare}, {pool, "", "", DefaultCountryTurnShare},
		{older, "de", "de-site", DefaultCountryTurnShare}, {older, "us", "", DefaultCountryTurnShare}, {nil, "us", "", DefaultCountryTurnShare},
	} {
		destinations, share := c.pool.CountryList(c.country)
		name := ""
		if 0 < len(destinations) {
			name = destinations[0].Name
		}
		if name != c.name || share != c.share {
			t.Errorf("%q: site %q share %v, want %q and %v", c.country, name, share, c.name, c.share)
		}
	}
	if sites := pool.CountrySites(); len(sites) != 2 || len(sites["us"]) != 1 || len(sites["de"]) != 1 || len(pool.Countries) != 1 {
		t.Errorf("the sites of both fields: %v", sites)
	}
}

// A list with a share is held to every rule of a country list, and to a share
// that is one and a country with no second list.
func TestValidatePoolHoldsListsWithAShareToTheRules(t *testing.T) {
	general := []Destination{{Name: "synthetic-general", Url: "https://general.example/", Class: ClassSite}}
	site := []Destination{{Name: "us-site", Url: "https://us-site.example/", Class: ClassSite}}
	for name, pool := range map[string]*Pool{
		"no share":              {CountryLists: map[string]CountryList{"us": {Destinations: site}}},
		"over half":             {CountryLists: map[string]CountryList{"us": {TurnShare: 0.51, Destinations: site}}},
		"a negative share":      {CountryLists: map[string]CountryList{"us": {TurnShare: -0.2, Destinations: site}}},
		"a second list":         {Countries: map[string][]Destination{"us": site}, CountryLists: map[string]CountryList{"us": {TurnShare: 0.2, Destinations: site}}},
		"no country":            {CountryLists: map[string]CountryList{"USA": {TurnShare: 0.2, Destinations: site}}},
		"a site of the general": {CountryLists: map[string]CountryList{"us": {TurnShare: 0.2, Destinations: general}}},
		"a broken site":         {CountryLists: map[string]CountryList{"us": {TurnShare: 0.2, Destinations: []Destination{{Name: "us-site", Url: "http://us-site.example/", Class: ClassSite}}}}},
	} {
		pool.Destinations = general
		if err := ValidatePool(pool); err == nil {
			t.Errorf("%s: the pool was accepted", name)
		}
	}
}
