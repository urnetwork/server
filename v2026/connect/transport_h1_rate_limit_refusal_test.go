package connect

// The H1 answer to a network over its connect rate limit, through the real
// handler, its rate limit and a Redis in memory (testFailureRedis), in a
// synctest bubble whose clock starts at a burst window's start. Clients are
// documentation addresses: many phones behind one carrier NAT address, which
// share one IPv4 /29, or one carrier's IPv6 /56 of /64s, share the limit.

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	clientconnect "github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The sum of the counters whose keys contain fragment, as INCR and DECR left
// them, without the preload.
func (self *testFailureRedis) counterSum(fragment string) int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sum := int64(0)
	for key, count := range self.keyCounts {
		if strings.Contains(key, fragment) {
			sum += count
		}
	}
	return sum
}

// The first answer to one H1 upgrade, as its client reads it.
type connectH1RateLimitAnswer struct {
	// zero for none
	status     int
	retryAfter string
	// from the handler taking the request to the answer
	elapsed time.Duration
}

// A hijackable response writer over the server end of a pipe. It records the
// handler's first answer: a status written through it, or the 101 that a
// WebSocket upgrade writes on the hijacked connection, which the client end
// reads.
type connectH1RateLimitTestWriter struct {
	header    http.Header
	conn      net.Conn
	startTime time.Time

	stateLock   sync.Mutex
	wroteHeader bool
	answered    bool
	answer      connectH1RateLimitAnswer
}

func newConnectH1RateLimitTestWriter(conn net.Conn) *connectH1RateLimitTestWriter {
	return &connectH1RateLimitTestWriter{
		header:    http.Header{},
		conn:      conn,
		startTime: time.Now(),
	}
}

// http.ResponseWriter
func (self *connectH1RateLimitTestWriter) Header() http.Header {
	return self.header
}

// http.ResponseWriter
func (self *connectH1RateLimitTestWriter) WriteHeader(statusCode int) {
	first := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.wroteHeader {
			return false
		}
		self.wroteHeader = true
		return true
	}()
	if first {
		self.record(statusCode, self.header.Get("Retry-After"))
	}
}

// http.ResponseWriter: the body is not kept.
func (self *connectH1RateLimitTestWriter) Write(b []byte) (int, error) {
	self.WriteHeader(http.StatusOK)
	return len(b), nil
}

// http.Hijacker
func (self *connectH1RateLimitTestWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return self.conn, bufio.NewReadWriter(bufio.NewReader(self.conn), bufio.NewWriter(self.conn)), nil
}

// Keeps the first answer.
func (self *connectH1RateLimitTestWriter) record(statusCode int, retryAfter string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.answered {
		return
	}
	self.answered = true
	self.answer = connectH1RateLimitAnswer{
		status:     statusCode,
		retryAfter: retryAfter,
		elapsed:    time.Since(self.startTime),
	}
}

// The first answer, or none.
func (self *connectH1RateLimitTestWriter) first() connectH1RateLimitAnswer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.answer
}

// A WebSocket upgrade from remoteAddress with no credential, which a handler
// answers with its 101 once the rate limit admits it.
func connectH1RateLimitTestRequest(ctx context.Context, remoteAddress string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://connect.example/", nil)
	r.RemoteAddr = remoteAddress
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("synthetic-key-16")))
	return r
}

// A handler with production limits and no exchange beyond the stub that an
// upgrade needs.
func connectH1RateLimitTestHandler() *ConnectHandler {
	handler := upgradeNilHandler()
	handler.settings.ConnectionRateLimitSettings = *DefaultConnectionRateLimitSettings()
	return handler
}

// Runs one upgrade from remoteAddress whose client leaves after leaveAfter, as
// the handler sees it, and returns its first answer. After an admitted
// upgrade's 101 the client closes, so the handler returns at once.
func connectH1RateLimitTestAttempt(t *testing.T, handler *ConnectHandler, remoteAddress string, leaveAfter time.Duration) connectH1RateLimitAnswer {
	serverConn, clientConn := net.Pipe()
	w := newConnectH1RateLimitTestWriter(serverConn)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		defer clientConn.Close()
		response, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
		if err == nil {
			w.record(response.StatusCode, response.Header.Get("Retry-After"))
		}
	}()
	requestCtx, leave := context.WithCancel(t.Context())
	defer leave()
	leaveTimer := time.AfterFunc(leaveAfter, leave)
	defer leaveTimer.Stop()
	if recovered := upgradeNilInvoke(handler, w, connectH1RateLimitTestRequest(requestCtx, remoteAddress)); recovered != nil {
		t.Errorf("%s: the handler panicked: %v", remoteAddress, recovered)
	}
	serverConn.Close()
	<-clientDone
	return w.first()
}

// 250 H1 upgrades in a minute from one network, as the phones behind one
// carrier NAT address, or in one carrier's IPv6 /56, dial them when they come
// back together, each over a link of 1.5 s round trip. A client gives a dial
// 5 s (connect net.go). TCP and TLS take two round trips of it, and its upgrade
// waits min(2.5 s, the time left) for the 101 (connect http_upgrade.go), 2 s
// here, half a round trip of which the request takes to come and the answer to
// go back: an answer is in time if the handler gives it within 0.5 s of the
// request, and the handler sees the client leave 2 s after the request.
//
// Every upgrade is answered in time: the 200 of the network's burst with
// their 101, and the 50 past it with a 429 whose Retry-After is the burst
// window's end, after which each is admitted. None ends client_canceled.
// Before, an upgrade past the burst was kept waiting half a second for each
// one before it, and then returned with no answer; from about the fourth on,
// its client had left first.
func TestConnectH1RateLimitAnswersEveryUpgradeOfASaturatedNetworkInTime(t *testing.T) {
	const roundTrip = 1500 * time.Millisecond
	const dialBudget = 5 * time.Second
	const upgradeWait = 2500 * time.Millisecond
	// as the handler sees it, from the request
	clientWait := min(upgradeWait, dialBudget-2*roundTrip)
	answerDeadline := clientWait - roundTrip
	const attemptCount = 250
	const attemptInterval = time.Minute / attemptCount

	cases := []struct {
		what    string
		address func(i int) string
	}{
		{what: "a /64 each of one IPv6 /56", address: func(i int) string {
			return fmt.Sprintf("[2001:db8:0:1%02x::1]:%d", i, 40000+i)
		}},
		{what: "one IPv4 /29", address: func(i int) string {
			return fmt.Sprintf("203.0.113.%d:%d", 8+i%8, 40000+i)
		}},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			handler := connectH1RateLimitTestHandler()
			defer handler.Close()
			burst := handler.settings.ConnectionRateLimitSettings.BurstConnectionCount
			burstDuration := handler.settings.ConnectionRateLimitSettings.BurstDuration
			windowStart := time.Now()
			result := func(result string) float64 {
				return connectH1LifecycleMetric(t, "urnetwork_connect_h1_handshake_results_total", map[string]string{"carrier": "websocket", "stage": "http", "result": result})
			}
			canceledBefore := result("client_canceled")
			rateLimitedBefore := result("rate_limit")

			answers := make([]connectH1RateLimitAnswer, attemptCount)
			attemptTimes := make([]time.Time, attemptCount)
			retries := make([]connectH1RateLimitAnswer, attemptCount)
			var attempts sync.WaitGroup
			for i := range attemptCount {
				attemptTimes[i] = time.Now()
				attempts.Go(func() {
					answers[i] = connectH1RateLimitTestAttempt(t, handler, c.address(i), clientWait)
					// a refused client dials again once its Retry-After is out
					if seconds, err := strconv.Atoi(answers[i].retryAfter); err == nil && answers[i].status == http.StatusTooManyRequests {
						time.Sleep(time.Duration(seconds)*time.Second - answers[i].elapsed)
						retries[i] = connectH1RateLimitTestAttempt(t, handler, c.address(i), clientWait)
					}
				})
				time.Sleep(attemptInterval)
			}
			attempts.Wait()

			admitted := 0
			refused := 0
			// upgrade numbers, from 1
			unanswered := []int{}
			late := []int{}
			wrong := []string{}
			for i, answer := range answers {
				switch {
				case answer.status == 0:
					unanswered = append(unanswered, i+1)
				case answerDeadline < answer.elapsed:
					late = append(late, i+1)
				case answer.status == http.StatusSwitchingProtocols:
					admitted += 1
				case answer.status == http.StatusTooManyRequests:
					refused += 1
					windowLeft := windowStart.Add(burstDuration).Sub(attemptTimes[i])
					if want := strconv.Itoa(int((windowLeft + time.Second - 1) / time.Second)); answer.retryAfter != want {
						wrong = append(wrong, fmt.Sprintf("upgrade %d refused with Retry-After %q, want %q, the window's end", i+1, answer.retryAfter, want))
					}
					if retries[i].status != http.StatusSwitchingProtocols || answerDeadline < retries[i].elapsed {
						wrong = append(wrong, fmt.Sprintf("upgrade %d dialed again after its Retry-After: %d after %s", i+1, retries[i].status, retries[i].elapsed))
					}
				default:
					wrong = append(wrong, fmt.Sprintf("upgrade %d answered %d", i+1, answer.status))
				}
			}
			canceled := result("client_canceled") - canceledBefore
			rateLimited := result("rate_limit") - rateLimitedBefore
			if len(unanswered) != 0 || len(late) != 0 || len(wrong) != 0 ||
				admitted != burst || refused != attemptCount-burst ||
				canceled != 0 || rateLimited != float64(attemptCount-burst) {
				firstUnanswered := 0
				if len(unanswered) != 0 {
					firstUnanswered = unanswered[0]
				}
				t.Errorf(
					"%s: %d admitted, %d refused in %s, %d unanswered (the first upgrade %d), %d answered late; %v client_canceled and %v rate_limit results; want the burst of %d admitted, %d refused in time and none client_canceled; %q",
					c.what, admitted, refused, answerDeadline, len(unanswered), firstUnanswered, len(late), canceled, rateLimited,
					burst, attemptCount-burst, wrong[:min(3, len(wrong))],
				)
			}
		})
	}
}

// A connection that was not admitted gives back its places in both counters,
// so the dial its client makes next is the only one counted: refused over the
// total or the burst, or ended while the store charged it. An admitted
// connection's place in the burst stays spent, and its disconnect gives back
// its place in the total. Before, every attempt stayed in its network's burst:
// fifty refusals of the total spent fifty of the burst the network's next
// admissions needed, and a client that left before it was answered was counted
// again when it came back.
func TestConnectionRateLimitChargesOnlyAdmittedConnectionsToTheBurst(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		settings := DefaultConnectionRateLimitSettings()
		handlerId := server.NewId()
		admit := func(ctx context.Context, settings *ConnectionRateLimitSettings) (error, func()) {
			rateLimit, err := NewConnectionRateLimit(ctx, "192.0.2.10:40000", handlerId, settings)
			if err != nil {
				t.Fatal(err)
			}
			return rateLimit.Admit()
		}
		expectCounts := func(what string, burst int64, total int64) {
			t.Helper()
			if got := memoryRedis.counterSum("}burst_"); got != burst {
				t.Fatalf("%s: burst %d, want %d", what, got, burst)
			}
			if got := memoryRedis.counterSum("}total_"); got != total {
				t.Fatalf("%s: total %d, want %d", what, got, total)
			}
		}

		err, disconnect := admit(t.Context(), settings)
		if err != nil {
			t.Fatalf("the first connection: %v", err)
		}
		expectCounts("an admitted connection", 1, 1)
		disconnect()
		expectCounts("an admitted connection's disconnect", 1, 0)

		// the total refuses fifty, which give back both places
		memoryRedis.preload(0, int64(settings.MaxTotalConnectionCount))
		for range 50 {
			err, disconnect := admit(t.Context(), settings)
			disconnect()
			if err == nil || err.Error() != "Total connection count exceeded." {
				t.Fatalf("over the total: %v", err)
			}
		}
		memoryRedis.preload(0, 0)
		expectCounts("fifty refusals of the total", 1, 0)

		// so a burst of two still admits a second connection, and refuses the
		// next ten, which give theirs back as well
		burstOfTwo := *settings
		burstOfTwo.BurstConnectionCount = 2
		err, disconnect = admit(t.Context(), &burstOfTwo)
		if err != nil {
			t.Fatalf("the second connection of a burst of two: %v", err)
		}
		disconnect()
		for range 10 {
			err, disconnect := admit(t.Context(), &burstOfTwo)
			disconnect()
			if err == nil || err.Error() != "Burst connection count exceeded." {
				t.Fatalf("over the burst: %v", err)
			}
		}
		expectCounts("ten refusals of the burst", 2, 0)

		// a connection that ends while the store charges it is not admitted,
		// and what the store charged is given back once it answers
		release := memoryRedis.holdCommandsPastContext()
		leaving, leave := context.WithCancel(t.Context())
		time.AfterFunc(settings.StoreTimeout/2, leave)
		err, disconnect = admit(leaving, settings)
		disconnect()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a connection that ended: %v", err)
		}
		release()
		synctest.Wait()
		expectCounts("a connection that ended while charged", 2, 0)

		// one the store answers too late for is admitted uncounted: its late
		// charge keeps its place in the burst and gives back the total's
		release = memoryRedis.holdCommands()
		rateLimit, err := NewConnectionRateLimit(t.Context(), "192.0.2.10:40000", handlerId, settings)
		if err != nil {
			t.Fatal(err)
		}
		err, disconnect = rateLimit.Admit()
		disconnect()
		if err != nil || !errors.Is(rateLimit.OpenErr(), server.ErrConnectionRateLimitStoreTimeout) {
			t.Fatalf("a late store: %v, open %v", err, rateLimit.OpenErr())
		}
		release()
		synctest.Wait()
		expectCounts("a connection admitted uncounted", 3, 0)
	})
}

// What a client reads of the refusal (connect http_upgrade.go, as the server's
// source lock pins it): over either limit, an H1+ and a WebSocket upgrade are
// refused with a 429 whose Retry-After the client keeps, terminal for its dial,
// so it negotiates no fresh WebSocket, tries no other route and waits the
// Retry-After before its next dial (connect transport_retry_after.go). Before,
// the refusal was an empty 200 after the hold, which a client takes for a
// server without H1+, remembered for five minutes, and falls back from.
func TestConnectH1RateLimitRefusalIsTerminalWithItsWaitForTheClient(t *testing.T) {
	memoryRedis := installTestFailureRedis(t)
	t.Cleanup(server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-h1-rate-limit-test-only\n")))
	cases := []struct {
		what         string
		preloadBurst int64
		preloadTotal int64
	}{
		{what: "past the burst", preloadBurst: int64(DefaultConnectionRateLimitSettings().BurstConnectionCount)},
		{what: "past the total", preloadTotal: int64(DefaultConnectionRateLimitSettings().MaxTotalConnectionCount)},
	}
	for _, c := range cases {
		handler := connectH1RateLimitTestHandler()
		handler.settings.EnableH1Plus = true
		ctx, cancel := context.WithCancel(context.Background())
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "198.51.100.230:45030"
			handler.Connect(w, r)
		}))
		memoryRedis.preload(c.preloadBurst, c.preloadTotal)
		address := "ws" + strings.TrimPrefix(front.URL, "http") + "/"
		dialer := &websocket.Dialer{HandshakeTimeout: 10 * time.Second}

		conn, err := clientconnect.DialFramedUpgrade(ctx, address, http.Header{}, dialer, clientconnect.H1FramerProtocol)
		if conn != nil {
			conn.Close()
		}
		var upgradeErr *clientconnect.HTTPUpgradeError
		if !errors.As(err, &upgradeErr) || upgradeErr.StatusCode != http.StatusTooManyRequests || !upgradeErr.Terminal || upgradeErr.RetryAfter < time.Second {
			t.Fatalf("%s: H1+ dial: %v (%+v)", c.what, err, upgradeErr)
		}
		if clientconnect.HTTPUpgradeAllowsFallback(err) {
			t.Fatalf("%s: the client would negotiate a fresh WebSocket at once", c.what)
		}

		wsConn, response, err := dialer.DialContext(ctx, address, nil)
		if wsConn != nil {
			wsConn.Close()
		}
		if err == nil || response == nil || response.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s: WebSocket dial: %v (%v)", c.what, err, response)
		}
		if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err != nil || seconds < 1 {
			t.Fatalf("%s: WebSocket refusal's Retry-After %q", c.what, response.Header.Get("Retry-After"))
		}
		response.Body.Close()

		front.Close()
		cancel()
		handler.Close()
		memoryRedis.preload(0, 0)
	}
}
