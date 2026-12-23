package model

// The Embed partner usage history (network_embed_partner_stats.go). Pure
// tests: no database or redis.

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

func testingEmbedStatsTime(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

// Within a month the running total adds what each month total grew by,
// including late bytes of the previous month.
func TestEmbedPartnerUsageReadingAddsTheMonthGrowth(t *testing.T) {
	monthStart := testingEmbedStatsTime("2030-03-01T00:00:00Z")
	last := &embedPartnerUsageReading{
		Time:                   testingEmbedStatsTime("2030-03-10T10:00:00Z"),
		MonthStart:             monthStart,
		MonthByteCount:         1000,
		PreviousMonthByteCount: 5000,
		TotalByteCount:         70,
	}
	now := testingEmbedStatsTime("2030-03-10T10:15:00Z")
	next, restart := nextEmbedPartnerUsageReading(last, now, monthStart, 1600, 5010)
	connect.AssertEqual(t, restart, false)
	connect.AssertEqual(t, next.Time, now)
	connect.AssertEqual(t, next.MonthByteCount, ByteCount(1600))
	connect.AssertEqual(t, next.PreviousMonthByteCount, ByteCount(5010))
	connect.AssertEqual(t, next.TotalByteCount, ByteCount(70+600+10))
}

// At a month rollover the previous month total continues the last reading's
// current month, and the new month counts whole.
func TestEmbedPartnerUsageReadingCarriesAcrossTheMonthRollover(t *testing.T) {
	last := &embedPartnerUsageReading{
		Time:                   testingEmbedStatsTime("2030-03-31T23:50:00Z"),
		MonthStart:             testingEmbedStatsTime("2030-03-01T00:00:00Z"),
		MonthByteCount:         9000,
		PreviousMonthByteCount: 4000,
		TotalByteCount:         100,
	}
	monthStart := testingEmbedStatsTime("2030-04-01T00:00:00Z")
	next, restart := nextEmbedPartnerUsageReading(last, testingEmbedStatsTime("2030-04-01T00:05:00Z"), monthStart, 30, 9050)
	connect.AssertEqual(t, restart, false)
	connect.AssertEqual(t, next.MonthStart, monthStart)
	// 50 late bytes of March, 30 of April
	connect.AssertEqual(t, next.TotalByteCount, ByteCount(100+50+30))
}

// A month total that fell (a reaped client's usage goes with it) adds
// nothing, and the next growth counts from the lower value.
func TestEmbedPartnerUsageReadingIgnoresAFall(t *testing.T) {
	monthStart := testingEmbedStatsTime("2030-03-01T00:00:00Z")
	last := &embedPartnerUsageReading{
		Time:           testingEmbedStatsTime("2030-03-31T10:00:00Z"),
		MonthStart:     monthStart,
		MonthByteCount: 1000,
		TotalByteCount: 500,
	}
	fell, restart := nextEmbedPartnerUsageReading(last, testingEmbedStatsTime("2030-03-31T10:15:00Z"), monthStart, 400, 0)
	connect.AssertEqual(t, restart, false)
	connect.AssertEqual(t, fell.TotalByteCount, ByteCount(500))
	grew, _ := nextEmbedPartnerUsageReading(&fell, testingEmbedStatsTime("2030-03-31T10:30:00Z"), monthStart, 450, 0)
	connect.AssertEqual(t, grew.TotalByteCount, ByteCount(550))
}

// No last reading, one from a later month, or one from before the previous
// month: the history starts again at zero.
func TestEmbedPartnerUsageReadingRestartsWhenItCannotContinue(t *testing.T) {
	monthStart := testingEmbedStatsTime("2030-04-01T00:00:00Z")
	now := testingEmbedStatsTime("2030-04-10T00:00:00Z")
	next, restart := nextEmbedPartnerUsageReading(nil, now, monthStart, 700, 300)
	connect.AssertEqual(t, restart, true)
	connect.AssertEqual(t, next.TotalByteCount, ByteCount(0))
	connect.AssertEqual(t, next.MonthByteCount, ByteCount(700))

	for _, lastMonthStart := range []string{"2030-02-01T00:00:00Z", "2030-05-01T00:00:00Z"} {
		last := &embedPartnerUsageReading{
			Time:           testingEmbedStatsTime("2030-04-09T00:00:00Z"),
			MonthStart:     testingEmbedStatsTime(lastMonthStart),
			MonthByteCount: 10,
			TotalByteCount: 999,
		}
		next, restart := nextEmbedPartnerUsageReading(last, now, monthStart, 700, 300)
		connect.AssertEqual(t, restart, true)
		connect.AssertEqual(t, next.TotalByteCount, ByteCount(0))
	}
}

// A last reading at or after now is kept as it is, so a retried refresh
// writes the same reading.
func TestEmbedPartnerUsageReadingKeepsALastReadingNotBeforeNow(t *testing.T) {
	monthStart := testingEmbedStatsTime("2030-04-01T00:00:00Z")
	last := &embedPartnerUsageReading{
		Time:           testingEmbedStatsTime("2030-04-10T00:00:00Z"),
		MonthStart:     monthStart,
		MonthByteCount: 10,
		TotalByteCount: 40,
	}
	next, restart := nextEmbedPartnerUsageReading(last, last.Time, monthStart, 900, 0)
	connect.AssertEqual(t, restart, false)
	connect.AssertEqual(t, next, *last)
}

// A reading round-trips through its stored member.
func TestEmbedPartnerUsageReadingMemberRoundTrips(t *testing.T) {
	reading := embedPartnerUsageReading{
		Time:                   testingEmbedStatsTime("2030-04-10T01:02:03Z").Add(456 * time.Millisecond),
		MonthStart:             testingEmbedStatsTime("2030-04-01T00:00:00Z"),
		MonthByteCount:         12,
		PreviousMonthByteCount: 34,
		TotalByteCount:         5_000_000_000_000,
	}
	parsed, ok := parseEmbedPartnerUsageReading(reading.member())
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, *parsed, reading)
	for _, member := range []string{"", "1:2:3:4", "1:2:3:4:x", "1:2:3:4:5:6"} {
		_, ok := parseEmbedPartnerUsageReading(member)
		connect.AssertEqual(t, ok, false)
	}
}

// A window's start between two readings interpolates the total.
func TestEmbedPartnerWindowBaseInterpolatesBetweenReadings(t *testing.T) {
	settings := DefaultEmbedPartnerStatsSettings()
	before := &embedPartnerUsageReading{Time: testingEmbedStatsTime("2030-04-10T00:00:00Z"), TotalByteCount: 1000}
	after := &embedPartnerUsageReading{Time: testingEmbedStatsTime("2030-04-10T00:15:00Z"), TotalByteCount: 1300}
	base, ok := embedPartnerWindowBase(testingEmbedStatsTime("2030-04-10T00:05:00Z"), before, after, testingEmbedStatsTime("2030-01-01T00:00:00Z"), settings)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, base, ByteCount(1100))
	// on a reading, its total
	base, ok = embedPartnerWindowBase(before.Time, before, after, testingEmbedStatsTime("2030-01-01T00:00:00Z"), settings)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, base, ByteCount(1000))
}

// A window whose start falls in a gap wider than MaxReadingGap is unknown.
func TestEmbedPartnerWindowBaseIsUnknownInsideAWideGap(t *testing.T) {
	settings := DefaultEmbedPartnerStatsSettings()
	before := &embedPartnerUsageReading{Time: testingEmbedStatsTime("2030-04-10T00:00:00Z"), TotalByteCount: 1000}
	after := &embedPartnerUsageReading{Time: before.Time.Add(settings.MaxReadingGap + time.Minute), TotalByteCount: 9000}
	_, ok := embedPartnerWindowBase(before.Time.Add(time.Hour), before, after, testingEmbedStatsTime("2030-01-01T00:00:00Z"), settings)
	connect.AssertEqual(t, ok, false)
}

// With no reading before the start, a partner first read within the grace of
// its first enable counts from that first reading; any other is unknown.
func TestEmbedPartnerWindowBaseCountsFromTheFirstReadingAfterTheEnable(t *testing.T) {
	settings := DefaultEmbedPartnerStatsSettings()
	enableTime := testingEmbedStatsTime("2030-04-10T00:00:00Z")
	first := &embedPartnerUsageReading{Time: enableTime.Add(10 * time.Minute), TotalByteCount: 0}
	start := enableTime.Add(-24 * time.Hour)
	base, ok := embedPartnerWindowBase(start, nil, first, enableTime, settings)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, base, ByteCount(0))

	late := &embedPartnerUsageReading{Time: enableTime.Add(settings.HistoryStartGrace + time.Minute), TotalByteCount: 0}
	_, ok = embedPartnerWindowBase(start, nil, late, enableTime, settings)
	connect.AssertEqual(t, ok, false)

	_, ok = embedPartnerWindowBase(start, nil, nil, enableTime, settings)
	connect.AssertEqual(t, ok, false)
}

// The users read has one count per window after the installations, each
// bound to its window's start.
func TestEmbedPartnerUsersSqlCountsEachWindow(t *testing.T) {
	sql := embedPartnerUsersSql(EmbedPartnerStatsWindows())
	for _, want := range []string{
		"COUNT(*), COUNT(*) FILTER (WHERE $2 <= top_level.contract_time), COUNT(*) FILTER (WHERE $3 <= top_level.contract_time), COUNT(*) FILTER (WHERE $4 <= top_level.contract_time)",
		"top_level.network_id = $1",
		"network_client_provider_intent",
		"proxy_device_config",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("the users read lacks %q:\n%s", want, sql)
		}
	}
}
