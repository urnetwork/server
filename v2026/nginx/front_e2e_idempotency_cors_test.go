package nginx

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// A browser sends a POST that carries an idempotency key (server
// router/idempotency.go) only after its CORS preflight allows the key's
// header, and reads the replay marker and the retry delay only when the answer
// exposes them. The front answers a preflight itself, with the warp lb
// nginx's lists (warpctl/config.go), so on an edge whose ports the front
// serves a list without the key refuses every keyed browser request at its
// preflight, and the request never leaves the browser. Before this change
// neither list named the key's headers.
func TestFrontE2eCorsPreflightAllowsTheIdempotencyKey(t *testing.T) {
	e2e := newE2eFront(t, nil, nil)
	eth1 := e2e.iface(t, "eth1")
	client := e2e.newH1Client(t, eth1.httpsAddr, "api.service.example")

	preflight := newE2eRequest(t, "OPTIONS", "https://api.service.example/network/auth-client", nil)
	preflight.Header.Set("Origin", "https://app.service.example")
	preflight.Header.Set("Access-Control-Request-Method", "POST")
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-ur-idempotency-key")
	response, _ := e2eDo(t, client, preflight)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("the preflight = %d, want 204", response.StatusCode)
	}
	for _, c := range []struct {
		header   string
		required []string
	}{
		{header: "Access-Control-Allow-Headers", required: []string{"Idempotency-Key", "X-UR-Idempotency-Key"}},
		{header: "Access-Control-Expose-Headers", required: []string{"Idempotent-Replayed", "Retry-After"}},
	} {
		listed := strings.Split(response.Header.Get(c.header), ",")
		for _, required := range c.required {
			named := slices.ContainsFunc(listed, func(name string) bool {
				// header names in a CORS list compare without case
				return strings.EqualFold(strings.TrimSpace(name), required)
			})
			if !named {
				t.Errorf("the preflight's %s %q does not name %s", c.header, response.Header.Get(c.header), required)
			}
		}
	}
}
