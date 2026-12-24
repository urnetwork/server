// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"sort"
	"strings"
	"time"
)

// The apps' side of the program (mmm/reengagement/PLAN.md "IN THE APP"): the
// sdk's ReengageInApp decides the local reminder, the welcome-back sheet and
// the auto-connect offer on the device. The server hands it two things on the
// plan response: the reminder test's assignment, and the "what changed" items
// below, the same facts the lapsed emails use, so a reminder names a change
// only once it reached the device's platform.

// AppHighlight is one "what changed" item as the plan response carries it
// (`reengage_highlights`): one entry per platform the change reached, the
// highlight's `released` dates flattened. Platform "*" stands for every
// platform without its own entry.
type AppHighlight struct {
	Id         string    `json:"id"`
	Platform   string    `json:"platform"`
	ReleasedAt time.Time `json:"released_at"`
	// empty = every country
	Countries []string `json:"countries,omitempty"`
	// only for a last connection in [from, to)
	LastConnectFrom *time.Time `json:"last_connect_from,omitempty"`
	LastConnectTo   *time.Time `json:"last_connect_to,omitempty"`
}

// AppHighlights flattens highlights for the apps, keeping the device-side rule
// equal to Highlight.applies: an entry per dated platform, and a "*" date
// spread over the listed platforms that have no date of their own (when the
// highlight lists platforms, a date for a platform outside the list is never
// news, so it is left out). Highlights in their configured order, platforms
// sorted; never nil.
func AppHighlights(highlights []*Highlight) []*AppHighlight {
	out := []*AppHighlight{}
	for _, h := range highlights {
		if h == nil || strings.TrimSpace(h.Id) == "" {
			continue
		}
		countries := []string{}
		for _, country := range h.Countries {
			if country = strings.ToUpper(strings.TrimSpace(country)); country != "" {
				countries = append(countries, country)
			}
		}
		if len(countries) == 0 {
			countries = nil
		}
		platformReleasedAts := map[string]time.Time{}
		for platform, releasedAt := range h.Released {
			platform = strings.ToLower(strings.TrimSpace(platform))
			if platform == "" {
				continue
			}
			platformReleasedAts[platform] = releasedAt
		}
		if releasedAt, ok := platformReleasedAts["*"]; ok && 0 < len(h.Platforms) {
			delete(platformReleasedAts, "*")
			for _, platform := range h.Platforms {
				platform = strings.ToLower(strings.TrimSpace(platform))
				if _, own := platformReleasedAts[platform]; platform != "" && !own {
					platformReleasedAts[platform] = releasedAt
				}
			}
		}
		platforms := make([]string, 0, len(platformReleasedAts))
		for platform := range platformReleasedAts {
			if platform != "*" && 0 < len(h.Platforms) && !containsFold(h.Platforms, platform) {
				continue
			}
			platforms = append(platforms, platform)
		}
		sort.Strings(platforms)
		for _, platform := range platforms {
			out = append(out, &AppHighlight{
				Id:              h.Id,
				Platform:        platform,
				ReleasedAt:      platformReleasedAts[platform].UTC(),
				Countries:       countries,
				LastConnectFrom: h.LastConnectFrom,
				LastConnectTo:   h.LastConnectTo,
			})
		}
	}
	return out
}
