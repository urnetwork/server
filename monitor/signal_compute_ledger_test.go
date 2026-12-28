package monitor

// SIGNALS.md §33.1 (CSRV-M12-06): each ledger page at its line and not below it, on recorded series.

import (
	"testing"
)

// Settlement lag pages at 61 s and not at 59 s.
func TestComputeSettlementLagPagesPastSixtySeconds(t *testing.T) {
	settings := computeTestSettings("ledger")
	for _, c := range []struct {
		lag   float64
		pages bool
	}{{lag: 61, pages: true}, {lag: 59, pages: false}} {
		findings := computeFamilyJudge(computeLedgerFamily(), settings, []*sidecarStorageSample{
			computeTestLive(),
			computeTestSample("compute-settlement-lag", "lag", c.lag, nil),
		})
		lag := computeTestFindings(findings, "compute-settlement-lag")["compute"]
		if lag.healthy == c.pages || lag.unobservable || (c.pages && (lag.tier != tierPage || lag.sustain != settings.PageSustain)) {
			t.Errorf("a lag of %.0f s: %+v", c.lag, lag)
		}
	}
}

// An operation row open past 24 hours, or settled and unbooked past 60 s, pages; one under both does not.
func TestComputeOpStalePagesPastEitherLine(t *testing.T) {
	settings := computeTestSettings("ledger")
	for _, c := range []struct {
		open, settled float64
		pages         bool
	}{
		{open: 24*60*60 + 1, settled: 0, pages: true},
		{open: 0, settled: 61, pages: true},
		{open: 24*60*60 - 1, settled: 59, pages: false},
	} {
		findings := computeFamilyJudge(computeLedgerFamily(), settings, []*sidecarStorageSample{
			computeTestLive(),
			computeTestSample("compute-op-stale", "open", c.open, nil),
			computeTestSample("compute-op-stale", "settled", c.settled, nil),
		})
		if stale := computeTestFindings(findings, "compute-op-stale")["compute"]; stale.healthy == c.pages || stale.unobservable {
			t.Errorf("open %.0f s, settled %.0f s: %+v", c.open, c.settled, stale)
		}
	}
}

// compute_rollup_day's alarm, and compute_auto_renew's of another plan its store has not ended, each page within the window.
func TestComputeLedgerAlarms(t *testing.T) {
	settings := computeTestSettings("ledger")
	findings := computeFamilyJudge(computeLedgerFamily(), settings, []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-rollup-mismatch", "alarms", 1, nil),
		computeTestSample("compute-other-plan", "alarms", 1, nil),
	})
	for _, class := range []string{"compute-rollup-mismatch", "compute-other-plan"} {
		if alarm := computeTestFindings(findings, class)["compute"]; alarm.healthy {
			t.Errorf("%s: %+v", class, alarm)
		}
	}
}

// Each model is its own target. Nothing identifies a device or network.
func TestComputeCacheDayPagesEachAffectedModel(t *testing.T) {
	findings := computeFamilyJudge(computeLedgerFamily(), computeTestSettings("ledger"), []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-cache-day", "alarm", 1, map[string]string{"model": "test-code"}),
		computeTestSample("compute-cache-day", "alarm", 1, map[string]string{"model": "test-research"}),
		computeTestSample("compute-cache-day", "alarm", 0, map[string]string{"model": "test-chat"}),
	})
	pages := computeTestFindings(findings, "compute-cache-day")
	if len(pages) != 3 || pages["test-code"].healthy || pages["test-research"].healthy || !pages["test-chat"].healthy {
		t.Fatalf("model pages %+v", pages)
	}
}
