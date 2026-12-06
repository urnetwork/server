// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"testing"
	"time"
)

func backfillDay(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

// The range stops where the scan's own W1 day begins: 30 days after a window
// that carries our grace, 60 after a store window (run on 2026-12-01).
func TestWinbackBackfillEndToStopsAtTheScansDay(t *testing.T) {
	today := backfillDay("2026-12-01")
	endedTo := backfillDay("2026-10-17")
	if got := WinbackBackfillEndTo(endedTo, today, 30); !got.Equal(endedTo) {
		t.Fatalf("grace markets: %s, want the requested %s", got, endedTo)
	}
	if got, want := WinbackBackfillEndTo(endedTo, today, 60), backfillDay("2026-10-02"); !got.Equal(want) {
		t.Fatalf("stores: %s, want %s (60 days before the run)", got, want)
	}
}

func TestWinbackBackfillSkipRangeAndPlay(t *testing.T) {
	from, to := backfillDay("2026-09-01"), backfillDay("2026-10-17")
	cases := []struct {
		ended       string
		market      string
		includePlay bool
		want        string
	}{
		{"2026-08-31", "stripe", false, WinbackBackfillSkipOutOfRange},
		{"2026-09-01", "stripe", false, ""},
		{"2026-10-16", "solana", false, ""},
		{"2026-10-17", "stripe", false, WinbackBackfillSkipOutOfRange},
		{"2026-09-10", "apple", false, ""},
		{"2026-09-10", "google", false, WinbackBackfillSkipPlayExcluded},
		{"2026-09-10", "google", true, ""},
		// out of range wins over the Play rule
		{"2026-10-20", "google", false, WinbackBackfillSkipOutOfRange},
	}
	for _, c := range cases {
		if got := WinbackBackfillSkip(backfillDay(c.ended), c.market, from, to, c.includePlay); got != c.want {
			t.Errorf("%s %s include_play=%t: %q, want %q", c.ended, c.market, c.includePlay, got, c.want)
		}
	}
}

// EpisodeOpenBlock mirrors StartNetworkReengagement's condition for a stream
// other than fix.
func TestEpisodeOpenBlockMirrorsStart(t *testing.T) {
	now := backfillDay("2026-12-01").Add(9 * time.Hour)
	cooldownBefore := now.Add(-180 * 24 * time.Hour)
	exited := now.Add(-40 * 24 * time.Hour)
	old := now.Add(-200 * 24 * time.Hour)
	recent := now.Add(-50 * 24 * time.Hour)
	quietAhead := now.Add(24 * time.Hour)
	quietPast := now.Add(-time.Hour)
	if got := EpisodeOpenBlock(false, nil, time.Time{}, nil, cooldownBefore, now); got != "" {
		t.Fatalf("no row: %q", got)
	}
	if got := EpisodeOpenBlock(true, nil, old, nil, cooldownBefore, now); got != WinbackBackfillSkipOpenEpisode {
		t.Fatalf("open episode: %q", got)
	}
	if got := EpisodeOpenBlock(true, &exited, recent, nil, cooldownBefore, now); got != WinbackBackfillSkipCooldown {
		t.Fatalf("cooldown: %q", got)
	}
	if got := EpisodeOpenBlock(true, &exited, cooldownBefore, nil, cooldownBefore, now); got != WinbackBackfillSkipCooldown {
		t.Fatalf("started exactly at the cooldown edge: %q", got)
	}
	if got := EpisodeOpenBlock(true, &exited, old, &quietAhead, cooldownBefore, now); got != WinbackBackfillSkipQuiet {
		t.Fatalf("quiet: %q", got)
	}
	if got := EpisodeOpenBlock(true, &exited, old, &quietPast, cooldownBefore, now); got != "" {
		t.Fatalf("quiet over: %q", got)
	}
}

type backfillFake struct {
	paid      map[string]bool
	prior     map[string]bool
	policy    map[string]string
	block     map[string]string
	arm       map[string]string
	openOk    map[string]bool
	opened    []string
	readCalls int
}

func (f *backfillFake) source(candidates []WinbackBackfillCandidate[string]) WinbackBackfillSource[string] {
	return WinbackBackfillSource[string]{
		Candidates: candidates,
		Paid: func(k string) bool {
			f.readCalls++
			return f.paid[k]
		},
		PriorWinback: func(k string) bool { return f.prior[k] },
		PolicyExit:   func(k string) string { return f.policy[k] },
		EpisodeBlock: func(k string) string { return f.block[k] },
		Arm:          func(k string) string { return f.arm[k] },
		Open: func(k string) bool {
			f.opened = append(f.opened, k)
			return f.openOk[k]
		},
	}
}

func backfillCandidates() []WinbackBackfillCandidate[string] {
	return []WinbackBackfillCandidate[string]{
		{Key: "stripe-ok", EndedAt: backfillDay("2026-09-05"), Market: "stripe"},
		{Key: "apple-ok", EndedAt: backfillDay("2026-09-03"), Market: "apple"},
		{Key: "solana-holdout", EndedAt: backfillDay("2026-10-01"), Market: "solana"},
		{Key: "play", EndedAt: backfillDay("2026-09-08"), Market: "google"},
		{Key: "trial-only", EndedAt: backfillDay("2026-09-09"), Market: "stripe"},
		{Key: "had-w", EndedAt: backfillDay("2026-09-10"), Market: "stripe"},
		{Key: "no-marketing", EndedAt: backfillDay("2026-09-11"), Market: "stripe"},
		{Key: "open", EndedAt: backfillDay("2026-09-12"), Market: "apple"},
		{Key: "late", EndedAt: backfillDay("2026-10-20"), Market: "stripe"},
		// listed again by the other kind of window: counted once
		{Key: "stripe-ok", EndedAt: backfillDay("2026-09-05"), Market: "stripe"},
	}
}

func backfillFakeWorld() *backfillFake {
	return &backfillFake{
		paid:   map[string]bool{"stripe-ok": true, "apple-ok": true, "solana-holdout": true, "play": true, "had-w": true, "no-marketing": true, "open": true},
		prior:  map[string]bool{"had-w": true},
		policy: map[string]string{"no-marketing": "country_no_marketing"},
		block:  map[string]string{"open": WinbackBackfillSkipOpenEpisode},
		arm:    map[string]string{"stripe-ok": ArmOffer, "apple-ok": ArmControl, "solana-holdout": ArmHoldout, "play": ArmControl},
		openOk: map[string]bool{"stripe-ok": true, "apple-ok": true, "solana-holdout": true, "play": true},
	}
}

// A dry run reads and counts, and never opens an episode.
func TestRunWinbackBackfillDryRunOpensNothing(t *testing.T) {
	f := backfillFakeWorld()
	tally := RunWinbackBackfill(f.source(backfillCandidates()), backfillDay("2026-09-01"), backfillDay("2026-10-17"), false, true)
	if len(f.opened) != 0 {
		t.Fatalf("a dry run opened %v", f.opened)
	}
	if tally.Candidates != 9 {
		t.Fatalf("candidates %d, want 9 (one listed twice)", tally.Candidates)
	}
	wantSkipped := map[string]int{
		WinbackBackfillSkipOutOfRange:                            1,
		WinbackBackfillSkipPlayExcluded:                          1,
		WinbackBackfillSkipNeverPaid:                             1,
		WinbackBackfillSkipPriorWinback:                          1,
		WinbackBackfillSkipPolicyPrefix + "country_no_marketing": 1,
		WinbackBackfillSkipOpenEpisode:                           1,
	}
	for k, v := range wantSkipped {
		if tally.Skipped[k] != v {
			t.Fatalf("skipped[%s] = %d, want %d (all %v)", k, tally.Skipped[k], v, tally.Skipped)
		}
	}
	if tally.Eligible != 3 || tally.Opened != 0 || tally.NotOpened != 0 {
		t.Fatalf("eligible %d opened %d not opened %d, want 3, 0, 0", tally.Eligible, tally.Opened, tally.NotOpened)
	}
	if tally.EligibleByStore["stripe"] != 1 || tally.EligibleByStore["apple"] != 1 || tally.EligibleByStore["solana"] != 1 {
		t.Fatalf("eligible by store %v", tally.EligibleByStore)
	}
	if tally.EligibleByArm[ArmOffer] != 1 || tally.EligibleByArm[ArmControl] != 1 || tally.EligibleByArm[ArmHoldout] != 1 {
		t.Fatalf("eligible by arm %v", tally.EligibleByArm)
	}
	if tally.ByStore["stripe"] != 5 || tally.ByStore["google"] != 1 || tally.ByStore["apple"] != 2 || tally.ByStore["solana"] != 1 {
		t.Fatalf("candidates by store %v", tally.ByStore)
	}
}

// A real run opens exactly the eligible networks (the holdout too: its W1 is
// a virtual send), and counts an open that loses a race with the scan.
func TestRunWinbackBackfillRealRunOpensTheEligible(t *testing.T) {
	f := backfillFakeWorld()
	f.openOk["apple-ok"] = false
	tally := RunWinbackBackfill(f.source(backfillCandidates()), backfillDay("2026-09-01"), backfillDay("2026-10-17"), false, false)
	if len(f.opened) != 3 {
		t.Fatalf("opened %v, want the three eligible networks", f.opened)
	}
	for _, k := range f.opened {
		switch k {
		case "stripe-ok", "apple-ok", "solana-holdout":
		default:
			t.Fatalf("opened an ineligible network %s", k)
		}
	}
	if tally.Opened != 2 || tally.NotOpened != 1 {
		t.Fatalf("opened %d not opened %d, want 2 and 1", tally.Opened, tally.NotOpened)
	}
	if tally.OpenedByArm[ArmHoldout] != 1 || tally.OpenedByArm[ArmOffer] != 1 {
		t.Fatalf("opened by arm %v", tally.OpenedByArm)
	}
}

// --include-play keeps Play payers, as any other market.
func TestRunWinbackBackfillIncludePlay(t *testing.T) {
	f := backfillFakeWorld()
	tally := RunWinbackBackfill(f.source(backfillCandidates()), backfillDay("2026-09-01"), backfillDay("2026-10-17"), true, true)
	if tally.Skipped[WinbackBackfillSkipPlayExcluded] != 0 {
		t.Fatalf("play excluded with include_play: %v", tally.Skipped)
	}
	if tally.EligibleByStore["google"] != 1 || tally.Eligible != 4 {
		t.Fatalf("eligible %d by store %v, want 4 with one Play payer", tally.Eligible, tally.EligibleByStore)
	}
}

// Without a running W test a network has no arm; the controller refuses a
// real run then, and the dry run shows it as "none".
func TestRunWinbackBackfillNoTestArmIsNone(t *testing.T) {
	f := backfillFakeWorld()
	f.arm = map[string]string{}
	tally := RunWinbackBackfill(f.source(backfillCandidates()), backfillDay("2026-09-01"), backfillDay("2026-10-17"), false, true)
	if tally.EligibleByArm[WinbackBackfillNoArm] != 3 {
		t.Fatalf("eligible by arm %v, want 3 under none", tally.EligibleByArm)
	}
}

// Nothing is read for a candidate the range or the Play rule leaves out.
func TestRunWinbackBackfillReadsOnlyWhatPassesThePureRules(t *testing.T) {
	f := backfillFakeWorld()
	RunWinbackBackfill(f.source(backfillCandidates()), backfillDay("2026-09-01"), backfillDay("2026-10-17"), false, true)
	// 9 distinct candidates, less the late one and the Play payer
	if f.readCalls != 7 {
		t.Fatalf("paid read %d times, want 7", f.readCalls)
	}
}
