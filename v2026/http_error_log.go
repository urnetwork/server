package server

import (
	"log"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
)

// The error log of the http.Servers this package builds
// (HttpListenAndServeWithReusePort, HttpListenAndServeTlsWithReusePort).
// net/http writes one message per Write, and its messages quote the client's
// address ("http: TLS handshake error from <address>: ...", "http: panic
// serving <address>: ..."), so each is counted by kind and logged as its kind
// only, and a handler panic is logged with its value and stack, without the
// address (owner 2026-12-01: no logs, full stop). It follows the lb_alt front's
// frontHttpErrorLog (connect/front_http.go).

const (
	httpServerErrorTlsHandshake = "tls_handshake"
	httpServerErrorPanic        = "panic"
	httpServerErrorAccept       = "accept"
	httpServerErrorOther        = "other"
)

// the closed set of kinds
var httpServerErrorKinds = []string{
	httpServerErrorTlsHandshake,
	httpServerErrorPanic,
	httpServerErrorAccept,
	httpServerErrorOther,
}

var httpServerErrorsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "http_server",
		Name:      "errors_total",
		Help:      "Messages net/http wrote to the error log of an http server this package built, by kind (tls_handshake, panic, accept, other). The messages quote the client's address, so each is counted and logged as its kind only",
	},
	[]string{"kind"},
)

func init() {
	// materialize the whole partition, so a kind that never happened reads 0
	for _, kind := range httpServerErrorKinds {
		httpServerErrorsCounter.WithLabelValues(kind)
	}
	prometheus.MustRegister(httpServerErrorsCounter)
}

// The lines the error log writes. Replaceable by tests.
var (
	httpServerErrorLogf = glog.Infof
	httpServerPanicLogf = glog.Errorf
)

// The ErrorLog of an http.Server this package builds.
func newHttpServerErrorLog() *log.Logger {
	return log.New(httpServerErrorWriter{}, "", 0)
}

type httpServerErrorWriter struct{}

// Counts one net/http message by its kind and logs the kind, or a handler
// panic without the address.
func (httpServerErrorWriter) Write(message []byte) (int, error) {
	text := string(message)
	kind := httpServerErrorKind(text)
	httpServerErrorsCounter.WithLabelValues(kind).Inc()
	if kind == httpServerErrorPanic {
		httpServerPanicLogf("[http]handler panic: %s\n", scrubHttpServerPanic(text))
	} else {
		httpServerErrorLogf("[http]server error: %s\n", kind)
	}
	return len(message), nil
}

// The kind of a net/http error log message, from its fixed text.
func httpServerErrorKind(text string) string {
	switch {
	case strings.Contains(text, "TLS handshake error"):
		return httpServerErrorTlsHandshake
	case strings.Contains(text, "panic serving"):
		return httpServerErrorPanic
	case strings.Contains(text, "Accept error"):
		return httpServerErrorAccept
	default:
		return httpServerErrorOther
	}
}

// A net/http panic message without the client address it quotes, and with its
// stack's lines indented: "http: panic serving <address>: <value>\n<stack>"
// becomes "http: panic serving: <value>\n\t<stack>". The address ends at the
// first ": ", which an IPv6 address in brackets never holds. The indent keeps
// the stack's "goroutine N [running]:" from starting a line, which would trip
// the process scrubber's crash-dump latch (scrubPassthroughMarkers) and leave
// the rest of the process's output unscrubbed.
func scrubHttpServerPanic(text string) string {
	const panicPrefix = "panic serving "
	text = strings.TrimRight(text, "\n")
	if before, after, found := strings.Cut(text, panicPrefix); found {
		if _, rest, found := strings.Cut(after, ": "); found {
			text = before + "panic serving: " + rest
		} else {
			text = before + "panic serving"
		}
	}
	return strings.ReplaceAll(text, "\n", "\n\t")
}
