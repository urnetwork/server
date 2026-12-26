package grafana

import (
	"strings"
	"testing"
)

// The full test's row: how many providers were tested in the last 8 hours, the
// schedule's stage and times, why it stopped, the oldest test, and the day's
// downloads. Every taskworker reports the one published status, so each panel
// takes the largest copy, never the sum.
func TestEgressProbeDashboardChartsTheFullTest(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	for _, c := range []struct {
		title  string
		metric string
		by     string
		unit   string
	}{
		{"tested within 8 hours", "target_age_share", "", "percentunit"},
		{"stage", "stage", " by (stage)", "short"},
		{"stopped because of", "stop", " by (reason)", "short"},
		{"oldest full test", "oldest_age_seconds", "", "s"},
		{"providers by their last full test", "providers", " by (tested)", "short"},
		{"full test downloads of the day", "day", " by (kind)", "short"},
		{"stage since", "stage_start_timestamp_seconds", "", "dateTimeAsIso"},
		{"schedule last advanced", "updated_timestamp_seconds", "", "dateTimeAsIso"},
	} {
		found := 0
		for _, panel := range dashboard.Panels {
			if panel.Title != c.title {
				continue
			}
			found += 1
			want := "max" + c.by + ` (last_over_time(urnetwork_stats_provider_full_test_` + c.metric + `{env="$env",job="taskworker"}[5m]))`
			if len(panel.Targets) != 1 || !strings.HasPrefix(panel.Targets[0].Expr, want) {
				t.Errorf("%q does not read %s", c.title, want)
			}
			if panel.FieldConfig.Defaults.Unit != c.unit {
				t.Errorf("%q renders %s, want %s", c.title, panel.FieldConfig.Defaults.Unit, c.unit)
			}
		}
		if found != 1 {
			t.Errorf("%d panels are titled %q, want 1", found, c.title)
		}
	}
}
