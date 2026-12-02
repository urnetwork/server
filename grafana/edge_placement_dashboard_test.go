// Keeps the connect dashboard's edge placement panels on the placement's own
// metrics (edgeplacement, connect/MOVE.md 13 and 13.1): the dials placed, those
// placed on the process's own edge and why the others were not, and what became
// of the placed dials that did not connect.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

func TestConnectDashboardChartsTheOwnEdgePreference(t *testing.T) {
	perMinute := func(labels string, metric string) string {
		return `sum by (` + labels + `) (rate(` + metric + `{env="$env",instance!=""}[$__rate_interval])) * 60`
	}
	assertDiagnosticDashboardPanels(t, "connect.json", []diagnosticDashboardPanel{
		{
			id: 77, unit: "opm",
			targets: []testTarget{
				{Expr: perMinute("service, edge_host", "urnetwork_edge_placement_placements_total"), LegendFormat: "placed {{service}} {{edge_host}}"},
				{Expr: perMinute("service, reason", "urnetwork_edge_placement_misses_total"), LegendFormat: "left to DNS {{service}} {{reason}}"},
				{Expr: perMinute("service, outcome", "urnetwork_edge_placement_local_total"), LegendFormat: "own edge {{service}} {{outcome}}"},
				{Expr: perMinute("service, outcome", "urnetwork_edge_placement_api_dials_total"), LegendFormat: "api {{service}} {{outcome}}"},
			},
			descriptionParts: []string{"13.1", "band", "cpu", "held", "absent", "unbound, unsplit or limited", "localPlacement is off", "dials of the api name"},
		},
		{
			id: 78, unit: "opm",
			targets: []testTarget{
				{Expr: perMinute("service, edge_host", "urnetwork_edge_placement_dial_failures_total"), LegendFormat: "{{service}} {{edge_host}}"},
				{Expr: perMinute("service, cause", "urnetwork_edge_placement_local_fallbacks_total"), LegendFormat: "own edge {{service}} {{cause}}"},
				{Expr: perMinute("service", "urnetwork_edge_placement_local_holds_total"), LegendFormat: "own edge holds {{service}}"},
			},
			descriptionParts: []string{"refused, timeout, rate_limited, upgrade, tls, no_port, other", "30 seconds", "10 minutes", "within the same dial"},
		},
	})

	registered := registeredApplicationMetrics(t)
	for _, metric := range []string{
		"urnetwork_edge_placement_local_total",
		"urnetwork_edge_placement_local_fallbacks_total",
		"urnetwork_edge_placement_local_holds_total",
		"urnetwork_edge_placement_api_dials_total",
	} {
		if !slices.Contains(registered, metric) {
			t.Errorf("%s is not registered", metric)
		}
	}
	// the outcomes are a closed set: no host, client or address is a label
	dashboard := readTestDashboard(t, "connect.json")
	for _, id := range []int{77, 78} {
		for _, target := range dashboardPanelById(dashboard, id).Targets {
			for _, forbidden := range []string{"client_id", "network", "addr"} {
				if strings.Contains(target.Expr, forbidden) {
					t.Errorf("panel %d queries by %q: %s", id, forbidden, target.Expr)
				}
			}
		}
	}
}
