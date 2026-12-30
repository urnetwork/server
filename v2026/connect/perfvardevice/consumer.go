package perfvardevice

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"
)

// What both homes of the consumer share: the test's process and the program.

// The public SDK consumer of a page test, before its destination.
// An empty transportMode leaves the sdk's default, automatic, and
// postQuantumEncryption is as SetPostQuantumEncryption takes it.
func NewConsumerDevice(space *sdk.NetworkSpace, settings *sdk.DeviceLocalSettings, byJwt string, transportMode sdk.TransportMode, postQuantumEncryption *bool, discovery connect.NetworkProviderDiscovery,
	matches func(ip net.IP, port int, protocol connect.IpProtocol) bool, resolverSettings *connect.UpgradeMuxSettings) (*sdk.DeviceLocal, error) {
	settings.AllowProvider, settings.ProvideExtenderEnabled, settings.DefaultProvideExtender, settings.EnableRpc = true, false, false, false
	settings.DefaultProvideControlMode = sdk.ProvideControlModeNever
	settings.DefaultRouteLocal, settings.DefaultOffline, settings.DefaultTunnelStarted = false, false, true
	settings.ProviderDiscovery = discovery
	device, err := sdk.NewDeviceLocal(space, byJwt, "synthetic Fast consumer", "synthetic public SDK consumer", "perfvar", sdk.NewId(), settings)
	if err != nil {
		return nil, err
	}
	device.SetClientSecurityPolicyGenerator(func(ctx context.Context, stats *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy {
		return &OriginPolicy{SecurityPolicy: connect.DefaultSecurityPolicyWithStats(ctx, stats), Matches: matches}
	})
	if transportMode != "" {
		device.SetTransportSettings(&sdk.TransportSettings{Mode: transportMode})
	}
	device.SetProviderTransportSettings(&sdk.TransportSettings{Mode: sdk.TransportModeH1})
	device.SetRouteLocal(false)
	device.SetProvideMode(sdk.ProvideModeNone)
	device.SetProvidePaused(true)
	if err := SetPostQuantumEncryption(device, postQuantumEncryption); err != nil {
		device.Close()
		return nil, err
	}
	device.SetUpgradeMuxSettings(resolverSettings)
	return device, nil
}

// Switches a device's post-quantum encryption on or off. nil leaves it as the
// sdk starts such a device: on for an app, off for a hosted one. The rest of the
// profile stays the sdk's default either way.
func SetPostQuantumEncryption(device *sdk.DeviceLocal, postQuantumEncryption *bool) error {
	if postQuantumEncryption == nil {
		return nil
	}
	profile := sdk.DefaultPerformanceProfile()
	profile.PostQuantumEncryption = *postQuantumEncryption
	device.SetPerformanceProfile(profile)
	// a hosted device takes no on
	if hasPostQuantumEncryption(device) != *postQuantumEncryption {
		return fmt.Errorf("the device does not take post-quantum encryption %t", *postQuantumEncryption)
	}
	return nil
}

func hasPostQuantumEncryption(device *sdk.DeviceLocal) bool {
	profile := device.GetPerformanceProfile()
	return profile != nil && profile.PostQuantumEncryption
}

// What the device has of what a run's times depend on.
func DescribePhone(device *sdk.DeviceLocal) Phone {
	phone := Phone{TransportMode: device.GetTransportSettings().Mode, ExitCount: len(liveExits(device)), Encryption: "off"}
	if hasPostQuantumEncryption(device) {
		phone.Encryption = "on"
	}
	return phone
}

// The strategy settings of the consumer's network space, on its strategy's
// connections. The pause between new connections stays the app's.
func SpaceSettings(settings *connect.ClientStrategySettings, strategy *connect.ClientStrategy) *connect.ClientStrategySettings {
	settings.EnableResilient = false
	settings.ConnectSettings = *strategy.ConnectSettings()
	return settings
}

// Only fixture endpoint policy is added; every other path retains its default.
type OriginPolicy struct {
	connect.SecurityPolicy
	Matches func(ip net.IP, port int, protocol connect.IpProtocol) bool
}

func (self *OriginPolicy) matchesPath(path *connect.IpPath) bool {
	return path != nil && (self.Matches(path.SourceIp, path.SourcePort, path.Protocol) || self.Matches(path.DestinationIp, path.DestinationPort, path.Protocol))
}

// Either packet direction can name the owned origin; all other packets defer.
// An echo is dropped here: the provider's dialer owns its tcp and udp, and an
// echo would leave through a socket of the host.
func (self *OriginPolicy) InspectIngress(mode protocol.ProvideMode, path *connect.IpPath, packet []byte) (connect.SecurityPolicyResult, error) {
	if path != nil && path.Protocol == connect.IpProtocolIcmp {
		return connect.SecurityPolicyResultDrop, nil
	}
	if self.matchesPath(path) {
		return connect.SecurityPolicyResultAllow, nil
	}
	return self.SecurityPolicy.InspectIngress(mode, path, packet)
}

// The same exact destination set governs replies without changing base policy.
func (self *OriginPolicy) InspectEgress(mode protocol.ProvideMode, path *connect.IpPath, packet []byte) (connect.SecurityPolicyResult, error) {
	if self.matchesPath(path) {
		return connect.SecurityPolicyResultAllow, nil
	}
	return self.SecurityPolicy.InspectEgress(mode, path, packet)
}

// Each request owns the same authenticated context-bound API path as the SDK.
type ApiDiscovery struct {
	Strategy *connect.ClientStrategy
	ApiUrl   string
}

// No platform result, eligibility decision or credential is synthesized.
func (self *ApiDiscovery) FindProviders2(ctx context.Context, token string, args *connect.FindProviders2Args) (*connect.FindProviders2Result, error) {
	api := connect.NewBringYourApi(ctx, self.Strategy, self.ApiUrl)
	defer api.Close()
	api.SetByJwt(token)
	return api.FindProviders2SyncWithCtx(ctx, args)
}

// Named role pools constrain the real authenticated API query, not its results.
type PoolDiscovery struct {
	// the quality providers first, then the speed ones
	ProviderIds  []connect.Id
	QualityCount int
	Base         connect.NetworkProviderDiscovery
}

// Caller exclusions, scope, family and count survive the bounded fixture query.
func (self *PoolDiscovery) FindProviders2(ctx context.Context, token string, args *connect.FindProviders2Args) (*connect.FindProviders2Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if args == nil || token == "" {
		return nil, errors.New("synthetic Fast discovery lacks caller authority")
	}
	pool := self.ProviderIds[:self.QualityCount]
	if args.RankMode == "speed" {
		pool = self.ProviderIds[self.QualityCount:]
	} else if args.RankMode != "" && args.RankMode != "quality" {
		return nil, errors.New("synthetic Fast discovery rank mode is unsupported")
	}
	query := *args
	query.ExcludeClientIds = slices.Clone(args.ExcludeClientIds)
	query.ExcludeDestinations = make([][]connect.Id, len(args.ExcludeDestinations))
	for index, path := range args.ExcludeDestinations {
		query.ExcludeDestinations[index] = slices.Clone(path)
	}
	query.Specs = nil
	for _, spec := range args.Specs {
		if spec == nil || spec.LocationId != nil || spec.LocationGroupId != nil || !spec.BestAvailable && spec.ClientId == nil {
			return nil, errors.New("synthetic Fast discovery scope is unowned")
		}
		if spec.ClientId == nil {
			continue
		}
		if !slices.Contains(pool, *spec.ClientId) {
			return &connect.FindProviders2Result{Providers: []*connect.FindProvidersProvider{}}, nil
		}
		id := *spec.ClientId
		query.Specs = append(query.Specs, &connect.ProviderSpec{ClientId: &id})
	}
	if len(query.Specs) == 0 {
		for _, id := range pool {
			query.Specs = append(query.Specs, &connect.ProviderSpec{ClientId: &id})
		}
	}
	result, err := self.Base.FindProviders2(ctx, token, &query)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("synthetic Fast discovery lost actual API result")
	}
	for _, candidate := range result.Providers {
		if candidate == nil {
			return nil, errors.New("synthetic Fast discovery returned an empty provider")
		}
		if len(candidate.IntermediaryIds) != 0 {
			return nil, errors.New("synthetic Fast relay benchmark requires an actual one-hop provider result")
		}
		if !slices.Contains(pool, candidate.ClientId) {
			return nil, errors.New("synthetic Fast discovery returned an unowned provider")
		}
	}
	return result, nil
}
