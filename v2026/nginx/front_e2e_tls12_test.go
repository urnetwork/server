package nginx

// End-to-end tests of TLS 1.3 only with its exceptions: every api name keeps
// TLS 1.2 for now (TlsSettings.ApiTakesTls12), and once it doesn't, the
// carve-out (TlsSettings.Tls12Paths): the api's env name still takes TLS 1.2,
// and a connection of TLS 1.2 is answered only for the TLS 1.2 paths. Every
// other name refuses TLS 1.2 in the handshake.

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The requests the api's blocks have received for requestUri.
func (self *e2eFront) apiRequestCount(requestUri string) int {
	count := 0
	for key, upstream := range self.upstreams {
		if !strings.HasPrefix(key, "api/") {
			continue
		}
		for _, request := range upstream.recorded() {
			if request.requestUri == requestUri {
				count += 1
			}
		}
	}
	return count
}

// Over TLS 1.2 the api's env name forwards a TLS 1.2 path to the api and
// answers any other path 421 without forwarding it, whichever name the
// request's Host asks for; over TLS 1.3 the same name forwards every path;
// and the api's own name refuses a client of TLS 1.2 in the handshake. Before
// the change the env name refused TLS 1.2 as well.
func TestFrontE2eAnswersOnlyTls12PathsOverTls12(t *testing.T) {
	tls12Path := "/pay/example-notification"
	settings := e2eFrontSettings(t)
	settings.Tls.Tls12Paths = []string{tls12Path}
	e2e := newE2eFront(t, settings, nil)
	eth1 := e2e.iface(t, "eth1")
	envTls12Client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, "test-api.service.example", tls.VersionTLS12)
	envTls13Client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, "test-api.service.example", tls.VersionTLS13)

	cases := []struct {
		client *http.Client
		// the request's Host
		host    string
		target  string
		version uint16
		// 200 is the api's answer, forwarded
		statusCode int
	}{
		{client: envTls12Client, host: "test-api.service.example", target: tls12Path + "?case=1", version: tls.VersionTLS12, statusCode: http.StatusOK},
		{client: envTls12Client, host: "test-api.service.example", target: "/not-a-notification-example?case=2", version: tls.VersionTLS12, statusCode: http.StatusMisdirectedRequest},
		// the Host of a name that takes TLS 1.3 only, on the same connection
		{client: envTls12Client, host: "api.service.example", target: "/not-a-notification-example?case=3", version: tls.VersionTLS12, statusCode: http.StatusMisdirectedRequest},
		{client: envTls12Client, host: "api.service.example", target: tls12Path + "?case=4", version: tls.VersionTLS12, statusCode: http.StatusOK},
		{client: envTls13Client, host: "test-api.service.example", target: "/not-a-notification-example?case=5", version: tls.VersionTLS13, statusCode: http.StatusOK},
		{client: envTls13Client, host: "test-api.service.example", target: tls12Path + "?case=6", version: tls.VersionTLS13, statusCode: http.StatusOK},
	}
	for _, c := range cases {
		what := c.host + c.target
		request := newE2eRequest(t, "POST", "https://"+c.host+c.target, nil)
		response, _ := e2eDo(t, c.client, request)
		if response.TLS == nil || response.TLS.Version != c.version {
			t.Fatalf("%s: the connection is not of version %#x", what, c.version)
		}
		if response.StatusCode != c.statusCode {
			t.Errorf("%s: %d, want %d", what, response.StatusCode, c.statusCode)
		}
		eth1.httpsServed.await(t, c.target)
		wantCount := 0
		if c.statusCode == http.StatusOK {
			wantCount = 1
		}
		if count := e2e.apiRequestCount(c.target); count != wantCount {
			t.Errorf("%s: the api received it %d times, want %d", what, count, wantCount)
		}
	}

	// the api's own name, and every name but its env names, takes TLS 1.3
	// only
	for _, serverName := range []string{"api.service.example", "connect.service.example", "mcp.service.example"} {
		conn, err := e2e.dialTlsWithMaxVersion(t, eth1.httpsAddr, serverName, tls.VersionTLS12)
		if err == nil {
			conn.Close()
			t.Errorf("%s: a client of TLS 1.2 completed the handshake", serverName)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%s: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}

// Without TLS 1.2 paths, the default, the api's env name refuses a client of
// TLS 1.2 in the handshake as every other name does.
func TestFrontE2eTakesNoTls12WithoutTls12Paths(t *testing.T) {
	e2e := newE2eFront(t, nil, nil)
	eth1 := e2e.iface(t, "eth1")
	for _, serverName := range []string{"test-api.service.example", "test-api.other.example", "api.service.example"} {
		conn, err := e2e.dialTlsWithMaxVersion(t, eth1.httpsAddr, serverName, tls.VersionTLS12)
		if err == nil {
			conn.Close()
			t.Errorf("%s: a client of TLS 1.2 completed the handshake", serverName)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%s: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}

// Dials addr and runs a handshake that negotiates no version past
// maxVersion, offering http/1.1.
func (self *e2eFront) dialTlsWithMaxVersion(t *testing.T, addr string, sni string, maxVersion uint16) (*tls.Conn, error) {
	t.Helper()
	config := self.clientTlsConfig(sni, []string{"http/1.1"})
	config.MaxVersion = maxVersion
	request := newE2eRequest(t, "GET", "https://"+sni+"/", nil)
	dialer := &tls.Dialer{Config: config}
	conn, err := dialer.DialContext(request.Context(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	return conn.(*tls.Conn), nil
}

// With ApiTakesTls12, as connect's front runs for now, the api's own name and
// its env name serve every path over TLS 1.2, forwarded to the api with no
// 421, even with the carve-out's paths listed; connect's and mcp's names
// still refuse TLS 1.2 in the handshake. Before the change the api's names
// refused TLS 1.2.
func TestFrontE2eServesTheApiOverTls12ForNow(t *testing.T) {
	settings := e2eFrontSettings(t)
	settings.Tls.ApiTakesTls12 = true
	settings.Tls.Tls12Paths = []string{"/pay/example-notification"}
	e2e := newE2eFront(t, settings, nil)
	eth1 := e2e.iface(t, "eth1")

	for i, serverName := range []string{"api.service.example", "test-api.service.example"} {
		client := e2e.newH1ClientWithMaxTlsVersion(t, eth1.httpsAddr, serverName, tls.VersionTLS12)
		target := fmt.Sprintf("/not-a-notification-example?case=%d", i)
		response, _ := e2eDo(t, client, newE2eRequest(t, "POST", "https://"+serverName+target, nil))
		if response.TLS == nil || response.TLS.Version != tls.VersionTLS12 {
			t.Fatalf("%s: the connection is not of TLS 1.2", serverName)
		}
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s%s over TLS 1.2: %d, want 200", serverName, target, response.StatusCode)
		}
		eth1.httpsServed.await(t, target)
		if count := e2e.apiRequestCount(target); count != 1 {
			t.Errorf("%s%s: the api received it %d times, want 1", serverName, target, count)
		}
	}

	for _, serverName := range []string{"connect.service.example", "mcp.service.example", "test-lb.service.example"} {
		conn, err := e2e.dialTlsWithMaxVersion(t, eth1.httpsAddr, serverName, tls.VersionTLS12)
		if err == nil {
			conn.Close()
			t.Errorf("%s: a client of TLS 1.2 completed the handshake", serverName)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%s: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}
