package grafana

// The 2026-12-17 audit of the providers, api, mcp and web analytics
// dashboards ran every panel's query against Main the way Grafana does. Each
// test here pins one failure it found, so the panel cannot break the same way
// again:
//   - web analytics: the page views left out ur.io, whose mmm service logs
//     them; two page-view panels grouped raw paths, more series than the 500
//     Loki answers in one query, and every load failed; the search terms
//     panel read a week of the whole taskworker stream (20 s);
//   - api: the contract users panel read a stats gauge from the api, which
//     never publishes it, and an alt panel charted a retired service;
//   - providers: two panels read the fleet snapshot no taskworker publishes,
//     and the answers-by-result-count panel read a day of a counter with
//     about 11,000 series and timed out at 30 s; two panels described
//     exclusion reasons the egress rules no longer report as live rules;
//   - api and mcp: the process panels drew resident memory in bytes on the
//     axis of CPU cores and goroutines, flattening every other series.

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// the panels of a dashboard document, rows' nested panels included, as
// generic maps, so fields the shared test struct does not model (interval,
// timeFrom, override matchers) can be read
func auditDashboardPanels(t *testing.T, name string) []map[string]any {
	t.Helper()
	body, err := dashboardsFs.ReadFile("dashboards/" + name)
	if err != nil {
		t.Fatal(err)
	}
	document := map[string]any{}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("%s: %s", name, err)
	}
	panels := []map[string]any{}
	var walk func(list []any)
	walk = func(list []any) {
		for _, item := range list {
			panel, ok := item.(map[string]any)
			if !ok {
				continue
			}
			panels = append(panels, panel)
			if nested, ok := panel["panels"].([]any); ok {
				walk(nested)
			}
		}
	}
	top, _ := document["panels"].([]any)
	walk(top)
	return panels
}

type auditTarget struct {
	RefId   string
	Expr    string
	Instant bool
}

func auditPanelTargets(panel map[string]any) []auditTarget {
	targets := []auditTarget{}
	list, _ := panel["targets"].([]any)
	for _, item := range list {
		target, ok := item.(map[string]any)
		if !ok {
			continue
		}
		refId, _ := target["refId"].(string)
		expr, _ := target["expr"].(string)
		instant, _ := target["instant"].(bool)
		targets = append(targets, auditTarget{RefId: refId, Expr: expr, Instant: instant})
	}
	return targets
}

func auditPanelString(panel map[string]any, key string) string {
	value, _ := panel[key].(string)
	return value
}

func auditPanelId(panel map[string]any) int {
	id, _ := panel["id"].(float64)
	return int(id)
}

// Both sites log the same web_page_view event: ur.io from the mmm service and
// ur.xyz from the web service. The page-view panels read only the web
// service, so they missed ur.io, about seven in eight views in the week to
// 2026-12-17. Loki answers at most 500 series per query (max_query_series),
// and a sharded query counts the series of its inner aggregation: the two
// sites show more distinct paths in a day than that, so the panels that
// grouped views by path, or by path and region, failed on every load. The
// time series and the ranking group by site section, a bounded set, with each
// language prefix folded into the page it translates; the time series counts
// clock hours; no page-view query groups by the raw path.
func TestWebAnalyticsPageViewQueriesStayUnderLokiSeriesLimit(t *testing.T) {
	const streams = `{env="$env",service=~"web|mmm"}`
	const section = "| label_format page=`{{ regexReplaceAll \"^/(ar|de|es|ru|zh)(/|$)\" .path \"/\" }}` | label_format section=`{{ or (regexReplaceAll \"/.*\" (trimPrefix \"/\" .page) \"\") \"home\" }}`"
	rawPathGrouping := regexp.MustCompile(`by \(([^)]*\b)?path\b`)
	pageViewQueries := 0
	for _, panel := range auditDashboardPanels(t, "web-analytics.json") {
		for _, target := range auditPanelTargets(panel) {
			if !strings.Contains(target.Expr, `event="web_page_view"`) {
				continue
			}
			pageViewQueries += 1
			title := auditPanelString(panel, "title")
			if !strings.Contains(target.Expr, streams) {
				t.Errorf("web analytics panel %q does not read both sites' page views from %s: %s", title, streams, target.Expr)
			}
			if rawPathGrouping.MatchString(target.Expr) {
				t.Errorf("web analytics panel %q groups page views by the raw path, past Loki's series limit: %s", title, target.Expr)
			}
			if strings.Contains(target.Expr, "by (section)") && !strings.Contains(target.Expr, section) {
				t.Errorf("web analytics panel %q groups by a section it does not fold: %s", title, target.Expr)
			}
			if !target.Instant {
				if !strings.Contains(target.Expr, "sum by (section)") {
					t.Errorf("web analytics time series %q must group by the folded site section: %s", title, target.Expr)
				}
				if interval := auditPanelString(panel, "interval"); interval != "1h" {
					t.Errorf("web analytics time series %q counts views per hour, so its step must be 1h, not %q", title, interval)
				}
			}
		}
	}
	if pageViewQueries != 7 {
		t.Fatalf("web analytics has %d page-view queries, want 7", pageViewQueries)
	}
	for _, panel := range auditDashboardPanels(t, "web-analytics.json") {
		if auditPanelId(panel) != 7 {
			continue
		}
		targets := auditPanelTargets(panel)
		if len(targets) != 1 || !targets[0].Instant || !strings.Contains(targets[0].Expr, "topk(25, sum by (section) (") {
			t.Fatalf("web analytics top sections must rank the folded section at an instant: %+v", targets)
		}
		return
	}
	t.Fatal("web analytics top sections panel is missing")
}

// A Loki query that parses JSON reads every line of its stream unless a line
// filter drops the other events first. The search terms rows share the
// taskworker's stream, the busiest one, and a week of it took Loki over 20 s
// on 2026-12-17 (a day, under 10). Every JSON query filters lines by its event
// name before the parser, and the search terms panel reads one day.
func TestLokiJsonQueriesFilterLinesBeforeParsing(t *testing.T) {
	eventMatcher := regexp.MustCompile(`\| event="([a-z_]+)"`)
	jsonQueries := 0
	for _, name := range mustReadDashboardDir(t) {
		for _, panel := range auditDashboardPanels(t, name) {
			for _, target := range auditPanelTargets(panel) {
				head, _, parses := strings.Cut(target.Expr, "| json")
				if !parses {
					continue
				}
				jsonQueries += 1
				event := eventMatcher.FindStringSubmatch(target.Expr)
				if event == nil {
					t.Errorf("%s panel %q parses JSON without an event matcher: %s", name, auditPanelString(panel, "title"), target.Expr)
					continue
				}
				if !strings.Contains(head, `|= "`+event[1]+`"`) {
					t.Errorf("%s panel %q parses every line of its stream before matching %s: %s", name, auditPanelString(panel, "title"), event[1], target.Expr)
				}
			}
		}
	}
	if jsonQueries == 0 {
		t.Fatal("no dashboard parses JSON in Loki")
	}
	for _, panel := range auditDashboardPanels(t, "web-analytics.json") {
		if auditPanelId(panel) != 15 {
			continue
		}
		if timeFrom := auditPanelString(panel, "timeFrom"); timeFrom != "24h" {
			t.Fatalf("search terms read the taskworker stream over %q, want the last 24h", timeFrom)
		}
		return
	}
	t.Fatal("web analytics search terms panel is missing")
}

// The stats collector runs only in the taskworker (StartStatsCollector,
// controller/stats_collector.go), so a urnetwork_stats_ gauge read from any
// other service is always empty. The api's contract users panel read it from
// service="api" and showed no data.
func TestStatsCollectorGaugesAreReadFromTheTaskworker(t *testing.T) {
	statsSelector := regexp.MustCompile(`urnetwork_stats_[a-z0-9_]+\{[^}]*\}`)
	serviceMatcher := regexp.MustCompile(`service=~?"([^"]*)"`)
	read := false
	for _, name := range mustReadDashboardDir(t) {
		for _, panel := range auditDashboardPanels(t, name) {
			for _, target := range auditPanelTargets(panel) {
				for _, selector := range statsSelector.FindAllString(target.Expr, -1) {
					service := serviceMatcher.FindStringSubmatch(selector)
					if service == nil {
						continue
					}
					read = true
					if service[1] != "taskworker" {
						t.Errorf("%s panel %q reads a stats gauge from %q, which never publishes it: %s", name, auditPanelString(panel, "title"), service[1], selector)
					}
				}
			}
		}
	}
	if !read {
		t.Fatal("no dashboard reads a stats gauge with a service matcher")
	}
	for _, panel := range auditDashboardPanels(t, "api.json") {
		if auditPanelId(panel) != 15 {
			continue
		}
		targets := auditPanelTargets(panel)
		if len(targets) != 1 || targets[0].Expr != `max(urnetwork_stats_users_24h{env="$env",service="taskworker",instance!=""})` {
			t.Fatalf("api contract users must read the taskworkers' replicated gauge with max: %+v", targets)
		}
		return
	}
	t.Fatal("api contract users panel is missing")
}

// alt left the fleet on 2026-11-20 and its code was removed on 2026-11-23; a
// panel that selects only alt can show nothing.
func TestNoDashboardChartsTheRetiredAltService(t *testing.T) {
	for _, name := range mustReadDashboardDir(t) {
		for _, panel := range auditDashboardPanels(t, name) {
			for _, target := range auditPanelTargets(panel) {
				if strings.Contains(target.Expr, `service="alt"`) {
					t.Errorf("%s panel %q charts the retired alt service: %s", name, auditPanelString(panel, "title"), target.Expr)
				}
			}
		}
	}
}

// The fleet snapshot gauges (urnetwork_egress_probe_fleet_*) were published by
// refreshEgressProbeFleetMetrics, which nothing has called since the URL probes
// replaced the blackhole and full health runs on 2026-09-27: their snapshot
// timestamp stays 0, so the providers panels that read them, from a snapshot
// at most 15 minutes old, could only show no data.
func TestProvidersDashboardReadsNoUnpublishedFleetSnapshot(t *testing.T) {
	for _, panel := range auditDashboardPanels(t, "providers.json") {
		for _, target := range auditPanelTargets(panel) {
			if strings.Contains(target.Expr, "urnetwork_egress_probe_fleet_") {
				t.Errorf("providers panel %q reads the unpublished fleet snapshot: %s", auditPanelString(panel, "title"), target.Expr)
			}
		}
	}
}

// urnetwork_findproviders2_outcomes_total carries caller_country beside four
// other request labels, about 11,000 series on Main on 2026-12-17. A day of it
// at the providers dashboard's default range timed out at Grafana's 30 s
// limit; three hours answered in about 10 s. Without a recording rule, a panel
// that reads it shows at most the last three hours; one that reads its
// recorded series follows the dashboard range
// (TestHeavyPanelsReadTheirRecordedSeries).
func TestProvidersFindProviders2OutcomesPanelIsTimeBounded(t *testing.T) {
	const metric = "urnetwork_findproviders2_outcomes_total"
	found := false
	for _, panel := range auditDashboardPanels(t, "providers.json") {
		reads := false
		raw := false
		for _, target := range auditPanelTargets(panel) {
			if strings.Contains(target.Expr, metric) {
				reads = true
				raw = raw || !readsRecordedSeries(target.Expr)
			}
		}
		if !reads {
			continue
		}
		found = true
		if !raw {
			continue
		}
		timeFrom := auditPanelString(panel, "timeFrom")
		window, err := time.ParseDuration(timeFrom)
		if err != nil || window <= 0 || 3*time.Hour < window {
			t.Errorf("providers panel %q reads %s over the dashboard range; its timeFrom %q must bound it to at most 3h", auditPanelString(panel, "title"), metric, timeFrom)
		}
	}
	if !found {
		t.Fatalf("providers dashboard no longer reads %s", metric)
	}
}

// Resident memory in bytes, drawn on one axis with CPU cores and goroutines,
// flattens them to zero. The process panels give each unit its own axis.
func TestProcessPanelsGiveMemoryAndCpuTheirOwnUnits(t *testing.T) {
	for _, name := range []string{"api.json", "mcp.json"} {
		checked := 0
		for _, panel := range auditDashboardPanels(t, name) {
			targets := auditPanelTargets(panel)
			memoryRef := ""
			cpuRef := ""
			for _, target := range targets {
				if strings.Contains(target.Expr, "process_resident_memory_bytes") {
					memoryRef = target.RefId
				}
				if strings.Contains(target.Expr, "process_cpu_seconds_total") {
					cpuRef = target.RefId
				}
			}
			if memoryRef == "" || len(targets) < 2 {
				continue
			}
			checked += 1
			units := map[string]string{}
			fieldConfig, _ := panel["fieldConfig"].(map[string]any)
			overrides, _ := fieldConfig["overrides"].([]any)
			for _, item := range overrides {
				override, _ := item.(map[string]any)
				matcher, _ := override["matcher"].(map[string]any)
				if matcher["id"] != "byFrameRefID" {
					continue
				}
				refId, _ := matcher["options"].(string)
				properties, _ := override["properties"].([]any)
				for _, property := range properties {
					fields, _ := property.(map[string]any)
					if fields["id"] == "unit" {
						units[refId], _ = fields["value"].(string)
					}
				}
			}
			if units[memoryRef] != "bytes" {
				t.Errorf("%s panel %q draws resident memory without its bytes unit: %v", name, auditPanelString(panel, "title"), units)
			}
			if cpuRef != "" && units[cpuRef] != "suffix: cores" {
				t.Errorf("%s panel %q draws CPU cores without a unit of its own: %v", name, auditPanelString(panel, "title"), units)
			}
		}
		if checked == 0 {
			t.Errorf("%s has no process panel", name)
		}
	}
}

// The egress rules no longer report the blackhole and country reasons
// (ProviderExcludedReasons in model/egress_index.go), and the collector
// publishes both as 0. Their providers panels described live rules; a panel
// that reads either says in its title that it stays 0.
func TestProvidersLegacyExclusionReasonsSayTheyStayZero(t *testing.T) {
	legacy := 0
	for _, panel := range auditDashboardPanels(t, "providers.json") {
		for _, target := range auditPanelTargets(panel) {
			if !strings.Contains(target.Expr, `reason="blackhole"`) && !strings.Contains(target.Expr, `reason="country"`) {
				continue
			}
			legacy += 1
			if !strings.HasSuffix(auditPanelString(panel, "title"), "(legacy, stays 0)") {
				t.Errorf("providers panel %q reads a legacy exclusion reason without saying it stays 0", auditPanelString(panel, "title"))
			}
		}
	}
	if legacy != 2 {
		t.Fatalf("providers reads %d legacy exclusion reasons, want 2", legacy)
	}
}
