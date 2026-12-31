// HandleRequestError1 counts the end of a request's own deadline instead of
// reporting it.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Work whose request ran out of time raises the deadline, plain, wrapped or
// from a socket: counted, without an unexpected-error report. A timeout while
// the request still has time, a deadline joined with any other failure, a
// failure of its own after the deadline and text are still reported, a
// cancellation is neither, and every raise reaches its handler with its cause.
func TestHandleRequestErrorCountsTheRequestsDeadline(t *testing.T) {
	reports := []string{}
	logf := unexpectedErrorLogf
	unexpectedErrorLogf = func(format string, args ...any) { reports = append(reports, fmt.Sprintf(format, args...)) }
	defer func() { unexpectedErrorLogf = logf }()

	ended, cancelEnded := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelEnded()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	socketTimeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	other := errors.New("synthetic invariant failure")
	for _, c := range []struct {
		name    string
		ctx     context.Context
		value   any
		counted bool
		report  bool
	}{
		{name: "the deadline", ctx: ended, value: context.DeadlineExceeded, counted: true},
		{name: "the deadline, wrapped", ctx: ended, value: fmt.Errorf("synthetic read: %w", context.DeadlineExceeded), counted: true},
		{name: "a socket's deadline", ctx: ended, value: socketTimeout, counted: true},
		{name: "a socket's deadline and its shutdown", ctx: ended, value: errors.Join(socketTimeout, context.Canceled), counted: true},
		{name: "a timeout while the request has time", ctx: context.Background(), value: context.DeadlineExceeded, report: true},
		{name: "a timeout of a canceled request", ctx: canceled, value: socketTimeout, report: true},
		{name: "the deadline joined with a failure", ctx: ended, value: errors.Join(context.DeadlineExceeded, other), report: true},
		{name: "a failure after the deadline", ctx: ended, value: other, report: true},
		{name: "text after the deadline", ctx: ended, value: "context deadline exceeded", report: true},
		{name: "a shutdown", ctx: canceled, value: context.Canceled},
	} {
		reports = nil
		counted := testutil.ToFloat64(requestDeadlineRecoveredCounter)
		var handled error
		result := HandleRequestError1(c.ctx, func() int { raiseRequestDeadlineTest(c.value); return 1 }, func(err error) int { handled = err; return 2 })
		if result != 2 || handled == nil {
			t.Errorf("%s: result %d, handled %v; want the handler's 2", c.name, result, handled)
		}
		if cause, ok := c.value.(error); ok && !errors.Is(handled, cause) {
			t.Errorf("%s: the handler got %v, without the raise's cause", c.name, handled)
		}
		if delta := testutil.ToFloat64(requestDeadlineRecoveredCounter) - counted; (delta == 1) != c.counted || delta != 0 && delta != 1 {
			t.Errorf("%s: counted %v deadlines", c.name, delta)
		}
		if (len(reports) == 1) != c.report || 1 < len(reports) {
			t.Errorf("%s: reported %d times", c.name, len(reports))
		}
		// the report still names the function that raised
		for _, report := range reports {
			if !strings.Contains(report, "raiseRequestDeadlineTest") {
				t.Errorf("%s: the report lost the raise's stack", c.name)
			}
		}
	}
	if result := HandleRequestError1(ended, func() int { return 1 }); result != 1 {
		t.Errorf("work that raised nothing returned %d, want 1", result)
	}

	// a pair of results takes the same path
	for value, wantReports := range map[error]int{context.DeadlineExceeded: 0, other: 1} {
		reports = nil
		counted := testutil.ToFloat64(requestDeadlineRecoveredCounter)
		result, err := HandleRequestError2(ended, func() (int, error) { raiseRequestDeadlineTest(value); return 1, nil }, func(err error) (int, error) { return 2, err })
		if result != 2 || !errors.Is(err, value) {
			t.Errorf("a pair after %v: %d, %v; want the handler's 2 with the cause", value, result, err)
		}
		if delta := testutil.ToFloat64(requestDeadlineRecoveredCounter) - counted; int(delta) != 1-wantReports || len(reports) != wantReports {
			t.Errorf("a pair after %v: counted %v and reported %d, want %d reports", value, delta, len(reports), wantReports)
		}
	}
	if result, err := HandleRequestError2(ended, func() (int, error) { return 1, nil }); result != 1 || err != nil {
		t.Errorf("a pair of work that raised nothing returned %d, %v, want 1", result, err)
	}
}

// Raises value from a frame of its own.
//
//go:noinline
func raiseRequestDeadlineTest(value any) {
	panic(value)
}
