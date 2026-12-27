package model

// The initial performance profile of a hosted proxy device: refused on
// auth-client when connect would refuse it, and read back in auto from a
// config stored before that.

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
)

// A hosted proxy device applies the initial performance profile of its config
// at every creation (proxy/proxy_device.go NewProxyDevice). The profile comes
// from the client on /network/auth-client, and a window the multi client
// cannot install used to panic connect on the proxy host. The profile is
// client input, so an invalid one is counted, and its detail is logged only
// at V(1).
var proxyInvalidPerformanceProfiles = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "proxy",
	Name:      "invalid_performance_profiles_total",
	Help:      "Initial performance profiles of hosted proxy devices that connect refuses, by where they were caught: refused on auth-client, or a stored config read back in auto",
}, []string{"source"})

var (
	proxyInvalidPerformanceProfilesAuthClient   = proxyInvalidPerformanceProfiles.WithLabelValues("auth_client")
	proxyInvalidPerformanceProfilesStoredConfig = proxyInvalidPerformanceProfiles.WithLabelValues("stored_config")
)

// Hosted proxy profiles that ask for a minimum of providers reached over peer
// to peer only (sdk WindowSizeSettings.WindowSizeMinP2pOnly above 0): whether
// the setting is still in use. A total only, with nothing of the caller.
var proxyP2pOnlyMinimumProfiles = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "proxy",
	Name:      "p2p_only_minimum_profiles_total",
	Help:      "Initial performance profiles of hosted proxy devices that ask for a minimum of providers reached over peer to peer only, by where they were seen: a proxy created on auth-client, or a stored profile a proxy process opened a device with (once each time it opens one)",
}, []string{"source"})

var (
	proxyP2pOnlyMinimumProfilesCreated = proxyP2pOnlyMinimumProfiles.WithLabelValues("created")
	proxyP2pOnlyMinimumProfilesOpened  = proxyP2pOnlyMinimumProfiles.WithLabelValues("opened")
)

// Registers the profile counters with the default registry.
func init() {
	prometheus.MustRegister(proxyInvalidPerformanceProfiles)
	prometheus.MustRegister(proxyP2pOnlyMinimumProfiles)
}

// Whether the initial performance profile asks for a minimum of providers
// reached over peer to peer only. Auto ignores the window size, and counts:
// the caller asked.
func (self *ProxyDeviceState) asksP2pOnlyMinimum() bool {
	if self == nil || self.PerformanceProfile == nil || self.PerformanceProfile.WindowSize == nil {
		return false
	}
	return 0 < self.PerformanceProfile.WindowSize.WindowSizeMinP2pOnly
}

// Counts a hosted proxy created with a peer to peer only minimum.
func countProxyP2pOnlyMinimumCreated(initialDeviceState *ProxyDeviceState) {
	if initialDeviceState.asksP2pOnlyMinimum() {
		proxyP2pOnlyMinimumProfilesCreated.Inc()
	}
}

// Counts a device a proxy process opens with a stored profile that has a peer
// to peer only minimum.
func CountProxyP2pOnlyMinimumOpened(initialDeviceState *ProxyDeviceState) {
	if initialDeviceState.asksP2pOnlyMinimum() {
		proxyP2pOnlyMinimumProfilesOpened.Inc()
	}
}

// Connect's own validation of the profile as the sdk device converts it for its
// multi client, so the server refuses exactly the profiles that connect
// refuses. nil, the auto default, is valid.
func validatePerformanceProfile(performanceProfile *sdk.PerformanceProfile) error {
	if performanceProfile == nil {
		return nil
	}
	return connectPerformanceProfile(performanceProfile).Validate()
}

// Converts the profile the way the sdk device does for its multi client (sdk
// toConnectPerformanceProfile): a window type other than quality or speed is
// auto, no window size is connect's default, and a min equal to the max fixes
// the window size.
func connectPerformanceProfile(performanceProfile *sdk.PerformanceProfile) *connect.PerformanceProfile {
	var windowType connect.WindowType
	switch performanceProfile.WindowType {
	case sdk.WindowTypeQuality:
		windowType = connect.WindowTypeQuality
	case sdk.WindowTypeSpeed:
		windowType = connect.WindowTypeSpeed
	default:
		windowType = connect.WindowTypeAuto
	}
	windowSize := connect.DefaultWindowSizeSettings()
	if w := performanceProfile.WindowSize; w != nil {
		fixedWindowSize := 0
		if w.WindowSizeMin == w.WindowSizeMax {
			fixedWindowSize = w.WindowSizeMin
		}
		windowSize = connect.WindowSizeSettings{
			WindowSizeMin:            w.WindowSizeMin,
			WindowSizeMinP2pOnly:     w.WindowSizeMinP2pOnly,
			WindowSizeMax:            w.WindowSizeMax,
			WindowSizeHardMax:        w.WindowSizeHardMax,
			FixedWindowSize:          fixedWindowSize,
			WindowSizeReconnectScale: w.WindowSizeReconnectScale,
			KeepHealthiestCount:      w.KeepHealthiestCount,
			Ulimit:                   w.Ulimit,
		}
	}
	return &connect.PerformanceProfile{
		WindowType:            windowType,
		WindowSize:            windowSize,
		AllowDirect:           performanceProfile.AllowDirect,
		PostQuantumEncryption: performanceProfile.PostQuantumEncryption,
	}
}

// The initial performance profile of a hosted device of a network on the free
// plan: the stored profile with a fixed window held to at most windowSizeMax
// exits, the free device's whole window (proxy
// ProxyDeviceSettings.FreeQualityWindowSize and FreeSpeedWindowSize). A fixed
// window carries every flow alone, so without the bound a stored profile would
// size a free device past its plan. No profile, auto, and a fixed window
// already within the bound, such as a fixed ip's one exit, are returned as
// they are: the device sizes its auto windows for the plan itself.
// Nonpositive windowSizeMax changes nothing. The stored profile is not
// written; a bounded one is a copy.
func FreeProxyPerformanceProfile(performanceProfile *sdk.PerformanceProfile, windowSizeMax int) *sdk.PerformanceProfile {
	if performanceProfile == nil || windowSizeMax <= 0 {
		return performanceProfile
	}
	switch performanceProfile.WindowType {
	case sdk.WindowTypeQuality, sdk.WindowTypeSpeed:
	default:
		return performanceProfile
	}
	windowSize := performanceProfile.WindowSize
	// no size is connect's default fixed window, which holds one exit
	if windowSize == nil {
		return performanceProfile
	}
	if windowSize.WindowSizeMax <= windowSizeMax &&
		0 < windowSize.WindowSizeHardMax && windowSize.WindowSizeHardMax <= windowSizeMax {
		return performanceProfile
	}
	bounded := *windowSize
	bounded.WindowSizeMin = min(bounded.WindowSizeMin, windowSizeMax)
	bounded.WindowSizeMinP2pOnly = min(bounded.WindowSizeMinP2pOnly, windowSizeMax)
	bounded.WindowSizeMax = min(bounded.WindowSizeMax, windowSizeMax)
	// a nonpositive hard max is none
	if bounded.WindowSizeHardMax <= 0 || windowSizeMax < bounded.WindowSizeHardMax {
		bounded.WindowSizeHardMax = windowSizeMax
	}
	bounded.KeepHealthiestCount = min(bounded.KeepHealthiestCount, windowSizeMax)
	boundedProfile := *performanceProfile
	boundedProfile.WindowSize = &bounded
	return &boundedProfile
}

// Reads back the stored initial performance profile. Before auth-client refused
// them, a client could store a profile that connect refuses. Such a profile
// reads back in auto, keeping its direct and post-quantum choices, the way the
// sdk device reads back a saved one. The stored config is not rewritten.
func (self *ProxyDeviceConfig) normalizeStoredPerformanceProfile() {
	initialDeviceState := self.InitialDeviceState
	if initialDeviceState == nil {
		return
	}
	performanceProfile := initialDeviceState.PerformanceProfile
	err := validatePerformanceProfile(performanceProfile)
	if err == nil {
		return
	}
	proxyInvalidPerformanceProfilesStoredConfig.Inc()
	if glog.V(1) {
		glog.Infof("[proxy][%s]stored initial performance profile reads back in auto: %s\n", self.ProxyId, err)
	}
	initialDeviceState.PerformanceProfile = &sdk.PerformanceProfile{
		WindowType:            sdk.WindowTypeAuto,
		AllowDirect:           performanceProfile.AllowDirect,
		PostQuantumEncryption: performanceProfile.PostQuantumEncryption,
	}
}
