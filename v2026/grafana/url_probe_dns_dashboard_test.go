package grafana

import (
	"strings"
	"testing"
)

// The resolver servers the URL turns' DNS phases try (qualityprobe/egresshealth
// url_dns.go): each server's attempts by outcome, and by country the share of
// each server's that failed, so one resolver failing for one country's exits
// reads apart from the exits failing.
func TestEgressProbeDashboardChartsUrlDnsByResolver(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	const metric = "urnetwork_url_probe_dns_attempts_total"
	const selector = `env="$env",service="taskworker",instance!="",country=~"$country"`
	const rowTitle = "URL DNS phases by resolver server"

	rowY := -1
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && panel.Title == rowTitle {
			rowY = panel.GridPos.Y
		}
	}
	if rowY < 0 {
		t.Fatalf("missing the row %q", rowTitle)
	}
	failed := "sum by (country, resolver) (increase(" + metric + "{" + selector + `,resolver!="none",outcome=~"timeout|reset|error"}[1h]))`
	tried := "sum by (country, resolver) (increase(" + metric + "{" + selector + `,resolver!="none"}[1h]))`
	for _, c := range []struct {
		title string
		unit  string
		expr  string
		words []string
	}{
		{"URL DNS attempts by resolver and outcome / min", "short",
			"sum by (resolver, outcome) (rate(" + metric + "{" + selector + "}[$__rate_interval])) * 60",
			[]string{"answer", "beaten", "timeout", "reset", "unsent", "error", "empty", "plain", "other", "none", "url_probe_evidence.dns"}},
		{"resolver failure share by country (1h, top 15)", "percentunit",
			"topk(15, " + failed + " / (" + tried + " >= 100))",
			[]string{"timeout, reset or error", "beaten", "unsent", "under 100 attempts"}},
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
		// a recorded read stands for the raw query it records
		if len(panel.Targets) != 1 || rawEquivalent(panel.Targets[0].Expr) != c.expr {
			t.Errorf("panel %q reads %+v, want %s", c.title, panel.Targets, c.expr)
		}
		for _, word := range c.words {
			if !strings.Contains(panel.Description, word) {
				t.Errorf("panel %q does not say what %q means", c.title, word)
			}
		}
	}
}
