package grafana

// Owner decisions of 2026-12-17 that followed the dashboard audit:
//   - the egress probe fleet snapshot gauges are retired with their panels;
//   - the signals dashboard refreshes every 5 minutes and the proxy dashboard
//     every minute.

import (
	"encoding/json"
	"strings"
	"testing"
)

// The fleet snapshot gauges (urnetwork_egress_probe_fleet_*) were retired on
// 2026-12-17. refreshEgressProbeFleetMetrics, their only producer, had no
// caller since the URL probe rebuild of 2026-09-27 (d479eccdf), so every
// taskworker exported a snapshot time of 0 and the fleet panels of the egress
// probes dashboard could only read no data. The URL probe census covers the
// same ground. No dashboard reads them and no code registers them.
func TestNoDashboardReadsTheRetiredEgressProbeFleetGauges(t *testing.T) {
	const retired = "urnetwork_egress_probe_fleet_"
	entries, err := dashboardsFs.ReadDir("dashboards")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		for _, panel := range auditDashboardPanels(t, entry.Name()) {
			for _, target := range auditPanelTargets(panel) {
				if strings.Contains(target.Expr, retired) {
					t.Errorf("%s panel %d %q reads a retired fleet snapshot gauge: %s", entry.Name(), auditPanelId(panel), auditPanelString(panel, "title"), target.Expr)
				}
			}
		}
	}
	for _, metric := range registeredApplicationMetrics(t) {
		if strings.HasPrefix(metric, retired) {
			t.Errorf("%s is registered again", metric)
		}
	}
}

// The signals dashboard runs about 15 Loki full scans per refresh (about 90 s
// of Loki time at its 3 h default); a 1 m refresh kept Loki busy for anyone
// who left it open. The proxy dashboard re-ran about 126 s of Mimir queries
// every 30 s. The owner set signals to 5 m and proxy to 1 m.
func TestSignalsAndProxyDashboardsRefreshAtTheOwnerIntervals(t *testing.T) {
	for name, want := range map[string]string{
		"signals.json": "5m",
		"proxy.json":   "1m",
	} {
		body, err := dashboardsFs.ReadFile("dashboards/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var dashboard struct {
			Refresh string `json:"refresh"`
		}
		if err := json.Unmarshal(body, &dashboard); err != nil {
			t.Fatal(err)
		}
		if dashboard.Refresh != want {
			t.Errorf("%s refreshes every %q, want %q", name, dashboard.Refresh, want)
		}
	}
}
