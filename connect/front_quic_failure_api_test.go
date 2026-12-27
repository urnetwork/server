package connect

// The front's h3 api when its clients leave, stall, misbehave or are refused,
// and when the front drains or closes under them. A request's failure costs its
// stream and not its connection, a connection's costs nothing but itself, and
// each end gives back the address's slot and leaves no goroutine.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"
	"github.com/urnetwork/quic-go/quicvarint"

	"github.com/urnetwork/server/nginx"
)

// An api handler whose requests a test follows. /hold answers once released or
// its request is over, /stream writes until a write fails, with each write
// bounded by the nginx front's send_timeout when asked, /echo answers with its
// body's size, and any other path answers at once.
type testFailureApiHandler struct {
	// bounds each write of /stream, as the nginx front does, when positive
	sendTimeout time.Duration

	started chan string
	release chan struct{}
	// how each /hold and /stream ended: its request's context error, or the
	// write's
	ended chan error
}

// A handler that holds nothing yet.
func newTestFailureApiHandler() *testFailureApiHandler {
	return &testFailureApiHandler{
		started: make(chan string, 64),
		release: make(chan struct{}),
		ended:   make(chan error, 64),
	}
}

// http.Handler
func (self *testFailureApiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.started <- r.URL.Path
	switch r.URL.Path {
	case "/hold":
		select {
		case <-self.release:
			fmt.Fprint(w, "released")
			self.ended <- nil
		case <-r.Context().Done():
			self.ended <- r.Context().Err()
		}
	case "/stream":
		controller := http.NewResponseController(w)
		chunk := make([]byte, 64*1024)
		for {
			if 0 < self.sendTimeout {
				controller.SetWriteDeadline(time.Now().Add(self.sendTimeout))
			}
			_, err := w.Write(chunk)
			if err == nil {
				err = controller.Flush()
			}
			if err != nil {
				self.ended <- err
				// as the nginx front ends a response its client didn't take
				panic(http.ErrAbortHandler)
			}
			if 0 < self.sendTimeout {
				controller.SetWriteDeadline(time.Time{})
			}
		}
	case "/echo":
		byteCount, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			self.ended <- err
			return
		}
		fmt.Fprint(w, byteCount)
	default:
		fmt.Fprint(w, "api")
	}
}

// A front whose api is handler.
func newTestFailureApiEnv(t *testing.T, memoryRedis *testFailureRedis, handler http.Handler) *testFailureEnv {
	t.Helper()
	return newTestFailureEnv(t, memoryRedis, &testFailureOptions{
		serveConnect: testFailureServeEcho,
		fakeNginx:    true,
		mutate: func(env *testFrontEnv) {
			env.front.h3ApiHandler = func(string) http.Handler {
				return handler
			}
		},
	})
}

// A connection to the api from a new client at address.
func (self *testFailureEnv) dialApi(address string, quicConfig *quic.Config) (*testFailureDial, *http3.ClientConn) {
	self.t.Helper()
	dial := self.startDial(self.network.client(self.t, address), frontPortQuic, self.clientTlsConfig(testFrontApiName, []string{http3.NextProtoH3}), quicConfig, nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("dial: %v", dial.err)
	}
	self.expectResult("the api connection", testFailureServedResult(frontPortQuic, frontQuicResultApi))
	return dial, (&http3.Transport{}).NewClientConn(dial.conn)
}

// Opens a request stream and sends the head of a request to path, whose body is
// the test's to write and end. It names no length, which a POST with none of
// its own would as 0.
func startTestFailureRequest(t testing.TB, clientConn *http3.ClientConn, path string) *http3.RequestStream {
	t.Helper()
	stream, err := clientConn.OpenRequestStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, "https://"+testFrontApiName+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.SendRequestHeader(request); err != nil {
		t.Fatal(err)
	}
	return stream
}

// The frame type and length that begin a HEADERS frame, with none of its field
// section.
func testFailureHeadersHead(byteCount int) []byte {
	return quicvarint.Append(quicvarint.Append(nil, 0x1), uint64(byteCount))
}

// A client of the api that leaves or goes silent at each step of a connection
// and a request ends its own work only: a handler's request is canceled, its
// slot and its goroutines are given back, at once for a close, when its request
// stream is reset, and by the timeouts for a silence. Nothing holds the front
// past them, whatever the client was sent or had asked for.
func TestFrontQuicFailureApiClientLeavesAtEachStep(t *testing.T) {
	steps := []struct {
		what string
		// the client's request stream by then, nil for none
		reach func(t *testing.T, dial *testFailureDial, clientConn *http3.ClientConn) *quic.Stream
		// whether a handler of it runs, which its end must end
		handling bool
	}{
		{
			what: "before any stream",
			reach: func(*testing.T, *testFailureDial, *http3.ClientConn) *quic.Stream {
				return nil
			},
		},
		{
			what: "inside its HEADERS",
			reach: func(t *testing.T, dial *testFailureDial, _ *http3.ClientConn) *quic.Stream {
				stream, err := dial.conn.OpenStream()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := stream.Write(testFailureHeadersHead(64)); err != nil {
					t.Fatal(err)
				}
				return stream
			},
		},
		{
			what: "while its request is handled",
			reach: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) *quic.Stream {
				startTestFailureRequest(t, clientConn, "/hold")
				return nil
			},
			handling: true,
		},
		{
			what: "inside its request's body",
			reach: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) *quic.Stream {
				stream := startTestFailureRequest(t, clientConn, "/echo")
				if _, err := stream.Write(make([]byte, 100)); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			handling: true,
		},
		{
			what: "inside its response",
			reach: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) *quic.Stream {
				startTestFailureRequest(t, clientConn, "/stream")
				return nil
			},
			handling: true,
		},
	}
	for _, step := range steps {
		for _, silent := range []bool{false, true} {
			what := fmt.Sprintf("%s, silent %t", step.what, silent)
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				handler := newTestFailureApiHandler()
				env := newTestFailureApiEnv(t, memoryRedis, handler)
				goroutinesBefore := testFailureGoroutineCount(t)
				dial, clientConn := env.dialApi("192.0.2.10:40000", testFailureClientConfig())
				step.reach(t, dial, clientConn)
				if step.handling {
					nextTestFailure(t, handler.started, what+": the handler")
				}
				time.Sleep(10 * testFailureLatency)
				if slots := env.slotsTaken("192.0.2.10"); slots != 1 {
					t.Fatalf("%s: the address holds %d slots", what, slots)
				}
				bound := 10 * testFailureLatency
				if silent {
					dial.path.setSilent(true)
					// what the server still has to say into the silence restarts
					// its idle timer once, and a request without its headers ends
					// first, at the client header timeout
					bound = 2 * env.handler.NewQuicConfig().MaxIdleTimeout
				} else {
					dial.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
				}
				elapsed := env.waitReleased(what, bound)
				if step.handling {
					if err := nextTestFailure(t, handler.ended, what+": the handler's end"); err == nil {
						t.Fatalf("%s: the handler finished", what)
					}
				}
				dial.close()
				env.expectNoSlotHeld(what, "192.0.2.10")
				if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
					t.Fatalf("%s: %d goroutines after %s, %d before the client", what, goroutines, elapsed, goroutinesBefore)
				}
			})
		}
	}
}

// An api connection with no request is closed at the keepalive timeout with
// H3_NO_ERROR, whether it never made one, made its last one long ago, or only
// its QUIC is kept up by PINGs; one that makes a request before each timeout
// stays.
func TestFrontQuicFailureApiIdleConnectionIsClosed(t *testing.T) {
	for _, requested := range []bool{false, true} {
		for _, keepalive := range []bool{false, true} {
			what := fmt.Sprintf("requested %t, keepalive %t", requested, keepalive)
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureApiEnv(t, memoryRedis, newTestFailureApiHandler())
				keepaliveTimeout := env.settings.Front.Http.KeepaliveTimeout
				quicConfig := testFailureClientConfig()
				quicConfig.MaxIdleTimeout = 10 * keepaliveTimeout
				if keepalive {
					quicConfig.KeepAlivePeriod = 5 * time.Second
				}
				dial, clientConn := env.dialApi("192.0.2.10:40000", quicConfig)
				if requested {
					for range 10 {
						if status, _, err := getTestFailureApi(clientConn, "/", time.Minute); err != nil || status != http.StatusOK {
							t.Fatalf("%s: %d %v", what, status, err)
						}
						time.Sleep(keepaliveTimeout - 10*time.Second)
					}
					if status, _, err := getTestFailureApi(clientConn, "/", time.Minute); err != nil || status != http.StatusOK {
						t.Fatalf("%s: the last request: %d %v", what, status, err)
					}
				}
				startTime := time.Now()
				expectTestFailureClose(t, what, dial.conn, quic.ApplicationErrorCode(http3.ErrCodeNoError), "idle timeout")
				if elapsed := time.Since(startTime); elapsed < keepaliveTimeout-time.Second || keepaliveTimeout+time.Second < elapsed {
					t.Fatalf("%s: closed after %s, want %s", what, elapsed, keepaliveTimeout)
				}
				env.waitReleased(what, time.Second)
				env.expectNoSlotHeld(what, "192.0.2.10")
			})
		}
	}
}

// A request that fails on its own stream costs its connection nothing: the
// next request on it is answered.
func TestFrontQuicFailureApiStreamErrorsKeepTheConnection(t *testing.T) {
	const clientError = quic.StreamErrorCode(http3.ErrCodeRequestCanceled)
	raw := func(written []byte, finish func(stream *quic.Stream)) func(t *testing.T, dial *testFailureDial, clientConn *http3.ClientConn) {
		return func(t *testing.T, dial *testFailureDial, _ *http3.ClientConn) {
			stream, err := dial.conn.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stream.Write(written); err != nil {
				t.Fatal(err)
			}
			finish(stream)
		}
	}
	reset := func(stream *quic.Stream) {
		stream.CancelWrite(clientError)
		stream.CancelRead(clientError)
	}
	cases := []struct {
		what string
		fail func(t *testing.T, dial *testFailureDial, clientConn *http3.ClientConn)
	}{
		{what: "a stream reset inside its HEADERS", fail: raw(testFailureHeadersHead(64), reset)},
		{what: "a stream ended inside its HEADERS", fail: raw(testFailureHeadersHead(64), func(stream *quic.Stream) { stream.Close() })},
		{what: "a stream of nothing", fail: raw(nil, func(stream *quic.Stream) { stream.Close() })},
		{
			what: "a field section that can't be decoded",
			fail: raw(append(testFailureHeadersHead(4), 0xff, 0xff, 0xff, 0xff), func(stream *quic.Stream) { stream.Close() }),
		},
		{
			what: "a field section longer than the limit",
			fail: raw(testFailureHeadersHead(64*1024*1024), func(stream *quic.Stream) {}),
		},
		{
			what: "a request whose response is stopped before it starts",
			fail: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) {
				startTestFailureRequest(t, clientConn, "/hold").CancelRead(clientError)
			},
		},
		{
			what: "a request reset inside its body",
			fail: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) {
				stream := startTestFailureRequest(t, clientConn, "/echo")
				if _, err := stream.Write(make([]byte, 100)); err != nil {
					t.Fatal(err)
				}
				stream.CancelWrite(clientError)
			},
		},
		{
			what: "a response stopped inside its body",
			fail: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) {
				stream := startTestFailureRequest(t, clientConn, "/stream")
				if _, err := stream.ReadResponse(); err != nil {
					t.Fatal(err)
				}
				stream.CancelRead(clientError)
			},
		},
		{
			what: "a request canceled by its context",
			fail: func(t *testing.T, _ *testFailureDial, clientConn *http3.ClientConn) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+testFrontApiName+"/hold", nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := clientConn.RoundTrip(request); err == nil {
					t.Fatal("a held request was answered")
				}
			},
		},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			handler := newTestFailureApiHandler()
			env := newTestFailureApiEnv(t, memoryRedis, handler)
			goroutinesBefore := testFailureGoroutineCount(t)
			dial, clientConn := env.dialApi("192.0.2.10:40000", testFailureClientConfig())
			for range 3 {
				c.fail(t, dial, clientConn)
				time.Sleep(10 * testFailureLatency)
				status, _, err := getTestFailureApi(clientConn, "/", time.Minute)
				if err != nil || status != http.StatusOK {
					t.Fatalf("%s: the next request: %d %v", c.what, status, err)
				}
			}
			// no stream is left to hold the connection: it idles out
			expectTestFailureClose(t, c.what, dial.conn, quic.ApplicationErrorCode(http3.ErrCodeNoError), "idle timeout")
			env.waitReleased(c.what, time.Second)
			dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the client", c.what, goroutines, goroutinesBefore)
			}
		})
	}
}

// A client that breaks HTTP/3 itself is closed with the error that says so, at
// once, and nothing of its connection is left; the next dial is served.
func TestFrontQuicFailureApiProtocolErrorsCloseTheConnection(t *testing.T) {
	cases := []struct {
		what string
		// what the client sends on a new stream
		unidirectional bool
		written        []byte
		code           http3.ErrCode
	}{
		{
			// DATA
			what:    "a request stream that begins with a body",
			written: append(quicvarint.Append(quicvarint.Append(nil, 0x0), 4), 1, 2, 3, 4),
			code:    http3.ErrCodeFrameUnexpected,
		},
		{
			// SETTINGS
			what:    "a request stream that begins with settings",
			written: quicvarint.Append(quicvarint.Append(nil, 0x4), 0),
			code:    http3.ErrCodeFrameUnexpected,
		},
		{
			// GOAWAY with no SETTINGS before it
			what:           "a control stream with no settings",
			unidirectional: true,
			written:        append([]byte{0x0}, quicvarint.Append(quicvarint.Append(quicvarint.Append(nil, 0x7), 1), 0)...),
			code:           http3.ErrCodeMissingSettings,
		},
		{
			// a push stream, which only a server opens
			what:           "a push stream",
			unidirectional: true,
			written:        []byte{0x1, 0x0},
			code:           http3.ErrCodeStreamCreationError,
		},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureApiEnv(t, memoryRedis, newTestFailureApiHandler())
			goroutinesBefore := testFailureGoroutineCount(t)
			// with no http3 client on it, whose control stream would come first
			dial := env.startDial(env.network.client(t, "192.0.2.10:40000"), frontPortQuic, env.clientTlsConfig(testFrontApiName, []string{http3.NextProtoH3}), testFailureClientConfig(), nil)
			<-dial.done
			if dial.err != nil {
				t.Fatal(dial.err)
			}
			env.expectResult(c.what, testFailureServedResult(frontPortQuic, frontQuicResultApi))
			var stream io.Writer
			var err error
			if c.unidirectional {
				stream, err = dial.conn.OpenUniStream()
			} else {
				stream, err = dial.conn.OpenStream()
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stream.Write(c.written); err != nil {
				t.Fatal(err)
			}
			startTime := time.Now()
			code, reason, ok := testFailureApplicationClose(dial.conn)
			if !ok || code != quic.ApplicationErrorCode(c.code) {
				t.Fatalf("%s: the client saw %v, want %s", c.what, context.Cause(dial.conn.Context()), c.code)
			}
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%s: closed with %s %q after %s", c.what, c.code, reason, elapsed)
			}
			env.waitReleased(c.what, time.Second)
			dial.close()
			env.expectNoSlotHeld(c.what, "192.0.2.10")
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the client", c.what, goroutines, goroutinesBefore)
			}
			_, clientConn := env.dialApi("192.0.2.11:40000", testFailureClientConfig())
			if status, _, err := getTestFailureApi(clientConn, "/", time.Minute); err != nil || status != http.StatusOK {
				t.Fatalf("%s: the next dial: %d %v", c.what, status, err)
			}
		})
	}
}

// A client that stops reading a response, its QUIC kept up, is bounded by the
// nginx front's send_timeout: the write its window blocks fails at it, the
// handler ends, the stream is reset, and the connection answers on. The bound
// is the handler's own: without it nothing of http3 or quic-go ends the write,
// and the response is held for as long as the client acknowledges packets.
func TestFrontQuicFailureApiClientThatStopsReading(t *testing.T) {
	for _, bounded := range []bool{true, false} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			handler := newTestFailureApiHandler()
			env := newTestFailureApiEnv(t, memoryRedis, handler)
			sendTimeout := env.settings.Front.Http.SendTimeout
			if sendTimeout <= 0 {
				t.Fatal("the nginx front bounds no write by default")
			}
			if bounded {
				handler.sendTimeout = sendTimeout
			}
			quicConfig := testFailureKeepaliveConfig()
			quicConfig.InitialStreamReceiveWindow = 128 * 1024
			quicConfig.MaxStreamReceiveWindow = 128 * 1024
			dial, clientConn := env.dialApi("192.0.2.10:40000", quicConfig)
			stream := startTestFailureRequest(t, clientConn, "/stream")
			nextTestFailure(t, handler.started, "the handler")
			startTime := time.Now()
			if bounded {
				err := nextTestFailure(t, handler.ended, "the blocked write's end")
				if elapsed := time.Since(startTime); err == nil || elapsed < sendTimeout || sendTimeout+time.Second < elapsed {
					t.Fatalf("the blocked write ended with %v after %s, want %s", err, elapsed, sendTimeout)
				}
				// cut, not ended as if it were whole
				response, err := stream.ReadResponse()
				if err != nil {
					t.Fatal(err)
				}
				var streamErr *quic.StreamError
				if _, err := io.Copy(io.Discard, response.Body); !errors.As(err, &streamErr) && !errors.As(err, new(*http3.Error)) {
					t.Fatalf("the cut response ended with %v", err)
				}
				if status, _, err := getTestFailureApi(clientConn, "/", time.Minute); err != nil || status != http.StatusOK {
					t.Fatalf("the next request: %d %v", status, err)
				}
				dial.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
				env.waitReleased("the connection", time.Second)
				return
			}
			select {
			case err := <-handler.ended:
				t.Fatalf("an unbounded write ended with %v after %s", err, time.Since(startTime))
			case <-time.After(10 * time.Minute):
			}
			if err := dial.conn.Context().Err(); err != nil {
				t.Fatalf("the connection ended: %v", context.Cause(dial.conn.Context()))
			}
			// the front's own close still ends it, in its bound
			startTime = time.Now()
			env.frontServer.close()
			if elapsed := time.Since(startTime); env.settings.Front.Http.ForcedCloseTimeout < elapsed {
				t.Fatalf("the front's close took %s", elapsed)
			}
			nextTestFailure(t, handler.ended, "the held write's end")
			expectTestFailureClose(t, "the held connection", dial.conn, quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
		})
	}
}

// A loopback tcp port whose every connection is closed at once, for the test.
func testFailureClosingPort(t testing.TB) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-served
	})
	return listener.Addr().(*net.TCPAddr).Port
}

// What the front refuses or fails over h3 costs the connection nothing: a 404
// for /status, a 421 for an authority the api doesn't serve, a 431 for a head
// past the limit, a 502 for an upstream that closes, and the limits' 429 with
// its Retry-After, past which the same connection is answered again.
func TestFrontQuicFailureApiRefusalsKeepTheConnection(t *testing.T) {
	// outside the bubble, whose clock a goroutine in an accept would stop
	closingPort := testFailureClosingPort(t)
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		const (
			requestsPerMinute = 60
			burst             = 4
		)
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
			serveConnect: testFailureServeEcho,
			mutate: func(frontEnv *testFrontEnv) {
				frontEnv.routeTable.Upstream.Ipv4 = "127.0.0.1"
				for _, service := range frontEnv.routeTable.Services {
					for _, block := range service.Blocks {
						block.Port = closingPort
					}
				}
				for _, routeInterface := range frontEnv.routeTable.Interfaces {
					routeInterface.RateLimit = &nginx.RouteRateLimit{
						RequestsPerMinute: requestsPerMinute,
						Burst:             burst,
						NetConnections:    50,
					}
				}
			},
		})
		request := func(clientConn *http3.ClientConn, path string, change func(request *http.Request)) *http.Response {
			t.Helper()
			request, err := http.NewRequest(http.MethodGet, "https://"+testFrontApiName+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if change != nil {
				change(request)
			}
			response, err := clientConn.RoundTrip(request)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if _, err := io.Copy(io.Discard, response.Body); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			response.Body.Close()
			return response
		}

		// what is refused before any limit
		_, clientConn := env.dialApi("192.0.2.10:40000", testFailureClientConfig())
		for range 3 {
			if response := request(clientConn, "/status", nil); response.StatusCode != http.StatusNotFound {
				t.Fatalf("/status is answered %d", response.StatusCode)
			}
			response := request(clientConn, "/v1", func(request *http.Request) {
				request.Host = testFrontForwardedName
			})
			if response.StatusCode != http.StatusMisdirectedRequest {
				t.Fatalf("a name the api doesn't serve is answered %d", response.StatusCode)
			}
			response = request(clientConn, "/v1", func(request *http.Request) {
				const valueBytes = 2048
				for i := range env.settings.Front.Http.MaxRequestHeadersTotalBytes/valueBytes + 1 {
					request.Header.Set(fmt.Sprintf("X-Synthetic-%d", i), fmt.Sprintf("%0*d", valueBytes, i))
				}
			})
			if response.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
				t.Fatalf("a head past the limit is answered %d", response.StatusCode)
			}
		}

		// the limits, from an address that has spent nothing
		dial, clientConn := env.dialApi("192.0.2.11:40000", testFailureClientConfig())
		for round := range 3 {
			statusCounts := map[int]int{}
			retryAfter := 0
			for range burst + 3 {
				response := request(clientConn, "/v1", nil)
				statusCounts[response.StatusCode] += 1
				if response.StatusCode == http.StatusTooManyRequests {
					seconds, err := strconv.Atoi(response.Header.Get("Retry-After"))
					if err != nil || seconds < 1 {
						t.Fatalf("a 429's Retry-After is %q", response.Header.Get("Retry-After"))
					}
					retryAfter = seconds
				}
			}
			if round == 0 && (statusCounts[http.StatusBadGateway] != burst+1 || statusCounts[http.StatusTooManyRequests] != 2) {
				t.Fatalf("a burst is answered %v, want %d forwarded and 2 refused", statusCounts, burst+1)
			}
			if retryAfter == 0 {
				t.Fatalf("round %d was not limited: %v", round, statusCounts)
			}
			time.Sleep(time.Duration(retryAfter) * time.Second)
			if response := request(clientConn, "/v1", nil); response.StatusCode != http.StatusBadGateway {
				t.Fatalf("after its Retry-After of %d s a request is answered %d", retryAfter, response.StatusCode)
			}
		}
		if err := dial.conn.Context().Err(); err != nil {
			t.Fatalf("the refusals ended the connection: %v", context.Cause(dial.conn.Context()))
		}
		env.expectNoResult("the refusals")
	})
}

// A step an api connection has reached when the front drains or closes.
type testFailureApiStep struct {
	what string
	// the client's stream by then, nil for none
	reach func(t *testing.T, env *testFailureEnv, handler *testFailureApiHandler, dial *testFailureDial, clientConn *http3.ClientConn)
	// whether a handler runs then
	handling bool
	// the longest the connection holds a drain on its own, with the client
	// doing nothing
	drainBound func(env *testFailureEnv) time.Duration
}

// The steps of an api connection, in order.
func testFailureApiSteps() []testFailureApiStep {
	idleBound := func(env *testFailureEnv) time.Duration {
		return env.settings.Front.Http.KeepaliveTimeout + time.Second
	}
	return []testFailureApiStep{
		{
			what:       "before any stream",
			reach:      func(*testing.T, *testFailureEnv, *testFailureApiHandler, *testFailureDial, *http3.ClientConn) {},
			drainBound: idleBound,
		},
		{
			what: "inside a request's HEADERS",
			reach: func(t *testing.T, _ *testFailureEnv, _ *testFailureApiHandler, dial *testFailureDial, _ *http3.ClientConn) {
				stream, err := dial.conn.OpenStream()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := stream.Write(testFailureHeadersHead(64)); err != nil {
					t.Fatal(err)
				}
			},
			drainBound: func(env *testFailureEnv) time.Duration {
				return env.settings.Front.Http.ClientHeaderTimeout + idleBound(env)
			},
		},
		{
			what: "after a request",
			reach: func(t *testing.T, _ *testFailureEnv, _ *testFailureApiHandler, _ *testFailureDial, clientConn *http3.ClientConn) {
				if status, _, err := getTestFailureApi(clientConn, "/", time.Minute); err != nil || status != http.StatusOK {
					t.Fatalf("%d %v", status, err)
				}
			},
			drainBound: idleBound,
		},
		{
			what: "while a request is handled",
			reach: func(t *testing.T, _ *testFailureEnv, handler *testFailureApiHandler, _ *testFailureDial, clientConn *http3.ClientConn) {
				startTestFailureRequest(t, clientConn, "/hold")
				nextTestFailure(t, handler.started, "the handler")
			},
			handling: true,
			// for as long as the handler runs
			drainBound: func(env *testFailureEnv) time.Duration {
				return env.settings.drainDeadlineTimeout() + time.Second
			},
		},
		{
			what: "inside a response its client doesn't read",
			reach: func(t *testing.T, _ *testFailureEnv, handler *testFailureApiHandler, _ *testFailureDial, clientConn *http3.ClientConn) {
				startTestFailureRequest(t, clientConn, "/stream")
				nextTestFailure(t, handler.started, "the handler")
			},
			handling: true,
			drainBound: func(env *testFailureEnv) time.Duration {
				return env.settings.Front.Http.SendTimeout + idleBound(env)
			},
		},
	}
}

// A drain waits for each api connection no longer than its step allows with a
// client that does nothing more: the keepalive timeout for one with no request,
// the client header timeout before that for one inside its HEADERS, the
// send_timeout for one whose client stopped reading, and the drain's deadline
// for one whose handler never ends. Each is closed with H3_NO_ERROR, and a
// connection whose handshake the drain's start met is closed the same way and
// counted as draining.
func TestFrontQuicFailureApiDrainAtEachStep(t *testing.T) {
	for _, step := range testFailureApiSteps() {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			handler := newTestFailureApiHandler()
			env := newTestFailureApiEnv(t, memoryRedis, handler)
			handler.sendTimeout = env.settings.Front.Http.SendTimeout
			quicConfig := testFailureKeepaliveConfig()
			quicConfig.InitialStreamReceiveWindow = 128 * 1024
			quicConfig.MaxStreamReceiveWindow = 128 * 1024
			dial, clientConn := env.dialApi("192.0.2.10:40000", quicConfig)
			step.reach(t, env, handler, dial, clientConn)
			// a connection whose Finished is under way
			late := env.startDial(
				env.network.client(t, "192.0.2.11:40000"),
				frontPortQuic,
				env.oneDatagramTlsConfig(testFrontApiName, []string{http3.NextProtoH3}),
				testFailureClientConfig(),
				func(path *testFailurePath) {
					path.shapeSent = testFailureLoseAfter(1)
				},
			)
			nextTestFailure(t, env.dispatched, "a dispatch")
			nextTestFailure(t, env.dispatched, "the late dispatch")
			time.Sleep(10 * testFailureLatency)

			startTime := time.Now()
			env.frontServer.beginDrain()
			late.path.shape(func(path *testFailurePath) {
				path.shapeSent = nil
			})
			<-late.done
			if late.err != nil {
				t.Fatalf("%s: the late dial: %v", step.what, late.err)
			}
			expectTestFailureClose(t, step.what+", the late connection", late.conn, quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
			env.expectResult(step.what+", the late connection", testFailureServedResult(frontPortQuic, frontQuicResultDraining))

			drained := make(chan struct{})
			go func() {
				defer close(drained)
				env.frontServer.waitDrained()
			}()
			nextTestFailure(t, drained, step.what+": the drain")
			if elapsed := time.Since(startTime); step.drainBound(env) < elapsed {
				t.Fatalf("%s: the drain took %s, want at most %s", step.what, elapsed, step.drainBound(env))
			}
			env.frontServer.close()
			// by the client, which the GOAWAY left nothing to wait for, or the front
			<-dial.conn.Context().Done()
			var applicationErr *quic.ApplicationError
			if cause := context.Cause(dial.conn.Context()); !errors.As(cause, &applicationErr) || applicationErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeNoError) {
				t.Fatalf("%s: the connection ended with %v, want H3_NO_ERROR", step.what, cause)
			}
			waitTestFailure(t, time.Second, step.what+": the release", func() bool {
				return env.slotsTaken("192.0.2.10") == 0 && env.frontServer.openCount.Value() == 0
			})
		})
	}
}

// A drain's GOAWAY refuses only what comes after it: a request under way when
// the drain begins is answered whole, at whatever step it was, and a stream
// opened after is reset with H3_REQUEST_REJECTED, which tells a client it may
// send the request again elsewhere.
func TestFrontQuicFailureApiDrainFinishesWhatItBegan(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		handler := newTestFailureApiHandler()
		env := newTestFailureApiEnv(t, memoryRedis, handler)
		dial, clientConn := env.dialApi("192.0.2.10:40000", testFailureClientConfig())
		held := startTestFailureRequest(t, clientConn, "/hold")
		uploading := startTestFailureRequest(t, clientConn, "/echo")
		for range 2 {
			nextTestFailure(t, handler.started, "a handler")
		}
		env.frontServer.beginDrain()
		time.Sleep(10 * testFailureLatency)

		// a raw stream, since an http3 client opens none after a GOAWAY
		refused, err := dial.conn.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := refused.Write([]byte{0x1}); err != nil {
			t.Fatal(err)
		}
		var streamErr *quic.StreamError
		if _, err := refused.Read(make([]byte, 1)); !errors.As(err, &streamErr) || !streamErr.Remote || streamErr.ErrorCode != quic.StreamErrorCode(http3.ErrCodeRequestRejected) {
			t.Fatalf("a stream after the GOAWAY ended with %v, want H3_REQUEST_REJECTED", err)
		}

		if _, err := uploading.Write(make([]byte, 100000)); err != nil {
			t.Fatal(err)
		}
		uploading.Close()
		close(handler.release)
		for _, stream := range []*http3.RequestStream{held, uploading} {
			response, err := stream.ReadResponse()
			if err != nil {
				t.Fatalf("a request under way: %v", err)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || len(body) == 0 {
				t.Fatalf("a request under way was answered %d %q %v", response.StatusCode, body, err)
			}
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			env.frontServer.waitDrained()
		}()
		nextTestFailure(t, drained, "the drain")
	})
}

// The front's forced close ends an api connection at every step with
// H3_NO_ERROR, read at once, and cancels a handler; its own wait is bounded.
func TestFrontQuicFailureApiCloseAtEachStep(t *testing.T) {
	for _, step := range testFailureApiSteps() {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			handler := newTestFailureApiHandler()
			env := newTestFailureApiEnv(t, memoryRedis, handler)
			dial, clientConn := env.dialApi("192.0.2.10:40000", testFailureKeepaliveConfig())
			step.reach(t, env, handler, dial, clientConn)
			time.Sleep(10 * testFailureLatency)
			startTime := time.Now()
			env.frontServer.close()
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%s: the front's close took %s", step.what, elapsed)
			}
			code, _, ok := testFailureApplicationClose(dial.conn)
			if !ok || code != quic.ApplicationErrorCode(http3.ErrCodeNoError) {
				t.Fatalf("%s: the client saw %v, want H3_NO_ERROR", step.what, context.Cause(dial.conn.Context()))
			}
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%s: the client read its close after %s", step.what, elapsed)
			}
			if step.handling {
				if err := nextTestFailure(t, handler.ended, step.what+": the handler's end"); err == nil {
					t.Fatalf("%s: the handler finished", step.what)
				}
			}
			waitTestFailure(t, time.Second, step.what+": the release", func() bool {
				return env.slotsTaken("192.0.2.10") == 0 && env.frontServer.openCount.Value() == 0
			})
		})
	}
}
