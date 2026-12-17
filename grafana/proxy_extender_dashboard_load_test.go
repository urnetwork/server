package grafana

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The dashboard audit of 2026-12-17 ran every panel of the extender dashboards
// through Grafana as the panel runs it. The panels that did not load, or took
// most of the 30 seconds a panel gets, read two kinds of series.
//
// The first is a counter of an api route that the controller package registers
// at zero in every service that links it: api, connect, proxy, mcp, taskworker
// and gossip. Only the api serves the routes that count them (api/api.go), so
// most of the series are zeros that never move: of the 11,520 series of
// urnetwork_extender_releases_total, 1,800 were the api's. Read over the
// dashboards' day, the activation and release panels took 19 to 28 seconds,
// and the activation step histogram's p95 was refused by Mimir for passing
// 2,000,000 chunks. Each of these reads only the api.
//
// The second is a per-extender counter (controller/stats_extender_counters.go),
// added once for each closed hour: 13,000 to 16,000 series in a process that
// counted the last hour. A per-hour panel read at the automatic step of two
// minutes over a day reread every series' hour 30 times for each hour it drew,
// and two of them timed out. They step by the hour the counters are added in.

// The counters of the api's extender routes, and the camouflage report's
// families, which only the api's report route adds to.
var extenderApiRouteCounters = []string{
	"urnetwork_extender_activations_total",
	"urnetwork_extender_activation_step_seconds_bucket",
	"urnetwork_extender_activation_step_seconds_count",
	"urnetwork_extender_releases_total",
	"urnetwork_extender_release_country_outcomes_total",
	"urnetwork_extender_release_modes_total",
	"urnetwork_extender_release_receipts_total",
	"urnetwork_extender_ping_report_refused_total",
}

var extenderDashboardSelector = regexp.MustCompile(`(urnetwork_[a-z0-9_]+)\{([^}]*)\}`)

func TestExtenderDashboardsReadApiRouteCountersOnlyFromTheApi(t *testing.T) {
	read := map[string]bool{}
	for _, name := range []string{"extenders.json", "extender-health.json", "extender-camouflage.json"} {
		dashboard := readTestDashboard(t, name)
		for _, panel := range dashboard.Panels {
			for _, target := range panel.Targets {
				// a recorded read stands for the raw query it records
				for _, match := range extenderDashboardSelector.FindAllStringSubmatch(rawEquivalent(target.Expr), -1) {
					metric, matchers := match[1], match[2]
					if !slices.Contains(extenderApiRouteCounters, metric) && !strings.HasPrefix(metric, "urnetwork_extender_camouflage_") {
						continue
					}
					read[metric] = true
					if !slices.Contains(strings.Split(matchers, ","), `service="api"`) {
						t.Errorf("%s %q reads %s from every service: %s", name, panel.Title, metric, target.Expr)
					}
				}
			}
		}
	}
	for _, metric := range append(slices.Clone(extenderApiRouteCounters), "urnetwork_extender_camouflage_reports_total") {
		if !read[metric] {
			t.Errorf("no extender panel reads %s", metric)
		}
	}
}

func TestExtenderHourlyCounterPanelsStepByTheHour(t *testing.T) {
	body, err := dashboardsFs.ReadFile("dashboards/extenders.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Title    string `json:"title"`
			Type     string `json:"type"`
			Interval string `json:"interval"`
			Targets  []struct {
				Expr    string `json:"expr"`
				Instant bool   `json:"instant"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(body, &dashboard); err != nil {
		t.Fatal(err)
	}
	hourly := 0
	for _, panel := range dashboard.Panels {
		if panel.Type != "timeseries" {
			continue
		}
		for _, target := range panel.Targets {
			reads := false
			for _, name := range extenderCounterNames {
				if strings.Contains(target.Expr, name+"{") {
					reads = true
				}
			}
			if !reads || target.Instant || !strings.Contains(target.Expr, "[1h]") {
				continue
			}
			hourly++
			if panel.Interval != "1h" {
				t.Errorf("%q reads a per-extender counter per hour at the automatic step (interval %q, want 1h): %s", panel.Title, panel.Interval, target.Expr)
			}
		}
	}
	if hourly == 0 {
		t.Fatal("no time series reads a per-extender counter per hour")
	}
}

// The held probe failures are normally none, and the held series exists only
// once a pass held a failure. The stat reads zero while the prober reports and
// nothing was held, and no value when the prober reported nothing; it read no
// value in both.
func TestExtenderProbeHeldFailuresReadZeroWhileTheProberReports(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	dashboard := readTestDashboard(t, "extenders.json")
	var expr string
	for _, panel := range dashboard.Panels {
		if panel.Title == "probe failures held (24h)" && len(panel.Targets) == 1 {
			expr = strings.ReplaceAll(panel.Targets[0].Expr, "$env", "synthetic")
		}
	}
	if expr == "" {
		t.Fatal("no probe failures held (24h) panel")
	}
	fixture := map[string]any{
		"evaluation_interval": "1m",
		"tests": []map[string]any{
			{
				"name":     "the prober reported, nothing was held",
				"interval": "1m",
				"input_series": []map[string]string{
					{"series": `urnetwork_taskworker_extender_probe_results_total{env="synthetic",service="taskworker",ip_version="4",set="active",result="ok"}`, "values": "0+3x120"},
					{"series": `urnetwork_taskworker_extender_probe_results_total{env="synthetic",service="taskworker",ip_version="4",set="active",result="failed"}`, "values": "0x120"},
				},
				"promql_expr_test": []map[string]any{{
					"expr":        expr,
					"eval_time":   "120m",
					"exp_samples": []map[string]any{{"labels": "{}", "value": 0}},
				}},
			},
			{
				"name":     "two failures were held",
				"interval": "1m",
				"input_series": []map[string]string{
					{"series": `urnetwork_taskworker_extender_probe_results_total{env="synthetic",service="taskworker",ip_version="4",set="active",result="ok"}`, "values": "0+3x120"},
					{"series": `urnetwork_taskworker_extender_probe_results_total{env="synthetic",service="taskworker",ip_version="4",set="active",result="held"}`, "values": "0x60 2x60"},
				},
				"promql_expr_test": []map[string]any{{
					"expr":        "round(" + expr + ")",
					"eval_time":   "120m",
					"exp_samples": []map[string]any{{"labels": "{}", "value": 2}},
				}},
			},
			{
				"name":     "the prober reported nothing",
				"interval": "1m",
				"input_series": []map[string]string{
					{"series": `urnetwork_taskworker_extender_probe_passes_total{env="synthetic",service="taskworker",ip_version="4",verdict="counted"}`, "values": "0+1x120"},
				},
				"promql_expr_test": []map[string]any{{
					"expr":        expr,
					"eval_time":   "120m",
					"exp_samples": []map[string]any{},
				}},
			},
		},
	}
	body, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "probe-held.yml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("probe failures held (24h): %v\n%s", err, output)
	}
}

// Every metric these dashboards read, the template variables' included, is one
// the module registers: a renamed or deleted metric leaves a panel empty with
// no error.
func TestProxyAndExtenderDashboardsReadOnlyRegisteredMetrics(t *testing.T) {
	registered := registeredApplicationMetrics(t)
	isRegistered := func(metric string) bool {
		if slices.Contains(registered, metric) {
			return true
		}
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if family, ok := strings.CutSuffix(metric, suffix); ok && slices.Contains(registered, family) {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"proxy.json", "extenders.json", "extender-health.json", "extender-camouflage.json", "extender-seed.json"} {
		dashboard := readTestDashboard(t, name)
		queries := dashboardExpressions(dashboard)
		for _, variable := range dashboard.Templating.List {
			if fields, ok := variable.(map[string]any); ok {
				if query, ok := fields["query"].(string); ok {
					queries = append(queries, query)
				}
			}
		}
		if len(queries) == 0 {
			t.Fatalf("%s has no queries", name)
		}
		for _, query := range queries {
			for _, metric := range metricNamePattern.FindAllString(query, -1) {
				if !isRegistered(metric) {
					t.Errorf("%s reads %s, which nothing registers: %s", name, metric, query)
				}
			}
		}
	}
}

// A per-process panel of the proxy dashboard draws a line per process: by
// block, host and instance, and nothing else. A line per process and per
// another label multiplies the 70 proxy processes; the miss gauges' outcome
// made 560 lines, 400,000 points over the dashboard's three hours.
func TestProxyDashboardPerProcessPanelsSplitOnlyByProcess(t *testing.T) {
	dashboard := readTestDashboard(t, "proxy.json")
	grouping := regexp.MustCompile(`\bby \(([^)]*)\)`)
	process := []string{"block", "host", "instance"}
	perProcess := 0
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, match := range grouping.FindAllStringSubmatch(target.Expr, -1) {
				labels := strings.Split(strings.ReplaceAll(match[1], " ", ""), ",")
				if !slices.Contains(labels, "instance") {
					continue
				}
				perProcess++
				for _, label := range labels {
					if !slices.Contains(process, label) {
						t.Errorf("%q draws a line per process and %s: %s", panel.Title, label, target.Expr)
					}
				}
			}
		}
	}
	if perProcess == 0 {
		t.Fatal("no per-process panel")
	}
}
