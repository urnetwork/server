//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
)

// The one request `ur login --device` asks its person's yes for.
const site1LoginKeyPath = "/network/auth-keys"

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

var site1LoginPrompt = regexp.MustCompile(`On any device with a browser, open:\n\n  (\S+)\n\nand enter the code:\n\n  ([A-Z]{4}-[A-Z]{4})\n\nOr on another terminal of yours, where ur runs: ur approve login [A-Z]{4}-[A-Z]{4}\n\nApprove only if it shows this code:\n\n  (\S+)\n`)

// Wait for the terminal to show both codes, with an early exit on process failure.
func awaitSite1LoginPrompt(ctx context.Context, path string, done <-chan struct{}) ([]string, error) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		output, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if match := site1LoginPrompt.FindStringSubmatch(string(output)); match != nil {
			return match, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return nil, fmt.Errorf("login ended before its consent prompt: %s", strings.TrimSpace(string(output)))
		case <-tick.C:
		}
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
