package router

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestRouterMetricsUseConfiguredRouteAndExactIo(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newHttpMetrics(registry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	route := NewRoute(http.MethodPost, "/objects/([^/]+)", func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "abc" {
			t.Fatalf("body = %q, want abc", body)
		}
		writer.WriteHeader(http.StatusCreated)
		_, _ = writer.Write([]byte("hello"))
	})
	router := NewRouter(ctx, []*Route{route})
	router.metrics = metrics

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/objects/caller-controlled", strings.NewReader("abc"))
	router.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || response.Body.String() != "hello" {
		t.Fatalf("response = %d %q, want 201 hello", response.Code, response.Body.String())
	}
	if got := testutil.ToFloat64(metrics.requests.WithLabelValues(route.id, "201", "completed")); got != 1 {
		t.Fatalf("completed requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.requestBytes.WithLabelValues(route.id)); got != 3 {
		t.Fatalf("request bytes = %v, want 3", got)
	}
	if got := testutil.ToFloat64(metrics.responseBytes.WithLabelValues(route.id)); got != 5 {
		t.Fatalf("response bytes = %v, want 5", got)
	}
	if got := testutil.ToFloat64(metrics.inflight.WithLabelValues(route.id)); got != 0 {
		t.Fatalf("inflight = %v, want 0", got)
	}
	if strings.Contains(route.id, "caller-controlled") {
		t.Fatalf("metric route leaked request path: %q", route.id)
	}
}

func TestRouterMetricsClassifyUnmatchedPanicCancelAndAbort(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newHttpMetrics(registry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceledRoute := NewRoute(http.MethodGet, "/canceled", func(http.ResponseWriter, *http.Request) {
		panic(context.Canceled)
	})
	panicRoute := NewRoute(http.MethodGet, "/panic", func(http.ResponseWriter, *http.Request) {
		panic("synthetic failure")
	})
	abortRoute := NewRoute(http.MethodGet, "/abort", func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
	router := NewRouter(ctx, []*Route{canceledRoute, panicRoute, abortRoute})
	router.metrics = metrics

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/missing", nil))
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/panic", nil))
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/canceled", nil))
	canceledCtx, cancelRequest := context.WithCancel(ctx)
	cancelRequest()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/canceled", nil).WithContext(canceledCtx))
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil))
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("abort panic = %v, want http.ErrAbortHandler", recovered)
			}
		}()
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort", nil))
	}()

	checks := []struct {
		route   string
		status  string
		outcome string
	}{
		{route: "not_found", status: "404", outcome: "not_found"},
		{route: "method_not_allowed", status: "405", outcome: "method_not_allowed"},
		{route: canceledRoute.id, status: "none", outcome: "canceled"},
		{route: canceledRoute.id, status: "503", outcome: "canceled"},
		{route: panicRoute.id, status: "500", outcome: "panic"},
		{route: abortRoute.id, status: "none", outcome: "aborted"},
	}
	for _, check := range checks {
		if got := testutil.ToFloat64(metrics.requests.WithLabelValues(check.route, check.status, check.outcome)); got != 1 {
			t.Errorf("%s/%s/%s requests = %v, want 1", check.route, check.status, check.outcome, got)
		}
	}
}

// A 500 written after the caller closed its request (a query its canceled
// context ended, as GET /key/<id> answers) reached nobody: it counts as no
// status beside the canceled outcome, like the 503 of the same kind. A 500
// to a caller still waiting keeps its count, and so does a panic's.
func TestRouterMetricsCountA5xxToAGoneCallerAsNoStatus(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newHttpMetrics(registry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failRoute := NewRoute(http.MethodGet, "/fail", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, UnexpectedErrorMessage, http.StatusInternalServerError)
	})
	panicRoute := NewRoute(http.MethodGet, "/panic", func(http.ResponseWriter, *http.Request) {
		panic("synthetic failure")
	})
	router := NewRouter(ctx, []*Route{failRoute, panicRoute})
	router.metrics = metrics

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/fail", nil))
	goneCtx, cancelRequest := context.WithCancel(ctx)
	cancelRequest()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/fail", nil).WithContext(goneCtx))
	// a panic is a defect whoever was waiting: its 500 keeps its count
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/panic", nil).WithContext(goneCtx))
	if got := testutil.ToFloat64(metrics.requests.WithLabelValues(panicRoute.id, "500", "panic")); got != 1 {
		t.Errorf("500/panic requests to a gone caller = %v, want 1", got)
	}

	checks := []struct {
		status  string
		outcome string
		want    float64
	}{
		{status: "500", outcome: "completed", want: 1},
		{status: "none", outcome: "canceled", want: 1},
		{status: "500", outcome: "canceled", want: 0},
	}
	for _, check := range checks {
		if got := testutil.ToFloat64(metrics.requests.WithLabelValues(failRoute.id, check.status, check.outcome)); got != check.want {
			t.Errorf("%s/%s requests = %v, want %v", check.status, check.outcome, got, check.want)
		}
	}
}

func TestHttpIntervalMaximumCarriesItsOwnFreshness(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newHttpMetrics(registry)
	now := time.Unix(2_000_000_000, 0)
	metrics.now = func() time.Time { return now }
	metrics.observe("GET ^/synthetic$", "200", "completed", 2*time.Second, 0, 0)
	metrics.observe("GET ^/synthetic$", "200", "completed", time.Second, 0, 0)

	metrics.intervalMaxStateLock.Lock()
	first := metrics.intervalMaxByRoute["GET ^/synthetic$"]
	metrics.intervalMaxStateLock.Unlock()
	if first.seconds != 2 || !first.observedAt.Equal(now) {
		t.Fatalf("first interval max = %+v, want 2s at %v", first, now)
	}

	now = now.Add(httpMetricsInterval)
	metrics.observe("GET ^/synthetic$", "200", "completed", 250*time.Millisecond, 0, 0)
	metrics.intervalMaxStateLock.Lock()
	second := metrics.intervalMaxByRoute["GET ^/synthetic$"]
	metrics.intervalMaxStateLock.Unlock()
	if second.seconds != 0.25 || !second.observedAt.Equal(now) {
		t.Fatalf("second interval max = %+v, want reset 0.25s at %v", second, now)
	}
}

// The route duration is a classic histogram with a fixed, bounded set of
// buckets and the route as its only label, so its _sum and _count are exactly
// the series the former summary exported and each route adds a known number
// of bucket series.
func TestHttpDurationHistogramExportsBoundedBucketsAndExactSumCount(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	metrics := newHttpMetrics(registry)
	metrics.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	metrics.observe("GET ^/synthetic$", "200", "completed", 2250*time.Millisecond, 0, 0)
	metrics.observe("GET ^/synthetic$", "200", "completed", time.Second, 0, 0)
	metrics.observe("GET ^/synthetic$", "200", "completed", 3*time.Millisecond, 0, 0)

	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var duration *dto.MetricFamily
	for _, family := range families {
		if family.GetName() == "urnetwork_http_request_duration_seconds" {
			duration = family
			break
		}
	}
	if duration == nil || duration.GetType() != dto.MetricType_HISTOGRAM || len(duration.Metric) != 1 {
		t.Fatalf("HTTP duration family = %+v, want one histogram", duration)
	}
	if labels := duration.Metric[0].GetLabel(); len(labels) != 1 || labels[0].GetName() != "route" {
		t.Fatalf("HTTP duration labels = %+v, want route alone", labels)
	}
	histogram := duration.Metric[0].GetHistogram()
	if histogram.GetSampleCount() != 3 || histogram.GetSampleSum() != 3.253 {
		t.Fatalf("HTTP duration histogram count=%d sum=%v, want count=3 sum=3.253", histogram.GetSampleCount(), histogram.GetSampleSum())
	}
	buckets := histogram.GetBucket()
	if len(buckets) != len(httpDurationBuckets) {
		t.Fatalf("HTTP duration has %d buckets, want %d", len(buckets), len(httpDurationBuckets))
	}
	// cumulative: 3 ms falls in le=0.005 and above, 1 s in le=1 and above,
	// and 2.25 s in le=5 alone
	wantCumulative := map[float64]uint64{0.001: 0, 0.0025: 0, 0.005: 1, 0.01: 1, 0.025: 1, 0.05: 1, 0.1: 1, 0.25: 1, 1: 2, 5: 3}
	for i, bucket := range buckets {
		if bucket.GetUpperBound() != httpDurationBuckets[i] {
			t.Fatalf("bucket %d bound = %v, want %v", i, bucket.GetUpperBound(), httpDurationBuckets[i])
		}
		if want := wantCumulative[bucket.GetUpperBound()]; bucket.GetCumulativeCount() != want {
			t.Fatalf("bucket le=%v count = %d, want %d", bucket.GetUpperBound(), bucket.GetCumulativeCount(), want)
		}
	}
	// _sum and _count keep the names and labels the summary had, which the
	// monitor's route signals read
	want := strings.NewReader(`# HELP urnetwork_http_request_duration_seconds HTTP handler duration by configured route.
# TYPE urnetwork_http_request_duration_seconds histogram
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.001"} 0
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.0025"} 0
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.005"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.01"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.025"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.05"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.1"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="0.25"} 1
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="1"} 2
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="5"} 3
urnetwork_http_request_duration_seconds_bucket{route="GET ^/synthetic$",le="+Inf"} 3
urnetwork_http_request_duration_seconds_sum{route="GET ^/synthetic$"} 3.253
urnetwork_http_request_duration_seconds_count{route="GET ^/synthetic$"} 3
`)
	if err := testutil.GatherAndCompare(registry, want, "urnetwork_http_request_duration_seconds"); err != nil {
		t.Fatalf("HTTP duration exposition: %v", err)
	}
}

type metricsAllCapabilitiesWriter struct {
	*httptest.ResponseRecorder
	flushed bool
	pushed  bool
	read    bool
}

type metricsPlainWriter struct {
	header http.Header
}

func (self *metricsPlainWriter) Header() http.Header { return self.header }

func (*metricsPlainWriter) Write(buffer []byte) (int, error) { return len(buffer), nil }

func (*metricsPlainWriter) WriteHeader(int) {}

func (self *metricsAllCapabilitiesWriter) Flush() { self.flushed = true }

func (self *metricsAllCapabilitiesWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	server, client := net.Pipe()
	_ = client.Close()
	return server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server)), nil
}

func (self *metricsAllCapabilitiesWriter) Push(string, *http.PushOptions) error {
	self.pushed = true
	return nil
}

func (self *metricsAllCapabilitiesWriter) ReadFrom(reader io.Reader) (int64, error) {
	self.read = true
	return io.Copy(self.ResponseRecorder, reader)
}

func TestRequestMetricsWriterPreservesOptionalCapabilitiesAndUnwrap(t *testing.T) {
	plain := &metricsPlainWriter{header: http.Header{}}
	plainBase := &requestMetricsWriter{ResponseWriter: plain}
	plainWrapped := wrapRequestMetricsWriter(plainBase)
	if _, ok := plainWrapped.(http.Flusher); ok {
		t.Fatal("plain writer falsely advertised Flusher")
	}
	if _, ok := plainWrapped.(http.Hijacker); ok {
		t.Fatal("plain writer falsely advertised Hijacker")
	}
	if _, ok := plainWrapped.(http.Pusher); ok {
		t.Fatal("plain writer falsely advertised Pusher")
	}
	if _, ok := plainWrapped.(io.ReaderFrom); ok {
		t.Fatal("plain writer falsely advertised ReaderFrom")
	}
	if unwrapped := plainWrapped.(interface{ Unwrap() http.ResponseWriter }).Unwrap(); unwrapped != plain {
		t.Fatal("plain writer Unwrap did not return the native writer")
	}

	native := &metricsAllCapabilitiesWriter{ResponseRecorder: httptest.NewRecorder()}
	base := &requestMetricsWriter{ResponseWriter: native}
	wrapped := wrapRequestMetricsWriter(base)
	if _, ok := wrapped.(interface{ FlushError() error }); ok {
		t.Fatal("plain Flush falsely advertised FlushError")
	}
	flusher, flushOK := wrapped.(http.Flusher)
	hijacker, hijackOK := wrapped.(http.Hijacker)
	pusher, pushOK := wrapped.(http.Pusher)
	readerFrom, readOK := wrapped.(io.ReaderFrom)
	if !flushOK || !hijackOK || !pushOK || !readOK {
		t.Fatalf("all-capability writer retained flusher/hijacker/pusher/reader = %t/%t/%t/%t", flushOK, hijackOK, pushOK, readOK)
	}
	flusher.Flush()
	if err := pusher.Push("/synthetic", nil); err != nil {
		t.Fatal(err)
	}
	count, err := readerFrom.ReadFrom(strings.NewReader("payload"))
	if err != nil || count != 7 || base.bytes != 7 {
		t.Fatalf("ReaderFrom count/base bytes/error = %d/%d/%v, want 7/7/nil", count, base.bytes, err)
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if !native.flushed || !native.pushed || !native.read || !base.hijacked {
		t.Fatalf("capability calls flush/push/read/hijack = %t/%t/%t/%t", native.flushed, native.pushed, native.read, base.hijacked)
	}
	if err := http.NewResponseController(wrapped).Flush(); err != nil {
		t.Fatalf("ResponseController Flush: %v", err)
	}
}

// An error-reporting writer whose void Flush is independently observable.
type metricsReportingWriter struct {
	*metricsAllCapabilitiesWriter
	flushCount int
	flushErr   error
}

func (self *metricsReportingWriter) FlushError() error {
	self.flushCount++
	return self.flushErr
}

// The native response can report errors independently of the standard optional interfaces.
type metricsReportingResponse interface {
	http.ResponseWriter
	FlushError() error
}

func metricsWriterCapabilities(w http.ResponseWriter) [4]bool {
	_, flush := w.(http.Flusher)
	_, hijack := w.(http.Hijacker)
	_, push := w.(http.Pusher)
	_, read := w.(io.ReaderFrom)
	return [4]bool{flush, hijack, push, read}
}

// Preserve both native HTTP profiles, an error-only writer and a writer with every optional capability.
func TestRequestMetricsWriterPreservesFlushError(t *testing.T) {
	for _, want := range []error{nil, io.ErrClosedPipe, http.ErrNotSupported} {
		native := &metricsReportingWriter{
			metricsAllCapabilitiesWriter: &metricsAllCapabilitiesWriter{ResponseRecorder: httptest.NewRecorder()},
			flushErr:                     want,
		}
		for _, response := range []http.ResponseWriter{
			struct{ metricsReportingResponse }{native},
			struct {
				metricsReportingResponse
				http.Flusher
				http.Hijacker
				io.ReaderFrom
			}{native, native, native, native},
			struct {
				metricsReportingResponse
				http.Flusher
				http.Pusher
			}{native, native, native},
			native,
		} {
			base := &requestMetricsWriter{ResponseWriter: response}
			wrapped := wrapRequestMetricsWriter(base)
			if metricsWriterCapabilities(wrapped) != metricsWriterCapabilities(response) ||
				wrapped.(interface{ Unwrap() http.ResponseWriter }).Unwrap() != response {
				t.Fatalf("changed optional methods or Unwrap for %T", response)
			}
			if _, ok := wrapped.(interface{ FlushError() error }); !ok {
				t.Fatalf("lost FlushError for %T", response)
			}
			wrapped.Header().Set("Set-Cookie", "discard=1")
			before := native.flushCount
			if got := http.NewResponseController(wrapped).Flush(); got != want || native.flushCount != before+1 || native.flushed {
				t.Fatalf("flush on %T returned %v, want %v, calls %d, void flush %t", response, got, want, native.flushCount-before, native.flushed)
			}
			if base.status != http.StatusOK || !base.finalHeaderSent || base.bytes != 0 || native.Header().Get("Set-Cookie") != "" {
				t.Fatalf("flush on %T skipped implicit header accounting or cookie removal", response)
			}
		}
	}
}
