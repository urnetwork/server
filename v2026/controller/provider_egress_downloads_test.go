package controller

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
)

const testDownloads = `downloads:
  - {name: installer, url: "https://files.example/big.iso", byte_count: 104857600}
  - {name: archive, url: "https://archive.example/big.tar", byte_count: 52428800}
`

// The files a full test loads reach the served pool, and the pool's version
// moves with them; a catalog without any serves the pool, and the version, it
// always did.
func TestQualityprobeCatalogServesDownloads(t *testing.T) {
	_, without := testIpFamilyPool(t, testIpFamilyCatalog)
	sites, pool := testIpFamilyPool(t, testIpFamilyCatalog+testDownloads)
	want := []download.Target{
		{Name: "installer", Url: "https://files.example/big.iso", ByteCount: 104857600},
		{Name: "archive", Url: "https://archive.example/big.tar", ByteCount: 52428800},
	}
	if len(sites.Refused) != 0 || !reflect.DeepEqual(pool.Downloads, want) {
		t.Fatalf("downloads served as %+v, refused %v", pool.Downloads, sites.Refused)
	}
	if without.Downloads != nil || without.Version == pool.Version {
		t.Fatalf("without downloads: %+v, version %d (with: %d)", without.Downloads, without.Version, pool.Version)
	}
	if _, empty := testIpFamilyPool(t, testIpFamilyCatalog+"downloads: []\n"); empty.Version != without.Version {
		t.Fatalf("an empty list moved the version from %d to %d", without.Version, empty.Version)
	}
}

// An unusable file is refused alone, by name, and never stops URL measurement:
// the destinations and the other files are served.
func TestQualityprobeCatalogRefusesADownloadAlone(t *testing.T) {
	for _, entry := range []string{
		`{name: plain, url: "http://c.example/f", byte_count: 104857600}`,
		`{name: small, url: "https://c.example/f", byte_count: 1048576}`,
		`{name: no-size, url: "https://c.example/f"}`,
		`{name: address, url: "https://192.0.2.7/f", byte_count: 104857600}`,
		`{name: installer, url: "https://c.example/f", byte_count: 104857600}`,
		`{name: same-host, url: "https://archive.example/f", byte_count: 104857600}`,
	} {
		sites, pool := testIpFamilyPool(t, testIpFamilyCatalog+testDownloads+"  - "+entry+"\n")
		if len(pool.Downloads) != 2 || len(sites.Destinations) != 4 || len(sites.Refused) != 1 {
			t.Fatalf("%s: %d downloads, %d destinations, refused %v", entry, len(pool.Downloads), len(sites.Destinations), sites.Refused)
		}
		if refusal := sites.Refused[0]; refusal.Reason != ProviderEgressRefusalDownloadInvalid || !strings.HasPrefix(refusal.String(), `downloads entry "`) {
			t.Fatalf("%s: refused as %s %s", entry, refusal.Reason, refusal)
		}
	}
}

// A site at rest is left out, and the others are served in their order.
func TestQualityprobeCatalogLeavesOutDownloadsAtRest(t *testing.T) {
	targets := []download.Target{
		{Name: "a", Url: "https://a.example/file", ByteCount: download.MinTargetByteCount},
		{Name: "b", Url: "https://B.example/file", ByteCount: download.MinTargetByteCount},
		{Name: "c", Url: "https://c.example/file", ByteCount: download.MinTargetByteCount},
	}
	if awake := downloadsNotAtRest(targets, map[string]bool{"b.example": true}); len(awake) != 2 || awake[0].Name != "a" || awake[1].Name != "c" {
		t.Errorf("served %+v", awake)
	}
	if a, b := testutil.ToFloat64(providerDownloadSiteAtRest.WithLabelValues("a.example")), testutil.ToFloat64(providerDownloadSiteAtRest.WithLabelValues("b.example")); a != 0 || b != 1 {
		t.Errorf("at rest: %f and %f", a, b)
	}
	if awake := downloadsNotAtRest(targets, nil); len(awake) != 3 {
		t.Errorf("without a rest: %+v", awake)
	}
}

func TestProviderDownloadRestMetricCanBePushed(t *testing.T) {
	providerDownloadSiteAtRest.WithLabelValues("push-test.example").Set(1)
	t.Cleanup(func() { providerDownloadSiteAtRest.DeleteLabelValues("push-test.example") })
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(providerDownloadSiteAtRest)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	pusher := push.New(receiver.URL, "api").Gatherer(registry)
	for _, label := range server.StatsPushReservedLabelNames() {
		if label != "job" {
			pusher.Grouping(label, "test")
		}
	}
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
}
