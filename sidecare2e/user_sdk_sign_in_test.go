//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Signing an app in, for the suites with and without the test hooks.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

// The api of a desktop app of the person's own, beside whatever else runs on space. OpenDesktopSidecar's app is hers while
// its api is signed in as she is and closes with that sign-in, so it shares no api with another app of the case.
func ownUserDesktopApi(t testing.TB, space *sdk.NetworkSpace) *sdk.Api {
	t.Helper()
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	own := sdk.NewNetworkSpaceWithUrls(t.Context(), space.GetApiUrl(), space.GetPlatformUrl(), strategy)
	t.Cleanup(own.Close)
	return own.GetApi()
}

// Signs an app in to root's account as a person does, and answers the parent client that api registered for it. space's
// api is left with the token it had.
func signUserSdkClientIn(ctx context.Context, space *sdk.NetworkSpace, root, description, spec string) (*sdk.AuthNetworkClientResult, error) {
	api := space.GetApi()
	signedIn := api.GetByJwt() != ""
	if signedIn {
		// The space already serves a device. Its api refreshes a token put back after another's at once, and a refresh
		// that lands while the next device opens ends that open. So the person signs in through an app of their own.
		strategy := connect.DefaultClientStrategySettings()
		strategy.EnableResilient = false
		own := sdk.NewNetworkSpaceWithUrls(ctx, space.GetApiUrl(), space.GetPlatformUrl(), strategy)
		defer own.Close()
		api = own.GetApi()
	}
	api.SetByJwt(root)
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: description, DeviceSpec: spec})
	if !signedIn {
		api.SetByJwt("")
	}
	return parent, err
}

// An api signed in to root's account, for the pages that a person opens as themselves: an app keeps that sign-in beside its
// device's client, and a test world's space holds the client alone. It is a space of its own, as signUserSdkClientIn's, and
// closes with the test: no session of the app's core stays on it.
func userSdkAccountApi(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) *sdk.Api {
	t.Helper()
	if root == "" {
		t.Fatal("the app's page needs its person's sign-in to the account, and the case holds none")
	}
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	own := sdk.NewNetworkSpaceWithUrls(context.WithoutCancel(ctx), space.GetApiUrl(), space.GetPlatformUrl(), strategy)
	t.Cleanup(own.Close)
	own.GetApi().SetByJwt(root)
	return own.GetApi()
}
