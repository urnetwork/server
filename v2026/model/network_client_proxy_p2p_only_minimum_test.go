package model

// The count of hosted proxy profiles that still ask for a minimum of providers
// reached over peer to peer only.

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/session"
)

// Only a value above 0 counts, whatever the window type, and a state without a
// profile or a window size is read as 0. Each side counts into its own source.
func TestProxyP2pOnlyMinimumCountsOnlyProfilesThatAsk(t *testing.T) {
	withWindowSize := func(windowType sdk.WindowType, windowSize *sdk.WindowSizeSettings) *ProxyDeviceState {
		return &ProxyDeviceState{PerformanceProfile: &sdk.PerformanceProfile{WindowType: windowType, WindowSize: windowSize}}
	}
	for _, c := range []struct {
		name               string
		initialDeviceState *ProxyDeviceState
		want               float64
	}{
		{name: "no state"},
		{name: "no profile", initialDeviceState: &ProxyDeviceState{}},
		{name: "no window size", initialDeviceState: withWindowSize(sdk.WindowTypeQuality, nil)},
		{
			name:               "a window size without it",
			initialDeviceState: withWindowSize(sdk.WindowTypeSpeed, &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMax: 4}),
		},
		{
			name:               "quality",
			initialDeviceState: withWindowSize(sdk.WindowTypeQuality, &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMinP2pOnly: 1, WindowSizeMax: 4}),
			want:               1,
		},
		{
			name:               "auto",
			initialDeviceState: withWindowSize(sdk.WindowTypeAuto, &sdk.WindowSizeSettings{WindowSizeMinP2pOnly: 3}),
			want:               1,
		},
	} {
		created := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesCreated)
		opened := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesOpened)
		countProxyP2pOnlyMinimumCreated(c.initialDeviceState)
		if got := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesCreated) - created; got != c.want {
			t.Fatalf("%s: counted %v as created, want %v", c.name, got, c.want)
		}
		if got := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesOpened) - opened; got != 0 {
			t.Fatalf("%s: a create counted %v as opened", c.name, got)
		}
		CountProxyP2pOnlyMinimumOpened(c.initialDeviceState)
		if got := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesOpened) - opened; got != c.want {
			t.Fatalf("%s: counted %v as opened, want %v", c.name, got, c.want)
		}
	}
}

// auth-client counts a hosted proxy it created with the minimum, once, and
// neither one created without it nor a request it refused. Needs the test
// database (server.DefaultTestEnv).
func TestAuthNetworkClientCountsP2pOnlyMinimum(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()

		networkId := server.NewId()
		userId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "test", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    userId,
		})

		for _, c := range []struct {
			name       string
			windowSize *sdk.WindowSizeSettings
			refused    bool
			want       float64
		}{
			{name: "no window size"},
			{name: "without it", windowSize: &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMax: 4}},
			{name: "with it", windowSize: &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMinP2pOnly: 1, WindowSizeMax: 4}, want: 1},
			{name: "refused", windowSize: &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMinP2pOnly: 1, WindowSizeMax: 1}, refused: true},
		} {
			created := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesCreated)
			result, err := AuthNetworkClient(
				&AuthNetworkClientArgs{
					Description: "proxy",
					DeviceSpec:  "proxy",
					ProxyConfig: &ProxyConfig{
						InitialDeviceState: &ExtendedProxyDeviceState{
							ProxyDeviceState: ProxyDeviceState{
								Location: &sdk.ConnectLocation{
									ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
								},
								PerformanceProfile: &sdk.PerformanceProfile{
									WindowType: sdk.WindowTypeQuality,
									WindowSize: c.windowSize,
								},
							},
						},
					},
				},
				userSession,
			)
			connect.AssertEqual(t, err, nil)
			connect.AssertNotEqual(t, result, nil)
			if refused := result.Error != nil; refused != c.refused {
				t.Fatalf("%s: refused %t, want %t: %+v", c.name, refused, c.refused, result.Error)
			}
			if got := testutil.ToFloat64(proxyP2pOnlyMinimumProfilesCreated) - created; got != c.want {
				t.Fatalf("%s: counted %v, want %v", c.name, got, c.want)
			}
		}
	})
}
