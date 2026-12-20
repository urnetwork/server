// The postgres and sn claim relay dashboards, as the 2026-12-17 dashboard
// audit (DASHAUDIT, set G) found them: panels that loaded, but slowly or drawn
// wrong.
//
//   - postgres's services-edge CPU panel rated every CPU of every host that
//     pushes node metrics, then kept the hosts that run connect: 8.2 to 8.6 s
//     a target at its 6 h default, where the same answer from the connect
//     hosts alone at one-minute steps took 2.5 to 2.7 s. Its legend also named
//     four edges, and five run connect.
//   - the claim relay's panels read the worker with the newest pass, but kept
//     that worker's process labels, so each restart or deploy began a new
//     series: the 7-day balance panel drew 93 lines, every one named balance.
//   - the subtensor dashboard's node data disk panel read the host's root
//     filesystem, which holds no chain data: the archive's database is on the
//     data pool mounted at /mnt/sn (a follow-up of the same audit).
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
	"time"
)

// The postgres dashboard's services-edge CPU panel.
const postgresServicesEdgeCpuPanel = 31

// The hidden variable that lists the hosts connect reports from.
const postgresConnectHostVariable = "connect_host"

// What every host CPU read of the services-edge CPU panel is limited to.
const postgresConnectHostSelector = `host=~"$connect_host"`

// The subtensor dashboard's node data disk panel, and the mount of the data
// pool that holds the archive's database.
const (
	subtensorNodeDataDiskPanel = 11
	subtensorDataMount         = "/mnt/sn"
)

// The newest pass, which every claim relay panel but the counts reads.
const claimRelayNewestPass = "and on (env, service, block, host, instance)"

// A panel's step, which the services-edge CPU panel sets.
type dataSnPanel struct {
	Id       int    `json:"id"`
	Interval string `json:"interval"`
}

func dataSnPanelById(t *testing.T, name string, id int) dataSnPanel {
	t.Helper()
	body, err := dashboardsFs.ReadFile("dashboards/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Panels []dataSnPanel `json:"panels"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	for _, panel := range document.Panels {
		if panel.Id == id {
			return panel
		}
	}
	t.Fatalf("%s has no panel %d", name, id)
	return dataSnPanel{}
}

// Every host CPU read of the services-edge CPU panel names the connect hosts,
// which a hidden variable lists from connect's own series, so the panel reads
// those hosts' CPUs and not every host's; the per-step join on connect's
// series stays, so a host counts only while connect runs on it. The panel
// steps at a minute at the least, and no legend names a number of edges.
func TestPostgresServicesEdgeCpuReadsOnlyTheConnectHosts(t *testing.T) {
	dashboard := readTestDashboard(t, "postgres.json")
	var variable map[string]any
	for _, raw := range dashboard.Templating.List {
		if candidate, ok := raw.(map[string]any); ok && candidate["name"] == postgresConnectHostVariable {
			variable = candidate
		}
	}
	if variable == nil {
		t.Fatalf("the postgres dashboard has no %s variable", postgresConnectHostVariable)
	}
	if variable["query"] != `label_values(go_goroutines{env="$env",service="connect",instance!=""}, host)` ||
		variable["includeAll"] != true || variable["multi"] != true || variable["hide"] != float64(2) {
		t.Errorf("the %s variable must list every host connect reports from, hidden, all selected: %v", postgresConnectHostVariable, variable)
	}

	panel := dashboardPanelById(dashboard, postgresServicesEdgeCpuPanel)
	if panel == nil || len(panel.Targets) != 2 {
		t.Fatal("the services-edge CPU panel is missing")
	}
	cpuSelector := regexp.MustCompile(`node_cpu_seconds_total\{[^}]*\}`)
	for _, target := range panel.Targets {
		selectors := cpuSelector.FindAllString(target.Expr, -1)
		if len(selectors) != 2 {
			t.Errorf("target %s reads host CPU %d times, want the busy and the total: %s", target.RefId, len(selectors), target.Expr)
		}
		for _, selector := range selectors {
			if !strings.Contains(selector, postgresConnectHostSelector) {
				t.Errorf("target %s rates every host's CPUs: %s", target.RefId, selector)
			}
		}
		if !strings.Contains(target.Expr, `and on (host) count by (host) (go_goroutines{env="$env",service="connect",instance!=""})`) {
			t.Errorf("target %s no longer keeps a host only while connect runs on it: %s", target.RefId, target.Expr)
		}
	}

	step, err := time.ParseDuration(dataSnPanelById(t, "postgres.json", postgresServicesEdgeCpuPanel).Interval)
	if err != nil || step < time.Minute {
		t.Errorf("the services-edge CPU panel steps under a minute (%v)", err)
	}

	// a dated reading may name its count; the lines and what they are may not
	edgeCount := regexp.MustCompile(`(?i)\b(\d+|four|five|six) edges\b|\bthe (four|five|six) together\b`)
	if strings.Contains(panel.Description, "the four together") || !strings.Contains(panel.Description, "however many") {
		t.Errorf("the services-edge CPU description counts the edges as four: %s", panel.Description)
	}
	names := []string{}
	for _, target := range panel.Targets {
		names = append(names, target.LegendFormat)
	}
	for _, override := range panel.FieldConfig.Overrides {
		names = append(names, override.Matcher.Options)
	}
	for _, name := range names {
		if edgeCount.MatchString(name) {
			t.Errorf("the services-edge CPU panel names a fixed number of edges: %s", name)
		}
	}
	overridden := []string{}
	for _, override := range panel.FieldConfig.Overrides {
		overridden = append(overridden, override.Matcher.Options)
	}
	if panel.Targets[0].LegendFormat != "all edges together" || !slices.Contains(overridden, panel.Targets[0].LegendFormat) {
		t.Errorf("the thick line's override no longer names the all-edges legend: %q, %v", panel.Targets[0].LegendFormat, overridden)
	}
}

// The services-edge CPU panel, evaluated by promtool with the connect hosts
// variable as Grafana expands All: two edges that run connect and a database
// host that does not. The edges together are their busy CPU over all their
// CPUs, each edge its own share, and the database host is in neither.
func TestPostgresServicesEdgeCpuKeepsItsBusyShare(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "postgres.json"), postgresServicesEdgeCpuPanel)
	if panel == nil || len(panel.Targets) != 2 {
		t.Fatal("the services-edge CPU panel is missing")
	}
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$connect_host"`, `"(edge-a|edge-b)"`, `$__rate_interval`, `5m`)

	// per CPU, seconds a minute in each mode: edge-a is half busy, edge-b
	// 80%, the database host 10%
	perMinute := map[string]map[string]int{
		"edge-a": {"idle": 30, "iowait": 0, "user": 30},
		"edge-b": {"idle": 6, "iowait": 6, "user": 48},
		"db":     {"idle": 54, "iowait": 0, "user": 6},
	}
	inputs := []map[string]string{}
	for _, host := range []string{"edge-a", "edge-b", "db"} {
		for _, cpu := range []string{"0", "1"} {
			for _, mode := range []string{"idle", "iowait", "user"} {
				inputs = append(inputs, map[string]string{
					"series": fmt.Sprintf(`node_cpu_seconds_total{env="synthetic",job="node",host=%q,cpu=%q,mode=%q}`, host, cpu, mode),
					"values": fmt.Sprintf("0+%dx20", perMinute[host][mode]),
				})
			}
		}
	}
	for _, host := range []string{"edge-a", "edge-b"} {
		inputs = append(inputs, map[string]string{
			"series": fmt.Sprintf(`go_goroutines{env="synthetic",service="connect",block="b1",host=%q,instance="c-%s"}`, host, host),
			"values": "100x20",
		})
	}
	inputs = append(inputs, map[string]string{
		"series": `go_goroutines{env="synthetic",service="api",block="b1",host="db",instance="a-db"}`,
		"values": "100x20",
	})

	tests := []map[string]any{{
		"name":         "services-edge CPU",
		"interval":     "1m",
		"input_series": inputs,
		"promql_expr_test": []map[string]any{
			{
				"expr":        variables.Replace(panel.Targets[0].Expr),
				"eval_time":   "10m",
				"exp_samples": []map[string]any{{"labels": "{}", "value": 0.65}},
			},
			{
				"expr":      variables.Replace(panel.Targets[1].Expr),
				"eval_time": "10m",
				"exp_samples": []map[string]any{
					{"labels": `{host="edge-a"}`, "value": 0.5},
					{"labels": `{host="edge-b"}`, "value": 0.8},
				},
			},
		},
	}}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "services-edge-cpu.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("services-edge CPU evaluation: %v\n%s", err, output)
	}
}

// Every claim relay query that reads the newest pass, evaluated by promtool
// while the newest pass moves from one worker process to another: the first
// process keeps its last pass's gauges after the second takes over, as a
// worker does. Each query reads the newest pass's value as one series with no
// process label, before and after the move, so a range panel draws one line
// however many processes held the newest pass in its window.
func TestClaimRelayNewestPassPanelsDrawOneSeries(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	dashboard := readTestDashboard(t, "sn-claim-relay.json")
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`)
	leadingMetric := regexp.MustCompile(`urnetwork_sn_claim_relay_[a-z_]+`)
	process := func(worker string) string {
		return fmt.Sprintf(`env="synthetic",service="taskworker",block="b1",host="host-%s",instance=%q`, worker, worker)
	}
	lastPass := "urnetwork_sn_claim_relay_last_pass_timestamp_seconds"

	tests := []map[string]any{}
	read := 0
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			if !strings.Contains(target.Expr, claimRelayNewestPass) {
				continue
			}
			read += 1
			metric := leadingMetric.FindString(target.Expr)
			if metric == "" || metric == lastPass {
				t.Fatalf("panel %d target %s reads no claim relay gauge: %s", panel.Id, target.RefId, target.Expr)
			}
			// the relay state is one series per state, 1 for the current one
			extra, labels, first, second := "", "{}", 2.0, 3.0
			if metric == "urnetwork_sn_claim_relay_state" {
				extra, labels, first, second = `,state="ok"`, `{state="ok"}`, 1, 1
			}
			inputs := []map[string]string{
				// w1 passes for ten minutes, then keeps its last pass; w2
				// passes from ten minutes on
				{"series": lastPass + "{" + process("w1") + "}", "values": "60+60x9 600x10"},
				{"series": lastPass + "{" + process("w2") + "}", "values": "_x10 660+60x9"},
				{"series": metric + "{" + process("w1") + extra + "}", "values": fmt.Sprintf("%vx19", first)},
				{"series": metric + "{" + process("w2") + extra + "}", "values": fmt.Sprintf("_x10 %vx9", second)},
			}
			expression := variables.Replace(target.Expr)
			tests = append(tests, map[string]any{
				"name":         fmt.Sprintf("panel %d target %s", panel.Id, target.RefId),
				"interval":     "1m",
				"input_series": inputs,
				"promql_expr_test": []map[string]any{
					{"expr": expression, "eval_time": "5m", "exp_samples": []map[string]any{{"labels": labels, "value": first}}},
					{"expr": expression, "eval_time": "15m", "exp_samples": []map[string]any{{"labels": labels, "value": second}}},
				},
			})
		}
	}
	if read < 14 {
		t.Fatalf("found %d claim relay queries of the newest pass, want every gauge panel's", read)
	}
	// Json is also valid yaml; its quoting preserves the exact embedded query.
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "claim-relay-newest-pass.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("claim relay newest pass evaluation: %v\n%s", err, output)
	}
}

// The node data disk panel reads the data pool that holds the archive's
// database, both its free and its total bytes, and never the root filesystem,
// which holds no chain data; its description names the mount it reads.
func TestSubtensorNodeDataDiskReadsTheArchiveDataPool(t *testing.T) {
	panel := dashboardPanelById(readTestDashboard(t, "subtensor.json"), subtensorNodeDataDiskPanel)
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("the subtensor node data disk panel is missing")
	}
	expr := panel.Targets[0].Expr
	filesystemSelector := regexp.MustCompile(`node_filesystem_(avail|size)_bytes\{[^}]*\}`)
	selectors := filesystemSelector.FindAllString(expr, -1)
	if len(selectors) != 2 || !strings.Contains(expr, "node_filesystem_avail_bytes{") || !strings.Contains(expr, "node_filesystem_size_bytes{") {
		t.Fatalf("the node data disk panel must read the free and the total bytes of one filesystem: %s", expr)
	}
	for _, selector := range selectors {
		if !strings.Contains(selector, fmt.Sprintf(`mountpoint="%s"`, subtensorDataMount)) {
			t.Errorf("the node data disk panel reads a filesystem other than the data pool at %s: %s", subtensorDataMount, selector)
		}
	}
	if !strings.Contains(panel.Description, subtensorDataMount) || strings.Contains(panel.Description, "root-filesystem consumption") {
		t.Errorf("the node data disk description must name the data pool it reads: %s", panel.Description)
	}
}
