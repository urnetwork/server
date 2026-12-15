package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The api dashboard's SN25 validator authority row
// (api/reserved_upload_authority_metrics.go; sn EPOCH-CLOSE-AUTONOMY.md B1 and
// B6): per api process, the time left on the treasury production approval its
// reserved upload lane loaded, that approval's signed last block and epoch, and
// whether the lane admits the native runtime. Each reads the api's own series
// per process, so a process left on an old pin after a renewal shows, and the
// descriptions say what lapses, the safe default, and which alert pages.
func TestApiDashboardShowsTheValidatorAuthorityTheLaneHolds(t *testing.T) {
	dashboard := readTestDashboard(t, "api.json")
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the api dashboard must remain authenticated")
	}
	if row := dashboardPanelById(dashboard, 146); row == nil || row.Type != "row" || !strings.Contains(row.Title, "api/reserved_upload_authority_metrics.go") {
		t.Fatalf("the api dashboard has no validator authority row naming its source: %+v", row)
	}
	const selector = `{env="$env",service="api",block=~"$block",host=~"$host",instance!=""}`
	for _, c := range []struct {
		id    int
		unit  string
		exprs []string
		parts []string
	}{
		{147, "s", []string{"min by (host, block, instance) (urnetwork_api_reserved_upload_approval_valid_through_timestamp_seconds" + selector + ") - time()"},
			[]string{"12 s for each block", "60 days", "14", "reserve mode", "safe default", "old pin", "sn-validator-authority.yml"}},
		{148, "none", []string{
			"max by (host, block, instance) (urnetwork_api_reserved_upload_approval_valid_through_native_block" + selector + ")",
			"max by (host, block, instance) (urnetwork_api_reserved_upload_approval_valid_through_native_epoch" + selector + ")",
		}, []string{"last native block", "last native epoch", "restart onto the new pin"}},
		{149, "short", []string{"max by (host, block, instance, spec_version, transaction_version) (urnetwork_api_reserved_upload_native_runtime_admitted" + selector + ")"},
			[]string{"successor", "unreviewed", "spec and transaction version", "SnValidatorApiRuntimeNotAdmitted", "5 minutes"}},
	} {
		panel := dashboardPanelById(dashboard, c.id)
		if panel == nil || panel.Type != "timeseries" || panel.FieldConfig.Defaults.Unit != c.unit || len(panel.Targets) != len(c.exprs) {
			t.Fatalf("panel %d = %+v", c.id, panel)
		}
		for index, expr := range c.exprs {
			if panel.Targets[index].Expr != expr || !strings.Contains(panel.Targets[index].LegendFormat, "{{host}} {{block}} {{instance}}") {
				t.Errorf("panel %d target %d = %q (%q), want %q", c.id, index, panel.Targets[index].Expr, panel.Targets[index].LegendFormat, expr)
			}
		}
		for _, part := range c.parts {
			if !strings.Contains(panel.Description, part) {
				t.Errorf("panel %d description does not say %q", c.id, part)
			}
		}
	}
}
