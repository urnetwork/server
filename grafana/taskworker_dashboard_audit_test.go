// The taskworker dashboard audit of 2026-12-17: each panel reads a series the
// running code still sets, declares the unit of what it draws, caps the
// per-task breakdowns, and steps its trailing-day and trailing-week windows
// coarsely enough to load.
package grafana

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The panel that summarizes the probe fleet beside the task queue.
const taskworkerProbeFleetPanel = 17

// The panels whose measures differ in unit, each with the target drawn on its
// own unit and the unit it must declare.
var taskworkerMixedUnitTargets = []struct {
	id    int
	refId string
	unit  string
}{
	{id: 15, refId: "C", unit: "s"},
	{id: 18, refId: "C", unit: "ops"},
	{id: 19, refId: "B", unit: "short"},
	{id: 20, refId: "A", unit: "suffix: cores"},
	{id: 20, refId: "B", unit: "bytes"},
}

// The per-task execution families: one series per registered task and a
// second label, a hundred or more series on Main.
var taskworkerPerTaskFamilies = []string{
	"urnetwork_taskworker_executions_total",
	"urnetwork_taskworker_execution_duration_seconds",
	"urnetwork_taskworker_execution_interval_max_seconds",
	"urnetwork_taskworker_execution_bytes_total",
}

// The fields of a taskworker panel these tests read beyond testPanel's.
type taskworkerAuditPanel struct {
	Id       int          `json:"id"`
	Type     string       `json:"type"`
	Title    string       `json:"title"`
	Interval string       `json:"interval"`
	Targets  []testTarget `json:"targets"`
}

func readTaskworkerAuditPanels(t *testing.T) []taskworkerAuditPanel {
	t.Helper()
	body, err := dashboardsFs.ReadFile("dashboards/taskworker.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []taskworkerAuditPanel `json:"panels"`
	}
	if err := json.Unmarshal(body, &dashboard); err != nil {
		t.Fatal(err)
	}
	return dashboard.Panels
}

// References to a function by name in the non-test Go files of a package
// directory, its declaration excluded: a call, or a use as a value.
func goFunctionReferences(t *testing.T, directory string, name string) int {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(directory, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	references := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		declared := map[*ast.Ident]bool{}
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok {
				declared[function.Name] = true
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if ident, ok := node.(*ast.Ident); ok && ident.Name == name && !declared[ident] {
				references++
			}
			return true
		})
	}
	return references
}

// The probe fleet panel read the egress probe fleet gauges
// (urnetwork_egress_probe_fleet_*), which only refreshEgressProbeFleetMetrics
// sets. The URL probes replaced that refresh with their own census heartbeat
// on 2026-09-27 (d479eccdf), so nothing references it and the gauges never
// change from their registration: the vectors have no series and the snapshot
// timestamp stays 0, so the panel's freshness join read no data on Main for
// months. While the refresh stays unreferenced, the dashboard must not read
// those gauges; the panel reads the URL probe census instead, from the
// taskworker whose census is newest while it is under 3 minutes old. A
// taskworker stops publishing its census 3 minutes after computing it (shard
// 0, which refreshes it, moves between taskworkers), and its last pushed
// census still answers queries for the lookback window, so an older census
// must read nothing.
func TestTaskworkerFleetPanelReadsTheUrlProbeCensus(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if goFunctionReferences(t, filepath.Join("..", "taskworker", "work"), "refreshEgressProbeFleetMetrics") == 0 {
		for _, expression := range dashboardExpressions(dashboard) {
			if strings.Contains(expression, "urnetwork_egress_probe_fleet_") {
				t.Fatalf("the taskworker dashboard reads urnetwork_egress_probe_fleet_* gauges, which nothing refreshes since the URL probes replaced their refresh: %s", expression)
			}
		}
	}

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

	panel := dashboardPanelById(dashboard, taskworkerProbeFleetPanel)
	if panel == nil || len(panel.Targets) != 1 || panel.Targets[0].LegendFormat != "{{state}}" || panel.FieldConfig.Defaults.Unit != "short" {
		t.Fatal("the probe fleet panel must read one census series per state, in providers")
	}
	expression := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`).Replace(panel.Targets[0].Expr)

	// One process's census as its last refresh left it. Evaluated at 3000 s.
	type census struct {
		service  string
		instance string
		observed float64
		states   map[string]float64
	}
	inputs := func(censuses ...census) []map[string]string {
		series := []map[string]string{}
		gauge := func(c census, name string, labels string, value float64) {
			series = append(series, map[string]string{
				"series": fmt.Sprintf(`%s{env="synthetic",service=%q,block="b1",host="synthetic-host",instance=%q%s}`, name, c.service, c.instance, labels),
				"values": strconv.FormatFloat(value, 'f', -1, 64) + "x60",
			})
		}
		for _, c := range censuses {
			// the retired gauge every process still pushes at its initial 0
			gauge(c, "urnetwork_egress_probe_fleet_snapshot_timestamp_seconds", "", 0)
			if c.observed == 0 {
				continue
			}
			gauge(c, "urnetwork_url_probe_fleet_observed_timestamp_seconds", "", c.observed)
			for state, value := range c.states {
				gauge(c, "urnetwork_url_probe_fleet", fmt.Sprintf(`,state=%q`, state), value)
			}
		}
		return series
	}
	newest := census{service: "taskworker", instance: "newest", observed: 2900,
		states: map[string]float64{"eligible": 100, "quota_complete": 90, "overdue": 5, "security_pending": 2, "due": 7, "runs_needed": 40}}
	older := census{service: "taskworker", instance: "older", observed: 2500,
		states: map[string]float64{"eligible": 999, "quota_complete": 999, "overdue": 999, "security_pending": 999}}
	api := census{service: "api", instance: "api", observed: 2990,
		states: map[string]float64{"eligible": 555, "quota_complete": 555, "overdue": 555, "security_pending": 555}}
	idle := census{service: "taskworker", instance: "idle"}
	stale := newest
	stale.observed = 2810
	recent := newest
	recent.observed = 2830

	labeled := func(state string, v float64) map[string]any {
		return map[string]any{"labels": fmt.Sprintf(`{state=%q}`, state), "value": v}
	}
	cases := []struct {
		name     string
		censuses []census
		samples  []map[string]any
	}{
		{name: "the newest fresh census wins over an older one's higher counts and other services", censuses: []census{newest, older, api, idle},
			samples: []map[string]any{labeled("eligible", 100), labeled("overdue", 5), labeled("quota_complete", 90), labeled("security_pending", 2)}},
		{name: "a census under 3 minutes old reads", censuses: []census{recent, older, idle},
			samples: []map[string]any{labeled("eligible", 100), labeled("overdue", 5), labeled("quota_complete", 90), labeled("security_pending", 2)}},
		{name: "a census over 3 minutes old reads nothing", censuses: []census{stale, idle}, samples: []map[string]any{}},
		{name: "processes that only push the retired egress fleet snapshot read nothing", censuses: []census{idle}, samples: []map[string]any{}},
	}
	tests := []map[string]any{}
	for _, c := range cases {
		tests = append(tests, map[string]any{"name": c.name, "interval": "1m", "input_series": inputs(c.censuses...),
			"promql_expr_test": []map[string]any{{"expr": expression, "eval_time": "50m", "exp_samples": c.samples}}})
	}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fleet.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("probe fleet census evaluation: %v\n%s", err, output)
	}
}

// Every taskworker metric a panel reads is one the code registers, so a
// renamed or deleted metric fails here instead of leaving a panel with no
// data. A histogram or summary series counts under its family's name.
func TestTaskworkerDashboardReadsOnlyRegisteredMetrics(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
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
	queries := dashboardExpressions(dashboard)
	for _, variable := range dashboard.Templating.List {
		if fields, ok := variable.(map[string]any); ok {
			if query, ok := fields["query"].(string); ok {
				queries = append(queries, query)
			}
		}
	}
	if len(queries) == 0 {
		t.Fatal("taskworker dashboard has no queries")
	}
	for _, query := range queries {
		for _, metric := range metricNamePattern.FindAllString(query, -1) {
			if !isRegistered(metric) {
				t.Errorf("taskworker dashboard reads %s, which nothing registers: %s", metric, query)
			}
		}
	}
}

// The first twenty panels declared no unit, so durations read as bare numbers,
// byte rates as counts, and the process panel drew CPU cores, resident bytes
// and goroutines on one axis, where the bytes flattened the other two. Every
// time series and stat declares its unit, and a panel that mixes measures
// gives the other measure its own unit.
func TestTaskworkerDashboardDeclaresEveryUnit(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	for _, panel := range dashboard.Panels {
		if (panel.Type == "timeseries" || panel.Type == "stat") && panel.FieldConfig.Defaults.Unit == "" {
			t.Errorf("taskworker panel %d %q declares no unit", panel.Id, panel.Title)
		}
	}
	for _, mixed := range taskworkerMixedUnitTargets {
		panel := dashboardPanelById(dashboard, mixed.id)
		if panel == nil {
			t.Fatalf("taskworker panel %d is missing", mixed.id)
		}
		found := false
		for _, override := range panel.FieldConfig.Overrides {
			if override.Matcher.Options != mixed.refId {
				continue
			}
			for _, property := range override.Properties {
				if property.Id == "unit" && string(property.Value) == strconv.Quote(mixed.unit) {
					found = true
				}
			}
		}
		if !found || panel.FieldConfig.Defaults.Unit == mixed.unit {
			t.Errorf("taskworker panel %d draws target %s on the panel's unit, want its own %q", mixed.id, mixed.refId, mixed.unit)
		}
	}
}

// The per-task execution panels drew every registered task with a second
// label, 126 to 259 series each on Main: one panel's queries returned 190,000
// samples, and no legend can be read. A topk at each step still drew 48 to 95
// series over 3 hours, as the top 20 changed from step to step. Each panel
// draws the 20 series ranked once over the dashboard's range, at its end.
func TestTaskworkerDashboardCapsPerTaskSeries(t *testing.T) {
	capped := 0
	for _, panel := range readTaskworkerAuditPanels(t) {
		for _, target := range panel.Targets {
			perTask := strings.Contains(target.Expr, "by (task, ")
			for _, family := range taskworkerPerTaskFamilies {
				if perTask && strings.Contains(target.Expr, family) {
					if !strings.Contains(target.Expr, " and on (task, ") || !strings.Contains(target.Expr, "topk(20, ") ||
						!strings.Contains(target.Expr, "[$__range] @ end()") || !strings.HasSuffix(panel.Title, "(top 20)") {
						t.Errorf("taskworker panel %d %q draws every task's %s: %s", panel.Id, panel.Title, family, target.Expr)
					}
					capped++
					break
				}
			}
		}
	}
	if capped == 0 {
		t.Fatal("the taskworker dashboard has no per-task execution panel")
	}
}

var taskworkerRangeWindowPattern = regexp.MustCompile(`\[(\d+)([smhdw])\]`)

func taskworkerAuditDuration(t *testing.T, value string) time.Duration {
	t.Helper()
	match := regexp.MustCompile(`^(\d+)([smhdw])$`).FindStringSubmatch(value)
	if match == nil {
		t.Fatalf("unparsed duration %q", value)
	}
	count, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[match[2]]
	return time.Duration(count) * unit
}

// A range query of a trailing-day or trailing-week increase re-reads the whole
// window at every step. Unbounded, Grafana stepped such a panel at 15 seconds
// over the default 3 hours, 720 windows of a day each; the won-disputes panel
// alone took 7.2 s on Main. A day's window moves little in 15 minutes, so a
// panel with a window of a day or more steps at least that coarsely (instant
// stats evaluate once and are exempt).
func TestTaskworkerDashboardStepsLongWindowsCoarsely(t *testing.T) {
	long := 0
	for _, panel := range readTaskworkerAuditPanels(t) {
		for _, target := range panel.Targets {
			if target.Instant {
				continue
			}
			for _, window := range taskworkerRangeWindowPattern.FindAllStringSubmatch(target.Expr, -1) {
				if taskworkerAuditDuration(t, window[1]+window[2]) < 24*time.Hour {
					continue
				}
				long++
				if panel.Interval == "" || taskworkerAuditDuration(t, panel.Interval) < 15*time.Minute {
					t.Errorf("taskworker panel %d %q steps a %s window at interval %q, want at least 15m", panel.Id, panel.Title, window[0], panel.Interval)
				}
			}
		}
	}
	if long == 0 {
		t.Fatal("the taskworker dashboard has no trailing-day window")
	}
}

// Panels whose series a taskworker sets only on an event say so, so No data
// after a roll reads as the state it is: the provider totals drain sets its
// position only on a queued row, which settlement stopped queueing; the
// extender pool gauges only on an epoch's census, build or shadow report; the
// re-issue cursor only on a page.
func TestTaskworkerEventPanelsSayWhenTheyAreEmpty(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	for id, part := range map[int]string{
		68:  "shows No data: the drained state, not a stalled drain",
		99:  "No data from a restart (every nightly roll)",
		100: "No data from a restart (every nightly roll)",
		101: "No data from a restart (every nightly roll)",
		102: "No data from a restart (every nightly roll)",
		211: "after each roll until the next pass begins",
	} {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil || !strings.Contains(panel.Description, part) {
			t.Errorf("taskworker panel %d does not say when it is empty: want %q", id, part)
		}
	}
}
