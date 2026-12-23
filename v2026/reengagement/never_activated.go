// SPDX-License-Identifier: MPL-2.0

package reengagement

// Stream N, never activated (owner, 2026-11-30; campaigns review of
// 2026-11-30, item 4). Its default email asked "Should I keep writing to
// you?" (r3_keep): 151 sends, 1 click, none of 22 reactivated, and 2.1% hard
// bounces, while the stream was about to grow about fifty-fold as the bulk
// sign-ups of mid November reach day 30. Now:
//   - an episode opens only for a network with a registered device (a
//     `device` row: an app or the browser extension signed in a client). 96%
//     of the networks that were about to enter had none, and an address
//     nobody installed anything for is the one that bounces;
//   - the default N1 is the setup help (n1_nudge/setup_help): what URnetwork
//     does, the one step left, a Connect button (or the update), and the
//     reply line. The answers' variants (not_needed, trust) are unchanged;
//   - a stop at 1.5% hard bounces on the stream's N1 sends over the trailing
//     30 days (BounceStopTripped), latched in the experiment-state overlay
//     under StreamStopExperimentId until an operator resumes it;
//   - the stream runs as the 50/50 test reengage_never_1 (registry), on a
//     first connection within 14 days.

import (
	"strings"
	"time"
)

// VariantSetupHelp is N1's default: the setup help, shared in copy with the
// onboarding campaign's day 7 email for a network that never connected
// (onboarding.TemplateE4bSetupHelp).
const VariantSetupHelp = "setup_help"

// Exits of stream N.
const (
	// the setup help has no Brevo template yet: the release has not uploaded
	// it (the scan opens no episode until it has; this exits one already open)
	ExitSetupHelpNoTemplate = "setup_help_no_template"
	// the stream's hard-bounce stop is latched
	ExitStreamStopped = "stream_stopped"
)

// The stream stop's row in the experiment-state overlay
// (network_onboarding_experiment_state): experiment id "stream:<stream>",
// variant "all", status paused while stopped. It is no registry experiment.
// `bringyourctl onboarding experiments --resume --experiment=stream:never_activated --variant=all`
// resumes the stream, and the bounce window then starts at the resume.
const StreamStopVariant = "all"

const streamStopPrefix = "stream:"

// StreamStopExperimentId is the overlay id of a stream's stop.
func StreamStopExperimentId(stream string) string {
	return streamStopPrefix + stream
}

// StreamStopStream is the stream a stop's overlay id names, or ok false for
// any other id.
func StreamStopStream(experimentId string) (stream string, ok bool) {
	stream, ok = strings.CutPrefix(experimentId, streamStopPrefix)
	if !ok || stream == "" {
		return "", false
	}
	switch stream {
	case StreamLapsed, StreamNeverActivated, StreamFix, StreamWinback:
		return stream, true
	}
	return "", false
}

// The hard-bounce stop of stream N: over the trailing BounceStopWindow (or
// since the last resume, when later), at least BounceStopMinSends real N1
// sends with BounceStopRate or more of them hard bounced. 2% hard bounces is
// Brevo's own suspension line, so the stop sits below it, as the lapsed
// test's guardrail does.
const (
	BounceStopWindow   = 30 * 24 * time.Hour
	BounceStopMinSends = 100
	BounceStopRate     = 0.015
)

// BounceStopTripped reports whether `bounced` hard bounces of `sent` real
// sends stop the stream: at least BounceStopMinSends sends, and a bounce rate
// at or over BounceStopRate (15 bounces in 1,000 sends stop it; 14 do not).
func BounceStopTripped(sent int, bounced int) bool {
	if sent < BounceStopMinSends || bounced <= 0 {
		return false
	}
	// integer form of bounced/sent >= 0.015
	return 1000*bounced >= 15*sent
}

// BounceStopSince is where the bounce window starts at `now`: the trailing
// window, or the last resume when it is later.
func BounceStopSince(now time.Time, resumedAt *time.Time) time.Time {
	since := now.Add(-BounceStopWindow)
	if resumedAt != nil && resumedAt.After(since) {
		since = *resumedAt
	}
	return since
}

// ReleasedFor is when the highlight's change reached the platform's
// installable build ("*" covers every platform), or ok false when it has not.
func (h *Highlight) ReleasedFor(platform string) (time.Time, bool) {
	return h.releasedAt(platform)
}

// ConnectionFixesReleasedFor is when the connection fixes (the
// connection_fixes highlight) reached the platform, or nil when they have
// not: the setup help's button goes to the update for an app older than that
// release (onboarding.AppUpdateDue).
func ConnectionFixesReleasedFor(highlights []*Highlight, platform string) *time.Time {
	if platform == "" {
		return nil
	}
	for _, h := range highlights {
		if h == nil || h.Id != HighlightConnectionFixes {
			continue
		}
		if 0 < len(h.Platforms) && !containsFold(h.Platforms, platform) {
			return nil
		}
		if t, ok := h.ReleasedFor(platform); ok {
			return &t
		}
		return nil
	}
	return nil
}
