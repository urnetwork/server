package grafana

import (
	"strings"
	"testing"
)

// The full tests of URL turns (qualityprobe/egresshealth url_fulltest.go): how
// each part ends, where providers do not answer the app's speed test, which
// site of the downloads is at fault itself, and their speed and cost.
func TestEgressProbeDashboardChartsFullTests(t *testing.T) {
	dashboard := readTestDashboard(t, "egress-probes.json")
	const selector = `env="$env",service="taskworker",instance!=""`
	const tests = "urnetwork_url_probe_full_tests_total"
	const sites = "urnetwork_url_probe_downloads_by_site_total"
	const speed = "urnetwork_url_probe_download_bytes_per_second_bucket"
	speedTests := func(outcomes string) string {
		return "sum by (country) (increase(" + tests + "{" + selector + `,country=~"$country",test="speed_test",outcome` + outcomes + "}[6h]))"
	}
	downloads := func(outcomes string) string {
		return "sum by (download_host) (increase(" + sites + "{" + selector + `,outcome` + outcomes + "}[1h]))"
	}
	rowY := -1
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && strings.HasPrefix(panel.Title, "full tests of URL turns") {
			rowY = panel.GridPos.Y
		}
	}
	if rowY < 0 {
		t.Fatal("missing the full tests' row")
	}
	for _, c := range []struct {
		title string
		unit  string
		y     int
		exprs []string
		words []string
	}{
		{"full tests by part and outcome / min", "short", 1,
			[]string{"sum by (test, outcome) (rate(" + tests + "{" + selector + `,country=~"$country"}[$__rate_interval])) * 60`,
				"sum by (test, reason) (rate(urnetwork_url_probe_full_tests_not_tested_total{" + selector + "}[$__rate_interval])) * 60"},
			[]string{"no_file", "no_time", "turn_ended", "path_gone", "stalled", "one_piece", "measured", "failed", "refused_by_site", "not_tested", "served", "late", "refused", "no_answer", "broken", "url_probe_evidence.full_test"}},
		{"providers that answer the app's speed test, share by country (6h, 15 lowest)", "percentunit", 1,
			[]string{"bottomk(15, " + speedTests(`=~"served|late"`) + " / (" + speedTests(`!="not_tested"`) + " >= 20))"},
			[]string{"not_tested", "under 20 tests", "second try"}},
		{"downloads not measured by site, share (1h, top 15)", "percentunit", 9,
			[]string{"topk(15, " + downloads(`=~"failed|refused_by_site"`) + " / (" + downloads(`!="not_tested"`) + " >= 20))",
				"max by (download_host) (urnetwork_provider_download_site_at_rest{" + selector + "}) == 1"},
			[]string{"at 100 %", "for a day", "its day's bytes", "at random", "qualityprobe.yml downloads", "under 20 downloads"}},
		{"download speed p10 / p50 and bytes / s", "Bps", 9,
			[]string{
				"histogram_quantile(0.1, sum by (le) (increase(" + speed + "{" + selector + "}[1h])))",
				"histogram_quantile(0.5, sum by (le) (increase(" + speed + "{" + selector + "}[1h])))",
				"sum(rate(urnetwork_url_probe_download_bytes_total{" + selector + "}[$__rate_interval]))",
			},
			[]string{"slowest tenth", "far from the site"}},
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
		if panel.GridPos.Y != rowY+c.y {
			t.Errorf("panel %q sits at y=%d, want %d", c.title, panel.GridPos.Y, rowY+c.y)
		}
		if panel.FieldConfig.Defaults.Unit != c.unit {
			t.Errorf("panel %q shows %q, want %q", c.title, panel.FieldConfig.Defaults.Unit, c.unit)
		}
		if len(panel.Targets) != len(c.exprs) {
			t.Fatalf("panel %q has %d reads, want %d", c.title, len(panel.Targets), len(c.exprs))
		}
		for i, expr := range c.exprs {
			// a recorded read stands for the raw query it records
			if rawEquivalent(panel.Targets[i].Expr) != expr {
				t.Errorf("panel %q reads %s, want %s", c.title, panel.Targets[i].Expr, expr)
			}
		}
		for _, word := range c.words {
			if !strings.Contains(panel.Description, word) {
				t.Errorf("panel %q does not say what %q means", c.title, word)
			}
		}
	}
}
