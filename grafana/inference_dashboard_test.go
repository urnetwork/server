// Check the internal inference dashboard against DESIGN-COMPUTE §44.10.
package grafana

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The five counters and the provider aggregation are DESIGN-COMPUTE §44.9–10's
// disclosure boundary. Only the monitor can count distinct networks.
func TestInferenceDashboard(t *testing.T) {
	dashboard := readTestDashboard(t, "inference.json")
	if dashboard.Uid != "urnetwork-inference" || dashboard.Title != "urnetwork / inference" ||
		slices.Contains(dashboard.Tags, PublicTag) || !slices.Equal(dashboard.Tags, []string{"urnetwork", "compute", "inference"}) {
		t.Fatalf("unexpected inference dashboard %q %q %v", dashboard.Uid, dashboard.Title, dashboard.Tags)
	}
	doc, err := dashboardsFs.ReadFile("dashboards/inference.json")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		SchemaVersion     int
		Refresh, Timezone string
		Panels            []struct{ Datasource struct{ Type, Uid string } }
	}
	if err := json.Unmarshal(doc, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != 39 || meta.Refresh != "1m" || meta.Timezone != "utc" || len(dashboard.Templating.List) != 1 {
		t.Fatal("expected schema 39, one environment selector and a one-minute UTC dashboard")
	}
	variable, ok := dashboard.Templating.List[0].(map[string]any)
	if !ok || variable["name"] != "env" || variable["query"] != "label_values(urnetwork_compute_direct_settled_total, env)" {
		t.Errorf("unexpected environment selector %v", variable)
	}
	rows := []string{}
	count := 0
	for i, panel := range dashboard.Panels {
		if panel.Type == "row" {
			rows = append(rows, panel.Title)
			if len(panel.Targets) != 0 {
				t.Errorf("row %q reads a metric", panel.Title)
			}
			continue
		}
		count++
		source := meta.Panels[i].Datasource
		if panel.Id != count || source.Type != "prometheus" || source.Uid != "warp-mimir" {
			t.Errorf("panel %d has wrong order or datasource", panel.Id)
		}
	}
	if count != 9 || !slices.Equal(rows, []string{"Overruns", "By provider", "By model", "Mismatches and answers"}) {
		t.Fatalf("%d panels and rows %v", count, rows)
	}
	// a call settles in the broker or in taskworker's compute_direct_settle, and api takes a question's answers
	first := func(name string) string {
		series := "urnetwork_compute_direct_" + name + "_total{env=\"$env\",service=~\"api|compute|taskworker\",instance!=\"\"}"
		return fmt.Sprintf("(increase(%[1]s[1h]) and %[1]s offset 1h) or %[1]s", series)
	}
	overruns := first("overruns")
	past := first("overrun_nano_usd")
	expected := []struct{ kind, unit, legend, expression string }{
		{kind: "stat", unit: "short", legend: "", expression: "sum(" + overruns + ")"},
		{kind: "stat", unit: "currencyUSD", legend: "", expression: "sum(" + past + ") / 1e9"},
		{kind: "stat", unit: "percentunit", legend: "", expression: "sum(" + overruns + ") / sum(" + first("settled") + ")"},
		{kind: "timeseries", unit: "short", legend: "{{provider}}", expression: "sum by (provider) (" + overruns + ")"},
		{kind: "timeseries", unit: "currencyUSD", legend: "{{provider}}", expression: "sum by (provider) (" + past + ") / 1e9"},
		{kind: "timeseries", unit: "short", legend: "{{provider}} {{model}}", expression: "sum by (provider, model) (" + overruns + ")"},
		{kind: "timeseries", unit: "currencyUSD", legend: "{{provider}} {{model}}", expression: "sum by (provider, model) (" + past + ") / 1e9"},
		{kind: "timeseries", unit: "short", legend: "{{provider}}", expression: "sum by (provider) (" + first("mismatches") + ")"},
		{kind: "timeseries", unit: "short", legend: "{{provider}} {{answer}}", expression: "sum by (provider, answer) (" + first("overrun_answers") + ")"},
	}
	private := regexp.MustCompile("(?i)network_id|client_id|user_id|account|sidecar|agent|member|request|charge_id|email|address")
	metric := regexp.MustCompile("urnetwork_[a-z0-9_]+")
	seen := map[string]bool{}
	for i, want := range expected {
		panel := dashboardPanelById(dashboard, i+1)
		if panel == nil || len(panel.Targets) != 1 {
			t.Fatalf("missing single query for panel %d", i+1)
		}
		target := panel.Targets[0]
		defaults := panel.FieldConfig.Defaults
		if panel.Type != want.kind || defaults.Unit != want.unit || target.LegendFormat != want.legend || target.Instant != (want.kind == "stat") || target.Expr != want.expression {
			t.Errorf("panel %d has %q %q %+v", panel.Id, panel.Type, defaults.Unit, target)
		}
		if panel.Description == "" || private.MatchString(panel.Description+" "+target.Expr) {
			t.Errorf("panel %d missing description or outside disclosure boundary", panel.Id)
		}
		for _, name := range metric.FindAllString(target.Expr, -1) {
			seen[name] = true
		}
		if panel.Id == 4 || panel.Id == 5 {
			value, color, label := 1.0, "orange", "1 marks WARN"
			if panel.Id == 5 {
				value, color, label = 50, "red", "$50"
			}
			steps := defaults.Thresholds.Steps
			if len(steps) != 2 || steps[1].Color != color || steps[1].Value == nil || *steps[1].Value != value || defaults.Custom.ThresholdsStyle.Mode != "line" {
				t.Errorf("panel %d lacks the %s threshold at %v", panel.Id, color, value)
			}
			for _, term := range []string{label, "SIGNALS.md §2.33", "3 or more networks", "Only the monitor"} {
				if !strings.Contains(panel.Description, term) {
					t.Errorf("panel %d missing %q", panel.Id, term)
				}
			}
		}
	}
	if len(seen) != 5 {
		t.Errorf("unexpected inference metric set %v", seen)
	}
	for _, name := range []string{"settled", "mismatches", "overruns", "overrun_nano_usd", "overrun_answers"} {
		if !seen["urnetwork_compute_direct_"+name+"_total"] {
			t.Errorf("missing %s", name)
		}
	}
}

// The new instance starts at two within the window. The old instance started
// at zero, then added one. Both must contribute to the same provider, though
// one is the broker and the other taskworker.
func TestInferenceDashboardFirstCount(t *testing.T) {
	tool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "inference.json"), 4)
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("missing provider overruns panel")
	}
	expr := strings.ReplaceAll(panel.Targets[0].Expr, "$env", "synthetic")
	fixture := fmt.Sprintf(`evaluation_interval: 1m
tests:
  - interval: 1m
    input_series:
      - series: 'urnetwork_compute_direct_overruns_total{env="synthetic",service="compute",instance="old",provider="saygm",model="other"}'
        values: '0x99 1x30'
      - series: 'urnetwork_compute_direct_overruns_total{env="synthetic",service="taskworker",instance="new",provider="saygm",model="other"}'
        values: '_x99 2x30'
    promql_expr_test:
      - expr: '%s'
        eval_time: 120m
        exp_samples:
          - labels: '{provider="saygm"}'
            value: 3
`, expr)
	path := filepath.Join(t.TempDir(), "inference.yml")
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, tool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("inference query evaluation failed %v\n%s", err, output)
	}
}
