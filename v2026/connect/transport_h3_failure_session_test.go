package connect

// How an authenticated connect session over H3 ends when its client does not
// end it: a client gone silent, one that stopped reading, one that reset or
// stopped its stream, and one that only keeps its QUIC connection up. Each end
// gives back everything the session took: its registration, its slot under the
// address cap, its rate limit charge, its receive window and its goroutines.

import (
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
)

// The two ways a session carries frames, as a table names them.
func testFailureLanes(hybrid bool) string {
	if hybrid {
		return "hybrid"
	}
	return "stream only"
}

// Waits until the session has ended and nothing of it is left: no slot of its
// address, and no goroutine past what the bubble had before the session. The
// time it took.
func (self *testFailureEnv) waitSessionGone(what string, clientSession *testFailureSession, goroutinesBefore int, timeout time.Duration) time.Duration {
	self.t.Helper()
	elapsed := self.waitReleased(what, timeout)
	clientSession.dial.close()
	self.expectNoSlotHeld(what, clientSession.dial.socket.localAddr.IP.String())
	if goroutines := testFailureGoroutineCount(self.t); goroutines != goroutinesBefore {
		self.t.Fatalf("%s: %d goroutines, %d before the session", what, goroutines, goroutinesBefore)
	}
	return elapsed
}

// A client gone silent, as one that lost its network, ends its session without
// any word from it: a hybrid session once nothing has arrived for the QUIC
// idle timeout, counted from the keepalive the server sends into the silence,
// and a stream-only one at the read timeout, which its missing pings run out
// first.
func TestConnectH3FailureSilentClientEndsItsSession(t *testing.T) {
	for _, hybrid := range []bool{false, true} {
		what := testFailureLanes(hybrid)
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			settings := env.handler.settings
			goroutinesBefore := testFailureGoroutineCount(t)
			clientSession := env.dialSession("192.0.2.10:40000", hybrid)
			// what is still on its way arrives
			time.Sleep(10 * testFailureLatency)
			clientSession.dial.path.setSilent(true)
			elapsed := env.waitSessionGone(what, clientSession, goroutinesBefore, testFailureProgressTimeout)

			minimum, maximum := settings.ReadTimeout-time.Second, settings.ReadTimeout+time.Second
			if hybrid {
				// the server's first ack-eliciting packet into the silence
				// restarts the idle timer (RFC 9000 §10.1)
				minimum = settings.MaxPingTimeout*4 - time.Second
				maximum = settings.MaxPingTimeout*4 + settings.MaxPingTimeout + time.Second
			}
			if elapsed < minimum || maximum < elapsed {
				t.Fatalf("%s: the silent client's session ended after %s, want %s to %s", what, elapsed, minimum, maximum)
			}
		})
	}
}

// A silence shorter than the idle timeout costs a hybrid session nothing: the
// same connection carries the client's frames and the server's heartbeats once
// the path is back, and the session stays registered.
func TestConnectH3FailureShortSilenceKeepsTheSession(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		clientSession := env.dialSession("192.0.2.10:40000", true)
		for _, silence := range []time.Duration{20 * time.Second, 50 * time.Second} {
			clientSession.dial.path.setSilent(true)
			time.Sleep(silence)
			clientSession.dial.path.setSilent(false)
			// the client's own recovery finds the path again
			if err := clientSession.framer.Write(clientSession.stream, nil); err != nil {
				t.Fatalf("after %s: %v", silence, err)
			}
			time.Sleep(10 * time.Second)
			if err := clientSession.stream.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			message, err := clientSession.framer.Read(clientSession.stream)
			if err != nil {
				t.Fatalf("after %s: no heartbeat: %v", silence, err)
			}
			connect.MessagePoolReturn(message)
			if !env.sessionRegistered(clientSession) || clientSession.dial.conn.Context().Err() != nil {
				t.Fatalf("a silence of %s ended the session", silence)
			}
		}
		clientSession.dial.conn.CloseWithError(0, "")
		env.waitReleased("the session", time.Minute)
	})
}

// A client that stops reading its stream, while its QUIC connection stays up
// and acknowledges everything, blocks the server's heartbeats once its receive
// window is full. The blocked write fails at the write timeout, and the
// session ends with it, hybrid or not.
//
// Until the hybrid writer canceled the session before it drained its queue, a
// hybrid session outlived its writer: the drain waited for the dispatcher to
// close the queue, and the dispatcher for the session's end. Nothing was
// written on the stream again, heartbeats included, every message that chose
// the stream was dropped, and the keepalives of QUIC held the connection open.
func TestConnectH3FailureClientThatStopsReadingEndsItsSession(t *testing.T) {
	const (
		windowByteCount = 64
		// a write past the window returns while quic-go still holds it in one
		// packet's buffer
		bufferedByteCount = 1500
		// a heartbeat is an empty frame
		heartbeatByteCount = 4
	)
	for _, hybrid := range []bool{false, true} {
		what := testFailureLanes(hybrid)
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
				mutateHandler: func(settings *ConnectHandlerSettings) {
					testFailureSessionSettings(settings)
					// only the write can end the session
					settings.ReadTimeout = testFailureProgressTimeout
				},
			})
			goroutinesBefore := testFailureGoroutineCount(t)
			quicConfig := testFailureClientConfig()
			quicConfig.EnableDatagrams = hybrid
			quicConfig.InitialStreamReceiveWindow = windowByteCount
			quicConfig.MaxStreamReceiveWindow = windowByteCount
			dial := env.startDial(env.network.client(t, "192.0.2.10:40000"), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), quicConfig, nil)
			<-dial.done
			if dial.err != nil {
				t.Fatal(dial.err)
			}
			clientSession := env.openSession(dial, hybrid)
			// the heartbeats that fill both, then the write timeout
			bound := (windowByteCount+bufferedByteCount)/heartbeatByteCount*env.handler.settings.MinPingTimeout + env.handler.settings.WriteTimeout
			elapsed := env.waitSessionGone(what, clientSession, goroutinesBefore, bound)
			if elapsed < env.handler.settings.WriteTimeout {
				t.Fatalf("%s: the session ended after %s, before a write could time out", what, elapsed)
			}
		})
	}
}

// A client that resets or stops its stream ends its session at once, or, when
// only the server's next write can tell, at the next heartbeat. In hybrid mode
// the same writer's failure ends it (the test above).
func TestConnectH3FailureClientThatEndsItsStreamEndsItsSession(t *testing.T) {
	const streamError = quic.StreamErrorCode(0x17)
	cases := []struct {
		what string
		end  func(clientSession *testFailureSession)
		// whether only a write of the server's meets it
		onWrite bool
	}{
		{
			what: "a reset of the client's half",
			end: func(clientSession *testFailureSession) {
				clientSession.stream.CancelWrite(streamError)
			},
		},
		{
			what: "the end of the client's half",
			end: func(clientSession *testFailureSession) {
				clientSession.stream.Close()
			},
		},
		{
			what: "a STOP_SENDING of the server's half",
			end: func(clientSession *testFailureSession) {
				clientSession.stream.CancelRead(streamError)
			},
			onWrite: true,
		},
		{
			what: "both",
			end: func(clientSession *testFailureSession) {
				clientSession.stream.CancelRead(streamError)
				clientSession.stream.CancelWrite(streamError)
			},
		},
	}
	for _, c := range cases {
		for _, hybrid := range []bool{false, true} {
			what := c.what + ", " + testFailureLanes(hybrid)
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
					mutateHandler: func(settings *ConnectHandlerSettings) {
						testFailureSessionSettings(settings)
						settings.ReadTimeout = testFailureProgressTimeout
					},
				})
				goroutinesBefore := testFailureGoroutineCount(t)
				clientSession := env.dialSession("192.0.2.10:40000", hybrid)
				time.Sleep(10 * testFailureLatency)
				c.end(clientSession)
				bound := 10 * testFailureLatency
				if c.onWrite {
					bound += env.handler.settings.MaxPingTimeout
				}
				env.waitSessionGone(what, clientSession, goroutinesBefore, bound)
			})
		}
	}
}

// What ends a session whose client's writer died while its QUIC connection
// stays up: a stream-only session ends at the read timeout. Nothing of the
// server's ends a hybrid one, whose stream reader has no deadline because
// DATAGRAMs don't answer it: the client's QUIC acknowledgements are all the
// liveness the server asks for, so the session and its slot stay for as long
// as the client keeps the connection.
func TestConnectH3FailureClientThatSendsNothingMore(t *testing.T) {
	for _, hybrid := range []bool{false, true} {
		what := testFailureLanes(hybrid)
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			settings := env.handler.settings
			goroutinesBefore := testFailureGoroutineCount(t)
			clientSession := env.dialSession("192.0.2.10:40000", hybrid)
			if !hybrid {
				elapsed := env.waitSessionGone(what, clientSession, goroutinesBefore, testFailureProgressTimeout)
				if elapsed < settings.ReadTimeout-time.Second || settings.ReadTimeout+time.Second < elapsed {
					t.Fatalf("%s: the session ended after %s, want its read timeout %s", what, elapsed, settings.ReadTimeout)
				}
				return
			}
			time.Sleep(10 * settings.MaxPingTimeout * 4)
			synctest.Wait()
			if !env.sessionRegistered(clientSession) {
				t.Fatalf("%s: the server ended the session", what)
			}
			clientSession.dial.conn.CloseWithError(0, "")
			env.waitSessionGone(what, clientSession, goroutinesBefore, time.Minute)
		})
	}
}

// Streams past the first change nothing: the session serves the first one
// alone, and neither the others' data nor their resets end it or are read.
func TestConnectH3FailureExtraStreamsLeaveTheSessionAlone(t *testing.T) {
	for _, hybrid := range []bool{false, true} {
		what := testFailureLanes(hybrid)
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			clientSession := env.dialSession("192.0.2.10:40000", hybrid)
			conn := clientSession.dial.conn
			for i := range 8 {
				stream, err := conn.OpenStream()
				if err != nil {
					t.Fatalf("%s: stream %d: %v", what, i, err)
				}
				if _, err := stream.Write(make([]byte, 1024)); err != nil {
					t.Fatalf("%s: stream %d: %v", what, i, err)
				}
				if i%2 == 0 {
					stream.CancelWrite(0x17)
					stream.CancelRead(0x17)
				}
				uniStream, err := conn.OpenUniStream()
				if err != nil {
					t.Fatalf("%s: uni stream %d: %v", what, i, err)
				}
				if _, err := uniStream.Write(make([]byte, 1024)); err != nil {
					t.Fatalf("%s: uni stream %d: %v", what, i, err)
				}
			}
			// the session's own stream still carries frames both ways
			for range 4 {
				if err := clientSession.framer.Write(clientSession.stream, nil); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				message, err := clientSession.framer.Read(clientSession.stream)
				if err != nil {
					t.Fatalf("%s: no heartbeat: %v", what, err)
				}
				connect.MessagePoolReturn(message)
			}
			if !env.sessionRegistered(clientSession) {
				t.Fatalf("%s: the extra streams ended the session", what)
			}
			conn.CloseWithError(0, "")
			env.waitSessionGone(what, clientSession, goroutinesBefore, time.Minute)
		})
	}
}
