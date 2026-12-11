// The notes of connections admitted without their address's rate limit, and of
// those the limit refused.
//
// The limit's counters live in Redis. When Redis fails a connection, or does
// not answer it in time, the connection is admitted uncounted
// (server.ConnectionRateLimit.OpenErr), so an outage of Redis doesn't refuse
// every new connection; the front's own caps of an address's connections and
// requests, which need no Redis, still hold. Each such admission is counted in
// urnetwork_connect_rate_limit_open_admissions_total by transport and failure.
// Each refusal is counted in urnetwork_connect_rate_limit_refusals_total by
// transport and the limit (transport_rate_limit_refusal.go). Both are logged:
// the first at once, then at most one line per interval with the count since
// the last line and the latest cause, so a long outage or a saturated network
// shows and a burst does not flood the log. Neither names a client. The log's
// bound is the process's, like the log it writes.
//
// Safe for concurrent use.
package connect

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The failures an uncounted admission is counted by.
const (
	// the store did not answer within the admission's StoreTimeout
	connectRateLimitOpenFailureTimeout = "timeout"
	// the store answered with an error, or could not be reached
	connectRateLimitOpenFailureError = "error"
)

var connectRateLimitOpenAdmissionsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "rate_limit_open_admissions_total",
		Help:      "Connections admitted without their address's rate limit because its Redis failed or did not answer in time, by transport and failure",
	},
	[]string{"transport", "failure"},
)

func init() {
	prometheus.MustRegister(connectRateLimitOpenAdmissionsCounter)
	for _, transport := range []string{connectTransportH1, connectTransportH3} {
		for _, failure := range []string{connectRateLimitOpenFailureTimeout, connectRateLimitOpenFailureError} {
			connectRateLimitOpenAdmissionsCounter.WithLabelValues(transport, failure)
		}
	}
}

// between log lines
const connectRateLimitLogInterval = time.Minute

// Logs one kind of rate limit event, at most one line per interval after the
// first.
type connectRateLimitLog struct {
	logf func(format string, args ...any)
	// what the lines count
	what     string
	interval time.Duration
	now      func() time.Time

	stateLock sync.Mutex
	// zero before the first line
	lastLineTime time.Time
	// events since the last line
	count int
}

// A log of uncounted admissions, with the default interval and clock.
func newConnectRateLimitOpenLog(logf func(format string, args ...any)) *connectRateLimitLog {
	return &connectRateLimitLog{
		logf:     logf,
		what:     "admitted without the rate limit",
		interval: connectRateLimitLogInterval,
		now:      time.Now,
	}
}

var defaultConnectRateLimitOpenLog = newConnectRateLimitOpenLog(glog.Infof)

// Logs one event of the transport and its cause, or leaves it to the next line.
func (self *connectRateLimitLog) record(transport string, cause error) {
	line := func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.count += 1
		now := self.now()
		window := "first"
		if !self.lastLineTime.IsZero() {
			sinceLastLine := now.Sub(self.lastLineTime)
			if sinceLastLine < self.interval {
				return ""
			}
			window = fmt.Sprintf("in %s", sinceLastLine.Round(time.Second))
		}
		count := self.count
		self.lastLineTime = now
		self.count = 0
		return fmt.Sprintf("[t]%s (%s): %d; latest %s: %s", self.what, window, count, transport, cause)
	}()
	if line != "" {
		self.logf("%s\n", line)
	}
}

// Counts and logs one admission of the transport that went ahead uncounted for
// openErr. A nil openErr, the admission the store counted, is no note.
func noteConnectRateLimitOpen(transport string, openErr error) {
	if openErr == nil {
		return
	}
	failure := connectRateLimitOpenFailureError
	if errors.Is(openErr, server.ErrConnectionRateLimitStoreTimeout) {
		failure = connectRateLimitOpenFailureTimeout
	}
	connectRateLimitOpenAdmissionsCounter.WithLabelValues(transport, failure).Inc()
	defaultConnectRateLimitOpenLog.record(transport, openErr)
}
