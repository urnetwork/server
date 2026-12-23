package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// TestDeviceRpcHandlerAuth covers the device rpc handler's auth boundary in
// isolation (no full proxy harness): a missing or malformed signed proxy id is
// rejected before any device work, and a well-formed token for a proxy that
// does not exist is refused as gone (401 with the proxy_gone code,
// proxy_gone.go). Both the `proxy` query parameter (the browser form) and the
// `Authorization: Bearer` header (the non-browser form) reach the same
// resolution.
func TestDeviceRpcHandlerAuth(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pdm := NewProxyDeviceManager(ctx, DefaultProxyDeviceManagerSettings())
		defer func() {
			_ = pdm.CloseAndWait(context.Background())
		}()

		handler := NewDeviceRpcHandler(pdm, DefaultProxySettings())
		ts := httptest.NewServer(router.NewRouter(ctx, []*router.Route{
			router.NewRoute("GET", "/device-rpc", handler.ServeHTTP),
		}))
		defer ts.Close()

		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

		// dial returns the http status the handler produced and the code of a
		// json refusal body (gorilla surfaces the response on a failed upgrade)
		dial := func(query string, header http.Header) (int, string) {
			u := wsBase + "/device-rpc"
			if query != "" {
				u += "?" + query
			}
			ws, resp, err := websocket.DefaultDialer.Dial(u, header)
			if err == nil {
				ws.Close()
			}
			if resp == nil {
				t.Fatalf("dial %q: no response (err=%v)", u, err)
			}
			var refusal struct {
				Code string `json:"code"`
			}
			if resp.Body != nil {
				_ = json.NewDecoder(resp.Body).Decode(&refusal)
				resp.Body.Close()
			}
			return resp.StatusCode, refusal.Code
		}

		bearer := func(token string) http.Header {
			h := http.Header{}
			h.Set("Authorization", "Bearer "+token)
			return h
		}

		// a well-formed, correctly-signed token whose proxy id has no config
		unknownSigned := model.SignProxyId(server.NewId())

		// missing signed proxy id -> bare 401 (before any device work)
		status, code := dial("", nil)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, code, "")
		// malformed query token -> bare 401
		status, code = dial("proxy=not-a-signed-id", nil)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, code, "")
		// malformed Authorization Bearer -> bare 401
		status, code = dial("", bearer("not-a-signed-id"))
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, code, "")
		// well-formed token, no such proxy (query form) -> 401 proxy_gone
		status, code = dial("proxy="+url.QueryEscape(unknownSigned), nil)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, code, proxyGoneCode)
		// well-formed token, no such proxy (Authorization Bearer form) -> 401
		// proxy_gone, proving the header path reaches device resolution
		status, code = dial("", bearer(unknownSigned))
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, code, proxyGoneCode)
	})
}
