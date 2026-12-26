package connect

// The front's api connections are counted once each by their key exchange
// (transport_key_exchange.go), through connect's own public sockets and the real
// nginx front.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The api connections counted for a transport, group, version and platform.
func testFrontKeyExchangeCount(transport string, group string, version string, platform string) float64 {
	return testutil.ToFloat64(server.Testing_KeyExchangeConnectionsCounter().WithLabelValues(
		server.KeyExchangeTargetApi, transport, group, version, platform))
}

// Default settings count, and only an api's first request of a connection does.
func TestFrontCountsApiConnectionsByKeyExchange(t *testing.T) {
	t.Setenv("WARP_VERSION", "0.0.0-test")
	if DefaultFrontServerSettings().Front.Tls.ApiConnectionObserver == nil {
		t.Fatal("the front's api connections are not counted by default")
	}
	// the api's blocks are on a closed port, so the front answers each request
	// itself, after it counted the connection
	env := newTestNginxFrontEnv(t, func(env *testFrontEnv) {
		env.settings.Front.Forward.ProxyConnectTimeout = 200 * time.Millisecond
	}, http.NotFoundHandler())
	address, ok := env.address(testFrontInterfaceA, frontFamilyIpv4)
	if !ok {
		t.Fatal("no address")
	}
	release := time.Now().UTC()
	appVersion := release.Format("2006.1.2") + "-1075"
	version := release.Format("2006.1")
	clientInfo := session.ClientInfo{Version: 1, DeviceType: "windows", AppVersion: appVersion}.Json()
	get := func(client *http.Client, path string, withClientInfo bool) {
		t.Helper()
		request, err := http.NewRequestWithContext(env.ctx, http.MethodGet, "https://"+testFrontApiName+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if withClientInfo {
			request.Header.Set(session.ClientInfoHeader, clientInfo)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		response.Body.Close()
	}
	httpsClient := func(group tls.CurveID, http2 bool) *http.Client {
		tlsConfig := env.clientTlsConfig(testFrontApiName, nil)
		tlsConfig.CurvePreferences = []tls.CurveID{group}
		transport := &http.Transport{
			TLSClientConfig:   tlsConfig,
			ForceAttemptHTTP2: http2,
			MaxConnsPerHost:   1,
			DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", env.bindAddress(address, frontPortHttps))
			},
		}
		if !http2 {
			transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: testFrontProgressTimeout}
	}
	type dial struct {
		what      string
		client    *http.Client
		transport string
		group     string
	}
	h3Client, _ := env.apiClient(address, frontPortQuic, nil)
	whodisClient, _ := env.apiClient(address, frontPortWhodis, nil)
	dials := []dial{
		{"h1", httpsClient(tls.X25519MLKEM768, false), server.KeyExchangeTransportH1, "X25519MLKEM768"},
		{"h1 on X25519", httpsClient(tls.X25519, false), server.KeyExchangeTransportH1, "X25519"},
		{"h1 on P-256", httpsClient(tls.CurveP256, false), server.KeyExchangeTransportH1, "other"},
		{"h2", httpsClient(tls.X25519MLKEM768, true), server.KeyExchangeTransportH1, "X25519MLKEM768"},
		{"h3", h3Client, server.KeyExchangeTransportH3, "X25519MLKEM768"},
		{"dns", whodisClient, server.KeyExchangeTransportDns, "X25519MLKEM768"},
	}
	for _, d := range dials {
		before := testFrontKeyExchangeCount(d.transport, d.group, version, "windows")
		for i := range 3 {
			get(d.client, fmt.Sprintf("/request-%d", i), true)
		}
		if counted := testFrontKeyExchangeCount(d.transport, d.group, version, "windows") - before; counted != 1 {
			t.Errorf("%s: three requests of one connection counted %v, want 1", d.what, counted)
		}
	}
	// a client that reports nothing
	before := testFrontKeyExchangeCount(server.KeyExchangeTransportH1, "X25519MLKEM768", "unknown", "unknown")
	get(httpsClient(tls.X25519MLKEM768, false), "/anonymous", false)
	if counted := testFrontKeyExchangeCount(server.KeyExchangeTransportH1, "X25519MLKEM768", "unknown", "unknown") - before; counted != 1 {
		t.Errorf("a client that reports nothing counted %v, want 1", counted)
	}
}
