//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-1 (INTEGRATION.md section 7): TestE2eUserWeb1 is the case, in user_web1_world_test.go's world, with HTTP clients
// for its visitors. user_web_chromium_test.go signs one in at a real browser.
package sidecare2e

import (
	"context"
	"testing"
)

// Dana publishes the app on her laptop at a name of her own, on her Team's hosted store and on a store of her own: to
// her people, to their devices, by a signed link and to everyone, each with her yes on her phone. The certificate's key
// stays on the laptop, every audience admits who it says and nobody else, a raw service goes out behind a client
// certificate, and an ended publish answers nobody and leaves who visited in her record.
func TestE2eUserWeb1(t *testing.T) {
	runUserWeb1(t, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		app := newUserWeb1App(t, "Dana's laptop", world.privacy.Canary("app-page"), world.run.Seed, world.settings.DownloadByteCount)
		member := world.checkMembers(ctx, t, app)
		world.checkMembersDevice(ctx, t, app, member)
		world.checkGuestLink(ctx, t, app, member)
		world.checkPublic(ctx, t, app)
		app.checkCookies(t)
		world.checkClientCertificate(ctx, t)
		world.checkRefusedPublishes(ctx, t)
		world.checkAgentPublish(ctx, t, app)
		world.checkReceipts(ctx, t)
	})
}
