// SPDX-License-Identifier: MPL-2.0

package onboarding

// The offer gate (owner, 2026-11-30; campaigns review of 2026-11-30, item 4).
// The offer emails (E3a, E4b, E5b) go only to networks that have connected at
// least once: 58% of them went to networks that had never connected, and
// 6,007 such sends in five days brought 2 purchases and 10 clicks, against 19
// purchases and 112 clicks from 5,086 offer emails to connected networks. A
// never-connected network on path B gets the setup help email on day 7
// instead (TemplateE4bSetupHelp), and no offer is issued by email.
//
// The change runs as a 50/50 test (surface offer.never_connected) among the
// never-connected networks on path B: its control arm keeps today's offer
// emails (E4b, then E5b), its setup_help arm gets the setup help. With no
// test running, the gate is the rule: setup help, no offer. The test decides
// on a first connection within 14 days of day 7, with purchases as the
// guardrail. Every never-connected network on path B that reaches day 7 with
// an assignment is exposed, whatever its arm and whatever its day 7 sends
// (offer.never_connected.exposed).
//
// Since the trimmed sequence (owner 2026-12-21; campaign.go) E5b is gone, so
// the control arm's offer is E4b alone, and a never-connected network on path
// A gets the setup help on its day 7 too, outside the test.

import (
	"strconv"
	"strings"
	"time"
)

// TemplateE4bSetupHelp is day 7's email for a never-connected network (path B,
// and path A since the trimmed sequence): what URnetwork does, the one step
// left, a Connect button (or the update, AppUpdateDue), the reply line, the
// one-tap "what got in the way?" reasons and the closing line that says no
// setup email follows (owner 2026-12-21).
const TemplateE4bSetupHelp = "e4b_setup_help"

// The never-connected offer test's arms (surface offer.never_connected).
const (
	// today's offer email: E4b issues the offer (E5b, its last day, is
	// dropped in the trimmed sequence)
	NeverConnectedArmControl = "control"
	// the setup help email on day 7, no offer
	NeverConnectedArmSetupHelp = "setup_help"
)

// OfferEmailAllowed reports whether the offer emails may go to the network:
// it has connected, or it is in the test's control arm, which keeps today's
// offer emails for a network that never connected.
func OfferEmailAllowed(f Facts) bool {
	return f.HasConnected || f.NeverConnectedArm == NeverConnectedArmControl
}

// neverConnectedExposure reports whether a path B network's day 7 decision is
// an exposure to the test: it never connected and has an assignment.
func neverConnectedExposure(f Facts) bool {
	return !f.HasConnected && f.NeverConnectedArm != ""
}

// AppUpdateReleaseLag is how much older than a fix's store release an app
// build's version date may be and still be that release: the apps' versions
// are calendar releases dated at the build, and a store release goes live a
// few days later (Google Play's 2026.11.22 went live on 2026-11-25).
const AppUpdateReleaseLag = 7 * 24 * time.Hour

// AppUpdateDue reports whether the setup help's button should send the
// reader to the update (the store listing or the download page, /o/update)
// rather than to Connect: the newest app version the network's app reported
// on its platform is dated more than AppUpdateReleaseLag before the release
// of the connection fixes on that platform (reengagement.yml highlights,
// connection_fixes). A platform without that release has no newer build to
// get, and an unknown or malformed version is never out of date.
func AppUpdateDue(appVersion string, fixesReleased *time.Time) bool {
	if fixesReleased == nil {
		return false
	}
	built, ok := AppVersionDate(appVersion)
	if !ok {
		return false
	}
	return built.Add(AppUpdateReleaseLag).Before(*fixesReleased)
}

// AppVersionDate is the calendar date of an app version, year.month.day with
// an optional build code ("2026.10.15-1072765730", "2026.8.17", "v2026.9.3"),
// in UTC; ok is false for any other shape.
func AppVersionDate(appVersion string) (time.Time, bool) {
	version := strings.TrimPrefix(strings.TrimSpace(appVersion), "v")
	if i := strings.IndexAny(version, "-+ _"); 0 <= i {
		version = version[:i]
	}
	fields := strings.Split(version, ".")
	if len(fields) != 3 {
		return time.Time{}, false
	}
	parts := [3]int{}
	for i, field := range fields {
		if field == "" || strings.Trim(field, "0123456789") != "" {
			return time.Time{}, false
		}
		n, err := strconv.Atoi(field)
		if err != nil {
			return time.Time{}, false
		}
		parts[i] = n
	}
	year, month, day := parts[0], parts[1], parts[2]
	if year < 2000 || month < 1 || 12 < month || day < 1 || 31 < day {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Day() != day {
		// 2026.2.30 and the like
		return time.Time{}, false
	}
	return t, true
}

// setupHelpCtaUrl is the setup help's button: /o/connect, or /o/update when
// the reader's app is out of date (AppUpdateDue). The landing page routes by
// the url's slug, so the token keeps the step it carries.
func setupHelpCtaUrl(siteUrl string, token string, update bool) string {
	slug := SlugConnect
	if update {
		slug = SlugUpdate
	}
	return strings.TrimRight(siteUrl, "/") + landingPath + slug + "?t=" + token
}

// SetupHelpCtaUrl is setupHelpCtaUrl for the re-engagement program's setup
// help (n1_nudge/setup_help), which shares the email's copy and button.
func SetupHelpCtaUrl(siteUrl string, token string, update bool) string {
	return setupHelpCtaUrl(siteUrl, token, update)
}
