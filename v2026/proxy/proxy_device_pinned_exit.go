package proxy

// A hosted proxy pinned to one provider whose provider is offline.
//
// A proxy created with a client id as its location
// (proxy_config.initial_device_state.location.connect_location_id.client_id)
// exits only through that provider: the sdk turns the location into one
// fixed destination (connect ip_remote_multi_client_fixed_retry.go), and its
// window has no other provider to draw. When that provider leaves the network,
// every request waited for a route that could not come. A CONNECT was held to
// the end of its 30 s budget and answered 504, or dropped by a client that
// gave up first; a SOCKS dial failed at the end of its budget. Each open built
// a device whose window minted an identity, registered it and created a
// contract with the offline provider before its evaluation failed. On
// 2026-12-17 a free network's five proxies, each pinned to a provider that left
// on 2026-11-23, had passed nothing since, every request hanging 30 s.
//
// So a request through a pinned proxy reads the provider liveness lease for
// its provider (model.ProviderLivenessOffline, the read find-providers2 makes
// before it lends a provider) and is refused at once when the lease knows the
// provider offline: an HTTP CONNECT or forward is answered 503 with the reason
// in the body, a SOCKS dial network unreachable, a warmup 503. No device is
// built for it. The refusal says what to do: a proxy created with a location
// (a country, region or city, or Best available) uses any provider there.
//
// It refuses nothing the proxy could carry:
//   - a proxy whose installed device holds an exit now is never refused;
//   - a lease that cannot tell (coverage short, a failed or stale read, a
//     breaker) is not offline, so the request waits for its route as before;
//   - a unique-exit proxy is not read: its exit follows its assignment, which
//     the sweep replaces when the exit fails (proxy_unique_exit.go).
// The first request after the provider returns, within the lease's refresh,
// builds the device as before.
//
// A WireGuard or OpenVPN session, a device-rpc attach and the process's own
// opens keep opening as they did: they have no request to answer, and the
// fixed destination's re-dial backoff paces their window.

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A request refused because the one provider its proxy is pinned to is
// offline. It wraps ENETUNREACH, so the SOCKS library answers the request
// "network unreachable"; HTTP answers it 503 with this text.
type proxyPinnedExitOfflineRefusal struct{}

func (self *proxyPinnedExitOfflineRefusal) Error() string {
	return "This proxy has no exit: the one provider it is pinned to is offline. " +
		"A proxy created with a location (a country, region or city, or Best available) uses any provider there."
}

func (self *proxyPinnedExitOfflineRefusal) Unwrap() error {
	return syscall.ENETUNREACH
}

var errProxyPinnedExitOffline error = &proxyPinnedExitOfflineRefusal{}

// The provider a proxy's configuration pins every exit to: the client id of
// its initial location. nil for a proxy with a place or Best available, and
// for a unique-exit proxy.
func pinnedExitClientId(proxyDeviceConfig *model.ProxyDeviceConfig) *server.Id {
	if proxyDeviceConfig == nil || proxyDeviceConfig.UniqueExit {
		return nil
	}
	initialDeviceState := proxyDeviceConfig.InitialDeviceState
	if initialDeviceState == nil ||
		initialDeviceState.Location == nil ||
		initialDeviceState.Location.ConnectLocationId == nil ||
		initialDeviceState.Location.ConnectLocationId.ClientId == nil {
		return nil
	}
	clientId, err := server.IdFromBytes(initialDeviceState.Location.ConnectLocationId.ClientId.Bytes())
	if err != nil {
		return nil
	}
	return &clientId
}

// errProxyPinnedExitOffline when the proxy is pinned to one provider that the
// lease knows offline and its installed device holds no exit, else nil. It
// reads the pin from the ip lock cache, which the caller check of an HTTP or
// SOCKS request has just filled, and reads no configuration itself: a proxy
// not in the cache is not refused. A failed lease read is not offline; only a
// canceled request returns its context's error.
func (self *ProxyDeviceManager) checkPinnedExit(ctx context.Context, proxyId server.Id) error {
	result := self.lockCache.get(proxyId, time.Now())
	if result.expired > 0 {
		proxyLockCacheExpirationsCounter.Add(float64(result.expired))
	}
	if !result.found || result.entry.pinnedExitClientId == nil {
		return nil
	}
	if self.installedDeviceRoutable(proxyId) {
		return nil
	}
	offline := server.HandleRequestError1(ctx, func() bool {
		offline, err := self.pinnedExitOfflineReader(ctx, *result.entry.pinnedExitClientId)
		return err == nil && offline
	}, func(err error) bool {
		return false
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if !offline {
		return nil
	}
	return errProxyPinnedExitOffline
}

// Whether the proxy's installed device is live and its window holds an exit
// now. Reads in process only.
func (self *ProxyDeviceManager) installedDeviceRoutable(proxyId server.Id) bool {
	self.stateLock.RLock()
	pdState, ok := self.proxyDevices[proxyId]
	self.stateLock.RUnlock()
	if !ok {
		return false
	}
	pdState.StateLock.Lock()
	pd := pdState.ProxyDevice
	pdState.StateLock.Unlock()
	if pd == nil || !pd.Active() {
		return false
	}
	deviceState := pd.proxyDeviceState()
	return deviceState != nil && windowRoutable(deviceState.GetWindowStatus())
}

// Whether err is the pinned exit's refusal.
func proxyPinnedExitOffline(err error) bool {
	var refusal *proxyPinnedExitOfflineRefusal
	return errors.As(err, &refusal)
}
