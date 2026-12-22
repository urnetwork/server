package nginx

// The operator status token on the lb's hidden routes (route_http_operator.go).
// Every token here is synthetic.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	testLbStatusToken         = "synthetic-status-token-one-0123456789abcdef"
	testLbStatusOtherToken    = "synthetic-status-token-two-0123456789abcdef"
	testLbStatusUnlistedToken = "synthetic-status-token-xxx-0123456789abcdef"
	testLbPublicStatusBody    = `{"status":"ok","front":"lbalt"}` + "\n"
)

// A token's hash as the route file lists it.
func testLbStatusTokenSha256(token string) string {
	tokenHash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(tokenHash[:])
}

// The shared fixture's table with two operator tokens listed, as while one
// replaces the other.
func loadTestOperatorRouteTable(t *testing.T) *RouteTable {
	t.Helper()
	routeTable := loadTestRouteTable(t)
	routeTable.Lb.StatusTokenSha256 = []string{
		testLbStatusTokenSha256(testLbStatusToken),
		testLbStatusTokenSha256(testLbStatusOtherToken),
	}
	return routeTable
}

// The number of requests a front passed on, to a block or to connect.
func testForwardCount(testFront *testFront) int {
	count := len(testFront.connectHandler.recordedRequests())
	for _, forwarder := range testFront.forwarders {
		count += len(forwarder.recordedForwards())
	}
	return count
}

// The root cause: the hidden prefix was the only thing between anyone and
// every service's private status, and through the prefix routes the service
// itself. With tokens in the route file, each kind of `/by/` route, for every
// method and on both sockets, answers a request that knows the prefix but
// carries no listed token exactly as it answers a path that doesn't exist,
// and passes nothing on.
func TestRouteHttpHiddenLbRoutesNeedMoreThanThePrefix(t *testing.T) {
	testFront := newTestFront(t, loadTestOperatorRouteTable(t), testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")
	http80 := testFront.front.HttpHandler("eth1")

	const unknownTarget = "/hidden-example/by/no-such-route"
	targets := []string{
		"/hidden-example/by/service/connect/status",
		"/hidden-example/by/service/api/status",
		"/hidden-example/by/service/api/v1/x?y=1",
		"/hidden-example/by/service/api/connect/control",
		"/hidden-example/by/b/connect/beta/status",
		"/hidden-example/by/b/api/g1/status",
		"/hidden-example/by/b/api/g1/v1/x",
		"/hidden-example//by/./b/api/g1/status",
		"/hidden-example/%62y/b/api/g1/status",
	}
	for _, service := range testFront.routeTable.Services {
		for _, routeRequestBody := range service.RouteRequestBodies {
			targets = append(targets, "/hidden-example/by/service/"+service.Name+routeRequestBody.Path)
		}
	}
	credentials := []struct {
		name   string
		tokens []string
	}{
		{name: "no token", tokens: nil},
		{name: "an empty token", tokens: []string{""}},
		{name: "an unlisted token", tokens: []string{testLbStatusUnlistedToken}},
		{name: "a listed token's hash", tokens: []string{testLbStatusTokenSha256(testLbStatusToken)}},
		{name: "a listed token and more", tokens: []string{testLbStatusToken + "x"}},
		{name: "two tokens", tokens: []string{testLbStatusToken, testLbStatusOtherToken}},
	}
	// each request from an address of its own, so no limit answers for a route
	sendCount := 0
	send := func(handler http.Handler, overTls bool, method string, target string, tokens []string) (int, string, string) {
		sendCount += 1
		addr := fmt.Sprintf("198.18.%d.%d:1000", sendCount/250, 1+sendCount%250)
		r := newTestRequestFrom(addr, method, "test-lb.service.example", target, overTls)
		for _, token := range tokens {
			r.Header.Add(lbStatusTokenHeader, token)
		}
		response := serveTestRequest(handler, r)
		return response.Code, response.Header().Get("Content-Type"), response.Body.String()
	}
	for _, credential := range credentials {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodOptions} {
			wantCode, wantContentType, wantBody := send(https, true, method, unknownTarget, credential.tokens)
			if wantCode != http.StatusNotFound && wantCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s of an unknown path = %d, want a refusal to compare with", method, wantCode)
			}
			for _, target := range targets {
				code, contentType, body := send(https, true, method, target, credential.tokens)
				if code != wantCode || contentType != wantContentType || body != wantBody {
					t.Errorf("%s %s with %s = %d %q %q, want an unknown path's %d %q %q", method, target, credential.name, code, contentType, body, wantCode, wantContentType, wantBody)
				}
				if code, _, _ := send(http80, false, method, target, credential.tokens); code != http.StatusMovedPermanently {
					t.Errorf("port 80: %s %s with %s = %d, want an unknown path's 301", method, target, credential.name, code)
				}
			}
		}
	}
	if count := testForwardCount(testFront); count != 0 {
		t.Fatalf("%d requests without an operator's token were passed on", count)
	}
}

// With either listed token, over TLS, the hidden routes reach their block as
// before, and the token stops at the front.
func TestRouteHttpHiddenLbRoutesTakeEitherListedToken(t *testing.T) {
	testFront := newTestFront(t, loadTestOperatorRouteTable(t), testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")
	for _, token := range []string{testLbStatusToken, testLbStatusOtherToken} {
		for _, c := range []struct {
			target    string
			service   string
			blockName string
			path      string
		}{
			{target: "/hidden-example/by/service/api/status", service: "api", path: "/status"},
			{target: "/hidden-example/by/service/connect/status", service: "connect", path: "/status"},
			{target: "/hidden-example/by/b/connect/beta/status", service: "connect", blockName: "beta", path: "/status"},
			{target: "/hidden-example/by/b/api/g1/v1/x?y=1", service: "api", blockName: "g1", path: "/v1/x?y=1"},
		} {
			forwarder := testFront.forwarders[c.service]
			before := len(forwarder.recordedForwards())
			r := newTestRequest(http.MethodGet, "test-lb.service.example", c.target, true)
			r.Header.Set(lbStatusTokenHeader, token)
			if response := serveTestRequest(https, r); response.Code != http.StatusOK {
				t.Fatalf("%s = %d, want 200", c.target, response.Code)
			}
			forwards := forwarder.recordedForwards()[before:]
			if len(forwards) != 1 || forwards[0].options.blockName != c.blockName || forwards[0].options.upstreamPath != c.path {
				t.Fatalf("%s: %d forwards, want one to %s/%s%s", c.target, len(forwards), c.service, c.blockName, c.path)
			}
			if values := forwards[0].header.Values(lbStatusTokenHeader); len(values) != 0 {
				t.Errorf("%s: the token was passed on to %s", c.target, c.service)
			}
		}
	}
}

// A token on TCP 80 has already been shown to the network, so it opens
// nothing there: the block status routes are the https redirect of any other
// path, and the lb status is the public one.
func TestRouteHttpPort80TakesNoOperatorToken(t *testing.T) {
	testFront := newTestFront(t, loadTestOperatorRouteTable(t), testFrontSettings())
	http80 := testFront.front.HttpHandler("eth1")
	r := newTestRequest(http.MethodGet, "test-lb.service.example", "/hidden-example/by/b/api/g1/status", false)
	r.Header.Set(lbStatusTokenHeader, testLbStatusToken)
	if response := serveTestRequest(http80, r); response.Code != http.StatusMovedPermanently {
		t.Errorf("a block status on port 80 = %d, want 301", response.Code)
	}
	r = newTestRequest(http.MethodGet, "test-lb.service.example", "/hidden-example/status", false)
	r.Header.Set(lbStatusTokenHeader, testLbStatusToken)
	if response := serveTestRequest(http80, r); response.Code != http.StatusOK || response.Body.String() != testLbPublicStatusBody {
		t.Errorf("the lb status on port 80 = %d %q, want the public status", response.Code, response.Body.String())
	}
	if count := testForwardCount(testFront); count != 0 {
		t.Errorf("%d requests were passed on", count)
	}
}

// Route53's health check sends no header and must keep its 200 on both
// sockets; what it gets no longer has the version. An operator still reads it
// over TLS. The public body keeps `front`, by which warpctl's lb version
// samples leave the front out, old builds included.
func TestRouteHttpLbStatusTellsOnlyAnOperatorTheVersion(t *testing.T) {
	testFront := newTestFront(t, loadTestOperatorRouteTable(t), testFrontSettings())
	for _, c := range []struct {
		name    string
		handler http.Handler
		overTls bool
		token   string
		want    string
	}{
		{name: "a health check, port 80", handler: testFront.front.HttpHandler("eth1"), overTls: false, want: testLbPublicStatusBody},
		{name: "anyone, port 443", handler: testFront.front.HttpsHandler("eth1"), overTls: true, want: testLbPublicStatusBody},
		{name: "an unlisted token", handler: testFront.front.HttpsHandler("eth1"), overTls: true, token: testLbStatusUnlistedToken, want: testLbPublicStatusBody},
		{name: "an operator", handler: testFront.front.HttpsHandler("eth1"), overTls: true, token: testLbStatusToken, want: testLbStatusBody},
	} {
		r := newTestRequest(http.MethodGet, "test-lb.service.example", "/hidden-example/status", c.overTls)
		if c.token != "" {
			r.Header.Set(lbStatusTokenHeader, c.token)
		}
		response := serveTestRequest(c.handler, r)
		if response.Code != http.StatusOK || response.Body.String() != c.want {
			t.Errorf("%s: %d %q, want 200 %q", c.name, response.Code, response.Body.String(), c.want)
		}
		if values := response.Header().Values("Content-Type"); !slices.Equal(values, []string{"application/json"}) {
			t.Errorf("%s: Content-Type %q, want application/json", c.name, values)
		}
	}
}

// The limits' exemption of the block and service status paths is an
// operator's: a request without a token is charged as any unknown path. The
// lb status stays exempt for everyone, since a health check must never be a
// 429.
func TestRouteHttpHiddenStatusPathsAreLimitedWithoutAToken(t *testing.T) {
	routeTable := loadTestOperatorRouteTable(t)
	setTestRateLimit(t, routeTable, "eth1", 1, 0, 1)
	testFront := newTestFront(t, routeTable, testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")
	send := func(addr string, target string, token string) int {
		r := newTestRequestFrom(addr, http.MethodGet, "test-lb.service.example", target, true)
		if token != "" {
			r.Header.Set(lbStatusTokenHeader, token)
		}
		return serveTestRequest(https, r).Code
	}
	for _, c := range []struct {
		addr   string
		target string
	}{
		{addr: "198.51.100.31:1000", target: "/hidden-example/by/service/api/status"},
		{addr: "198.51.100.32:1000", target: "/hidden-example/by/b/api/g1/status"},
	} {
		if code := send(c.addr, c.target, testLbStatusUnlistedToken); code != http.StatusNotFound {
			t.Fatalf("%s without a listed token = %d, want 404", c.target, code)
		}
		if code := send(c.addr, c.target, testLbStatusUnlistedToken); code != http.StatusTooManyRequests {
			t.Errorf("%s again = %d, want 429", c.target, code)
		}
	}
	for i := range 5 {
		if code := send("198.51.100.33:1000", "/hidden-example/by/b/api/g1/status", testLbStatusToken); code != http.StatusOK {
			t.Fatalf("operator request %d = %d, want 200: exempt", i, code)
		}
		if code := send("198.51.100.34:1000", "/hidden-example/status", ""); code != http.StatusOK {
			t.Fatalf("health check %d = %d, want 200: exempt", i, code)
		}
	}
}

// The state between a deploy of this code and the first token: a route file
// without tokens keeps every hidden route, its limit exemption and the status
// body as they were, so the health checks, warpctl of any version and the
// monitor see no change. A sender that already sends its token shows it to no
// service, on an lb name, a service's name or connect's own.
func TestRouteHttpWithoutTokensTheHiddenRoutesStayAsTheyWere(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	testFront := newTestFront(t, routeTable, testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")
	http80 := testFront.front.HttpHandler("eth1")
	for _, c := range []struct {
		handler http.Handler
		overTls bool
		host    string
		target  string
		body    string
	}{
		{handler: https, overTls: true, host: "test-lb.service.example", target: "/hidden-example/by/b/api/g1/status", body: "forwarded"},
		{handler: https, overTls: true, host: "test-lb.service.example", target: "/hidden-example/by/b/api/g1/v1/x", body: "forwarded"},
		{handler: https, overTls: true, host: "test-lb.service.example", target: "/hidden-example/by/service/connect/status", body: "forwarded"},
		{handler: https, overTls: true, host: "test-lb.service.example", target: "/hidden-example/status", body: testLbStatusBody},
		{handler: http80, overTls: false, host: "test-lb.service.example", target: "/hidden-example/by/b/api/g1/status", body: "forwarded"},
		{handler: http80, overTls: false, host: "test-lb.service.example", target: "/hidden-example/status", body: testLbStatusBody},
		{handler: https, overTls: true, host: "api.service.example", target: "/hello", body: "forwarded"},
		{handler: https, overTls: true, host: "connect.service.example", target: "/", body: "connect"},
	} {
		for _, token := range []string{"", testLbStatusToken} {
			r := newTestRequest(http.MethodGet, c.host, c.target, c.overTls)
			if token != "" {
				r.Header.Set(lbStatusTokenHeader, token)
			}
			if response := serveTestRequest(c.handler, r); response.Code != http.StatusOK || response.Body.String() != c.body {
				t.Errorf("%s%s (token %t) = %d %q, want 200 %q", c.host, c.target, token != "", response.Code, response.Body.String(), c.body)
			}
		}
	}
	for service, forwarder := range testFront.forwarders {
		for _, forward := range forwarder.recordedForwards() {
			if len(forward.header.Values(lbStatusTokenHeader)) != 0 {
				t.Errorf("%s got a status token", service)
			}
		}
	}
	for _, request := range testFront.connectHandler.recordedRequests() {
		if len(request.header.Values(lbStatusTokenHeader)) != 0 {
			t.Errorf("connect got a status token")
		}
	}

	limitedTable := loadTestRouteTable(t)
	setTestRateLimit(t, limitedTable, "eth1", 1, 0, 1)
	limitedFront := newTestFront(t, limitedTable, testFrontSettings())
	for i := range 5 {
		r := newTestRequestFrom("198.51.100.35:1000", http.MethodGet, "test-lb.service.example", "/hidden-example/by/b/api/g1/status", true)
		if response := serveTestRequest(limitedFront.front.HttpsHandler("eth1"), r); response.Code != http.StatusOK {
			t.Fatalf("a deploy's status poll %d = %d, want 200: exempt", i, response.Code)
		}
	}
}

// status_token_sha256 is optional, encodes after route_prefixes as warpctl
// writes it, and each entry is one lowercase sha256, listed once. A refusal
// names the entry and never its value.
func TestParseRouteTableReadsTheOptionalStatusTokenHashes(t *testing.T) {
	first := testLbStatusTokenSha256(testLbStatusToken)
	second := testLbStatusTokenSha256(testLbStatusOtherToken)

	routeTable, err := ParseRouteTable(routeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(routeTable.Lb.StatusTokenSha256) != 0 {
		t.Fatal("the fixture lists status tokens")
	}

	tree := routeFixtureTree(t)
	routeTreeValue(t, tree, "lb").(map[string]any)["status_token_sha256"] = []any{first, second}
	routeTable, err = ParseRouteTable(encodeRouteTree(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(routeTable.Lb.StatusTokenSha256, []string{first, second}) {
		t.Fatalf("status_token_sha256 = %v", routeTable.Lb.StatusTokenSha256)
	}
	encoded, err := json.MarshalIndent(routeTable.Lb, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if prefixes, tokens := strings.Index(string(encoded), `"route_prefixes"`), strings.Index(string(encoded), `"status_token_sha256"`); tokens <= prefixes {
		t.Errorf("status_token_sha256 encodes out of order")
	}

	for _, c := range []struct {
		value     any
		fieldPath string
	}{
		{value: nil, fieldPath: "lb.status_token_sha256"},
		{value: "x", fieldPath: "lb.status_token_sha256"},
		{value: []any{nil}, fieldPath: "lb.status_token_sha256[0]"},
		{value: []any{""}, fieldPath: "lb.status_token_sha256[0]"},
		{value: []any{first, testLbStatusToken}, fieldPath: "lb.status_token_sha256[1]"},
		{value: []any{first, strings.ToUpper(second)}, fieldPath: "lb.status_token_sha256[1]"},
		{value: []any{first, second + "00"}, fieldPath: "lb.status_token_sha256[1]"},
		{value: []any{first, first}, fieldPath: "lb.status_token_sha256[1]"},
	} {
		tree := routeFixtureTree(t)
		routeTreeValue(t, tree, "lb").(map[string]any)["status_token_sha256"] = c.value
		_, err := ParseRouteTable(encodeRouteTree(t, tree))
		fieldError := routeFieldErrorOf(err)
		if fieldError == nil || fieldError.fieldPath != c.fieldPath {
			t.Errorf("err = %v, want %s refused", err, c.fieldPath)
			continue
		}
		for _, secret := range []string{testLbStatusToken, first, second} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal of %s carries a token or its hash", c.fieldPath)
			}
		}
	}
}
