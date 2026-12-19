// The residential lock's supply panels on the taskworker dashboard
// (server model/proxy_exit_class_supply.go): distinct fresh egress keys by
// region in the residential and other classes, and the residential keys of
// the top regions over time, both from the replica whose class snapshot is
// fresh.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The supply row and panel ids on the taskworker dashboard, and the
// unique-exit snapshot age panel, which also reads the class snapshot.
const (
	uniqueExitSupplyClassRowPanel    = 166
	uniqueExitSupplyClassTablePanel  = 167
	uniqueExitSupplyClassSeriesPanel = 168
	uniqueExitSnapshotAgePanel       = 97
)

func TestUniqueExitSupplyClassDashboardPanels(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the residential supply by region must remain authenticated")
	}
	row := dashboardPanelById(dashboard, uniqueExitSupplyClassRowPanel)
	table := dashboardPanelById(dashboard, uniqueExitSupplyClassTablePanel)
	series := dashboardPanelById(dashboard, uniqueExitSupplyClassSeriesPanel)
	age := dashboardPanelById(dashboard, uniqueExitSnapshotAgePanel)
	if row == nil || table == nil || series == nil || age == nil {
		t.Fatal("the residential supply row, its panels or the snapshot age panel are missing")
	}
	if row.Type != "row" || !strings.Contains(row.Title, "model/proxy_exit_class_supply.go") {
		t.Errorf("residential supply row = %q %q", row.Type, row.Title)
	}
	for _, panel := range []*testPanel{table, series} {
		if panel.GridPos.Y != row.GridPos.Y+row.GridPos.H {
			t.Errorf("panel %d is not under its row", panel.Id)
		}
	}

	snapshot := "urnetwork_proxy_unique_exit_supply_class_snapshot_timestamp_seconds{" + contractHorizonTaskworkerFilter + "}"
	fresh := "and on (env, service, block, host, instance) (" + snapshot + " > time() - 1500 and " + snapshot + " < time() + 30)"
	keys := func(class string) string {
		return "max by (country, region) (urnetwork_proxy_unique_exit_supply_class_keys{" + contractHorizonTaskworkerFilter + `,class="` + class + `"} ` + fresh + ")"
	}
	if table.Type != "table" || len(table.Targets) != 2 ||
		table.Targets[0].Expr != keys("residential") || table.Targets[1].Expr != keys("other") {
		t.Errorf("supply table lost its fresh residential and other keys by region: %+v", table.Targets)
	}
	for _, part := range []string{"residential lock", "neither ARIN flag", "last 24 h", "counts once", "up to 3 networks", "empty region", "CT, ME, MA, NH, RI, VT, NJ, NY, PA, DE, DC, FL, GA, MD, NC, SC, VA and WV", "25 minutes"} {
		if !strings.Contains(table.Description, part) {
			t.Errorf("supply table does not explain %s", part)
		}
	}

	if series.Type != "timeseries" || len(series.Targets) != 1 ||
		series.Targets[0].Expr != "topk(20, "+keys("residential")+")" ||
		series.Targets[0].LegendFormat != "{{country}} {{region}}" {
		t.Errorf("supply series lost the top regions' residential keys: %+v", series.Targets)
	}
	for _, part := range []string{"about every 4 hours", "24 h age", "25 minutes"} {
		if !strings.Contains(series.Description, part) {
			t.Errorf("supply series does not explain %s", part)
		}
	}

	ageExpressions := []string{}
	for _, target := range age.Targets {
		ageExpressions = append(ageExpressions, target.Expr)
	}
	if !slices.Contains(ageExpressions, "time() - max("+snapshot+")") {
		t.Errorf("the snapshot age panel does not read the class snapshot: %v", ageExpressions)
	}
}

// The usable residential supply panels under the same row
// (model/proxy_exit_class_supply.go): what a residential-locked unique exit
// could be drawn now, free and full keys by region and the free keys by
// country over time, from the replica whose usable snapshot is fresh; and the
// snapshot age panel reads that snapshot too. The raw panels above say they
// are not that (2026-12-13: 2,422 raw US residential keys, about 10 free).
func TestUniqueExitResidentialUsableSupplyDashboardPanels(t *testing.T) {
	const (
		usableTablePanel  = 203
		usableSeriesPanel = 204
	)
	dashboard := readTestDashboard(t, "taskworker.json")
	row := dashboardPanelById(dashboard, uniqueExitSupplyClassRowPanel)
	raw := dashboardPanelById(dashboard, uniqueExitSupplyClassTablePanel)
	rawSeries := dashboardPanelById(dashboard, uniqueExitSupplyClassSeriesPanel)
	table := dashboardPanelById(dashboard, usableTablePanel)
	series := dashboardPanelById(dashboard, usableSeriesPanel)
	age := dashboardPanelById(dashboard, uniqueExitSnapshotAgePanel)
	if row == nil || raw == nil || rawSeries == nil || table == nil || series == nil || age == nil {
		t.Fatal("the usable residential supply panels, their row or the snapshot age panel are missing")
	}
	for _, panel := range []*testPanel{table, series} {
		if panel.GridPos.Y != raw.GridPos.Y+raw.GridPos.H {
			t.Errorf("panel %d is not under the raw supply panels", panel.Id)
		}
	}

	snapshot := "urnetwork_proxy_unique_exit_residential_usable_snapshot_timestamp_seconds{" + contractHorizonTaskworkerFilter + "}"
	fresh := "and on (env, service, block, host, instance) (" + snapshot + " > time() - 1500 and " + snapshot + " < time() + 30)"
	keys := func(slots string) string {
		return "max by (country, region) (urnetwork_proxy_unique_exit_residential_usable_keys{" + contractHorizonTaskworkerFilter + `,slots="` + slots + `"} ` + fresh + ")"
	}
	if table.Type != "table" || len(table.Targets) != 2 ||
		table.Targets[0].Expr != keys("free") || table.Targets[1].Expr != keys("full") {
		t.Errorf("usable table lost its fresh free and full keys by region: %+v", table.Targets)
	}
	for _, part := range []string{"residential lock", "Online URL ratio", "modern only", "liveness lease", "slot-like", "pin slot free", "15 minutes", "pin cap", "most a draw could find", "25 minutes"} {
		if !strings.Contains(table.Description, part) {
			t.Errorf("usable table does not explain %s", part)
		}
	}
	if series.Type != "timeseries" || len(series.Targets) != 1 ||
		series.Targets[0].Expr != "topk(15, sum by (country) ("+keys("free")+"))" ||
		series.Targets[0].LegendFormat != "{{country}}" {
		t.Errorf("usable series lost the free keys by country: %+v", series.Targets)
	}
	for _, part := range []string{"no_unique_supply", "25 minutes"} {
		if !strings.Contains(series.Description, part) {
			t.Errorf("usable series does not explain %s", part)
		}
	}
	for _, panel := range []*testPanel{raw, rawSeries} {
		if !strings.Contains(panel.Description, "before find-providers2's") {
			t.Errorf("raw supply panel %d does not say it counts keys before the gates and pins", panel.Id)
		}
	}

	ageExpressions := []string{}
	for _, target := range age.Targets {
		ageExpressions = append(ageExpressions, target.Expr)
	}
	if !slices.Contains(ageExpressions, "time() - max("+snapshot+")") {
		t.Errorf("the snapshot age panel does not read the usable snapshot: %v", ageExpressions)
	}
}
