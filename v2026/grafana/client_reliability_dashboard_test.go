// The client reliability windows and the provider pool on the taskworker
// dashboard. A pass and an export run on whichever taskworker claims them, so
// every other process keeps the numbers of an older one: a gauge is read only
// from the process with the newest.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

func TestClientReliabilityPanelsReadTheNewestPass(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("reliability diagnostics must remain authenticated")
	}
	const selector = `{env="$env",service="taskworker",block=~"$block",host=~"$host",instance!=""`
	newestOf := func(timestampMetric string) string {
		return ` and on (env, service, block, host, instance) topk(1, max by (env, service, block, host, instance) (` + timestampMetric + selector + `}))`
	}
	newestPass := newestOf("urnetwork_client_reliability_pass_timestamp_seconds")
	newestExport := newestOf("urnetwork_client_score_supply_measured_timestamp_seconds")
	want := map[int][]string{
		170: {
			`max by (lookback) (urnetwork_client_reliability_window_blocks` + selector + `,kind="usable"}` + newestPass + `)`,
			`max by (lookback) (urnetwork_client_reliability_window_blocks` + selector + `,kind="required"}` + newestPass + `)`,
		},
		171: {
			`max by (lookback) (urnetwork_client_reliability_window_held` + selector + `}` + newestPass + `)`,
			`sum by (lookback) (increase(urnetwork_client_reliability_window_passes_total` + selector + `,outcome="held"}[1h]))`,
			`sum by (lookback) (increase(urnetwork_client_reliability_window_passes_total` + selector + `,outcome="published"}[1h]))`,
		},
		172: {`max by (state) (urnetwork_client_score_pool_providers` + selector + `}` + newestExport + `)`},
		173: {`max by (lookback, kind) (urnetwork_client_reliability_window_blocks` + selector + `,kind=~"window|covered|degraded|returning"}` + newestPass + `)`},
		174: {`time() - max(urnetwork_client_reliability_pass_timestamp_seconds` + selector + `})`},
		175: {`sum(increase(urnetwork_update_reliabilities_network_deferrals_total` + selector + `}[1h]))`},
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
	for _, part := range []string{"judged on", "published scores", "neutral", "at most 20 blocks", "for a reliability floor"} {
		found := false
		for panelId := range want {
			if panel := dashboardPanelById(dashboard, panelId); panel != nil && strings.Contains(panel.Description, part) {
				found = true
			}
		}
		if !found {
			t.Errorf("no reliability panel explains %q", part)
		}
	}
}
