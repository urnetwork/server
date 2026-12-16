package connect

// The Retry a new source is asked for once the handler holds its limit of
// handshakes from addresses not yet validated: lost, answered from another
// address, answered to another transport, and answered too late. A Retry keeps
// no state, so none of them costs the front anything, and the next fresh dial
// always connects.

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	quic "github.com/urnetwork/quic-go/v2026"
)

// The limit the tests hold, so every new source past the holders is asked for
// a Retry.
const testFailureRetryLimit = 2

// A front at its limit of unvalidated handshakes, held by sources that receive
// nothing and never give up.
type testFailureRetryEnv struct {
	*testFailureEnv
	t *testing.T
	// the Retries counted before the test's clients
	retriesBefore float64
	holders       []*testFailureDial
}

// Starts a front and holds its limit. The handshake timeouts are long, so the
// holders hold it for a whole test.
func newTestFailureRetryEnv(t *testing.T, memoryRedis *testFailureRedis, handshakeTimeout time.Duration) *testFailureRetryEnv {
	t.Helper()
	env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
		mutateHandler: func(settings *ConnectHandlerSettings) {
			settings.H3MaxUnvalidatedHandshakeCount = testFailureRetryLimit
			// the QUIC config's handshake idle timeout is their sum
			settings.QuicConnectTimeout = handshakeTimeout / 2
			settings.QuicHandshakeTimeout = handshakeTimeout / 2
		},
		serveConnect: testFailureServeEcho,
	})
	retryEnv := &testFailureRetryEnv{
		testFailureEnv: env,
		t:              t,
	}
	retryEnv.hold()
	// the holders' Initials were accepted below the limit
	retryEnv.retriesBefore = testutil.ToFloat64(frontQuicRetriesCounter.WithLabelValues(testFrontInterfaceA, frontPortQuic))
	return retryEnv
}

// Holds the limit with sources that receive nothing.
func (self *testFailureRetryEnv) hold() {
	self.t.Helper()
	quicConfig := testFailureClientConfig()
	quicConfig.HandshakeIdleTimeout = time.Hour
	for i := range testFailureRetryLimit {
		self.holders = append(self.holders, self.startDial(
			self.network.client(self.t, fmt.Sprintf("198.51.100.%d:40000", 10+i)),
			frontPortQuic,
			self.oneDatagramTlsConfig(testFrontConnectName, nil),
			quicConfig,
			func(path *testFailurePath) {
				path.receivedSilent = true
				path.shapeSent = testFailureLoseAfter(1)
			},
		))
	}
	self.expectHeld("the holders")
}

// Fails unless the holders are all the front holds of unvalidated handshakes.
func (self *testFailureRetryEnv) expectHeld(what string) {
	self.t.Helper()
	waitTestFailure(self.t, time.Second, what, func() bool {
		count, gauge := self.unvalidatedHandshakes()
		return count == testFailureRetryLimit && gauge == testFailureRetryLimit
	})
}

// Has the group's transport lost and replaced, which lets its holders go.
func (self *testFailureRetryEnv) replaceTransport() {
	self.t.Helper()
	address, _ := self.address(testFrontInterfaceA, frontFamilyIpv4)
	quicGroup := self.quicGroup(address, frontPortQuic)
	lost := quicGroup.currentRun()
	lost.connGroup.Close()
	waitTestFailure(self.t, time.Minute, "the replacement", func() bool {
		return quicGroup.currentRun() != lost && self.frontServer.upCount.Value() == len(self.frontServer.sockets)
	})
	waitTestFailure(self.t, time.Minute, "the holders' release", func() bool {
		count, gauge := self.unvalidatedHandshakes()
		return count == 0 && gauge == 0
	})
}

// The Retries the front asked for since the holders.
func (self *testFailureRetryEnv) retries() float64 {
	return testutil.ToFloat64(frontQuicRetriesCounter.WithLabelValues(testFrontInterfaceA, frontPortQuic)) - self.retriesBefore
}

// The contexts of the connections made since the last call.
func (self *testFailureRetryEnv) connectionsMade() int {
	synctest.Wait()
	count := 0
	for {
		select {
		case <-self.connContexts:
			count += 1
		default:
			return count
		}
	}
}

// Starts a dial of a source that receives what its path carries.
func (self *testFailureRetryEnv) start(address string, quicConfig *quic.Config, shape func(path *testFailurePath)) *testFailureDial {
	self.t.Helper()
	return self.startDial(self.network.client(self.t, address), frontPortQuic, self.oneDatagramTlsConfig(testFrontConnectName, nil), quicConfig, shape)
}

// Fails unless a fresh source connects through one Retry, at the limit.
func (self *testFailureRetryEnv) expectFreshDialConnects(address string) {
	self.t.Helper()
	dial := self.start(address, testFailureClientConfig(), nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("a fresh dial at the limit: %v", dial.err)
	}
	if retries := dial.path.receivedOfKind(testFailurePacketRetry); retries != 1 {
		self.t.Fatalf("a fresh dial at the limit was sent %d Retries, want one", retries)
	}
	expectTestFailureEcho(self.t, "a fresh dial at the limit", dial.conn, 100, time.Minute)
	self.expectResult("a fresh dial at the limit", testFailureServedResult(frontPortQuic, frontQuicResultConnect))
	dial.conn.CloseWithError(0, "")
	dial.close()
	self.expectHeld("the holders after a fresh dial")
}

// A Retry that is lost costs the client its Initial's retransmission: the next
// Initial is answered with another Retry, which it answers, and the one dial
// connects. Only the answer makes a connection, its handshake counts as
// validated, and each Retry asked for is counted.
func TestFrontQuicFailureLostRetryIsSentAgain(t *testing.T) {
	for _, lostCount := range []int{1, 3} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureRetryEnv(t, memoryRedis, time.Hour)
			made := env.connectionsMade()
			if made != testFailureRetryLimit {
				t.Fatalf("%d connections made for %d holders", made, testFailureRetryLimit)
			}
			lost := 0
			dial := env.start("192.0.2.10:40000", testFailureClientConfig(), func(path *testFailurePath) {
				path.shapeReceived = func(number int, payload []byte) []byte {
					if testFailureKindOf(payload) == testFailurePacketRetry && lost < lostCount {
						lost += 1
						return nil
					}
					return payload
				}
			})
			<-dial.done
			if dial.err != nil {
				t.Fatalf("%d Retries lost: %v", lostCount, dial.err)
			}
			expectTestFailureEcho(t, "the client", dial.conn, 100, time.Minute)
			env.expectResult("the client", testFailureServedResult(frontPortQuic, frontQuicResultConnect))
			// a retransmission timeout may send two Initials
			retries := dial.path.receivedOfKind(testFailurePacketRetry)
			if retries < lostCount+1 {
				t.Fatalf("%d Retries lost: the client was sent %d in all", lostCount, retries)
			}
			if counted := env.retries(); counted != float64(retries) {
				t.Fatalf("%d Retries lost: %v counted of the %d sent", lostCount, counted, retries)
			}
			if made := env.connectionsMade(); made != 1 {
				t.Fatalf("%d Retries lost: %d connections made, want one", lostCount, made)
			}
			env.expectHeld("the holders beside a validated client")
			dial.conn.CloseWithError(0, "")
			env.expectFreshDialConnects("192.0.2.11:40000")
		})
	}
}

// Each Initial of a source that never answers is answered with a Retry of its
// own, however many the source sends, and none of them keeps anything: no
// connection is made, the limit's count stays the holders', and the Retries
// are smaller than the Initials that ask for them.
func TestFrontQuicFailureUnansweredRetriesKeepNothing(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureRetryEnv(t, memoryRedis, time.Hour)
		env.connectionsMade()
		goroutinesBefore := testFailureGoroutineCount(t)
		dials := []*testFailureDial{}
		for i := range 4 {
			dials = append(dials, env.start(fmt.Sprintf("192.0.2.%d:40000", 10+i), testFailureClientConfig(), func(path *testFailurePath) {
				path.receivedSilent = true
			}))
			// apart, since quic-go drops an Initial past its queue of Retries
			time.Sleep(7 * time.Millisecond)
		}
		time.Sleep(time.Minute)
		for i, dial := range dials {
			dial.close()
			sentCount, receivedCount := dial.path.counts()
			retries := dial.path.receivedOfKind(testFailurePacketRetry)
			if retries == 0 || retries != receivedCount || sentCount < retries {
				t.Fatalf("source %d sent %d datagrams and was sent %d, of which %d Retries", i, sentCount, receivedCount, retries)
			}
			if 1200*sentCount < dial.path.receivedByteCount {
				t.Fatalf("source %d was sent %d bytes for %d Initials", i, dial.path.receivedByteCount, sentCount)
			}
		}
		if made := env.connectionsMade(); made != 0 {
			t.Fatalf("%d connections made for sources that answer nothing", made)
		}
		env.expectNoResult("the sources")
		env.expectHeld("the holders beside them")
		if goroutines := testFailureGoroutineCount(t); goroutines != goroutinesBefore {
			t.Fatalf("%d goroutines, %d before the sources", goroutines, goroutinesBefore)
		}
		env.expectFreshDialConnects("192.0.2.100:40000")
	})
}

// A Retry answered from another address, as by a client whose network changed
// between the two, is refused with INVALID_TOKEN, which fails the dial at
// once, and nothing is kept. The token names the address alone, so a NAT that
// only moved the port is answered from the same one and connects.
func TestFrontQuicFailureRetryAnsweredFromAnotherAddress(t *testing.T) {
	cases := []struct {
		what    string
		address string
		invalid bool
	}{
		{what: "another address", address: "203.0.113.10:40000", invalid: true},
		{what: "another port of the address", address: "192.0.2.10:40001"},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureRetryEnv(t, memoryRedis, time.Hour)
			env.connectionsMade()
			socket := env.network.client(t, "192.0.2.10:40000")
			startTime := time.Now()
			dial := env.startDial(socket, frontPortQuic, env.oneDatagramTlsConfig(testFrontConnectName, nil), testFailureClientConfig(), func(path *testFailurePath) {
				path.shapeSent = func(number int, payload []byte) []byte {
					// the client's answer to the Retry leaves after the move
					if number == 2 {
						socket.rebind(c.address)
					}
					return payload
				}
			})
			<-dial.done
			if c.invalid {
				var transportErr *quic.TransportError
				if !errors.As(dial.err, &transportErr) || !transportErr.Remote || transportErr.ErrorCode != quic.InvalidToken {
					t.Fatalf("%s: the dial ended with %v, want INVALID_TOKEN", c.what, dial.err)
				}
				if elapsed := time.Since(startTime); 2*time.Second < elapsed {
					t.Fatalf("%s: the dial failed after %s", c.what, elapsed)
				}
				if made := env.connectionsMade(); made != 0 {
					t.Fatalf("%s: %d connections made", c.what, made)
				}
				env.expectNoResult(c.what)
			} else {
				if dial.err != nil {
					t.Fatalf("%s: %v", c.what, dial.err)
				}
				env.expectResult(c.what, testFailureServedResult(frontPortQuic, frontQuicResultConnect))
				dial.conn.CloseWithError(0, "")
			}
			env.expectHeld("the holders after it")
			dial.close()
			env.expectFreshDialConnects("192.0.2.20:40000")
		})
	}
}

// A Retry answered once its token is too old, twice the handshake idle timeout,
// is refused with INVALID_TOKEN, nothing is kept, and a fresh dial connects.
func TestFrontQuicFailureRetryAnsweredTooLate(t *testing.T) {
	const handshakeTimeout = 40 * time.Second
	for _, late := range []bool{false, true} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureRetryEnv(t, memoryRedis, handshakeTimeout)
			env.connectionsMade()
			// the client answers again at each of its retransmission timeouts,
			// so the first that arrives comes some time after this
			answerTime := time.Now().Add(20 * time.Second)
			if late {
				answerTime = time.Now().Add(2*handshakeTimeout + time.Second)
			}
			startTime := time.Now()
			quicConfig := testFailureClientConfig()
			quicConfig.HandshakeIdleTimeout = time.Hour
			dial := env.start("192.0.2.10:40000", quicConfig, func(path *testFailurePath) {
				path.shapeSent = func(number int, payload []byte) []byte {
					if number == 1 || answerTime.Before(time.Now()) {
						return payload
					}
					return nil
				}
			})
			<-dial.done
			if elapsed := time.Since(startTime); late != (2*handshakeTimeout < elapsed) {
				t.Fatalf("late %t: the answer came after %s", late, elapsed)
			}
			if late {
				var transportErr *quic.TransportError
				if !errors.As(dial.err, &transportErr) || !transportErr.Remote || transportErr.ErrorCode != quic.InvalidToken {
					t.Fatalf("a late answer ended with %v, want INVALID_TOKEN", dial.err)
				}
				if made := env.connectionsMade(); made != 0 {
					t.Fatalf("a late answer made %d connections", made)
				}
			} else {
				if dial.err != nil {
					t.Fatalf("an answer just in time: %v", dial.err)
				}
				if made := env.connectionsMade(); made != 1 {
					t.Fatalf("an answer just in time made %d connections", made)
				}
				dial.conn.CloseWithError(0, "")
			}
			dial.close()
			// the holders were let go at their own timeout meanwhile
			fresh := env.start("192.0.2.20:40000", testFailureClientConfig(), nil)
			<-fresh.done
			if fresh.err != nil {
				t.Fatalf("a fresh dial: %v", fresh.err)
			}
			fresh.conn.CloseWithError(0, "")
		})
	}
}

// A Retry answered to a transport that didn't send it, as after a transport was
// replaced or a block restarted between the two, carries a token no one can
// read, since each transport makes its own key. The transport treats it as
// none, and the dial can't complete: below the limit the front answers it as a
// first Initial, with transport parameters that don't name the client's first
// connection id, which fails the dial at once; and at the limit it asks for
// another Retry, of which a client takes only one, until the client's own
// timeout. The next fresh dial connects.
func TestFrontQuicFailureRetryAnsweredToAnotherTransport(t *testing.T) {
	cases := []struct {
		what string
		// how long the new transport is at the limit too
		heldFor time.Duration
		// how the dial ends, by a transport parameter or by the client's own
		// timeout, and when
		timesOut bool
		within   time.Duration
	}{
		{what: "below the limit", within: time.Second},
		{what: "at the limit, then below it", heldFor: 5 * time.Second, within: 10 * time.Second},
		{what: "at the limit throughout", heldFor: time.Hour, timesOut: true, within: 31 * time.Second},
	}
	for _, c := range cases {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureRetryEnv(t, memoryRedis, time.Hour)
			answer := make(chan struct{})
			dial := env.start("192.0.2.10:40000", testFailureClientConfig(), func(path *testFailurePath) {
				path.shapeSent = func(number int, payload []byte) []byte {
					select {
					case <-answer:
						return payload
					default:
					}
					if number == 1 {
						return payload
					}
					return nil
				}
			})
			waitTestFailure(t, time.Second, "the Retry", func() bool {
				return dial.path.receivedOfKind(testFailurePacketRetry) == 1
			})
			env.replaceTransport()
			if 0 < c.heldFor {
				env.handler.quicHandshakeLimit.count.Add(testFailureRetryLimit)
				time.AfterFunc(c.heldFor, func() {
					env.handler.quicHandshakeLimit.count.Add(-testFailureRetryLimit)
				})
			}
			close(answer)
			startTime := time.Now()
			<-dial.done
			elapsed := time.Since(startTime)
			var transportErr *quic.TransportError
			var idleTimeoutErr *quic.IdleTimeoutError
			var handshakeTimeoutErr *quic.HandshakeTimeoutError
			if c.timesOut {
				if !errors.As(dial.err, &idleTimeoutErr) && !errors.As(dial.err, &handshakeTimeoutErr) {
					t.Fatalf("%s: the dial ended with %v, want its own timeout", c.what, dial.err)
				}
			} else if !errors.As(dial.err, &transportErr) || transportErr.Remote || transportErr.ErrorCode != quic.TransportParameterError {
				t.Fatalf("%s: the dial ended with %v, want the client's TRANSPORT_PARAMETER_ERROR", c.what, dial.err)
			}
			if c.within < elapsed {
				t.Fatalf("%s: the dial ended after %s, want within %s", c.what, elapsed, c.within)
			}
			dial.close()
			fresh := env.start("192.0.2.20:40000", testFailureClientConfig(), nil)
			<-fresh.done
			if fresh.err != nil {
				t.Fatalf("%s: a fresh dial: %v", c.what, fresh.err)
			}
			expectTestFailureEcho(t, c.what, fresh.conn, 100, time.Minute)
			fresh.conn.CloseWithError(0, "")
		})
	}
}

// A token of an earlier connection, which a client may keep and present on its
// next dial (RFC 9000 §8.1.3), validates its address: at the limit the client
// connects with no Retry. One a replaced transport issued is ignored: the
// client is asked for a Retry as if it had none, answers it, and connects.
func TestFrontQuicFailureStaleConnectionTokenIsIgnored(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		what := fmt.Sprintf("transport replaced %t", replaced)
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			env := newTestFailureRetryEnv(t, memoryRedis, time.Hour)
			tokenStore := quic.NewLRUTokenStore(1, 4)
			newConfig := func() *quic.Config {
				quicConfig := testFailureClientConfig()
				quicConfig.TokenStore = tokenStore
				return quicConfig
			}
			first := env.start("192.0.2.10:40000", newConfig(), nil)
			<-first.done
			if first.err != nil {
				t.Fatalf("%s: %v", what, first.err)
			}
			// the token comes with the confirmed handshake
			expectTestFailureEcho(t, what, first.conn, 100, time.Minute)
			first.conn.CloseWithError(0, "")
			first.close()
			if replaced {
				env.replaceTransport()
				env.handler.quicHandshakeLimit.count.Add(testFailureRetryLimit)
				defer env.handler.quicHandshakeLimit.count.Add(-testFailureRetryLimit)
			}
			second := env.startDial(env.network.client(t, "192.0.2.10:40001"), frontPortQuic, env.oneDatagramTlsConfig(testFrontConnectName, nil), newConfig(), nil)
			<-second.done
			if second.err != nil {
				t.Fatalf("%s: the second dial: %v", what, second.err)
			}
			wantRetries := 0
			if replaced {
				wantRetries = 1
			}
			if retries := second.path.receivedOfKind(testFailurePacketRetry); retries != wantRetries {
				t.Fatalf("%s: the second dial was sent %d Retries, want %d", what, retries, wantRetries)
			}
			second.conn.CloseWithError(0, "")
		})
	}
}
