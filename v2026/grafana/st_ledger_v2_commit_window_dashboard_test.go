// The settlement v2 commit window panels on the taskworker dashboard
// (controller/st_ledger_v2_epoch_metrics.go): the open window with no root and
// the usage precompute's lag read the newest taskworker's values, and the
// timeouts and missed windows count every taskworker's.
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
	stLedgerV2CommitWindowPanel  = 161
	stLedgerV2StepTimeoutsPanel  = 162
	stLedgerV2PrecomputeLagPanel = 163
	stLedgerV2RecoveryRowsPanel  = 164
	stArchiveReadsPanel          = 165
	stLedgerV2PayoutHoldPanel    = 202
)

// Each panel reads only the taskworker's series, and documents the alert that
// pages on it.
func TestStLedgerV2CommitWindowPanelsShape(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""}`
	for _, c := range []struct {
		id      int
		metrics []string
		alerts  []string
	}{
		{stLedgerV2CommitWindowPanel, []string{"urnetwork_st_ledger_v2_commit_window_open_timestamp_seconds", "urnetwork_st_ledger_v2_commit_window_close_timestamp_seconds", "urnetwork_st_ledger_v2_commit_window_sample_timestamp_seconds"}, []string{"StLedgerV2CommitWindowAtRisk"}},
		{stLedgerV2StepTimeoutsPanel, []string{"urnetwork_st_ledger_v2_step_timeouts_total", "urnetwork_st_ledger_v2_missed_commit_windows_total"}, []string{"StLedgerV2EpochStepTimedOut", "StLedgerV2CommitWindowMissed"}},
		{stLedgerV2PrecomputeLagPanel, []string{"urnetwork_st_ledger_v2_usage_checkpoint_lag_seconds", "urnetwork_st_ledger_v2_usage_checkpoint_sample_timestamp_seconds", "urnetwork_st_ledger_v2_usage_precompute_pauses_total", "urnetwork_st_ledger_v2_usage_checkpoint_problems_total", "urnetwork_st_ledger_v2_usage_checkpoint_problem_timestamp_seconds"},
			[]string{"StLedgerV2UsagePrecomputeBehind", "StLedgerV2UsageReadFromStart", "StLedgerV2UsageCheckpointStoreUnreadable"}},
		{stLedgerV2RecoveryRowsPanel, []string{"urnetwork_st_ledger_v2_recovery_rows_recorded_timestamp_seconds", "urnetwork_st_ledger_v2_recovery_rows_failures_total"}, nil},
		{stArchiveReadsPanel, []string{"urnetwork_st_archive_reads_total"}, nil},
		{stLedgerV2PayoutHoldPanel, []string{"urnetwork_st_ledger_v2_payout_hold_network_epochs", "urnetwork_st_ledger_v2_payout_hold_refused", "urnetwork_st_ledger_v2_payout_hold_rows_total"}, nil},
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
// minutes (3000 s): the window panel reads the taskworker whose sync turn ran
// last, nothing once that turn found no window open with no root, and never
// an older turn's open window; the precompute panel reads each epoch state's
// newest precompute; the counts sum every taskworker's increase.
func TestStLedgerV2CommitWindowPanelsPromql(t *testing.T) {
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
	labels := func(service string, instance string, extra string) string {
		return fmt.Sprintf(`env="synthetic",service=%q,block="g1",host="h1",instance=%q%s`, service, instance, extra)
	}
	gauge := func(name string, service string, instance string, extra string, value float64) map[string]string {
		return map[string]string{"series": name + "{" + labels(service, instance, extra) + "}", "values": strconv.FormatFloat(value, 'f', -1, 64) + "x60"}
	}
	// a counter of one process: 0, then one more from minute step on
	counter := func(name string, service string, instance string, extra string, step int) map[string]string {
		values := "0x60"
		if 0 <= step {
			values = fmt.Sprintf("0x%d 1x%d", step, 60-step)
		}
		return map[string]string{"series": name + "{" + labels(service, instance, extra) + "}", "values": values}
	}
	// one taskworker's commit window gauges as its last sync turn left them
	window := func(instance string, sample float64, opened float64, closes float64) []map[string]string {
		return []map[string]string{
			gauge("urnetwork_st_ledger_v2_commit_window_open_timestamp_seconds", "taskworker", instance, "", opened),
			gauge("urnetwork_st_ledger_v2_commit_window_close_timestamp_seconds", "taskworker", instance, "", closes),
			gauge("urnetwork_st_ledger_v2_commit_window_sample_timestamp_seconds", "taskworker", instance, "", sample),
		}
	}
	precompute := func(instance string, state string, sample float64, lag float64) []map[string]string {
		extra := fmt.Sprintf(`,epoch_state=%q`, state)
		return []map[string]string{
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_lag_seconds", "taskworker", instance, extra, lag),
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_sample_timestamp_seconds", "taskworker", instance, extra, sample),
		}
	}
	value := func(v float64) []map[string]any { return []map[string]any{{"labels": "{}", "value": v}} }
	none := []map[string]any{}
	type evaluation struct {
		id      int
		refId   string
		wrap    string
		samples []map[string]any
	}
	join := func(groups ...[]map[string]string) []map[string]string {
		out := []map[string]string{}
		for _, group := range groups {
			out = append(out, group...)
		}
		return out
	}
	cases := []struct {
		name        string
		series      []map[string]string
		evaluations []evaluation
	}{
		{name: "the newest turn has a window open 20 minutes with no root", series: join(
			window("older", 1000, 0, 0),
			window("newest", 2900, 1800, 1800+14400),
		), evaluations: []evaluation{
			{stLedgerV2CommitWindowPanel, "A", "", value(3000 - 1800)},
			{stLedgerV2CommitWindowPanel, "B", "", value(1800 + 14400 - 3000)},
		}},
		{name: "an older turn's open window is not read once the newest found none", series: join(
			window("older", 1000, 900, 900+14400),
			window("newest", 2900, 0, 0),
		), evaluations: []evaluation{
			{stLedgerV2CommitWindowPanel, "A", "", none},
			{stLedgerV2CommitWindowPanel, "B", "", none},
		}},
		{name: "another service's gauges are not read", series: join(
			[]map[string]string{
				gauge("urnetwork_st_ledger_v2_commit_window_open_timestamp_seconds", "api", "a1", "", 1800),
				gauge("urnetwork_st_ledger_v2_commit_window_sample_timestamp_seconds", "api", "a1", "", 2990),
			},
			window("newest", 2900, 0, 0),
		), evaluations: []evaluation{
			{stLedgerV2CommitWindowPanel, "A", "", none},
		}},
		{name: "each epoch state's newest precompute", series: join(
			precompute("older", "running", 1000, 50000),
			precompute("newest", "running", 2800, 7200),
			precompute("older", "ended", 2700, 3600),
		), evaluations: []evaluation{
			{stLedgerV2PrecomputeLagPanel, "A", "", []map[string]any{{"labels": `{epoch_state="ended"}`, "value": 3600}, {"labels": `{epoch_state="running"}`, "value": 7200}}},
			{stLedgerV2PrecomputeLagPanel, "B", "", []map[string]any{{"labels": `{epoch_state="ended"}`, "value": 300}, {"labels": `{epoch_state="running"}`, "value": 200}}},
		}},
		{name: "timeouts and missed windows of every taskworker", series: []map[string]string{
			counter("urnetwork_st_ledger_v2_step_timeouts_total", "taskworker", "t1", `,kind="epoch"`, 30),
			counter("urnetwork_st_ledger_v2_step_timeouts_total", "taskworker", "t2", `,kind="epoch"`, -1),
			counter("urnetwork_st_ledger_v2_step_timeouts_total", "taskworker", "t1", `,kind="finalize"`, -1),
			counter("urnetwork_st_ledger_v2_missed_commit_windows_total", "taskworker", "t2", "", 40),
		}, evaluations: []evaluation{
			{stLedgerV2StepTimeoutsPanel, "A", "(%s) > bool 0", []map[string]any{{"labels": `{kind="epoch"}`, "value": 1}, {"labels": `{kind="finalize"}`, "value": 0}}},
			{stLedgerV2StepTimeoutsPanel, "B", "(%s) > bool 0", value(1)},
		}},
		{name: "checkpoint problems of every taskworker by kind", series: []map[string]string{
			counter("urnetwork_st_ledger_v2_usage_checkpoint_problems_total", "taskworker", "t1", `,problem="missing"`, 30),
			counter("urnetwork_st_ledger_v2_usage_checkpoint_problems_total", "taskworker", "t2", `,problem="missing"`, -1),
			counter("urnetwork_st_ledger_v2_usage_checkpoint_problems_total", "taskworker", "t1", `,problem="store_unreadable"`, -1),
			counter("urnetwork_st_ledger_v2_usage_checkpoint_problems_total", "api", "a1", `,problem="store_unreadable"`, 30),
		}, evaluations: []evaluation{
			{stLedgerV2PrecomputeLagPanel, "D", "(%s) > bool 0", []map[string]any{{"labels": `{problem="missing"}`, "value": 1}, {"labels": `{problem="store_unreadable"}`, "value": 0}}},
		}},
		{name: "how long ago each checkpoint problem was last counted", series: []map[string]string{
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_problem_timestamp_seconds", "taskworker", "t1", `,problem="refused"`, 1000),
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_problem_timestamp_seconds", "taskworker", "t2", `,problem="refused"`, 2800),
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_problem_timestamp_seconds", "taskworker", "t1", `,problem="missing"`, 0),
			gauge("urnetwork_st_ledger_v2_usage_checkpoint_problem_timestamp_seconds", "api", "a1", `,problem="missing"`, 2900),
		}, evaluations: []evaluation{
			{stLedgerV2PrecomputeLagPanel, "E", "", []map[string]any{{"labels": `{problem="refused"}`, "value": 200}}},
		}},
	}
	tests := []map[string]any{}
	for _, c := range cases {
		expressionTests := []map[string]any{}
		for _, e := range c.evaluations {
			expr := expression(e.id, e.refId)
			if e.wrap != "" {
				expr = fmt.Sprintf(e.wrap, expr)
			}
			expressionTests = append(expressionTests, map[string]any{"expr": expr, "eval_time": "50m", "exp_samples": e.samples})
		}
		tests = append(tests, map[string]any{"name": c.name, "interval": "1m", "input_series": c.series, "promql_expr_test": expressionTests})
	}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "st-ledger-v2-commit-window.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("commit window expression evaluation: %v\n%s", err, output)
	}
}
