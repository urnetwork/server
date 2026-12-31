// The served catalog while the deployment's file is missing or refused
// (provider_egress_catalog_last_good.go): what is served, what is kept, and what
// a deployment without any catalog does.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

const (
	testOlderCatalogConfigVersion = "2026.10.13-synthetic+1000000100"
	testNewerCatalogConfigVersion = "2026.10.13-synthetic+1000000200"
)

// A file no reader can use, whatever the reader.
const testRefusedCatalog = "schema_version: 2\n"

// A catalog of count general sites, and one German site.
func testCatalogOf(count int, extra string) string {
	catalog := strings.Builder{}
	catalog.WriteString("schema_version: 1\ndestinations:\n")
	for i := range count {
		fmt.Fprintf(&catalog, "  - {name: general-%02d, class: site, category: reference, url: \"https://general-%02d.example/\"}\n", i, i)
	}
	catalog.WriteString(extra)
	catalog.WriteString("countries:\n  de:\n    - {name: de-site, class: site, category: news, url: \"https://de-news.example/\"}\n")
	return catalog.String()
}

// Stands in for one deployment's store, so a test needs no database, and gives
// this process a config version. Every offered text is recorded.
type testCatalogStore struct {
	stored *model.ProviderEgressCatalog
	// raised by a read and by a store
	readErr  error
	storeErr error
	offered  []string
}

func newTestCatalogStore(t testing.TB) *testCatalogStore {
	t.Helper()
	self := &testCatalogStore{}
	get, store, configVersion, offer := getProviderEgressCatalog, storeProviderEgressCatalog, providerEgressCatalogConfigVersion, providerEgressCatalogStore
	t.Cleanup(func() {
		getProviderEgressCatalog, storeProviderEgressCatalog, providerEgressCatalogConfigVersion, providerEgressCatalogStore = get, store, configVersion, offer
	})
	getProviderEgressCatalog = func(ctx context.Context) *model.ProviderEgressCatalog {
		server.Raise(self.readErr)
		return self.stored
	}
	storeProviderEgressCatalog = func(ctx context.Context, configVersion string, content []byte) bool {
		self.offered = append(self.offered, string(content))
		server.Raise(self.storeErr)
		self.stored = &model.ProviderEgressCatalog{ConfigVersion: configVersion, Content: content}
		return true
	}
	providerEgressCatalogConfigVersion = func() string { return testNewerCatalogConfigVersion }
	providerEgressCatalogStore = &providerEgressCatalogOffer{settings: DefaultProviderEgressCatalogSettings()}
	return self
}

func testCatalogLoads(source string) float64 {
	return testutil.ToFloat64(providerEgressCatalogLoadsTotal.WithLabelValues(source))
}

func pushTestCatalog(text string) func() {
	return server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, []byte(text))
}

// One broken entry of a general list is refused alone and named, up to one in
// twenty. Past that the file is refused whole, with every problem named: a file
// that lost more is not the catalog its author meant.
func TestCatalogRefusesASingleBrokenGeneralEntryAlone(t *testing.T) {
	broken := func(count int) string {
		text := strings.Builder{}
		for i := range count {
			fmt.Fprintf(&text, "  - {name: broken-%02d, class: site, category: reference, url: \"http://broken-%02d.example/\"}\n", i, i)
		}
		return text.String()
	}
	for _, c := range []struct {
		good, broken int
		whole        bool
	}{
		{good: 39, broken: 1},
		{good: 38, broken: 2},
		{good: 37, broken: 3, whole: true},
		{good: 2, broken: 1, whole: true},
	} {
		sites, err := testParseProviderEgressSites(testCatalogOf(c.good, broken(c.broken)))
		if c.whole {
			if err == nil || !strings.Contains(err.Error(), "broken-00") || !strings.Contains(err.Error(), fmt.Sprintf("%d of %d destinations", c.broken, c.good+c.broken)) {
				t.Errorf("%d broken of %d: error %v, want the file refused with its entries named", c.broken, c.good+c.broken, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%d broken of %d refused the file: %v", c.broken, c.good+c.broken, err)
			continue
		}
		if len(sites.Destinations) != c.good || len(sites.Refused) != c.broken || len(sites.Countries["de"]) != 1 {
			t.Errorf("%d broken of %d: %d destinations, refused %v", c.broken, c.good+c.broken, len(sites.Destinations), sites.Refused)
			continue
		}
		if refusal := sites.Refused[0]; refusal.Reason != ProviderEgressRefusalGeneralInvalid || refusal.Name != "broken-00" || refusal.List != "destinations" ||
			!strings.HasPrefix(refusal.String(), `destinations entry "broken-00" cannot be run: `) {
			t.Errorf("refusal = %+v (%s)", refusal, refusal)
		}
	}
}

// A repeated name costs the second entry, and a broken candidate its own.
func TestCatalogRefusesARepeatedNameAndABrokenCandidateAlone(t *testing.T) {
	candidates := strings.Builder{}
	candidates.WriteString("candidates:\n")
	for i := range 20 {
		fmt.Fprintf(&candidates, "  - {name: candidate-%02d, class: site, category: reference, url: \"https://candidate-%02d.example/\"}\n", i, i)
	}
	candidates.WriteString("  - {name: no-category, class: site, url: \"https://no-category.example/\"}\n")
	sites, err := testParseProviderEgressSites(testCatalogOf(30, "  - {name: general-07, class: site, category: reference, url: \"https://other.example/\"}\n"+candidates.String()))
	if err != nil {
		t.Fatalf("the file was refused: %v", err)
	}
	if len(sites.Destinations) != 30 || len(sites.Candidates) != 20 || len(sites.Refused) != 2 {
		t.Fatalf("%d destinations, %d candidates, refused %v", len(sites.Destinations), len(sites.Candidates), sites.Refused)
	}
	for _, row := range sites.Destinations {
		if row.Name == "general-07" && row.Url != "https://general-07.example/" {
			t.Errorf("the repeated name replaced the first entry with %s", row.Url)
		}
	}
	if first, second := sites.Refused[0], sites.Refused[1]; first.Name != "general-07" || first.List != "destinations" || second.Name != "no-category" || second.List != "" {
		t.Errorf("refused %v", sites.Refused)
	}
}

// A file that is refused is served by the last one that loaded, whole: lists,
// settings and profile. The text it fell back to is not offered to the store
// again, and the loads are counted by where they came from.
func TestServedCatalogFallsBackToTheLastGoodOne(t *testing.T) {
	store := newTestCatalogStore(t)
	good := testCatalogOf(3, "settings:\n  site_min_samples: 321\nprofile:\n  user_agent: synthetic-agent/1.0\n")
	defer pushTestCatalog(good)()
	want, err := LoadServedProviderEgressSites(t.Context())
	if err != nil {
		t.Fatalf("the good file: %v", err)
	}
	if len(store.offered) != 1 || store.offered[0] != good {
		t.Fatalf("a good file was offered to the store as %q, want its text once", store.offered)
	}

	defer pushTestCatalog(testRefusedCatalog)()
	fromFile, lastGood, none := testCatalogLoads("file"), testCatalogLoads("last_good"), testCatalogLoads("none")
	for range 3 {
		sites, err := LoadServedProviderEgressSites(t.Context())
		if err != nil {
			t.Fatalf("a refused file stopped the catalog although one had loaded: %v", err)
		}
		gotJson, _ := json.Marshal(sites)
		wantJson, _ := json.Marshal(want)
		if string(gotJson) != string(wantJson) || sites.Settings.SiteMinSamples != 321 || sites.Profile.UserAgent != "synthetic-agent/1.0" {
			t.Fatalf("served %s, want the last good catalog %s", gotJson, wantJson)
		}
	}
	if len(store.offered) != 1 {
		t.Errorf("the last good text was offered to the store again: %d offers", len(store.offered))
	}
	if a, b, c := testCatalogLoads("file")-fromFile, testCatalogLoads("last_good")-lastGood, testCatalogLoads("none")-none; a != 0 || b != 3 || c != 0 {
		t.Errorf("counted %v file, %v last good and %v missing loads, want 0, 3 and 0", a, b, c)
	}
	// the monitor judges the file, not what is served in its place
	if _, err := LoadProviderEgressSites(); err == nil {
		t.Error("the file's own reader answered with the last good catalog")
	}
}

// A deployment that never loaded a catalog, one whose stored catalog no longer
// parses, and one whose database does not answer have none: the error is the
// file's, no site is made up, and the loads say so.
func TestServedCatalogWithoutALastGoodOneServesNothing(t *testing.T) {
	store := newTestCatalogStore(t)
	defer pushTestCatalog(testRefusedCatalog)()
	_, fileErr := LoadProviderEgressSites()
	if fileErr == nil {
		t.Fatal("the refused file loaded")
	}
	for _, c := range []struct {
		name    string
		stored  *model.ProviderEgressCatalog
		readErr error
	}{
		{name: "no catalog ever"},
		{name: "a stored catalog the parse refuses", stored: &model.ProviderEgressCatalog{Content: []byte(testRefusedCatalog)}},
		{name: "a database that does not answer", stored: &model.ProviderEgressCatalog{Content: []byte(testCatalogOf(1, ""))}, readErr: errors.New("synthetic database failure")},
	} {
		store.stored, store.readErr = c.stored, c.readErr
		none := testCatalogLoads("none")
		sites, err := LoadServedProviderEgressSites(t.Context())
		if sites != nil || err == nil || err.Error() != fileErr.Error() {
			t.Errorf("%s: sites %v, error %v; want none and the file's error", c.name, sites, err)
		}
		if got := testCatalogLoads("none") - none; got != 1 {
			t.Errorf("%s: %v missing loads counted, want 1", c.name, got)
		}
	}
	if len(store.offered) != 0 {
		t.Errorf("a refused file was offered to the store: %q", store.offered)
	}
}

// A good file is offered to the store once per version, however many requests
// load it. A store that fails never costs the caller its catalog, and the file is
// offered again after the retry interval.
func TestGoodCatalogIsOfferedToTheStoreOnce(t *testing.T) {
	store := newTestCatalogStore(t)
	store.storeErr = errors.New("synthetic database failure")
	providerEgressCatalogStore = &providerEgressCatalogOffer{settings: &ProviderEgressCatalogSettings{StoreRetryInterval: time.Hour}}
	defer pushTestCatalog(testCatalogOf(2, ""))()
	load := func() {
		t.Helper()
		if sites, err := LoadServedProviderEgressSites(t.Context()); err != nil || len(sites.Destinations) != 2 {
			t.Fatalf("a good file served %v, %v", sites, err)
		}
	}
	for range 3 {
		load()
	}
	if len(store.offered) != 1 {
		t.Fatalf("a failing store was offered the file %d times within the retry interval, want once", len(store.offered))
	}

	providerEgressCatalogStore.retryTime = time.Time{}
	store.storeErr = nil
	for range 3 {
		load()
	}
	if len(store.offered) != 2 || store.stored == nil {
		t.Fatalf("after the retry interval the file was offered %d times in all, want twice", len(store.offered))
	}

	defer pushTestCatalog(testCatalogOf(2, "") + "\n")()
	load()
	if len(store.offered) != 3 {
		t.Fatalf("a changed file was offered %d times in all, want three", len(store.offered))
	}
}

// The ingest places an outcome by the catalog its destination was served from:
// with the file refused, a country site of the last good catalog is still that
// country's, not an unrecognized destination, and a general one is configured.
// The last good catalog is read once a minute, not once per outcome.
func TestUrlSourcesFollowTheLastGoodCatalog(t *testing.T) {
	store := newTestCatalogStore(t)
	store.stored = &model.ProviderEgressCatalog{ConfigVersion: testOlderCatalogConfigVersion, Content: []byte(testCatalogOf(2, ""))}
	defer pushTestCatalog(testRefusedCatalog)()
	lastGood := testCatalogLoads("last_good")
	for range 3 {
		sources := getProviderEgressUrlSources(t.Context())
		source, countries := sources.of(egresshealth.Destination{Name: "de-site"})
		if source != model.ProviderEgressUrlSourceCountry || len(countries) != 1 || countries[0] != "de" || !sources.configured("general-01") {
			t.Fatalf("a site of the served catalog was placed %s of %v (general configured %t)", source, countries, sources.configured("general-01"))
		}
	}
	if got := testCatalogLoads("last_good") - lastGood; got != 1 {
		t.Errorf("the last good catalog was loaded %v times for three outcomes, want once", got)
	}
	if len(store.offered) != 0 {
		t.Errorf("the ingest offered a catalog to the store: %d", len(store.offered))
	}
}

// Two hosts take a config release at different times. The newer release's file
// is refused, the older one's is good, and both serve at once: the host with the
// refused file serves the same pool, version included, and neither the older
// host nor the fallback changes what is kept. A repaired release then takes its
// place, and the older host does not put its own text back.
func TestServedPoolStaysTheSameWhileAConfigReleaseIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		configVersion := providerEgressCatalogConfigVersion
		t.Cleanup(func() { providerEgressCatalogConfigVersion = configVersion })
		// one host's pool request, as a process that has just started
		host := func(version string, catalog string) *egresshealth.Pool {
			t.Helper()
			providerEgressCatalogConfigVersion = func() string { return version }
			defer pushTestCatalog(catalog)()
			pool, err := GetProviderEgressDestinationPool(ctx)
			if err != nil {
				t.Fatalf("config %s: %v", version, err)
			}
			return pool
		}
		kept := func() string {
			t.Helper()
			stored := model.GetProviderEgressCatalog(ctx)
			if stored == nil {
				t.Fatal("no catalog is kept")
			}
			return stored.ConfigVersion + "\n" + string(stored.Content)
		}

		// a country's sites that are not scored yet are served while the checks are
		// on, which is a setting of the catalog
		countrySites := func(pool *egresshealth.Pool) string {
			sites, _ := pool.CountryCheckList("de")
			names := []string{}
			for _, site := range sites {
				names = append(names, site.Name)
			}
			return strings.Join(names, " ")
		}

		older := testCatalogOf(4, "settings:\n  country_checks: true\n")
		before := host(testOlderCatalogConfigVersion, older)
		if names := countrySites(before); names != "de-site" {
			t.Fatalf("the good file serves the country's sites %q, want de-site", names)
		}
		if want := testOlderCatalogConfigVersion + "\n" + older; kept() != want {
			t.Fatalf("kept %q, want the older release's text", kept())
		}
		for range 2 {
			after := host(testNewerCatalogConfigVersion, testRefusedCatalog)
			if after.Version != before.Version || len(after.Destinations) != len(before.Destinations) || countrySites(after) != countrySites(before) {
				t.Fatalf(
					"a refused file serves pool %d with %d destinations and the country's sites %q, want %d with %d and %q",
					after.Version, len(after.Destinations), countrySites(after), before.Version, len(before.Destinations), countrySites(before),
				)
			}
			if again := host(testOlderCatalogConfigVersion, older); again.Version != before.Version {
				t.Fatalf("the older host serves pool %d, want %d", again.Version, before.Version)
			}
			if want := testOlderCatalogConfigVersion + "\n" + older; kept() != want {
				t.Fatalf("a refused file changed what is kept to %q", kept())
			}
		}

		repaired := testCatalogOf(5, "")
		if pool := host(testNewerCatalogConfigVersion, repaired); len(pool.Destinations) != 5 {
			t.Fatalf("the repaired file serves %d destinations, want 5", len(pool.Destinations))
		}
		host(testOlderCatalogConfigVersion, older)
		if want := testNewerCatalogConfigVersion + "\n" + repaired; kept() != want {
			t.Fatalf("a host on the older release put its text back: kept %q", kept())
		}
	})
}

// The first start without a usable file builds no pool and stores no row: the
// route answers with the failure, and no site comes from the code.
func TestFirstStartWithoutAUsableCatalogServesNoPool(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer pushTestCatalog(testRefusedCatalog)()
		if pool, err := GetProviderEgressDestinationPool(ctx); err == nil {
			t.Fatalf("served %d destinations without a catalog", len(pool.Destinations))
		}
		if rows := model.GetProviderEgressDestinations(ctx); len(rows) != 0 {
			t.Errorf("%d destinations were seeded without a catalog", len(rows))
		}
		if stored := model.GetProviderEgressCatalog(ctx); stored != nil {
			t.Errorf("a refused file was kept: %q", stored.Content)
		}
	})
}
