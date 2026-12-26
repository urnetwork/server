package connect

// The Connect rate limit on the H3 path when its Redis is down, slow, hung or
// answers late, when an address is over a limit, and when its client leaves
// meanwhile. The production limiter runs against a Redis in memory
// (testFailureRedis), and, for what a hung Redis costs, against go-redis's own
// sockets and timeouts over in-memory pipes (testFailureRedisWire).
//
// A store that fails or is late admits the connection uncounted. A client over a
// limit is closed with the front's connection cap code; it reads every other
// one of these ends as a close with application code 0 and no reason, as it
// reads any drop, and redials.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/server/v2026"
)

// What the process counted of uncounted admissions, by transport and failure.
func testFailureOpenAdmissions(transport string, failure string) float64 {
	return testutil.ToFloat64(connectRateLimitOpenAdmissionsCounter.WithLabelValues(transport, failure))
}

// A connect connection whose rate limit can't be charged, because Redis refuses
// every command, with an error that names a lost connection or not, is admitted
// uncounted: its session opens, the admission is counted as an uncounted one,
// and nothing is charged or released. The front's own cap of the address still
// counts it. Once Redis is back the next is charged.
func TestConnectH3FailureRateLimitStoreDownAdmitsUncounted(t *testing.T) {
	for _, storeErr := range []error{
		errors.New("dial tcp 192.0.2.1:6379: i/o timeout"),
		errors.New("LOADING Redis is loading the dataset in memory"),
		errors.New("synthetic"),
	} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			openBefore := testFailureOpenAdmissions(connectTransportH3, connectRateLimitOpenFailureError)
			memoryRedis.fail(storeErr)
			startTime := time.Now()
			clientSession := env.dialSession("192.0.2.10:40000", false)
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%v: the session opened after %s", storeErr, elapsed)
			}
			if open := testFailureOpenAdmissions(connectTransportH3, connectRateLimitOpenFailureError) - openBefore; open != 1 {
				t.Fatalf("%v: %v uncounted admissions were counted", storeErr, open)
			}
			if taken := env.slotsTaken("192.0.2.10"); taken != 1 {
				t.Fatalf("%v: the front counts %d connections of the address", storeErr, taken)
			}
			clientSession.dial.conn.CloseWithError(0, "")
			env.waitReleased(storeErr.Error(), time.Minute)
			env.expectNoSlotHeld(storeErr.Error(), "192.0.2.10")
			if charged, released := memoryRedis.totals(); len(charged) != 0 || len(released) != 0 {
				t.Fatalf("%v: charged %v, released %v", storeErr, charged, released)
			}
			clientSession.dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%v: %d goroutines, %d before the client", storeErr, goroutines, goroutinesBefore)
			}

			// back up, it charges the next dial
			memoryRedis.fail(nil)
			clientSession = env.dialSession("192.0.2.11:40000", false)
			if charges := memoryRedis.chargeCount(); charges != 1 {
				t.Fatalf("%v: %d charges once Redis is back", storeErr, charges)
			}
			clientSession.dial.conn.CloseWithError(0, "")
			env.waitReleased("the next session", time.Minute)
		})
	}
}

// Only the store's failure admits uncounted: an address over a limit is
// refused, and a connection that ended is not admitted, whatever the store does
// then.
func TestConnectionRateLimitFailsOpenOnlyForItsStore(t *testing.T) {
	settings := DefaultConnectionRateLimitSettings()
	limit := func(t *testing.T, ctx context.Context) *ConnectionRateLimit {
		rateLimit, err := NewConnectionRateLimit(ctx, "192.0.2.10:40000", server.NewId(), settings)
		if err != nil {
			t.Fatal(err)
		}
		return rateLimit
	}
	storeErr := errors.New("synthetic")
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		rateLimit := limit(t, t.Context())
		err, disconnect := rateLimit.Admit()
		if err != nil || rateLimit.OpenErr() != nil {
			t.Fatalf("a healthy store: %v, open %v", err, rateLimit.OpenErr())
		}
		disconnect()

		memoryRedis.fail(storeErr)
		rateLimit = limit(t, t.Context())
		err, disconnect = rateLimit.Admit()
		disconnect()
		if err != nil || !errors.Is(rateLimit.OpenErr(), storeErr) {
			t.Fatalf("a failed store: %v, open %v", err, rateLimit.OpenErr())
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		rateLimit = limit(t, ended)
		err, disconnect = rateLimit.Admit()
		disconnect()
		if err == nil || rateLimit.OpenErr() != nil {
			t.Fatalf("an ended connection: %v, open %v", err, rateLimit.OpenErr())
		}
		memoryRedis.fail(nil)

		memoryRedis.preload(0, int64(settings.MaxTotalConnectionCount))
		rateLimit = limit(t, t.Context())
		err, disconnect = rateLimit.Admit()
		disconnect()
		if err == nil || rateLimit.OpenErr() != nil {
			t.Fatalf("over the total: %v, open %v", err, rateLimit.OpenErr())
		}
		memoryRedis.preload(0, 0)

		// a store that answers late: admitted at StoreTimeout, and what it
		// charged meanwhile is released once it answers
		release := memoryRedis.holdCommands()
		rateLimit = limit(t, t.Context())
		startTime := time.Now()
		err, disconnect = rateLimit.Admit()
		if err != nil || !errors.Is(rateLimit.OpenErr(), server.ErrConnectionRateLimitStoreTimeout) || time.Since(startTime) != settings.StoreTimeout {
			t.Fatalf("a late store: %v, open %v after %s", err, rateLimit.OpenErr(), time.Since(startTime))
		}
		disconnect()
		// a connection that ends while it waits is let go at once
		leaving, leave := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, leave)
		rateLimit = limit(t, leaving)
		startTime = time.Now()
		err, disconnect = rateLimit.Admit()
		disconnect()
		if err == nil || rateLimit.OpenErr() != nil || time.Since(startTime) != time.Second {
			t.Fatalf("a client that left: %v, open %v after %s", err, rateLimit.OpenErr(), time.Since(startTime))
		}
		release()
		synctest.Wait()
		charged, released := memoryRedis.totals()
		if !maps.Equal(charged, released) {
			t.Fatalf("charged %v, released %v", charged, released)
		}
	})
}

// Uncounted admissions are logged at once, then at most once an interval, with
// how many there were since the last line and the latest failure, and name no
// client.
func TestConnectRateLimitOpenLogBoundsItsLines(t *testing.T) {
	lines := []string{}
	now := time.Unix(0, 0)
	openLog := newConnectRateLimitOpenLog(func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	openLog.now = func() time.Time { return now }
	for range 3 {
		for range 100 {
			openLog.record(connectTransportH3, errors.New("synthetic"))
		}
		now = now.Add(openLog.interval)
	}
	openLog.record(connectTransportH1, server.ErrConnectionRateLimitStoreTimeout)
	want := []string{
		"[t]admitted without the rate limit (first): 1; latest h3: synthetic\n",
		"[t]admitted without the rate limit (in 1m0s): 100; latest h3: synthetic\n",
		"[t]admitted without the rate limit (in 1m0s): 100; latest h3: synthetic\n",
		"[t]admitted without the rate limit (in 1m0s): 100; latest h1: the connection rate limit store timed out\n",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
}

// A Redis that answers late delays admission by its lateness, and by
// StoreTimeout at most: past it the connection is admitted uncounted, well
// inside the time its client waits for the auth answer, and what Redis charged
// is released once it has.
func TestConnectH3FailureRateLimitStoreSlow(t *testing.T) {
	storeTimeout := DefaultConnectionRateLimitSettings().StoreTimeout
	for _, delay := range []time.Duration{storeTimeout / 2, 20 * time.Second, 40 * time.Second} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			openBefore := testFailureOpenAdmissions(connectTransportH3, connectRateLimitOpenFailureTimeout)
			release := memoryRedis.holdCommands()
			time.AfterFunc(delay, release)
			startTime := time.Now()
			dial := env.dialConnect("192.0.2.10:40000")
			env.openSession(dial, false)
			want := min(delay, storeTimeout)
			if elapsed := time.Since(startTime); elapsed < want || want+time.Second < elapsed {
				t.Fatalf("a Redis %s late: the session opened after %s, want %s", delay, elapsed, want)
			}
			wantOpen := 0.0
			if storeTimeout < delay {
				wantOpen = 1
			}
			if open := testFailureOpenAdmissions(connectTransportH3, connectRateLimitOpenFailureTimeout) - openBefore; open != wantOpen {
				t.Fatalf("a Redis %s late: %v uncounted admissions were counted, want %v", delay, open, wantOpen)
			}
			dial.conn.CloseWithError(0, "")
			time.Sleep(delay)
			env.waitReleased(fmt.Sprintf("a Redis %s late", delay), time.Minute)
			env.expectNoSlotHeld(fmt.Sprintf("a Redis %s late", delay), "192.0.2.10")
			dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("a Redis %s late: %d goroutines, %d before the client", delay, goroutines, goroutinesBefore)
			}
			if charged, released := memoryRedis.totals(); !maps.Equal(charged, released) {
				t.Fatalf("a Redis %s late: charged %v, released %v", delay, charged, released)
			}
		})
	}
}

// A connection waiting on Redis is let go at once when its client leaves, or
// when the handler closes.
func TestConnectH3FailureRateLimitStoreWaitEndsWithItsConnection(t *testing.T) {
	ends := []struct {
		what string
		end  func(env *testFailureEnv, dial *testFailureDial)
	}{
		{
			what: "its client leaves",
			end: func(_ *testFailureEnv, dial *testFailureDial) {
				dial.conn.CloseWithError(0x17, "leaving")
			},
		},
		{
			what: "the handler closes",
			end: func(env *testFailureEnv, _ *testFailureDial) {
				env.handler.Close()
			},
		},
	}
	for _, end := range ends {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			release := memoryRedis.holdCommands()
			defer release()
			dial := env.dialConnect("192.0.2.10:40000")
			waitTestFailure(t, time.Second, "the rate limit's commands", func() bool {
				return 0 < memoryRedis.commands()
			})
			end.end(env, dial)
			env.waitReleased(end.what, 10*testFailureLatency)
			env.expectNoSlotHeld(end.what, "192.0.2.10")
			<-dial.conn.Context().Done()
		})
	}
}

// An address over a limit is closed at once, whatever the limit and by how
// much, with the code of the front's connection cap: its client waits on that
// code before its next dial (connect transport_retry_after.go), where one left
// without an answer times out on it and dials again. Its charge is released
// with it, so the address's total is what it was.
func TestConnectH3FailureRateLimitRefusesAtOnce(t *testing.T) {
	settings := DefaultConnectionRateLimitSettings()
	burst := int64(settings.BurstConnectionCount)
	total := int64(settings.MaxTotalConnectionCount)
	cases := []struct {
		what         string
		preloadBurst int64
		preloadTotal int64
		admitted     bool
	}{
		{what: "the last of the burst and the total", preloadBurst: burst - 1, preloadTotal: total - 1, admitted: true},
		{what: "one past the burst", preloadBurst: burst},
		{what: "one past the total", preloadTotal: total},
		{what: "one past both", preloadBurst: burst, preloadTotal: total},
		{what: "a hundred past the burst", preloadBurst: burst + 99},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			memoryRedis.preload(c.preloadBurst, c.preloadTotal)
			dial := env.dialConnect("192.0.2.10:40000")
			startTime := time.Now()
			if c.admitted {
				env.openSession(dial, false)
				dial.conn.CloseWithError(0, "")
			} else {
				expectTestFailureClose(t, c.what, dial.conn, frontQuicErrorCodeRateLimited, "too many connections")
				if elapsed := time.Since(startTime); 2*testFailureLatency < elapsed {
					t.Fatalf("%s: closed after %s, want at most a round trip", c.what, elapsed)
				}
			}
			env.waitReleased(c.what, time.Minute)
			env.expectNoSlotHeld(c.what, "192.0.2.10")
			if charges := memoryRedis.chargeCount(); charges != 1 {
				t.Fatalf("%s: %d charges", c.what, charges)
			}
			dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the client", c.what, goroutines, goroutinesBefore)
			}
		})
	}
}

// Refused dials hold nothing: however many an address over its total makes, one
// after another, its slots under the front's cap are free, its total is what it
// was and no wait of the handler is left, so they can't keep the address at its
// limit, as a refusal that was kept waiting did.
func TestConnectH3FailureRateLimitRefusalsHoldNothing(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		goroutinesBefore := testFailureGoroutineCount(t)
		memoryRedis.preload(0, int64(env.handler.settings.MaxTotalConnectionCount))
		for i := range 8 {
			dial := env.dialConnect(fmt.Sprintf("192.0.2.10:%d", 40000+i))
			expectTestFailureClose(t, "a refused dial", dial.conn, frontQuicErrorCodeRateLimited, "too many connections")
			dial.close()
		}
		env.waitReleased("the refused dials", 10*testFailureLatency)
		env.expectNoSlotHeld("the refused dials", "192.0.2.10")
		if charges := memoryRedis.chargeCount(); charges != 8 {
			t.Fatalf("%d charges, want one for each dial", charges)
		}
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the clients", goroutines, goroutinesBefore)
		}
	})
}

// Admit refuses an address over a limit at once and asks it to wait until the
// refused budget frees, as far as the counters tell: the end of the burst
// window, or the total's wait, TotalConnectionRetryAfter and a draw in
// [0, TotalConnectionRetryAfterJitter); the later of the two when both refuse,
// named the total. Before, h1 kept such a connection waiting a delay first,
// half a second for each connection past the burst and 30 s past the total.
func TestConnectionRateLimitRefusalWaitsUntilItsBudgetFrees(t *testing.T) {
	settings := DefaultConnectionRateLimitSettings()
	burst := int64(settings.BurstConnectionCount)
	total := int64(settings.MaxTotalConnectionCount)
	// the bubble's clock starts at a window's start, and the refusals come
	// this far into it
	const intoWindow = 12500 * time.Millisecond
	burstWait := settings.BurstDuration - intoWindow
	exactTotal := *settings
	exactTotal.TotalConnectionRetryAfterJitter = 0
	cases := []struct {
		what         string
		settings     *ConnectionRateLimitSettings
		preloadBurst int64
		preloadTotal int64
		message      string
		limit        string
		// the wait, a range for the total's draw
		minRetryAfter time.Duration
		maxRetryAfter time.Duration
	}{
		{what: "one past the burst", settings: settings, preloadBurst: burst, message: "Burst connection count exceeded.", limit: server.ConnectionRateLimitBurst, minRetryAfter: burstWait, maxRetryAfter: burstWait},
		{what: "a hundred past the burst", settings: settings, preloadBurst: burst + 99, message: "Burst connection count exceeded.", limit: server.ConnectionRateLimitBurst, minRetryAfter: burstWait, maxRetryAfter: burstWait},
		{what: "past the total", settings: &exactTotal, preloadTotal: total, message: "Total connection count exceeded.", limit: server.ConnectionRateLimitTotal, minRetryAfter: exactTotal.TotalConnectionRetryAfter, maxRetryAfter: exactTotal.TotalConnectionRetryAfter},
		{what: "past the total, drawn", settings: settings, preloadTotal: total, message: "Total connection count exceeded.", limit: server.ConnectionRateLimitTotal, minRetryAfter: settings.TotalConnectionRetryAfter, maxRetryAfter: settings.TotalConnectionRetryAfter + settings.TotalConnectionRetryAfterJitter - 1},
		{what: "past both", settings: settings, preloadBurst: burst, preloadTotal: total, message: "Total connection count exceeded.", limit: server.ConnectionRateLimitTotal, minRetryAfter: burstWait, maxRetryAfter: burstWait},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			time.Sleep(intoWindow)
			memoryRedis.preload(c.preloadBurst, c.preloadTotal)
			rateLimit, err := NewConnectionRateLimit(t.Context(), "192.0.2.10:40000", server.NewId(), c.settings)
			if err != nil {
				t.Fatal(err)
			}
			startTime := time.Now()
			err, disconnect := rateLimit.Admit()
			disconnect()
			var limitErr *server.ConnectionRateLimitError
			if !errors.As(err, &limitErr) || limitErr.Error() != c.message || limitErr.Limit != c.limit {
				t.Fatalf("%s: Admit: %v", c.what, err)
			}
			if elapsed := time.Since(startTime); elapsed != 0 {
				t.Fatalf("%s: Admit waited %s", c.what, elapsed)
			}
			if limitErr.RetryAfter < c.minRetryAfter || c.maxRetryAfter < limitErr.RetryAfter {
				t.Fatalf("%s: retry after %s, want [%s, %s]", c.what, limitErr.RetryAfter, c.minRetryAfter, c.maxRetryAfter)
			}
		})
	}
}

// Retry-After is the refusal's wait in whole seconds, rounded up, at least 1
// and at most the longest wait a client follows.
func TestConnectRetryAfterSecondsRoundsUpWithinTheClientsBound(t *testing.T) {
	cases := []struct {
		wait time.Duration
		want int
	}{
		{wait: -time.Second, want: 1},
		{wait: 0, want: 1},
		{wait: time.Millisecond, want: 1},
		{wait: time.Second, want: 1},
		{wait: time.Second + time.Microsecond, want: 2},
		{wait: 47500 * time.Millisecond, want: 48},
		{wait: time.Minute, want: 60},
		{wait: time.Hour, want: 60},
	}
	for _, c := range cases {
		if got := connectRetryAfterSeconds(c.wait); got != c.want {
			t.Errorf("connectRetryAfterSeconds(%s) = %d, want %d", c.wait, got, c.want)
		}
	}
}

// The rate limit counts by network, a /29 of IPv4 and a /56 of IPv6, so every
// client of one shares its limits, and the limit of one leaves the next alone.
func TestConnectH3FailureRateLimitIsSharedByANetwork(t *testing.T) {
	cases := []struct {
		what      string
		addresses []string
		// the networks they are of
		networkCount int
	}{
		{what: "one /29", addresses: []string{"192.0.2.8:40000", "192.0.2.15:40000"}, networkCount: 1},
		{what: "two /29s", addresses: []string{"192.0.2.15:40000", "192.0.2.16:40000"}, networkCount: 2},
		{what: "one /56", addresses: []string{"[2001:db8:0:100::1]:40000", "[2001:db8:0:1ff::1]:40000"}, networkCount: 1},
		{what: "two /56s", addresses: []string{"[2001:db8:0:1ff::1]:40000", "[2001:db8:0:200::1]:40000"}, networkCount: 2},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			dials := []*testFailureDial{}
			for _, address := range c.addresses {
				dial := env.startDial(env.network.client(t, address), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), nil)
				<-dial.done
				if dial.err != nil {
					t.Fatalf("%s: %v", c.what, dial.err)
				}
				dials = append(dials, dial)
			}
			waitTestFailure(t, time.Second, "the charges", func() bool {
				return memoryRedis.chargeCount() == int64(len(dials))
			})
			if charged, _ := memoryRedis.totals(); len(charged) != c.networkCount {
				t.Fatalf("%s: charged to %d networks, want %d", c.what, len(charged), c.networkCount)
			}
			for _, dial := range dials {
				dial.conn.CloseWithError(0, "")
			}
			env.waitReleased(c.what, time.Minute)
		})
	}
}

// A connection whose context has ended when its rate limit would be charged,
// as when its client or the handler closed meanwhile, charges nothing and is
// not admitted. The dispatch gives back its slot and its window, and the front
// serves on.
func TestConnectH3FailureRateLimitEndedConnectionChargesNothing(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		var env *testFailureEnv
		env = newTestFailureEnv(t, memoryRedis, &testFailureOptions{
			// serves each connection on a handler whose context has ended.
			// Whether the handshake wait sees the handshake or the context first
			// is the runtime's choice, so enough connections meet both
			serveConnect: func(conn *quic.Conn, carrier ResidentCarrier) bool {
				env.handler.cancel()
				env.handler.quicWindowBudget.grant(conn, 1024)
				env.handler.serveQuicConn(conn, conn.LocalAddr().String(), carrier)
				return true
			},
		})
		goroutinesBefore := testFailureGoroutineCount(t)
		// within the address cap of 50
		for i := range 40 {
			dial := env.startDial(env.network.client(t, fmt.Sprintf("192.0.2.10:%d", 40000+i)), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), nil)
			<-dial.done
			if dial.err != nil {
				t.Fatal(dial.err)
			}
			env.expectResult("the connection", testFailureServedResult(frontPortQuic, frontQuicResultConnect))
			expectTestFailureClose(t, "the connection", dial.conn, 0, "")
			dial.close()
		}
		env.waitReleased("the connections", time.Second)
		env.expectNoSlotHeld("the connections", "192.0.2.10")
		if commands := memoryRedis.commands(); commands != 0 {
			t.Fatalf("%d Redis commands", commands)
		}
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the clients", goroutines, goroutinesBefore)
		}
	})
}

// A Redis the process's own go-redis client talks to over in-memory pipes, so
// the client's timeouts and retries are the production ones. It serves the rate
// limit's commands, and once hung applies what it reads and answers nothing,
// as a Redis whose replies are lost.
type testFailureRedisWire struct {
	hung atomic.Bool

	stateLock sync.Mutex
	keyCounts map[string]int64
	released  chan struct{}
	workers   sync.WaitGroup
}

// Puts a wire-level Redis behind the process's pool for the rest of the bubble,
// whose pools close with it. Nothing of the test may use Redis by then, so it
// installs the wire before its front, whose own close then comes first.
func installTestFailureRedisWire(t testing.TB) *testFailureRedisWire {
	t.Helper()
	wire := &testFailureRedisWire{
		keyCounts: map[string]int64{},
		released:  make(chan struct{}),
	}
	openTestFailureRedis(t, wire)
	t.Cleanup(func() {
		close(wire.released)
		server.RedisReset()
		wire.workers.Wait()
	})
	return wire
}

// redis.Hook: every connection is a pipe to the wire's own server.
func (self *testFailureRedisWire) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		self.workers.Go(func() {
			defer serverConn.Close()
			self.serve(serverConn)
		})
		return clientConn, nil
	}
}

// redis.Hook: go-redis's own.
func (self *testFailureRedisWire) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

// redis.Hook: go-redis's own.
func (self *testFailureRedisWire) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// One command off the wire.
func (self *testFailureRedisWire) readCommand(reader *bufio.Reader) ([]string, error) {
	readCount := func(prefix string) (int, error) {
		line, err := reader.ReadString('\n')
		if err != nil {
			return 0, err
		}
		if !strings.HasPrefix(line, prefix) {
			return 0, fmt.Errorf("unexpected %q", line)
		}
		return strconv.Atoi(strings.TrimSpace(line[len(prefix):]))
	}
	argCount, err := readCount("*")
	if err != nil {
		return nil, err
	}
	args := make([]string, argCount)
	for i := range args {
		byteCount, err := readCount("$")
		if err != nil {
			return nil, err
		}
		value := make([]byte, byteCount+2)
		if _, err := io.ReadFull(reader, value); err != nil {
			return nil, err
		}
		args[i] = string(value[:byteCount])
	}
	return args, nil
}

// Serves one connection until it closes, or until the wire hangs.
func (self *testFailureRedisWire) serve(conn net.Conn) {
	reader := bufio.NewReader(conn)
	var transaction [][]string
	inTransaction := false
	for {
		args, err := self.readCommand(reader)
		if err != nil || len(args) == 0 {
			return
		}
		reply := "+OK\r\n"
		switch name := strings.ToLower(args[0]); {
		case name == "hello":
			reply = "%0\r\n"
		case name == "multi":
			inTransaction = true
			transaction = nil
		case name == "exec":
			inTransaction = false
			reply = self.apply(transaction)
			if self.hung.Load() {
				// the reply is lost
				<-self.released
				return
			}
		case inTransaction:
			transaction = append(transaction, args)
			reply = "+QUEUED\r\n"
		case name == "get":
			reply = "_\r\n"
		case name == "incr" || name == "decr" || name == "expire":
			// a plain pipeline's command
			single := self.apply([][]string{args})
			reply = single[strings.Index(single, "\n")+1:]
		case name == "evalsha" || name == "eval":
			// the total's release, a script since 39b8b066f
			reply = self.releaseTotal(args)
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

// Applies a transaction's commands and encodes their replies.
func (self *testFailureRedisWire) apply(transaction [][]string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	replies := &strings.Builder{}
	fmt.Fprintf(replies, "*%d\r\n", len(transaction))
	for _, args := range transaction {
		switch strings.ToLower(args[0]) {
		case "incr":
			self.keyCounts[args[1]] += 1
			fmt.Fprintf(replies, ":%d\r\n", self.keyCounts[args[1]])
		case "decr":
			self.keyCounts[args[1]] -= 1
			fmt.Fprintf(replies, ":%d\r\n", self.keyCounts[args[1]])
		default:
			replies.WriteString(":1\r\n")
		}
	}
	return replies.String()
}

// The total's release script (connectionTotalReleaseScript), as Redis runs
// it: DECR, and DEL when the count falls to zero or below, answering the count.
// The wire runs no other script.
func (self *testFailureRedisWire) releaseTotal(args []string) string {
	// EVALSHA sha1 numkeys key [arg ...]
	if len(args) < 4 || args[2] != "1" || !strings.Contains(args[3], "}total_") {
		return "-ERR the test wire runs only the total's release script\r\n"
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keyCounts[args[3]] -= 1
	count := self.keyCounts[args[3]]
	if count <= 0 {
		delete(self.keyCounts, args[3])
	}
	return fmt.Sprintf(":%d\r\n", count)
}

// What the total counters hold together.
func (self *testFailureRedisWire) totalCount() int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := int64(0)
	for key, keyCount := range self.keyCounts {
		if strings.Contains(key, "}total_") {
			count += keyCount
		}
	}
	return count
}

// A Redis that applies the rate limit's charge and whose reply never comes, as
// one that hangs, or whose connection is lost between the two, costs the
// address a connection it doesn't have: the limiter reads the failure as no
// charge and so releases none, and the address's total stays up by one for each
// such connection for as long as the counter lives, a week from the address's
// last connection to the handler. The connection itself is admitted uncounted
// at StoreTimeout, and the limiter doesn't send the charge again.
//
// This pins today's behavior. A charge whose reply was lost has to be released
// as if it had been made, or the total has to be counted so that a charge with
// no connection expires on its own.
func TestConnectH3FailureRateLimitChargeWhoseReplyIsLostIsNeverReleased(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		wire := installTestFailureRedisWire(t)
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})

		// a healthy Redis: charged while the session is up, released after it
		healthy := env.dialSession("192.0.2.10:40000", false)
		env.expectResult("a healthy session", testFailureServedResult(frontPortQuic, frontQuicResultConnect))
		if total := wire.totalCount(); total != 1 {
			t.Fatalf("a session's address has a total of %d", total)
		}
		healthy.dial.conn.CloseWithError(0, "")
		env.waitReleased("a healthy session", time.Minute)
		waitTestFailure(t, time.Minute, "the healthy session's release", func() bool {
			return wire.totalCount() == 0
		})

		wire.hung.Store(true)
		const connectionCount = 3
		for i := range connectionCount {
			startTime := time.Now()
			clientSession := env.dialSession(fmt.Sprintf("192.0.2.10:%d", 41000+i), false)
			if elapsed, want := time.Since(startTime), DefaultConnectionRateLimitSettings().StoreTimeout; elapsed < want || want+time.Second < elapsed {
				t.Fatalf("a session at a hung Redis opened after %s, want the store timeout", elapsed)
			}
			clientSession.dial.conn.CloseWithError(0, "")
			env.waitReleased("a session at a hung Redis", time.Minute)
		}
		env.expectNoSlotHeld("a session at a hung Redis", "192.0.2.10")

		// Redis is back, and the address is still charged for the connections
		// it never had
		wire.hung.Store(false)
		time.Sleep(time.Hour)
		synctest.Wait()
		if total := wire.totalCount(); total != connectionCount {
			t.Fatalf("the address has a total of %d after %d lost replies and no connection: the limiter changed, so this test and its comment should too", total, connectionCount)
		}
	})
}

// A client that leaves while the limiter waits on a hung Redis is let go at
// once, with its slot and its goroutines but the read's own, which go-redis
// ends at its read timeout: the limiter's pool doesn't put its caller's context
// on its sockets.
func TestConnectH3FailureRateLimitHungStoreLetsADepartedClientGo(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		wire := installTestFailureRedisWire(t)
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		wire.hung.Store(true)
		dial := env.dialConnect("192.0.2.10:40000")
		waitTestFailure(t, time.Second, "the charge", func() bool {
			return wire.totalCount() == 1
		})
		dial.conn.CloseWithError(0x17, "leaving")
		if elapsed := env.waitReleased("a client that left at a hung Redis", time.Minute); 10*testFailureLatency < elapsed {
			t.Fatalf("a client that left at a hung Redis was let go after %s", elapsed)
		}
		env.expectNoSlotHeld("a client that left at a hung Redis", "192.0.2.10")
		// the read ends
		time.Sleep(time.Minute)
	})
}
