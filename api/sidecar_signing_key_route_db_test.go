//go:build sidecar_pending

package api

// §5.15's GET /sidecar/signing-key/<hex hash> (owner decision 821; D-TEAM-44) through the router the API
// serves, against the database with MG1: a bound identity's key is found by its hash with a year's
// Cache-Control through the sidecar's strict_exp token, an unknown hash and another network's key are 404
// with none, a malformed hash is 400, no bearer is refused, and a state api cannot read is 503, never a
// 404 a client might keep.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// The identity key GET /sidecar/identity answers for client's sidecar.
func sidecarRouteIdentityKey(t *testing.T, client *sidecarRouteClient) []byte {
	t.Helper()
	result := struct {
		IdentityPublicKey []byte `json:"identity_public_key"`
	}{}
	client.fixture.call(t, http.MethodGet, "/sidecar/identity/"+client.sidecarId.String(), client.authorization(), nil, http.StatusOK, &result)
	if len(result.IdentityPublicKey) == 0 {
		t.Fatalf("no identity key")
	}
	return result.IdentityPublicKey
}

func sidecarSigningKeyPath(publicKey []byte) string {
	hash := bridge.SigningKeyHash(publicKey)
	return "/sidecar/signing-key/" + hex.EncodeToString(hash[:])
}

func TestSidecarSigningKeyRouteAnswersTheCallersNetworkKeys(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(tb, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		// No log here: the identity rows alone answer, and a miss reads an empty state.
		defer model.Testing_SetSidecarSigningKeyState(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			return nil, nil
		})()

		laptop := newSidecarRouteClient(t, self, nil, nil)
		if status, code, _ := laptop.bind(laptop.binding(1)); status != http.StatusOK {
			t.Fatalf("bind: %d %s", status, code)
		}
		identityKey := sidecarRouteIdentityKey(t, laptop)

		hash := bridge.SigningKeyHash(identityKey)
		for _, path := range []string{sidecarSigningKeyPath(identityKey), "/sidecar/signing-key/" + strings.ToUpper(hex.EncodeToString(hash[:]))} {
			w := self.serve(http.MethodGet, path, laptop.authorization(), nil)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
			}
			if got := w.Header().Get("Cache-Control"); got != controller.SidecarSigningKeyCacheControl {
				t.Errorf("Cache-Control = %q", got)
			}
			result := map[string]string{}
			server.Raise(json.Unmarshal(w.Body.Bytes(), &result))
			publicKey, err := base64.StdEncoding.DecodeString(result["signing_key"])
			if err != nil || bridge.SigningKeyHash(publicKey) != bridge.SigningKeyHash(identityKey) {
				t.Errorf("answer %v", result)
			}
		}

		unknown := make([]byte, bridge.SigningPublicKeySize)
		w := self.serve(http.MethodGet, sidecarSigningKeyPath(unknown), laptop.authorization(), nil)
		if w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "" {
			t.Errorf("unknown: %d %q", w.Code, w.Header().Get("Cache-Control"))
		}
		for _, bad := range []string{"zz", strings.Repeat("0", 62), strings.Repeat("g", 64), strings.Repeat("0", 66)} {
			if w := self.serve(http.MethodGet, "/sidecar/signing-key/"+bad, laptop.authorization(), nil); w.Code != http.StatusBadRequest {
				t.Errorf("%q: %d", bad, w.Code)
			}
		}
		if w := self.serve(http.MethodGet, sidecarSigningKeyPath(identityKey), "", nil); w.Code == http.StatusOK {
			t.Errorf("no bearer: %d", w.Code)
		}

		stranger := newRouteAccessDbFixture(tb, ctx)
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q, %q]\n", self.networkId, stranger.networkId))()
		strangerClient := newSidecarRouteClient(t, stranger, nil, nil)
		if w := stranger.serve(http.MethodGet, sidecarSigningKeyPath(identityKey), strangerClient.authorization(), nil); w.Code != http.StatusNotFound {
			t.Errorf("another network's key: %d %s", w.Code, w.Body.String())
		}
	})
}

func TestSidecarSigningKeyRouteUnreadableStateIsUnavailable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(tb, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		defer model.Testing_SetSidecarSigningKeyState(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			return nil, errors.New("the store is down")
		})()

		laptop := newSidecarRouteClient(t, self, nil, nil)
		if status, code, _ := laptop.bind(laptop.binding(1)); status != http.StatusOK {
			t.Fatalf("bind: %d %s", status, code)
		}
		// A key the identity rows hold needs no state.
		if w := self.serve(http.MethodGet, sidecarSigningKeyPath(sidecarRouteIdentityKey(t, laptop)), laptop.authorization(), nil); w.Code != http.StatusOK {
			t.Errorf("identity key: %d", w.Code)
		}
		w := self.serve(http.MethodGet, sidecarSigningKeyPath(make([]byte, bridge.SigningPublicKeySize)), laptop.authorization(), nil)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "" {
			t.Errorf("unreadable state: %d %q", w.Code, w.Header().Get("Cache-Control"))
		}
	})
}
