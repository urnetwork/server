package grafana

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/computeservice"
)

// The signals, network stats, onboarding, subscriptions, campaigns and payment
// dashboards, audited panel by panel against Main's Mimir and Loki on
// 2026-12-17 (each query run the way its panel runs it, at the dashboard's
// default range and over one hour).
var signalsMoneyDashboards = []string{
	"signals.json",
	"public-traffic.json",
	"onboarding.json",
	"subscriptions.json",
	"campaigns.json",
	"crypto-pay.json",
	"gamma-pay.json",
}

// The fields of a panel and its queries that decide how much a query reads:
// the panel's minimum step, its relative time override, and each query's
// datasource, step and instant flag. The shared testPanel leaves them out.
type loadPanel struct {
	Type       string `json:"type"`
	Title      string `json:"title"`
	Interval   string `json:"interval"`
	TimeFrom   string `json:"timeFrom"`
	Datasource *struct {
		Type string `json:"type"`
	} `json:"datasource"`
	Options struct {
		GraphMode     string `json:"graphMode"`
		ReduceOptions struct {
			Calcs []string `json:"calcs"`
		} `json:"reduceOptions"`
	} `json:"options"`
	Targets []struct {
		Expr       string `json:"expr"`
		Interval   string `json:"interval"`
		Instant    bool   `json:"instant"`
		Range      *bool  `json:"range"`
		Datasource *struct {
			Type string `json:"type"`
		} `json:"datasource"`
	} `json:"targets"`
}

type loadDashboard struct {
	Time struct {
		From string `json:"from"`
	} `json:"time"`
	Templating struct {
		List []struct {
			Type  string `json:"type"`
			Query any    `json:"query"`
		} `json:"list"`
	} `json:"templating"`
	Panels []loadPanel `json:"panels"`
}

func readLoadDashboard(t *testing.T, name string) loadDashboard {
	t.Helper()
	body, err := dashboardsFs.ReadFile("dashboards/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var dashboard loadDashboard
	if err := json.Unmarshal(body, &dashboard); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return dashboard
}

// a grafana duration such as 15s, 1m, 5m, 1h or 1d
func grafanaDuration(t *testing.T, value string) time.Duration {
	t.Helper()
	value = strings.TrimPrefix(value, ">")
	if strings.HasSuffix(value, "d") {
		days, err := time.ParseDuration(strings.TrimSuffix(value, "d") + "h")
		if err != nil {
			t.Fatalf("duration %q: %v", value, err)
		}
		return 24 * days
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		t.Fatalf("duration %q: %v", value, err)
	}
	return duration
}

// The application metrics whose names a collector builds at run time, so the
// source inventory (string literals in the metric options) cannot see them:
// the name prefix and the file that builds each name from the prefix and a
// literal suffix.
var computedMetricFamilies = map[string]string{
	"urnetwork_message_pool_": "message_pool_metrics.go",
}

// The metrics a block of this server registers through the sidecar module,
// whose sources the inventory does not read. Each name is the module's own
// constant, so a rename there fails here too.
var moduleMetricNames = []string{
	computeservice.McpEnclavesCreatedMetric,
}

// Every urnetwork_ metric these dashboards query (and every query variable)
// is one the server registers, so a renamed or removed metric fails here
// instead of leaving a panel that silently shows no data. A computed-name
// family counts when its collector names the suffix.
func TestSignalsMoneyDashboardsQueryRegisteredMetrics(t *testing.T) {
	registered := registeredApplicationMetrics(t)
	histogramSeries := regexp.MustCompile(`_(bucket|sum|count)$`)
	known := func(metric string) bool {
		if slices.Contains(registered, metric) || slices.Contains(moduleMetricNames, metric) {
			return true
		}
		if base := histogramSeries.ReplaceAllString(metric, ""); base != metric && slices.Contains(registered, base) {
			return true
		}
		for prefix, file := range computedMetricFamilies {
			if !strings.HasPrefix(metric, prefix) {
				continue
			}
			source, err := os.ReadFile(filepath.Join("..", file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(source), `"`+strings.TrimPrefix(metric, prefix)+`"`) {
				return true
			}
		}
		return false
	}
	for _, name := range signalsMoneyDashboards {
		dashboard := readLoadDashboard(t, name)
		queries := []string{}
		for _, variable := range dashboard.Templating.List {
			if query, ok := variable.Query.(string); ok && variable.Type == "query" {
				queries = append(queries, query)
			}
		}
		for _, panel := range dashboard.Panels {
			for _, target := range panel.Targets {
				datasource := panel.Datasource
				if target.Datasource != nil {
					datasource = target.Datasource
				}
				// a loki query names log text, not metrics
				if datasource != nil && datasource.Type == "loki" {
					continue
				}
				queries = append(queries, target.Expr)
			}
		}
		for _, query := range queries {
			for _, metric := range metricNamePattern.FindAllString(query, -1) {
				if !known(metric) {
					t.Errorf("%s queries %s, which no server source registers: %s", name, metric, query)
				}
			}
		}
	}
}

// A stat panel that shows only its last value, with no sparkline, asks for
// that one value. The onboarding stats asked Mimir for a week of steps to keep
// the last one, and a series that ended still showed its last value: the
// tracker snapshot age kept the age it had when its series ended, where an
// instant query shows no data, as the panel's description says.
//
// One stat keeps its range query: the re-engagement episodes exist only on
// the taskworker that ran the nightly rollup, so after a restart only the
// range's last value still reads that rollup.
func TestSignalsMoneyStatPanelsWithoutSparklinesAreInstant(t *testing.T) {
	lastRunSeries := map[string]string{
		"onboarding.json": "re-engagement episodes in the results window",
	}
	for _, name := range signalsMoneyDashboards {
		for _, panel := range readLoadDashboard(t, name).Panels {
			if panel.Type != "stat" || panel.Options.GraphMode == "area" || lastRunSeries[name] == panel.Title {
				continue
			}
			for _, target := range panel.Targets {
				if !target.Instant || target.Range == nil || *target.Range {
					t.Errorf("%s stat %q draws no sparkline but runs a range query: %s", name, panel.Title, target.Expr)
				}
			}
		}
	}
}

// Only the taskworker that ran the daily App Store offer code top-up sets
// urnetwork_onboarding_apple_offer_codes_available; every other process that
// links the controller exports 0. The panels read the raw gauge, so the stat
// drew one value per process, all but one of them 0, and the time series
// drew a line per process for every process of the week, all named
// "available".
func TestOnboardingOfferCodePanelsReadTheTopUpValue(t *testing.T) {
	const want = `max(urnetwork_onboarding_apple_offer_codes_available{env="$env",service="taskworker"})`
	seen := 0
	for _, panel := range readLoadDashboard(t, "onboarding.json").Panels {
		for _, target := range panel.Targets {
			if !strings.Contains(target.Expr, "urnetwork_onboarding_apple_offer_codes_available") {
				continue
			}
			seen += 1
			if target.Expr != want {
				t.Errorf("onboarding %q reads %s, want %s", panel.Title, target.Expr, want)
			}
		}
	}
	if seen != 2 {
		t.Errorf("onboarding reads the offer code gauge in %d queries, want the stat and the time series", seen)
	}
}

// The panels that read the most series or the longest windows set a minimum
// step, so a range query evaluates and the browser draws a few hundred points
// per series, not one every 15 s. Measured on Main 2026-12-17 at the signals
// default (3 h): the 24-hour would-refuse count re-read a day of samples at
// each of 540 steps and took 6.9 s (2.3 s at a 5-minute step); the JWT state
// query panel returned 117,000 points (39,000 at a 1-minute step), though its
// time is the read of its tens of thousands of series, about 12 s either way.
// A one-minute step is the push interval's rate window with room; the hourly
// and daily windows of sessions sampled every 15 minutes need no finer step
// than five minutes. The onboarding share reads 6-hour windows across a week.
func TestSignalsMoneyHeavyPanelsSetAMinimumStep(t *testing.T) {
	type heavy struct {
		dashboard string
		title     string
		minimum   time.Duration
	}
	for _, h := range []heavy{
		{"signals.json", "JWT state queries / s by caller and verdict", time.Minute},
		{"signals.json", "remembered credential refusals", time.Minute},
		{"signals.json", "unchecked share of tagged credential checks by service", time.Minute},
		{"signals.json", "would-refuse new sessions in the last 24 hours by kind and cap", 5 * time.Minute},
		{"signals.json", "networks above each live-session level (per sample pass)", 5 * time.Minute},
		{"signals.json", "live sessions per network: p50, p99, p99.9", 5 * time.Minute},
		{"signals.json", "jwt verifications by algorithm and kid / s", time.Minute},
		{"signals.json", "classical tokens not swapped for HS512, by app / s", time.Minute},
		{"onboarding.json", "rejected share by platform, last 6 h", 15 * time.Minute},
	} {
		found := false
		for _, panel := range readLoadDashboard(t, h.dashboard).Panels {
			if panel.Title != h.title {
				continue
			}
			found = true
			if panel.Interval == "" || grafanaDuration(t, panel.Interval) < h.minimum {
				t.Errorf("%s %q steps at %q, want at least %s", h.dashboard, h.title, panel.Interval, h.minimum)
			}
		}
		if !found {
			t.Errorf("%s has no panel %q", h.dashboard, h.title)
		}
	}
}

// The signals log panels count classes of lines across every service's logs,
// more than a gigabyte an hour on Main (2026-12-17), so each query is a full
// scan.
//   - Grafana's own logs are left out: Loki and Grafana log the text of every
//     query they run, so each class counted the board's own queries.
//   - A line filter regex is a literal alternation (Loki turns it into
//     substring matches), has a literal prefix (Go's regexp skips to it), or
//     follows a literal filter that narrows the lines it sees. The panic
//     class's regex had none of these and took 25.5 s for one hour, timing
//     out at the board's 3-hour default; behind its literal filter it took 3 s.
//   - The panel steps at least its counting window, so each line is counted
//     once per point and the lines/min axis is exact.
func TestSignalsLogPanelsSkipGrafanaEchoAndRegexScans(t *testing.T) {
	lineFilter := regexp.MustCompile("(\\|=|\\|~|!=|!~)\\s*(`[^`]*`|\"(?:[^\"\\\\]|\\\\.)*\")")
	countWindow := regexp.MustCompile(`count_over_time\(.*\[(\d+[smhd])\]\)`)
	literalAlternation := func(pattern string) bool {
		parsed, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			t.Fatalf("line filter %q: %v", pattern, err)
		}
		parsed = parsed.Simplify()
		if parsed.Op == syntax.OpLiteral {
			return true
		}
		if parsed.Op != syntax.OpAlternate {
			return false
		}
		for _, sub := range parsed.Sub {
			if sub.Op != syntax.OpLiteral {
				return false
			}
		}
		return true
	}
	logPanels := 0
	for _, panel := range readLoadDashboard(t, "signals.json").Panels {
		if panel.Datasource == nil || panel.Datasource.Type != "loki" {
			continue
		}
		logPanels += 1
		for _, target := range panel.Targets {
			if !strings.Contains(target.Expr, `{env="$env",service!="grafana"}`) {
				t.Errorf("%q counts Grafana's own query logs: %s", panel.Title, target.Expr)
			}
			narrowed := false
			for _, match := range lineFilter.FindAllStringSubmatch(target.Expr, -1) {
				pattern := match[2][1 : len(match[2])-1]
				if strings.HasPrefix(match[2], `"`) {
					unquoted, err := strconv.Unquote(match[2])
					if err != nil {
						t.Fatalf("%q filter %s: %v", panel.Title, match[2], err)
					}
					pattern = unquoted
				}
				switch match[1] {
				case "|=":
					narrowed = true
				case "|~":
					prefix, _ := regexp.MustCompile(pattern).LiteralPrefix()
					if literalAlternation(pattern) {
						narrowed = true
					} else if prefix == "" && !narrowed {
						t.Errorf("%q runs regex %q over every line, with no literal to narrow it: %s", panel.Title, pattern, target.Expr)
					}
				}
			}
			window := countWindow.FindStringSubmatch(target.Expr)
			if window == nil {
				t.Errorf("%q is not a count of lines: %s", panel.Title, target.Expr)
				continue
			}
			if panel.Interval == "" || grafanaDuration(t, panel.Interval) < grafanaDuration(t, window[1]) {
				t.Errorf("%q steps at %q, finer than its %s count window", panel.Title, panel.Interval, window[1])
			}
		}
	}
	if logPanels != 5 {
		t.Errorf("signals has %d log panels, want the page, warn, contract, novel and Redis dial panels", logPanels)
	}
}
