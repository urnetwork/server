package monitor

import (
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/router"
)

// The results the router counts a keyed request under: the series it creates
// at zero for a route that opts in (router.IdempotentHandler), read from this
// process's registry for a synthetic route.
func routerIdempotencyResults(t *testing.T) []string {
	t.Helper()
	route := router.NewRoute(http.MethodPost, "/synthetic/monitor-vocabulary", func(w http.ResponseWriter, r *http.Request) {})
	router.IdempotentHandler(route, &router.IdempotencyPolicy{Store: router.RedisIdempotencyStore(), Scope: router.IdempotencyScopeRoute})
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	results := []string{}
	for _, family := range families {
		if family.GetName() != "urnetwork_http_idempotency_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["route"] == route.String() {
				results = append(results, labels["result"])
			}
		}
	}
	if len(results) == 0 {
		t.Fatal("the router created no series for a route that opts in")
	}
	slices.Sort(results)
	return results
}

// The signal reads every result the router counts, and no other: a result the
// router adds that the signal does not know makes every route's read
// unknown_result, and the whole signal unobservable. Here a fleet whose one
// route exports the router's own results, all zero and fresh, raises nothing.
// Before the signal knew outcome_unknown (the 409 a Postgres claim whose
// holder ended without an answer gives its repeats), every route read so.
func TestHttpIdempotencyReadsEveryResultTheRouterCounts(t *testing.T) {
	routerResults := routerIdempotencyResults(t)
	signalResults := slices.Sorted(slices.Values(httpIdempotencyResults))
	if !slices.Equal(signalResults, routerResults) {
		t.Errorf("the signal reads results %q, the router counts %q", signalResults, routerResults)
	}

	// the monitor's clock in the signal's runs
	now := httpIdempotencyFixtureNow
	labels := func(part string, result string) map[string]string {
		labels := map[string]string{"monitor_metric": part, "route": "POST ^/synthetic/monitor-vocabulary$", "store": "redis"}
		if result != "" {
			labels["result"] = result
		}
		return labels
	}
	series := []map[string]any{}
	for _, result := range routerResults {
		for _, part := range []string{"range", "long_range"} {
			series = append(series, httpIdempotencyRawSeries(labels(part, result), now, "0"))
		}
	}
	newestSample := strconv.FormatFloat(float64(now.Add(-20*time.Second).UnixMilli())/1000, 'f', 3, 64)
	series = append(series, httpIdempotencyRawSeries(labels("newest_sample", ""), now, newestSample))
	alerts, _ := runHttpIdempotencyPayload(t, DefaultHttpIdempotencySignalSettings(), httpIdempotencyPayload(t, series))
	if len(alerts) != 0 {
		t.Fatalf("a fleet exporting the router's own results raised %v: %v", httpIdempotencyAlertClasses(alerts), alerts)
	}
}
