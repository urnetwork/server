// SPDX-License-Identifier: MPL-2.0

package reengagement

// The one-time win-back backfill (owner, 2026-11-30, "One-time backfill";
// campaigns review 2026-11-30, item 12). Stream W opens an episode on the day
// Pro has been over for Schedule.WinbackAfterDays, with the scan's few days of
// catch-up, and it went on on 2026-11-18. The first scans reached windows
// that ended from about 2026-10-17 (the markets whose end carries our grace)
// and 2026-09-17 (the App Store and Play), so the past payers whose Pro ended
// before that were never offered W1. The backfill opens each such episode
// once, through the scan's own path: the mail policy, the running W test's
// arms, the caps, the cooldown and the suppressions apply as they do to the
// scan, and W1 issues the comeback offer at the send as it always does. This
// file is the selection, pure; controller/reengagement_winback_backfill.go
// loads the facts and opens the episodes.

import (
	"sort"
	"time"
)

// Why the backfill leaves a candidate out (the keys of WinbackBackfillTally.Skipped).
const (
	WinbackBackfillSkipOutOfRange = "out_of_range"
	// the network never paid for a period: a trial alone, or a refund, a
	// dispute or a store revocation on record (as the scan's W rule)
	WinbackBackfillSkipNeverPaid = "never_paid"
	// stream W already opened an episode for the network or mailed it W1
	WinbackBackfillSkipPriorWinback = "prior_winback"
	// a Google Play payer, left out unless asked for (--include-play)
	WinbackBackfillSkipPlayExcluded = "play_excluded"
	// StartNetworkReengagement would not open the episode now
	WinbackBackfillSkipOpenEpisode = "open_episode"
	WinbackBackfillSkipCooldown    = "cooldown"
	WinbackBackfillSkipQuiet       = "quiet"
	// prefix of the mail policy's refusals: "policy:<exit reason>"
	WinbackBackfillSkipPolicyPrefix = "policy:"
)

// WinbackBackfillPlayMarket is the subscription_renewal market of Google Play.
const WinbackBackfillPlayMarket = "google"

// WinbackBackfillNoArm is the arm label of a network no running W test assigns.
const WinbackBackfillNoArm = "none"

// WinbackBackfillEndTo is the exclusive end of the backfill's range for one
// kind of window: the requested end, and never a window whose W1 day has not
// come, since the scan opens those itself (Pro must have been over for
// afterDays, Schedule.WinbackAfterDays). today is the UTC day the backfill
// runs on.
func WinbackBackfillEndTo(endedTo time.Time, today time.Time, afterDays int) time.Time {
	last := today.Add(-time.Duration(afterDays) * 24 * time.Hour)
	if last.Before(endedTo) {
		return last
	}
	return endedTo
}

// EpisodeOpenBlock is why StartNetworkReengagement would not open a stream's
// episode (any stream but fix, which ignores the cooldown) on the network's
// row now, or "" when it would: an episode still open, one started at or
// after cooldownBefore, or a quiet window running. exitedAt nil means the
// row's episode is open; a network without a row passes hasRow false.
func EpisodeOpenBlock(hasRow bool, exitedAt *time.Time, startedAt time.Time, quietUntil *time.Time, cooldownBefore time.Time, now time.Time) string {
	if !hasRow {
		return ""
	}
	if exitedAt == nil {
		return WinbackBackfillSkipOpenEpisode
	}
	if !startedAt.Before(cooldownBefore) {
		return WinbackBackfillSkipCooldown
	}
	if quietUntil != nil && now.Before(*quietUntil) {
		return WinbackBackfillSkipQuiet
	}
	return ""
}

// WinbackBackfillCandidate is one network the scan's W query lists for the
// backfill's range: its latest supporter window's end and market.
type WinbackBackfillCandidate[K comparable] struct {
	Key     K
	EndedAt time.Time
	Market  string
}

// WinbackBackfillSource is what the backfill reads about each candidate, and
// its one write. Every function is called only for a candidate still in the
// running, in this order: Paid, PriorWinback, PolicyExit, EpisodeBlock, Arm,
// then Open on a real run.
type WinbackBackfillSource[K comparable] struct {
	Candidates []WinbackBackfillCandidate[K]
	// the network paid for a period (model.NetworkHasPaidSupporterPeriod)
	Paid func(K) bool
	// stream W opened an episode for the network or mailed it W1, ever
	PriorWinback func(K) bool
	// the mail policy's exit for the network now, or ""
	PolicyExit func(K) string
	// EpisodeOpenBlock of the network's row now, or ""
	EpisodeBlock func(K) string
	// the network's arm in the running W test, "" when none runs
	Arm func(K) string
	// opens the episode; false when it did not open (a race with the scan)
	Open func(K) bool
}

// WinbackBackfillTally is what a run found and did. Counts are networks.
type WinbackBackfillTally struct {
	Candidates int            `json:"candidates"`
	ByStore    map[string]int `json:"by_store"`
	Skipped    map[string]int `json:"skipped"`
	// would open (a dry run) or tried to open (a real run), by market and by
	// the arm the W test gives them
	Eligible        int            `json:"eligible"`
	EligibleByStore map[string]int `json:"eligible_by_store"`
	EligibleByArm   map[string]int `json:"eligible_by_arm"`
	// a real run's outcome
	Opened        int            `json:"opened"`
	OpenedByStore map[string]int `json:"opened_by_store"`
	OpenedByArm   map[string]int `json:"opened_by_arm"`
	NotOpened     int            `json:"not_opened"`
}

// WinbackBackfillSkip is why the backfill leaves a candidate out before any
// read of Main, or "" when it reads on: the end outside [from, to), or a Play
// payer without includePlay.
func WinbackBackfillSkip(endedAt time.Time, market string, from time.Time, to time.Time, includePlay bool) string {
	if endedAt.Before(from) || !endedAt.Before(to) {
		return WinbackBackfillSkipOutOfRange
	}
	if market == WinbackBackfillPlayMarket && !includePlay {
		return WinbackBackfillSkipPlayExcluded
	}
	return ""
}

// RunWinbackBackfill applies the selection to every candidate once (a network
// listed twice counts once) and, unless dryRun, opens the episode of each one
// that passes. A dry run never calls Open.
func RunWinbackBackfill[K comparable](src WinbackBackfillSource[K], from time.Time, to time.Time, includePlay bool, dryRun bool) WinbackBackfillTally {
	tally := WinbackBackfillTally{
		ByStore:         map[string]int{},
		Skipped:         map[string]int{},
		EligibleByStore: map[string]int{},
		EligibleByArm:   map[string]int{},
		OpenedByStore:   map[string]int{},
		OpenedByArm:     map[string]int{},
	}
	candidates := append([]WinbackBackfillCandidate[K](nil), src.Candidates...)
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].EndedAt.Before(candidates[j].EndedAt)
	})
	seen := map[K]bool{}
	for _, c := range candidates {
		if seen[c.Key] {
			continue
		}
		seen[c.Key] = true
		store := c.Market
		if store == "" {
			store = ResultsUnknown
		}
		tally.Candidates++
		tally.ByStore[store]++
		skip := WinbackBackfillSkip(c.EndedAt, c.Market, from, to, includePlay)
		if skip == "" && !src.Paid(c.Key) {
			skip = WinbackBackfillSkipNeverPaid
		}
		if skip == "" && src.PriorWinback(c.Key) {
			skip = WinbackBackfillSkipPriorWinback
		}
		if skip == "" {
			if exit := src.PolicyExit(c.Key); exit != "" {
				skip = WinbackBackfillSkipPolicyPrefix + exit
			}
		}
		if skip == "" {
			skip = src.EpisodeBlock(c.Key)
		}
		if skip != "" {
			tally.Skipped[skip]++
			continue
		}
		arm := src.Arm(c.Key)
		if arm == "" {
			arm = WinbackBackfillNoArm
		}
		tally.Eligible++
		tally.EligibleByStore[store]++
		tally.EligibleByArm[arm]++
		if dryRun {
			continue
		}
		if src.Open(c.Key) {
			tally.Opened++
			tally.OpenedByStore[store]++
			tally.OpenedByArm[arm]++
		} else {
			tally.NotOpened++
		}
	}
	return tally
}
