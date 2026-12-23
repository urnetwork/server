package connect

// What a client meets when the front it was connected to is gone: a transport
// replaced or a block restarted under its connection, another block reached
// after its address changed, a session ticket of another block, and a host that
// can't send for a moment.
//
// The host spreads UDP flows over its blocks by a hash of the source address
// alone, so a client whose port moves stays on its block, and one whose address
// changes reaches another about four times in five, where its connection is as
// unknown as after a restart.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// Has the quic port's transport on the first interface lost and replaced, with
// nothing sent to the clients of the lost one.
func (self *testFailureEnv) replaceQuicTransport() {
	self.t.Helper()
	address, _ := self.address(testFrontInterfaceA, frontFamilyIpv4)
	quicGroup := self.quicGroup(address, frontPortQuic)
	lost := quicGroup.currentRun()
	lost.connGroup.Close()
	waitTestFailure(self.t, time.Minute, "the replacement", func() bool {
		return quicGroup.currentRun() != lost && self.frontServer.upCount.Value() == len(self.frontServer.sockets)
	})
}

// A client whose connection the transport it reaches doesn't know, as after its
// transport was replaced, its block restarted, or its address moved it to
// another block, hears nothing: the front sets no stateless reset key, so what
// the client sends is dropped in silence, its keepalives included, until it
// gives up at its own idle timeout, 25 s for the connect client. A fresh dial is
// served at once, and the lost connection's slot is given back.
//
// This pins today's behavior. With a key a transport answers with a stateless
// reset, which the client reads at once (the control here). A key of each
// block's own, which its next generation derives again, would end the waits
// that a restart causes. A key every block shares would end those of an address
// change too, but RFC 9000 §21.11 forbids one where a packet's source address
// picks the block: whoever saw a connection's id could have another block make
// its reset token.
func TestFrontQuicFailureUnknownConnectionIsMetWithSilence(t *testing.T) {
	for _, api := range []bool{false, true} {
		for _, keyed := range []bool{false, true} {
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				options := &testFailureOptions{
					serveConnect: testFailureServeEcho,
					fakeNginx:    true,
					mutate: func(env *testFrontEnv) {
						env.front.h3ApiHandler = testFailureBytesHandler
					},
				}
				if keyed {
					options.statelessResetKey = &quic.StatelessResetKey{1, 2, 3}
				}
				env := newTestFailureEnv(t, memoryRedis, options)
				mover := env.dialMover("192.0.2.10:40000", frontPortQuic, api, testFailureKeepaliveConfig())
				mover.expectExchange(t, "before the loss", time.Minute)
				env.replaceQuicTransport()

				startTime := time.Now()
				if err := mover.exchange(5000, 10*time.Minute); err == nil {
					t.Fatalf("%s: a lost connection was answered", mover.what)
				}
				<-mover.dial.conn.Context().Done()
				elapsed := time.Since(startTime)
				cause := context.Cause(mover.dial.conn.Context())
				var idleTimeoutErr *quic.IdleTimeoutError
				var statelessResetErr *quic.StatelessResetError
				if keyed {
					if !errors.As(cause, &statelessResetErr) || time.Second < elapsed {
						t.Fatalf("%s: with a key the client saw %v after %s, want a stateless reset at once", mover.what, cause, elapsed)
					}
				} else if !errors.As(cause, &idleTimeoutErr) || elapsed < 50*time.Second {
					t.Fatalf("%s: the client saw %v after %s: the front answers unknown connections now, so this test and its comment should change", mover.what, cause, elapsed)
				}
				waitTestFailure(t, time.Minute, "the lost connection's release", func() bool {
					return env.slotsTaken("192.0.2.10") == 0
				})
				fresh := env.dialMover("192.0.2.11:40000", frontPortQuic, api, testFailureKeepaliveConfig())
				fresh.expectExchange(t, "a fresh dial", time.Second)
			})
		}
	}
}

// A session ticket of one front resumes on another that shares its ticket
// secrets, as a block's next generation and its sibling blocks do, and is
// declined by one that doesn't, which costs its client a full handshake and
// nothing else. Neither takes early data, whatever the client offers.
func TestFrontQuicFailureResumptionOnAnotherFront(t *testing.T) {
	for _, shared := range []bool{true, false} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			newFront := func(secret byte) *testFailureEnv {
				return newTestFailureEnv(t, memoryRedis, &testFailureOptions{
					mutate: func(env *testFrontEnv) {
						secretBytes := make([]byte, 32)
						for i := range secretBytes {
							secretBytes[i] = secret
						}
						env.settings.Front.Tls.SessionTicketSecrets = [][]byte{secretBytes}
					},
				})
			}
			first := newFront(1)
			secondSecret := byte(1)
			if !shared {
				secondSecret = 2
			}
			second := newFront(secondSecret)
			// each front's fixture has an authority of its own
			roots := x509.NewCertPool()
			for _, env := range []*testFailureEnv{first, second} {
				certificate, err := x509.ParseCertificate(env.identity.certificate.Certificate[0])
				if err != nil {
					t.Fatal(err)
				}
				roots.AddCert(certificate)
			}
			sessionCache := newTestFrontSessionCache()
			tlsConfig := &tls.Config{
				RootCAs:            roots,
				ServerName:         testFrontApiName,
				NextProtos:         []string{http3.NextProtoH3},
				ClientSessionCache: sessionCache,
			}
			firstDial := first.startDial(first.network.client(t, "192.0.2.10:40000"), frontPortQuic, tlsConfig, testFailureClientConfig(), nil)
			<-firstDial.done
			if firstDial.err != nil {
				t.Fatal(firstDial.err)
			}
			nextTestFailure(t, sessionCache.stored, "a session ticket")
			firstDial.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")

			socket := second.network.client(t, "192.0.2.10:40000")
			transport := &quic.Transport{Conn: socket}
			t.Cleanup(func() { transport.Close() })
			conn, err := transport.DialEarly(second.ctx, second.target(frontPortQuic), tlsConfig, testFailureClientConfig())
			if err != nil {
				t.Fatalf("shared %t: %v", shared, err)
			}
			<-conn.HandshakeComplete()
			state := conn.ConnectionState()
			if state.TLS.DidResume != shared {
				t.Fatalf("shared %t: the second front resumed %t", shared, state.TLS.DidResume)
			}
			if state.Used0RTT {
				t.Fatalf("shared %t: the second front took early data", shared)
			}
			nextTestFailure(t, second.handshakes, "the handshake")
			second.expectResult("the second connection", testFailureServedResult(frontPortQuic, frontQuicResultApi))
			conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
			second.waitReleased("the second connection", time.Second)
		})
	}
}

// An error the front's host gives a write, as for a route lost for a moment,
// ends every connection that writes during it, without a word to its client,
// though its next write would leave: quic-go's send queue takes any write error
// but one for a packet too large, or for a host with no room for the packet, as
// the connection's end (send_queue.go Run), and the front's sockets pass each
// error on (quic.ConnGroup). A connection that writes nothing meanwhile is
// untouched (the control below), and a fresh dial is served once the host sends
// again. A host with no room for a moment, ENOBUFS, loses the packet, and the
// connection goes on. On whodis the translation between the two takes every such
// error as a lost packet, and the connection goes on.
//
// The end at the other errors pins today's behavior, which needs a change in
// quic-go's ConnGroup: a transient error, such as ENETUNREACH, EHOSTUNREACH,
// ENETDOWN or EPERM, should drop the packet, as a write with no socket left does
// already.
func TestFrontQuicFailureSocketWriteErrorEndsTheConnectionsThatWrite(t *testing.T) {
	for _, portKind := range []string{frontPortQuic, frontPortWhodis} {
		for _, errno := range []syscall.Errno{syscall.ENETUNREACH, syscall.ENOBUFS, syscall.EPERM} {
			what := fmt.Sprintf("%s %s", portKind, errno)
			runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
				env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
					serveConnect: testFailureServeEcho,
					fakeNginx:    true,
				})
				writing := env.dialMover("192.0.2.10:40000", portKind, false, testFailureKeepaliveConfig())
				writing.expectExchange(t, what+": before the error", time.Minute)
				time.Sleep(2 * time.Second)

				address := env.target(portKind).AddrPort()
				env.network.failWrites(address, &net.OpError{Op: "write", Net: "udp", Err: os.NewSyscallError("sendmsg", errno)})
				exchanged := make(chan error, 1)
				go func() {
					exchanged <- writing.exchange(5000, 10*time.Minute)
				}()
				time.Sleep(100 * time.Millisecond)
				env.network.failWrites(address, nil)

				err := <-exchanged
				if portKind == frontPortWhodis || errno == syscall.ENOBUFS {
					if err != nil {
						t.Fatalf("%s: the connection that wrote during the error: %v", what, err)
					}
				} else {
					if err == nil {
						t.Fatalf("%s: the connection that wrote during the error went on: a write error no longer ends it, so this test and its comment should change", what)
					}
					<-writing.dial.conn.Context().Done()
					var idleTimeoutErr *quic.IdleTimeoutError
					if cause := context.Cause(writing.dial.conn.Context()); !errors.As(cause, &idleTimeoutErr) {
						t.Fatalf("%s: the client saw %v, want its own idle timeout", what, cause)
					}
				}
				fresh := env.dialMover("192.0.2.12:40000", portKind, false, testFailureKeepaliveConfig())
				fresh.expectExchange(t, what+": a fresh dial", time.Minute)
			})
		}
	}
}

// The control of the test above: a connection with nothing to write during the
// error is untouched by it.
func TestFrontQuicFailureSocketWriteErrorLeavesQuietConnectionsAlone(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
			serveConnect: testFailureServeEcho,
			fakeNginx:    true,
			mutate: func(env *testFrontEnv) {
				env.front.h3ApiHandler = testFailureBytesHandler
			},
		})
		movers := []*testFailureMover{
			env.dialMover("192.0.2.10:40000", frontPortQuic, false, testFailureClientConfig()),
			env.dialMover("192.0.2.11:40000", frontPortQuic, true, testFailureClientConfig()),
		}
		for _, mover := range movers {
			mover.expectExchange(t, "before the error", time.Minute)
		}
		time.Sleep(2 * time.Second)
		address := env.target(frontPortQuic).AddrPort()
		env.network.failWrites(address, &net.OpError{Op: "write", Net: "udp", Err: os.NewSyscallError("sendmsg", syscall.ENETUNREACH)})
		time.Sleep(time.Second)
		env.network.failWrites(address, nil)
		for _, mover := range movers {
			mover.expectExchange(t, "after the error", time.Minute)
			if err := mover.dial.conn.Context().Err(); err != nil {
				t.Fatalf("%s: the connection ended", mover.what)
			}
		}
	})
}
