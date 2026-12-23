// SPDX-License-Identifier: MPL-2.0

package reengagement

// R3 of the lapsed stream, the one-tap reconnect email (owner, 2026-11-30:
// "One-tap reconnect email"; mmm/reengagement/templates/r3_reconnect). It is
// the episode's last email, on its day 30, and it asks no permission: it says
// what changed for the reader since they last connected (the same "what
// changed" items as R1), gives one button back into the app, and lists R2's
// five one-tap reasons. Until 2026-11-30 R3 was r3_keep, "Should I keep
// writing to you?", whose keep click no longer decided anything once the
// sunset was dropped (2026-11-15). The never-activated stream's R3, after an
// N1 that answered an onboarding reason, stays on r3_keep.
//
// The button opens the app (/o/connect), or the store listing or download
// page (/o/update) when the reader's app is older than a change the email
// names (ReconnectUpdate): the fix it describes is in a newer build than the
// one they have.

import (
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

// TemplateR3Reconnect is the lapsed stream's R3 template; its one variant is
// VariantLapsed (Brevo reengagement/r3_reconnect/lapsed/<locale>).
const TemplateR3Reconnect = "r3_reconnect"

// ExitNoTemplate ends an episode at a step whose template has no Brevo ids
// yet, so the step sends nothing and never retries: the lapsed R3 before the
// release that uploads r3_reconnect writes its ids. The holdout's virtual R3
// ends the same way, so both arms keep one rule.
const ExitNoTemplate = "no_template"

// ReconnectSlug is the landing slug of R3's button: update (the store listing
// or the download page) when the reader's app is out of date, else connect.
func ReconnectSlug(update bool) string {
	if update {
		return onboarding.SlugUpdate
	}
	return onboarding.SlugConnect
}

// AppVersionDate is the calendar day an app version names: the apps send
// year.month.day releases, with an optional build code ("2026.10.15-1072765730",
// "2026.8.17"; a leading "v" is allowed), as onboarding.AppVersionAtLeast
// reads them. ok is false for any other shape or an impossible date.
func AppVersionDate(version string) (date time.Time, ok bool) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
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
	date = time.Date(parts[0], time.Month(parts[1]), parts[2], 0, 0, 0, 0, time.UTC)
	// time.Date normalizes 2026.2.30 to March 2: such a version names no day
	if date.Year() != parts[0] || int(date.Month()) != parts[1] || date.Day() != parts[2] {
		return time.Time{}, false
	}
	return date, true
}

// appHighlights are the "what changed" items that are changes to the app, so
// a reader has them only in a build released after them: the connection
// fixes ("The new version of the app fixes..."), Connection region and Post
// Quantum Encryption. The outages item is news about the service, which no
// update brings.
var appHighlights = []string{HighlightConnectionFixes, HighlightConnectionRegion, HighlightPostQuantum}

// ReconnectUpdate reports whether R3's button sends the reader to the new
// version rather than straight into the app: one of the app changes the email
// names (applied, the ids NewsHighlights chose for the reader; appHighlights)
// reached the reader's platform on a day after the day their app version
// names. clientVersion is the version of the reader's newest app on that
// platform, "" when unknown; an unknown or unreadable version opens the app. A
// build is often dated a few days before the store release that carries it,
// so an app on that very build, opened before the release day, reads as out
// of date too: the button then opens the listing, which offers "Open" when
// there is nothing to update.
func ReconnectUpdate(highlights []*Highlight, applied []string, platform string, clientVersion string) bool {
	versionDate, ok := AppVersionDate(clientVersion)
	if !ok {
		return false
	}
	for _, id := range applied {
		if !containsFold(appHighlights, id) {
			continue
		}
		for _, h := range highlights {
			if h == nil || h.Id != id {
				continue
			}
			released, ok := h.releasedAt(platform)
			if !ok {
				continue
			}
			releasedDay := time.Date(released.Year(), released.Month(), released.Day(), 0, 0, 0, 0, time.UTC)
			if versionDate.Before(releasedDay) {
				return true
			}
		}
	}
	return false
}

// reconnectParams fills R3's params (mmm/reengagement/templates/r3_reconnect/
// lapsed/manifest.json): the button (connect, or update), the last connection
// day, the free daily data, the "what changed" flags, and R2's five reason
// links on the same token (the feedback route records an R2 reason from any
// re-engagement flow step's token, whatever slug it carries).
func reconnectParams(p map[string]string, in ParamsInput) {
	site := strings.TrimRight(in.SiteUrl, "/")
	p["cta_url"] = site + "/o/" + ReconnectSlug(in.ReconnectUpdate) + "?t=" + in.Token
	p["update"] = flag(in.ReconnectUpdate)
	p["last_connect_date"] = ""
	if in.LastConnectAt != nil {
		p["last_connect_date"] = onboarding.FormatDayLocale(*in.LastConnectAt, in.Location, in.Locale, in.Now)
	}
	p["daily_data_gb"] = onboarding.FormatGb(in.DailyDataGb)
	any := false
	for _, id := range TemplateHighlights {
		on := containsFold(in.Highlights, id)
		p["hl_"+id] = flag(on)
		any = any || on
	}
	p["hl_any"] = flag(any)
	for i, reason := range R2Reasons {
		p["reason_url_"+strconv.Itoa(i+1)] = onboarding.FeedbackUrl(in.SiteUrl, in.Token, "why="+reason)
	}
}
