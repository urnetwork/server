package controller

// Sign in with Microsoft configured after the api started
// (auth_microsoft_oauth_controller.go). On 2026-12-06 Main had no
// microsoft.yml: every start answered not_configured. The vault ships
// separately from the api, so a microsoft.yml delivered later must be seen
// without a restart. All ids and secrets are synthetic.

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/urnetwork/server/v2026"
)

const signInMethodsTestMicrosoftYml = `client_id: "synthetic-microsoft-client"
sign_in_oauth:
  client_id: "synthetic-microsoft-client"
  client_secret: "synthetic-microsoft-secret"
`

// A vault without microsoft.yml, which a test can push one over.
func withSignInMethodsTestVault(t *testing.T) {
	t.Helper()
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	// no provider is switched off (sso.yml, model.SsoAuthOff)
	t.Setenv("WARP_CONFIG_HOME", t.TempDir())
}

// The first start found no microsoft.yml and answered not_configured; the
// vault then gains it, and the next start goes to Microsoft with its client.
// Before the fix the miss was kept for the life of the process.
func TestMicrosoftOAuthStartSeesClientAddedAfterAMiss(t *testing.T) {
	withSignInMethodsTestVault(t)
	start := func() *url.URL {
		rec := httptest.NewRecorder()
		MicrosoftOAuthStart(rec, microsoftOAuthTestRequest("/auth/microsoft/start", url.Values{"state": {appleOAuthTestState("ios")}, "nonce": {microsoftOAuthTestNonce}}))
		return microsoftOAuthTestLocation(t, rec)
	}

	if location := start(); location.Scheme != "urnetwork" || location.Query().Get("error") != "not_configured" {
		t.Fatalf("without microsoft.yml: redirect %q, want not_configured", location.String())
	}

	pop := server.Vault.PushSimpleResource("microsoft.yml", []byte(signInMethodsTestMicrosoftYml))
	defer pop()
	location := start()
	if location.Scheme+"://"+location.Host+location.Path != microsoftOAuthAuthorizeUrl {
		t.Fatalf("after microsoft.yml arrived: redirect %q, want Microsoft's authorize page", location.String())
	}
	if clientId := location.Query().Get("client_id"); clientId != "synthetic-microsoft-client" {
		t.Fatalf("client_id = %q", clientId)
	}
}
