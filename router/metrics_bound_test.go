package router

import (
	"bytes"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
)

// The route metrics bind each child once instead of finding it with
// WithLabelValues on every call (CPUOPT10.md, api item 8).

// The route metrics as they were before the children were bound: every call
// found its child with WithLabelValues.
func beginByLabelValues(metrics *httpMetrics, route string) {
	metrics.inflight.WithLabelValues(route).Inc()
}

func finishByLabelValues(metrics *httpMetrics, route string, status string, outcome string, duration time.Duration, requestBytes int64, responseBytes int64) {
	metrics.inflight.WithLabelValues(route).Dec()
	metrics.requests.WithLabelValues(route, status, outcome).Inc()
	metrics.requestBytes.WithLabelValues(route).Add(float64(requestBytes))
	metrics.responseBytes.WithLabelValues(route).Add(float64(responseBytes))
	metrics.duration.WithLabelValues(route).Observe(duration.Seconds())

	now := metrics.now()
	bucket := now.UnixNano() / httpMetricsInterval.Nanoseconds()
	metrics.intervalMaxStateLock.Lock()
	current, ok := metrics.intervalMaxByRoute[route]
	if !ok || current.bucket != bucket || current.seconds < duration.Seconds() {
		metrics.intervalMaxByRoute[route] = httpIntervalMax{
			bucket:     bucket,
			seconds:    duration.Seconds(),
			observedAt: now,
		}
	}
	metrics.intervalMaxStateLock.Unlock()
}

// The text a scrape of the registry reads.
func httpMetricsExposition(t *testing.T, registry *prometheus.Registry) string {
	t.Helper()
	metricFamilies, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	encoder := expfmt.NewEncoder(&body, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, metricFamily := range metricFamilies {
		if err := encoder.Encode(metricFamily); err != nil {
			t.Fatal(err)
		}
	}
	return body.String()
}

// The same generated requests, begun and finished in a random order on many
// routes, statuses and outcomes, give the same scrape at every step with bound
// children as with WithLabelValues: the same series appear at the same moment
// with the same values. A fixed seed keeps the sequence the same on every run.
func TestHttpMetricsBoundChildrenMatchWithLabelValues(t *testing.T) {
	r := rand.New(rand.NewPCG(1204, 3))
	clock := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := func() time.Time {
		return clock
	}
	oldRegistry := prometheus.NewRegistry()
	oldMetrics := newHttpMetrics(oldRegistry)
	oldMetrics.now = now
	newRegistry := prometheus.NewRegistry()
	newMetrics := newHttpMetrics(newRegistry)
	newMetrics.now = now

	routes := []string{"GET ^/hello$", "POST ^/connect/control$", "GET ^/key/([^/]+)$", "method_not_allowed", "not_found"}
	statuses := []string{"none", "200", "201", "204", "400", "401", "404", "429", "500", "503"}
	outcomes := []string{"completed", "canceled", "aborted", "panic", "method_not_allowed", "not_found"}
	type openRequest struct {
		route    string
		inflight prometheus.Gauge
	}
	openRequests := []openRequest{}
	scrapeCount := 0
	for step := range 20000 {
		switch {
		case r.IntN(2) == 0 || len(openRequests) == 0:
			route := routes[r.IntN(len(routes))]
			beginByLabelValues(oldMetrics, route)
			inflight := newMetrics.inflightChild(route)
			inflight.Inc()
			openRequests = append(openRequests, openRequest{route: route, inflight: inflight})
		default:
			i := r.IntN(len(openRequests))
			request := openRequests[i]
			openRequests = append(openRequests[:i], openRequests[i+1:]...)
			status := statuses[r.IntN(len(statuses))]
			outcome := outcomes[r.IntN(len(outcomes))]
			duration := time.Duration(r.IntN(6000)) * time.Millisecond / time.Duration(1+r.IntN(1000))
			requestBytes := int64(r.IntN(4096))
			responseBytes := int64(r.IntN(65536))
			finishByLabelValues(oldMetrics, request.route, status, outcome, duration, requestBytes, responseBytes)
			request.inflight.Dec()
			newMetrics.observe(request.route, status, outcome, duration, requestBytes, responseBytes)
		}
		if r.IntN(10) == 0 {
			clock = clock.Add(time.Duration(r.IntN(30)) * time.Second)
		}
		if step < 200 || r.IntN(50) == 0 {
			scrapeCount += 1
			oldExposition := httpMetricsExposition(t, oldRegistry)
			if newExposition := httpMetricsExposition(t, newRegistry); newExposition != oldExposition {
				t.Fatalf("step %d: the scrapes differ\nwith WithLabelValues:\n%s\nbound:\n%s", step, oldExposition, newExposition)
			}
		}
	}
	if scrapeCount < 500 {
		t.Fatalf("only %d scrapes compared", scrapeCount)
	}
}

// A route's requests find their children without WithLabelValues after the
// first, which is the saving. Every child of a request on a served route is
// the one already bound.
func TestHttpMetricsBindEachChildOnce(t *testing.T) {
	metrics := newHttpMetrics(prometheus.NewRegistry())
	route := "POST ^/connect/control$"
	request := httptest.NewRequest(http.MethodPost, "/connect/control", nil)
	writer := httptest.NewRecorder()
	serve := func(status int, outcome string) {
		observation, _ := beginHttpRequest(metrics, route, writer, request)
		observation.writer.status = status
		observation.finish(outcome)
	}
	boundCounts := func() []int {
		counts := []int{}
		for _, children := range []int{
			len(*metrics.requestsByLabels.children.Load()),
			len(*metrics.requestBytesByRoute.children.Load()),
			len(*metrics.responseBytesByRoute.children.Load()),
			len(*metrics.durationByRoute.children.Load()),
			len(*metrics.inflightByRoute.children.Load()),
		} {
			counts = append(counts, children)
		}
		return counts
	}

	serve(http.StatusOK, "completed")
	first := struct {
		requests      any
		requestBytes  any
		responseBytes any
		duration      any
		inflight      any
	}{
		requests:      (*metrics.requestsByLabels.children.Load())[httpRequestLabels{route: route, status: "200", outcome: "completed"}],
		requestBytes:  (*metrics.requestBytesByRoute.children.Load())[route],
		responseBytes: (*metrics.responseBytesByRoute.children.Load())[route],
		duration:      (*metrics.durationByRoute.children.Load())[route],
		inflight:      (*metrics.inflightByRoute.children.Load())[route],
	}
	for range 100 {
		serve(http.StatusOK, "completed")
	}
	if counts := boundCounts(); counts[0] != 1 || counts[1] != 1 || counts[2] != 1 || counts[3] != 1 || counts[4] != 1 {
		t.Fatalf("bound children = %v, want one of each", counts)
	}
	if first.requests != (*metrics.requestsByLabels.children.Load())[httpRequestLabels{route: route, status: "200", outcome: "completed"}] ||
		first.requestBytes != (*metrics.requestBytesByRoute.children.Load())[route] ||
		first.responseBytes != (*metrics.responseBytesByRoute.children.Load())[route] ||
		first.duration != (*metrics.durationByRoute.children.Load())[route] ||
		first.inflight != (*metrics.inflightByRoute.children.Load())[route] {
		t.Fatal("a served route bound a child again")
	}
	// the bound children are the vectors' own
	if first.requests != metrics.requests.WithLabelValues(route, "200", "completed") ||
		first.requestBytes != metrics.requestBytes.WithLabelValues(route) ||
		first.inflight != metrics.inflight.WithLabelValues(route) {
		t.Fatal("a bound child is not the vector's child")
	}
	serve(http.StatusTooManyRequests, "completed")
	if counts := boundCounts(); counts[0] != 2 || counts[1] != 1 {
		t.Fatalf("bound children after a new status = %v, want two requests children", counts)
	}

	// a served route's request allocates nothing for its metrics
	observation, _ := beginHttpRequest(metrics, route, writer, request)
	observation.finish("completed")
	allocs := testing.AllocsPerRun(100, func() {
		metrics.inflightChild(route).Inc()
		metrics.inflightChild(route).Dec()
		metrics.observe(route, "200", "completed", time.Millisecond, 10, 20)
	})
	if allocs != 0 {
		t.Fatalf("a served route's metrics allocated %.1f times", allocs)
	}
}

// Requests on many routes at once bind each child once and count every
// request. Run with -race.
func TestHttpMetricsBoundChildrenConcurrent(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newHttpMetrics(registry)
	routes := []string{"GET ^/a$", "GET ^/b$", "GET ^/c$", "GET ^/d$"}
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				route := routes[(worker+i)%len(routes)]
				status := strconv.Itoa(200 + i%3)
				inflight := metrics.inflightChild(route)
				inflight.Inc()
				inflight.Dec()
				metrics.observe(route, status, "completed", time.Millisecond, 1, 1)
			}
		}()
	}
	wg.Wait()
	total := 0.0
	for _, route := range routes {
		for _, status := range []string{"200", "201", "202"} {
			total += testutil.ToFloat64(metrics.requests.WithLabelValues(route, status, "completed"))
		}
		if value := testutil.ToFloat64(metrics.inflight.WithLabelValues(route)); value != 0 {
			t.Fatalf("%s: inflight = %v, want 0", route, value)
		}
	}
	if total != 8*500 {
		t.Fatalf("requests counted = %v, want %d", total, 8*500)
	}
	if len(*metrics.requestsByLabels.children.Load()) != len(routes)*3 || len(*metrics.inflightByRoute.children.Load()) != len(routes) {
		t.Fatal("a child was bound more than once")
	}
}

// One request's metrics, from its begin to its finish, on a route that has
// served before: the work every api request pays.
func BenchmarkHttpMetricsRequest(b *testing.B) {
	metrics := newHttpMetrics(prometheus.NewRegistry())
	route := "POST ^/connect/control$"
	request := httptest.NewRequest(http.MethodPost, "/connect/control", nil)
	writer := httptest.NewRecorder()
	b.ReportAllocs()
	for b.Loop() {
		observation, _ := beginHttpRequest(metrics, route, writer, request)
		observation.writer.status = http.StatusOK
		observation.finish("completed")
	}
}
