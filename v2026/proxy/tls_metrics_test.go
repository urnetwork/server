package proxy

// urnetwork_proxy_tls_requests_total counts the requests of the proxy
// service's TLS listeners by the version their connection negotiated: the
// proxy api's through its assembled handler, the https proxy's at the dial it
// asks for. Before the change neither moved it.

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The counts of every listener and version label, to compare with later.
func proxyTlsRequestCounts() map[string]float64 {
	counts := map[string]float64{}
	for _, listener := range []string{proxyTlsListenerHttpsProxy, proxyTlsListenerApi} {
		for _, version := range []string{"tls1.2", "tls1.3", "other"} {
			counts[listener+" "+version] = testutil.ToFloat64(proxyTlsRequestsCounter.WithLabelValues(listener, version))
		}
	}
	return counts
}

// Checks that only want moved since beforeCounts, by one; nothing when want
// is empty.
func checkProxyTlsRequestCounts(t *testing.T, what string, beforeCounts map[string]float64, want string) {
	t.Helper()
	for key, afterCount := range proxyTlsRequestCounts() {
		wantDelta := 0.0
		if key == want {
			wantDelta = 1
		}
		if delta := afterCount - beforeCounts[key]; delta != wantDelta {
			t.Errorf("%s: %q moved by %v, want %v", what, key, delta, wantDelta)
		}
	}
}

// Each request of the proxy api is counted by its connection's version before
// the router, whichever route it names, a missing one included; a request
// without TLS is not counted.
func TestApiAssemblyCountsTlsRequestsByVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	transportTls := server.NewTransportTls(map[string]bool{}, &server.TransportTlsSettings{EnableSelfSign: true, DefaultHostName: "fixture.example"})
	assembly := &apiServer{ctx: ctx, cancel: cancel, proxyDeviceManager: &ProxyDeviceManager{}, transportTls: transportTls, settings: DefaultProxySettings()}
	handler, _, _ := assembly.httpConfiguration()
	cases := []struct {
		path string
		// nil for a request without TLS
		tlsState *tls.ConnectionState
		want     string
	}{
		{path: "/warmup", tlsState: &tls.ConnectionState{Version: tls.VersionTLS12}, want: "api tls1.2"},
		{path: "/missing", tlsState: &tls.ConnectionState{Version: tls.VersionTLS12}, want: "api tls1.2"},
		{path: "/warmup", tlsState: &tls.ConnectionState{Version: tls.VersionTLS13}, want: "api tls1.3"},
		{path: "/warmup", tlsState: &tls.ConnectionState{Version: tls.VersionTLS11}, want: "api other"},
		{path: "/warmup", tlsState: nil, want: ""},
	}
	for _, c := range cases {
		beforeCounts := proxyTlsRequestCounts()
		r := httptest.NewRequest(http.MethodPost, c.path, nil)
		r.RemoteAddr = "198.51.100.43:54003"
		r.TLS = c.tlsState
		handler.ServeHTTP(httptest.NewRecorder(), r)
		checkProxyTlsRequestCounts(t, "POST "+c.path, beforeCounts, c.want)
	}
}

// Each request of the https proxy that asks for a dial is counted by its
// connection's version, before it is authenticated, so a refused one is
// counted too; a request of the plain http proxy is not counted.
func TestHttpProxyDialCountsTlsRequestsByVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	transportTls := server.NewTransportTls(map[string]bool{}, &server.TransportTlsSettings{EnableSelfSign: true, DefaultHostName: "fixture.example"})
	httpServer := &httpServer{ctx: ctx, cancel: cancel, proxyDeviceManager: &ProxyDeviceManager{}, transportTls: transportTls, settings: DefaultProxySettings()}
	httpProxy := httpServer.newHttpProxy()
	cases := []struct {
		// nil for the plain http proxy
		tlsState *tls.ConnectionState
		want     string
	}{
		{tlsState: &tls.ConnectionState{Version: tls.VersionTLS12, ServerName: "proxy.example"}, want: "https_proxy tls1.2"},
		{tlsState: &tls.ConnectionState{Version: tls.VersionTLS13, ServerName: "proxy.example"}, want: "https_proxy tls1.3"},
		{tlsState: nil, want: ""},
	}
	for _, c := range cases {
		beforeCounts := proxyTlsRequestCounts()
		r := httptest.NewRequest(http.MethodConnect, "https://203.0.113.9:443", nil)
		r.RemoteAddr = "198.51.100.44:54004"
		r.TLS = c.tlsState
		// no proxy id in the server name or a header: refused unauthenticated
		conn, err := httpProxy.ConnectDialContextWithRequest(ctx, r, "tcp", "203.0.113.9:443")
		if err == nil {
			conn.Close()
			t.Errorf("an unauthenticated dial was allowed")
		}
		checkProxyTlsRequestCounts(t, "CONNECT", beforeCounts, c.want)
	}
}
