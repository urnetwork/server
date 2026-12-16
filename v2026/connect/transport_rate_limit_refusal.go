// The answer to a connection its network's rate limit refused, and its note.
//
// Connect counts each network's new connections in a fixed window (the burst)
// and its concurrent connections to the handler (the total), keyed by a /29 of
// IPv4 or a /56 of IPv6 (server.ConnectionRateLimit). A connection over either
// is refused at once with the wait until the refused budget frees: an H1
// upgrade with a 429 and Retry-After (writeConnectH1RateLimitRefusal), a QUIC
// connection with the front's connection cap close, 0x1001.
//
// The H1 refusal used to wait out a delay first, half a second for each
// connection past the burst and 30 s past the total, and then return with no
// answer at all. A client gives a dial 5 s from its TCP connect and its upgrade
// at most 2.5 s for the 101, so on a link of 1.5 s round trip the wait outlasted
// the client after about half a second: it gave up, paid another TCP and TLS
// handshake, and its next dial was charged to the same burst, which kept the
// network saturated. Many phones share one network behind a carrier's NAT or
// in one IPv6 /56 of a carrier.
//
// Each refusal is counted in urnetwork_connect_rate_limit_refusals_total by
// transport and reason (the limit), and logged at most once a minute after the
// first line (transport_rate_limit_open.go). Neither names a client or an
// address.
//
// Safe for concurrent use.
package connect

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

var connectRateLimitRefusalsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "rate_limit_refusals_total",
		Help:      "New connections refused at once over their network's connect rate limit, by transport and reason: burst (the network's new connections in its window) or total (its concurrent connections to the handler)",
	},
	[]string{"transport", "reason"},
)

func init() {
	prometheus.MustRegister(connectRateLimitRefusalsCounter)
	for _, transport := range []string{connectTransportH1, connectTransportH3} {
		for _, reason := range []string{server.ConnectionRateLimitBurst, server.ConnectionRateLimitTotal} {
			connectRateLimitRefusalsCounter.WithLabelValues(transport, reason)
		}
	}
}

// A log of refusals, with the default interval and clock.
func newConnectRateLimitRefusalLog(logf func(format string, args ...any)) *connectRateLimitLog {
	return &connectRateLimitLog{
		logf:     logf,
		what:     "refused over the rate limit",
		interval: connectRateLimitLogInterval,
		now:      time.Now,
	}
}

var defaultConnectRateLimitRefusalLog = newConnectRateLimitRefusalLog(glog.Infof)

// Counts and logs one refusal of the transport over limitErr's limit. A limit
// outside the two known reasons is counted as the total, so the label stays
// bounded.
func noteConnectRateLimitRefusal(transport string, limitErr *server.ConnectionRateLimitError) {
	reason := server.ConnectionRateLimitTotal
	if limitErr.Limit == server.ConnectionRateLimitBurst {
		reason = server.ConnectionRateLimitBurst
	}
	connectRateLimitRefusalsCounter.WithLabelValues(transport, reason).Inc()
	defaultConnectRateLimitRefusalLog.record(transport, limitErr)
	if glog.V(1) {
		glog.Infof("[t]rate limit err = %s (retry after %s)\n", limitErr, limitErr.RetryAfter)
	}
}

// Answers an H1 upgrade over its network's connection limit at once: a 429 with
// Retry-After, the whole seconds until the refused budget frees, at least 1 and
// at most the longest wait a client follows (connect.PlatformRetryAfterMaxTimeout).
//
// Clients from connect f2af49d1 (2026-11-20; first released in 2026.11.22)
// take a 429 with Retry-After as terminal for the dial: they negotiate no fresh
// WebSocket and try no other route, and the transport waits at least the
// Retry-After before its next dial, on top of its own backoff (connect
// transport_retry_after.go). A 503 is none of that to them: they negotiate a
// fresh WebSocket at once, mark the route failed and try the next, and ignore
// its Retry-After. So both limits answer 429, as the front's own limits of an
// address do. An older client reads either as a failed dial and backs off on
// its own.
func writeConnectH1RateLimitRefusal(w http.ResponseWriter, limitErr *server.ConnectionRateLimitError) {
	w.Header().Set("Retry-After", strconv.Itoa(connectRetryAfterSeconds(limitErr.RetryAfter)))
	http.Error(w, limitErr.Message, http.StatusTooManyRequests)
}

// A wait as Retry-After's whole seconds, rounded up, from 1 to the longest wait
// a client follows.
func connectRetryAfterSeconds(wait time.Duration) int {
	seconds := int64((wait + time.Second - 1) / time.Second)
	maxSeconds := int64(connect.PlatformRetryAfterMaxTimeout / time.Second)
	return int(min(max(seconds, 1), maxSeconds))
}
