package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

const countryShareTestLists = `countries:
  de:
    - {name: de-site, class: site, category: news, url: "https://de-site.example/"}
country_lists:
  us:
    turn_share: 0.2
    sites:
      - {name: us-site, class: site, category: news, url: "https://us-site.example/"}
`

// A list with a share of its own is parsed as a country list like any other,
// and served in a field of its own with its share. A prober that predates
// shares reads the pool's other fields, where the country has no list: were it
// in countries, that prober would draw half of the country's turns from it.
func TestQualityprobeCatalogServesAListWithAShareApart(t *testing.T) {
	sites, pool, raw := udpCountryTestServe(t, udpCountryTestCatalog+countryShareTestLists)
	if len(sites.Refused) != 0 || len(sites.Countries) != 2 || len(sites.Countries["us"]) != 1 || sites.CountryTurnShares["us"] != 0.2 || len(sites.CountryTurnShares) != 1 {
		t.Fatalf("parsed countries %v shares %v refused %v", sites.Countries, sites.CountryTurnShares, sites.Refused)
	}
	if destinations, share := pool.CountryList("us"); len(destinations) != 1 || destinations[0].Name != "us-site" || share != 0.2 {
		t.Fatalf("served us as %v at %v", destinations, share)
	}
	if destinations, share := pool.CountryList("de"); len(destinations) != 1 || share != egresshealth.DefaultCountryTurnShare {
		t.Fatalf("served de as %v at %v", destinations, share)
	}
	// the pool as a prober that predates country_lists decodes it
	var older struct {
		Countries map[string][]egresshealth.Destination `json:"countries"`
	}
	if err := json.Unmarshal([]byte(raw), &older); err != nil {
		t.Fatal(err)
	}
	if len(older.Countries) != 1 || len(older.Countries["de"]) != 1 {
		t.Fatalf("an older prober reads the country lists %v, want de alone", older.Countries)
	}
	// the same file at another share is another pool; without country_lists the
	// pool is what it was before the key existed
	_, other, _ := udpCountryTestServe(t, udpCountryTestCatalog+strings.Replace(countryShareTestLists, "0.2", "0.3", 1))
	_, without, withoutRaw := udpCountryTestServe(t, udpCountryTestCatalog+countryShareTestLists[:strings.Index(countryShareTestLists, "country_lists:")])
	if other.Version == pool.Version || without.Version == pool.Version || strings.Contains(withoutRaw, "country_lists") {
		t.Fatalf("versions %d, %d at another share, %d without: %s", pool.Version, other.Version, without.Version, withoutRaw)
	}
}

// A country of both keys keeps the list of countries at the default share: the
// other list is refused by name, and its share is applied to nothing.
func TestQualityprobeCatalogOfTwoListsForACountryKeepsOne(t *testing.T) {
	sites, pool, raw := udpCountryTestServe(t, udpCountryTestCatalog+strings.Replace(countryShareTestLists, "  us:\n", "  de:\n", 1))
	if len(sites.Refused) != 1 || sites.Refused[0].String() != `country_lists entry "de" is listed under countries as well` {
		t.Fatalf("refused %v", sites.Refused)
	}
	destinations, share := pool.CountryList("de")
	if len(destinations) != 1 || destinations[0].Name != "de-site" || share != egresshealth.DefaultCountryTurnShare || len(sites.CountryTurnShares) != 0 || strings.Contains(raw, "us-site") {
		t.Fatalf("de is served %v at %v: %s", destinations, share, raw)
	}
}

// An outcome on a site of country_lists comes from a country list, as one on a
// site of countries does, so it is on probation and never general. An api on a
// catalog without the key does not know the site: it is neither a country site
// nor a configured destination, which the ingest stores as unrecognized, on
// probation.
func TestProviderEgressUrlSourceOfAListWithAShare(t *testing.T) {
	site := egresshealth.Destination{Name: "us-site", Class: egresshealth.ClassSite, Url: "https://us-site.example/"}
	for _, c := range []struct {
		lists  string
		source model.ProviderEgressUrlSource
		codes  int
	}{
		{countryShareTestLists, model.ProviderEgressUrlSourceCountry, 1},
		{"", model.ProviderEgressUrlSourceGeneral, 0},
	} {
		func() {
			defer server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(udpCountryTestCatalog+c.lists))()
			sources := getProviderEgressUrlSources(t.Context())
			if sources == nil {
				t.Fatal("the catalog was not read")
			}
			source, codes := sources.of(site)
			if source != c.source || len(codes) != c.codes || (0 < c.codes && codes[0] != "us") || sources.configured(site.Name) {
				t.Errorf("source %s of countries %v, configured %t; want %s of %d", source, codes, sources.configured(site.Name), c.source, c.codes)
			}
		}()
	}
}

// A list whose share is missing or is none, whose key is no country code or
// whose country has a list already is refused alone and named, and is not
// drawn at the default share instead; its sites are not served anywhere.
func TestQualityprobeCatalogRefusesAListWithoutAShareAlone(t *testing.T) {
	for _, c := range []struct{ from, to, want string }{
		{"    turn_share: 0.2\n", "", `country_lists entry "us" has no turn_share, so its list is not drawn`},
		{"turn_share: 0.2", "turn_shar: 0.2", `country_lists entry "us" has no turn_share, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: 0", `country_lists entry "us" has turn_share 0, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: -0.2", `country_lists entry "us" has turn_share -0.2, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: 0.51", `country_lists entry "us" has turn_share 0.51, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: 1", `country_lists entry "us" has turn_share 1, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: a fifth", `country_lists entry "us" has turn_share a fifth, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"turn_share: 0.2", "turn_share: .nan", `country_lists entry "us" has turn_share NaN, which must be a number above 0 and at most 0.5, so its list is not drawn`},
		{"  us:\n", "  USA:\n", `country_lists entry "USA" is not a lower-case two-letter country code`},
		{"  us:\n", "  de:\n", `country_lists entry "de" is listed under countries as well`},
	} {
		text := strings.Replace(countryShareTestLists, c.from, c.to, 1)
		if text == countryShareTestLists {
			t.Fatalf("%q is not in the fixture", c.from)
		}
		sites, pool, raw := udpCountryTestServe(t, udpCountryTestCatalog+text)
		if len(sites.Refused) != 1 || sites.Refused[0].String() != c.want || sites.Refused[0].Reason != ProviderEgressRefusalCountryInvalid {
			t.Errorf("%q: refused %v, want %s", c.to, sites.Refused, c.want)
		}
		if strings.Contains(raw, "us-site") || len(pool.CountrySites()) != 1 || len(pool.CountrySites()["de"]) != 1 || len(sites.Destinations) != 2 {
			t.Errorf("%q: served %s", c.to, raw)
		}
	}
}

// The catalog says whether country sites may start to count; without a word
// they may not.
func TestQualityprobeCatalogCountrySitesMayGraduate(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, "settings:\n  country_sites_may_graduate: false\n": false, "settings:\n  country_sites_may_graduate: true\n": true,
	} {
		sites, _, _ := udpCountryTestServe(t, udpCountryTestCatalog+text)
		if sites.Settings.CountrySitesMayGraduate != want {
			t.Errorf("%q: may graduate %t, want %t", text, sites.Settings.CountrySitesMayGraduate, want)
		}
	}
}
