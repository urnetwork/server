package sidecarhost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/sidecar/sidecartest"
)

// A synthetic repo id, in the path and never in a label.
const routeTestRepoId = "01J9ZD8XH5T0W3Y2V6M4K7Q1BC"

func newRouteTestMetrics(t *testing.T) (*Metrics, *prometheus.Registry, *sidecartest.FakeClock) {
	t.Helper()
	registry := prometheus.NewRegistry()
	return newMetrics(registry), registry, sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
}

func routeRequests(metrics *Metrics, route string, code string) float64 {
	return testutil.ToFloat64(metrics.declared["urnetwork_test_http_requests_total"].counter.WithLabelValues(route, code))
}

// Every label value in the registry.
func routeLabelValues(t *testing.T, registry *prometheus.Registry) []string {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := []string{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				values = append(values, label.GetValue())
			}
		}
	}
	return values
}

// A request served by a ServeMux pattern counts under that pattern, its time under it too, and its path
// reaches no label.
func TestRouteMetricsCountByPattern(t *testing.T) {
	metrics, registry, clock := newRouteTestMetrics(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /evs/{repo}/head", func(w http.ResponseWriter, r *http.Request) {
		clock.Advance(2 * time.Second)
		w.Write([]byte("head"))
	})
	mux.HandleFunc("PUT /evs/{repo}/seg/{segment}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	handler := newRouteMetrics(metrics, "test", clock).wrap(mux)

	for _, request := range []*http.Request{
		httptest.NewRequest("GET", "/evs/"+routeTestRepoId+"/head", nil),
		httptest.NewRequest("PUT", "/evs/"+routeTestRepoId+"/seg/s1", nil),
		httptest.NewRequest("GET", "/"+routeTestRepoId+"/elsewhere", nil),
	} {
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	if count := routeRequests(metrics, "GET /evs/{repo}/head", "200"); count != 1 {
		t.Fatalf("head %v", count)
	}
	if count := routeRequests(metrics, "PUT /evs/{repo}/seg/{segment}", "201"); count != 1 {
		t.Fatalf("segment %v", count)
	}
	if count := routeRequests(metrics, unmatchedRoute, "404"); count != 1 {
		t.Fatalf("unmatched %v", count)
	}
	histogram := metrics.declared["urnetwork_test_http_request_seconds"].histogram
	if count := testutil.CollectAndCount(histogram); count != 3 {
		t.Fatalf("timed routes %d", count)
	}
	sum := 0.0
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_test_http_request_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			if metric.GetLabel()[0].GetValue() == "GET /evs/{repo}/head" {
				sum = metric.GetHistogram().GetSampleSum()
			}
		}
	}
	if sum != 2 {
		t.Fatalf("head took %v s on the clock", sum)
	}
	for _, value := range routeLabelValues(t, registry) {
		if strings.Contains(value, routeTestRepoId) || strings.Contains(value, "elsewhere") || strings.Contains(value, "s1") {
			t.Fatalf("a label holds the path: %q", value)
		}
	}
}

// An engine that routes on anything but a ServeMux pattern counts as unmatched, never by its path.
func TestRouteMetricsCountOtherRoutingAsUnmatched(t *testing.T) {
	metrics, registry, clock := newRouteTestMetrics(t)
	handler := newRouteMetrics(metrics, "test", clock).wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/socket/"+routeTestRepoId, nil))
	if count := routeRequests(metrics, unmatchedRoute, "204"); count != 1 {
		t.Fatalf("unmatched %v", count)
	}
	for _, value := range routeLabelValues(t, registry) {
		if strings.Contains(value, "/socket") || strings.Contains(value, routeTestRepoId) {
			t.Fatalf("a label holds the path: %q", value)
		}
	}
}

// A handler that panics before it answers counts as a 500, and the panic goes on to the router, which
// answers it.
func TestRouteMetricsCountAPanicAs500(t *testing.T) {
	metrics, _, clock := newRouteTestMetrics(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /evs/{repo}/head", func(w http.ResponseWriter, r *http.Request) {
		panic("an engine bug")
	})
	handler := newRouteMetrics(metrics, "test", clock).wrap(mux)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic stopped at the metrics")
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/evs/r/head", nil))
	}()
	if count := routeRequests(metrics, "GET /evs/{repo}/head", "500"); count != 1 {
		t.Fatalf("panic %v", count)
	}
}

// Through Run's router the engine's mux gets the request the metrics read, so a block counts by its
// patterns end to end.
func TestRouteMetricsThroughRun(t *testing.T) {
	fixture := newRunFixture(t)
	fixture.engine.ready.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	options := fixture.httpOptions()
	done := fixture.start(ctx, options)
	if err := fixture.awaitLatch(); err != nil {
		t.Fatal(err)
	}
	if recorder := fixture.request("GET", "/evs/"+routeTestRepoId+"/head"); recorder.Code != http.StatusOK {
		t.Fatalf("answered %d", recorder.Code)
	}
	fixture.request("GET", "/nothing/"+routeTestRepoId)
	metrics := options.Metrics.(*Metrics)
	if count := routeRequests(metrics, "GET /evs/{repo}/head", "200"); count != 1 {
		t.Fatalf("head %v", count)
	}
	if count := routeRequests(metrics, unmatchedRoute, "404"); count != 1 {
		t.Fatalf("unmatched %v", count)
	}
	for _, value := range routeLabelValues(t, fixture.registry) {
		if strings.Contains(value, routeTestRepoId) {
			t.Fatalf("a label holds the path: %q", value)
		}
	}
	cancel()
	awaitRunEnd(t, done)
}

// A synthetic transport distinguishes its plain flush from its error-reporting flush.
type routeTestResponse struct {
	*httptest.ResponseRecorder
	deadline   time.Time
	flushCount int
	flushErr   error
}

func (self *routeTestResponse) SetWriteDeadline(at time.Time) error {
	self.deadline = at
	return nil
}

func (self *routeTestResponse) FlushError() error {
	self.flushCount++
	return self.flushErr
}

// Exercise Run's mounted router and route recorder together. The fake dependencies retain the handler
// in memory, with no listener, service or registered compute route.
func TestRouteMetricsForwardFlushErrorsThroughRun(t *testing.T) {
	fixture := newRunFixture(t)
	fixture.engine.ready.Store(true)
	mux := http.NewServeMux()
	deadline := fixture.clock.Now().Add(time.Second)
	var flushErr error
	mux.HandleFunc("GET /report", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(interface{ FlushError() error }); !ok {
			t.Fatal("mounted handler lost FlushError")
		}
		w.Header().Set("Set-Cookie", "discard=1")
		controller := http.NewResponseController(w)
		if err := controller.SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		flushErr = controller.Flush()
		if flushErr != nil {
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("GET /plain", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.(http.Flusher).Flush()
	})
	mux.HandleFunc("GET /unsupported", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(interface{ FlushError() error }); ok {
			t.Fatal("mounted handler advertised a fabricated FlushError")
		}
		flushErr = http.NewResponseController(w).Flush()
	})
	fixture.engine.handler = mux
	ctx, cancel := context.WithCancel(t.Context())
	options := fixture.httpOptions()
	done := fixture.start(ctx, options)
	defer func() {
		cancel()
		if err := awaitRunEnd(t, done); err != nil {
			t.Error(err)
		}
	}()
	if err := fixture.awaitLatch(); err != nil {
		t.Fatal(err)
	}
	handler := *fixture.handler.Load()
	for _, want := range []error{nil, os.ErrDeadlineExceeded, http.ErrNotSupported} {
		response := &routeTestResponse{ResponseRecorder: httptest.NewRecorder(), flushErr: want}
		var aborted any
		func() {
			defer func() { aborted = recover() }()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/report", nil))
		}()
		if flushErr != want || response.flushCount != 1 || response.Flushed || !response.deadline.Equal(deadline) {
			t.Fatalf("flush returned %v, want %v, calls %d, void flush %t, deadline %v", flushErr, want, response.flushCount, response.Flushed, response.deadline)
		}
		if want == nil && aborted != nil || want != nil && aborted != http.ErrAbortHandler {
			t.Fatalf("flush error %v led to panic %v", want, aborted)
		}
		if response.Header().Get("Set-Cookie") != "" {
			t.Fatal("flush missed the router's cookie removal")
		}
	}
	dual := &routeTestResponse{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(dual, httptest.NewRequest(http.MethodGet, "/plain", nil))
	if !dual.Flushed || dual.flushCount != 0 || dual.Code != http.StatusCreated {
		t.Fatal("plain Flush lost the original status or used the reporting path")
	}
	if response := fixture.request(http.MethodGet, "/unsupported"); !response.Flushed || flushErr != nil {
		t.Fatalf("void-only Flush did not reach the recorder, error %v", flushErr)
	}
	plain := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	handler.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/unsupported", nil))
	if !errors.Is(flushErr, http.ErrNotSupported) {
		t.Fatalf("writer without flush returned %v", flushErr)
	}
	metrics := options.Metrics.(*Metrics)
	if routeRequests(metrics, "GET /report", "200") != 3 || routeRequests(metrics, "GET /plain", "201") != 1 ||
		routeRequests(metrics, "GET /unsupported", "200") != 2 {
		t.Fatal("mounted recorder lost an implicit or explicit status")
	}
}

// A transparent writer delegates optional operations to its wrapped writer.
type routeTestTransparentWriter struct {
	http.ResponseWriter
}

func (self routeTestTransparentWriter) Unwrap() http.ResponseWriter {
	return self.ResponseWriter
}

// A flush behind transparent writers still commits the implicit status. A later header or transport
// abort must not replace that status in metrics.
func TestRouteMetricsObserveFlushThroughUnwrap(t *testing.T) {
	plain := httptest.NewRecorder()
	reporter := &routeTestResponse{ResponseRecorder: httptest.NewRecorder(), flushErr: os.ErrDeadlineExceeded}
	intercept := httptest.NewRecorder()
	// The nearer plain Flush owns the operation even though Unwrap reaches a reporting writer.
	interposed := struct {
		routeTestTransparentWriter
		http.Flusher
	}{routeTestTransparentWriter{reporter}, intercept}
	unsupported := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	for _, test := range []struct {
		name      string
		writer    http.ResponseWriter
		canFlush  bool
		reporting bool
		wantErr   error
		wantCode  string
	}{
		{"plain", plain, true, false, nil, "200"},
		{"reporting", reporter, true, true, os.ErrDeadlineExceeded, "200"},
		{"interposed", interposed, true, false, nil, "200"},
		{"unsupported", unsupported, false, false, http.ErrNotSupported, "201"},
	} {
		metrics, _, clock := newRouteTestMetrics(t)
		handler := newRouteMetrics(metrics, "test", clock).wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := w.(http.Flusher); ok != test.canFlush {
				t.Errorf("%s reported Flush capability %t", test.name, ok)
			}
			if _, ok := w.(interface{ FlushError() error }); ok != test.reporting {
				t.Errorf("%s reported FlushError capability %t", test.name, ok)
			}
			if err := http.NewResponseController(w).Flush(); !errors.Is(err, test.wantErr) {
				t.Errorf("%s flush returned %v, want %v", test.name, err, test.wantErr)
			}
			if !test.reporting {
				w.WriteHeader(http.StatusCreated)
			}
			panic(http.ErrAbortHandler)
		}))
		wrapped := routeTestTransparentWriter{routeTestTransparentWriter{test.writer}}
		var aborted any
		func() {
			defer func() { aborted = recover() }()
			handler.ServeHTTP(wrapped, httptest.NewRequest(http.MethodGet, "/synthetic", nil))
		}()
		if aborted != http.ErrAbortHandler || routeRequests(metrics, unmatchedRoute, test.wantCode) != 1 {
			t.Errorf("%s lost abort or implicit status, panic %v, want status %s", test.name, aborted, test.wantCode)
		}
	}
	if !plain.Flushed || !intercept.Flushed || reporter.Flushed || reporter.flushCount != 1 {
		t.Fatal("flush escaped its first capable writer")
	}
}
