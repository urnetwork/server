// Synthetic Mimir evaluations exercise the API idempotency signal through its
// public Run. No Mimir is read, and the routes are the evaluation's own: the
// signal keeps no route set.
package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

var httpIdempotencyFixtureNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// The router's results, as the metric's contract names them
// (TestHttpIdempotencyReadsEveryResultTheRouterCounts reads the router's own).
var httpIdempotencyFixtureResults = []string{
	"claimed", "replayed", "in_progress", "key_reused", "unrecorded", "unavailable",
	"recorded", "record_failed", "released", "release_failed", "not_retained",
	"invalid_key", "uncredentialed", "outcome_unknown",
}

const (
	httpIdempotencyFixtureVerifySend = "POST ^/auth/verify-send$"
	httpIdempotencyFixtureAuthClient = "POST ^/network/auth-client$"
	httpIdempotencyFixtureRedeem     = "POST ^/subscription/redeem-balance-code$"
	// a route no route set names
	httpIdempotencyFixtureSynthetic = "POST ^/synthetic/opted-in$"
)

// One synthetic route: its counts by result over each window, and the age of
// its newest sample. A result left out of a window is absent from the
// evaluation.
type httpIdempotencyFixtureRoute struct {
	route                 string
	store                 string
	rangeResultCounts     map[string]float64
	longRangeResultCounts map[string]float64
	newestSampleAge       time.Duration
	newestSampleMissing   bool
}

// A route whose results are zero but those given over the short window, and
// four times those over the hour.
func httpIdempotencyFixtureRouteOf(route string, store string, rangeResultCounts map[string]float64) *httpIdempotencyFixtureRoute {
	fixture := &httpIdempotencyFixtureRoute{
		route: route, store: store, newestSampleAge: 20 * time.Second,
		rangeResultCounts: map[string]float64{}, longRangeResultCounts: map[string]float64{},
	}
	for _, result := range httpIdempotencyFixtureResults {
		fixture.rangeResultCounts[result] = rangeResultCounts[result]
		fixture.longRangeResultCounts[result] = 4 * rangeResultCounts[result]
	}
	return fixture
}

// Today's three opted-in routes in a healthy shape, and an idle synthetic
// route.
func httpIdempotencyHealthyFixture() []*httpIdempotencyFixtureRoute {
	return []*httpIdempotencyFixtureRoute{
		httpIdempotencyFixtureRouteOf(httpIdempotencyFixtureVerifySend, "redis", map[string]float64{
			"claimed": 900, "recorded": 880, "released": 20, "replayed": 9, "in_progress": 1,
		}),
		httpIdempotencyFixtureRouteOf(httpIdempotencyFixtureAuthClient, "redis", map[string]float64{
			"claimed": 84000, "recorded": 83850, "released": 150, "replayed": 420, "in_progress": 12,
			"unrecorded": 3, "uncredentialed": 60,
		}),
		httpIdempotencyFixtureRouteOf(httpIdempotencyFixtureRedeem, "pg", map[string]float64{
			"claimed": 12, "recorded": 11, "released": 1, "replayed": 2,
		}),
		httpIdempotencyFixtureRouteOf(httpIdempotencyFixtureSynthetic, "redis", nil),
	}
}

// The fixture route with the route id, which a test changes in place.
func httpIdempotencyFixtureRouteNamed(t *testing.T, routes []*httpIdempotencyFixtureRoute, route string) *httpIdempotencyFixtureRoute {
	t.Helper()
	for _, fixture := range routes {
		if fixture.route == route {
			return fixture
		}
	}
	t.Fatalf("no fixture route %s", route)
	return nil
}

// One series of the evaluation.
func httpIdempotencyRawSeries(labels map[string]string, evaluatedAt time.Time, value string) map[string]any {
	return map[string]any{
		"metric": labels,
		"value":  []any{float64(evaluatedAt.Unix()), value},
	}
}

// The evaluation of routes, as the probe's query returns it.
func httpIdempotencyFixtureSeries(routes []*httpIdempotencyFixtureRoute) []map[string]any {
	series := []map[string]any{}
	for _, fixture := range routes {
		for _, part := range []struct {
			name         string
			resultCounts map[string]float64
		}{
			{name: "range", resultCounts: fixture.rangeResultCounts},
			{name: "long_range", resultCounts: fixture.longRangeResultCounts},
		} {
			for result, count := range part.resultCounts {
				series = append(series, httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": part.name, "route": fixture.route, "store": fixture.store, "result": result},
					httpIdempotencyFixtureNow, strconv.FormatFloat(count, 'g', -1, 64),
				))
			}
		}
		if !fixture.newestSampleMissing {
			newestSample := float64(httpIdempotencyFixtureNow.Add(-fixture.newestSampleAge).UnixMilli()) / 1000
			series = append(series, httpIdempotencyRawSeries(
				map[string]string{"monitor_metric": "newest_sample", "route": fixture.route, "store": fixture.store},
				httpIdempotencyFixtureNow, strconv.FormatFloat(newestSample, 'f', 3, 64),
			))
		}
	}
	return series
}

// A successful Mimir vector answer holding series.
func httpIdempotencyPayload(t *testing.T, series []map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "vector", "result": series},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

// Runs the signal with settings over payload, and returns the commands it ran
// with its alerts.
func runHttpIdempotencyPayload(t *testing.T, settings *HttpIdempotencySignalSettings, payload string) ([]Alert, []string) {
	t.Helper()
	commands := []string{}
	source := &syntheticSource{hostFn: func(host HostSettings, command string) (string, error) {
		commands = append(commands, command)
		return payload, nil
	}}
	signalSettings := syntheticSettings(source)
	signalSettings.Now = func() time.Time { return httpIdempotencyFixtureNow }
	signalSettings.Hosts = append(signalSettings.Hosts, HostSettings{Name: "metrics-1", Roles: []string{"services"}})
	alerts, err := NewHttpIdempotencySignalWithSettings(settings).Run(context.Background(), signalSettings)
	if err != nil {
		t.Fatal(err)
	}
	return alerts, commands
}

// Runs the signal with the default settings over the routes' evaluation.
func runHttpIdempotencyRoutes(t *testing.T, routes []*httpIdempotencyFixtureRoute) []Alert {
	t.Helper()
	alerts, _ := runHttpIdempotencyPayload(t, DefaultHttpIdempotencySignalSettings(), httpIdempotencyPayload(t, httpIdempotencyFixtureSeries(routes)))
	return alerts
}

// The classes the alerts raise, and how many of each.
func httpIdempotencyAlertClasses(alerts []Alert) map[string]int {
	classes := map[string]int{}
	for _, alert := range alerts {
		classes[alert.Class]++
	}
	return classes
}

// Checks that alerts raise exactly the classes wanted, once each, for the
// environment's one target.
func requireHttpIdempotencyClasses(t *testing.T, name string, alerts []Alert, wanted ...string) {
	t.Helper()
	classes := httpIdempotencyAlertClasses(alerts)
	if len(classes) != len(wanted) {
		t.Fatalf("%s raised %v, want %v", name, classes, wanted)
	}
	for _, class := range wanted {
		if classes[class] != 1 {
			t.Fatalf("%s raised %v, want %s once", name, classes, class)
		}
	}
	for _, alert := range alerts {
		if alert.Target != "synthetic/http-idempotency" || alert.Frame != "" {
			t.Fatalf("%s raised %s for target %q frame %q, want the environment's one target", name, alert.Class, alert.Target, alert.Frame)
		}
	}
}

// The registry runs the signal once, under its catalog number and cadence.
func TestHttpIdempotencyRegistered(t *testing.T) {
	found := 0
	for _, signal := range NewSignals() {
		if signal.Key() != "http-idempotency" {
			continue
		}
		found++
		if signal.Number() != "25.6" || signal.Cadence() != 5*time.Minute || signal.ID() != "mimir/http-idempotency" {
			t.Fatal("the API idempotency signal lost its catalog identity or cadence")
		}
	}
	if found != 1 {
		t.Fatal("the §25.6 API idempotency signal is not registered")
	}
}

// Each call returns a new, valid instance, and a zero line is invalid.
func TestHttpIdempotencyDefaultSettings(t *testing.T) {
	first := DefaultHttpIdempotencySignalSettings()
	second := DefaultHttpIdempotencySignalSettings()
	if first == second || !first.valid() {
		t.Fatal("the defaults are shared or invalid")
	}
	first.StoreFailureShare = 0
	if first.valid() || !second.valid() {
		t.Fatal("a zero line is valid, or one instance changed another")
	}
}

// One evaluation reads every exported route by route, store and result over
// both windows, and each route's newest sample, at the monitor's clock. No
// route is named.
func TestHttpIdempotencyQueryReadsEveryExportedRoute(t *testing.T) {
	_, commands := runHttpIdempotencyPayload(t, DefaultHttpIdempotencySignalSettings(),
		httpIdempotencyPayload(t, httpIdempotencyFixtureSeries(httpIdempotencyHealthyFixture())))
	if len(commands) != 1 {
		t.Fatalf("the signal ran %d commands, want one query", len(commands))
	}
	command := commands[0]
	for _, want := range []string{"curl -fsS --max-time 15 --max-filesize 4194304 ", "&time=" + strconv.FormatInt(httpIdempotencyFixtureNow.Unix(), 10) + "'"} {
		if !strings.Contains(command, want) {
			t.Fatalf("the command misses %q: %s", want, command)
		}
	}
	start := strings.Index(command, "query=")
	end := strings.Index(command, "&time=")
	if start < 0 || end < start {
		t.Fatalf("the command has no query: %s", command)
	}
	query, err := url.QueryUnescape(command[start+len("query=") : end])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`sum by (route,store,result) (increase(urnetwork_http_idempotency_requests_total{env="synthetic"}[15m]))`,
		`sum by (route,store,result) (increase(urnetwork_http_idempotency_requests_total{env="synthetic"}[1h]))`,
		`max by (route,store) (timestamp(urnetwork_http_idempotency_requests_total{env="synthetic"}))`,
		`"monitor_metric","range"`, `"monitor_metric","long_range"`, `"monitor_metric","newest_sample"`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("the query misses %q: %s", want, query)
		}
	}
	for _, unwanted := range []string{"route=", "route!", "auth-client", "redeem-balance-code", "verify-send"} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("the query names routes (%q): %s", unwanted, query)
		}
	}
}

// A healthy fleet raises nothing: client resends replayed, a few in progress,
// a few unrecorded and uncredentialed requests, a route with no keyed
// requests, and a route no route set names.
func TestHttpIdempotencyHealthy(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	if alerts := runHttpIdempotencyRoutes(t, routes); len(alerts) != 0 {
		t.Fatalf("a healthy fleet raised %v", httpIdempotencyAlertClasses(alerts))
	}
	routes = append(routes, httpIdempotencyFixtureRouteOf("POST ^/synthetic/another-route$", "pg", map[string]float64{
		"claimed": 40, "recorded": 40, "replayed": 1,
	}))
	if alerts := runHttpIdempotencyRoutes(t, routes); len(alerts) != 0 {
		t.Fatalf("a route added to the fleet raised %v", httpIdempotencyAlertClasses(alerts))
	}
}

// Requests that ran without a working record raise at the share and floor
// lines, on a Redis or a Postgres route, and not under either.
func TestHttpIdempotencyStoreFailing(t *testing.T) {
	cases := []struct {
		name   string
		route  string
		counts map[string]float64
		raised bool
	}{
		{name: "unrecorded at 1.0%", route: httpIdempotencyFixtureAuthClient, counts: map[string]float64{"unrecorded": 850}, raised: true},
		{name: "unrecorded at 0.99%", route: httpIdempotencyFixtureAuthClient, counts: map[string]float64{"unrecorded": 840}, raised: false},
		{name: "release failures at 1.1%", route: httpIdempotencyFixtureVerifySend, counts: map[string]float64{"release_failed": 10}, raised: true},
		{name: "five record failures on pg", route: httpIdempotencyFixtureRedeem, counts: map[string]float64{"record_failed": 5}, raised: true},
		{name: "four record failures on pg", route: httpIdempotencyFixtureRedeem, counts: map[string]float64{"record_failed": 4}, raised: false},
	}
	for _, c := range cases {
		routes := httpIdempotencyHealthyFixture()
		fixture := httpIdempotencyFixtureRouteNamed(t, routes, c.route)
		for result, count := range c.counts {
			fixture.rangeResultCounts[result] = count
		}
		alerts := runHttpIdempotencyRoutes(t, routes)
		if !c.raised {
			requireHttpIdempotencyClasses(t, c.name, alerts)
			continue
		}
		requireHttpIdempotencyClasses(t, c.name, alerts, "http-idempotency-store-failing")
		alert := requireAlertClass(t, alerts, "http-idempotency-store-failing")
		if alert.Sustain != 2 || alert.Severity != SeverityWarn {
			t.Fatalf("%s: sustain %d severity %s, want 2 and warn", c.name, alert.Sustain, alert.Severity)
		}
		for _, want := range []string{"routes_over=1/4", "route=" + strconv.Quote(c.route), "window=15m", "SIGNALS.md §25.6"} {
			if !strings.Contains(alert.Markdown(), want) {
				t.Fatalf("%s: the alert misses %q:\n%s", c.name, want, alert.Markdown())
			}
		}
	}
}

// Any refusal because the store was unavailable raises at once.
func TestHttpIdempotencyStoreUnavailable(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureRedeem).rangeResultCounts["unavailable"] = 1
	alerts := runHttpIdempotencyRoutes(t, routes)
	requireHttpIdempotencyClasses(t, "one refusal", alerts, "http-idempotency-store-unavailable")
	alert := requireAlertClass(t, alerts, "http-idempotency-store-unavailable")
	if alert.Sustain != 1 {
		t.Fatalf("a refusal waits %d cadences, want 1", alert.Sustain)
	}
	if want := "route=" + strconv.Quote(httpIdempotencyFixtureRedeem) + " store=pg unavailable=1 keyed=15"; !strings.Contains(alert.Observed, want) {
		t.Fatalf("the alert misses %q: %s", want, alert.Observed)
	}
}

// Repeats answered in progress raise at the share and floor lines, and not
// under either.
func TestHttpIdempotencyInProgressHigh(t *testing.T) {
	cases := []struct {
		name       string
		route      string
		inProgress float64
		raised     bool
	}{
		{name: "2.02% of claims", route: httpIdempotencyFixtureAuthClient, inProgress: 1700, raised: true},
		{name: "1.96% of claims", route: httpIdempotencyFixtureAuthClient, inProgress: 1650, raised: false},
		{name: "ten on a quiet route", route: httpIdempotencyFixtureRedeem, inProgress: 10, raised: true},
		{name: "nine on a quiet route", route: httpIdempotencyFixtureRedeem, inProgress: 9, raised: false},
	}
	for _, c := range cases {
		routes := httpIdempotencyHealthyFixture()
		httpIdempotencyFixtureRouteNamed(t, routes, c.route).rangeResultCounts["in_progress"] = c.inProgress
		alerts := runHttpIdempotencyRoutes(t, routes)
		if !c.raised {
			requireHttpIdempotencyClasses(t, c.name, alerts)
			continue
		}
		requireHttpIdempotencyClasses(t, c.name, alerts, "http-idempotency-in-progress-high")
		alert := requireAlertClass(t, alerts, "http-idempotency-in-progress-high")
		if want := fmt.Sprintf("route=%q", c.route); alert.Sustain != 2 || !strings.Contains(alert.Observed, want) {
			t.Fatalf("%s: sustain %d, observed %s, want 2 and %s", c.name, alert.Sustain, alert.Observed, want)
		}
	}
}

// Misused keys raise at the floor over the hour, and not under it.
func TestHttpIdempotencyKeyMisuse(t *testing.T) {
	for _, c := range []struct {
		keyReused  float64
		invalidKey float64
		raised     bool
	}{
		{keyReused: 6, invalidKey: 4, raised: true},
		{keyReused: 5, invalidKey: 4, raised: false},
		{keyReused: 0, invalidKey: 10, raised: true},
	} {
		name := fmt.Sprintf("%.0f reused and %.0f invalid keys", c.keyReused, c.invalidKey)
		routes := httpIdempotencyHealthyFixture()
		fixture := httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient)
		fixture.longRangeResultCounts["key_reused"] = c.keyReused
		fixture.longRangeResultCounts["invalid_key"] = c.invalidKey
		alerts := runHttpIdempotencyRoutes(t, routes)
		if !c.raised {
			requireHttpIdempotencyClasses(t, name, alerts)
			continue
		}
		requireHttpIdempotencyClasses(t, name, alerts, "http-idempotency-key-misuse")
		alert := requireAlertClass(t, alerts, "http-idempotency-key-misuse")
		if want := fmt.Sprintf("key_reused=%.0f invalid_key=%.0f", c.keyReused, c.invalidKey); alert.Sustain != 2 || !strings.Contains(alert.Observed, want) || !strings.Contains(alert.Observed, "window=1h") {
			t.Fatalf("%s: sustain %d, observed %s, want 2, %s and the hour", name, alert.Sustain, alert.Observed, want)
		}
	}
}

// Any final answer recorded without its body raises at once.
func TestHttpIdempotencyAnswerNotRetained(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureVerifySend).longRangeResultCounts["not_retained"] = 1
	alerts := runHttpIdempotencyRoutes(t, routes)
	requireHttpIdempotencyClasses(t, "one answer without its body", alerts, "http-idempotency-answer-not-retained")
	alert := requireAlertClass(t, alerts, "http-idempotency-answer-not-retained")
	if want := "route=" + strconv.Quote(httpIdempotencyFixtureVerifySend) + " store=redis not_retained=1"; alert.Sustain != 1 || !strings.Contains(alert.Observed, want) {
		t.Fatalf("sustain %d, observed %s, want 1 and %s", alert.Sustain, alert.Observed, want)
	}
}

// Any repeat answered that its outcome is unknown raises at once: a money
// operation that failed without its customer knowing whether it ran.
func TestHttpIdempotencyOutcomeUnknown(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	fixture := httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureRedeem)
	fixture.longRangeResultCounts["outcome_unknown"] = 1
	fixture.longRangeResultCounts["record_failed"] = 1
	alerts := runHttpIdempotencyRoutes(t, routes)
	requireHttpIdempotencyClasses(t, "one outcome unknown", alerts, "http-idempotency-outcome-unknown")
	alert := requireAlertClass(t, alerts, "http-idempotency-outcome-unknown")
	want := "route=" + strconv.Quote(httpIdempotencyFixtureRedeem) + " store=pg outcome_unknown=1 claimed=48 record_failed=1"
	if alert.Sustain != 1 || !strings.Contains(alert.Observed, want) || !strings.Contains(alert.Observed, "window=1h") {
		t.Fatalf("sustain %d, observed %s, want 1, %s and the hour", alert.Sustain, alert.Observed, want)
	}
}

// Every route over a line raises one alert for the environment, which counts
// them and names the worst first, up to WorstRouteCount.
func TestHttpIdempotencyRaisesOneAlertNamingTheWorstRoutes(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureSynthetic).rangeResultCounts["unrecorded"] = 5
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureRedeem).rangeResultCounts["record_failed"] = 6
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureVerifySend).rangeResultCounts["unrecorded"] = 100
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).rangeResultCounts["unrecorded"] = 1000
	alerts := runHttpIdempotencyRoutes(t, routes)
	requireHttpIdempotencyClasses(t, "four failing routes", alerts, "http-idempotency-store-failing")
	observed := requireAlertClass(t, alerts, "http-idempotency-store-failing").Observed
	if !strings.Contains(observed, "routes_over=4/4") {
		t.Fatalf("the alert does not count four routes: %s", observed)
	}
	previous := -1
	for _, route := range []string{httpIdempotencyFixtureSynthetic, httpIdempotencyFixtureRedeem, httpIdempotencyFixtureVerifySend} {
		index := strings.Index(observed, "route="+strconv.Quote(route))
		if index <= previous {
			t.Fatalf("the alert does not name %s after the worse routes: %s", route, observed)
		}
		previous = index
	}
	if strings.Contains(observed, httpIdempotencyFixtureAuthClient) {
		t.Fatalf("the alert names a fourth route: %s", observed)
	}
}

// Every window and line is read from the settings.
func TestHttpIdempotencyThresholdsComeFromSettings(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).rangeResultCounts["unrecorded"] = 1000
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureVerifySend).rangeResultCounts["unrecorded"] = 100
	payload := httpIdempotencyPayload(t, httpIdempotencyFixtureSeries(routes))

	settings := DefaultHttpIdempotencySignalSettings()
	settings.StoreFailureShare = 0.5
	if alerts, _ := runHttpIdempotencyPayload(t, settings, payload); len(alerts) != 0 {
		t.Fatalf("a raised share line raised %v", httpIdempotencyAlertClasses(alerts))
	}

	settings = DefaultHttpIdempotencySignalSettings()
	settings.WorstRouteCount = 1
	settings.Range = 30 * time.Minute
	settings.LongRange = 2 * time.Hour
	alerts, commands := runHttpIdempotencyPayload(t, settings, payload)
	observed := requireAlertClass(t, alerts, "http-idempotency-store-failing").Observed
	if !strings.Contains(observed, "routes_over=2/4") || strings.Contains(observed, httpIdempotencyFixtureAuthClient) || !strings.Contains(observed, "window=30m") {
		t.Fatalf("one route named over 30m, got %s", observed)
	}
	for _, want := range []string{url.QueryEscape("[30m]"), url.QueryEscape("[2h]")} {
		if !strings.Contains(commands[0], want) {
			t.Fatalf("the query misses %s: %s", want, commands[0])
		}
	}
}

// Missing, partial, stale, duplicate or invalid parts, labels outside the
// contract and an invalid policy are unobservable, not zeros.
func TestHttpIdempotencyUnobservable(t *testing.T) {
	cases := []struct {
		name     string
		change   func(routes []*httpIdempotencyFixtureRoute, settings *HttpIdempotencySignalSettings) []map[string]any
		reason   string
		queried  bool
		mentions string
	}{
		{
			name: "no series", reason: "no_series", queried: true,
			change: func([]*httpIdempotencyFixtureRoute, *HttpIdempotencySignalSettings) []map[string]any {
				return []map[string]any{}
			},
		},
		{
			name: "a missing result", reason: "incomplete_route", queried: true, mentions: "incomplete_routes=[" + strconv.Quote(httpIdempotencyFixtureAuthClient) + "/redis]",
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				delete(httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).rangeResultCounts, "release_failed")
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "a stale route", reason: "stale_route", queried: true, mentions: "stale_routes=[" + strconv.Quote(httpIdempotencyFixtureRedeem) + "/pg]",
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureRedeem).newestSampleAge = 3 * time.Minute
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "a route without its newest sample", reason: "stale_route", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureSynthetic).newestSampleMissing = true
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "a duplicate count", reason: "duplicate_metric", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "range", "route": httpIdempotencyFixtureRedeem, "store": "pg", "result": "claimed"},
					httpIdempotencyFixtureNow, "0"))
			},
		},
		{
			name: "an unknown result", reason: "unknown_result", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "range", "route": httpIdempotencyFixtureRedeem, "store": "pg", "result": "synthetic_result"},
					httpIdempotencyFixtureNow, "0"))
			},
		},
		{
			name: "an unknown store", reason: "unknown_store", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyFixtureSeries([]*httpIdempotencyFixtureRoute{
					httpIdempotencyFixtureRouteOf("POST ^/synthetic/third-store$", "synthetic-store", nil),
				})...)
			},
		},
		{
			name: "an unknown part", reason: "unknown_metric_part", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "synthetic_part", "route": httpIdempotencyFixtureRedeem, "store": "pg"},
					httpIdempotencyFixtureNow, "0"))
			},
		},
		{
			name: "a process label", reason: "unexpected_labels", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "range", "route": httpIdempotencyFixtureRedeem, "store": "pg", "result": "claimed", "instance": "synthetic-instance-7f3a"},
					httpIdempotencyFixtureNow, "0"))
			},
		},
		{
			name: "a series without its route", reason: "unlabeled_series", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "range", "store": "pg", "result": "claimed"},
					httpIdempotencyFixtureNow, "0"))
			},
		},
		{
			name: "a count that is not a number", reason: "invalid_or_stale_metric", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).rangeResultCounts["unrecorded"] = math.NaN()
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "a negative count", reason: "invalid_or_stale_metric", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).longRangeResultCounts["key_reused"] = -1
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "an old evaluation", reason: "invalid_or_stale_metric", queried: true,
			change: func(routes []*httpIdempotencyFixtureRoute, _ *HttpIdempotencySignalSettings) []map[string]any {
				return append(httpIdempotencyFixtureSeries(routes[:3]), httpIdempotencyRawSeries(
					map[string]string{"monitor_metric": "newest_sample", "route": httpIdempotencyFixtureSynthetic, "store": "redis"},
					httpIdempotencyFixtureNow.Add(-time.Hour), strconv.FormatInt(httpIdempotencyFixtureNow.Unix(), 10)))
			},
		},
		{
			name: "more routes than the bound", reason: "too_many_routes", queried: true, mentions: "routes=0",
			change: func(routes []*httpIdempotencyFixtureRoute, settings *HttpIdempotencySignalSettings) []map[string]any {
				settings.MaxRouteCount = 3
				return httpIdempotencyFixtureSeries(routes)
			},
		},
		{
			name: "an invalid policy", reason: "invalid_policy", queried: false,
			change: func(routes []*httpIdempotencyFixtureRoute, settings *HttpIdempotencySignalSettings) []map[string]any {
				settings.LongRange = settings.Range - time.Minute
				return httpIdempotencyFixtureSeries(routes)
			},
		},
	}
	for _, c := range cases {
		settings := DefaultHttpIdempotencySignalSettings()
		series := c.change(httpIdempotencyHealthyFixture(), settings)
		alerts, commands := runHttpIdempotencyPayload(t, settings, httpIdempotencyPayload(t, series))
		requireHttpIdempotencyClasses(t, c.name, alerts, "http-idempotency-unobservable")
		alert := requireAlertClass(t, alerts, "http-idempotency-unobservable")
		if alert.Sustain != 2 || !strings.Contains(alert.Observed, c.reason) || !strings.Contains(alert.Observed, c.mentions) {
			t.Fatalf("%s: sustain %d, observed %s, want 2, %s and %q", c.name, alert.Sustain, alert.Observed, c.reason, c.mentions)
		}
		if (len(commands) == 1) != c.queried {
			t.Fatalf("%s: ran %d queries", c.name, len(commands))
		}
		requireAlertOmits(t, alert, "synthetic-instance-7f3a")
	}
}

// A route's complete counts prove its positive beside an unobservable read; a
// route whose counts are partial proves nothing.
func TestHttpIdempotencyProvenPositiveRaisesBesideUnobservable(t *testing.T) {
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient).newestSampleAge = 3 * time.Minute
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureRedeem).rangeResultCounts["unavailable"] = 2
	requireHttpIdempotencyClasses(t, "a refusal beside a stale route", runHttpIdempotencyRoutes(t, routes),
		"http-idempotency-unobservable", "http-idempotency-store-unavailable")

	routes = httpIdempotencyHealthyFixture()
	fixture := httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureAuthClient)
	fixture.rangeResultCounts["unrecorded"] = 5000
	delete(fixture.rangeResultCounts, "recorded")
	requireHttpIdempotencyClasses(t, "failures on a partial route", runHttpIdempotencyRoutes(t, routes), "http-idempotency-unobservable")
}

// A clear needs the whole read: a complete read clears every class, and a
// partial one clears none, so the notifier holds what it saw.
func TestHttpIdempotencyPartialReadClearsNothing(t *testing.T) {
	healthyClasses := func(routes []*httpIdempotencyFixtureRoute) map[string]bool {
		var response mimirInstantResponse
		if err := json.Unmarshal([]byte(httpIdempotencyPayload(t, httpIdempotencyFixtureSeries(routes))), &response); err != nil {
			t.Fatal(err)
		}
		settings := DefaultHttpIdempotencySignalSettings()
		frame := parseHttpIdempotencyFrame(response, httpIdempotencyFixtureNow, settings)
		classes := map[string]bool{}
		for _, finding := range httpIdempotencyFindings(frame, settings, "synthetic/http-idempotency", "metrics-1") {
			if finding.healthy {
				classes[finding.class] = true
			}
		}
		return classes
	}
	if classes := healthyClasses(httpIdempotencyHealthyFixture()); len(classes) != 7 {
		t.Fatalf("a complete healthy read cleared %v, want all seven classes", classes)
	}
	routes := httpIdempotencyHealthyFixture()
	httpIdempotencyFixtureRouteNamed(t, routes, httpIdempotencyFixtureVerifySend).newestSampleAge = 3 * time.Minute
	if classes := healthyClasses(routes); len(classes) != 0 {
		t.Fatalf("a read with a stale route cleared %v", classes)
	}
}
