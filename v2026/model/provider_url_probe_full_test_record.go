package model

import (
	"context"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// After a stored outcome: counts what the turn told about its provider's full
// test (provider_url_probe_full_test_turns.go). It may not fail the ingest,
// whose outcome is already committed: a provider whose result is lost here is
// asked again.
func recordProviderEgressHealthFullTest(ctx context.Context, health *ProviderEgressHealth, stored ProviderEgressHealthStored) {
	if !stored.Stored {
		return
	}
	result, ok := providerFullTestResultOf(health)
	if !ok {
		return
	}
	server.HandleError(func() {
		if download, ok := providerDownloadOf(health, result); ok {
			if err := recordProviderDownload(ctx, health.ClientId, download, DefaultProviderFullTestSettings()); err != nil {
				glog.Warningf("[egress]a provider's download was not kept: %s\n", err)
			}
		}
		if err := recordProviderFullTest(ctx, health.ClientId, health.MeasuredAt, result, DefaultProviderFullTestSettings()); err != nil {
			glog.Warningf("[egress]a provider's full test was not counted: %s\n", err)
		}
	})
}

// False for a turn that says nothing about the full test: its web check passed
// and no test was made, or no site had a file to give, which holds for every
// provider and must not make them count as tested.
func providerFullTestResultOf(health *ProviderEgressHealth) (result providerFullTestResult, ok bool) {
	evidence := health.UrlProbeEvidence
	if evidence == nil || health.Total != 1 {
		return "", false
	}
	if evidence.HasFullTest() {
		switch evidence.FullTest.Download.Outcome {
		case download.OutcomeMeasured:
			return providerFullTestMeasured, true
		case download.OutcomeFailed:
			return providerFullTestFailed, true
		case download.OutcomeNotTested:
			return providerFullTestNoFigure, evidence.FullTest.Download.Reason != egresshealth.UrlProbeNotTestedNoFile
		default:
			return providerFullTestNoFigure, true
		}
	}
	return providerFullTestNoWebCheck, !evidence.HttpsOk(health.OKCount)
}
