//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
)

// Has api sign and keep device sign-ins for the test's time, as its config does: the grant `ur login --device` asks for
// and the consent page answers.
func installSite1DeviceGrant(t testing.TB) func() {
	t.Helper()
	serviceKey, err := oauth.SigningKeyOf(oauth.SignerKeySetService)
	if err != nil {
		t.Fatal(err)
	}
	accessKey, err := oauth.SigningKeyOf(oauth.SignerKeySetMcp)
	if err != nil {
		t.Fatal(err)
	}
	adminKey := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin)
	restoreKeys := oauth.Testing_SetSignerKeys(serviceKey, accessKey, adminKey)
	restoreStore := oauth.InstallDeviceAuthorizationStore()
	return func() {
		restoreStore()
		restoreKeys()
	}
}

// Calls the production routes as the consenting owner.
func site1LoginCall(t testing.TB, ctx context.Context, api *sidecart3.T3Api, method, path, credential string, request, result any) {
	t.Helper()
	status, body, err := api.Call(ctx, method, path, credential, request)
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s %s returned status %d: %v", method, path, status, err)
	}
	if err := json.Unmarshal(body, result); err != nil {
		t.Fatalf("%s %s returned invalid JSON: %v", method, path, err)
	}
}
