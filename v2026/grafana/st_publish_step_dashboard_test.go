// The settlement epoch step panels on the taskworker dashboard
// (controller/st_publish_step_metrics.go): each reads the taskworker whose report
// is newest, and names the alerts that page and warn on what it shows (warp
// grafana/alerting/sn-epoch-steps.yml).
package grafana

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The panel ids on the taskworker dashboard.
const (
	stPublishStepDuePanel      = 136
	stPublishStepOutcomesPanel = 137
)

// Each panel reads only the taskworker's series, and names the alerts on them.
func TestStPublishStepPanelsShape(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""}`
	for _, c := range []struct {
		id      int
		metrics []string
		alerts  []string
	}{
		{stPublishStepDuePanel, []string{"urnetwork_st_publish_step_outstanding_since_timestamp_seconds", "urnetwork_st_publish_step_deadline_timestamp_seconds", "urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds", "urnetwork_st_publish_step_sample_timestamp_seconds"},
			[]string{"SnEpochNothingRecorded", "SnEpochStepLate", "SnEpochDepositDeadlineNear", "SnEpochCommitDeadlineNear", "SnEpochFinalizeDeadlineNear"}},
		{stPublishStepOutcomesPanel, []string{"urnetwork_st_publish_step_outcome_timestamp_seconds", "urnetwork_st_publish_step_sample_timestamp_seconds"},
			[]string{"SnEpochStepFailing", "SnEpochStepMissed", "SnEpochStepSkipped", "SnEpochStepReportStale"}},
	} {
		panel := dashboardPanelById(dashboard, c.id)
		if panel == nil {
			t.Fatalf("panel %d is missing", c.id)
		}
		expressions := ""
		for _, target := range panel.Targets {
			expressions += target.Expr + "\n"
		}
		for _, metric := range c.metrics {
			if !strings.Contains(expressions, metric+selector) {
				t.Errorf("panel %d does not read %s on the taskworker", c.id, metric)
			}
		}
		if strings.Count(expressions, "{") != strings.Count(expressions, selector) {
			t.Errorf("panel %d has a selector other than the taskworker's: %s", c.id, expressions)
		}
		for _, alert := range c.alerts {
			if !strings.Contains(panel.Description, alert) {
				t.Errorf("panel %d does not name the alert %s", c.id, alert)
			}
		}
	}
}

// On synthetic taskworker series at one-minute samples, evaluated at 50
// minutes (3000 s): each panel reads the report of the taskworker that
// reported last, never an older report's steps, and never another service's.
func TestStPublishStepPanelsPromql(t *testing.T) {
	promtool := os.Getenv("URNETWORK_PROMTOOL")
	if promtool == "" {
		var err error
		promtool, err = exec.LookPath("promtool")
		if err != nil {
			t.Fatal("official promtool 3.5.0 is required; run bash ./grafana/promtool.sh from the server root and export its path as URNETWORK_PROMTOOL")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, promtool, "--version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(version), "promtool, version 3.5.0 ") {
		t.Fatal("official promtool 3.5.0 is required")
	}
	dashboard := readTestDashboard(t, "taskworker.json")
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`)
	expression := func(id int, refId string) string {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil {
			t.Fatalf("panel %d is missing", id)
		}
		for _, target := range panel.Targets {
			if target.RefId == refId {
				return variables.Replace(target.Expr)
			}
		}
		t.Fatalf("panel %d has no target %s", id, refId)
		return ""
	}
	gauge := func(name string, service string, instance string, extra string, value float64) map[string]string {
		labels := fmt.Sprintf(`env="synthetic",service=%q,block="g1",host="h1",instance=%q%s`, service, instance, extra)
		return map[string]string{"series": name + "{" + labels + "}", "values": strconv.FormatFloat(value, 'f', -1, 64) + "x60"}
	}
	step := func(epoch int, name string) string {
		return fmt.Sprintf(`,epoch="%d",step=%q`, epoch, name)
	}
	// one taskworker's last report: its sample time, then its series
	report := func(service string, instance string, sample float64, series ...map[string]string) []map[string]string {
		return append([]map[string]string{gauge("urnetwork_st_publish_step_sample_timestamp_seconds", service, instance, "", sample)}, series...)
	}
	join := func(groups ...[]map[string]string) []map[string]string {
		out := []map[string]string{}
		for _, group := range groups {
			out = append(out, group...)
		}
		return out
	}
	none := []map[string]any{}
	type evaluation struct {
		id      int
		refId   string
		samples []map[string]any
	}
	cases := []struct {
		name        string
		series      []map[string]string
		evaluations []evaluation
	}{
		{name: "the newest report's steps, not an older report's", series: join(
			report("taskworker", "older", 1000,
				gauge("urnetwork_st_publish_step_outstanding_since_timestamp_seconds", "taskworker", "older", step(9, "v2commit"), 300),
				gauge("urnetwork_st_publish_step_outcome_timestamp_seconds", "taskworker", "older", step(9, "v2close")+`,outcome="failed"`, 400),
			),
			report("taskworker", "newest", 2900,
				gauge("urnetwork_st_publish_step_outstanding_since_timestamp_seconds", "taskworker", "newest", step(10, "deposit"), 600),
				gauge("urnetwork_st_publish_step_deadline_timestamp_seconds", "taskworker", "newest", step(10, "deposit"), 10000),
				gauge("urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds", "taskworker", "newest", `,epoch="10"`, 600),
				gauge("urnetwork_st_publish_step_outcome_timestamp_seconds", "taskworker", "newest", step(9, "v2commit")+`,outcome="missed"`, 2000),
			),
		), evaluations: []evaluation{
			{stPublishStepDuePanel, "A", []map[string]any{{"labels": `{epoch="10",step="deposit"}`, "value": 2400}}},
			{stPublishStepDuePanel, "B", []map[string]any{{"labels": `{epoch="10",step="deposit"}`, "value": 7000}}},
			{stPublishStepDuePanel, "C", []map[string]any{{"labels": `{epoch="10"}`, "value": 2400}}},
			{stPublishStepOutcomesPanel, "A", []map[string]any{{"labels": `{epoch="9",outcome="missed",step="v2commit"}`, "value": 1000}}},
			{stPublishStepOutcomesPanel, "B", []map[string]any{{"labels": `{}`, "value": 100}}},
		}},
		{name: "the newest report found every step done", series: join(
			report("taskworker", "older", 1000,
				gauge("urnetwork_st_publish_step_outstanding_since_timestamp_seconds", "taskworker", "older", step(10, "deposit"), 600),
			),
			report("taskworker", "newest", 2900),
		), evaluations: []evaluation{
			{stPublishStepDuePanel, "A", none},
			{stPublishStepOutcomesPanel, "A", none},
			{stPublishStepOutcomesPanel, "B", []map[string]any{{"labels": `{}`, "value": 100}}},
		}},
		{name: "another service's series are not read", series: join(
			report("api", "a1", 2990,
				gauge("urnetwork_st_publish_step_outstanding_since_timestamp_seconds", "api", "a1", step(10, "deposit"), 600),
			),
			report("taskworker", "newest", 2000),
		), evaluations: []evaluation{
			{stPublishStepDuePanel, "A", none},
			{stPublishStepOutcomesPanel, "B", []map[string]any{{"labels": `{}`, "value": 1000}}},
		}},
	}
	tests := []map[string]any{}
	for _, c := range cases {
		expressionTests := []map[string]any{}
		for _, e := range c.evaluations {
			expressionTests = append(expressionTests, map[string]any{"expr": expression(e.id, e.refId), "eval_time": "50m", "exp_samples": e.samples})
		}
		tests = append(tests, map[string]any{"name": c.name, "interval": "1m", "input_series": c.series, "promql_expr_test": expressionTests})
	}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "st-epoch-steps.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("epoch step expression evaluation: %v\n%s", err, output)
	}
}
