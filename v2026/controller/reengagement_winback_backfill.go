// SPDX-License-Identifier: MPL-2.0

package controller

// The one-time win-back backfill (owner, 2026-11-30, "One-time backfill";
// campaigns review 2026-11-30, item 12): W1 for the past payers whose Pro
// ended before stream W's first scans could reach them (it went on on
// 2026-11-18; the scan opens a W episode only on the day Pro has been over
// for Schedule.WinbackAfterDays, with a few days of catch-up). Each episode
// opens through the scan's own path (the mail policy, then
// openReengagementEpisode), so the running W test assigns its arms, and the
// caps, the cooldown, the suppressions and the offer at the send apply as
// they do to the scan. The selection is reengagement.RunWinbackBackfill.
//
// Run once, from bringyourctl (reengagement winback-backfill), with the dry
// run first. Everything here reads and writes Postgres only: no Redis.

import (
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

type ReengagementWinbackBackfillArgs struct {
	// the latest supporter window's end, [EndedFrom, EndedTo), UTC
	EndedFrom time.Time `json:"ended_from"`
	EndedTo   time.Time `json:"ended_to"`
	// keep Google Play payers (left out by default)
	IncludePlay bool `json:"include_play,omitempty"`
	// read and count, write nothing
	DryRun bool `json:"dry_run,omitempty"`
}

type ReengagementWinbackBackfillResult struct {
	DryRun      bool   `json:"dry_run"`
	IncludePlay bool   `json:"include_play"`
	EndedFrom   string `json:"ended_from"`
	// the range's end for windows that carry our grace and for store windows:
	// the requested end, or the scan's own W1 day when that is earlier
	EndedToGrace string `json:"ended_to_grace"`
	EndedToStore string `json:"ended_to_store"`
	// reengagement.yml enabled and streams.winback, and the W test running now
	ProgramEnabled bool   `json:"program_enabled"`
	StreamEnabled  bool   `json:"stream_enabled"`
	WinbackTest    string `json:"winback_test"`
	reengagement.WinbackBackfillTally
}

// ReengagementWinbackBackfill runs the backfill. A real run refuses unless
// the program and stream W are on and a W test is running: a W episode opened
// outside every test would be mailed with no holdout and keep that for good.
func ReengagementWinbackBackfill(args *ReengagementWinbackBackfillArgs, clientSession *session.ClientSession) (*ReengagementWinbackBackfillResult, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()
	cfg := model.Reengagement()
	s := cfg.ScheduleValue()
	stream := reengagement.StreamWinback
	surface := model.ExperimentSurfaceForStream(stream)

	if args.EndedFrom.IsZero() || args.EndedTo.IsZero() || !args.EndedFrom.Before(args.EndedTo) {
		return nil, fmt.Errorf("winback backfill: --ended-from must be before --ended-to")
	}
	today := dayStart(now)
	endToGrace := reengagement.WinbackBackfillEndTo(args.EndedTo, today, s.WinbackAfterDays(true))
	endToStore := reengagement.WinbackBackfillEndTo(args.EndedTo, today, s.WinbackAfterDays(false))

	result := &ReengagementWinbackBackfillResult{
		DryRun:         args.DryRun,
		IncludePlay:    args.IncludePlay,
		EndedFrom:      args.EndedFrom.UTC().Format("2006-01-02"),
		EndedToGrace:   endToGrace.UTC().Format("2006-01-02"),
		EndedToStore:   endToStore.UTC().Format("2006-01-02"),
		ProgramEnabled: cfg.Enabled,
		StreamEnabled:  cfg.StreamEnabled(stream),
	}
	for _, e := range cfg.Experiments {
		if e.Surface == surface && e.Active(now) {
			result.WinbackTest = e.Id
			break
		}
	}
	if !args.DryRun && (!result.ProgramEnabled || !result.StreamEnabled || result.WinbackTest == "") {
		return result, fmt.Errorf("winback backfill: refused, the program (%t), stream W (%t) and a running W test (%q) must all be on", result.ProgramEnabled, result.StreamEnabled, result.WinbackTest)
	}

	// the scan's W query over the backfill's range, per kind of window
	candidates := []reengagement.WinbackBackfillCandidate[server.Id]{}
	for _, grace := range []bool{true, false} {
		endTo := endToStore
		if grace {
			endTo = endToGrace
		}
		if !args.EndedFrom.Before(endTo) {
			continue
		}
		for _, c := range model.ListWinbackReengagementCandidates(ctx, args.EndedFrom, endTo, grace, cfg.BatchLimit()) {
			candidates = append(candidates, reengagement.WinbackBackfillCandidate[server.Id]{
				Key:     c.NetworkId,
				EndedAt: c.At,
				Market:  c.Market,
			})
		}
	}

	// each network's mail context, read with the policy check and used by
	// the open, as the scan's open does
	type mailFacts struct {
		mailContext ReengagementContext
		reader      mailReader
	}
	contexts := map[server.Id]mailFacts{}
	cooldownBefore := now.Add(-time.Duration(s.CooldownDays) * day)
	src := reengagement.WinbackBackfillSource[server.Id]{
		Candidates: candidates,
		Paid: func(networkId server.Id) bool {
			return model.NetworkHasPaidSupporterPeriod(ctx, networkId)
		},
		PriorWinback: func(networkId server.Id) bool {
			return model.NetworkHadWinbackEpisode(ctx, networkId)
		},
		PolicyExit: func(networkId server.Id) string {
			mailContext, reader := reengagementContextReader(ctx, networkId, nil)
			contexts[networkId] = mailFacts{mailContext: mailContext, reader: reader}
			return reengagementPolicyExit(ctx, networkId, stream, mailContext.Country, now)
		},
		EpisodeBlock: func(networkId server.Id) string {
			row := model.GetNetworkReengagement(ctx, networkId)
			if row == nil {
				return reengagement.EpisodeOpenBlock(false, nil, time.Time{}, nil, cooldownBefore, now)
			}
			return reengagement.EpisodeOpenBlock(true, row.ExitedAt, row.StartedAt, row.QuietUntil, cooldownBefore, now)
		},
		Arm: func(networkId server.Id) string {
			if a := cfg.AssignmentForSurface(networkId, surface, now); a != nil {
				return a.Variant
			}
			return ""
		},
		Open: func(networkId server.Id) bool {
			c := contexts[networkId]
			return openReengagementEpisode(clientSession, networkId, stream, reengagement.StepW1, nil, c.mailContext, c.reader.SendZone, now)
		},
	}
	result.WinbackBackfillTally = reengagement.RunWinbackBackfill(src, args.EndedFrom, args.EndedTo, args.IncludePlay, args.DryRun)
	return result, nil
}
