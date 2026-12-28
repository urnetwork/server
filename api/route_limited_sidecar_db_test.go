//go:build sidecar_pending

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A plain client of a limited sign-in is made and carries the claim, a hosted
// proxy's own session included. A sidecar's client is refused, a new one and one
// the network has, and nothing is written.
func TestALimitedSignInMakesNoSidecarClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		limitedAuthorization := "Bearer " + self.limited(t)

		_, clientToken := self.mintClient(t, limitedAuthorization, nil)
		client, err := session.ParseByJwt(ctx, clientToken)
		if err != nil || !client.Limited {
			t.Fatalf("a limited sign-in's client = %+v, %v", client, err)
		}
		if marked := self.mintMarked(t, limitedAuthorization, map[string]any{"admin_refused": true}, nil); marked.ByClientJwt == nil {
			t.Fatalf("an admin_refused client = %+v", marked)
		}

		sidecarClient := self.mintMarked(t, self.root(), map[string]any{"admin_refused": true, "strict_exp": true}, nil)
		strict, err := session.ParseByJwt(ctx, *sidecarClient.ByClientJwt)
		if err != nil || strict.Limited || strict.LimitedSignIn() {
			t.Fatalf("a sidecar's credential = %+v, %v", strict, err)
		}
		before := self.snapshot(t)
		requireSignInAgain(t, "a new sidecar client", self.serve(http.MethodPost, "/network/auth-client", limitedAuthorization, map[string]any{
			"description": "sidecar", "device_spec": "test", "admin_refused": true, "strict_exp": true,
		}))
		requireSignInAgain(t, "the network's sidecar client", self.serve(http.MethodPost, "/network/auth-client", limitedAuthorization, map[string]any{
			"client_id": *sidecarClient.ClientId,
		}))
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "a refused sidecar mint")
	})
}
