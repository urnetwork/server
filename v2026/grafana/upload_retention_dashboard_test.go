// The upload retention panels on the taskworker dashboard
// (controller/blob_reaper.go, taskworker/work/upload_retention_work.go): the
// oldest object each run left under logs/ and crash/ beside the retention and
// the newest listing, the objects removed and left, the runs by outcome, and
// the feedback_log_upload rows deleted and due.
package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The upload retention's row and panel ids on the taskworker dashboard.
const (
	uploadRetentionRowPanel     = 181
	uploadRetentionOldestPanel  = 182
	uploadRetentionRemovedPanel = 183
	uploadRetentionRunsPanel    = 184
	uploadRetentionRowsPanel    = 185
)

func TestUploadRetentionDashboardPanels(t *testing.T) {
	dashboard := readTestDashboard(t, "taskworker.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("upload retention diagnostics must remain authenticated")
	}
	row := dashboardPanelById(dashboard, uploadRetentionRowPanel)
	oldest := dashboardPanelById(dashboard, uploadRetentionOldestPanel)
	removed := dashboardPanelById(dashboard, uploadRetentionRemovedPanel)
	runs := dashboardPanelById(dashboard, uploadRetentionRunsPanel)
	rows := dashboardPanelById(dashboard, uploadRetentionRowsPanel)
	if row == nil || oldest == nil || removed == nil || runs == nil || rows == nil {
		t.Fatal("the upload retention row or panels are missing")
	}
	if row.Type != "row" || !strings.Contains(row.Title, "controller/blob_reaper.go") {
		t.Errorf("upload retention row = %q %q", row.Type, row.Title)
	}
	for _, panel := range []*testPanel{oldest, removed, runs, rows} {
		if panel.GridPos.Y != row.GridPos.Y+row.GridPos.H || panel.Type != "timeseries" {
			t.Errorf("panel %d is not a time series directly under its row", panel.Id)
		}
	}
	filter := contractHorizonTaskworkerFilter

	wantOldest := []string{
		`max by (prefix) (urnetwork_blob_reaper_oldest_object_age_seconds{` + filter + `})`,
		`max by (prefix) (urnetwork_blob_reaper_retention_seconds{` + filter + `})`,
		`time() - max by (prefix) (urnetwork_blob_reaper_run_timestamp_seconds{` + filter + `})`,
	}
	if len(oldest.Targets) != len(wantOldest) || oldest.FieldConfig.Defaults.Unit != "s" {
		t.Fatalf("oldest panel = %+v", oldest.Targets)
	}
	for i, want := range wantOldest {
		if oldest.Targets[i].Expr != want {
			t.Errorf("oldest panel target %d = %s, want %s", i, oldest.Targets[i].Expr, want)
		}
	}
	for _, part := range []string{"logs/", "crash/", "7 days", "30 days", "BlobReaperOverdue", "BlobReaperStopped", "scanner"} {
		if !strings.Contains(oldest.Description, part) {
			t.Errorf("oldest panel does not explain %s", part)
		}
	}

	if len(removed.Targets) != 2 ||
		removed.Targets[0].Expr != `sum by (prefix) (increase(urnetwork_blob_reaper_deleted_objects_total{`+filter+`}[1h]))` ||
		removed.Targets[1].Expr != `max by (prefix) (urnetwork_blob_reaper_objects{`+filter+`})` {
		t.Errorf("removed panel = %+v", removed.Targets)
	}

	if len(runs.Targets) != 1 || runs.Targets[0].Expr != `sum by (prefix, outcome) (increase(urnetwork_blob_reaper_runs_total{`+filter+`}[1h]))` {
		t.Errorf("runs panel = %+v", runs.Targets)
	}
	for _, outcome := range []string{"complete", "incomplete", "failed", "[blobreap]"} {
		if !strings.Contains(runs.Description, outcome) {
			t.Errorf("runs panel does not explain %s", outcome)
		}
	}

	if len(rows.Targets) != 2 ||
		rows.Targets[0].Expr != `sum(increase(urnetwork_retention_deleted_rows_total{`+filter+`,table="feedback_log_upload"}[1h]))` ||
		rows.Targets[1].Expr != `max(urnetwork_retention_due_rows{`+filter+`,table="feedback_log_upload"})` {
		t.Errorf("rows panel = %+v", rows.Targets)
	}
	if !strings.Contains(rows.Description, "RetentionStalled") {
		t.Error("rows panel does not name its alert")
	}
}
