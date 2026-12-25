package connect

// Handshakes that fail or struggle on the front's QUIC port: a client that
// leaves at each step, a path that loses each datagram, a source that receives
// nothing, and a ClientHello the front doesn't serve. A handshake that fails
// is counted once with its reason and leaves nothing behind; one whose path
// only struggles completes, once.

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"

	"github.com/urnetwork/server/v2026/nginx"
)

// A client that leaves during its handshake, silently or with a close, on each
// port, for a connect name and an api one, is counted once as a failed
// handshake and costs its address nothing: no rate limit charge, no slot under
// the cap, no unvalidated handshake held, and no goroutine. A silent one is
// held for the handshake idle timeout and a closing one is let go when its
// close arrives.
func TestFrontQuicFailureClientLeavesDuringTheHandshake(t *testing.T) {
	steps := []struct {
		what string
		// the client's datagrams that arrive, and what arrives of them
		shape func(path *testFailurePath)
		// the class the whodis port's trace gives the failure
		silentClass string
	}{
		{
			what: "after its Initial",
			shape: func(path *testFailurePath) {
				path.receivedSilent = true
			},
			silentClass: frontQuicHandshakeClassHelloOnly,
		},
		{
			what: "after its Initial, acknowledging the front's flight with nothing",
			shape: func(path *testFailurePath) {
				path.shapeSent = testFailureLoseAfter(1)
			},
			silentClass: frontQuicHandshakeClassHelloOnly,
		},
		{
			what: "before its Finished",
			shape: func(path *testFailurePath) {
				path.shapeSent = func(number int, payload []byte) []byte {
					switch number {
					case 1:
						return payload
					case 2:
						// its Initial ACK of the front's flight, without the
						// Handshake packet that follows it
						shaped, ok := testFrontQuicFirstInitialOnly(payload)
						if !ok {
							return nil
						}
						return shaped
					default:
						return nil
					}
				}
			},
			silentClass: frontQuicHandshakeClassAbandoned,
		},
	}
	names := []struct {
		serverName string
		nextProtos []string
	}{
		{serverName: testFrontConnectName},
		{serverName: testFrontApiName, nextProtos: []string{http3.NextProtoH3}},
	}
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		for _, name := range names {
			for _, step := range steps {
				what := fmt.Sprintf("%s %s %s", portKind, name.serverName, step.what)
				runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
					env := newTestFailureEnv(t, memoryRedis, nil)
					goroutinesBefore := testFailureGoroutineCount(t)
					dial := env.startDial(
						env.network.client(t, "192.0.2.10:40000"),
						portKind,
						env.oneDatagramTlsConfig(name.serverName, name.nextProtos),
						testFailureClientConfig(),
						func(path *testFailurePath) {
							// the first step's client repeats its Initial, which
							// would restart the front's wait
							step.shape(path)
							if path.shapeSent == nil {
								path.shapeSent = testFailureLoseAfter(1)
							}
						},
					)
					if dispatch := nextTestFailure(t, env.dispatched, what); dispatch.serverName != name.serverName {
						t.Fatalf("%s: dispatch = %+v", what, dispatch)
					}
					class := frontQuicHandshakeClassNone
					idleTimeout := env.handler.NewQuicConfig().HandshakeIdleTimeout
					if portKind == frontPortWhodis {
						class = step.silentClass
						idleTimeout = env.settings.WhodisHandshakeIdleTimeout
					}
					startTime := time.Now()
					env.expectResult(what, testFrontConnectionResult{
						portKind: portKind,
						result:   frontQuicResultHandshakeFailed,
						reason:   frontQuicHandshakeReasonIdleTimeout,
						class:    class,
					})
					if elapsed := time.Since(startTime); idleTimeout+time.Second < elapsed {
						t.Fatalf("%s: the front waited %s for a silent client, want %s", what, elapsed, idleTimeout)
					}
					dial.close()
					env.waitReleased(what, time.Second)
					env.expectNoSlotHeld(what, "192.0.2.10")
					if commands := memoryRedis.commands(); commands != 0 {
						t.Fatalf("%s: %d Redis commands for an address that proved nothing", what, commands)
					}
					if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
						t.Fatalf("%s: %d goroutines, %d before the client", what, goroutines, goroutinesBefore)
					}
				})
			}
		}
	}
}

// A client that gives up its dial before it heard the front says so, and the
// front lets its handshake go when that arrives, with the reason peer_closed,
// rather than at the idle timeout.
func TestFrontQuicFailureCanceledDialIsLetGoAtOnce(t *testing.T) {
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, nil)
			dial := env.startDial(
				env.network.client(t, "192.0.2.10:40000"),
				portKind,
				env.oneDatagramTlsConfig(testFrontConnectName, nil),
				testFailureClientConfig(),
				func(path *testFailurePath) {
					path.receivedSilent = true
				},
			)
			nextTestFailure(t, env.dispatched, portKind+" dispatch")
			dial.cancel()
			startTime := time.Now()
			class := frontQuicHandshakeClassNone
			if portKind == frontPortWhodis {
				class = frontQuicHandshakeClassHelloOnly
			}
			env.expectResult(portKind, testFrontConnectionResult{
				portKind: portKind,
				result:   frontQuicResultHandshakeFailed,
				reason:   frontQuicHandshakeReasonPeerClosed,
				class:    class,
			})
			if elapsed := time.Since(startTime); time.Second < elapsed {
				t.Fatalf("%s: a canceled dial was let go after %s", portKind, elapsed)
			}
			env.waitReleased(portKind, time.Second)
			env.expectNoSlotHeld(portKind, "192.0.2.10")
		})
	}
}

// Echoes each stream of a connection until it ends, as a stand-in for what a
// connect session carries.
func testFailureEcho(conn *quic.Conn) {
	for {
		stream, err := conn.AcceptStream(conn.Context())
		if err != nil {
			return
		}
		go func() {
			defer stream.Close()
			buffer := make([]byte, 64*1024)
			for {
				n, err := stream.Read(buffer)
				if 0 < n {
					if _, err := stream.Write(buffer[:n]); err != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}
}

// A front option that echoes connect connections.
func testFailureServeEcho(conn *quic.Conn, _ ResidentCarrier) bool {
	testFailureEcho(conn)
	conn.CloseWithError(0, "")
	return true
}

// Sends size bytes on a new stream and fails unless the same come back.
func expectTestFailureEcho(t testing.TB, what string, conn *quic.Conn, size int, timeout time.Duration) time.Duration {
	t.Helper()
	startTime := time.Now()
	elapsed, err := echoTestFailure(conn, size, timeout)
	if err != nil {
		t.Fatalf("%s: no echo within %s: %v", what, time.Since(startTime), err)
	}
	return elapsed
}

// One echo of size bytes on a new stream, within timeout.
func echoTestFailure(conn *quic.Conn, size int, timeout time.Duration) (time.Duration, error) {
	startTime := time.Now()
	stream, err := conn.OpenStream()
	if err != nil {
		return 0, err
	}
	defer stream.CancelRead(0)
	if err := stream.SetDeadline(startTime.Add(timeout)); err != nil {
		return 0, err
	}
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i)
	}
	go func() {
		stream.Write(payload)
		stream.Close()
	}()
	received := make([]byte, 0, size)
	buffer := make([]byte, 64*1024)
	for len(received) < size {
		n, err := stream.Read(buffer)
		received = append(received, buffer[:n]...)
		if err != nil && len(received) < size {
			return 0, err
		}
	}
	for i := range payload {
		if received[i] != payload[i] {
			return 0, fmt.Errorf("byte %d of the echo differs", i)
		}
	}
	return time.Since(startTime), nil
}

// The loss of any one of the first datagrams in either direction, or of the
// first few together, only delays a connection: its handshake completes, once,
// and its first bytes are answered, each step within a few retransmission
// timeouts. Both a ClientHello of one datagram and one of two, with the ML-KEM
// key share every current client sends, and both QUIC versions.
func TestFrontQuicFailureHandshakeSurvivesTheLossOfAnyDatagram(t *testing.T) {
	const datagramCount = 8
	type loss struct {
		what  string
		shape func(path *testFailurePath)
	}
	losses := []loss{}
	for number := 1; number <= datagramCount; number += 1 {
		losses = append(
			losses,
			loss{
				what: fmt.Sprintf("the client's datagram %d lost", number),
				shape: func(path *testFailurePath) {
					path.shapeSent = testFailureLose(number)
				},
			},
			loss{
				what: fmt.Sprintf("the front's datagram %d lost", number),
				shape: func(path *testFailurePath) {
					path.shapeReceived = testFailureLose(number)
				},
			},
		)
	}
	for _, count := range []int{2, 3} {
		numbers := []int{}
		for number := 1; number <= count; number += 1 {
			numbers = append(numbers, number)
		}
		losses = append(
			losses,
			loss{
				what: fmt.Sprintf("the client's first %d datagrams lost", count),
				shape: func(path *testFailurePath) {
					path.shapeSent = testFailureLose(numbers...)
				},
			},
			loss{
				what: fmt.Sprintf("the front's first %d datagrams lost", count),
				shape: func(path *testFailurePath) {
					path.shapeReceived = testFailureLose(numbers...)
				},
			},
			loss{
				what: fmt.Sprintf("the first %d datagrams lost each way", count),
				shape: func(path *testFailurePath) {
					path.shapeSent = testFailureLose(numbers...)
					path.shapeReceived = testFailureLose(numbers...)
				},
			},
		)
	}
	for _, oneDatagramHello := range []bool{true, false} {
		for _, version := range []quic.Version{quic.Version1, quic.Version2} {
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{serveConnect: testFailureServeEcho})
				for i, loss := range losses {
					what := fmt.Sprintf("one datagram hello %t, version %s, %s", oneDatagramHello, version, loss.what)
					tlsConfig := env.clientTlsConfig(testFrontConnectName, nil)
					if oneDatagramHello {
						tlsConfig = env.oneDatagramTlsConfig(testFrontConnectName, nil)
					}
					quicConfig := testFailureClientConfig()
					quicConfig.Versions = []quic.Version{version}
					startTime := time.Now()
					dial := env.startDial(env.network.client(t, fmt.Sprintf("192.0.2.%d:40000", 10+i)), frontPortQuic, tlsConfig, quicConfig, loss.shape)
					<-dial.done
					if dial.err != nil {
						t.Fatalf("%s: %v", what, dial.err)
					}
					// past the handshake, so a loss after it is met too
					for range 6 {
						expectTestFailureEcho(t, what, dial.conn, 100, 10*time.Second)
					}
					// quic-go's first retransmission timeout is 200 ms, doubling
					if elapsed := time.Since(startTime); 4*time.Second < elapsed {
						t.Fatalf("%s: connected and answered after %s", what, elapsed)
					}
					sentCount, receivedCount := dial.path.counts()
					if sentCount < datagramCount || receivedCount < datagramCount {
						t.Fatalf("%s: %d datagrams sent and %d received, so the loss may not have been met", what, sentCount, receivedCount)
					}
					env.expectResult(what, testFailureServedResult(frontPortQuic, frontQuicResultConnect))
					if made := len(env.connContexts); made != 1 {
						t.Fatalf("%s: %d connections made for one dial", what, made)
					}
					<-env.connContexts
					dial.conn.CloseWithError(0, "")
					waitTestFailure(t, time.Minute, what+": the release", func() bool {
						return env.held() == ""
					})
					dial.close()
				}
			})
		}
	}
}

// Sources that never receive the front's replies, as spoofed ones don't, hold
// their handshakes only for the idle timeout, spend no limit of the address
// they claim, and are never sent more than three times what they sent, the
// bound on what the front can be made to send a victim (RFC 9000 §8.1).
func TestFrontQuicFailureSpoofedSourcesHoldNothing(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, nil)
		goroutinesBefore := testFailureGoroutineCount(t)
		const sourceCount = 16
		dials := []*testFailureDial{}
		for i := range sourceCount {
			dials = append(dials, env.startDial(
				env.network.client(t, fmt.Sprintf("198.51.100.7:%d", 40000+i)),
				frontPortQuic,
				env.clientTlsConfig(testFrontConnectName, nil),
				testFailureClientConfig(),
				func(path *testFailurePath) {
					path.receivedSilent = true
				},
			))
		}
		waitTestFailure(t, time.Minute, "the handshakes", func() bool {
			count, gauge := env.unvalidatedHandshakes()
			return count == sourceCount && gauge == sourceCount
		})
		// every source gives up, its last word unheard
		time.Sleep(10 * time.Second)
		for _, dial := range dials {
			dial.close()
		}
		for range sourceCount {
			result := nextTestFailure(t, env.results, "a spoofed source's end")
			if result.result != frontQuicResultHandshakeFailed || result.reason != frontQuicHandshakeReasonIdleTimeout {
				t.Fatalf("a spoofed source was counted as %+v", result)
			}
		}
		env.expectNoResult("the spoofed sources")
		env.waitReleased("the spoofed sources", time.Second)
		for i, dial := range dials {
			sentByteCount := 0
			func() {
				dial.path.stateLock.Lock()
				defer dial.path.stateLock.Unlock()
				for _, byteCount := range dial.path.sentByteCounts {
					sentByteCount += byteCount
				}
				if 3*sentByteCount < dial.path.receivedByteCount {
					t.Fatalf("source %d was sent %d bytes for its %d", i, dial.path.receivedByteCount, sentByteCount)
				}
			}()
		}
		env.expectNoSlotHeld("the spoofed sources", "198.51.100.7")
		if commands := memoryRedis.commands(); commands != 0 {
			t.Fatalf("%d Redis commands for sources that proved nothing", commands)
		}
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the sources", goroutines, goroutinesBefore)
		}
	})
}

// An Initial of a QUIC version, from a source of no use for anything else:
// zero-filled past its header, so it decodes as no known version's packet.
func testFailureVersionProbe(version uint32, byteCount int) []byte {
	probe := []byte{0xc0}
	probe = binary.BigEndian.AppendUint32(probe, version)
	// the destination, then the source, connection id
	probe = append(probe, 8, 1, 2, 3, 4, 5, 6, 7, 8)
	probe = append(probe, 4, 9, 10, 11, 12)
	return append(probe, make([]byte, byteCount-len(probe))...)
}

// A client of a QUIC version the front doesn't speak is answered with a
// Version Negotiation packet that lists the versions it does, v1 and v2, with
// the client's connection ids swapped, and is counted as nothing: no
// connection, no handshake held, no limit spent. A datagram too small for an
// Initial isn't answered, so the answer amplifies nothing.
func TestFrontQuicFailureUnknownVersionIsNegotiatedAndCountsNothing(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, nil)
		goroutinesBefore := testFailureGoroutineCount(t)
		socket := env.network.client(t, "192.0.2.10:40000")
		for _, byteCount := range []int{1200, 1199, 100} {
			// 0x?a?a?a?a is reserved for exercising negotiation (RFC 9000 §15)
			if _, err := socket.WriteTo(testFailureVersionProbe(0x1a2a3a4a, byteCount), env.target(frontPortQuic)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * testFailureLatency)
			synctest.Wait()
			answered := socket.path.receivedOfKind(testFailurePacketVersionNegotiation)
			if want := 1; answered != want {
				t.Fatalf("a probe of %d bytes: %d Version Negotiation packets in all, want %d", byteCount, answered, want)
			}
		}
		_, receivedCount := socket.path.counts()
		if receivedCount != 1 {
			t.Fatalf("%d datagrams answered the probes, want one", receivedCount)
		}
		answer := make([]byte, 2048)
		n, _, err := socket.ReadFrom(answer)
		if err != nil {
			t.Fatal(err)
		}
		answer = answer[:n]
		// version 0, then the client's source id, then its destination id
		header := append([]byte{0, 0, 0, 0, 4, 9, 10, 11, 12, 8}, 1, 2, 3, 4, 5, 6, 7, 8)
		if len(answer) < 1+len(header) || answer[0]&0x80 == 0 || string(answer[1:1+len(header)]) != string(header) {
			t.Fatalf("the answer is %x, want a Version Negotiation packet to the probe", answer)
		}
		versions := map[quic.Version]bool{}
		for list := answer[1+len(header):]; 4 <= len(list); list = list[4:] {
			versions[quic.Version(binary.BigEndian.Uint32(list))] = true
		}
		if !versions[quic.Version1] || !versions[quic.Version2] {
			t.Fatalf("the answer lists %v, want v1 and v2", versions)
		}
		select {
		case <-env.connContexts:
			t.Fatal("a version probe made a connection")
		default:
		}
		env.expectNoResult("the version probes")
		if held := env.held(); held != "" {
			t.Fatalf("the version probes hold %s", held)
		}
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the probes", goroutines, goroutinesBefore)
		}
		// each version the front listed serves
		for i, version := range []quic.Version{quic.Version1, quic.Version2} {
			quicConfig := testFailureClientConfig()
			quicConfig.Versions = []quic.Version{version}
			dial := env.startDial(env.network.client(t, fmt.Sprintf("192.0.2.%d:40000", 20+i)), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), quicConfig, nil)
			<-dial.done
			if dial.err != nil || dial.conn.ConnectionState().Version != version {
				t.Fatalf("a client of only %s: %v", version, dial.err)
			}
			env.expectResult(version.String(), testFailureServedResult(frontPortQuic, frontQuicResultConnect))
			dial.conn.CloseWithError(0, "")
			env.waitReleased(version.String(), time.Minute)
		}
	})
}

// What each ClientHello gets by its name and protocols: a connect name is
// served with any h3 offer or none, an api name with none too, a served name
// of neither is closed with 0x1000, and a name the front doesn't serve, no
// name, or a protocol it doesn't speak fails the handshake. A handshake that
// fails leaves nothing.
func TestFrontQuicFailureClientHellosByNameAndProtocol(t *testing.T) {
	cases := []struct {
		what       string
		serverName string
		nextProtos []string
		// the result the front counts, empty when it accepts no connection
		result string
		reason string
		// how the dial fails: the alert the client reads or sends, zero for a
		// handshake that completes
		alert tls.AlertError
		// the application code of a connection refused after its handshake
		closeCode quic.ApplicationErrorCode
	}{
		{what: "connect, no protocol", serverName: testFrontConnectName, result: frontQuicResultConnect},
		{what: "connect, h3", serverName: testFrontConnectName, nextProtos: []string{http3.NextProtoH3}, result: frontQuicResultConnect},
		{what: "connect, an unknown protocol", serverName: testFrontConnectName, nextProtos: []string{"synthetic/1"}, result: frontQuicResultHandshakeFailed, reason: frontQuicHandshakeReasonNoAlpn, alert: frontTlsAlertNoApplicationProtocol},
		{what: "connect, an unknown protocol and h3", serverName: testFrontConnectName, nextProtos: []string{"synthetic/1", http3.NextProtoH3}, result: frontQuicResultConnect},
		{what: "api, h3", serverName: testFrontApiName, nextProtos: []string{http3.NextProtoH3}, result: frontQuicResultApi},
		{what: "api, no protocol", serverName: testFrontApiName, result: frontQuicResultApi},
		{what: "api, an unknown protocol", serverName: testFrontApiName, nextProtos: []string{"synthetic/1"}, result: frontQuicResultHandshakeFailed, reason: frontQuicHandshakeReasonNoAlpn, alert: frontTlsAlertNoApplicationProtocol},
		{what: "forwarded, h3", serverName: testFrontForwardedName, nextProtos: []string{http3.NextProtoH3}, result: frontQuicResultUnknownName, closeCode: frontQuicErrorCodeUnknownServerName},
		// internal_error
		{what: "unknown, h3", serverName: testFrontUnknownName, nextProtos: []string{http3.NextProtoH3}, alert: 80},
		{what: "unknown, no protocol", serverName: testFrontUnknownName, alert: 80},
		{what: "no name, h3", serverName: "", nextProtos: []string{http3.NextProtoH3}, alert: 80},
		{what: "no name, no protocol", serverName: "", alert: 80},
	}
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureEnv(t, memoryRedis, nil)
			goroutinesBefore := testFailureGoroutineCount(t)
			for i, c := range cases {
				what := portKind + " " + c.what
				tlsConfig := env.clientTlsConfig(c.serverName, c.nextProtos)
				if c.serverName == "" || c.serverName == testFrontUnknownName {
					// nothing verifies a name the front has no certificate for
					tlsConfig.InsecureSkipVerify = true
				}
				dial := env.startDial(env.network.client(t, fmt.Sprintf("192.0.2.%d:40000", 10+i)), portKind, tlsConfig, testFailureClientConfig(), nil)
				<-dial.done
				if c.alert != 0 {
					var transportErr *quic.TransportError
					if !errors.As(dial.err, &transportErr) || transportErr.ErrorCode != quic.TransportErrorCode(0x100+uint64(c.alert)) {
						t.Fatalf("%s: the dial ended with %v, want the alert %d", what, dial.err, c.alert)
					}
				} else if dial.err != nil {
					t.Fatalf("%s: %v", what, dial.err)
				}
				if c.result != "" {
					want := testFailureServedResult(portKind, c.result)
					if c.reason != "" {
						want.reason = c.reason
						if portKind == frontPortWhodis {
							want.class = frontQuicHandshakeClassAbandoned
						}
					}
					env.expectResult(what, want)
				} else {
					env.expectNoResult(what)
				}
				if c.closeCode != 0 {
					expectTestFailureClose(t, what, dial.conn, c.closeCode, "unknown server name")
				}
				if dial.conn != nil {
					dial.conn.CloseWithError(0, "")
				}
				waitTestFailure(t, time.Minute, what+": the release", func() bool {
					return env.held() == ""
				})
				dial.close()
				if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
					t.Fatalf("%s: %d goroutines, %d before the client", what, goroutines, goroutinesBefore)
				}
			}
			// one handshake per completed case, and one connection context per
			// ClientHello, each ended
			contextCount := len(env.connContexts)
			if contextCount != len(cases) {
				t.Fatalf("%s: %d connections made for %d ClientHellos", portKind, contextCount, len(cases))
			}
			for range contextCount {
				connCtx := <-env.connContexts
				if connCtx.Err() == nil {
					t.Fatalf("%s: a connection outlived its client", portKind)
				}
			}
		})
	}
}

// An address's slot under the cap is charged only for a completed handshake:
// at the cap of its class, a client whose handshake never completes is neither
// refused nor holds a slot, and a completed one is refused with 0x1001.
func TestFrontQuicFailureCapCountsOnlyCompletedHandshakes(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, nil)
		releases := []func(){}
		for range env.connectionCap() {
			release, ok := env.nginxFront.AcquireQuicConnection(testFrontInterfaceA, netip.MustParseAddr("192.0.2.10"), nginx.NameClassConnect)
			if !ok {
				t.Fatal("the cap refused below itself")
			}
			releases = append(releases, release)
		}
		silent := env.startDial(
			env.network.client(t, "192.0.2.10:40000"),
			frontPortQuic,
			env.oneDatagramTlsConfig(testFrontConnectName, nil),
			testFailureClientConfig(),
			func(path *testFailurePath) {
				path.shapeSent = testFailureLoseAfter(1)
			},
		)
		nextTestFailure(t, env.dispatched, "the silent client's dispatch")
		refused := env.startDial(env.network.client(t, "192.0.2.10:40001"), frontPortQuic, env.clientTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), nil)
		<-refused.done
		if refused.err != nil {
			t.Fatal(refused.err)
		}
		env.expectResult("the completed client", testFailureServedResult(frontPortQuic, frontQuicResultRateLimited))
		expectTestFailureClose(t, "the completed client", refused.conn, frontQuicErrorCodeRateLimited, "too many connections")
		env.expectResult("the silent client", testFrontConnectionResult{
			portKind: frontPortQuic,
			result:   frontQuicResultHandshakeFailed,
			reason:   frontQuicHandshakeReasonIdleTimeout,
			class:    frontQuicHandshakeClassNone,
		})
		silent.close()
		for _, release := range releases {
			release()
		}
		env.waitReleased("both clients", time.Second)
		env.expectNoSlotHeld("both clients", "192.0.2.10")
	})
}
