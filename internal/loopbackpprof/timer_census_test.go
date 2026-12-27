package loopbackpprof

// The timer census the listener serves (/debug/timercensus): one runs only
// for a request, for its bounded time, one at a time, and none is left behind
// however the request ends. The census itself is the service's
// (server timer_census_report.go, connect/timer_census.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// A service's census that counts its starts and refuses to run twice at once.
type testCensus struct {
	running     atomic.Bool
	startCount  atomic.Int32
	finishCount atomic.Int32
}

func (self *testCensus) start() (func() string, error) {
	if !self.running.CompareAndSwap(false, true) {
		return nil, errors.New("the test's census is running")
	}
	self.startCount.Add(1)
	return func() string {
		self.finishCount.Add(1)
		self.running.Store(false)
		return "the test's report\n"
	}, nil
}

// Requires that count censuses ran and all of them ended.
func (self *testCensus) requireEnded(t *testing.T, what string, count int32) {
	t.Helper()
	if starts, finishes := self.startCount.Load(), self.finishCount.Load(); starts != count || finishes != count || self.running.Load() {
		t.Errorf("%s: %d censuses started and %d ended, want %d of each", what, starts, finishes, count)
	}
}

// No census runs until a request asks for one. It lasts the request's
// seconds, the default without them, and never more than the cap, and its
// text is the answer. A malformed request, or another method, starts none.
func TestLoopbackPprofRunsATimerCensusOnlyOnRequest(t *testing.T) {
	settings := DefaultSettings()
	census := &testCensus{}
	settings.StartTimerCensus = census.start
	waits := make(chan time.Duration, 1)
	settings.timerCensusWaitForTest = func(_ context.Context, duration time.Duration) time.Duration {
		if !census.running.Load() {
			t.Error("the wait began without a census")
		}
		waits <- duration
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	if status, _ := testPprofGet(listener, "/debug/pprof/heap"); status != http.StatusOK {
		t.Errorf("a heap profile answered %d, want 200", status)
	}
	census.requireEnded(t, "before a request", 0)

	count := int32(0)
	for _, c := range []struct {
		query    string
		duration time.Duration
	}{
		{query: "", duration: 30 * time.Second},
		{query: "?seconds=1", duration: 1 * time.Second},
		{query: "?seconds=60", duration: 60 * time.Second},
		{query: "?seconds=61", duration: 60 * time.Second},
		{query: "?seconds=9223372036854775807", duration: 60 * time.Second},
	} {
		status, body := testPprofGet(listener, "/debug/timercensus"+c.query)
		if status != http.StatusOK || string(body) != "the test's report\n" {
			t.Fatalf("GET /debug/timercensus%s answered %d %q", c.query, status, body)
		}
		if duration := <-waits; duration != c.duration {
			t.Errorf("GET /debug/timercensus%s counted for %s, want %s", c.query, duration, c.duration)
		}
		count += 1
		census.requireEnded(t, "a request"+c.query, count)
	}
	for _, query := range []string{"?seconds=0", "?seconds=-1", "?seconds=1.5", "?seconds=", "?seconds=1&seconds=1", "?debug=1"} {
		if status, _ := testPprofGet(listener, "/debug/timercensus"+query); status != http.StatusBadRequest {
			t.Errorf("GET /debug/timercensus%s answered %d, want 400", query, status)
		}
	}
	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
		if status, _, _ := testPprofRequest(method, listener.address.Port, "/debug/timercensus"); status != http.StatusMethodNotAllowed {
			t.Errorf("%s /debug/timercensus answered %d, want 405", method, status)
		}
	}
	census.requireEnded(t, "refused requests", count)
}

// A second census is refused with 409 while one runs, and leaves it running.
// A profile can be taken meanwhile.
func TestLoopbackPprofRefusesASecondTimerCensus(t *testing.T) {
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 3
	census := &testCensus{}
	settings.StartTimerCensus = census.start
	started := make(chan struct{})
	release := make(chan struct{})
	settings.timerCensusWaitForTest = func(context.Context, time.Duration) time.Duration {
		close(started)
		<-release
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	statuses := make(chan int, 1)
	go func() {
		status, _ := testPprofGet(listener, "/debug/timercensus")
		statuses <- status
	}()
	testPprofAwaitWait(t, started)
	if status, body := testPprofGet(listener, "/debug/timercensus"); status != http.StatusConflict || string(body) != "the test's census is running\n" {
		t.Errorf("a second census answered %d %q, want 409 with the reason", status, body)
	}
	if !census.running.Load() {
		t.Error("the refused census ended the running one")
	}
	if status, _ := testPprofGet(listener, "/debug/pprof/heap"); status != http.StatusOK {
		t.Errorf("a snapshot during the census answered %d, want 200", status)
	}
	close(release)
	if status := <-statuses; status != http.StatusOK {
		t.Errorf("the census answered %d, want 200", status)
	}
	census.requireEnded(t, "one census and one refusal", 1)
}

// A census takes one of the listener's places, so past them it is refused
// without starting.
func TestLoopbackPprofTimerCensusTakesAPlace(t *testing.T) {
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 1
	census := &testCensus{}
	settings.StartTimerCensus = census.start
	started := make(chan struct{})
	release := make(chan struct{})
	settings.timerCensusWaitForTest = func(context.Context, time.Duration) time.Duration {
		close(started)
		<-release
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	statuses := make(chan int, 1)
	go func() {
		status, _ := testPprofGet(listener, "/debug/timercensus")
		statuses <- status
	}()
	testPprofAwaitWait(t, started)
	for _, path := range []string{"/debug/timercensus", "/debug/pprof/heap"} {
		if status, _ := testPprofGet(listener, path); status != http.StatusServiceUnavailable {
			t.Errorf("GET %s during the one place's census answered %d, want 503", path, status)
		}
	}
	close(release)
	if status := <-statuses; status != http.StatusOK {
		t.Errorf("the census answered %d, want 200", status)
	}
	census.requireEnded(t, "one place", 1)
}

// A client that goes away ends its census at once rather than after its
// seconds, so an abandoned request costs nothing more.
func TestLoopbackPprofEndsATimerCensusWhoseClientLeft(t *testing.T) {
	settings := DefaultSettings()
	census := &testCensus{}
	started := make(chan struct{})
	finished := make(chan struct{})
	settings.StartTimerCensus = func() (func() string, error) {
		finish, err := census.start()
		return func() string {
			defer close(finished)
			return finish()
		}, err
	}
	settings.timerCensusWaitForTest = func(_ context.Context, duration time.Duration) time.Duration {
		close(started)
		// the real wait, which only the request's end can cut short
		return duration
	}
	listener, _ := testPprofListener(t, settings)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/debug/timercensus?seconds=60", listener.address.Port), nil)
	if err != nil {
		t.Fatal(err)
	}
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		if response, err := client.Do(request); err == nil {
			response.Body.Close()
			t.Error("the canceled request was answered")
		}
	}()
	testPprofAwaitWait(t, started)
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		// a hang guard, half the census's length
		t.Fatal("the census outlived its client")
	}
	<-requestDone
	census.requireEnded(t, "a client that left", 1)
}

// Close ends a census in flight at once and waits for its end.
func TestLoopbackPprofCloseEndsATimerCensusInFlight(t *testing.T) {
	settings := DefaultSettings()
	census := &testCensus{}
	settings.StartTimerCensus = census.start
	started := make(chan struct{})
	settings.timerCensusWaitForTest = func(_ context.Context, duration time.Duration) time.Duration {
		close(started)
		return duration
	}
	listener, err := New(Connect, settings, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		testPprofGet(listener, "/debug/timercensus?seconds=60")
	}()
	testPprofAwaitWait(t, started)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		listener.Close()
	}()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("Close waited out the census")
	}
	census.requireEnded(t, "the listener's close", 1)
	<-requestDone
}

// A census whose wait panics, which net/http recovers, still ends and gives
// back its place.
func TestLoopbackPprofEndsATimerCensusThatPanics(t *testing.T) {
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 1
	census := &testCensus{}
	settings.StartTimerCensus = census.start
	var waitCount atomic.Int32
	settings.timerCensusWaitForTest = func(context.Context, time.Duration) time.Duration {
		if waitCount.Add(1) == 1 {
			panic("the test's panic during a census")
		}
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	if status, _ := testPprofGet(listener, "/debug/timercensus"); status == http.StatusOK {
		t.Error("the panicking census answered 200")
	}
	census.requireEnded(t, "a panic", 1)
	if status, _ := testPprofGet(listener, "/debug/timercensus"); status != http.StatusOK {
		t.Errorf("the census after a panic answered %d, want 200", status)
	}
	census.requireEnded(t, "a census after the panic", 2)
}
