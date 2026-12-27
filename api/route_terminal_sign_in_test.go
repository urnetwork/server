//go:build sidecar_pending

package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// What a terminal's sign-in is refused whatever `ur` learns: what would outlive it as a sign-in, allow another one, change
// how the person signs in, share a device or say where money goes.
var terminalSignInRefusedRouteList = []string{
	"POST /account/payout-wallet",
	"POST /account/wallet",
	"POST /account/wallets/remove",
	"POST /auth/add-auth",
	"POST /auth/code-create",
	"POST /auth/email-change",
	"POST /auth/email-change/confirm",
	"POST /auth/generate-seedphrase",
	"POST /auth/network-refresh",
	"POST /auth/regenerate-seedphrase",
	"POST /auth/remove-auth",
	"POST /device/confirm-share",
	"POST /device/create-share-code",
	"POST /network/auth-client",
	"POST /network/member-invite-accept",
	"POST /network/register-client-v1",
	"POST /oauth/authorize",
	"POST /oauth/consent",
	"POST /oauth/device_approve",
	"POST /oauth/device_consent",
	"POST /sn/wallet",
	"POST /wallet/circle-init",
	"POST /wallet/circle-transfer-out",
}

// Every route that reads a credential refuses a terminal's sign-in before its handler, but for the ones that `ur` asks
// for, and lets any other sign-in by.
func TestATerminalsSignInReachesWhatUrAsksForAlone(t *testing.T) {
	terminal := session.NewByJwt(server.NewId(), server.NewId(), "terminal", false, false)
	if err := terminal.EndTerminalSignIn(server.NowUtc().Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	terminalToken, ownToken := terminal.Testing_Sign(), session.NewByJwt(server.NewId(), server.NewId(), "own", false, false).Testing_Sign()
	taken, asked, seen := []string{}, sidecar.TerminalSignInRoutes(), map[string]bool{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		seen[key] = true
		if !route.RefusesTerminalSignIns() {
			if slices.Contains(asked, key) {
				taken = append(taken, key)
			} else if !credentialUnreadRoutes[key] {
				t.Errorf("%s takes a terminal's sign-in, and ur has no use for it", key)
			}
		}
		if !slices.Contains(terminalSignInRefusedRouteList, key) {
			continue
		}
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
	slices.Sort(taken)
	if !slices.Equal(taken, asked) {
		t.Errorf("ur asks for %v\nand the api takes %v", asked, taken)
	}
	for _, key := range terminalSignInRefusedRouteList {
		if !seen[key] {
			t.Errorf("there is no %s: name what took its place", key)
		}
		if !terminalSignInRefused(key) {
			t.Errorf("%s takes a terminal's sign-in", key)
		}
	}
}
