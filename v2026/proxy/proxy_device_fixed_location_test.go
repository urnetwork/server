package proxy

// A proxy keeps the location it was created with, through the device rpc as a
// proxy host serves it. Without a database: the device is built from the
// stored config as NewProxyDevice builds it.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func fixedLocationTestLocation(connectLocationId *sdk.ConnectLocationId) *sdk.ConnectLocation {
	return &sdk.ConnectLocation{ConnectLocationId: connectLocationId}
}

// The device a proxy host creates from a stored config, and a remote of it,
// as ur.io's, that is connected.
func newFixedLocationTestDevice(t *testing.T, configJson []byte) (device *ProxyDevice, remote *sdk.DeviceRemote) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	proxyDeviceConfig := &model.ProxyDeviceConfig{}
	if err := json.Unmarshal(configJson, proxyDeviceConfig); err != nil {
		t.Fatal(err)
	}
	settings := DefaultProxyDeviceSettings()
	settings.DisableWindowIdentityPersistence = true
	deviceLocalSettings := newProxyDeviceLocalSettings(ctx, proxyDeviceConfig, settings, false)
	fixedLocation := newFixedProxyLocation(proxyDeviceConfig)
	fixedLocation.applyTo(deviceLocalSettings)

	networkSpace := sdk.NewNetworkSpaceWithUrls(ctx, "http://127.0.0.1:1", "ws://127.0.0.1:1", connect.DefaultClientStrategySettings())
	t.Cleanup(networkSpace.Close)
	byJwt := proxyDeviceTransportTestJwt(connect.Id(proxyDeviceConfig.ClientId))
	instanceId := server.ToSdkId(proxyDeviceConfig.InstanceId)
	deviceLocal, err := sdk.NewPlatformDeviceLocal(
		func([]*connect.ProviderSpec) connect.MultiClientGenerator { return &privateProxyNativeGenerator{} },
		networkSpace, byJwt, "fixed location test", "test", "test", instanceId, deviceLocalSettings,
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(deviceLocal.Close)
	deviceLocal.SetUpgradeMuxSettings(nil)
	device = &ProxyDevice{ctx: ctx, deviceLocal: deviceLocal, fixedLocation: fixedLocation}
	deviceLocal.SetConnectLocation(proxyDeviceConfig.InitialDeviceState.Location)

	rpcListener := sdk.NewHostedDeviceRpcListener(ctx)
	deviceLocal.StartHostedRpc(rpcListener, server.NewId().String())
	upgrader := websocket.Upgrader{}
	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_ = rpcListener.ServeWs(ws)
	}))
	t.Cleanup(rpcServer.Close)
	remote, err = sdk.NewPlatformDeviceRemote(networkSpace, byJwt, "ws"+rpcServer.URL[len("http"):], "synthetic-signed-proxy-id", instanceId)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Close)
	waitFor(t, 30*time.Second, "the remote connected", remote.GetRemoteConnected)
	return device, remote
}

// Returns once the device has every write the remote made before.
func fixedLocationTestDelivered(t *testing.T, device *ProxyDevice, remote *sdk.DeviceRemote) {
	t.Helper()
	offline := !device.deviceLocal.GetOffline()
	remote.SetOffline(offline)
	waitFor(t, 30*time.Second, "the remote's writes delivered", func() bool {
		return device.deviceLocal.GetOffline() == offline
	})
}

func fixedLocationTestConfigJson(t *testing.T, location *sdk.ConnectLocation, locationFixed bool) []byte {
	t.Helper()
	proxyDeviceConfig := pinnedExitTestConfig(server.NewId(), location, false)
	proxyDeviceConfig.LocationFixed = locationFixed
	configJson, err := json.Marshal(proxyDeviceConfig)
	if err != nil {
		t.Fatal(err)
	}
	return configJson
}

func fixedLocationTestReads(device *ProxyDevice, connectLocationId *sdk.ConnectLocationId) bool {
	location := device.deviceLocal.GetConnectLocation()
	return location != nil && location.ConnectLocationId != nil && location.ConnectLocationId.Cmp(connectLocationId) == 0
}

// The location stays through the calls of a remote, and when the device is
// created again from its stored config, as after a restart or on another
// host, where a remote asks again.
func TestProxyKeepsTheLocationItWasCreatedWith(t *testing.T) {
	created := &sdk.ConnectLocationId{LocationId: sdk.NewId()}
	configJson := fixedLocationTestConfigJson(t, fixedLocationTestLocation(created), true)
	for range 2 {
		device, remote := newFixedLocationTestDevice(t, configJson)
		for _, other := range []*sdk.ConnectLocationId{
			{LocationId: sdk.NewId()},
			{LocationGroupId: sdk.NewId()},
			{ClientId: sdk.NewId()},
			{BestAvailable: true},
		} {
			remote.SetConnectLocation(fixedLocationTestLocation(other))
			remote.Reconnect(fixedLocationTestLocation(other))
			fixedLocationTestDelivered(t, device, remote)
			if !fixedLocationTestReads(device, created) {
				t.Fatalf("moved to %+v", device.deviceLocal.GetConnectLocation())
			}
		}
		// the remote shows the location in force again
		waitFor(t, 30*time.Second, "the remote reads the location", func() bool {
			location := remote.GetConnectLocation()
			return location != nil && location.ConnectLocationId.Cmp(created) == 0
		})

		remote.RemoveDestination()
		fixedLocationTestDelivered(t, device, remote)
		connect.AssertEqual(t, device.deviceLocal.GetConnectLocation() == nil, true)
		remote.SetConnectLocation(fixedLocationTestLocation(created))
		fixedLocationTestDelivered(t, device, remote)
		connect.AssertEqual(t, fixedLocationTestReads(device, created), true)
	}
}

// A proxy whose config does not fix its location, as every config stored
// before the field, goes where its remote sends it.
func TestProxyWithoutAFixedLocationFollowsItsRemote(t *testing.T) {
	configJson := fixedLocationTestConfigJson(t, fixedLocationTestLocation(&sdk.ConnectLocationId{LocationId: sdk.NewId()}), false)
	device, remote := newFixedLocationTestDevice(t, configJson)
	connect.AssertEqual(t, device.fixedLocation == nil, true)
	other := &sdk.ConnectLocationId{LocationId: sdk.NewId()}
	remote.SetConnectLocation(fixedLocationTestLocation(other))
	fixedLocationTestDelivered(t, device, remote)
	connect.AssertEqual(t, fixedLocationTestReads(device, other), true)
}

// The host moves the proxy with its unique exit, and a remote connects it to
// the exit it has now.
func TestProxyWithAFixedLocationFollowsItsUniqueExit(t *testing.T) {
	first, second := server.NewId(), server.NewId()
	device, remote := newFixedLocationTestDevice(t, fixedLocationTestConfigJson(t, pinnedExitTestLocation(first), true))
	loop := device.newUniqueExitLoop("https://api.example", &first, false)
	loop.setLocation(model.UniqueExitPinnedLocation(second, "de"))

	secondId := &sdk.ConnectLocationId{ClientId: server.ToSdkId(second)}
	connect.AssertEqual(t, fixedLocationTestReads(device, secondId), true)
	remote.SetConnectLocation(pinnedExitTestLocation(first))
	fixedLocationTestDelivered(t, device, remote)
	connect.AssertEqual(t, fixedLocationTestReads(device, secondId), true)
}
