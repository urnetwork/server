package perfvardevice

import (
	"context"
	"errors"
	"net"
	"slices"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"
)

// What both homes of the consumer share: the test's process and the program.

// The public SDK consumer of a page test, before its destination.
func NewConsumerDevice(space *sdk.NetworkSpace, settings *sdk.DeviceLocalSettings, byJwt string, discovery connect.NetworkProviderDiscovery,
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
	device.SetTransportSettings(&sdk.TransportSettings{Mode: sdk.TransportModeH1})
	device.SetProviderTransportSettings(&sdk.TransportSettings{Mode: sdk.TransportModeH1})
	device.SetRouteLocal(false)
	device.SetProvideMode(sdk.ProvideModeNone)
	device.SetProvidePaused(true)
	device.SetPerformanceProfile(&sdk.PerformanceProfile{WindowType: sdk.WindowTypeAuto, AllowDirect: false})
	device.SetUpgradeMuxSettings(resolverSettings)
	return device, nil
}

// The strategy settings of the consumer's network space, on its strategy's
// connections.
func SpaceSettings(settings *connect.ClientStrategySettings, strategy *connect.ClientStrategy) *connect.ClientStrategySettings {
	settings.EnableResilient = false
	settings.MinNextConnectDelay, settings.MaxNextConnectDelay = 0, 0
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
