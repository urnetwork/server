package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The OpenVPN profile routes through the router, with the network
// credential: each answer is sent with no-store, since one can hold a
// profile's keys, and a client that is not a hosted proxy is refused in the
// body. A body that is not JSON is a 400 and no credential a 401. A client
// token's 403 is TestRealClientTokenIsRefusedOnEveryNetworkRoute; what the
// calls do is the model's tests (network_client_proxy_openvpn_model_test.go).
func TestOpenVpnProfileRoutesServeTheNetworkCredential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		clientId, _ := self.mintClient(t, self.root(), nil)

		for _, path := range []string{"/network/proxy/openvpn-profile", "/network/proxy/openvpn-profile/revoke"} {
			for _, credential := range []string{self.root(), self.key()} {
				w := self.serve(http.MethodPost, path, credential, map[string]any{"client_id": clientId})
				if w.Code != http.StatusOK {
					t.Fatalf("%s: status = %d: %s", path, w.Code, w.Body.String())
				}
				if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "no-store" {
					t.Fatalf("%s: Cache-Control = %q", path, cacheControl)
				}
				var result struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatalf("%s: %s: %s", path, err, w.Body.String())
				}
				if result.Error == nil || result.Error.Message != "Not a proxy of this network." {
					t.Fatalf("%s: body = %s", path, w.Body.String())
				}
			}

			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"client_id":`))
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Authorization", self.root())
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: a body that is not JSON: status = %d: %s", path, w.Code, w.Body.String())
			}

			if w := self.serve(http.MethodPost, path, "", map[string]any{"client_id": clientId}); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: no credential: status = %d: %s", path, w.Code, w.Body.String())
			}
		}
	})
}
