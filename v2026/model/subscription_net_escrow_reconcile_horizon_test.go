package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A full pass's horizon is its start less the margin, or the end of the
// oldest balance in which it found an open contract when that is older.
func TestNetEscrowReconcileHorizonIsTheOlderBound(t *testing.T) {
	settings := DefaultNetEscrowReconcileSettings()
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	marginEnd := start.Add(-settings.EndedMargin)
	at := func(d time.Duration) *time.Time {
		when := start.Add(d)
		return &when
	}
	cases := []struct {
		oldestOpenEndTime *time.Time
		want              time.Time
	}{
		{oldestOpenEndTime: nil, want: marginEnd},
		// a balance still current but inactive, or ended within the margin
		{oldestOpenEndTime: at(time.Hour), want: marginEnd},
		{oldestOpenEndTime: at(-time.Hour), want: marginEnd},
		{oldestOpenEndTime: &marginEnd, want: marginEnd},
		// an open contract in a balance that ended long ago, a stuck dispute say
		{oldestOpenEndTime: at(-40 * 24 * time.Hour), want: start.Add(-40 * 24 * time.Hour)},
		{oldestOpenEndTime: at(-settings.EndedMargin - time.Microsecond), want: marginEnd.Add(-time.Microsecond)},
	}
	for _, c := range cases {
		horizon := nextNetEscrowReconcileHorizon(start, c.oldestOpenEndTime, settings)
		if !horizon.FullPassStartTime.Equal(start) || !horizon.EndedBeforeTime.Equal(c.want) {
			t.Fatalf("oldest open end %v: horizon %+v, want ended before %s", c.oldestOpenEndTime, horizon, c.want)
		}
		if netEscrowReconcileFullPassDue(horizon, start.Add(time.Minute), settings) {
			t.Fatalf("the horizon %+v of a full pass is not taken by the next pass", horizon)
		}
	}
}

// A pass is full without a horizon, once the interval has passed since the
// last full pass, when the clock is behind it, and for a horizon that no full
// pass could have set.
func TestNetEscrowReconcileFullPassIsDueWithoutAHorizonAndDaily(t *testing.T) {
	settings := DefaultNetEscrowReconcileSettings()
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	horizon := nextNetEscrowReconcileHorizon(start, nil, settings)
	cases := []struct {
		horizon  *NetEscrowReconcileHorizon
		now      time.Time
		settings *NetEscrowReconcileSettings
		want     bool
	}{
		{horizon: nil, now: start, settings: settings, want: true},
		{horizon: horizon, now: start, settings: settings, want: false},
		{horizon: horizon, now: start.Add(settings.FullPassInterval - time.Nanosecond), settings: settings, want: false},
		{horizon: horizon, now: start.Add(settings.FullPassInterval), settings: settings, want: true},
		{horizon: horizon, now: start.Add(-time.Second), settings: settings, want: true},
		{horizon: &NetEscrowReconcileHorizon{FullPassStartTime: start, EndedBeforeTime: start}, now: start.Add(time.Minute), settings: settings, want: true},
		{horizon: horizon, now: start.Add(time.Minute), settings: &NetEscrowReconcileSettings{FullPassInterval: 0, EndedMargin: settings.EndedMargin}, want: true},
		// a margin raised since the horizon was set
		{horizon: horizon, now: start.Add(time.Minute), settings: &NetEscrowReconcileSettings{FullPassInterval: settings.FullPassInterval, EndedMargin: 2 * settings.EndedMargin}, want: true},
	}
	for i, c := range cases {
		if got := netEscrowReconcileFullPassDue(c.horizon, c.now, c.settings); got != c.want {
			t.Fatalf("case %d: full pass due %t, want %t", i, got, c.want)
		}
	}
}

// The horizon goes to the next run as task arguments, exactly.
func TestNetEscrowReconcileHorizonKeepsItsTimesThroughJson(t *testing.T) {
	horizon := NetEscrowReconcileHorizon{
		FullPassStartTime: time.Date(2026, 12, 4, 12, 0, 0, 123456789, time.UTC),
		EndedBeforeTime:   time.Date(2026, 10, 25, 1, 2, 3, 456789000, time.UTC),
	}
	encoded, err := json.Marshal(horizon)
	if err != nil {
		t.Fatal(err)
	}
	var decoded NetEscrowReconcileHorizon
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.FullPassStartTime.Equal(horizon.FullPassStartTime) || !decoded.EndedBeforeTime.Equal(horizon.EndedBeforeTime) {
		t.Fatalf("decoded %+v from %s, want %+v", decoded, encoded, horizon)
	}
}

// Only the open contract test reads the horizon: the candidates and their
// pages are the same whatever it is, and a NULL horizon tests every balance.
// Testing every balance again, the saving undone, fails this.
func TestNetEscrowNoncurrentOpenBalancePageTestsFromItsHorizon(t *testing.T) {
	sql := netEscrowNoncurrentOpenBalancePageSQL
	from := strings.Index(sql, "FROM (")
	to := strings.Index(sql, ") AS transfer_balance")
	if from < 0 || to < from {
		t.Fatalf("no candidate subquery in:\n%s", sql)
	}
	if strings.Contains(sql[from:to], "$4") {
		t.Fatalf("the candidates depend on the horizon:\n%s", sql)
	}
	test := "CASE WHEN (transfer_balance.end_time >= $4) IS NOT FALSE THEN\n        " + netEscrowOpenBalanceWitnessSQL + "\n        ELSE false END AS has_open_escrow"
	if !strings.Contains(sql, test) || strings.Count(sql, netEscrowOpenBalanceWitnessSQL) != 1 {
		t.Fatalf("the open contract test is not guarded by the horizon:\n%s", sql)
	}
}
