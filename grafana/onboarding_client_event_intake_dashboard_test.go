// SPDX-License-Identifier: MPL-2.0

package grafana

import (
	"strings"
	"testing"
)

// The onboarding dashboard's client event intake row (server controller
// onboarding_client_event_intake.go): every event of POST /client/events by
// platform and outcome, the rejections by platform, name and reason, and each
// platform's rejected share over the 6 hours the warp alert reads. Each panel
// reads the per-process series and counts a series that began inside its
// window whole (TestCounterPanelsCountTheFirstCountOfANewSeries evaluates the
// first).
func TestOnboardingDashboardShowsClientEventIntake(t *testing.T) {
	dashboard := readTestDashboard(t, "onboarding.json")
	const metric = "urnetwork_onboarding_client_events_total"
	firstCount := func(selector string, window string) string {
		series := metric + selector
		return "(increase(" + series + "[" + window + "]) and " + series + " offset " + window + ") or " + series
	}
	all := `{env="$env",instance!=""}`
	rejected := `{env="$env",outcome="rejected",instance!=""}`
	for _, c := range []struct {
		id     int
		expr   string
		legend string
		unit   string
		// what the description must name
		names []string
	}{
		{
			id:     101,
			expr:   "sum by (platform, outcome) (" + firstCount(all, "1h") + ")",
			legend: "{{platform}} {{outcome}}",
			unit:   "short",
			names:  []string{"accepted", "deduplicated", "rejected", "failed", "a026477fc"},
		},
		{
			id:     102,
			expr:   "sum by (platform, name, reason) (" + firstCount(rejected, "1h") + ")",
			legend: "{{platform}} {{name}} {{reason}}",
			unit:   "short",
			names:  []string{"unknown_name", "server_only", "bad_prop", "bad_platform", "bad_app_version", "bad_locale", "bad_session", "missing_event"},
		},
		{
			id:     103,
			expr:   "sum by (platform) (" + firstCount(rejected, "6h") + ") / sum by (platform) (" + firstCount(all, "6h") + ")",
			legend: "{{platform}}",
			unit:   "percentunit",
			names:  []string{"ClientEventsRefusedShareHigh", "ClientEventsIntakeStopped"},
		},
	} {
		panel := dashboardPanelById(dashboard, c.id)
		if panel == nil {
			t.Errorf("onboarding dashboard has no client event intake panel %d", c.id)
			continue
		}
		if panel.Type != "timeseries" || len(panel.Targets) != 1 {
			t.Errorf("panel %d %q is not one time series", c.id, panel.Title)
			continue
		}
		if panel.Targets[0].Expr != c.expr {
			t.Errorf("panel %d reads\n%s\nwant\n%s", c.id, panel.Targets[0].Expr, c.expr)
		}
		if panel.Targets[0].LegendFormat != c.legend || panel.FieldConfig.Defaults.Unit != c.unit {
			t.Errorf("panel %d legend %q unit %q, want %q %q", c.id, panel.Targets[0].LegendFormat, panel.FieldConfig.Defaults.Unit, c.legend, c.unit)
		}
		for _, name := range c.names {
			if !strings.Contains(panel.Description, name) {
				t.Errorf("panel %d description does not name %s", c.id, name)
			}
		}
	}
}
