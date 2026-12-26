package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

func TestAcquisitionReportText(t *testing.T) {
	day := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	rows := []*model.NetworkAcquisitionReportRow{
		{Channel: "play", UtmSource: "urio", UtmMedium: "download", UtmCampaign: "2026-12-w1", UtmContent: "free", Signups: 3, Paid: 1, ProUnpaid: 1, FirstTime: day, LatestTime: day},
		{Channel: "web", UtmSource: "x", UtmMedium: "paid", UtmCampaign: "2026-12-w1", Signups: 2, FirstTime: day, LatestTime: day},
	}
	text := acquisitionReportText(rows, " 2026-12-W1 ")
	if !strings.HasPrefix(text, `acquisition report, utm_campaign "2026-12-w1": 5 sign-ups, 1 paid Pro, 1 Pro not yet paid`) {
		t.Fatalf("summary: %q", text)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("lines: %q", lines)
	}
	if fields := strings.Fields(lines[2]); strings.Join(fields, " ") != "2026-12-w1 play urio download free 3 1 1 2026-12-14 2026-12-14" {
		t.Fatalf("row: %q", lines[2])
	}
	// an empty value prints as "-", so the columns stay aligned
	if fields := strings.Fields(lines[3]); fields[4] != "-" {
		t.Fatalf("empty content: %q", lines[3])
	}
	if text := acquisitionReportText(nil, ""); text != "acquisition report, every campaign: 0 sign-ups, 0 paid Pro, 0 Pro not yet paid (trial or free window)\n" {
		t.Fatalf("empty: %q", text)
	}
}
