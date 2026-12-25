package main

// api's composition (main.go): with the device authorization store api installs before it serves (QD-830), api's own
// route set answers ur-cli's POST /oauth/device_authorization, the authorization waiting in Redis under its device
// code's hash and its user code, and the issuer's metadata names the device endpoint and the device_code grant, which
// ur-cli reads before it asks. Run on the private test stack only, through .stack/server-test.sh.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

func TestApiServesTheDeviceGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", "urcli.example")
		t.Cleanup(oauth.Testing_SetIssuer("https://auth.urcli.example"))
		// what main installs before api.Run
		oauth.InstallDeviceAuthorizationStore()
		t.Cleanup(func() { oauth.SetDeviceAuthorizationStore(nil) })
		handler := router.NewRouter(ctx, api.Routes())
		serve := func(request *http.Request) *httptest.ResponseRecorder {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			return recorder
		}

		for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
			answered := serve(httptest.NewRequest(http.MethodGet, path, nil))
			if answered.Code != http.StatusOK {
				t.Fatalf("%s answered %d", path, answered.Code)
			}
			metadata := &oauth.AuthorizationServerMetadata{}
			if err := json.Unmarshal(answered.Body.Bytes(), metadata); err != nil {
				t.Fatal(err)
			}
			if metadata.DeviceAuthorizationEndpoint != "https://auth.urcli.example/oauth/device_authorization" {
				t.Fatalf("%s names the device endpoint %q", path, metadata.DeviceAuthorizationEndpoint)
			}
			if !slices.Contains(metadata.GrantTypesSupported, oauth.DeviceCodeGrantType) {
				t.Fatalf("%s names the grants %v", path, metadata.GrantTypesSupported)
			}
		}

		// ur-cli's device authorization request for v0's command, as cmd_login_device.go sends it
		publicKey, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		consentCode, err := sidecar.NewAdminConsentCode(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		details, err := sidecar.FormatAdminCommandDetails(&sidecar.AdminCommand{
			Method: "POST",
			Path:   "/network/auth-keys",
			Body:   []byte(`{"duration_seconds":300,"max_uses":1}`),
		}, consentCode)
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{}
		form.Set("client_id", oauth.UrcliClientId)
		form.Set("scope", oauth.UrcliScopeAuthKeys)
		form.Set("resource", "https://api.urcli.example")
		form.Set("dpop_jkt", session.DpopKeyThumbprint(publicKey))
		form.Set("authorization_details", details)
		request := httptest.NewRequest(http.MethodPost, "/oauth/device_authorization", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		answered := serve(request)
		if answered.Code != http.StatusOK {
			// the answer's error code alone: a body that served would hold the device code
			refusal := struct {
				Error string `json:"error"`
			}{}
			json.Unmarshal(answered.Body.Bytes(), &refusal)
			t.Fatalf("the device endpoint answered %d %s", answered.Code, refusal.Error)
		}
		authorization := &oauth.DeviceAuthorizationResponse{}
		if err := json.Unmarshal(answered.Body.Bytes(), authorization); err != nil {
			t.Fatal(err)
		}
		if authorization.DeviceCode == "" || len(authorization.UserCode) != 9 || authorization.VerificationUri != oauth.DeviceVerificationUri() {
			t.Fatalf("the device endpoint answered a user code of %d characters at %q", len(authorization.UserCode), authorization.VerificationUri)
		}
		settings := oauth.DefaultDeviceGrantSettings()
		if authorization.ExpiresIn != int(settings.CodeDuration/time.Second) || authorization.Interval != int(settings.PollInterval/time.Second) {
			t.Fatalf("the device endpoint answered expires_in %d and interval %d", authorization.ExpiresIn, authorization.Interval)
		}

		// it waits in Redis, the user code pointing at the device code's hash, for the authorization's life
		deviceCodeSha256 := sha256.Sum256([]byte(authorization.DeviceCode))
		hash := hex.EncodeToString(deviceCodeSha256[:])
		userCode := strings.ReplaceAll(authorization.UserCode, "-", "")
		var ttl time.Duration
		var pointer string
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			ttl, err = r.PTTL(ctx, "{oauthdev_"+hash+"}").Result()
			server.Raise(err)
			pointer, err = r.Get(ctx, "{oauthuser_"+userCode+"}").Result()
			server.Raise(err)
		})
		if ttl <= 0 || settings.CodeDuration < ttl {
			t.Fatalf("the authorization's key has %s to live", ttl)
		}
		if pointer != hash {
			t.Fatal("the user code points elsewhere")
		}
	})
}

// The api service's main applies the api's GOGC and soft memory limit before
// it serves (api.TestApplyRuntimeSettingsSetsApiGcPercentAndMemoryLimit tests
// what it applies). Before 2026-12-17 main applied none, and every api process
// ran at GOGC 100 (server CPUOPT20.md api 1).
func TestApiMainAppliesRuntimeSettings(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	applyIndex := strings.Index(mainSource, "api.ApplyRuntimeSettings()")
	if applyIndex < 0 {
		t.Fatal("production main does not apply the api's runtime settings")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < applyIndex {
		t.Fatal("production main runs the api before it applies the api's runtime settings")
	}
}

// The command's one api RunOptions sets LoopbackPprof, so the loopback pprof
// listener serves unless API_PPROF turns it off. A start that serves needs
// Postgres and Redis, so the wiring is read from main.go's syntax tree, as
// the connect command's test reads it.
func TestApiCommandServesLoopbackPprof(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	runOptionsCount := 0
	loopbackPprof := ""
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok || types.ExprString(literal.Type) != "api.RunOptions" {
			return true
		}
		runOptionsCount++
		for _, element := range literal.Elts {
			if field, ok := element.(*ast.KeyValueExpr); ok && types.ExprString(field.Key) == "LoopbackPprof" {
				loopbackPprof = types.ExprString(field.Value)
			}
		}
		return true
	})
	if runOptionsCount != 1 || loopbackPprof != "true" {
		t.Fatalf("main builds %d api RunOptions, LoopbackPprof %q; want one, with true", runOptionsCount, loopbackPprof)
	}
}

// The api service's main sizes the message pools before it serves, as
// every server service does (server.ResizeServiceMessagePools). Before
// 2026-12-21 main left them at the library's 2 MiB default.
func TestApiMainSizesMessagePoolsBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the message pools")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs api before it sizes the message pools")
	}
}

// The api service's main sizes the score page cache before it serves
// (model.TestResizeClientScorePageCacheKeepsAServiceWorkingSet tests what the
// size keeps). Before 2026-12-22 main left it at the model's 64 MiB, which
// the api's searches overran (server CPUOPT21.md, do now 4).
func TestApiMainSizesTheScorePageCacheBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "model.ResizeClientScorePageCache(model.ServiceClientScorePageCacheMaxBytes)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the score page cache")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the api before it sizes the score page cache")
	}
}

// The api service's main sizes the client-key record cache before it
// serves (model.TestResizeStClientKeyRecordCacheKeepsAServiceWorkingSet tests
// what the size keeps). Before 2026-12-22 main left it at the model's 32 MiB,
// which the service's reads overran (server CPUOPT21.md, do now 6).
func TestApiMainSizesTheClientKeyRecordCacheBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "model.ResizeStClientKeyRecordCache(model.ServiceStClientKeyRecordCacheMaxByteCount)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the client-key record cache")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the api before it sizes the client-key record cache")
	}
}
