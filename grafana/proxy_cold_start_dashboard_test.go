package grafana

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The proxy dashboard's panels of the comparison of how hosted devices start
// (server/proxy/cold_start_trial.go).
const (
	proxyColdStartRow            = 270
	proxyColdStartNoBytePanel    = 271
	proxyColdStartFirstBytePanel = 272
	proxyColdStartFirstDialPanel = 273
	proxyColdStartContractsPanel = 274
	proxyColdStartExitsPanel     = 275
	proxyColdStartAnswerPanel    = 276
	proxyColdStartSharesPanel    = 277
	proxyColdStartPercentPanel   = 278
)

// Per second, 8 devices of the hedge open and 4 take a request; 3 of those have
// a first byte, each between 1 and 2 s after it, and 1 of 4 first dials times
// out. Of 4 first SYNs 1 stays without an answer. The devices are given 16
// contracts, try 16 exits, add 2 and are refused 1; 4 are open and hold 6
// exits. Of two processes one draws 20 percent and one none.
func TestProxyColdStartPanelsEvaluate(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	dashboard := readTestDashboard(t, "proxy.json")
	if row := dashboardPanelById(dashboard, proxyColdStartRow); row == nil || row.Type != "row" {
		t.Fatalf("row %d is missing", proxyColdStartRow)
	}
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`)
	expression := func(id int, target int) string {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil || len(panel.Targets) <= target {
			t.Fatalf("panel %d has no query %d", id, target)
		}
		return variables.Replace(panel.Targets[target].Expr)
	}

	inputs := []map[string]string{}
	add := func(metric string, labels string, values func(factor int) string) {
		// another environment's series are in no panel
		for env, factor := range map[string]int{"synthetic": 1, "other": 10} {
			inputs = append(inputs, map[string]string{
				"series": fmt.Sprintf(`urnetwork_proxy_cold_start_%s{env=%q,service="proxy",block="g1",host="h1"%s}`, metric, env, labels),
				"values": values(factor),
			})
		}
	}
	perSecond := func(metric string, labels string, count int) {
		add(metric, `,instance="a",first_exit="hedge"`+labels, func(factor int) string {
			return fmt.Sprintf("0+%dx130", 60*factor*count)
		})
	}
	gauge := func(metric string, labels string, value int) {
		add(metric, labels, func(factor int) string {
			return fmt.Sprintf("%dx130", factor*value)
		})
	}
	const device = `,open="cold",payers="others"`
	perSecond("devices_total", device, 8)
	perSecond("requested_total", device, 4)
	for le, count := range map[string]int{"1": 0, "2": 3, "15": 3, "+Inf": 3} {
		perSecond("first_byte_seconds_bucket", device+fmt.Sprintf(`,le=%q`, le), count)
	}
	perSecond("first_dial_total", device+`,outcome="ok"`, 3)
	perSecond("first_dial_total", device+`,outcome="timeout"`, 1)
	perSecond("contracts_total", `,payers="others"`, 16)
	perSecond("device_windows_total", "", 8)
	perSecond("connecting_total", "", 4)
	perSecond("unanswered_total", "", 1)
	perSecond("hedge_exits_total", "", 2)
	perSecond("hedges_refused_total", "", 1)
	perSecond("candidates_total", "", 16)
	for le, count := range map[string]int{"1": 0, "2": 1, "+Inf": 1} {
		perSecond("answer_seconds_bucket", fmt.Sprintf(`,exit="added",le=%q`, le), count)
	}
	gauge("held_exits", `,instance="a",first_exit="hedge"`, 6)
	gauge("devices_live", `,instance="a",first_exit="hedge"`, 4)
	gauge("trial_percent", `,instance="a"`, 20)
	gauge("trial_percent", `,instance="b"`, 0)

	evaluations := []map[string]any{}
	for _, want := range []struct {
		panel  int
		target int
		labels string
		value  float64
	}{
		{proxyColdStartNoBytePanel, 0, `{first_exit="hedge"}`, 25},
		{proxyColdStartFirstBytePanel, 0, `{first_exit="hedge", open="cold"}`, 1.9},
		{proxyColdStartFirstDialPanel, 0, `{first_exit="hedge"}`, 25},
		{proxyColdStartContractsPanel, 0, `{first_exit="hedge"}`, 2},
		{proxyColdStartExitsPanel, 0, `{first_exit="hedge"}`, 1.5},
		{proxyColdStartExitsPanel, 1, `{first_exit="hedge"}`, 2},
		{proxyColdStartAnswerPanel, 0, `{exit="added", first_exit="hedge"}`, 1.9},
		{proxyColdStartSharesPanel, 0, `{first_exit="hedge"}`, 0.25},
		{proxyColdStartSharesPanel, 1, `{first_exit="hedge"}`, 0.25},
		{proxyColdStartSharesPanel, 2, `{first_exit="hedge"}`, 0.125},
		{proxyColdStartPercentPanel, 0, `{}`, 0},
		{proxyColdStartPercentPanel, 1, `{}`, 20},
	} {
		evaluations = append(evaluations, map[string]any{
			"expr":        fmt.Sprintf("round(%s, 0.001)", expression(want.panel, want.target)),
			"eval_time":   "120m",
			"exp_samples": []map[string]any{{"labels": want.labels, "value": want.value}},
		})
	}
	// Json is also valid yaml; its quoting preserves the exact query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": []map[string]any{
		{"interval": "1m", "input_series": inputs, "promql_expr_test": evaluations},
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "proxy-cold-start.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("cold start queries: %v\n%s", err, output)
	}
}
