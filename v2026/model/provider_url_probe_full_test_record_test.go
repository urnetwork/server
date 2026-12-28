package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// What each stored turn tells about the full test. A download without a figure
// counts as a try whatever ended it, so no provider is asked without end. Only
// a turn that had no file to download says nothing, and so does a passed web
// check without a full test.
func TestProviderFullTestResultOfATurn(t *testing.T) {
	fullTest := func(outcome download.Outcome, reason string) *egresshealth.UrlProbeEvidence {
		return &egresshealth.UrlProbeEvidence{FullTest: &egresshealth.UrlProbeFullTestEvidence{
			Download: egresshealth.UrlProbeDownloadEvidence{Outcome: outcome, Reason: reason},
		}}
	}
	for _, test := range []struct {
		name     string
		evidence *egresshealth.UrlProbeEvidence
		okCount  int
		total    int
		result   providerFullTestResult
		ok       bool
	}{
		{"measured", fullTest(download.OutcomeMeasured, ""), 1, 1, providerFullTestMeasured, true},
		// a later leg of the web check failed after the test was made
		{"measured, the load failed later", fullTest(download.OutcomeMeasured, ""), 0, 1, providerFullTestMeasured, true},
		{"failed", fullTest(download.OutcomeFailed, ""), 1, 1, providerFullTestFailed, true},
		{"no time left", fullTest(download.OutcomeNotTested, egresshealth.UrlProbeNotTestedNoTime), 1, 1, providerFullTestNoFigure, true},
		{"refused by its site", fullTest(download.OutcomeRefusedBySite, ""), 1, 1, providerFullTestNoFigure, true},
		{"no file", fullTest(download.OutcomeNotTested, egresshealth.UrlProbeNotTestedNoFile), 1, 1, "", false},
		{"no test, the web check passed", &egresshealth.UrlProbeEvidence{}, 1, 1, "", false},
		{"no test, the web check failed", &egresshealth.UrlProbeEvidence{}, 0, 1, providerFullTestNoWebCheck, true},
		{"nothing measured", &egresshealth.UrlProbeEvidence{}, 0, 0, "", false},
		{"no URL turn", nil, 0, 1, "", false},
	} {
		result, ok := providerFullTestResultOf(&ProviderEgressHealth{UrlProbeEvidence: test.evidence, OKCount: test.okCount, Total: test.total})
		if ok != test.ok || ok && result != test.result {
			t.Errorf("%s: %q %t, want %q %t", test.name, result, ok, test.result, test.ok)
		}
	}
}

// The whole way of a full test: a claim marks the turn of a provider that is
// due, the turn's outcome is stored with its download, and the provider is not
// due at its next turn. One whose turn stored no download is asked again.
func TestProviderFullTestFromTheClaimToItsResult(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultProviderFullTestSettings()
		at := server.NowUtc().Truncate(time.Second).Add(-time.Hour)
		clientIds := testingUrlCompletionClients(t, at.Add(-time.Hour), 2)
		connect.AssertEqual(t, publishProviderFullTestOffer(ctx, clientIds, time.Hour, settings), nil)
		for i, clientId := range clientIds {
			turnAt := at.Add(time.Duration(i) * settings.AdvanceInterval)
			connect.AssertEqual(t, AdvanceProviderFullTestPlan(ctx, turnAt, ProviderUrlProbeFleet{Eligible: 2}), nil)
			connect.AssertEqual(t, testingClaimUrlCompletion(t, ctx, clientId, turnAt).FullTest, true)

			evidence := fp2TestUrlProbeEvidence(turnAt.Add(10*time.Second), true)
			evidence.FullTest = &egresshealth.UrlProbeFullTestEvidence{
				Download:  egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeNotTested, Reason: egresshealth.UrlProbeNotTestedNoFile},
				SpeedTest: egresshealth.UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeNotTested},
			}
			if i == 0 {
				evidence.FullTest.Download = egresshealth.UrlProbeDownloadEvidenceOf("file.example", download.Sample{
					Outcome: download.OutcomeMeasured, ByteCount: 1 << 20, Body: time.Second, BytesPerSecond: 1 << 20,
				})
			}
			stored := StoreProviderEgressHealth(ctx, &ProviderEgressHealth{
				RunId: server.NewId(), ClientId: clientId, MeasuredAt: turnAt.Add(10 * time.Second), OKCount: 1, Total: 1, UrlProbeEvidence: evidence,
			})
			connect.AssertEqual(t, stored.Stored, true)
		}
		// each provider's next turn, a renewal spacing on
		for i, clientId := range clientIds {
			turnAt := at.Add(ProviderUrlProbeRenewalSpacing + time.Duration(i)*settings.AdvanceInterval)
			connect.AssertEqual(t, AdvanceProviderFullTestPlan(ctx, turnAt, ProviderUrlProbeFleet{Eligible: 2}), nil)
			connect.AssertEqual(t, testingClaimUrlCompletion(t, ctx, clientId, turnAt).FullTest, i == 1)
		}
	})
}
