package connect

// A client whose path changes under an established connection: its address or
// port moves, as at a NAT rebinding or a change of network, or what its path
// carries shrinks. The front's QUIC is quic-go's, and what it can't survive is
// pinned here as it is today, each with the reason and what would fix it.
//
// Every move here reaches the front that has the connection. In production one
// of the port alone does, since the host spreads UDP flows over its blocks by a
// hash of the source address; one of the address reaches another block about
// four times in five, which meets it as front_quic_failure_restart_test.go has.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// An api handler that answers with as many bytes as its path's last segment
// names.
func testFailureBytesHandler(string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		byteCount, err := strconv.Atoi(r.URL.Path[1:])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", r.URL.Path[1:])
		w.Write(make([]byte, byteCount))
	})
}

// GETs a path of the api over one h3 connection, within timeout. The status
// and the body's size.
func getTestFailureApi(clientConn *http3.ClientConn, path string, timeout time.Duration) (int, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+testFrontApiName+path, nil)
	if err != nil {
		return 0, 0, err
	}
	response, err := clientConn.RoundTrip(request)
	if err != nil {
		return 0, 0, err
	}
	defer response.Body.Close()
	byteCount, err := io.Copy(io.Discard, response.Body)
	return response.StatusCode, int(byteCount), err
}

// One exchange of a connection of either class: size bytes echoed on a connect
// connection, or fetched on an api one, within timeout.
type testFailureExchange func(size int, timeout time.Duration) error

// A connection whose path a test changes, and its exchange.
type testFailureMover struct {
	what     string
	dial     *testFailureDial
	exchange testFailureExchange
}

// A front that echoes connect connections and answers api requests with bytes.
func newTestFailurePathEnv(t *testing.T, memoryRedis *testFailureRedis, dontFragment bool) *testFailureEnv {
	t.Helper()
	return newTestFailureEnv(t, memoryRedis, &testFailureOptions{
		serveConnect: testFailureServeEcho,
		fakeNginx:    true,
		dontFragment: dontFragment,
		mutate: func(env *testFrontEnv) {
			env.front.h3ApiHandler = testFailureBytesHandler
		},
	})
}

// Dials a connection of a class on a port, from address.
func (self *testFailureEnv) dialMover(address string, portKind string, api bool, quicConfig *quic.Config) *testFailureMover {
	self.t.Helper()
	tlsConfig := self.clientTlsConfig(testFrontConnectName, nil)
	what := portKind + " connect"
	if api {
		tlsConfig = self.clientTlsConfig(testFrontApiName, []string{http3.NextProtoH3})
		what = portKind + " api"
	}
	dial := self.startDial(self.network.client(self.t, address), portKind, tlsConfig, quicConfig, nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("%s: %v", what, dial.err)
	}
	return newTestFailureMover(what, dial, api)
}

// The mover of a dialed connection.
func newTestFailureMover(what string, dial *testFailureDial, api bool) *testFailureMover {
	mover := &testFailureMover{
		what: what,
		dial: dial,
	}
	if api {
		clientConn := (&http3.Transport{}).NewClientConn(dial.conn)
		mover.exchange = func(size int, timeout time.Duration) error {
			status, byteCount, err := getTestFailureApi(clientConn, fmt.Sprintf("/%d", size), timeout)
			if err != nil {
				return err
			}
			if status != http.StatusOK || byteCount != size {
				return fmt.Errorf("status %d with %d bytes", status, byteCount)
			}
			return nil
		}
	} else {
		mover.exchange = func(size int, timeout time.Duration) error {
			_, err := echoTestFailure(dial.conn, size, timeout)
			return err
		}
	}
	return mover
}

// Fails unless an exchange works, and the time it took.
func (self *testFailureMover) expectExchange(t testing.TB, what string, timeout time.Duration) time.Duration {
	t.Helper()
	startTime := time.Now()
	if err := self.exchange(5000, timeout); err != nil {
		t.Fatalf("%s: %s: %v", self.what, what, err)
	}
	return time.Since(startTime)
}

// Fails unless nothing comes back on the connection any more: an exchange gets
// no answer for as long as the client keeps the connection, its idle timeout,
// though its own datagrams all reach the front.
func (self *testFailureMover) expectWedged(t testing.TB, what string) {
	t.Helper()
	startTime := time.Now()
	err := self.exchange(5000, 10*time.Minute)
	if err == nil {
		t.Fatalf("%s: %s: the exchange was answered after %s: the connection is no longer wedged, so this test and its comment should change", self.what, what, time.Since(startTime))
	}
	<-self.dial.conn.Context().Done()
	var idleTimeoutErr *quic.IdleTimeoutError
	if cause := context.Cause(self.dial.conn.Context()); !errors.As(cause, &idleTimeoutErr) {
		t.Fatalf("%s: %s: the connection ended with %v, want the client's idle timeout", self.what, what, cause)
	}
	if elapsed := time.Since(startTime); elapsed < 50*time.Second {
		t.Fatalf("%s: %s: the connection ended after %s", self.what, what, elapsed)
	}
}

// Keeps a client's connection up while it waits, as the production client's
// keepalives do, so a wedge is the front's and not a client gone quiet.
func testFailureKeepaliveConfig() *quic.Config {
	quicConfig := testFailureClientConfig()
	quicConfig.KeepAlivePeriod = 5 * time.Second
	return quicConfig
}

// A client whose port or address moves once, or twice, a few milliseconds to a
// second apart, keeps its connection, on either port and for either class, and
// the exchange it had under way finishes: the front validates the new path and
// moves to it within a round trip of the client's next datagram. With the two
// moves in one round trip, the exchange also waits out a retransmission.
func TestFrontQuicFailureRebindingKeepsTheConnection(t *testing.T) {
	moves := [][]string{
		{"192.0.2.10:41000"},
		{"203.0.113.10:40000"},
		{"192.0.2.10:41000", "192.0.2.10:41001"},
		{"203.0.113.10:40000", "198.51.100.10:40000"},
	}
	gaps := []time.Duration{time.Millisecond, 15 * time.Millisecond, 30 * time.Millisecond, 120 * time.Millisecond, time.Second}
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		for _, api := range []bool{false, true} {
			for _, move := range moves {
				for i, gap := range gaps {
					if len(move) == 1 && 0 < i {
						break
					}
					runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
						env := newTestFailurePathEnv(t, memoryRedis, false)
						mover := env.dialMover("192.0.2.10:40000", portKind, api, testFailureKeepaliveConfig())
						what := fmt.Sprintf("moves to %v %s apart", move, gap)
						mover.expectExchange(t, "before any move", time.Minute)
						time.Sleep(time.Second)

						mover.dial.socket.rebind(move[0])
						exchanged := make(chan error, 1)
						go func() {
							exchanged <- mover.exchange(5000, time.Minute)
						}()
						for _, address := range move[1:] {
							time.Sleep(gap)
							mover.dial.socket.rebind(address)
						}
						startTime := time.Now()
						if err := <-exchanged; err != nil {
							t.Fatalf("%s: %s: the exchange under way: %v", mover.what, what, err)
						}
						if elapsed := time.Since(startTime); 5*time.Second < elapsed {
							t.Fatalf("%s: %s: the exchange under way took %s", mover.what, what, elapsed)
						}
						mover.expectExchange(t, what+", the next exchange", 5*time.Second)
						if err := mover.dial.conn.Context().Err(); err != nil {
							t.Fatalf("%s: %s: the connection ended", mover.what, what)
						}
						env.expectResult(mover.what, testFailureServedResult(portKind, map[bool]string{false: frontQuicResultConnect, true: frontQuicResultApi}[api]))
					})
				}
			}
		}
	}
}

// A connection survives two moves in its life and no third: on the third its
// client's datagrams still arrive, but everything the front sends keeps going
// to the address before, until the client gives up at its idle timeout. Time
// apart changes nothing.
//
// quic-go's server needs an unused connection id of the client's to probe each
// new path (path_manager.go HandlePacket), and it has two: it lets a client
// issue four (MaxActiveConnectionIDs), its first packet after the handshake
// retires the first of them, which a client doesn't replace, and the second is
// in use. A move takes one, and SwitchToPath never gives it back: it neither
// makes it the connection's own, retiring the one in use, as RFC 9000 §9.5
// asks, nor retires it, so the client issues no replacement.
//
// This pins today's behavior, which needs a change in quic-go: on a switch, the
// path's connection id should become the active one and the last active one be
// retired. A client with no connection ids of its own, as quic.Dial gives one
// with its socket to itself, has none to run out of, and survives any number.
func TestFrontQuicFailureThirdMoveWedgesTheConnection(t *testing.T) {
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		for _, api := range []bool{false, true} {
			for _, gap := range []time.Duration{30 * time.Millisecond, 20 * time.Second} {
				runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
					env := newTestFailurePathEnv(t, memoryRedis, false)
					mover := env.dialMover("192.0.2.10:40000", portKind, api, testFailureKeepaliveConfig())
					for i := range 2 {
						time.Sleep(gap)
						mover.dial.socket.rebind(fmt.Sprintf("192.0.2.10:%d", 41000+i))
						mover.expectExchange(t, fmt.Sprintf("move %d", i+1), 5*time.Second)
					}
					time.Sleep(gap)
					mover.dial.socket.rebind("192.0.2.10:41002")
					mover.expectWedged(t, "the third move")
					// the client's only way out is a new connection
					fresh := env.dialMover("192.0.2.11:40000", portKind, api, testFailureKeepaliveConfig())
					fresh.expectExchange(t, "a fresh dial", time.Minute)
				})
			}
		}
	}
}

// The control of the test above: a client with no connection ids of its own
// survives many moves, so it is the ids the front runs out of.
func TestFrontQuicFailureClientWithoutConnectionIdsSurvivesEveryMove(t *testing.T) {
	for _, api := range []bool{false, true} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailurePathEnv(t, memoryRedis, false)
			socket := env.network.client(t, "192.0.2.10:40000")
			tlsConfig := env.clientTlsConfig(testFrontConnectName, nil)
			if api {
				tlsConfig = env.clientTlsConfig(testFrontApiName, []string{http3.NextProtoH3})
			}
			conn, err := quic.Dial(env.ctx, socket, env.target(frontPortQuic), tlsConfig, testFailureKeepaliveConfig())
			if err != nil {
				t.Fatal(err)
			}
			mover := newTestFailureMover("a client without connection ids", &testFailureDial{
				socket: socket,
				path:   socket.path,
				conn:   conn,
			}, api)
			for i := range 8 {
				time.Sleep(time.Second)
				socket.rebind(fmt.Sprintf("192.0.2.10:%d", 41000+i))
				mover.expectExchange(t, fmt.Sprintf("move %d", i+1), 5*time.Second)
			}
			conn.CloseWithError(0, "")
			waitTestFailure(t, time.Minute, "the release", func() bool {
				return env.held() == ""
			})
		})
	}
}

// Each probe of a new path that is lost costs one of the two connection ids
// too: quic-go retires the id of a lost PATH_CHALLENGE and has the next one
// take another, and it tells the client so at the address the client left, so
// the client never replaces it. One lost probe delays a first move by its
// second of loss timeout, a second one wedges it, and on a second move the one
// probe left wedges it: a client that rebinds twice loses its connection with
// the probability that one datagram is lost.
//
// This pins today's behavior, which needs a change in quic-go: a lost
// PATH_CHALLENGE should be sent again with its path's own connection id, and
// RETIRE_CONNECTION_ID frames queued meanwhile should go with it.
func TestFrontQuicFailureMoveWhoseProbesAreLost(t *testing.T) {
	cases := []struct {
		moveCount  int
		lostProbes int
		wedged     bool
		// the least an exchange waits, for one that isn't
		atLeast time.Duration
	}{
		{moveCount: 1, lostProbes: 1, atLeast: time.Second},
		{moveCount: 1, lostProbes: 2, wedged: true},
		{moveCount: 2, lostProbes: 0},
		{moveCount: 2, lostProbes: 1, wedged: true},
	}
	for _, api := range []bool{false, true} {
		for _, c := range cases {
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailurePathEnv(t, memoryRedis, false)
				mover := env.dialMover("192.0.2.10:40000", frontPortQuic, api, testFailureKeepaliveConfig())
				mover.expectExchange(t, "before any move", time.Minute)
				time.Sleep(time.Second)
				for i := range c.moveCount - 1 {
					mover.dial.socket.rebind(fmt.Sprintf("192.0.2.10:%d", 41000+i))
					mover.expectExchange(t, fmt.Sprintf("move %d", i+1), 5*time.Second)
					time.Sleep(120 * time.Millisecond)
				}
				// what the front sends to the new address before it has moved
				// there is its probes alone
				left := c.lostProbes
				mover.dial.path.shape(func(path *testFailurePath) {
					path.shapeReceived = func(number int, payload []byte) []byte {
						if 0 < left {
							left -= 1
							return nil
						}
						return payload
					}
				})
				mover.dial.socket.rebind("203.0.113.10:40000")
				what := fmt.Sprintf("move %d with %d probes lost", c.moveCount, c.lostProbes)
				if c.wedged {
					mover.expectWedged(t, what)
					return
				}
				if elapsed := mover.expectExchange(t, what, 10*time.Second); elapsed < c.atLeast {
					t.Fatalf("%s: %s: answered after %s, want at least %s", mover.what, what, elapsed, c.atLeast)
				}
			})
		}
	}
}

// A connection keeps the slot of the address it was made from, wherever its
// client moves: the address it left is charged until it ends, and the address
// it is at is not.
func TestFrontQuicFailureMoveKeepsTheFirstAddressesSlot(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{serveConnect: testFailureServeEcho})
		mover := env.dialMover("192.0.2.10:40000", frontPortQuic, false, testFailureKeepaliveConfig())
		mover.dial.socket.rebind("203.0.113.10:40000")
		mover.expectExchange(t, "the move", 5*time.Second)
		env.expectNoSlotHeld("the new address", "203.0.113.10")
		held := env.slotsTaken("192.0.2.10")
		if held != 1 {
			t.Fatalf("the first address holds %d slots, want one", held)
		}
		mover.dial.conn.CloseWithError(0, "")
		waitTestFailure(t, time.Minute, "the release", func() bool {
			return env.slotsTaken("192.0.2.10") == 0
		})
	})
}

// A path that carries no more than QUIC's smallest packet, 1200 bytes, works
// from the start, whatever the front and the client search for: their larger
// probes are lost, and everything else fits.
func TestFrontQuicFailureSmallestPathWorksFromTheStart(t *testing.T) {
	for _, api := range []bool{false, true} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailurePathEnv(t, memoryRedis, true)
			tlsConfig := env.clientTlsConfig(testFrontConnectName, nil)
			if api {
				tlsConfig = env.clientTlsConfig(testFrontApiName, []string{http3.NextProtoH3})
			}
			probes := 0
			dial := env.startDial(env.network.client(t, "192.0.2.10:40000"), frontPortQuic, tlsConfig, testFailureKeepaliveConfig(), func(path *testFailurePath) {
				path.maxSentByteCount = 1200
				path.shapeReceived = func(_ int, payload []byte) []byte {
					if 1200 < len(payload) {
						probes += 1
						return nil
					}
					return payload
				}
			})
			<-dial.done
			if dial.err != nil {
				t.Fatal(dial.err)
			}
			mover := newTestFailureMover("the smallest path", dial, api)
			for range 20 {
				if err := mover.exchange(256*1024, time.Minute); err != nil {
					t.Fatalf("api %t: %v", api, err)
				}
				time.Sleep(time.Second)
			}
			dial.path.stateLock.Lock()
			probed := probes
			dial.path.stateLock.Unlock()
			if probed == 0 {
				t.Fatalf("api %t: the front never searched for a larger packet, so the test shows nothing", api)
			}
		})
	}
}

// A path that shrinks under a connection, as a tunnel or a change of network
// can make it, stops everything the front sends in packets of the size its
// search had found: quic-go's search only grows, nothing of it reads the loss
// of every large packet as a smaller path (RFC 8899 §4.3's black hole
// detection), and a retransmission is as large as what it repeats. Small
// packets still pass, acknowledgements and keepalives both ways among them, so
// the connection stays up for as long as its client keeps it and every answer
// larger than a packet is lost: here for ten minutes, with the client's idle
// timeout at one. An api client that asks for nothing more is closed at the
// keepalive timeout, as if it had its answer.
//
// This pins today's behavior, which needs a change in quic-go: after several
// retransmission timeouts in which only full-sized packets were lost, the
// packet size should fall back to 1200 and the search start again. A client
// can do it for itself by redialing when an answer stalls while its connection
// stays up.
func TestFrontQuicFailureShrunkPathLosesEveryLargeAnswer(t *testing.T) {
	const (
		wideByteCount   = 1452
		narrowByteCount = 1250
	)
	for _, api := range []bool{false, true} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailurePathEnv(t, memoryRedis, true)
			mover := env.dialMover("192.0.2.10:40000", frontPortQuic, api, testFailureKeepaliveConfig())
			largest := 0
			mover.dial.path.shape(func(path *testFailurePath) {
				path.shapeReceived = func(_ int, payload []byte) []byte {
					largest = max(largest, len(payload))
					return payload
				}
			})
			for range 20 {
				if err := mover.exchange(64*1024, time.Minute); err != nil {
					t.Fatalf("%s: on the wide path: %v", mover.what, err)
				}
				time.Sleep(time.Second)
			}
			mover.dial.path.stateLock.Lock()
			found := largest
			mover.dial.path.stateLock.Unlock()
			if found <= narrowByteCount || wideByteCount < found {
				t.Fatalf("%s: the front's largest packet on the wide path is %d bytes", mover.what, found)
			}

			narrow := func(path *testFailurePath) {
				path.maxReceivedByteCount = narrowByteCount
				path.maxSentByteCount = narrowByteCount
			}
			mover.dial.path.shape(narrow)
			startTime := time.Now()
			for time.Since(startTime) < 10*time.Minute {
				if err := mover.exchange(64*1024, 20*time.Second); err == nil {
					t.Fatalf("%s: a large answer arrived %s after the path shrank: it is no longer lost, so this test and its comment should change", mover.what, time.Since(startTime))
				}
				if connErr := context.Cause(mover.dial.conn.Context()); connErr != nil {
					t.Fatalf("%s: the connection ended with %v after %s: it no longer stays up, so this test and its comment should change", mover.what, connErr, time.Since(startTime))
				}
			}

			// a fresh dial finds the narrow path's size
			fresh := env.dialMover("192.0.2.11:40000", frontPortQuic, api, testFailureKeepaliveConfig())
			fresh.dial.path.shape(narrow)
			for range 5 {
				if err := fresh.exchange(64*1024, time.Minute); err != nil {
					t.Fatalf("%s: a fresh dial on the narrow path: %v", mover.what, err)
				}
				time.Sleep(time.Second)
			}
		})
	}
}
