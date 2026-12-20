// Catalog URLs that name an IP address rather than a host. A TLS client sends
// no server name (SNI) to an address, so a provider whose path resets
// handshakes without one -- some did from 2026-12-02 -- failed such a URL
// whatever it carried for users, whose loads always name their host. These
// tests use only what the code before the rule had, so they also run, and
// fail, against it.
package controller

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A catalog with an address-named entry in every list beside the named ones:
// an IPv4 and an IPv6 destination, a candidate, and a country site whose
// address carries a trailing dot.
const testIpLiteralCatalog = `schema_version: 1
destinations:
  - {name: general-news, class: site, category: news, url: "https://www.news.example.com/"}
  - {name: trace-by-address, class: connectivity, category: echo, url: "https://192.0.2.1/cdn-cgi/trace", verify: {kind: contains, text: "ip="}}
  - {name: robots-by-v6-address, class: cdn, category: cdn, url: "https://[2001:db8::1]/robots.txt"}
candidates:
  - {name: candidate-shop, class: site, category: shopping, url: "https://www.shop.example/"}
  - {name: resolver-by-address, class: dns, category: resolver, url: "https://198.51.100.53/resolve?name=example.com&type=A", verify: {kind: dns_json}}
countries:
  de:
    - {name: de-one, class: site, category: news, url: "https://one.example/"}
    - {name: de-by-address, class: site, category: news, url: "https://203.0.113.9./"}
`

// Every entry whose URL names an IP address is refused alone, in whichever
// list it is, naming the address; the named entries stand, and the served
// pool holds none of the refused ones, even under a stored row of the name.
func TestParseProviderEgressSitesRefusesUrlsNamingAnIpAddress(t *testing.T) {
	sites := testParseDisjointCatalog(t, testIpLiteralCatalog)

	names := func(rows []*model.ProviderEgressDestination) string {
		listed := []string{}
		for _, row := range rows {
			listed = append(listed, row.Name)
		}
		return strings.Join(listed, ",")
	}
	if got := names(sites.Destinations); got != "general-news" {
		t.Errorf("destinations = %s, want general-news alone: the address-named ones send no server name", got)
	}
	if got := names(sites.Candidates); got != "candidate-shop" {
		t.Errorf("candidates = %s, want candidate-shop alone", got)
	}
	if got := strings.Join(testCountryNames(sites, "de"), ","); got != "de-one" {
		t.Errorf("country de = %s, want de-one alone", got)
	}

	refused := []string{}
	for _, refusal := range sites.Refused {
		refused = append(refused, refusal.Reason+" "+refusal.String())
	}
	want := []struct {
		list    string
		name    string
		address string
	}{
		{list: "destinations", name: "trace-by-address", address: "192.0.2.1"},
		{list: "destinations", name: "robots-by-v6-address", address: "2001:db8::1"},
		{list: "candidates", name: "resolver-by-address", address: "198.51.100.53"},
		{list: "countries.de", name: "de-by-address", address: "203.0.113.9"},
	}
	if len(sites.Refused) != len(want) {
		t.Fatalf("refused %d entries %v, want the %d address-named ones", len(sites.Refused), refused, len(want))
	}
	for i, c := range want {
		refusal := sites.Refused[i]
		text := refusal.String()
		if refusal.Reason != "ip_literal" || !strings.HasPrefix(text, c.list+" entry \""+c.name+"\" ") ||
			!strings.Contains(refusal.Detail, c.address) || !strings.Contains(refusal.Detail, "SNI") {
			t.Errorf("refusal %d = %s %s, want ip_literal of %s entry %q naming %s and the missing server name (SNI)", i, refusal.Reason, text, c.list, c.name, c.address)
		}
	}

	// the stored rows under the refused names, active as before the rule
	stored := []*model.ProviderEgressDestination{}
	for _, name := range []string{"trace-by-address", "robots-by-v6-address", "resolver-by-address"} {
		stored = append(stored, &model.ProviderEgressDestination{Name: name, Active: true})
	}
	// a fixed seed, so a run replays
	pool, err := BuildProviderEgressDestinationPool(sites.configuredRows(stored), sites.Profile, time.Date(2026, time.December, 5, 9, 0, 0, 0, time.UTC), 0, rand.New(rand.NewPCG(1, 0)))
	if err != nil {
		t.Fatal(err)
	}
	served := []string{}
	for _, destination := range pool.Destinations {
		served = append(served, destination.Name)
	}
	slices.Sort(served)
	if got := strings.Join(served, ","); got != "general-news" {
		t.Errorf("served pool = %s, want general-news alone", got)
	}
	testProviderEgressCatalogServesWhatItParses(t, sites)
}

// Each address-named entry is counted under the parse stage on every read,
// like the other refusals, so a catalog that brings one back shows in
// urnetwork_egress_site_catalog_refusals_total and in the [egresssites] log.
func TestLoadProviderEgressSitesCountsUrlsNamingAnIpAddress(t *testing.T) {
	t.Cleanup(server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(testIpLiteralCatalog)))
	count := func() float64 {
		return testutil.ToFloat64(providerEgressCatalogRefusalsTotal.WithLabelValues(ProviderEgressRefusalStageParse, "ip_literal"))
	}
	before := count()
	if _, err := LoadProviderEgressSites(); err != nil {
		t.Fatal(err)
	}
	if got := count() - before; got != 4 {
		t.Errorf("ip_literal refusals counted %v times for one read, want 4", got)
	}
}

// A file whose every destination names an IP address leaves the prober no
// destination it could fairly load, so the parse refuses it whole, as it does
// a file with no destination at all.
func TestParseProviderEgressSitesRefusesACatalogNamingNoHost(t *testing.T) {
	_, err := ParseProviderEgressSites(func(out any) error {
		return yaml.Unmarshal([]byte(`schema_version: 1
destinations:
  - {name: trace-by-address, class: connectivity, category: echo, url: "https://192.0.2.1/cdn-cgi/trace", verify: {kind: contains, text: "ip="}}
`), out)
	})
	if err == nil {
		t.Fatal("a catalog whose only destination names an IP address was accepted")
	}
}
