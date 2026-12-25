package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The answers that may hold a proxy's credentials say that nothing on their way
// keeps a copy, refused ones too.
func TestProxyCredentialAnswersAreNotCached(t *testing.T) {
	for name, c := range map[string]struct {
		method  string
		handler http.HandlerFunc
	}{
		"auth-client": {method: http.MethodPost, handler: AuthNetworkClient},
		"proxies":     {method: http.MethodGet, handler: NetworkProxies},
		"wg-config":   {method: http.MethodPost, handler: NetworkProxyWgConfig},
	} {
		w := httptest.NewRecorder()
		c.handler(w, httptest.NewRequest(c.method, "/", strings.NewReader("{}")))
		if got := w.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
			t.Errorf("%s: status %d, Cache-Control %q, want no-store", name, w.Code, got)
		}
		if w.Code == http.StatusOK {
			t.Errorf("%s: answered without a credential", name)
		}
	}
}
