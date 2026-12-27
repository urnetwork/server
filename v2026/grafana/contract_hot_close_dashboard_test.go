// The side tables of a HOT contract close on the taskworker dashboard
// (model/contract_hot_close.go): the reads they serve by service, side and
// statements.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The side tables' row and panel ids on the taskworker dashboard.
const (
	contractHotCloseRowPanel   = 236
	contractHotCloseReadsPanel = 237
)

// The reads panel reads every serving process by service, side and path, and
// explains what each path reads and when legacy must be zero.
func TestContractHotCloseDashboardPanels(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("side table diagnostics must remain authenticated")
	}
	row := dashboardPanelById(dashboard, contractHotCloseRowPanel)
	reads := dashboardPanelById(dashboard, contractHotCloseReadsPanel)
	if row == nil || reads == nil {
		t.Fatal("the side tables' row or reads panel is missing")
	}
	if row.Type != "row" || !strings.Contains(row.Title, "model/contract_hot_close.go") {
		t.Errorf("side tables row = %q %q", row.Type, row.Title)
	}
	if reads.GridPos.Y != row.GridPos.Y+row.GridPos.H {
		t.Errorf("panel %d is not directly under its row", reads.Id)
	}
	if reads.Type != "timeseries" || len(reads.Targets) != 1 ||
		reads.Targets[0].Expr != `sum by (service, side, path) (rate(urnetwork_contract_hot_close_reads_total{env="$env",instance!=""}[$__rate_interval]))` ||
		reads.Targets[0].LegendFormat != "{{service}} {{side}} {{path}}" {
		t.Errorf("reads panel lost its rate by service, side and path: %+v", reads.Targets)
	}
	for _, part := range []string{"side_table", "legacy", "contract_open_set", "contract_close_set", "close_set_from", "7 days"} {
		if !strings.Contains(reads.Description, part) {
			t.Errorf("reads panel does not explain %s", part)
		}
	}
}
