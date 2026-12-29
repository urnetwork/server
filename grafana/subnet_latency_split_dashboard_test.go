// The latency split on the taskworker dashboard: the shares the reliability
// drain stores, and the providers that may provide through another provider,
// from the drain's counters, summed over the processes.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

func TestLatencySplitPanelsReadTheDrain(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("latency split diagnostics must remain authenticated")
	}
	row := dashboardPanelById(dashboard, 238)
	if row == nil || row.Type != "row" || !strings.Contains(row.Title, "latency split") {
		t.Fatalf("the taskworker dashboard has no latency split row 238")
	}
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""`
	rate := func(by string, name string) string {
		return `sum by (` + by + `) (increase(` + name + selector + `}[1h]))`
	}
	perBlock := func(name string, label string) string {
		return `sum(increase(` + name + selector + `,` + label + `="recursive"}[1h])) / sum(increase(urnetwork_subnet_latency_split_drain_blocks_total` + selector + `,outcome="split"}[1h]))`
	}
	want := map[int][]string{
		240: {
			perBlock("urnetwork_subnet_latency_split_drain_rows_total", "kind"),
			perBlock("urnetwork_subnet_latency_split_drain_subnets_total", "outcome"),
		},
		241: {
			rate("kind", "urnetwork_subnet_latency_split_drain_rows_total"),
			rate("outcome", "urnetwork_subnet_latency_split_drain_subnets_total"),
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
	for _, part := range []string{"1/k", "1.5 times", "2 times", "nothing acts on it", "bringyourctl provider subnet-latency-split"} {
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
