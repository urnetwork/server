// The settlement panels on the taskworker dashboard say where the v2 commit
// window comes from, each epoch's coordinator policy read from the chain, not
// that it is 1,200 blocks: the owner Safe widens it from a later epoch (owner
// 2026-12-14: 14,400 blocks, two days). Before then the open-window panel said
// "1,200 blocks, about four hours" and the epoch step panel "the commit
// window's close 1,200 blocks after the epoch's end".
package grafana

import (
	"strings"
	"testing"
)

func TestSettlementPanelsNameNoFixedRootWindow(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	for _, id := range []int{stLedgerV2CommitWindowPanel, stPublishStepDuePanel} {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil {
			t.Fatalf("panel %d is missing", id)
		}
		if strings.Contains(panel.Description, "1,200 blocks after") || strings.Contains(panel.Description, "1,200 blocks, about four hours)") {
			t.Errorf("panel %d says the commit window is 1,200 blocks: %q", id, panel.Description)
		}
		if !strings.Contains(panel.Description, "root commit window") {
			t.Errorf("panel %d does not say the window is the policy's root commit window: %q", id, panel.Description)
		}
	}
}
