// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"encoding/json"
	"testing"
	"time"
)

func appTestDay(value string) time.Time {
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		panic(err)
	}
	return t
}

// appliesOnDevice is the sdk's device-side rule (ReengageInApp.highlightsLocked)
// over flattened entries: the platform's own entry, else "*"; the region; a
// release after the last connection and no later than now; the bounds.
func appliesOnDevice(entries []*AppHighlight, id string, platform string, country string, lastConnect time.Time, now time.Time) bool {
	var entry *AppHighlight
	for _, e := range entries {
		if e.Id != id {
			continue
		}
		if e.Platform == platform {
			entry = e
			break
		}
		if e.Platform == "*" && entry == nil {
			entry = e
		}
	}
	if entry == nil {
		return false
	}
	if 0 < len(entry.Countries) && !containsFold(entry.Countries, country) {
		return false
	}
	if entry.ReleasedAt.After(now) || !entry.ReleasedAt.After(lastConnect) {
		return false
	}
	if entry.LastConnectFrom != nil && lastConnect.Before(*entry.LastConnectFrom) {
		return false
	}
	if entry.LastConnectTo != nil && !lastConnect.Before(*entry.LastConnectTo) {
		return false
	}
	return true
}

// The flattened entries answer exactly as Highlight.applies does, for every
// platform, country and last connection around the dates: the apps' reminder
// names a change on the same facts the lapsed emails use.
func TestAppHighlightsMatchHighlightApplies(t *testing.T) {
	from, to := appTestDay("2026-10-12"), appTestDay("2026-10-27")
	highlights := []*Highlight{
		{Id: HighlightConnectionFixes, Released: map[string]time.Time{"windows": appTestDay("2026-10-22"), "linux": appTestDay("2026-10-22"), "android": appTestDay("2026-11-25")}},
		{Id: HighlightConnectionRegion, Countries: []string{"cn"}, Released: map[string]time.Time{"*": appTestDay("2026-11-20")}},
		// listed platforms: "*" spreads to those without a date; a date for a
		// platform off the list is never news
		{Id: HighlightPostQuantum, Platforms: []string{"android", "ios", "macos"}, Released: map[string]time.Time{"*": appTestDay("2026-11-10"), "ios": appTestDay("2026-12-01"), "windows": appTestDay("2026-11-01")}},
		{Id: HighlightOutages, Released: map[string]time.Time{"*": appTestDay("2026-10-27")}, LastConnectFrom: &from, LastConnectTo: &to},
	}
	entries := AppHighlights(highlights)
	platforms := []string{"android", "ios", "macos", "windows", "linux", "web"}
	countries := []string{"", "CN", "US"}
	lastConnects := []time.Time{appTestDay("2026-10-01"), appTestDay("2026-10-20"), appTestDay("2026-10-27"), appTestDay("2026-11-15"), appTestDay("2026-11-26")}
	nows := []time.Time{appTestDay("2026-11-01"), appTestDay("2026-11-24"), appTestDay("2026-12-31")}
	checked := 0
	for _, h := range highlights {
		for _, platform := range platforms {
			for _, country := range countries {
				for _, lastConnect := range lastConnects {
					for _, now := range nows {
						want := h.applies(platform, country, lastConnect, &lastConnect, now)
						got := appliesOnDevice(entries, h.Id, platform, country, lastConnect, now)
						if want != got {
							t.Errorf("%s on %s in %q, last connected %s, at %s: server %v, apps %v", h.Id, platform, country, lastConnect.Format("01-02"), now.Format("01-02"), want, got)
						}
						checked += 1
					}
				}
			}
		}
	}
	if checked != 4*6*3*5*3 {
		t.Fatalf("checked %d cases", checked)
	}
}

// The wire shape: one entry per dated platform, sorted, countries upper-case,
// RFC 3339 dates, the bounds only where set, and an empty list (never null)
// without highlights.
func TestAppHighlightsWireShape(t *testing.T) {
	entries := AppHighlights([]*Highlight{
		nil,
		{Id: " "},
		{Id: HighlightConnectionFixes, Countries: []string{" cn "}, Released: map[string]time.Time{"Windows": appTestDay("2026-10-22"), "linux": appTestDay("2026-10-23")}},
	})
	b, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"id":"connection_fixes","platform":"linux","released_at":"2026-10-23T00:00:00Z","countries":["CN"]},` +
		`{"id":"connection_fixes","platform":"windows","released_at":"2026-10-22T00:00:00Z","countries":["CN"]}]`
	if string(b) != want {
		t.Fatalf("got %s\nwant %s", b, want)
	}
	b, err = json.Marshal(AppHighlights(nil))
	if err != nil || string(b) != "[]" {
		t.Fatalf("no highlights: %s %v", b, err)
	}
}
