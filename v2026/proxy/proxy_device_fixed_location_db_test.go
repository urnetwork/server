package proxy

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// NewProxyDevice fixes the location of a proxy whose stored config says so,
// each time the device is created. Needs the test database
// (server.DefaultTestEnv).
func TestNewProxyDeviceFixesTheStoredLocation(t *testing.T) {
	runProxyDeviceTunnelNatTest(t, func(t testing.TB, ctx context.Context, networkSpace *sdk.NetworkSpace, networkId server.Id) {
		created := &sdk.ConnectLocationId{LocationId: sdk.NewId()}
		for _, locationFixed := range []bool{true, false} {
			deviceId, clientId := server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "hosted", "test")
			proxyDeviceConfig := &model.ProxyDeviceConfig{
				ProxyDeviceConnection: model.ProxyDeviceConnection{ClientId: clientId},
				InitialDeviceState:    &model.ProxyDeviceState{Location: fixedLocationTestLocation(created)},
				LocationFixed:         locationFixed,
			}
			connect.AssertEqual(t, model.CreateProxyDeviceConfig(ctx, proxyDeviceConfig), nil)
			for range 2 {
				device, err := NewProxyDevice(ctx, model.GetProxyDeviceConfig(ctx, proxyDeviceConfig.ProxyId), networkSpace, DefaultProxyDeviceSettings())
				if err != nil {
					t.Fatalf("build device: %v", err)
				}
				connect.AssertEqual(t, fixedLocationTestReads(device, created), true)
				connect.AssertEqual(t, device.fixedLocation != nil, locationFixed)
				if locationFixed {
					connect.AssertEqual(t, device.fixedLocation.location.Load().ConnectLocationId.Cmp(created), 0)
				}
				connect.AssertEqual(t, device.Close(), nil)
			}
		}
	})
}
