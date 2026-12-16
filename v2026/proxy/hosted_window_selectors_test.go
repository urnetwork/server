package proxy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The hosted window policy (owner, 2026-11-13: "hosted proxies should use
// main window as the limited window, so that dualproto and dualstack
// requirements are not applied on the main window for hosted proxies, and
// there is no need for a separate limited window"): every provider by rank,
// with one that carries udp in the window a udp flow asks first (owner,
// 2026-12-07: a socks proxy selects devices that support udp by default;
// FP2-PROTOCOL.md D14.2).

// Records each find-providers2 request a device's windows send and holds it
// until its context ends, as a platform that has not answered yet.
type hostedWindowSelectorsTestDiscovery struct {
	stateLock sync.Mutex
	requests  []connect.FindProviders2Args
	selects   []*connect.FindProvidersSelect
	asked     *connect.Monitor
}

func (self *hostedWindowSelectorsTestDiscovery) FindProviders2(ctx context.Context, _ string, args *connect.FindProviders2Args) (*connect.FindProviders2Result, error) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requests = append(self.requests, *args)
		var providerSelect *connect.FindProvidersSelect
		if args.Select != nil {
			copied := *args.Select
			providerSelect = &copied
		}
		self.selects = append(self.selects, providerSelect)
		self.asked.NotifyAll()
	}()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (self *hostedWindowSelectorsTestDiscovery) recorded() ([]connect.FindProviders2Args, []*connect.FindProvidersSelect) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]connect.FindProviders2Args{}, self.requests...), append([]*connect.FindProvidersSelect{}, self.selects...)
}

// Every hosted device's windows ask for ipv4 and any, every provider by rank
// alone, and it has no limited window. Windows that asked for dualproto took
// the tcp-only providers from tcp flows, about four in ten of the candidates
// rank alone gives hosted windows, and slowed hosted connection setup.
func TestHostedDevicesAskEveryProviderWithoutALimitedWindow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxyDeviceSettings := DefaultProxyDeviceSettings()
	proxyDeviceSettings.DisableWindowIdentityPersistence = true
	deviceLocalSettings := newProxyDeviceLocalSettings(ctx, &model.ProxyDeviceConfig{}, proxyDeviceSettings, false)
	if deviceLocalSettings.NormalWindowSelectors == nil || *deviceLocalSettings.NormalWindowSelectors != (connect.ProviderSelectors{
		Ip:       connect.ProviderIpCapabilityIpv4,
		Protocol: connect.ProviderProtocolCapabilityAny,
	}) {
		t.Fatalf("hosted normal windows ask %v, want ipv4 and any", deviceLocalSettings.NormalWindowSelectors)
	}
	if !deviceLocalSettings.DisableLimitedWindow {
		t.Fatal("a hosted device keeps a limited window")
	}
	// the policy is the proxy's: the low-memory profile it starts from, which
	// iOS shares, keeps connect's windows
	lowMemory := sdk.DefaultLowMemoryDeviceLocalSettings()
	if lowMemory.NormalWindowSelectors != nil || lowMemory.DisableLimitedWindow {
		t.Fatal("the shared low-memory profile carries the hosted window policy")
	}
}

// A hosted device built as the proxy builds it asks find-providers2 from each
// normal window with ipv4 and no ipv6 minimum: the quality window, which a
// udp flow asks first, for one provider that carries udp (dualproto) before
// anything else, and the speed window for every provider by rank (any). It
// reads a limited window fraction of 0 that the developer override's set and
// reset do not change, so no limited window fills or asks, where the same
// settings without the hosted policy read the low-memory tier's own fraction.
// Before, every request asked for dualproto, so the speed window's tcp flows
// never reached a tcp-only provider.
func TestHostedDeviceWindowsAskByRankWithAUdpProviderFirst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discovery := &hostedWindowSelectorsTestDiscovery{asked: connect.NewMonitor()}
	proxyDeviceSettings := DefaultProxyDeviceSettings()
	proxyDeviceSettings.DisableWindowIdentityPersistence = true
	deviceLocalSettings := newProxyDeviceLocalSettings(ctx, &model.ProxyDeviceConfig{}, proxyDeviceSettings, false)
	deviceLocalSettings.ProviderDiscovery = discovery
	networkSpace := sdk.NewNetworkSpaceWithUrls(
		ctx,
		"http://127.0.0.1:1",
		"ws://127.0.0.1:1",
		connect.DefaultClientStrategySettings(),
	)
	defer networkSpace.Close()
	newDevice := func(settings *sdk.DeviceLocalSettings) *sdk.DeviceLocal {
		deviceLocal, err := sdk.NewPlatformDeviceLocal(
			nil,
			networkSpace,
			proxyDeviceTransportTestJwt(connect.NewId()),
			"hosted window selectors test",
			"hosted window selectors test",
			"test",
			sdk.NewId(),
			settings,
		)
		if err != nil {
			t.Fatal(err)
		}
		return deviceLocal
	}

	// the same device without the hosted policy: its 32-MiB tier's own
	// fraction (or connect's) gives it a limited window
	control := newProxyDeviceLocalSettings(ctx, &model.ProxyDeviceConfig{}, proxyDeviceSettings, false)
	control.NormalWindowSelectors = nil
	control.DisableLimitedWindow = false
	controlDevice := newDevice(control)
	controlFraction := controlDevice.GetLimitedWindowSizeFraction()
	_ = controlDevice.CloseAndWait(context.Background())
	if controlFraction <= 0 {
		t.Fatalf("without the hosted policy the device reads a limited window fraction of %v, want a limited window to override", controlFraction)
	}

	deviceLocal := newDevice(deviceLocalSettings)
	defer func() {
		_ = deviceLocal.CloseAndWait(context.Background())
	}()

	if fraction := deviceLocal.GetLimitedWindowSizeFraction(); fraction != 0 {
		t.Fatalf("a disconnected hosted device reads a limited window fraction of %v", fraction)
	}
	deviceLocal.SetConnectLocation(&sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}})
	deviceLocal.SetLimitedWindowSizeFraction(1)
	if fraction := deviceLocal.GetLimitedWindowSizeFraction(); fraction != 0 {
		t.Fatalf("the developer override set a hosted device's limited window fraction to %v", fraction)
	}
	deviceLocal.ResetLimitedWindowSizeFraction()
	if fraction := deviceLocal.GetLimitedWindowSizeFraction(); fraction != 0 {
		t.Fatalf("the developer override's reset gave a hosted device a limited window fraction of %v", fraction)
	}

	watchdog, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	for {
		update := discovery.asked.NotifyChannel()
		requests, _ := discovery.recorded()
		rankModes := map[string]bool{}
		for _, request := range requests {
			rankModes[request.RankMode] = true
		}
		if rankModes["quality"] && rankModes["speed"] {
			break
		}
		select {
		case <-update:
		case <-watchdog.Done():
			t.Fatalf("the hosted windows asked with rank modes %v, want quality and speed", rankModes)
		}
	}
	// the platform never answers, so each window's enumerator waits on its
	// first request
	requests, selects := discovery.recorded()
	firstOfRankMode := map[string]bool{}
	for i, request := range requests {
		providerSelect := selects[i]
		if providerSelect == nil {
			t.Errorf("request %d (%s) asked in legacy mode", i, request.RankMode)
			continue
		}
		first := !firstOfRankMode[request.RankMode]
		firstOfRankMode[request.RankMode] = true
		if providerSelect.Ip != connect.ProviderIpCapabilityIpv4 || providerSelect.DualstackTargetCount != 0 {
			t.Errorf("request %d (%s) asked %+v, want ipv4 with no ipv6 minimum", i, request.RankMode, *providerSelect)
		}
		switch {
		case request.RankMode == "quality" && first:
			if providerSelect.Protocol != connect.ProviderProtocolCapabilityDualproto || providerSelect.TargetCount != 1 {
				t.Errorf("the quality window first asked %+v, want dualproto for one provider", *providerSelect)
			}
		case providerSelect.Protocol != connect.ProviderProtocolCapabilityAny:
			t.Errorf("request %d (%s) asked %+v, want any", i, request.RankMode, *providerSelect)
		}
	}
	if windowStatus := deviceLocal.GetWindowStatus(); windowStatus == nil || windowStatus.LimitedWindowSize != 0 {
		t.Errorf("a connected hosted device reports window status %+v, want no limited clients", windowStatus)
	}
}
