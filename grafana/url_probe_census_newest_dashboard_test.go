package grafana

import (
	"fmt"
	"strings"
	"testing"
)

// Only shard 0's owner refreshes the URL probe census, and shard 0 moves
// between taskworkers from pass to pass. Every taskworker kept pushing the
// last census it computed, so the backlog age, cohort age and census read
// panels, which took the max across taskworkers, read a former owner's census
// 14 minutes old (65000 s oldest due) over the owner's census of a minute ago
// (87 s). The producer now stops publishing a census 3 minutes after computing
// it, and a series it stops pushing still answers queries for the lookback
// window, so the panels read the taskworker whose census, or census attempt,
// is newest while it is under 3 minutes old.
func TestUrlProbeCensusPanelsReadTheNewestCensus(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	expression := func(id int, refId string) string {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil {
			t.Fatalf("missing URL census panel %d", id)
		}
		for _, target := range panel.Targets {
			if target.RefId == refId {
				return strings.ReplaceAll(target.Expr, "$env", "synthetic")
			}
		}
		t.Fatalf("missing target %s of URL census panel %d", refId, id)
		return ""
	}

	type process struct {
		name           string
		observed       float64
		oldestDue      float64
		cohortStarted  float64
		readStates     map[string]float64
		phaseEvents    map[string]float64
		phaseTimestamp map[string]float64
	}
	inputs := func(processes ...process) []map[string]string {
		series := []map[string]string{}
		add := func(p process, metric string, labels string, value float64) {
			series = append(series, map[string]string{
				"series": fmt.Sprintf(`%s{env="synthetic",job="taskworker",service="taskworker",host="synthetic-host-%s",block="g1",instance=%q%s}`, metric, p.name, p.name, labels),
				"values": fmt.Sprintf("%gx60", value),
			})
		}
		for _, p := range processes {
			add(p, "urnetwork_url_probe_fleet_observed_timestamp_seconds", "", p.observed)
			add(p, "urnetwork_url_probe_oldest_due_seconds", "", p.oldestDue)
			add(p, "urnetwork_url_probe_cohort_started_timestamp_seconds", "", p.cohortStarted)
			add(p, "urnetwork_url_probe_fleet_read", `,state="comparison_timestamp_seconds"`, p.observed)
			for state, value := range p.readStates {
				add(p, "urnetwork_url_probe_fleet_read", fmt.Sprintf(`,state=%q`, state), value)
			}
			for phase, value := range p.phaseEvents {
				add(p, "urnetwork_url_probe_fleet_read_phase_events", fmt.Sprintf(`,phase=%q`, phase), value)
			}
			for phase, value := range p.phaseTimestamp {
				add(p, "urnetwork_url_probe_fleet_read_phase_timestamp_seconds", fmt.Sprintf(`,phase=%q`, phase), value)
			}
		}
		return series
	}
	// Evaluated at 3000 s. The owner computed its census 63 s ago.
	owner := process{name: "owner", observed: 2937, oldestDue: 87, cohortStarted: 2000,
		readStates:     map[string]float64{"rows": 3, "query_seconds": 0.5},
		phaseEvents:    map[string]float64{"complete": 1, "error": 0},
		phaseTimestamp: map[string]float64{"complete": 2938, "error": 0}}
	// A former owner's census of 14 minutes ago: far behind, a later cohort
	// start, a slow read that failed once.
	former := process{name: "former", observed: 2160, oldestDue: 65000, cohortStarted: 2500,
		readStates:     map[string]float64{"rows": 900, "query_seconds": 9},
		phaseEvents:    map[string]float64{"complete": 7, "error": 1},
		phaseTimestamp: map[string]float64{"complete": 2169, "error": 2170}}
	// The owner's census once it is over 3 minutes old.
	stale := owner
	stale.observed = 2810

	sample := func(labels string, value float64) map[string]any {
		return map[string]any{"labels": labels, "value": value}
	}
	evaluate := func(name string, processes []process, id int, refId string, samples ...map[string]any) map[string]any {
		if samples == nil {
			samples = []map[string]any{}
		}
		return map[string]any{
			"name":         name,
			"interval":     "1m",
			"input_series": inputs(processes...),
			"promql_expr_test": []map[string]any{{
				"expr":        expression(id, refId),
				"eval_time":   "50m",
				"exp_samples": samples,
			}},
		}
	}
	both := []process{former, owner}
	runDashboardPromqlTests(t, "url-census-newest", []map[string]any{
		evaluate("the backlog age reads the newest census, not a former owner's larger one", both, 84, "A", sample("{}", 87)),
		evaluate("the cohort age reads the newest census, not a former owner's later cohort start", both, 84, "B", sample("{}", 1000)),
		evaluate("the census read reads the newest attempt only", both, 90, "A",
			sample(`{state="comparison_timestamp_seconds"}`, 2937), sample(`{state="query_seconds"}`, 0.5), sample(`{state="rows"}`, 3)),
		evaluate("the phase events read the newest attempt only", both, 90, "B",
			sample(`{phase="complete"}`, 1), sample(`{phase="error"}`, 0)),
		evaluate("the phase ages read the newest attempt only, so a former owner's error is not shown", both, 91, "A",
			sample(`{phase="complete"}`, 62)),
		evaluate("the backlog age reads nothing while no census is under 3 minutes old", []process{former, stale}, 84, "A"),
		evaluate("the census read reads nothing while no attempt is under 3 minutes old", []process{former, stale}, 90, "A"),
	})
}
