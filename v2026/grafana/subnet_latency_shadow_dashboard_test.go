// The latency split shadow on the taskworker dashboard. The shadow runs after
// whichever taskworker's export wins its lease, so every other process keeps
// an older computation: a gauge is read only from the process with the newest.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

func TestLatencySplitShadowPanelsReadTheNewestComputation(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("latency split diagnostics must remain authenticated")
	}
	row := dashboardPanelById(dashboard, 186)
	if row == nil || row.Type != "row" || !strings.Contains(row.Title, "latency split shadow") {
		t.Fatalf("the taskworker dashboard has no latency split shadow row 186")
	}
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""`
	newest := ` and on (env, service, block, host, instance) topk(1, max by (env, service, block, host, instance) (urnetwork_subnet_latency_shadow_measured_timestamp_seconds` + selector + `}))`
	gauge := func(by string, name string) string {
		if by == "" {
			return `max(` + name + selector + `}` + newest + `)`
		}
		return `max by (` + by + `) (` + name + selector + `}` + newest + `)`
	}
	quantile := func(q string, by string, name string) string {
		return `histogram_quantile(` + q + `, max by (` + by + `) (` + name + selector + `}` + newest + `))`
	}
	want := map[int][]string{
		187: {gauge("split", "urnetwork_subnet_latency_shadow_effective_devices")},
		188: {gauge("split, signal", "urnetwork_subnet_latency_shadow_expected_latency_ms")},
		189: {
			gauge("signal", "urnetwork_subnet_latency_shadow_cutoff_members"),
			gauge("signal", "urnetwork_subnet_latency_shadow_cutoff_subnets"),
			gauge("signal", "urnetwork_subnet_latency_shadow_recursive_members"),
			gauge("signal", "urnetwork_subnet_latency_shadow_recursive_subnets"),
		},
		190: {
			gauge("kind", "urnetwork_subnet_latency_shadow_subnets"),
			gauge("signal", "urnetwork_subnet_latency_shadow_signal_subnets"),
			gauge("outcome", "urnetwork_subnet_latency_shadow_unmeasured_members"),
			gauge("signal", "urnetwork_subnet_latency_shadow_other_signal_members"),
			gauge("", "urnetwork_subnet_latency_shadow_url_latency_providers"),
		},
		191: {
			gauge("", "urnetwork_subnet_latency_shadow_moved_fraction"),
			gauge("", "urnetwork_subnet_latency_shadow_capped_members"),
			gauge("", "urnetwork_subnet_latency_shadow_saturated_subnets"),
		},
		192: {
			gauge("mode", "urnetwork_subnet_latency_shadow_draw_weight_ratio"),
			gauge("mode", "urnetwork_subnet_latency_shadow_draw_moved_fraction"),
		},
		193: {
			gauge("mode, split", "urnetwork_subnet_latency_shadow_draw_effective_members"),
			gauge("mode", "urnetwork_subnet_latency_shadow_draw_zeroed_members"),
		},
		194: {
			quantile("0.5", "le, split", "urnetwork_subnet_latency_shadow_share_bucket"),
			quantile("0.9", "le, split", "urnetwork_subnet_latency_shadow_share_bucket"),
			quantile("0.9", "le", "urnetwork_subnet_latency_shadow_latency_ratio_bucket"),
			quantile("0.9", "le, split", "urnetwork_subnet_latency_shadow_load_ratio_bucket"),
		},
		195: {
			`sum by (outcome) (increase(urnetwork_subnet_latency_shadow_runs_total` + selector + `}[1h]))`,
			`(time() - max(urnetwork_subnet_latency_shadow_measured_timestamp_seconds` + selector + `})) / 60`,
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
	for _, part := range []string{"Nothing reads the shadow", "1.5 times", "2 times", "takes no action", "bringyourctl provider subnet-latency-split", "every subnet keeps its total", "no latency measurement", "should be cut", "until measured"} {
		found := false
		for panelId := range want {
			if panel := dashboardPanelById(dashboard, panelId); panel != nil && strings.Contains(panel.Description, part) {
				found = true
			}
		}
		if !found {
			t.Errorf("no latency split panel explains %q", part)
		}
	}
}
