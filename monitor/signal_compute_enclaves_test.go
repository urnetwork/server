package monitor

// SIGNALS.md §33.5 (CSRV-M12-06): the enclaves' family reports whether its series is current and a room nobody owns.

import (
	"testing"
)

// Live and with no alarm, the family finds nothing wrong; with no current series it reads blind.
func TestComputeEnclavesReportTheirLiveness(t *testing.T) {
	settings := computeTestSettings("enclaves")
	for _, finding := range computeFamilyJudge(computeEnclavesFamily(), settings, []*sidecarStorageSample{computeTestLive()}) {
		if !finding.healthy {
			t.Errorf("a live family reports %+v", finding)
		}
	}
	findings := computeFamilyJudge(computeEnclavesFamily(), settings, nil)
	if len(findings) != 1 || findings[0].class != "compute-enclaves-unobservable" || !findings[0].isUnobservable() {
		t.Errorf("a family with no series reports %+v", findings)
	}
}
