package grafana

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const proxyP2pOnlyMinimumPanel = 290

// The api dashboard's count of the hosted proxy profiles that ask for a peer
// to peer only minimum (model/network_client_proxy_profile.go). Every process
// that links the model reports both sources and counts only its own, so each
// source is read from the services that count it: a creation read from the
// proxies is always 0. The count is read as each process's highest, since an
// increase misses what a process counted before its first sample, and here one
// missed count reads as a setting nobody uses.
func TestApiDashboardCountsEveryP2pOnlyMinimumProfile(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	dashboard := readTestDashboard(t, "api.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the api dashboard must remain authenticated")
	}
	panel := dashboardPanelById(dashboard, proxyP2pOnlyMinimumPanel)
	if panel == nil || panel.Type != "stat" || len(panel.Targets) != 2 {
		t.Fatalf("the peer to peer only minimum panel needs its two sources: %+v", panel)
	}
	for _, want := range []string{"created: ", "opened: ", "increase()", "no data", "do not apply", "Names no network"} {
		if !strings.Contains(panel.Description, want) {
			t.Errorf("the peer to peer only minimum panel does not explain %q", want)
		}
	}
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`, "$__range", "1h")
	expressions := map[string]string{}
	for _, target := range panel.Targets {
		if !target.Instant {
			t.Errorf("%s is not evaluated once over the selected range", target.LegendFormat)
		}
		expressions[target.LegendFormat] = variables.Replace(target.Expr)
	}

	const metric = "urnetwork_proxy_p2p_only_minimum_profiles_total"
	input := []map[string]string{}
	series := func(env string, service string, instance string, source string, values string) {
		input = append(input, map[string]string{
			"series": metric + `{env="` + env + `",service="` + service + `",block="b1",host="synthetic-host",instance="` + instance + `",source="` + source + `"}`,
			"values": values,
		})
	}
	// counted before the first sample, on two services
	series("synthetic", "api", "a1", "created", "_x29 1x90")
	series("synthetic", "mcp", "m1", "created", "_x29 2x90")
	series("synthetic", "api", "a1", "opened", "_x29 0x90")
	// a process that has ended, one that still counts, and one that never did
	series("synthetic", "proxy", "p1", "opened", "_x29 4x9 stale")
	series("synthetic", "proxy", "p2", "opened", "0x39 1x80")
	series("synthetic", "proxy", "p3", "opened", "0x120")
	series("synthetic", "proxy", "p1", "created", "0x120")
	series("other", "api", "a1", "created", "9x120")
	series("other", "proxy", "p1", "opened", "9x120")
	expect := func(expression string, evalTime string, value float64) map[string]any {
		return map[string]any{"expr": expression, "eval_time": evalTime, "exp_samples": []map[string]any{{"labels": "{}", "value": value}}}
	}
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": []map[string]any{{
		"name":         "an hour of processes that count a peer to peer only minimum",
		"interval":     "1m",
		"input_series": input,
		"promql_expr_test": []map[string]any{
			expect(expressions["created"], "60m", 3),
			expect(expressions["opened"], "60m", 5),
			// the defect the form avoids
			expect(`sum(increase(`+metric+`{env="synthetic",source="created",service=~"api|mcp"}[1h]))`, "60m", 0),
			// past the ended process, the ones that run still tell
			expect(expressions["opened"], "110m", 1),
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "p2p-only-minimum.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("peer to peer only minimum expression evaluation: %v\n%s", err, output)
	}
}
