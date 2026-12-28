package nginx

// End-to-end tests of urnetwork_front_tls_requests_total: the front counts
// each request over TLS by the service it is for, by its path when the
// settings count that path on its own, and by the version its connection
// negotiated.

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// An HTTP/1.1 client as newH1Client, whose connections negotiate no version
// past maxVersion.
func (self *e2eFront) newH1ClientWithMaxTlsVersion(t *testing.T, addr string, sni string, maxVersion uint16) *http.Client {
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			dialer := &net.Dialer{}
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			config := self.clientTlsConfig(sni, []string{"http/1.1"})
			config.MaxVersion = maxVersion
			tlsConn := tls.Client(conn, config)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return tlsConn, nil
		},
		DisableCompression: true,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// A counted path is counted on its own, by the version its connection
// negotiated and the service it is for, whichever service that is; any other
// path is counted as other; h2 counts too. A request on TCP 80 is not counted.
// Before the change no request moved any of these series.
func TestFrontE2eCountsTlsRequestsByServicePathAndVersion(t *testing.T) {
	countedPath := "/pay/example-notification"
	settings := e2eFrontSettings(t)
	settings.Tls.VersionCountPaths = []string{countedPath}
	// every name takes TLS 1.2, as before TLS 1.3 only, so the TLS 1.2
	// clients' requests of any path are answered and counted
	settings.Tls.MinVersion = tls.VersionTLS12
	e2e := newE2eFront(t, settings, nil)
	eth1 := e2e.iface(t, "eth1")
	apiTls12Client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, "api.service.example", tls.VersionTLS12)
	apiTls13Client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, "api.service.example", tls.VersionTLS13)
	webTls12Client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, "web.service.example", tls.VersionTLS12)
	h2ClientConn, _ := e2e.newH2ClientConn(t, eth1.httpsAddr, "api.service.example")

	services := []string{"api", "web", routeHttpNoLabel}
	paths := []string{countedPath, frontTlsOtherPath, routeHttpNoLabel}
	countOf := func(service string, path string, version string) float64 {
		return testutil.ToFloat64(e2e.front.metrics.tlsRequests.WithLabelValues(service, path, version))
	}
	counts := func() map[string]float64 {
		counts := map[string]float64{}
		for _, service := range services {
			for _, path := range paths {
				for _, version := range frontTlsVersions {
					counts[service+" "+path+" "+version] = countOf(service, path, version)
				}
			}
		}
		return counts
	}

	cases := []struct {
		// nil for the h2 connection
		client *http.Client
		host   string
		target string
		// the series that moves, "" for none
		want string
	}{
		{client: apiTls12Client, host: "api.service.example", target: countedPath + "?case=1", want: "api " + countedPath + " tls1.2"},
		{client: apiTls13Client, host: "api.service.example", target: countedPath + "?case=2", want: "api " + countedPath + " tls1.3"},
		{client: apiTls12Client, host: "api.service.example", target: "/not-counted-example?case=3", want: "api other tls1.2"},
		{client: nil, host: "api.service.example", target: "/not-counted-example?case=4", want: "api other tls1.3"},
		{client: webTls12Client, host: "web.service.example", target: countedPath + "?case=5", want: "web " + countedPath + " tls1.2"},
	}
	for _, c := range cases {
		what := c.host + c.target
		beforeCounts := counts()
		request := newE2eRequest(t, "POST", "https://"+c.host+c.target, nil)
		var response *http.Response
		if c.client == nil {
			what = "h2 " + what
			response, _ = e2eRoundTripH2(t, h2ClientConn, request)
		} else {
			response, _ = e2eDo(t, c.client, request)
		}
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", what, response.StatusCode)
			continue
		}
		eth1.httpsServed.await(t, c.target)
		for key, afterCount := range counts() {
			want := 0.0
			if key == c.want {
				want = 1
			}
			if delta := afterCount - beforeCounts[key]; delta != want {
				t.Errorf("%s: the series %q moved by %v, want %v", what, key, delta, want)
			}
		}
	}

	// plain http on TCP 80 has no TLS: nothing moves
	beforeCounts := counts()
	target := countedPath + "?case=plain"
	request := newE2eRequest(t, "POST", "http://api.service.example"+target, nil)
	e2eDo(t, e2e.newHttpClient(t, eth1.httpAddr), request)
	eth1.httpServed.await(t, target)
	for key, afterCount := range counts() {
		if delta := afterCount - beforeCounts[key]; delta != 0 {
			t.Errorf("plain http: the series %q moved by %v, want 0", key, delta)
		}
	}
}

// The counted paths reach the label only when no hidden route prefix can:
// each must start with /, and none may start with the lb's or a service's
// hidden prefix. No error names the prefix.
func TestCheckTlsVersionCountPathsRefusesAHiddenPrefix(t *testing.T) {
	routeTable := &RouteTable{
		Lb: &RouteLb{
			Names:         []string{"test-lb.service.example"},
			RoutePrefixes: []string{"/hidden-lb-example"},
		},
		Services: []*RouteService{
			{Name: "api", RoutePrefixes: []string{""}},
			{Name: "web", RoutePrefixes: []string{"/hidden-web-example"}},
		},
	}
	cases := []struct {
		countPaths []string
		refused    bool
	}{
		{countPaths: nil, refused: false},
		{countPaths: []string{"/pay/example-notification", "/hidden-lb-examples"}, refused: false},
		{countPaths: []string{"pay/example-notification"}, refused: true},
		{countPaths: []string{""}, refused: true},
		{countPaths: []string{"/hidden-lb-example"}, refused: true},
		{countPaths: []string{"/hidden-lb-example/by/b/api/g1/status"}, refused: true},
		{countPaths: []string{"/pay/example-notification", "/hidden-web-example/notify"}, refused: true},
	}
	for _, c := range cases {
		err := checkTlsVersionCountPaths(c.countPaths, routeTable)
		if (err != nil) != c.refused {
			t.Errorf("%q: %v, want refused %v", c.countPaths, err, c.refused)
			continue
		}
		if err != nil {
			for _, hiddenPrefix := range []string{"hidden-lb-example", "hidden-web-example"} {
				if text := err.Error(); strings.Contains(text, hiddenPrefix) {
					t.Errorf("%q: the error %q names a hidden prefix", c.countPaths, text)
				}
			}
		}
	}
}

// A front whose counted paths include a hidden prefix is not built.
func TestNewFrontRefusesATlsVersionCountPathUnderAHiddenPrefix(t *testing.T) {
	settings := e2eFrontSettings(t)
	settings.Tls.VersionCountPaths = []string{"/hidden-example/by/b/api/g1/status"}
	raw, err := os.ReadFile(filepath.Join("testdata", "front_e2e_route.json"))
	if err != nil {
		t.Fatal(err)
	}
	routeTable, err := ParseRouteTable(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newFront(t.Context(), routeTable, "", &frontDependencies{
		names:             &matcherFrontNames{matcher: newNameMatcher(routeTable)},
		serviceForwarders: map[string]serviceForwarder{},
		metrics:           defaultFrontMetrics,
		accessLog:         &glogFrontAccessLog{},
	}, &e2eConnectHandler{}, e2eVersion, settings)
	if err == nil {
		t.Fatal("the front was built")
	}
	if strings.Contains(err.Error(), "hidden-example") {
		t.Errorf("the error %q names the hidden prefix", err)
	}
}
