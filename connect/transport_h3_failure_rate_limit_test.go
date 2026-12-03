package connect

// The Connect rate limit on the H3 path when its Redis is down, slow, hung or
// answers late, when an address is over a limit, and when its client leaves
// meanwhile. The production limiter runs against a Redis in memory
// (testFailureRedis), and, for what a hung Redis costs, against go-redis's own
// sockets and timeouts over in-memory pipes (testFailureRedisWire).
//
// A client over a limit is closed with the front's connection cap code. It
// reads every other one of these ends as a close with application code 0 and no
// reason, as it reads any drop, and redials.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/server"
)

// A connect connection whose rate limit can't be charged: Redis refuses every
// command, with an error that names a lost connection or not.
func TestConnectH3FailureRateLimitStoreDown(t *testing.T) {
	for _, storeErr := range []error{
		errors.New("dial tcp 192.0.2.1:6379: i/o timeout"),
		errors.New("LOADING Redis is loading the dataset in memory"),
		errors.New("synthetic"),
	} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			memoryRedis.fail(storeErr)
			startTime := time.Now()
			dial := env.dialConnect("192.0.2.10:40000")
			expectTestFailureClose(t, storeErr.Error(), dial.conn, 0, "")
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%v: the connection was closed after %s", storeErr, elapsed)
			}
			env.waitReleased(storeErr.Error(), time.Second)
			env.expectNoSlotHeld(storeErr.Error(), "192.0.2.10")
			if charges := memoryRedis.chargeCount(); charges != 0 {
				t.Fatalf("%v: %d charges", storeErr, charges)
			}
			dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%v: %d goroutines, %d before the client", storeErr, goroutines, goroutinesBefore)
			}

			// back up, it admits the next dial
			memoryRedis.fail(nil)
			clientSession := env.dialSession("192.0.2.11:40000", false)
			clientSession.dial.conn.CloseWithError(0, "")
			env.waitReleased("the next session", time.Minute)
		})
	}
}

// A Redis that answers late delays admission only: the answer is part of the
// auth budget, so a client whose auth still fits it gets its session, and past
// the budget its connection is closed.
func TestConnectH3FailureRateLimitStoreSlow(t *testing.T) {
	for _, delay := range []time.Duration{time.Second, 20 * time.Second, 40 * time.Second} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			budget := env.handler.settings.ReadTimeout
			goroutinesBefore := testFailureGoroutineCount(t)
			release := memoryRedis.holdCommands()
			time.AfterFunc(delay, release)
			startTime := time.Now()
			dial := env.dialConnect("192.0.2.10:40000")
			if delay < budget {
				env.openSession(dial, false)
				if elapsed := time.Since(startTime); elapsed < delay || delay+time.Second < elapsed {
					t.Fatalf("a Redis %s late: the session opened after %s", delay, elapsed)
				}
				dial.conn.CloseWithError(0, "")
			} else {
				expectTestFailureClose(t, "a Redis past the budget", dial.conn, 0, "")
				if elapsed := time.Since(startTime); elapsed < budget || budget+time.Second < elapsed {
					t.Fatalf("a Redis %s late: the connection was closed after %s, want the budget %s", delay, elapsed, budget)
				}
			}
			env.waitReleased(fmt.Sprintf("a Redis %s late", delay), time.Minute)
			env.expectNoSlotHeld(fmt.Sprintf("a Redis %s late", delay), "192.0.2.10")
			release()
			dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("a Redis %s late: %d goroutines, %d before the client", delay, goroutines, goroutinesBefore)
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

// Connect, which h1 uses, still keeps an address over a limit waiting the
// limit's delay before it refuses it, or until its context ends; Admit refuses
// it without a wait. Both charge and release alike.
func TestConnectionRateLimitAdmitRefusesWhatConnectDelays(t *testing.T) {
	settings := DefaultConnectionRateLimitSettings()
	cases := []struct {
		what         string
		preloadBurst int64
		preloadTotal int64
		message      string
		delay        time.Duration
	}{
		{what: "past the burst", preloadBurst: int64(settings.BurstConnectionCount) + 6, message: "Burst connection count exceeded.", delay: 7 * settings.BurstConnectionDelay},
		{what: "past the total", preloadTotal: int64(settings.MaxTotalConnectionCount), message: "Total connection count exceeded.", delay: settings.TotalConnectionDelay},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			memoryRedis.preload(c.preloadBurst, c.preloadTotal)
			// each from a network of its own, whose counters are fresh
			limit := func(ctx context.Context, address string) *ConnectionRateLimit {
				rateLimit, err := NewConnectionRateLimit(ctx, address, server.NewId(), settings)
				if err != nil {
					t.Fatal(err)
				}
				return rateLimit
			}
			startTime := time.Now()
			err, disconnect := limit(t.Context(), "192.0.2.10:40000").Admit()
			disconnect()
			var limitErr *server.ConnectionRateLimitError
			if !errors.As(err, &limitErr) || limitErr.Error() != c.message || limitErr.Delay != c.delay {
				t.Fatalf("%s: Admit: %v", c.what, err)
			}
			if elapsed := time.Since(startTime); elapsed != 0 {
				t.Fatalf("%s: Admit waited %s", c.what, elapsed)
			}
			err, disconnect = limit(t.Context(), "198.51.100.10:40000").Connect()
			disconnect()
			if err == nil || err.Error() != c.message || time.Since(startTime) != c.delay {
				t.Fatalf("%s: Connect: %v after %s, want %s", c.what, err, time.Since(startTime), c.delay)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			startTime = time.Now()
			err, disconnect = limit(ctx, "203.0.113.10:40000").Connect()
			disconnect()
			if err == nil || errors.As(err, &limitErr) || time.Since(startTime) != time.Second {
				t.Fatalf("%s: Connect with its context ended: %v after %s", c.what, err, time.Since(startTime))
			}
		})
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
// as when its client or the handler closed meanwhile, unwinds by the raise of
// the Redis wrapper, which charges nothing. The dispatch gives back its slot
// and its window, and the front serves on.
func TestConnectH3FailureRateLimitRaiseReleasesEverything(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		var env *testFailureEnv
		var raised atomic.Int64
		env = newTestFailureEnv(t, memoryRedis, &testFailureOptions{
			// serves each connection on a handler whose context has ended.
			// Whether the handshake wait sees the handshake or the context first
			// is the runtime's choice, so enough connections meet both
			serveConnect: func(conn *quic.Conn, carrier ResidentCarrier) bool {
				env.handler.cancel()
				env.handler.quicWindowBudget.grant(conn, 1024)
				defer func() {
					if recovered := recover(); recovered != nil {
						if err, ok := recovered.(error); !ok || !errors.Is(err, server.DbContextDoneError) {
							t.Errorf("the connection unwound with %v", recovered)
						}
						raised.Add(1)
						panic(recovered)
					}
				}()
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
		if raised.Load() == 0 {
			t.Fatal("no connection met its ended context at the rate limit")
		}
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
// last connection to the handler. The client reads a close at go-redis's own
// read timeout, 15 s, inside the auth budget, and the limiter doesn't send the
// charge again.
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
			dial := env.dialConnect(fmt.Sprintf("192.0.2.10:%d", 41000+i))
			expectTestFailureClose(t, "a connection at a hung Redis", dial.conn, 0, "")
			if elapsed := time.Since(startTime); elapsed < 15*time.Second || 16*time.Second < elapsed {
				t.Fatalf("a connection at a hung Redis was closed after %s, want go-redis's read timeout", elapsed)
			}
			env.waitReleased("a connection at a hung Redis", time.Minute)
		}
		env.expectNoSlotHeld("a connection at a hung Redis", "192.0.2.10")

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

// A client that leaves while the limiter waits on a hung Redis is let go only
// when go-redis's own read times out, since the limiter's pool doesn't put its
// caller's context on its sockets: up to 15 s, in which the address's slot and
// the connection's goroutines stay. This pins today's behavior.
func TestConnectH3FailureRateLimitHungStoreOutlivesItsConnection(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		wire := installTestFailureRedisWire(t)
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		wire.hung.Store(true)
		dial := env.dialConnect("192.0.2.10:40000")
		waitTestFailure(t, time.Second, "the charge", func() bool {
			return wire.totalCount() == 1
		})
		dial.conn.CloseWithError(0x17, "leaving")
		elapsed := env.waitReleased("a client that left at a hung Redis", time.Minute)
		if 15*time.Second < elapsed {
			t.Fatalf("a client that left at a hung Redis was let go after %s, past go-redis's read timeout", elapsed)
		}
		if elapsed < 10*time.Second {
			t.Fatalf("a client that left at a hung Redis was let go after %s: the limiter changed, so this test and its comment should too", elapsed)
		}
		env.expectNoSlotHeld("a client that left at a hung Redis", "192.0.2.10")
	})
}
