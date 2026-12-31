package grafana

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The taskworker dashboard's count of plans paid for twice that wait for
// support (controller/payment_paid_twice.go; owner decision 1601), beside the
// won disputes. The hourly payment reconciliation runs on any taskworker and
// each keeps the count of its own last run, so the panel reads the newest run's
// alone: a plan that support decided on since leaves the panel at the next run,
// whatever an older worker still exports. A worker that never ran it exports 0
// for both, which is no count.
func TestTaskworkerDashboardShowsPlansPaidForTwiceOfTheNewestRun(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the taskworker dashboard must remain authenticated")
	}
	panel := dashboardPanelById(dashboard, 247)
	disputes := dashboardPanelById(dashboard, 201)
	if panel == nil || disputes == nil || panel.Type != "timeseries" || panel.FieldConfig.Defaults.Unit != "short" || len(panel.Targets) != 1 {
		t.Fatal("the taskworker dashboard has no panel of the plans paid for twice")
	}
	if panel.GridPos.Y != disputes.GridPos.Y || disputes.GridPos.X+disputes.GridPos.W != panel.GridPos.X {
		t.Errorf("the plans paid for twice must stand beside the won disputes: %+v %+v", panel.GridPos, disputes.GridPos)
	}
	for _, want := range []string{"Compute and Team plans", "newest run", "bringyourctl payments paid-twice", "gives its money back alone", "No data from a restart"} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the panel does not explain %q", want)
		}
	}
	expression := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`).Replace(panel.Targets[0].Expr)

	inputs := []map[string]string{}
	add := func(env string, instance string, waiting string, run string) {
		for metric, values := range map[string]string{
			"urnetwork_payment_reconcile_paid_twice_waiting":    waiting,
			"urnetwork_payment_reconcile_run_timestamp_seconds": run,
		} {
			inputs = append(inputs, map[string]string{
				"series": fmt.Sprintf(`%s{env=%q,service="taskworker",block="b1",host="synthetic-host",instance=%q}`, metric, env, instance),
				"values": values,
			})
		}
	}
	add("synthetic", "never", "0x120", "0x120")
	// ran at 10m and counted 3
	add("synthetic", "older", "0x9 3x110", "0x9 600x110")
	// ran at 70m, after support had decided on two
	add("synthetic", "newer", "0x69 1x50", "0x69 4200x50")
	add("other", "elsewhere", "9x120", "7200x120")
	at := func(evalTime string, samples ...map[string]any) map[string]any {
		return map[string]any{"expr": expression, "eval_time": evalTime, "exp_samples": append([]map[string]any{}, samples...)}
	}
	runDashboardPromqlTests(t, "paid-twice", []map[string]any{{
		"interval":     "1m",
		"input_series": inputs,
		"promql_expr_test": []map[string]any{
			at("5m"),
			at("60m", map[string]any{"labels": "{}", "value": 3}),
			at("90m", map[string]any{"labels": "{}", "value": 1}),
		},
	}})
}
