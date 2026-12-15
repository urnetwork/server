package sidecarhost

// §19.8's route metrics for one block's HttpEngine: urnetwork_<svc>_http_requests_total{route,code} and
// urnetwork_<svc>_http_request_seconds{route}. The route is the http.ServeMux pattern that served the
// request, which the mux leaves in http.Request.Pattern on the request it was handed, read once the
// handler returns, so an engine routing on ServeMux patterns gets its route templates. Anything else,
// a path no pattern matched, or an engine whose mux saw a copy of the request, counts as unmatched.
// The raw path never reaches a label (I-13, D-OPS-8). A handler's panic is counted as a 500 and goes on
// up to the router, which answers it.

import (
	"net/http"
	"strconv"

	"github.com/urnetwork/sidecar"
)

// The route label of a request no pattern matched.
const unmatchedRoute = "unmatched"

// One block's route metrics.
type routeMetrics struct {
	clock    sidecar.Clock
	requests sidecar.MetricsCounter
	seconds  sidecar.MetricsHistogram
}

// Declares service's route metrics on metrics, timed on clock.
func newRouteMetrics(metrics sidecar.Metrics, service string, clock sidecar.Clock) *routeMetrics {
	return &routeMetrics{
		clock: clock,
		requests: metrics.Counter(
			"urnetwork_"+service+"_http_requests_total",
			"Requests the engine served, by route template and status code.",
			"route", "code",
		),
		seconds: metrics.Histogram(
			"urnetwork_"+service+"_http_request_seconds",
			"How long the engine took to answer, by route template.",
			nil,
			"route",
		),
	}
}

// The route a served request counts under: its pattern, or unmatched.
func requestRoute(r *http.Request) string {
	if r.Pattern == "" {
		return unmatchedRoute
	}
	return r.Pattern
}

// handler with each request counted and timed by the route that served it.
func (self *routeMetrics) wrap(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startTime := self.clock.Now()
		recorder := &routeStatusRecorder{ResponseWriter: w}
		completed := false
		defer func() {
			code := recorder.status
			if !completed && !recorder.wroteHeader {
				// a panic before any answer: the router answers 500
				code = http.StatusInternalServerError
			} else if code == 0 {
				code = http.StatusOK
			}
			route := requestRoute(r)
			self.requests.Add(1, route, strconv.Itoa(code))
			self.seconds.Observe(self.clock.Now().Sub(startTime).Seconds(), route)
		}()
		handler.ServeHTTP(recorder.response(), r)
		completed = true
	})
}

// The status a handler answered with. It forwards everything else, and Unwrap gives
// http.ResponseController the writer underneath, so flushes and deadlines still reach it.
type routeStatusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

// See http.ResponseWriter.
func (self *routeStatusRecorder) WriteHeader(statusCode int) {
	if !self.wroteHeader && 200 <= statusCode {
		self.status = statusCode
		self.wroteHeader = true
	}
	self.ResponseWriter.WriteHeader(statusCode)
}

// See http.ResponseWriter.
func (self *routeStatusRecorder) Write(data []byte) (int, error) {
	self.beginBody()
	return self.ResponseWriter.Write(data)
}

// A write or flush sends an implicit 200 unless the handler already sent the final status.
func (self *routeStatusRecorder) beginBody() {
	if !self.wroteHeader {
		self.status = http.StatusOK
		self.wroteHeader = true
	}
}

// Follow the controller's flush order through transparent writers. The recorder must see the implicit
// status even when the first flush lives behind Unwrap. Stop at a plain Flusher, which owns that flush.
func (self *routeStatusRecorder) response() http.ResponseWriter {
	writer := self.ResponseWriter
	for {
		switch target := writer.(type) {
		case interface{ FlushError() error }:
			return &routeErrorFlusher{routeFlusher: routeFlusher{self, writer}, flusher: target}
		case http.Flusher:
			return &routeFlusher{self, writer}
		case interface{ Unwrap() http.ResponseWriter }:
			writer = target.Unwrap()
		default:
			return self
		}
	}
}

// Preserve plain Flush when the writer can flush.
type routeFlusher struct {
	*routeStatusRecorder
	target http.ResponseWriter
}

// See http.Flusher.
func (self *routeFlusher) Flush() {
	self.beginBody()
	if flusher, ok := self.target.(http.Flusher); ok {
		flusher.Flush()
		return
	}
	http.NewResponseController(self.target).Flush()
}

// Only expose an error-reporting flush when the underlying writer supports it. A void Flush gives no
// delivery error to propagate.
type routeErrorFlusher struct {
	routeFlusher
	flusher interface{ FlushError() error }
}

// Preserve the native error while accounting for the status exactly as Flush does.
func (self *routeErrorFlusher) FlushError() error {
	self.beginBody()
	return self.flusher.FlushError()
}

// The writer underneath, for http.ResponseController.
func (self *routeStatusRecorder) Unwrap() http.ResponseWriter {
	return self.ResponseWriter
}
