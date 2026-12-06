package connect

// The cap on the QUIC connections one address holds, each class of them apart,
// as a client past it meets it: refused with 0x1001 once its handshake
// completes, and served again as soon as any of the address's connections ends,
// however it ends.

import (
	"fmt"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// A class of connection the cap counts, and what a client of it dials.
type testFailureCapClass struct {
	what       string
	serverName string
	nextProtos []string
	result     string
}

// The classes the cap counts.
func testFailureCapClasses() []testFailureCapClass {
	return []testFailureCapClass{
		{what: "connect", serverName: testFrontConnectName, result: frontQuicResultConnect},
		{what: "api", serverName: testFrontApiName, nextProtos: []string{http3.NextProtoH3}, result: frontQuicResultApi},
	}
}

// Dials a connection of a class from a port of a host, and fails unless the
// front counts it as it should: served, or refused as past the cap.
func (self *testFailureEnv) dialCapped(host string, port int, capClass testFailureCapClass, served bool) *testFailureDial {
	self.t.Helper()
	dial := self.startDial(
		self.network.client(self.t, fmt.Sprintf("%s:%d", host, port)),
		frontPortQuic,
		self.clientTlsConfig(capClass.serverName, capClass.nextProtos),
		testFailureKeepaliveConfig(),
		nil,
	)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("%s %s port %d: %v", capClass.what, host, port, dial.err)
	}
	if served {
		self.expectResult(capClass.what, testFailureServedResult(frontPortQuic, capClass.result))
		return dial
	}
	self.expectResult(capClass.what, testFailureServedResult(frontPortQuic, frontQuicResultRateLimited))
	expectTestFailureClose(self.t, capClass.what+" past the cap", dial.conn, frontQuicErrorCodeRateLimited, "too many connections")
	return dial
}

// An address at its cap of a class is refused past it, and each end of one of
// its connections, by its client's close, its client's silence, the server's
// close, or its transport's loss, frees exactly one slot. The other class of
// the address, and every other address, are served throughout.
func TestFrontQuicFailureCapFreesASlotOnEveryEnd(t *testing.T) {
	ends := []struct {
		what string
		// an api connection's server closes it only when it idles, drains or
		// closes, which other tests follow
		connectOnly bool
		end         func(dial *testFailureDial, served *quic.Conn)
		// how long the slot may take to free
		within time.Duration
	}{
		{
			what:   "its client's close",
			end:    func(dial *testFailureDial, _ *quic.Conn) { dial.conn.CloseWithError(0, "") },
			within: 10 * testFailureLatency,
		},
		{
			what:   "its client's silence",
			end:    func(dial *testFailureDial, _ *quic.Conn) { dial.path.setSilent(true) },
			within: 2 * time.Minute,
		},
		{
			what:        "the server's close",
			connectOnly: true,
			end:         func(_ *testFailureDial, served *quic.Conn) { served.CloseWithError(0x17, "ending") },
			within:      10 * testFailureLatency,
		},
	}
	const (
		host             = "192.0.2.10"
		otherHost        = "192.0.2.11"
		connectionsLimit = 4
	)
	capClasses := testFailureCapClasses()
	for class, capClass := range capClasses {
		otherClass := capClasses[(class+1)%len(capClasses)]
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			served := make(chan *quic.Conn, 256)
			env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{
				serveConnect: func(conn *quic.Conn, _ ResidentCarrier) bool {
					served <- conn
					testFailureEcho(conn)
					conn.CloseWithError(0, "")
					return true
				},
				mutate: func(frontEnv *testFrontEnv) {
					for _, routeInterface := range frontEnv.routeTable.Interfaces {
						routeInterface.RateLimit.NetConnections = connectionsLimit
					}
					// an api connection that says nothing stays through the test
					frontEnv.settings.Front.Http.KeepaliveTimeout = testFailureProgressTimeout
				},
			})
			port := 40000
			dial := func(served bool) *testFailureDial {
				port += 1
				return env.dialCapped(host, port, capClass, served)
			}
			dials := []*testFailureDial{}
			for range connectionsLimit {
				dials = append(dials, dial(true))
			}
			dial(false)

			// the address's other class, and the class at another address
			port += 1
			env.dialCapped(host, port, otherClass, true).conn.CloseWithError(0, "")
			env.dialCapped(otherHost, port, capClass, true).conn.CloseWithError(0, "")

			for _, end := range ends {
				isConnect := capClass.result == frontQuicResultConnect
				if end.connectOnly && !isConnect {
					continue
				}
				what := capClass.what + ": " + end.what
				ending := dials[0]
				dials = dials[1:]
				var servedConn *quic.Conn
				if isConnect {
					servedConn = nextTestFailure(t, served, what)
					for servedConn.RemoteAddr().String() != ending.socket.LocalAddr().String() {
						servedConn = nextTestFailure(t, served, what)
					}
				}
				end.end(ending, servedConn)
				waitTestFailure(t, end.within, what, func() bool {
					return env.slotsTaken(host) == connectionsLimit-1
				})
				dials = append(dials, dial(true))
				dial(false)
			}

			// the loss of the transport ends them all
			env.replaceQuicTransport()
			waitTestFailure(t, time.Minute, capClass.what+": the transport's loss", func() bool {
				return env.slotsTaken(host) == 0
			})
			for range connectionsLimit {
				dial(true)
			}
			dial(false)
		})
	}
}

// The cap is the route table's net_connections, for each class and each address
// by itself, IPv6 ones too: two addresses of one /64 have a whole cap each. So
// a client that holds a prefix isn't held to one address's share by this cap,
// only by the connect rate limit, which counts by /56, and only as connect.
func TestFrontQuicFailureCapCountsEachAddressAlone(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{serveConnect: testFailureServeEcho})
		capClasses := testFailureCapClasses()
		rows := []struct {
			host     string
			capClass testFailureCapClass
		}{
			{host: "192.0.2.10", capClass: capClasses[0]},
			{host: "192.0.2.10", capClass: capClasses[1]},
			{host: "[2001:db8:0:1::10]", capClass: capClasses[0]},
			{host: "[2001:db8:0:1::11]", capClass: capClasses[0]},
		}
		port := 40000
		for _, row := range rows {
			for range env.connectionCap() {
				port += 1
				env.dialCapped(row.host, port, row.capClass, true)
			}
			port += 1
			env.dialCapped(row.host, port, row.capClass, false)
		}
	})
}
