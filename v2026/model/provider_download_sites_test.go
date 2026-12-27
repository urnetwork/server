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
	tomorrow, dayEnd := time.Date(2026, 9, 28, 14, 0, 0, 0, time.UTC), time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC)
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

// The counts of stored outcomes put a site to rest, and its time ends it. A
// part that was not tested says nothing about a site.
func TestProviderDownloadSites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultProviderDownloadSiteSettings()
		now := server.NowUtc()
		record := func(count int, host string, outcome download.Outcome, byteCount int64) {
			for range count {
				if err := recordProviderDownloadSite(ctx, now, host, outcome, byteCount, settings); err != nil {
					t.Fatal(err)
				}
			}
		}
		atRest := func(at time.Time, want ...string) {
			hosts, err := GetProviderDownloadSitesAtRest(ctx, at)
			if err != nil || len(hosts) != len(want) {
				t.Fatalf("at rest %v %v, want %v", hosts, err, want)
			}
			for _, host := range want {
				if !hosts[host] {
					t.Fatalf("at rest %v, want %v", hosts, want)
				}
			}
		}
		record(15, "refuses.example", download.OutcomeMeasured, 1000)
		record(4, "refuses.example", download.OutcomeRefusedBySite, 0)
		record(19, "silent.example", download.OutcomeFailed, 0)
		record(40, "silent.example", download.OutcomeNotTested, 0)
		record(1, "busy.example", download.OutcomeMeasured, settings.MaxDayByteCount-1)
		atRest(now)

		// through the ingest's own hook: only a stored outcome counts
		health := &ProviderEgressHealth{UrlProbeEvidence: &egresshealth.UrlProbeEvidence{FullTest: &egresshealth.UrlProbeFullTestEvidence{
			Download: egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeRefusedBySite, Host: "refuses.example"},
		}}}
		recordProviderEgressHealthDownloadSite(ctx, now, health, ProviderEgressHealthStored{})
		recordProviderEgressHealthDownloadSite(ctx, now, &ProviderEgressHealth{}, ProviderEgressHealthStored{Stored: true})
		atRest(now)
		recordProviderEgressHealthDownloadSite(ctx, now, health, ProviderEgressHealthStored{Stored: true})
		atRest(now, "refuses.example")
		record(1, "busy.example", download.OutcomeFailed, 1)
		atRest(now, "busy.example", "refuses.example")
		// the others failed 1 of 22
		record(1, "silent.example", download.OutcomeFailed, 0)
		atRest(now, "busy.example", "refuses.example", "silent.example")

		// the day's end wakes the busy site, a day the refusing one
		atRest(now.Truncate(24*time.Hour).Add(24*time.Hour), "refuses.example", "silent.example")
		atRest(now.Add(settings.RestDuration), "refuses.example", "silent.example")
		atRest(now.Add(settings.RestDuration + time.Hour))
	})
}
