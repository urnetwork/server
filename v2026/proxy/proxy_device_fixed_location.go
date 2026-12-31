package proxy

import (
	"sync/atomic"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The location of a proxy that keeps the one it was created with
// (model.ProxyDeviceConfig.LocationFixed). Its device takes no other from the
// device rpc (sdk DeviceLocalSettings.FixedConnectLocation) and follows the
// host, which moves it with its unique exit (ProxyDevice.setConnectLocation).
// The stored config carries it, so a device created again, after a restart or
// on another host, keeps the location too.
type fixedProxyLocation struct {
	location atomic.Pointer[sdk.ConnectLocation]
}

// nil for a proxy whose location the device rpc may change.
func newFixedProxyLocation(proxyDeviceConfig *model.ProxyDeviceConfig) *fixedProxyLocation {
	if !proxyDeviceConfig.LocationFixed {
		return nil
	}
	fixedLocation := &fixedProxyLocation{}
	if initialDeviceState := proxyDeviceConfig.InitialDeviceState; initialDeviceState != nil {
		fixedLocation.location.Store(initialDeviceState.Location)
	}
	return fixedLocation
}

func (self *fixedProxyLocation) applyTo(deviceLocalSettings *sdk.DeviceLocalSettings) {
	if self != nil {
		deviceLocalSettings.FixedConnectLocation = self.location.Load
	}
}

// Moves the device to a location the host chose.
func (self *ProxyDevice) setConnectLocation(location *sdk.ConnectLocation) {
	if self.fixedLocation != nil {
		self.fixedLocation.location.Store(location)
	}
	self.deviceLocal.SetConnectLocation(location)
}
