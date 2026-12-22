package grafana

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tracked memory / target panel divides the devices' own memory by their
// targets. What the devices of a process share, its buffer pools among it, is
// in the tracked use and in no target, so a process whose pools hold more than
// its targets still reads its devices' use. A process that does not report the
// shared part reads its whole tracked use, as before.
func TestProxyDashboardDeviceTargetRatioLeavesOutSharedMemory(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "proxy.json"), 28)
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("the proxy dashboard has no tracked memory / target panel")
	}
	expression := strings.NewReplacer(`$env`, "test", `$block`, ".*", `$host`, ".*").Replace(panel.Targets[0].Expr)

	input := []map[string]string{}
	add := func(metric string, instance string, value string) {
		input = append(input, map[string]string{
			"series": metric + `{env="test",service="proxy",job="proxy",block="lane-a",host="proxy.example",instance="` + instance + `"}`,
			"values": value,
		})
	}
	// 2 devices of 32 use 16 of their own beside pools of 1000
	add("urnetwork_proxy_device_memory_target_bytes", "shared", "64x5")
	add("urnetwork_proxy_device_memory_tracked_used_bytes", "shared", "1016x5")
	add("urnetwork_proxy_device_memory_tracked_shared_bytes", "shared", "1000x5")
	add("urnetwork_proxy_device_memory_target_bytes", "unreported", "64x5")
	add("urnetwork_proxy_device_memory_tracked_used_bytes", "unreported", "32x5")
	// no device
	add("urnetwork_proxy_device_memory_target_bytes", "empty", "0x5")
	add("urnetwork_proxy_device_memory_tracked_used_bytes", "empty", "0x5")
	add("urnetwork_proxy_device_memory_tracked_shared_bytes", "empty", "0x5")
	samples := []map[string]any{}
	for _, sample := range []struct {
		instance string
		value    float64
	}{{"shared", 0.25}, {"unreported", 0.5}, {"empty", 0}} {
		samples = append(samples, map[string]any{
			"labels": `{block="lane-a",host="proxy.example",instance="` + sample.instance + `"}`,
			"value":  sample.value,
		})
	}
	// Json is also valid yaml; its quoting preserves the exact query.
	fixture, err := json.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests": []map[string]any{{
			"interval":         "1m",
			"input_series":     input,
			"promql_expr_test": []map[string]any{{"expr": expression, "eval_time": "3m", "exp_samples": samples}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "proxy-device-memory.test.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("PROXY_DASHBOARD_CHARGES_SHARED_MEMORY: %v\n%s", err, output)
	}
}
