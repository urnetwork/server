package nginx

// Each client connection of the api is observed once, over real sockets of every
// kind (api_connection.go).

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"

	"github.com/urnetwork/server/v2026"
)

// What the observer was given.
type testApiObservation struct {
	method     string
	path       string
	transport  string
	clientAddr netip.Addr
	group      tls.CurveID
	complete   bool
}

// Records every observation. Safe for concurrent use.
type testApiObservations struct {
	stateLock    sync.Mutex
	observations []testApiObservation
}

func (self *testApiObservations) observe(r *http.Request, transport string, clientAddr netip.Addr) {
	observation := testApiObservation{
		method:     r.Method,
		path:       r.URL.Path,
		transport:  transport,
		clientAddr: clientAddr,
	}
	if r.TLS != nil {
		observation.group = r.TLS.CurveID
		observation.complete = r.TLS.HandshakeComplete
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.observations = append(self.observations, observation)
}

// The observations since the last take.
func (self *testApiObservations) take() []testApiObservation {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	observations := self.observations
	self.observations = nil
	return observations
}

// Over h1, h2 and h3, a connection is observed at its first request of the api
// that is not a browser's preflight, with its tls state, and never again; another
// connection is observed as well. connect's names and a forwarded service's are
// not the api's.
func TestFrontE2eObservesEachApiConnectionOnce(t *testing.T) {
	observations := &testApiObservations{}
	settings := e2eFrontSettings(t)
	settings.Tls.ApiConnectionObserver = observations.observe
	e2e := newE2eFront(t, settings, nil)
	eth1 := e2e.iface(t, "eth1")
	loopback := netip.MustParseAddr("127.0.0.1")
	const apiUrl = "https://api.service.example"
	check := func(what string, want ...testApiObservation) {
		t.Helper()
		got := observations.take()
		if !slices.Equal(got, want) {
			t.Errorf("%s: observed %+v, want %+v", what, got, want)
		}
	}
	first := func(path string, transport string, group tls.CurveID) testApiObservation {
		return testApiObservation{method: "GET", path: path, transport: transport, clientAddr: loopback, group: group, complete: true}
	}

	for i := range 2 {
		client := e2e.newH1Client(t, eth1.httpsAddr, "api.service.example")
		client.Transport.(*http.Transport).MaxConnsPerHost = 1
		e2eDo(t, client, newE2eRequest(t, "OPTIONS", apiUrl+"/preflight", nil))
		check(fmt.Sprintf("h1 connection %d's preflight", i))
		e2eDo(t, client, newE2eRequest(t, "GET", apiUrl+"/one", nil))
		check(fmt.Sprintf("h1 connection %d's first request", i), first("/one", server.KeyExchangeTransportH1, tls.X25519MLKEM768))
		e2eDo(t, client, newE2eRequest(t, "GET", apiUrl+"/two", nil))
		check(fmt.Sprintf("h1 connection %d's second request", i))
	}

	clientConn, _ := e2e.newH2ClientConn(t, eth1.httpsAddr, "api.service.example")
	e2eRoundTripH2(t, clientConn, newE2eRequest(t, "OPTIONS", apiUrl+"/preflight", nil))
	check("the h2 preflight")
	e2eRoundTripH2(t, clientConn, newE2eRequest(t, "GET", apiUrl+"/one", nil))
	check("the h2 connection's first stream", first("/one", server.KeyExchangeTransportH1, tls.X25519MLKEM768))
	e2eRoundTripH2(t, clientConn, newE2eRequest(t, "GET", apiUrl+"/two", nil))
	check("the h2 connection's second stream")
	// streams that start together are one connection
	clientConn, _ = e2e.newH2ClientConn(t, eth1.httpsAddr, "api.service.example")
	var streams sync.WaitGroup
	for range 8 {
		request := newE2eRequest(t, "GET", apiUrl+"/together", nil)
		streams.Go(func() {
			response, err := clientConn.RoundTrip(request)
			if err != nil {
				t.Errorf("h2 stream: %v", err)
				return
			}
			response.Body.Close()
		})
	}
	streams.Wait()
	check("an h2 connection's streams together", first("/together", server.KeyExchangeTransportH1, tls.X25519MLKEM768))

	// a plain group is what the observer sees, not what the server prefers
	plainTransport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network string, address string) (conn net.Conn, err error) {
			config := e2e.clientTlsConfig("api.service.example", []string{"http/1.1"})
			config.CurvePreferences = []tls.CurveID{tls.X25519}
			return (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", eth1.httpsAddr)
		},
	}
	t.Cleanup(plainTransport.CloseIdleConnections)
	e2eDo(t, &http.Client{Transport: plainTransport}, newE2eRequest(t, "GET", apiUrl+"/plain", nil))
	check("a connection on X25519", first("/plain", server.KeyExchangeTransportH1, tls.X25519))

	// other services
	e2eDo(t, e2e.newH1Client(t, eth1.httpsAddr, "connect.service.example"), newE2eRequest(t, "GET", "https://connect.service.example/", nil))
	e2eDo(t, e2e.newH1Client(t, eth1.httpsAddr, "web.service.example"), newE2eRequest(t, "GET", "https://web.service.example/", nil))
	// the plain http port redirects, and its connections are no tls
	e2eDo(t, e2e.newHttpClient(t, eth1.httpAddr), newE2eRequest(t, "GET", "http://api.service.example/", nil))
	check("other services and ports")

	// h3, its connections marked by connect
	for _, transport := range []string{server.KeyExchangeTransportH3, server.KeyExchangeTransportDns} {
		client := newE2eH3ApiClientWithServer(t, e2e, func(h3Server *http3.Server) {
			h3Server.ConnContext = func(ctx context.Context, conn *quic.Conn) context.Context {
				return WithObservedConnection(ctx, transport)
			}
		})
		e2eDo(t, client, newE2eRequest(t, "GET", apiUrl+"/one", nil))
		check(transport+"'s first request", first("/one", transport, tls.X25519MLKEM768))
		e2eDo(t, client, newE2eRequest(t, "GET", apiUrl+"/two", nil))
		check(transport + "'s second request")
	}
	// a connection nothing marked is not observed
	e2eDo(t, newE2eH3ApiClient(t, e2e), newE2eRequest(t, "GET", apiUrl+"/unmarked", nil))
	check("an unmarked connection")
}

// Without an observer nothing is observed, and the requests are served.
func TestFrontE2eServesTheApiWithoutAnObserver(t *testing.T) {
	e2e := newE2eFront(t, nil, nil)
	eth1 := e2e.iface(t, "eth1")
	response, _ := e2eDo(t, e2e.newH1Client(t, eth1.httpsAddr, "api.service.example"), newE2eRequest(t, "GET", "https://api.service.example/one", nil))
	if response.StatusCode != http.StatusOK {
		t.Errorf("status %d", response.StatusCode)
	}
}
