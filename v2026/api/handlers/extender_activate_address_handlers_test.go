package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The route activates an extender from a public address of its own: under the
// production rule, a request from a private address is answered with that
// sentence alone and spends no budget.
func TestExtenderActivateRouteIsForAPublicAddress(t *testing.T) {
	restoreExtenderActivateAddresses()
	t.Cleanup(func() {
		controller.Testing_SetExtenderActivateAddresses(func(netip.Addr) bool { return true })
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installExtenderActivateTestConfig(t)
		body := newExtenderActivateTestBody(t)

		for _, remoteAddr := range []string{"127.0.0.1:54321", "[::1]:54321", "192.168.0.7:54321"} {
			networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "extender-address-"+networkId.String(), userId)
			model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "extender", "extender-test")
			byJwt := session.NewByJwt(networkId, userId, "extender-address", false, false).Client(deviceId, clientId)

			req := httptest.NewRequest(http.MethodPost, "/network/extender-activate", strings.NewReader(body))
			req.RemoteAddr = remoteAddr
			req.Header.Set("Authorization", "Bearer "+byJwt.Testing_Sign())
			w := httptest.NewRecorder()
			ExtenderActivate(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("%s: status = %d (%s), want a 200 answer", remoteAddr, w.Code, strings.TrimSpace(w.Body.String()))
			}
			result := &controller.ExtenderActivateResult{}
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
				t.Fatalf("%s: the answer did not decode: %v", remoteAddr, err)
			}
			if result.Activated || result.Error != "an extender is activated from a public address of its own" {
				t.Errorf("%s: activated %t, error %q", remoteAddr, result.Activated, result.Error)
			}
			connect.AssertEqual(t, len(result.ProbeSteps), 0)
			connect.AssertEqual(t, extenderActivateTestAttemptCount(ctx, clientId), 0)
			connect.AssertEqual(t, extenderActivateTestAttemptCount(ctx, userId), 0)
		}
	})
}
