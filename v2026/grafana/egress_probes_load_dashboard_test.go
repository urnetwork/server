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
	"time"
)

// Runs promtool unit tests over synthetic series and fails with its output.
func runDashboardPromqlTests(t *testing.T, name string, tests []map[string]any) {
	t.Helper()
	promtool, ctx := proxyTestPromtool(t)
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name+".yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("%s expression evaluation: %v\n%s", name, err, output)
	}
}

// The URL quota panels read the census of the one taskworker that owns shard
// 0. Every taskworker pushes its series under job and service both. The
// panels compared the census time with the process start through a one-to-one
// on() match, whose result keeps only the on() labels, and joined that to the
// census with a plain and: the service label then matched nothing, and all
// seven panels read no data on Main from 2026-10-13. A second process with its
// own census and no shard-0 heartbeat must not be read.
func TestUrlQuotaPanelsReadTheOwnersPushedCensus(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	expression := func(id int) string {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil || len(panel.Targets) != 1 {
			t.Fatalf("missing URL quota panel %d", id)
		}
		return strings.ReplaceAll(panel.Targets[0].Expr, "$env", "synthetic")
	}

	inputs := []map[string]string{}
	add := func(process string, metric string, labels string, value float64) {
		host, block := "synthetic-host-a", "g1"
		if process == "replica" {
			host, block = "synthetic-host-b", "g2"
		}
		inputs = append(inputs, map[string]string{
			"series": fmt.Sprintf(`%s{env="synthetic",job="taskworker",service="taskworker",host=%q,block=%q,instance=%q%s}`, metric, host, block, process, labels),
			"values": fmt.Sprintf("%gx20", value),
		})
	}
	census := func(process string, heartbeat float64, fleet map[string]float64, cohorts map[string][3]float64) {
		add(process, "process_start_time_seconds", "", 100)
		add(process, "urnetwork_url_probe_capability", "", 2)
		add(process, "urnetwork_url_probe_configured_shards", "", 8)
		add(process, "urnetwork_url_probe_shard_observed_timestamp_seconds", `,shard="0"`, heartbeat)
		add(process, "urnetwork_url_probe_fleet_observed_timestamp_seconds", "", 1190)
		add(process, "urnetwork_url_probe_admission_cohort_contract", "", 1)
		for state, value := range fleet {
			add(process, "urnetwork_url_probe_fleet", fmt.Sprintf(`,state=%q`, state), value)
		}
		for cohort, values := range cohorts {
			for i, state := range []string{"eligible", "quota_complete", "runs_needed"} {
				add(process, "urnetwork_url_probe_admission_cohort", fmt.Sprintf(`,cohort=%q,state=%q`, cohort, state), values[i])
			}
		}
	}
	// the shard-0 owner: 8 of 10 at quota, 3 of 4 mature, two TLS exceptions
	census("owner", 1190, map[string]float64{
		"eligible": 10, "due": 1, "complete": 8, "quota_complete": 8, "secure_complete": 8, "overdue": 0,
		"runs_needed": 2, "successes_needed": 2, "security_pending": 2, "security_unknown_targets": 0,
		"warming": 3, "uninitialized": 0,
	}, map[string][3]float64{"mature": {4, 3, 1}, "warming": {3, 2, 1}, "age_unknown": {3, 3, 0}})
	// a process that never ran shard 0, with a census of its own
	census("replica", 0, map[string]float64{
		"eligible": 50, "due": 40, "complete": 1, "quota_complete": 1, "secure_complete": 1, "overdue": 40,
		"runs_needed": 49, "successes_needed": 49, "security_pending": 9, "security_unknown_targets": 0,
		"warming": 0, "uninitialized": 0,
	}, map[string][3]float64{"mature": {50, 1, 49}, "warming": {0, 0, 0}, "age_unknown": {0, 0, 0}})

	evaluate := func(name string, id int, value float64) map[string]any {
		return map[string]any{
			"name":         name,
			"interval":     "1m",
			"input_series": inputs,
			"promql_expr_test": []map[string]any{{
				"expr":        expression(id),
				"eval_time":   "20m",
				"exp_samples": []map[string]any{{"labels": "{}", "value": value}},
			}},
		}
	}
	runDashboardPromqlTests(t, "url-quota", []map[string]any{
		evaluate("all-current providers at quota read the owner's census", 77, 0.8),
		evaluate("known mature providers at quota read the owner's cohort", 74, 0.75),
		evaluate("URL TLS exceptions read the owner's census", 79, 2),
	})
}

// Each step's failed loads are a share of every scored load. The by-step sum
// carries step and the total carries no label, so they divide only with
// on() group_left; without it the panel matched nothing and read no data.
func TestUrlFailedLoadShareDividesEachStepByTheTotal(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	var panel *testPanel
	for i := range dashboard.Panels {
		if dashboard.Panels[i].Title == "URL loads failed by step, share of loads (1h)" {
			panel = &dashboard.Panels[i]
		}
	}
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("missing the URL failed-load share panel")
	}
	const labels = `env="synthetic",job="taskworker",service="taskworker",host="synthetic-host",block="g1",instance="a"`
	inputs := []map[string]string{
		{"series": `urnetwork_url_probe_failure_steps_total{` + labels + `,step="dns"}`, "values": "0+1x80"},
		{"series": `urnetwork_url_probe_failure_steps_total{` + labels + `,step="tls"}`, "values": "0+3x80"},
		{"series": `urnetwork_url_probe_outcomes_total{` + labels + `,outcome="success"}`, "values": "0+4x80"},
		{"series": `urnetwork_url_probe_outcomes_total{` + labels + `,outcome="error"}`, "values": "0+4x80"},
	}
	runDashboardPromqlTests(t, "url-failed-load-share", []map[string]any{{
		"name":         "each step over every scored load",
		"interval":     "1m",
		"input_series": inputs,
		"promql_expr_test": []map[string]any{{
			"expr":      strings.ReplaceAll(panel.Targets[0].Expr, "$env", "synthetic"),
			"eval_time": "70m",
			"exp_samples": []map[string]any{
				{"labels": `{step="dns"}`, "value": 0.125},
				{"labels": `{step="tls"}`, "value": 0.375},
			},
		}},
	}})
}

// A range target over a fixed window of an hour or more needs no step finer
// than five minutes. At the default 30-second step the resolver share panel
// re-read an hour of about twelve thousand series 720 times over six hours,
// and took 23 s against a 30 s timeout on Main (2026-12-17).
func TestDashboardFixedWindowPanelsStepAtLeastFiveMinutes(t *testing.T) {
	window := regexp.MustCompile(`\[(\d+)([hdw])\]`)
	for _, name := range []string{"egress-probes.json", "domains.json", "capability-probes.json"} {
		body, err := dashboardsFs.ReadFile("dashboards/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var document struct {
			Panels []struct {
				Id       int    `json:"id"`
				Title    string `json:"title"`
				Interval string `json:"interval"`
				Targets  []struct {
					Expr    string `json:"expr"`
					Instant bool   `json:"instant"`
				} `json:"targets"`
			} `json:"panels"`
		}
		if err := json.Unmarshal(body, &document); err != nil {
			t.Fatal(err)
		}
		for _, panel := range document.Panels {
			fixed := false
			for _, target := range panel.Targets {
				if !target.Instant && window.MatchString(target.Expr) {
					fixed = true
				}
			}
			if !fixed {
				continue
			}
			step, err := time.ParseDuration(panel.Interval)
			if err != nil || step < 5*time.Minute {
				t.Errorf("%s panel %d %q reads a fixed window of an hour or more at a step under 5m (interval %q)", name, panel.Id, panel.Title, panel.Interval)
			}
		}
	}
}

// Since the 2026-09-27 URL probe rebuild no taskworker increments the
// blackhole checks or sets the pass due gauge, and the blackhole schedule does
// not run. Their panels stay for the metric coverage, and say so where Grafana
// would show "No data". (The fleet snapshot gauges, equally unrefreshed, were
// retired on 2026-12-17 with their panels.)
func TestEgressProbeLegacyPanelsSayTheyReadNothing(t *testing.T) {
	body, err := dashboardsFs.ReadFile("dashboards/egress-probes.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Panels []struct {
			Id          int    `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
			FieldConfig struct {
				Defaults struct {
					NoValue string `json:"noValue"`
				} `json:"defaults"`
			} `json:"fieldConfig"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	legacy := 0
	for _, panel := range document.Panels {
		reads := false
		for _, target := range panel.Targets {
			for _, unwritten := range []string{"urnetwork_egress_probe_blackhole_checks_total", "urnetwork_egress_probe_pass_due", `schedule="blackhole"`} {
				if strings.Contains(target.Expr, unwritten) {
					reads = true
				}
			}
		}
		if !reads {
			continue
		}
		legacy++
		if !strings.Contains(panel.FieldConfig.Defaults.NoValue, "2026-09-27") || !strings.Contains(panel.Description, "2026-09-27") {
			t.Errorf("panel %d %q reads a series nothing writes since 2026-09-27 and does not say so", panel.Id, panel.Title)
		}
	}
	// the fleet snapshot row was retired on 2026-12-17 with its gauges
	if legacy != 4 {
		t.Errorf("%d legacy panels, want the 4 of the blackhole schedule and the pass due gauge", legacy)
	}
}
