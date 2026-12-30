package controller

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The checkpoint store keeps a stored checkpoint, which holds the same totals,
// and replaces it only when told that it cannot be used.
func TestStLedgerV2CheckpointStoreReplacesOnlyWhenTold(t *testing.T) {
	SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
	t.Cleanup(func() { SetStLedgerV2ObjectStore(nil) })
	through := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	store := stLedgerV2CheckpointStore{}
	for _, c := range []struct {
		data    string
		replace bool
		want    string
	}{
		{"first", false, "first"},
		{"second", false, "first"},
		{"third", true, "third"},
		{"fourth", false, "third"},
	} {
		if err := store.Put(t.Context(), "2/f", through, []byte(c.data), c.replace); err != nil {
			t.Fatal(err)
		}
		if data, ok, err := store.Read(t.Context(), "2/f", through); err != nil || !ok || string(data) != c.want {
			t.Fatalf("after saving %q (replace %t) the store holds %q (%t, %v), want %q", c.data, c.replace, data, ok, err, c.want)
		}
	}
	if throughs, err := store.Throughs(t.Context(), "2/f"); err != nil || len(throughs) != 1 {
		t.Fatalf("listed %v (%v)", throughs, err)
	}
}

// Each problem counted is dated, so one counted before a process's first scrape
// can be seen; one that is not counted is not.
func TestStLedgerV2UsageCheckpointProblemsAreDated(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	previousNow, previousSink := stLedgerV2EpochReadNow, stLedgerV2AlertSink
	stLedgerV2EpochReadNow = func() time.Time { return now }
	stLedgerV2AlertSink = func(string, string, string) {}
	stLedgerV2Alerted.Clear()
	stLedgerV2UsageCheckpointProblemTime.Reset()
	t.Cleanup(func() {
		stLedgerV2EpochReadNow, stLedgerV2AlertSink = previousNow, previousSink
		stLedgerV2Alerted.Clear()
	})
	report := stLedgerV2UsageCheckpointReport(ledgerV2TestConfig(), DefaultStLedgerV2EpochReadSettings(), false)
	report(&model.StEpochUsageCheckpointProblem{Kind: model.StEpochUsageCheckpointMissing, Epoch: 11, EarningStart: now.Add(-time.Hour)})
	report(&model.StEpochUsageCheckpointProblem{Kind: model.StEpochUsageCheckpointRefused, Epoch: 11, EarningStart: now.Add(-100 * time.Hour)})
	for kind, want := range map[string]float64{model.StEpochUsageCheckpointMissing: 0, model.StEpochUsageCheckpointRefused: float64(now.Unix())} {
		if got := testutil.ToFloat64(stLedgerV2UsageCheckpointProblemTime.WithLabelValues(kind)); got != want {
			t.Errorf("the last %s is dated %v, want %v", kind, got, want)
		}
	}
}
