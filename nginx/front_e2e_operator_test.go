package nginx

// The operator status token and the private status headers through the
// assembled front: real TLS, the route file from disk, and real upstreams.

import (
	"net/http"
	"testing"
)

// connect's private /status headers, but for X-UR-Front-Ready.
var e2ePrivateStatusHeaders = []string{
	"X-UR-Front-Sockets",
	"X-UR-Front-Generation",
	"X-UR-Front-Route-Revision",
	"X-UR-Front-Cert-Expiry",
	"X-UR-Connect-Listeners-Ready",
	"X-UR-Connect-UDP-Listeners",
}

// Makes every block answer as connect's private /status does.
func setE2ePrivateStatusHandlers(e2e *e2eFront) {
	for key, upstream := range e2e.upstreams {
		upstream.setHandler(func(w http.ResponseWriter, r *http.Request, request *e2eUpstreamRequest) {
			for _, name := range e2ePrivateStatusHeaders {
				w.Header().Set(name, "synthetic-private")
			}
			w.Header().Set("X-UR-Front-Ready", "1")
			w.Header().Set("X-Test-Block", key)
			w.Write([]byte(key))
		})
	}
}

// Through the assembled front, the prefix alone reaches no block on either
// socket, and an operator's answer keeps the block's readiness and none of
// the addresses, names and expiries beside it.
func TestFrontE2eHiddenConnectStatusIsAnOperatorsAndKeepsItsHeadersPrivate(t *testing.T) {
	e2e := newE2eFront(t, nil, func(routeTable *RouteTable) {
		routeTable.Lb.StatusTokenSha256 = []string{testLbStatusTokenSha256(testLbStatusToken)}
	})
	setE2ePrivateStatusHandlers(e2e)
	eth1 := e2e.iface(t, "eth1")
	httpsClient := e2e.newH1Client(t, eth1.httpsAddr, "test-lb.service.example")
	httpClient := e2e.newHttpClient(t, eth1.httpAddr)

	for _, path := range []string{"/hidden-example/by/service/connect/status", "/hidden-example/by/b/connect/beta/status"} {
		requestCounts := e2e.requestCounts()
		response, _ := e2eDo(t, httpsClient, newE2eRequest(t, "GET", "https://test-lb.service.example"+path, nil))
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s with the prefix alone: %d, want 404", path, response.StatusCode)
		}
		response, _ = e2eDo(t, httpClient, newE2eRequest(t, "GET", "http://test-lb.service.example"+path, nil))
		if response.StatusCode != http.StatusMovedPermanently {
			t.Errorf("%s on port 80 with the prefix alone: %d, want 301", path, response.StatusCode)
		}
		if requests := e2e.requestsSince(requestCounts); len(requests) != 0 {
			t.Errorf("%s with the prefix alone reached %v", path, e2eRequestServices(requests))
		}

		requestCounts = e2e.requestCounts()
		request := newE2eRequest(t, "GET", "https://test-lb.service.example"+path, nil)
		request.Header.Set(lbStatusTokenHeader, testLbStatusToken)
		response, _ = e2eDo(t, httpsClient, request)
		if response.StatusCode != http.StatusOK || response.Header.Get("X-Test-Block") == "" || response.Header.Get("X-UR-Front-Ready") != "1" {
			t.Errorf("%s for an operator: %d, block %q, ready %q; want the block's answer", path, response.StatusCode, response.Header.Get("X-Test-Block"), response.Header.Get("X-UR-Front-Ready"))
		}
		for _, name := range e2ePrivateStatusHeaders {
			if values := response.Header.Values(name); len(values) != 0 {
				t.Errorf("%s for an operator passed on %s", path, name)
			}
		}
		requests := e2e.requestsSince(requestCounts)
		if len(requests) != 1 || requests[0].requestUri != "/status" {
			t.Fatalf("%s for an operator reached %v, want one block's /status", path, e2eRequestServices(requests))
		}
		if values := requests[0].header.Values(lbStatusTokenHeader); len(values) != 0 {
			t.Errorf("%s: the block got the token", path)
		}
	}
}

// The private headers stay behind the front on every forwarded route, also
// with no token in the route file.
func TestFrontE2eForwardedResponsesNeverCarryThePrivateStatusHeaders(t *testing.T) {
	e2e := newE2eFront(t, nil, nil)
	setE2ePrivateStatusHandlers(e2e)
	eth1 := e2e.iface(t, "eth1")
	for _, c := range []struct {
		client *http.Client
		url    string
	}{
		{client: e2e.newH1Client(t, eth1.httpsAddr, "test-lb.service.example"), url: "https://test-lb.service.example/hidden-example/by/service/connect/status"},
		{client: e2e.newH1Client(t, eth1.httpsAddr, "test-lb.service.example"), url: "https://test-lb.service.example/hidden-example/by/b/connect/g1/status"},
		{client: e2e.newHttpClient(t, eth1.httpAddr), url: "http://test-lb.service.example/hidden-example/by/b/connect/g1/status"},
		{client: e2e.newH1Client(t, eth1.httpsAddr, "api.service.example"), url: "https://api.service.example/v1/x"},
	} {
		response, _ := e2eDo(t, c.client, newE2eRequest(t, "GET", c.url, nil))
		if response.StatusCode != http.StatusOK || response.Header.Get("X-Test-Block") == "" || response.Header.Get("X-UR-Front-Ready") != "1" {
			t.Fatalf("%s: %d, want a block's answer and readiness", c.url, response.StatusCode)
		}
		for _, name := range e2ePrivateStatusHeaders {
			if values := response.Header.Values(name); len(values) != 0 {
				t.Errorf("%s passed on %s", c.url, name)
			}
		}
	}
}
