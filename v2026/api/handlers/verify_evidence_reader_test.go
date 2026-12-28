package handlers

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The verification evidence indexes name providers' client ids, when each hop
// was confirmed and keyed hashes of their egress prefixes. They were served to
// anyone, with no sign-in. Now only the operator's monitor, with the operator
// secret, and an admitted validator, with its bearer and its validator class
// token, read them; everyone else is answered 401, and only the monitor is
// served the original transitions (owner decision, 2026-12-12: "Sign-in
// only").
func TestVerifyEvidenceIndexesNeedSignIn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		verifyClosureHttpFixture(t)
		defer withStubOperatorIngestSecret("synthetic-operator-secret")()
		classKey := bytes.Repeat([]byte{0x5c}, 32)
		previousClass := verifyEvidenceValidatorClass
		verifyEvidenceValidatorClass = session.Testing_NewValidatorClassVerifier(classKey)
		defer func() { verifyEvidenceValidatorClass = previousClass }()

		// one completed trail in the window
		now := server.NowUtc()
		completeTime := now.Add(-time.Minute)
		model.InsertVerifyTrail(ctx, &model.VerifyTrailRow{
			TrailId: server.NewId(), Vpk: bytes.Repeat([]byte{0x41}, ed25519.PublicKeySize), ServerKeyId: 7,
			ServerNonce: bytes.Repeat([]byte{0x42}, 16), Depth: 1, Status: model.VerifyTrailRowStatusComplete,
			HopsJson:   `[{"client_id":"` + server.NewId().String() + `","time_ms":1}]`,
			CreateTime: now.Add(-2 * time.Minute), CompleteTime: &completeTime,
		})

		// an admitted validator's client and bearer
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "verify-evidence-"+networkId.String(), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "validator", "verify-evidence")
		bearer := session.NewByJwt(networkId, userId, "verify-evidence", false, false).Client(deviceId, clientId).Testing_Sign()
		classToken := func(clientId server.Id) string {
			token, err := session.Testing_SignValidatorClass(classKey, session.ValidatorClassClaims{
				ClientId: clientId, NetworkId: networkId, Hotkey: "aa", Activation: "bb",
				IssuedAt: now.Unix(), ExpiresAt: now.Add(4 * time.Minute).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}

		type reader struct {
			name    string
			headers map[string]string
		}
		nobody := reader{name: "nobody"}
		wrongSecret := reader{name: "a wrong operator secret", headers: map[string]string{"X-UR-Operator-Secret": "synthetic-guess"}}
		bearerOnly := reader{name: "a bearer without a class token", headers: map[string]string{"Authorization": "Bearer " + bearer}}
		otherClient := reader{name: "a class token of another client", headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(server.NewId())}}
		classOnly := reader{name: "a class token without its bearer", headers: map[string]string{"X-UR-Validator-Class": classToken(clientId)}}
		monitor := reader{name: "the monitor", headers: map[string]string{"X-UR-Operator-Secret": "synthetic-operator-secret"}}
		validator := reader{name: "an admitted validator", headers: map[string]string{"Authorization": "Bearer " + bearer, "X-UR-Validator-Class": classToken(clientId)}}

		get := func(handler http.HandlerFunc, target string, reader reader) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "https://operator.example"+target, nil)
			req.RemoteAddr = "192.0.2.60:4500"
			for key, value := range reader.headers {
				req.Header.Set(key, value)
			}
			w := httptest.NewRecorder()
			handler(w, req)
			return w
		}
		for _, route := range []struct {
			target  string
			handler http.HandlerFunc
		}{
			{target: "/verify/stats", handler: GetVerifyStats},
			{target: "/verify/proofs", handler: GetVerifyProofs},
		} {
			for _, refused := range []reader{nobody, wrongSecret, bearerOnly, otherClient, classOnly} {
				if w := get(route.handler, route.target, refused); w.Code != http.StatusUnauthorized {
					t.Fatalf("%s read %s: status %d, want 401; body=%q", refused.name, route.target, w.Code, w.Body.String())
				}
			}
			for _, admitted := range []reader{monitor, validator} {
				if w := get(route.handler, route.target, admitted); w.Code != http.StatusOK {
					t.Fatalf("%s could not read %s: status %d; body=%q", admitted.name, route.target, w.Code, w.Body.String())
				}
			}
		}

		// the original transitions are the monitor's alone
		w := get(GetVerifyProofs, "/verify/proofs?originals=true", monitor)
		var proofs controller.GetVerifyProofsResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &proofs) != nil || proofs.OriginalCoverage != "operator_index_only" || len(proofs.Rows) != 1 {
			t.Fatalf("the monitor's originals read: status %d, body=%q", w.Code, w.Body.String())
		}
		if w := get(GetVerifyProofs, "/verify/proofs?originals=true", validator); w.Code != http.StatusForbidden {
			t.Fatalf("a validator was served the originals: status %d, body=%q", w.Code, w.Body.String())
		}
		if w := get(GetVerifyProofs, "/verify/proofs?originals=true", nobody); w.Code != http.StatusUnauthorized {
			t.Fatalf("nobody asked for the originals: status %d, want 401", w.Code)
		}
	})
}
