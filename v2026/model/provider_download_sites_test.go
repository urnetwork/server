package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// Each limit at its edge, and how long the rest is.
func TestProviderDownloadSiteRest(t *testing.T) {
	settings := DefaultProviderDownloadSiteSettings()
	now := time.Date(2026, 9, 27, 13, 20, 0, 0, time.UTC)
	tomorrow, dayEnd := time.Date(2026, 9, 28, 16, 0, 0, 0, time.UTC), time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC)
	type counts = providerDownloadSiteCounts
	for _, c := range []struct {
		name     string
		dayBytes int64
		site     counts
		others   counts
		reason   string
		until    time.Time
	}{
		{name: "a refusal alone", site: counts{Refused: 1}},
		{name: "few answers", site: counts{Refused: 19}},
		{name: "few refusals", site: counts{Measured: 31, Refused: 9}, dayBytes: settings.MaxDayByteCount - 1},
		{name: "many refusals", site: counts{Measured: 15, Refused: 5}, reason: ProviderDownloadSiteRefused, until: tomorrow},
		{name: "many failures", site: counts{Measured: 10, Failed: 10}, others: counts{Measured: 76, Failed: 24}, reason: ProviderDownloadSiteFailed, until: tomorrow},
		{name: "few tries", site: counts{Failed: 19}, others: counts{Measured: 100}},
		{name: "few failures", site: counts{Measured: 21, Failed: 20}, others: counts{Measured: 100}},
		{name: "every site fails", site: counts{Failed: 40}, others: counts{Measured: 75, Failed: 25}},
		{name: "no other site to compare with", site: counts{Failed: 40}, others: counts{Measured: 19}},
		{name: "the day's bytes", site: counts{Measured: 398, Refused: 2}, dayBytes: settings.MaxDayByteCount, reason: ProviderDownloadSiteDayBytes, until: dayEnd},
	} {
		all := counts{Measured: c.site.Measured + c.others.Measured, Failed: c.site.Failed + c.others.Failed, Refused: c.site.Refused + c.others.Refused}
		if reason, until := settings.rest(now, c.dayBytes, c.site, all); reason != c.reason || !until.Equal(c.until) {
			t.Errorf("%s: %q until %s", c.name, reason, until)
		}
	}
}

// The stored outcomes of one test's downloads, as the ingest counts them.
type testingDownloadSites struct {
	t   testing.TB
	ctx context.Context
	now time.Time
}

func (self *testingDownloadSites) record(clientId server.Id, host string, outcome download.Outcome, byteCount int64) {
	recordStoredProviderEgressHealth(self.ctx, self.now, testingDownloadHealth(clientId, host, outcome, byteCount), ProviderEgressHealthStored{Stored: true})
}

func testingDownloadHealth(clientId server.Id, host string, outcome download.Outcome, byteCount int64) *ProviderEgressHealth {
	return &ProviderEgressHealth{
		ClientId: clientId,
		UrlProbeEvidence: &egresshealth.UrlProbeEvidence{FullTest: &egresshealth.UrlProbeFullTestEvidence{
			Download: egresshealth.UrlProbeDownloadEvidence{Outcome: outcome, Host: host, ByteCount: byteCount},
		}},
	}
}

// Each download is of a provider in a network of its own.
func (self *testingDownloadSites) recordNetworks(count int, host string, outcome download.Outcome, byteCount int64) {
	for range count {
		self.record(Testing_CreateBlockReportClient(self.ctx, server.NewId()), host, outcome, byteCount)
	}
}

func (self *testingDownloadSites) requireAtRest(at time.Time, want ...string) {
	self.t.Helper()
	hosts, err := GetProviderDownloadSitesAtRest(self.ctx, at)
	if err != nil || len(hosts) != len(want) {
		self.t.Fatalf("at rest %v %v, want %v", hosts, err, want)
	}
	for _, host := range want {
		if !hosts[host] {
			self.t.Fatalf("at rest %v, want %v", hosts, want)
		}
	}
}

// The counts of stored outcomes put a site to rest, and its time ends it. A
// part that was not tested says nothing about a site.
func TestProviderDownloadSites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultProviderDownloadSiteSettings()
		now := server.NowUtc()
		sites := &testingDownloadSites{t: t, ctx: context.Background(), now: now}
		sites.recordNetworks(15, "refuses.example", download.OutcomeMeasured, 1000)
		sites.recordNetworks(4, "refuses.example", download.OutcomeRefusedBySite, 0)
		sites.recordNetworks(19, "silent.example", download.OutcomeFailed, 0)
		sites.recordNetworks(20, "silent.example", download.OutcomeNotTested, 0)
		sites.recordNetworks(1, "busy.example", download.OutcomeMeasured, settings.MaxDayByteCount-1)
		sites.requireAtRest(now)

		// only a stored outcome with a full test counts
		refusedClientId := Testing_CreateBlockReportClient(sites.ctx, server.NewId())
		recordStoredProviderEgressHealth(sites.ctx, now, testingDownloadHealth(refusedClientId, "refuses.example", download.OutcomeRefusedBySite, 0), ProviderEgressHealthStored{})
		recordStoredProviderEgressHealth(sites.ctx, now, &ProviderEgressHealth{}, ProviderEgressHealthStored{Stored: true})
		sites.requireAtRest(now)
		sites.recordNetworks(1, "refuses.example", download.OutcomeRefusedBySite, 0)
		sites.requireAtRest(now, "refuses.example")
		sites.recordNetworks(1, "busy.example", download.OutcomeFailed, 1)
		sites.requireAtRest(now, "busy.example", "refuses.example")
		// the others failed 1 of 22
		sites.recordNetworks(1, "silent.example", download.OutcomeFailed, 0)
		sites.requireAtRest(now, "busy.example", "refuses.example", "silent.example")

		// the day's end wakes the busy site, a day the refusing one
		sites.requireAtRest(now.Truncate(24*time.Hour).Add(24*time.Hour), "refuses.example", "silent.example")
		sites.requireAtRest(now.Add(settings.RestDuration), "refuses.example", "silent.example")
		sites.requireAtRest(now.Add(settings.RestDuration + settings.WindowDuration))
	})
}

// However many providers one network has and however many of their downloads
// fail, it is one network of a site's counts, for as long as a window.
func TestProviderDownloadSiteCountsANetworkOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultProviderDownloadSiteSettings()
		now := server.NowUtc()
		sites := &testingDownloadSites{t: t, ctx: context.Background(), now: now}
		sites.recordNetworks(40, "fine.example", download.OutcomeMeasured, 1000)
		networkId := server.NewId()
		for range 2 * settings.MinTryCount {
			sites.record(Testing_CreateBlockReportClient(sites.ctx, networkId), "failed.example", download.OutcomeFailed, 0)
			sites.record(Testing_CreateBlockReportClient(sites.ctx, networkId), "refused.example", download.OutcomeRefusedBySite, 0)
			// nor do those whose network is not known
			sites.record(server.NewId(), "failed.example", download.OutcomeFailed, 0)
		}
		sites.requireAtRest(now)

		// with it, one network fewer than it takes, then all
		sites.recordNetworks(int(settings.MinTryCount)-2, "failed.example", download.OutcomeFailed, 0)
		sites.recordNetworks(int(settings.MinAnswerCount)-2, "refused.example", download.OutcomeRefusedBySite, 0)
		sites.requireAtRest(now)
		sites.recordNetworks(1, "failed.example", download.OutcomeFailed, 0)
		sites.recordNetworks(1, "refused.example", download.OutcomeRefusedBySite, 0)
		sites.requireAtRest(now, "failed.example", "refused.example")
	})
}

// The first download of a network is the one that counts in a window, and the
// next window counts the network anew. The bytes of each download count.
func TestProviderDownloadSiteCountsTheFirstOfANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultProviderDownloadSiteSettings()
		// two windows of one day
		dayStart := server.NowUtc().Truncate(24 * time.Hour)
		sites := &testingDownloadSites{t: t, ctx: context.Background(), now: dayStart.Add(time.Hour)}
		clientIds := []server.Id{}
		for range settings.MinAnswerCount {
			clientIds = append(clientIds, Testing_CreateBlockReportClient(sites.ctx, server.NewId()))
		}
		for _, outcome := range []download.Outcome{download.OutcomeMeasured, download.OutcomeRefusedBySite} {
			for _, clientId := range clientIds {
				sites.record(clientId, "turns.example", outcome, 0)
			}
		}
		sites.requireAtRest(sites.now)
		sites.now = sites.now.Add(settings.WindowDuration)
		for _, clientId := range clientIds {
			sites.record(clientId, "turns.example", download.OutcomeRefusedBySite, 0)
		}
		sites.requireAtRest(sites.now, "turns.example")

		for _, byteCount := range []int64{settings.MaxDayByteCount - 2, 1} {
			sites.record(clientIds[0], "busy.example", download.OutcomeMeasured, byteCount)
		}
		sites.requireAtRest(sites.now, "turns.example")
		sites.record(server.NewId(), "busy.example", download.OutcomeMeasured, 1)
		sites.requireAtRest(sites.now, "busy.example", "turns.example")
	})
}
