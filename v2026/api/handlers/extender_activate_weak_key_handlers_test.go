package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// An activation of an extender key anyone can sign under is refused for its
// key: one of small order, for which a signature is made without a private key,
// or one that is not the canonical encoding of its point. Taken, the operator
// would sign a record for an extender whose certificate and signed messages
// anybody can make.
//
// This drives the whole request through the router with a real client jwt. The
// refusal is of the key alone, before the probe and before any budget, and an
// activation of a generated key that is otherwise the same goes on to the
// probe.
func TestExtenderActivateRefusesAWeakPublicKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installExtenderActivateTestConfig(t)

		// little endian y, with the sign of x in the last byte's high bit
		key := func(first byte, middle byte, last byte) string {
			publicKey := slices.Repeat([]byte{middle}, 32)
			publicKey[0] = first
			publicKey[31] = last
			return hex.EncodeToString(publicKey)
		}
		cases := []struct {
			description  string
			publicKeyHex string
			wantError    string
			wantSpent    int
		}{
			{description: "order 1", publicKeyHex: key(0x01, 0x00, 0x00), wantError: "small order"},
			{description: "order 2", publicKeyHex: key(0xec, 0xff, 0x7f), wantError: "small order"},
			{description: "order 4", publicKeyHex: key(0x00, 0x00, 0x00), wantError: "small order"},
			{description: "order 4, the other sign", publicKeyHex: key(0x00, 0x00, 0x80), wantError: "small order"},
			{
				description:  "order 8",
				publicKeyHex: "26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
				wantError:    "small order",
			},
			{
				description:  "order 8, the other y",
				publicKeyHex: "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
				wantError:    "small order",
			},
			{description: "y past the field", publicKeyHex: key(0xf0, 0xff, 0x7f), wantError: "not canonically encoded"},
			{description: "a generated key", wantError: "tcp carrier", wantSpent: 1},
		}
		apiRouter := router.NewRouter(ctx, []*router.Route{
			router.NewRoute("POST", "/network/extender-activate", ExtenderActivate),
		})
		for _, c := range cases {
			networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "extender-weak-"+networkId.String(), userId)
			model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "extender", "extender-weak")
			byJwt := session.NewByJwt(networkId, userId, "extender-weak", false, false).Client(deviceId, clientId)

			body := newExtenderActivateTestBody(t)
			if c.publicKeyHex != "" {
				body = newExtenderActivateTestKeyBody(t, c.publicKeyHex)
			}
			req := httptest.NewRequest(http.MethodPost, "/network/extender-activate", strings.NewReader(body))
			req.Host = "api-v4.example"
			req.RemoteAddr = "127.0.0.1:54321"
			req.Header.Set("Authorization", "Bearer "+byJwt.Testing_Sign())
			w := httptest.NewRecorder()
			apiRouter.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("%s: status = %d (%s), want a 200 answer", c.description, w.Code, strings.TrimSpace(w.Body.String()))
			}
			result := &controller.ExtenderActivateResult{}
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
				t.Fatalf("%s: the answer did not decode: %v", c.description, err)
			}
			if result.Activated || !strings.Contains(result.Error, c.wantError) {
				t.Errorf("%s: activated %t, error %q, want a refusal %q", c.description, result.Activated, result.Error, c.wantError)
			}
			if spent := extenderActivateTestAttemptCount(ctx, clientId); spent != c.wantSpent {
				t.Errorf("%s: %d of the client's budget was spent, want %d", c.description, spent, c.wantSpent)
			}
		}
	})
}
