//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Signing an app in, for the suites with and without the test hooks.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

// The api of an app of its own on the server of space, signed in to root's account as a person signs in, until the test
// ends. What the app opens for its person closes once nobody is signed in to it, so no other app's sign-in may take its place.
func openUserSignedInApi(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root, description, spec string) *sdk.Api {
	t.Helper()
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	own := sdk.NewNetworkSpaceWithUrls(t.Context(), space.GetApiUrl(), space.GetPlatformUrl(), strategy)
	t.Cleanup(own.Close)
	api := own.GetApi()
	api.SetByJwt(root)
	signedIn, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: description, DeviceSpec: spec})
	if err != nil || signedIn == nil || signedIn.Error != nil || signedIn.ByClientJwt == "" {
		t.Fatalf("sign %s in: %+v, %v", description, signedIn, err)
	}
	api.SetByJwt(signedIn.ByClientJwt)
	return api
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

// An api that root's person is signed in to their account on, for as long as ctx runs or until end. An app has that on the
// api of its own space, and its pages show nothing to anybody else. The space of a phone that signUserSdkClientIn signed in
// has the token of the phone's client alone, and another there would take the place of that one.
func openUserSdkAccountApi(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) (api *sdk.Api, end func()) {
	t.Helper()
	if root == "" {
		t.Fatal("the app's page needs its person's sign-in to the account, and the case holds none")
	}
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	own := sdk.NewNetworkSpaceWithUrls(ctx, space.GetApiUrl(), space.GetPlatformUrl(), strategy)
	api = own.GetApi()
	api.SetByJwt(root)
	return api, own.Close
}

// openUserSdkAccountApi's api until the test ends, for a page that stays open as long.
func userSdkAccountApi(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) *sdk.Api {
	t.Helper()
	api, end := openUserSdkAccountApi(context.WithoutCancel(ctx), t, space, root)
	t.Cleanup(end)
	return api
}
