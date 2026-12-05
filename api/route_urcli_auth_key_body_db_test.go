//go:build sidecar_pending

// A signed CLI command reaches the same input wrapper as a normal account
// request. Its DPoP authenticator also needs the original request body.
package api_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// The actual route accepts the consented body, refuses a changed duration,
// and still accepts the signed-in owner's ordinary JSON request.
func TestUrcliAuthKeyRouteKeepsSignedBody(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "urcli-key-body.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		thumbprint, err := oauth.SignerKid(&privateKey.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		set := oauth.SignerKeySetAdmin
		defer oauth.Testing_SetSignerKeys(&oauth.SignerKey{
			Kid: set.KidPrefix() + thumbprint, Alg: "ES256", Set: set, PrivateKey: privateKey,
		})()
		networkId, ownerUserId := server.NewId(), server.NewId()
		networkName := "urcli-" + strings.ToLower(networkId.String()[24:])
		model.Testing_CreateNetwork(ctx, networkId, networkName, ownerUserId)
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId))()
		owner := "Bearer " + session.NewByJwt(networkId, ownerUserId, networkName, false, false).Testing_Sign()
		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer dpopKey.Erase()
		const path = "/network/auth-keys"
		const original = `{"duration_seconds":300,"max_uses":1}`
		const changed = `{"duration_seconds":600,"max_uses":1}`
		digest, err := sidecar.AdminCommandDigest(http.MethodPost, path, []byte(original))
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
			NetworkId: networkId, MemberId: ownerUserId, Scopes: []string{oauth.UrcliScopeAuthKeys},
			Jkt: dpopKey.Thumbprint, Cmd: digest, Duration: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		handler := router.NewRouter(ctx, api.Routes())
		serve := func(method, authorization, proof, body string) *httptest.ResponseRecorder {
			request := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
			request.RemoteAddr = "198.51.100.44:4000"
			request.Header.Set("Authorization", authorization)
			request.Header.Set("Content-Type", "application/json")
			if proof != "" {
				request.Header.Set(session.DpopHeader, proof)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		serveSigned := func(body string) *httptest.ResponseRecorder {
			proof, err := dpopKey.Sign(http.MethodPost, "https://api."+domain+path, token)
			if err != nil {
				t.Fatal(err)
			}
			return serve(http.MethodPost, "DPoP "+token, proof, body)
		}
		if response := serve(http.MethodPost, "DPoP "+token, "", original); response.Code != http.StatusUnauthorized {
			t.Errorf("command without a DPoP proof returned status %d", response.Code)
		}
		if response := serveSigned(changed); response.Code != http.StatusUnauthorized {
			t.Errorf("changed signed command status %d, wanted %d", response.Code, http.StatusUnauthorized)
		}
		response := serveSigned(original)
		var signed model.CreateAuthKeyResult
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &signed) != nil || signed.Error != nil || signed.AuthKeyId == nil {
			t.Fatalf("consented one-use key command returned status %d", response.Code)
		}
		response = serve(http.MethodPost, owner, "", changed)
		var ordinary model.CreateAuthKeyResult
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &ordinary) != nil || ordinary.Error != nil || ordinary.AuthKeyId == nil {
			t.Fatalf("ordinary account key command returned status %d", response.Code)
		}
		response = serve(http.MethodGet, owner, "", "")
		var keys model.GetNetworkAuthKeysResult
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &keys) != nil || len(keys.AuthKeys) != 2 {
			t.Fatalf("the owner key list returned status %d and %d keys", response.Code, len(keys.AuthKeys))
		}
		lifetimes := map[server.Id]time.Duration{}
		for _, key := range keys.AuthKeys {
			lifetimes[key.AuthKeyId] = key.ExpireTime.Sub(key.CreateTime)
		}
		if lifetimes[*signed.AuthKeyId] != 5*time.Minute || lifetimes[*ordinary.AuthKeyId] != 10*time.Minute {
			t.Fatal("the two stored keys did not match their accepted commands")
		}
	})
}
