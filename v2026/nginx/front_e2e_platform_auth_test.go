package nginx

// End-to-end tests of the platform's post-quantum proof on the assembled
// front (platform_auth.go): the proof hook is a stand-in that names the
// connection's TLS exporter, so each test checks the binding to the very
// connection the client holds, with no keys.

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/net/http2"
)

// The stand-in proof of a connection: its name class, the transport and its
// exporter, which the client computes from its own end.
func platformAuthE2eProof(nameClass NameClass, transport string, state *tls.ConnectionState) string {
	exporter, err := state.ExportKeyingMaterial("urnetwork-platform-auth-v1", nil, 32)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s/%s/%x", nameClass, transport, exporter)
}

// A front whose hooks prove with the stand-in and count their calls.
func newPlatformAuthE2eFront(t *testing.T) (*e2eFront, *atomic.Int32, *atomic.Int32) {
	settings := e2eFrontSettings(t)
	proves := &atomic.Int32{}
	reports := &atomic.Int32{}
	settings.Tls.PlatformAuthProof = func(r *http.Request, nameClass NameClass, transport string) string {
		proves.Add(1)
		return platformAuthE2eProof(nameClass, transport, r.TLS)
	}
	settings.Tls.PlatformAuthReport = func(r *http.Request) {
		if r.Header.Get(PlatformAuthReportHeader) != "" {
			reports.Add(1)
		}
	}
	return newE2eFront(t, settings, nil), proves, reports
}

// An h1 client of one connection at a time to addr with sni, and the client's
// end of its newest connection.
func newPlatformAuthE2eH1Client(t *testing.T, e2e *e2eFront, addr string, sni string) (*http.Client, func() *tls.Conn) {
	var stateLock sync.Mutex
	var newest *tls.Conn
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := e2e.dialTls(ctx, addr, sni, []string{"http/1.1"})
			if err == nil {
				stateLock.Lock()
				newest = conn
				stateLock.Unlock()
			}
			return conn, err
		},
		MaxConnsPerHost: 1,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}, func() *tls.Conn {
		stateLock.Lock()
		defer stateLock.Unlock()
		return newest
	}
}

func platformAuthE2eRequest(t *testing.T, host string, path string, ask bool) *http.Request {
	request := newE2eRequest(t, "GET", "https://"+host+path, nil)
	if ask {
		request.Header.Set(PlatformAuthRequestHeader, "v1")
	}
	return request
}

// The first api answer of each connection that asks carries the connection's
// proof, and no other answer does; GET /platform-auth answers with the same
// proof, signed once for the connection, and counts the report; a client that
// does not ask gets nothing and costs no signature.
func TestFrontE2ePlatformAuthProvesEachAskingConnectionOnce(t *testing.T) {
	e2e, proves, reports := newPlatformAuthE2eFront(t)
	eth1 := e2e.iface(t, "eth1")
	client, conn := newPlatformAuthE2eH1Client(t, e2e, eth1.httpsAddr, "api.service.example")

	response, _ := e2eDo(t, client, platformAuthE2eRequest(t, "api.service.example", "/no-ask", false))
	if response.Header.Get(PlatformAuthProofHeader) != "" || proves.Load() != 0 {
		t.Fatal("an answer to a request that did not ask carried a proof")
	}

	response, _ = e2eDo(t, client, platformAuthE2eRequest(t, "api.service.example", "/one", true))
	clientState := conn().ConnectionState()
	want := platformAuthE2eProof(NameClassApi, PlatformAuthTransportApi, &clientState)
	if got := response.Header.Get(PlatformAuthProofHeader); got != want {
		t.Fatalf("the first asking answer's proof = %q, want %q", got, want)
	}
	response, _ = e2eDo(t, client, platformAuthE2eRequest(t, "api.service.example", "/two", true))
	if response.Header.Get(PlatformAuthProofHeader) != "" {
		t.Fatal("a second answer of the connection carried the proof again")
	}

	request := platformAuthE2eRequest(t, "api.service.example", PlatformAuthPath, true)
	request.Header.Set(PlatformAuthReportHeader, "verified=1")
	response, _ = e2eDo(t, client, request)
	if response.StatusCode != http.StatusOK || response.Header.Get(PlatformAuthProofHeader) != want {
		t.Fatalf("GET %s = %d %q, want the connection's proof", PlatformAuthPath, response.StatusCode, response.Header.Get(PlatformAuthProofHeader))
	}
	if proves.Load() != 1 || reports.Load() != 1 {
		t.Fatalf("proves %d reports %d, want one signature for the connection and one report", proves.Load(), reports.Load())
	}
	// the front answered it: no block saw it
	for _, request := range e2e.serviceRequests("api") {
		if request.requestUri == PlatformAuthPath {
			t.Fatal("the api's block got the proof request")
		}
	}

	// a new connection gets its own proof
	other, otherConn := newPlatformAuthE2eH1Client(t, e2e, eth1.httpsAddr, "api.service.example")
	response, _ = e2eDo(t, other, platformAuthE2eRequest(t, "api.service.example", "/three", true))
	otherState := otherConn().ConnectionState()
	if got := response.Header.Get(PlatformAuthProofHeader); got != platformAuthE2eProof(NameClassApi, PlatformAuthTransportApi, &otherState) || got == want {
		t.Fatal("a new connection did not get its own proof")
	}
	if proves.Load() != 2 {
		t.Fatalf("proves %d", proves.Load())
	}
}

// Over h2 the connection's streams share one proof, on the first asking
// answer; a connect name answers GET /platform-auth for connect.
func TestFrontE2ePlatformAuthH2AndConnect(t *testing.T) {
	e2e, proves, _ := newPlatformAuthE2eFront(t)
	eth1 := e2e.iface(t, "eth1")
	ctx, cancel := context.WithTimeout(t.Context(), e2eWaitTimeout)
	defer cancel()
	tlsConn, err := e2e.dialTls(ctx, eth1.httpsAddr, "api.service.example", []string{"h2"})
	if err != nil {
		t.Fatal(err)
	}
	clientConn, err := (&http2.Transport{}).NewClientConn(tlsConn)
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	state := tlsConn.ConnectionState()
	want := platformAuthE2eProof(NameClassApi, PlatformAuthTransportApi, &state)
	for i, wantProof := range []string{want, ""} {
		response, err := clientConn.RoundTrip(platformAuthE2eRequest(t, "api.service.example", fmt.Sprintf("/h2-%d", i), true))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if got := response.Header.Get(PlatformAuthProofHeader); got != wantProof {
			t.Fatalf("stream %d proof %q, want %q", i, got, wantProof)
		}
	}
	if proves.Load() != 1 {
		t.Fatalf("proves %d", proves.Load())
	}

	client, conn := newPlatformAuthE2eH1Client(t, e2e, eth1.httpsAddr, "connect.service.example")
	response, _ := e2eDo(t, client, platformAuthE2eRequest(t, "connect.service.example", PlatformAuthPath, true))
	connectState := conn().ConnectionState()
	if response.StatusCode != http.StatusOK || response.Header.Get(PlatformAuthProofHeader) != platformAuthE2eProof(NameClassConnect, PlatformAuthTransportPlatformAuth, &connectState) {
		t.Fatalf("connect's proof answer = %d %q", response.StatusCode, response.Header.Get(PlatformAuthProofHeader))
	}
}

// A front without a signer answers GET /platform-auth with 503 and no proof,
// and its api answers carry none.
func TestFrontE2ePlatformAuthWithoutSignerProvesNothing(t *testing.T) {
	e2e := newE2eFront(t, nil, nil)
	eth1 := e2e.iface(t, "eth1")
	client, _ := newPlatformAuthE2eH1Client(t, e2e, eth1.httpsAddr, "api.service.example")
	response, _ := e2eDo(t, client, platformAuthE2eRequest(t, "api.service.example", PlatformAuthPath, true))
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get(PlatformAuthProofHeader) != "" {
		t.Fatalf("GET %s = %d", PlatformAuthPath, response.StatusCode)
	}
	response, _ = e2eDo(t, client, platformAuthE2eRequest(t, "api.service.example", "/ask", true))
	if response.Header.Get(PlatformAuthProofHeader) != "" {
		t.Fatal("an answer carried a proof")
	}
}
