package grafana

import (
	"strings"
	"testing"
)

// The step each failed URL load failed at (taskworker
// provider_url_probe_step_metrics.go): the failed loads by step, and each
// step's share of every scored load, so one step breaking fleet-wide reads
// apart from the rest. Until then the stage was only in the stored history.
// Beside the steps, the DNS failures the common-mode guard held back, which
// are in no step, and the two shares it holds them at.
func TestEgressProbeDashboardChartsUrlFailedLoadsByStep(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	const metric = "urnetwork_url_probe_failure_steps_total"
	const selector = `env="$env",service="taskworker",instance!=""`
	const rowTitle = "URL failed loads by step"

	rowY := -1
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && panel.Title == rowTitle {
			rowY = panel.GridPos.Y
		}
	}
	if rowY < 0 {
		t.Fatalf("missing the row %q", rowTitle)
	}
	for _, c := range []struct {
		title string
		unit  string
		exprs []string
		words []string
	}{
		{"URL failed loads by step / min", "short", []string{
			"sum by (step) (rate(" + metric + "{" + selector + "}[$__rate_interval])) * 60",
			"sum(rate(urnetwork_url_probe_dns_common_mode_held_total{" + selector + "}[$__rate_interval])) * 60",
		}, []string{"dns", "connect", "tls", "first_byte", "response", "h3", "ipv6", "other", "failure_stage", "held", "three quarters", "half of the probes", "in no step"}},
		{"URL loads failed by step, share of loads (1h)", "percentunit", []string{
			"sum by (step) (increase(" + metric + "{" + selector + "}[1h])) / on() group_left clamp_min(sum (increase(urnetwork_url_probe_outcomes_total{" + selector + "}[1h])), 1)",
		}, []string{"passes included", "fleet-wide"}},
	} {
		panels := []testPanel{}
		for _, panel := range dashboard.Panels {
			if panel.Title == c.title {
				panels = append(panels, panel)
			}
		}
		if len(panels) != 1 {
			t.Fatalf("%d panels titled %q, want 1", len(panels), c.title)
		}
		panel := panels[0]
		if panel.GridPos.Y != rowY+1 {
			t.Errorf("panel %q sits at y=%d, want %d", c.title, panel.GridPos.Y, rowY+1)
		}
		if panel.FieldConfig.Defaults.Unit != c.unit {
			t.Errorf("panel %q shows %q, want %q", c.title, panel.FieldConfig.Defaults.Unit, c.unit)
		}
		if len(panel.Targets) != len(c.exprs) {
			t.Fatalf("panel %q reads %+v", c.title, panel.Targets)
		}
		for i, expr := range c.exprs {
			if panel.Targets[i].Expr != expr {
				t.Errorf("panel %q target %d reads %s, want %s", c.title, i, panel.Targets[i].Expr, expr)
			}
		}
		for _, word := range c.words {
			if !strings.Contains(panel.Description, word) {
				t.Errorf("panel %q does not say what %q means", c.title, word)
			}
		}
	}
}
