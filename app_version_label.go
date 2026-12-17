package server

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The label of a client's app version: one bounded word for a metric, whatever
// the client sent.
const (
	AppVersionLabelUnknown = "unknown"
	AppVersionLabelOther   = "other"

	// releases this recent keep their day, so a rollout can be followed
	// release by release while it happens; older releases fold into their
	// month. The window and the date checks bound the labels.
	AppVersionLabelDayWindow = 62 * 24 * time.Hour
	// a release dated after now by more than this is not a real release
	appVersionLabelFutureSlack = 48 * time.Hour
	// app versions are calendar releases since 2025.3.31
	appVersionLabelMinYear = 2025
)

// AppVersionLabel normalizes a client's app version to a bounded label. The apps
// send their calendar release with an optional build code:
// "2026.10.1-1060587890" (Android, Windows) or "2026.10.1" (Apple). The build
// code is dropped. A release within AppVersionLabelDayWindow of now keeps its
// day, "2026.10.1"; an older one is its month, "2025.12". No version is unknown;
// anything else, including a date in the future, is other, so the label set
// stays bounded whatever a client sends.
func AppVersionLabel(appVersion string, now time.Time) string {
	appVersion = strings.TrimSpace(appVersion)
	if appVersion == "" {
		return AppVersionLabelUnknown
	}
	release, ok := appVersionDay(appVersion)
	if !ok || now.Add(appVersionLabelFutureSlack).Before(release) {
		return AppVersionLabelOther
	}
	year, month, day := release.Date()
	if now.Sub(release) <= AppVersionLabelDayWindow {
		return fmt.Sprintf("%d.%d.%d", year, month, day)
	}
	return fmt.Sprintf("%d.%d", year, month)
}

// AppVersionAtLeast reports whether appVersion is minVersion or a later release,
// by calendar day: an app version's build code is ignored. A version of any
// other shape is not at least anything, and nothing is at least a minimum of any
// other shape.
func AppVersionAtLeast(appVersion string, minVersion string) bool {
	version, ok := appVersionDay(appVersion)
	if !ok {
		return false
	}
	floor, ok := appVersionDay(minVersion)
	if !ok {
		return false
	}
	return !version.Before(floor)
}

// IsAppVersion reports whether the value is an app release, by its shape and its
// day.
func IsAppVersion(value string) bool {
	_, ok := appVersionDay(value)
	return ok
}

// The calendar day an app version names, "2026.10.1-1060587890" or "2026.10.1",
// a leading "v" allowed; false for any other shape and for a day that is none.
func appVersionDay(appVersion string) (time.Time, bool) {
	appVersion = strings.TrimPrefix(strings.TrimSpace(appVersion), "v")
	if i := strings.IndexAny(appVersion, "-+ _"); 0 <= i {
		appVersion = appVersion[:i]
	}
	parts := strings.Split(appVersion, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	var numbers [3]int
	for i, part := range parts {
		if part == "" || 4 < len(part) || strings.Trim(part, "0123456789") != "" {
			return time.Time{}, false
		}
		numbers[i], _ = strconv.Atoi(part)
	}
	year, month, day := numbers[0], numbers[1], numbers[2]
	release := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if year < appVersionLabelMinYear ||
		release.Year() != year || release.Month() != time.Month(month) || release.Day() != day {
		return time.Time{}, false
	}
	return release, true
}
