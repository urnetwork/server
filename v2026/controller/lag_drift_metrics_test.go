package controller

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A process that has finished no drift run exports no drift processing
// histogram. Every service that links the controller registers it, about 160
// processes, and a plain histogram exported 12 zero buckets from each, which
// the lag-dev latency panel read at every step. A run without a finish starts
// no series either; the first finished run starts the one series, with its
// time in its buckets.
func TestLagDriftProcessingHistogramExportsNothingBeforeAFinishedRun(t *testing.T) {
	histogram := newLagDriftProcessingHistogram()
	if count := testutil.CollectAndCount(histogram); count != 0 {
		t.Fatalf("a process without a finished run exports %d drift processing series, want none", count)
	}

	observeLagDriftProcessing(histogram, nil)
	if count := testutil.CollectAndCount(histogram); count != 0 {
		t.Fatalf("a run without a finish started %d drift processing series, want none", count)
	}

	finishToComplete := 3 * time.Second
	observeLagDriftProcessing(histogram, &finishToComplete)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(histogram)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 1 || families[0].GetName() != "urnetwork_lag_drift_processing_seconds" {
		t.Fatalf("families after a finished run: %v, want urnetwork_lag_drift_processing_seconds alone", families)
	}
	metrics := families[0].GetMetric()
	if len(metrics) != 1 {
		t.Fatalf("a finished run started %d series, want 1", len(metrics))
	}
	if labels := metrics[0].GetLabel(); len(labels) != 0 {
		t.Fatalf("the series carries labels %v, want none", labels)
	}
	observed := metrics[0].GetHistogram()
	if observed.GetSampleCount() != 1 || observed.GetSampleSum() != 3 {
		t.Fatalf("count %d and sum %v after one 3 s run, want 1 and 3", observed.GetSampleCount(), observed.GetSampleSum())
	}
	for _, bucket := range observed.GetBucket() {
		want := uint64(0)
		if 3 <= bucket.GetUpperBound() {
			want = 1
		}
		if bucket.GetCumulativeCount() != want {
			t.Errorf("bucket le=%v holds %d, want %d", bucket.GetUpperBound(), bucket.GetCumulativeCount(), want)
		}
	}
}
