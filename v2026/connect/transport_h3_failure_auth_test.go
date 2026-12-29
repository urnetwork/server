package connect

// A connect connection over H3 between its handshake and its session: a client
// that leaves or stalls at each step of the auth exchange, an auth message the
// handler refuses, and a handler that drains or stops while a connection is at
// each step. The auth budget bounds every wait, and whatever ends a connection
// gives back its rate limit charge, its slot and everything else it took.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// What a client has done by a step of the auth exchange, from a completed
// handshake on.
type testFailureAuthStep struct {
	what string
	// the client's stream by then, nil before it opens one, and whether its
	// session is up
	reach func(env *testFailureEnv, dial *testFailureDial) *quic.Stream
	// whether the handler still waits for the auth message
	awaitsAuth bool
}

// The steps, in order.
func testFailureAuthSteps(t testing.TB) []testFailureAuthStep {
	write := func(env *testFailureEnv, dial *testFailureDial, written []byte) *quic.Stream {
		t.Helper()
		stream, err := dial.conn.OpenStreamSync(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Write(written); err != nil {
			t.Fatal(err)
		}
		return stream
	}
	return []testFailureAuthStep{
		{
			what: "before its stream",
			reach: func(*testFailureEnv, *testFailureDial) *quic.Stream {
				return nil
			},
			awaitsAuth: true,
		},
		{
			what: "inside the auth frame's header",
			reach: func(env *testFailureEnv, dial *testFailureDial) *quic.Stream {
				auth, _ := newTestFailureAuth(false)
				return write(env, dial, testFailureAuthBytes(t, auth)[:2])
			},
			awaitsAuth: true,
		},
		{
			what: "inside the auth frame's message",
			reach: func(env *testFailureEnv, dial *testFailureDial) *quic.Stream {
				auth, _ := newTestFailureAuth(false)
				authBytes := testFailureAuthBytes(t, auth)
				return write(env, dial, authBytes[:len(authBytes)/2])
			},
			awaitsAuth: true,
		},
		{
			what: "in its session",
			reach: func(env *testFailureEnv, dial *testFailureDial) *quic.Stream {
				return env.openSession(dial, false).stream
			},
		},
		{
			what: "in its hybrid session",
			reach: func(env *testFailureEnv, dial *testFailureDial) *quic.Stream {
				return env.openSession(dial, true).stream
			},
		},
	}
}

// A client that leaves, or goes silent, at each step before its session is
// charged once and released once. A close is met when it arrives; a silence,
// and a client that stays but says nothing more, at the auth budget, and the
// client that stays reads a close with code 0 and no reason.
func TestConnectH3FailureClientStopsBeforeItsSession(t *testing.T) {
	leaves := []struct {
		what  string
		leave func(dial *testFailureDial, stream *quic.Stream)
		// whether the handler learns of it only at the auth budget
		waits bool
		// the end the client reads, when it stays to read one
		stays bool
	}{
		{
			what: "goes silent",
			leave: func(dial *testFailureDial, _ *quic.Stream) {
				dial.path.setSilent(true)
			},
			waits: true,
		},
		{
			what:  "says nothing more",
			leave: func(*testFailureDial, *quic.Stream) {},
			waits: true,
			stays: true,
		},
		{
			what: "closes",
			leave: func(dial *testFailureDial, _ *quic.Stream) {
				dial.conn.CloseWithError(0x17, "leaving")
			},
		},
		{
			what: "resets its stream",
			leave: func(_ *testFailureDial, stream *quic.Stream) {
				if stream != nil {
					stream.CancelWrite(0x17)
				}
			},
			stays: true,
		},
		{
			what: "ends its stream",
			leave: func(_ *testFailureDial, stream *quic.Stream) {
				if stream != nil {
					stream.Close()
				}
			},
			stays: true,
		},
	}
	for _, step := range testFailureAuthSteps(t) {
		if !step.awaitsAuth {
			// transport_h3_failure_session_test.go
			continue
		}
		for _, leave := range leaves {
			what := fmt.Sprintf("a client that %s %s", leave.what, step.what)
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
				goroutinesBefore := testFailureGoroutineCount(t)
				startTime := time.Now()
				dial := env.dialConnect("192.0.2.10:40000")
				stream := step.reach(env, dial)
				time.Sleep(10 * testFailureLatency)
				if charges := memoryRedis.chargeCount(); charges != 1 {
					t.Fatalf("%s: charged %d times", what, charges)
				}
				leave.leave(dial, stream)
				waits := leave.waits || stream == nil && leave.stays
				bound := 10 * testFailureLatency
				if waits {
					bound = env.handler.settings.ReadTimeout + time.Second
				}
				elapsed := env.waitReleased(what, bound)
				if sinceStart := time.Since(startTime); waits && sinceStart < env.handler.settings.ReadTimeout {
					t.Fatalf("%s: ended %s into the connection, before its auth budget %s", what, sinceStart, env.handler.settings.ReadTimeout)
				}
				if leave.stays {
					expectTestFailureClose(t, what, dial.conn, 0, "")
				}
				dial.close()
				env.expectNoSlotHeld(what, "192.0.2.10")
				if charges := memoryRedis.chargeCount(); charges != 1 {
					t.Fatalf("%s: charged %d times", what, charges)
				}
				if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
					t.Fatalf("%s: %d goroutines after %s, %d before the client", what, goroutines, elapsed, goroutinesBefore)
				}
			})
		}
	}
}

// The auth budget bounds the whole auth exchange, not each read: a client that
// keeps sending its auth message a byte at a time is closed at the budget, as
// one that sends nothing is.
func TestConnectH3FailureSlowAuthEndsAtTheBudget(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		budget := env.handler.settings.ReadTimeout
		startTime := time.Now()
		dial := env.dialConnect("192.0.2.10:40000")
		stream, err := dial.conn.OpenStreamSync(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		auth, _ := newTestFailureAuth(false)
		authBytes := testFailureAuthBytes(t, auth)
		if time.Duration(len(authBytes))*100*time.Millisecond < 2*budget {
			t.Fatalf("the auth message of %d bytes is too short to outlast the budget", len(authBytes))
		}
		written := 0
		for ; written < len(authBytes); written += 1 {
			if _, err := stream.Write(authBytes[written : written+1]); err != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		expectTestFailureClose(t, "a slow client", dial.conn, 0, "")
		if elapsed := time.Since(startTime); elapsed < budget || budget+time.Second < elapsed {
			t.Fatalf("a slow client was closed after %s and %d bytes, want the budget %s", elapsed, written, budget)
		}
		env.waitReleased("a slow client", time.Second)
		env.expectNoSlotHeld("a slow client", "192.0.2.10")
	})
}

// A first frame that is no acceptable auth message ends the connection at
// once. A refused credential is closed with the authorization close code and
// reason, which tells a client not to redial, and is counted; anything else
// is a close with code 0 and no reason, which a client reads as a drop.
func TestConnectH3FailureRefusedAuthEndsAtOnce(t *testing.T) {
	// a frame of a length prefix and body
	frame := func(length uint16, body []byte) []byte {
		return append(binary.BigEndian.AppendUint16(nil, length), append([]byte{0, 0}, body...)...)
	}
	authWith := func(change func(auth *protocol.Auth)) func(t *testing.T) []byte {
		return func(t *testing.T) []byte {
			auth, _ := newTestFailureAuth(false)
			change(auth)
			return testFailureAuthBytes(t, auth)
		}
	}
	cases := []struct {
		what  string
		first func(t *testing.T) []byte
		// the close the client reads
		code   quic.ApplicationErrorCode
		reason string
	}{
		{
			what: "a frame longer than the framer takes",
			first: func(*testing.T) []byte {
				return frame(0xffff, nil)
			},
		},
		{
			what: "an empty frame",
			first: func(*testing.T) []byte {
				return frame(0, nil)
			},
		},
		{
			what: "bytes that are no message",
			first: func(*testing.T) []byte {
				return frame(8, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
			},
		},
		{
			what: "a message that is no auth",
			first: func(t *testing.T) []byte {
				message, err := connect.EncodeFrame(&protocol.SimpleMessage{}, connect.DefaultProtocolVersion)
				if err != nil {
					t.Fatal(err)
				}
				defer connect.MessagePoolReturn(message)
				return frame(uint16(len(message)), message)
			},
		},
		{
			what:   "no credential",
			first:  authWith(func(auth *protocol.Auth) { auth.ByJwt = "" }),
			code:   quic.ApplicationErrorCode(session.AuthorizationRejectedCloseCode),
			reason: "authorization refused",
		},
		{
			what:   "a credential that isn't one",
			first:  authWith(func(auth *protocol.Auth) { auth.ByJwt = "synthetic" }),
			code:   quic.ApplicationErrorCode(session.AuthorizationRejectedCloseCode),
			reason: "authorization refused",
		},
		{
			what: "a credential whose signature was changed",
			first: authWith(func(auth *protocol.Auth) {
				changed := []byte(auth.ByJwt)
				changed[len(changed)-8] ^= 'A' ^ 'B'
				auth.ByJwt = string(changed)
			}),
			code:   quic.ApplicationErrorCode(session.AuthorizationRejectedCloseCode),
			reason: "authorization refused",
		},
		{
			what: "a network's credential",
			first: authWith(func(auth *protocol.Auth) {
				auth.ByJwt = session.NewByJwt(server.NewId(), server.NewId(), "h3-failure", false, false).Testing_Sign()
			}),
			code:   quic.ApplicationErrorCode(session.AuthorizationRejectedCloseCode),
			reason: "authorization refused",
		},
		{
			// malformed, and so no refusal of the credential
			what:  "an instance id that isn't one",
			first: authWith(func(auth *protocol.Auth) { auth.InstanceId = []byte{1, 2, 3} }),
		},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			refusals := connectCredentialRefusals.WithLabelValues(connectTransportH3, providerAppVersionLabel("0.0.0", time.Now()))
			refusalsBefore := testutil.ToFloat64(refusals)
			dial := env.dialConnect("192.0.2.10:40000")
			stream, err := dial.conn.OpenStreamSync(env.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stream.Write(c.first(t)); err != nil {
				t.Fatal(err)
			}
			startTime := time.Now()
			expectTestFailureClose(t, c.what, dial.conn, c.code, c.reason)
			if elapsed := time.Since(startTime); 10*testFailureLatency < elapsed {
				t.Fatalf("%s: closed after %s", c.what, elapsed)
			}
			wantRefusals := 0.0
			if c.code != 0 {
				wantRefusals = 1
			}
			if counted := testutil.ToFloat64(refusals) - refusalsBefore; counted != wantRefusals {
				t.Fatalf("%s: counted as %v credential refusals, want %v", c.what, counted, wantRefusals)
			}
			dial.close()
			env.waitReleased(c.what, time.Second)
			env.expectNoSlotHeld(c.what, "192.0.2.10")
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the client", c.what, goroutines, goroutinesBefore)
			}
		})
	}
}

// A client that stops the server's half of its stream before it sends its auth
// message can be sent no answer: the connection ends at once, its session
// registered for no one.
func TestConnectH3FailureStopSendingBeforeTheAuthEndsAtOnce(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		goroutinesBefore := testFailureGoroutineCount(t)
		dial := env.dialConnect("192.0.2.10:40000")
		stream, err := dial.conn.OpenStreamSync(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		auth, clientId := newTestFailureAuth(false)
		authBytes := testFailureAuthBytes(t, auth)
		if _, err := stream.Write(authBytes[:1]); err != nil {
			t.Fatal(err)
		}
		stream.CancelRead(0x17)
		time.Sleep(10 * testFailureLatency)
		if _, err := stream.Write(authBytes[1:]); err != nil {
			t.Fatal(err)
		}
		expectTestFailureClose(t, "the stopped client", dial.conn, 0, "")
		env.waitReleased("the stopped client", 10*testFailureLatency)
		env.exchange.stateLock.Lock()
		_, registered := env.exchange.connections[clientId]
		env.exchange.stateLock.Unlock()
		if registered {
			t.Fatal("a client that can't be answered was left registered")
		}
		dial.close()
		env.expectNoSlotHeld("the stopped client", "192.0.2.10")
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the client", goroutines, goroutinesBefore)
		}
	})
}

// The handler's close ends a connection at every step at once, with a close
// the client reads and nothing left behind, and refuses the next one.
func TestConnectH3FailureHandlerCloseEndsEveryStep(t *testing.T) {
	for _, step := range testFailureAuthSteps(t) {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			dial := env.dialConnect("192.0.2.10:40000")
			step.reach(env, dial)
			time.Sleep(10 * testFailureLatency)

			env.handler.Close()
			expectTestFailureClose(t, step.what, dial.conn, 0, "")
			env.waitReleased(step.what, 10*testFailureLatency)

			// a closing handler closes what it is handed
			late := env.startDial(env.network.client(t, "192.0.2.11:40000"), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), nil)
			<-late.done
			if late.err != nil {
				t.Fatalf("%s: %v", step.what, late.err)
			}
			env.expectResult(step.what, testFailureServedResult(frontPortQuic, frontQuicResultConnect))
			expectTestFailureClose(t, step.what+", a later connection", late.conn, 0, "")
			env.waitReleased(step.what, 10*testFailureLatency)
			for i, client := range []*testFailureDial{dial, late} {
				client.close()
				env.expectNoSlotHeld(step.what, fmt.Sprintf("192.0.2.%d", 10+i))
			}
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the client", step.what, goroutines, goroutinesBefore)
			}
		})
	}
}

// A drain that begins while a connection's handshake is under way refuses it
// with code 0 and the reason draining, before any charge, as it refuses every
// later one.
func TestConnectH3FailureDrainRefusesAConnectionNotYetServed(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		refused := drainRefusalsCounter.WithLabelValues(drainRefusalCarrierQuic)
		refusedBefore := testutil.ToFloat64(refused)
		// the first client's Finished is lost until the drain has begun
		early := env.startDial(
			env.network.client(t, "192.0.2.10:40000"),
			frontPortQuic,
			env.oneDatagramTlsConfig(testFrontConnectName, nil),
			testFailureClientConfig(),
			func(path *testFailurePath) {
				path.shapeSent = testFailureLoseAfter(1)
			},
		)
		nextTestFailure(t, env.dispatched, "the early connection's dispatch")
		env.exchange.draining.Store(true)
		early.path.shape(func(path *testFailurePath) {
			path.shapeSent = nil
		})
		<-early.done
		if early.err != nil {
			t.Fatal(early.err)
		}
		late := env.startDial(env.network.client(t, "192.0.2.11:40000"), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), nil)
		<-late.done
		if late.err != nil {
			t.Fatal(late.err)
		}
		for _, dial := range []*testFailureDial{early, late} {
			expectTestFailureClose(t, "a connection during the drain", dial.conn, 0, "draining")
			if result := nextTestFailure(t, env.results, "a connection during the drain"); result.result != frontQuicResultConnect {
				t.Fatalf("a connection during the drain was counted as %+v", result)
			}
		}
		env.waitReleased("the refused connections", time.Second)
		if counted := testutil.ToFloat64(refused) - refusedBefore; counted != 2 {
			t.Fatalf("%v connections counted as refused by the drain, want 2", counted)
		}
		if commands := memoryRedis.commands(); commands != 0 {
			t.Fatalf("%d Redis commands for connections the drain refused", commands)
		}
	})
}

// A connection the handler already serves when a drain begins is not refused
// by it: the gate is at the start, so a client still authenticating finishes,
// and its session is registered with the draining exchange, whose sweep then
// ends it as it ends those that were up. Each end is a close with code 0 and no
// reason, which a client reads as a drop and redials.
func TestConnectH3FailureDrainSweepsAServedConnection(t *testing.T) {
	for _, step := range testFailureAuthSteps(t) {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
			goroutinesBefore := testFailureGoroutineCount(t)
			// a session up throughout, which the sweep meets first or last
			other := env.dialSession("192.0.2.20:40000", false)
			env.expectResult("the other session", testFailureServedResult(frontPortQuic, frontQuicResultConnect))
			dial := env.dialConnect("192.0.2.10:40000")
			stream := step.reach(env, dial)
			time.Sleep(10 * testFailureLatency)

			env.exchange.draining.Store(true)
			time.Sleep(10 * testFailureLatency)
			if dial.conn.Context().Err() != nil {
				t.Fatalf("%s: the drain's start closed a served connection: %v", step.what, context.Cause(dial.conn.Context()))
			}
			if step.awaitsAuth {
				// it opens its session now, on a stream of its own, or fails if
				// its first one is under way
				if stream == nil {
					env.openSession(dial, false)
				} else {
					stream.CancelWrite(0)
				}
			}
			swept := make(chan struct{})
			go func() {
				defer close(swept)
				env.exchange.Drain()
			}()
			expectTestFailureClose(t, step.what, dial.conn, 0, "")
			expectTestFailureClose(t, "the other session", other.dial.conn, 0, "")
			nextTestFailure(t, swept, step.what+": the sweep")
			env.waitReleased(step.what, time.Minute)
			dial.close()
			other.dial.close()
			if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
				t.Fatalf("%s: %d goroutines, %d before the clients", step.what, goroutines, goroutinesBefore)
			}
		})
	}
}

// The front's forced close, as after a drain that left a connection up or a
// cancel with no drain, sends every connect connection its close before its
// transport's, at every step, so its client redials at once. Before, only api
// connections were closed, and the transport destroyed the rest, so each
// connect client waited out its own idle timeout.
func TestConnectH3FailureFrontCloseEndsEveryStep(t *testing.T) {
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		for _, step := range testFailureAuthSteps(t) {
			what := portKind + " " + step.what
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
				dial := env.dialConnectOn(portKind, "192.0.2.10:40000")
				step.reach(env, dial)
				time.Sleep(10 * testFailureLatency)
				startTime := time.Now()
				env.frontServer.close()
				if elapsed := time.Since(startTime); time.Second < elapsed {
					t.Fatalf("%s: the front's close took %s", what, elapsed)
				}
				expectTestFailureClose(t, what, dial.conn, 0, "")
				if elapsed := time.Since(startTime); time.Second < elapsed {
					t.Fatalf("%s: the client read its close after %s", what, elapsed)
				}
				env.waitReleased(what, time.Second)
				env.expectNoSlotHeld(what, "192.0.2.10")
			})
		}
	}
}

// The handler's own listener, behind the lb, sends each of its connections its
// close before its transport's when the handler closes, whatever they wait on:
// here on a Redis that hangs past the handler's close, so nothing else can
// close them in time. Before, the transport's close raced each connection's
// own, and one that lost left its client to its idle timeout.
func TestConnectH3FailureListenerCloseEndsItsConnections(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		wire := installTestFailureRedisWire(t)
		wire.hung.Store(true)
		network := newTestFailureNetwork()
		settings := DefaultConnectHandlerSettings()
		settings.EnableProxyProtocol = false
		settings.TransportTlsSettings.EnableSelfSign = true
		settings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
		testFailureSessionSettings(settings)
		key := connectListenerKey{transport: connectListenerTransportH3, port: 0}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		listenerUp := make(chan struct{}, 1)
		handler := &ConnectHandler{
			ctx:            ctx,
			cancel:         cancel,
			handlerId:      server.NewId(),
			settings:       settings,
			exchange:       newTestFailureExchange(ctx),
			transportTls:   server.NewTransportTls(map[string]bool{}, settings.TransportTlsSettings),
			listenerStates: map[connectListenerKey]bool{key: false},
			listenerStateObserver: func(_ connectListenerKey, up bool) {
				if up {
					listenerUp <- struct{}{}
				}
			},
		}
		socket := network.bind(netip.MustParseAddrPort("127.0.0.1:4430"), nil)
		listenerExit := make(chan error, 1)
		go func() {
			listenerExit <- handler.listenH3(key, socket)
		}()
		nextTestFailure(t, listenerUp, "the listener")
		transport := &quic.Transport{Conn: network.client(t, "192.0.2.10:40000")}
		defer transport.Close()
		// the deterministic self-signed test identity
		tlsConfig := &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"}
		conns := []*quic.Conn{}
		for range 8 {
			conn, err := transport.Dial(ctx, socket.LocalAddr(), tlsConfig, testFailureClientConfig())
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
		}
		waitTestFailure(t, time.Second, "the charges", func() bool {
			return wire.totalCount() == int64(len(conns))
		})

		startTime := time.Now()
		handler.Close()
		nextTestFailure(t, listenerExit, "the listener's exit")
		for _, conn := range conns {
			expectTestFailureClose(t, "a connection of the listener", conn, 0, "")
		}
		if elapsed := time.Since(startTime); time.Second < elapsed {
			t.Fatalf("the listener's connections were closed after %s", elapsed)
		}
		// each is let go once its Redis command ends
		waitTestFailure(t, time.Minute, "the handler's connections", func() bool {
			handler.activeLock.Lock()
			defer handler.activeLock.Unlock()
			return handler.activeCount == 0
		})
	})
}
