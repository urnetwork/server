//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"testing"
)

// Another person in the same world: a new account with a network of its own and one stock `ur` device, on a compute plan
// on hosted and an island elsewhere. The world answered is hers, on Dana's services and behind the same front, which
// knows her device by name.
func openUserVariantStranger(ctx context.Context, t testing.TB, world *userVariantWorld, name string) (*userVariantWorld, *userVariantNative) {
	t.Helper()
	settings := *world.Settings
	if settings.Variant == userVariantStore {
		settings.Variant = userVariantIsland
	}
	stranger := *world
	stranger.Settings, stranger.mailbox = &settings, newUserStart1SignupMailbox(t)
	stranger.Owner, stranger.Phone, stranger.Laptop, stranger.Nas = nil, nil, nil, nil
	stranger.SignUp(ctx, t)
	if settings.Variant == userVariantHosted {
		stranger.Owner = bootstrapUserStart1(ctx, t, stranger.Network)
	}
	return &stranger, stranger.AddNative(ctx, t, name)
}
