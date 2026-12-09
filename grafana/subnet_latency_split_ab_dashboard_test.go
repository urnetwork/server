// The latency split A/B on the taskworker dashboard: the arms as stored, read
// from the process with the newest shadow computation, and the drain's
// counters, summed over the processes.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

func TestLatencySplitAbPanelsCompareTheArms(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	row := dashboardPanelById(dashboard, 196)
	if row == nil || row.Type != "row" || !strings.Contains(row.Title, "latency split A/B") {
		t.Fatalf("the taskworker dashboard has no latency split A/B row 196")
	}
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""`
	newest := ` and on (env, service, block, host, instance) topk(1, max by (env, service, block, host, instance) (urnetwork_subnet_latency_shadow_measured_timestamp_seconds` + selector + `}))`
	gauge := func(by string, name string) string {
		return `max by (` + by + `) (` + name + selector + `}` + newest + `)`
	}
	rate := func(by string, name string) string {
		return `sum by (` + by + `) (increase(` + name + selector + `}[1h]))`
	}
	want := map[int][]string{
		197: {
			gauge("arm, signal", "urnetwork_subnet_latency_split_arm_latency_ms"),
			gauge("arm", "urnetwork_subnet_latency_split_arm_url_success_ratio"),
		},
		198: {
			gauge("arm", "urnetwork_subnet_latency_split_arm_providers"),
			gauge("arm", "urnetwork_subnet_latency_split_arm_effective_providers"),
			gauge("arm", "urnetwork_subnet_latency_split_arm_over_capacity_providers"),
		},
		199: {
			rate("arm, kind", "urnetwork_subnet_latency_split_drain_rows_total"),
			rate("arm, outcome", "urnetwork_subnet_latency_split_drain_subnets_total"),
			rate("outcome", "urnetwork_subnet_latency_split_drain_blocks_total"),
			rate("outcome", "urnetwork_subnet_latency_split_snapshot_reads_total"),
		},
	}
	for panelId, expressions := range want {
		panel := dashboardPanelById(dashboard, panelId)
		if panel == nil {
			t.Errorf("the taskworker dashboard has no panel %d", panelId)
			continue
		}
		got := []string{}
		for _, target := range panel.Targets {
			got = append(got, target.Expr)
		}
		if !slices.Equal(got, expressions) {
			t.Errorf("panel %d (%s) reads\n%s\nwant\n%s", panelId, panel.Title, strings.Join(got, "\n"), strings.Join(expressions, "\n"))
		}
	}
	for _, part := range []string{"stop rule", "5 points", "1/k", "1.5 times"} {
		found := false
		for panelId := range want {
			if panel := dashboardPanelById(dashboard, panelId); panel != nil && strings.Contains(panel.Description, part) {
				found = true
			}
		}
		if !found {
			t.Errorf("no latency split A/B panel explains %q", part)
		}
	}
}
