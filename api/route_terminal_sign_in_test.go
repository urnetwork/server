//go:build sidecar_pending

package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The routes that a terminal's sign-in is refused, written out: what would outlive it as a sign-in, or allow another.
var terminalSignInRefusedRouteList = []string{
	"POST /auth/code-create",
	"POST /auth/network-refresh",
	"POST /network/auth-client",
	"POST /network/member-invite-accept",
	"POST /network/register-client-v1",
	"POST /oauth/authorize",
	"POST /oauth/consent",
	"POST /oauth/device_approve",
	"POST /oauth/device_consent",
}

// Every route's own gate refuses a terminal's sign-in exactly where the list says, before the handler, and lets any
// other sign-in by.
func TestATerminalsSignInIsRefusedWhatOutlivesIt(t *testing.T) {
	terminal := session.NewByJwt(server.NewId(), server.NewId(), "terminal", false, false)
	if err := terminal.EndTerminalSignIn(server.NowUtc().Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	terminalToken, ownToken := terminal.Testing_Sign(), session.NewByJwt(server.NewId(), server.NewId(), "own", false, false).Testing_Sign()
	seen := []string{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		refused := slices.Contains(terminalSignInRefusedRouteList, key)
		if terminalSignInRefused(key) != refused || route.RefusesTerminalSignIns() != refused {
			t.Errorf("%s: refused to a terminal's sign-in = %t, gate = %t, listed = %t", key, terminalSignInRefused(key), route.RefusesTerminalSignIns(), refused)
		}
		if !refused {
			continue
		}
		seen = append(seen, key)
		method, path, _ := strings.Cut(key, " ")
		for token, admitted := range map[string]bool{terminalToken: false, ownToken: true} {
			reached := false
			gated := router.RefuseTerminalSignIns(router.NewRoute(method, path, func(w http.ResponseWriter, r *http.Request) { reached = true }))
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.NewRouter(t.Context(), []*router.Route{gated}).ServeHTTP(w, r)
			if reached != admitted {
				t.Errorf("%s: reached %t, want %t", key, reached, admitted)
			}
			if !admitted && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"`+session.TerminalSignInCode+`"`)) {
				t.Errorf("%s: %d %s", key, w.Code, w.Body.String())
			}
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, terminalSignInRefusedRouteList) {
		t.Errorf("the routes are %v", seen)
	}
}
