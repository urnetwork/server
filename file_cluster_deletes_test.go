package server

// A block asked to delete for real that may not says so (file_cluster_deletes.go; owner decision 1586): each reason in
// turn as sidecar.yml's records and the clusters' own build change, on the gauge the monitor reads, and nothing said while
// purge and drop both read observe.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/sidecar/sidecartest"
)

func TestFileClusterDeletesWithheldSaysWhy(t *testing.T) {
	store := newFakeS3(1, "build-1")
	for _, key := range []string{"meta-bucket/" + fileClusterSentinelKey, "seg-bucket/" + fileClusterSentinelKey} {
		store.objects[key] = &fakeS3Object{body: []byte("synthetic"), etag: "etag-synthetic"}
	}
	settings := fileClusterTestSettings(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()))
	settings.NoChecks = true
	config := &SidecarConfig{}
	clusters, err := newFileClusters(t.Context(), fileClusterTestConfigs("host-a.example:9000"), settings, func(tls bool) (http.RoundTripper, error) {
		return store.transport("any"), nil
	}, func() *SidecarConfig { return config })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clusters.Close)
	const on = "sidecar:\n  format2: {purge: on, drop: on}\n"
	for _, c := range []struct {
		label string
		yaml  string
		// part of each cluster's reason, empty for none
		meta string
		seg  string
	}{
		{label: "observe asks for nothing", yaml: "sidecar:\n  format2: {purge: observe, drop: observe}\n"},
		{label: "no build recorded", yaml: on, meta: "records no settle_passed_build", seg: "records no settle_passed_build"},
		{
			label: "another build recorded",
			yaml:  on + "  file_clusters:\n    meta-1: {settle_passed_build: build-0}\n    seg-1: {settle_passed_build: build-1, hdd_capacity_ops: 900}\n",
			meta:  `runs build "build-1", and sidecar.yml records "build-0"`,
		},
		{
			label: "no capacity recorded",
			yaml:  on + "  file_clusters:\n    meta-1: {settle_passed_build: build-1}\n    seg-1: {settle_passed_build: build-1}\n",
			seg:   "records no hdd_capacity_ops",
		},
		{
			label: "both recorded",
			yaml:  on + "  file_clusters:\n    meta-1: {settle_passed_build: build-1}\n    seg-1: {settle_passed_build: build-1, hdd_capacity_ops: 900}\n",
		},
	} {
		if config, err = parseSidecarConfig([]byte(c.yaml)); err != nil {
			t.Fatal(err)
		}
		clusters.Check(t.Context())
		for clusterId, want := range map[string]string{"meta-1": c.meta, "seg-1": c.seg} {
			why := clusters.DeletesWithheld(clusterId)
			if (why == "") != (want == "") || !strings.Contains(why, want) {
				t.Errorf("%s: %s withholds %q, want %q", c.label, clusterId, why, want)
			}
			wantGauge := 0.0
			if want != "" {
				wantGauge = 1
			}
			if got := testutil.ToFloat64(fileClusterDeletesWithheldGauge.WithLabelValues(clusterId)); got != wantGauge {
				t.Errorf("%s: %s's gauge reads %v, want %v", c.label, clusterId, got, wantGauge)
			}
		}
	}
	// a purge is withheld exactly where the check that every DELETE reads refuses
	if !clusters.clusterIdClusters["meta-1"].SettlePassed() || !clusters.clusterIdClusters["seg-1"].SettlePassed() {
		t.Error("clusters that withhold nothing have not passed settle")
	}
}
