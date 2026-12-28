package proxy

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Opening a device counts a stored profile that asks for a peer to peer only
// minimum, once each time the device is created, on the free plan too, whose
// bound changes the profile. A profile without it is not counted. Needs the
// test database (server.DefaultTestEnv).
func TestNewProxyDeviceCountsTheStoredP2pOnlyMinimum(t *testing.T) {
	openedCount := func() float64 {
		return proxyMetricValue(
			t,
			gatherProxyMetricFamilies(t, prometheus.DefaultGatherer),
			"urnetwork_proxy_p2p_only_minimum_profiles_total",
			map[string]string{"source": "opened"},
		)
	}
	runProxyDeviceTunnelNatTest(t, func(t testing.TB, ctx context.Context, networkSpace *sdk.NetworkSpace, networkId server.Id) {
		for _, c := range []struct {
			minimum int
			want    float64
		}{
			{minimum: 0, want: 0},
			{minimum: 1, want: 1},
		} {
			deviceId, clientId := server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "hosted", "test")
			proxyDeviceConfig := &model.ProxyDeviceConfig{
				ProxyDeviceConnection: model.ProxyDeviceConnection{ClientId: clientId},
				InitialDeviceState: &model.ProxyDeviceState{
					Location: fixedLocationTestLocation(&sdk.ConnectLocationId{LocationId: sdk.NewId()}),
					PerformanceProfile: &sdk.PerformanceProfile{
						WindowType: sdk.WindowTypeQuality,
						WindowSize: &sdk.WindowSizeSettings{WindowSizeMin: 2, WindowSizeMinP2pOnly: c.minimum, WindowSizeMax: 4},
					},
				},
			}
			connect.AssertEqual(t, model.CreateProxyDeviceConfig(ctx, proxyDeviceConfig), nil)
			for range 2 {
				before := openedCount()
				device, err := NewProxyDevice(ctx, model.GetProxyDeviceConfig(ctx, proxyDeviceConfig.ProxyId), networkSpace, DefaultProxyDeviceSettings())
				if err != nil {
					t.Fatalf("build device: %v", err)
				}
				connect.AssertEqual(t, device.Close(), nil)
				if got := openedCount() - before; got != c.want {
					t.Fatalf("minimum %d: opening the device counted %v, want %v", c.minimum, got, c.want)
				}
			}
		}
	})
}
