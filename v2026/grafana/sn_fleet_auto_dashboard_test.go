package grafana

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The two passes of the one-tap Top 200 claim, and the gauges each sets.
var snFleetAutoLastPassGauges = map[string][]string{
	"urnetwork_sn_fleet_auto_relay_last_pass_timestamp_seconds": {
		"urnetwork_sn_fleet_auto_relay_balance_tao",
		"urnetwork_sn_fleet_auto_relay_min_balance_tao",
		"urnetwork_sn_fleet_auto_relay_payment_tao",
		"urnetwork_sn_fleet_auto_relay_waiting",
		"urnetwork_sn_fleet_auto_relay_open",
		"urnetwork_sn_fleet_auto_relay_oldest_waiting_seconds",
	},
	"urnetwork_sn_fleet_auto_step_last_pass_timestamp_seconds": {
		"urnetwork_sn_fleet_auto_authorized_networks",
		"urnetwork_sn_fleet_auto_networks_without_device",
	},
}

// What the claim's alerts read is on the dashboard someone opens then: the keys, the
// transactions, the passes, the top-ups and the networks whose spot is empty. A worker
// keeps the gauges of its last pass, so each is read from the worker with the newest pass:
// an older one would show a key's balance from before it ran dry.
func TestSnFleetAutoPanelsShowWhatTheAlertsRead(t *testing.T) {
	dashboard := readTestDashboard(t, "sn-board-chain.json")
	metricPattern := regexp.MustCompile(`urnetwork_sn_fleet_auto_[a-z_]+`)
	read := map[string]bool{}
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, metric := range metricPattern.FindAllString(target.Expr, -1) {
				read[metric] = true
			}
			for lastPass, gauges := range snFleetAutoLastPassGauges {
				newest := fmt.Sprintf(`%s{env="$env",service="taskworker",instance!=""} == scalar(max(%s{env="$env",service="taskworker",instance!=""}))`, lastPass, lastPass)
				for _, gauge := range gauges {
					if strings.Contains(target.Expr, gauge+"{") && !strings.Contains(target.Expr, newest) {
						t.Errorf("panel %d target %s reads %s of every worker: %s", panel.Id, target.RefId, gauge, target.Expr)
					}
				}
			}
		}
	}
	for _, metric := range []string{
		"urnetwork_sn_fleet_auto_open",
		"urnetwork_sn_fleet_auto_relay_over_limit_total",
		"urnetwork_sn_fleet_auto_relay_settled_total",
		"urnetwork_sn_fleet_auto_top_up_requests_total",
		"urnetwork_sn_fleet_auto_step_errors_total",
		"urnetwork_sn_fleet_auto_hotkey_read_errors_total",
	} {
		if !read[metric] {
			t.Errorf("no panel reads %s", metric)
		}
	}
	for lastPass, gauges := range snFleetAutoLastPassGauges {
		for _, metric := range append([]string{lastPass}, gauges...) {
			if !read[metric] {
				t.Errorf("no panel reads %s", metric)
			}
		}
	}
}

// The payments left panel, evaluated by promtool while the newest pass moves to a second
// worker: what each key holds over the minimum, in payments of its own kind, never under 0.
func TestSnFleetAutoPaymentsLeftCountsWhatIsOverTheMinimum(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "sn-board-chain.json"), 38)
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("the payments left panel is missing")
	}
	series := func(worker string, metric string, extra string) string {
		return fmt.Sprintf(`urnetwork_sn_fleet_auto_%s{env="synthetic",service="taskworker",block="b1",host="host-%s",instance=%q%s}`, metric, worker, worker, extra)
	}
	inputs := []map[string]string{
		// w1 passes for ten minutes and keeps its last pass; w2 passes from then on
		{"series": series("w1", "relay_last_pass_timestamp_seconds", ""), "values": "60+60x9 600x10"},
		{"series": series("w2", "relay_last_pass_timestamp_seconds", ""), "values": "0x9 660+60x9"},
	}
	for _, worker := range []string{"w1", "w2"} {
		inputs = append(inputs,
			map[string]string{"series": series(worker, "relay_min_balance_tao", ""), "values": "0.25x19"},
			map[string]string{"series": series(worker, "relay_payment_tao", `,key="binding"`), "values": "0.125x19"},
			map[string]string{"series": series(worker, "relay_payment_tao", `,key="top_up"`), "values": "0.25x19"},
		)
	}
	inputs = append(inputs,
		map[string]string{"series": series("w1", "relay_balance_tao", `,key="binding"`), "values": "1.25x19"},
		map[string]string{"series": series("w1", "relay_balance_tao", `,key="top_up"`), "values": "1.25x19"},
		map[string]string{"series": series("w2", "relay_balance_tao", `,key="binding"`), "values": "0.125x19"},
		map[string]string{"series": series("w2", "relay_balance_tao", `,key="top_up"`), "values": "0.75x19"},
	)
	expression := strings.ReplaceAll(panel.Targets[0].Expr, `"$env"`, `"synthetic"`)
	expected := func(evalTime string, binding float64, topUp float64) map[string]any {
		return map[string]any{"expr": expression, "eval_time": evalTime, "exp_samples": []map[string]any{
			{"labels": `{key="binding"}`, "value": binding},
			{"labels": `{key="top_up"}`, "value": topUp},
		}}
	}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": []map[string]any{{
		"interval":         "1m",
		"input_series":     inputs,
		"promql_expr_test": []map[string]any{expected("5m", 8, 4), expected("15m", 0, 2)},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sn-fleet-auto.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("payments left: %v\n%s", err, output)
	}
}
