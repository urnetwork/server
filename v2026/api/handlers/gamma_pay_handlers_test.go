package handlers

// The gamma services document's cross origin answer: any web app reads it,
// with exactly one Access-Control-Allow-Origin. Only the response headers are
// read; the document itself is not.

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026/controller"
)

// The handler sent Access-Control-Allow-Origin "*" to every origin, and the
// load balancer adds the origin itself for the origins on its allowlist, so an
// allowlisted site got two values, which a browser refuses. The handler now
// leaves those origins to the load balancer and answers "*" for every other
// one, and none while the allowlist is unknown.
func TestGammaServicesSendsOneAllowOrigin(t *testing.T) {
	serve := func(origin string) []string {
		request := httptest.NewRequest(http.MethodGet, "/pay/gamma/services.json", nil)
		request.RemoteAddr = "198.51.100.42:4000"
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		recorder := httptest.NewRecorder()
		func() {
			// the document reads configuration a test host may not hold; only
			// the headers set before it are read here
			defer func() { _ = recover() }()
			GammaServices(recorder, request)
		}()
		return recorder.Header().Values("Access-Control-Allow-Origin")
	}

	restore := controller.Testing_SetLbCorsOrigins([]string{"https://site.example"}, true)
	defer restore()
	for _, c := range []struct {
		origin string
		want   []string
	}{
		{origin: "https://site.example", want: nil},
		{origin: "https://other.example", want: []string{"*"}},
		{origin: "", want: []string{"*"}},
	} {
		if values := serve(c.origin); !slices.Equal(values, c.want) {
			t.Errorf("origin %q: Access-Control-Allow-Origin %v, want %v", c.origin, values, c.want)
		}
	}

	restoreUnknown := controller.Testing_SetLbCorsOrigins(nil, false)
	defer restoreUnknown()
	if values := serve("https://other.example"); values != nil {
		t.Errorf("with the allowlist unknown: %v", values)
	}
}
