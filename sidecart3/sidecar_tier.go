package sidecart3

// The sidecar tier of every T3 Net (sidecartest's NetSettings.Sidecars, net_sidecars.go; TEST-M1-08, QD-1880): a Net's
// sidecars, auth keys and admission network through server's api and exchange, so a row that adds sidecars runs on T3
// from the builder that runs it on T2 (run.go's rule), as FS-98's and FS-124's CLI rows and the cloud rows do.
//
//   - At the Net's first sidecar or key the tier makes a T3World on the Net (NewT3WorldOn): T3Api with what api's
//     process installs over its gate cache, oauth's issuer and keys, WARP_DOMAIN, sidecar.yml and pro.yml's sidecar
//     limits, its sidecars on the Net's own platform, server's exchange, so they and the Net's clients reach each
//     other. The world closes with the tier, which the Net closes after its sidecars and before its engines and host.
//   - FillSidecarSettings points a sidecar's api, auth and service urls at T3Api and its client generations at server's
//     exchange (t3SidecarPlatform), as StartT3Sidecar does. Its clock stays the Net's, so what it signs and schedules
//     runs on the schedule's time, as on T2.
//   - NewAuthKey makes the schedule's network in the world at its first key (AddNetworkWithId: in preview_networks,
//     funded, in each gated service's gate), marks its log as one our servers hold, as api does before a network's
//     first base (T3Network.HoldLog), since the schedule's log is on server's sequencer, and mints the owner's key
//     through POST /network/auth-keys with the asked lifetime and uses, as `ur network auth-key` does. While the tier is open server judges every auth key's lifetime
//     on the Net's clock (model.Testing_SetAuthKeyClock), so a schedule that moves its clock past a key's lifetime sees
//     server refuse it, as T2's FakeApi does (FS-143's lapse clause), and every DPoP proof's iat there too
//     (session.Testing_SetDpopClock), since the tier's sidecars date their proofs on the Net's clock, so a refresh, a
//     service token's exchange or an auth-client mint is held to §7.4's window on the schedule's time, as on T2.
//   - RouteConfigLog puts the routed network's AdmissionApi, server's sequencer on T3 (config_log.go's
//     ModelSequencer), in api's place (model.SetConfigLogSequencer), so what a sidecar posts to POST
//     /network/config/delta goes through api's route and its checks to the sequencer the network's readers read. api's
//     sequencer is process-wide, so one log at a time: a second network routed to another api while one is routed is
//     refused. Ending the last route puts the world's own sequencer back.
//
// What it does not carry, each refused rather than faked: a tagged or ephemeral key (FakeApiAuthKeyArgs.Tagged,
// Ephemeral), which needs a tag the network's log owns, and an AdmissionApi that is not server's sequencer. What stays
// on real time: the tokens server mints (their iat and exp), and the stores' ttls, so a sidecar's refresh schedule,
// read against a token's exp on the Net's clock, does not follow a schedule's moves as T2's FakeApi's tokens do; and a
// T3Sidecar of the bound world, on real time, dates its proofs where the installed clock refuses them, so a test that
// needs one adds it to a world of its own (NewT3World).
//
// The tier is safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What a Net's sidecar tier runs with.
type SidecarTierSettings struct {
	// The world bound to the Net. Its Net is unread: the tier's world is on the Net that asked. nil:
	// DefaultT3WorldSettings, made when the tier is, since those name a Net's settings and so these.
	World *T3WorldSettings
	// How long an auth key lives when a schedule names no lifetime: an hour, as sidecartest's FakeApi.
	DefaultAuthKeyLifetime time.Duration
	// How long each admin token the tier's admin command runner mints lives (cloud.go), on real time: a minute, since
	// the runner sends its one command at once, well inside §7.8's hour.
	AdminTokenDuration time.Duration
	// How many times the tier's admin command runner sends a command again, with the same token and a fresh proof,
	// after a 5xx answer or none (cloud.go): once, which §7.8's replay answers with the first use's stored result.
	AdminCommandRetryCount int
	// The address each tier's requests come from, T3SidecarSettings.RemoteAddr of its world, with the process's count
	// of tiers in place of %x: one IPv6 documentation /48 (RFC 3849) a Net, so each Net's devices are callers of their
	// own to server's per-address limits, which bucket a /56, as each run of a row is a world of its own. A fault rule
	// runs a row on a fresh Net per seed, and the 100 nightly seeds of a row with two sidecars would otherwise pass
	// enrollment's 120 a caller address in 10 minutes. Empty keeps the world's own address.
	CallerAddressFormat string
}

func DefaultSidecarTierSettings() *SidecarTierSettings {
	return &SidecarTierSettings{
		DefaultAuthKeyLifetime: time.Hour,
		AdminTokenDuration:     time.Minute,
		AdminCommandRetryCount: 1,
		CallerAddressFormat:    "[2001:db8:%x::1]:4000",
	}
}

// How many tiers this process made, each taking the next caller address (SidecarTierSettings.CallerAddressFormat).
var sidecarTierCallers atomic.Uint64

// The world settings of one tier: settings.World's, or the defaults, with the tier's own caller address.
func (self *SidecarTierSettings) worldSettings() *T3WorldSettings {
	worldSettings := DefaultT3WorldSettings()
	if self.World != nil {
		copied := *self.World
		worldSettings = &copied
	}
	sidecarSettings := DefaultT3SidecarSettings()
	if worldSettings.Sidecar != nil {
		copied := *worldSettings.Sidecar
		sidecarSettings = &copied
	}
	if self.CallerAddressFormat != "" {
		// a /48 of 2001:db8::/32 for each of the first 65536 tiers
		sidecarSettings.RemoteAddr = fmt.Sprintf(self.CallerAddressFormat, sidecarTierCallers.Add(1)%0x10000)
	}
	worldSettings.Sidecar = sidecarSettings
	return worldSettings
}

// What a sidecar tier puts in api's place for a routed network: server's sequencer (config_log.go's configLogApi).
type modelSequencerApi interface {
	ModelSequencer() *model.ConfigLogSequencer
}

// One Net's tier.
type sidecarTier struct {
	t        testing.TB
	net      *sidecartest.Net
	settings *SidecarTierSettings
	world    *T3World
	// puts server's own auth key clock back
	popAuthKeyClock func()
	// puts server's own DPoP clock back
	popDpopClock func()

	stateLock sync.Mutex
	networks  map[sidecar.Id]*T3Network
	// the routed networks and the one sequencer they share
	routes         map[sidecar.Id]bool
	routeSequencer *model.ConfigLogSequencer
	// api's sequencer before the first route, which ending the last puts back
	worldSequencer *model.ConfigLogSequencer
	closed         bool
}

// The tier of net, as NetSettings.Sidecars builds it at the Net's first sidecar or key. settings nil takes the defaults.
func newSidecarTier(t testing.TB, net *sidecartest.Net, settings *SidecarTierSettings) (sidecartest.NetSidecarTier, error) {
	if settings == nil {
		settings = DefaultSidecarTierSettings()
	}
	world, err := NewT3WorldOn(t, net, settings.worldSettings())
	if err != nil {
		return nil, fmt.Errorf("the sidecar tier's world: %w", err)
	}
	clock := net.Clock()
	self := &sidecarTier{
		t:               t,
		net:             net,
		settings:        settings,
		world:           world,
		popAuthKeyClock: model.Testing_SetAuthKeyClock(clock.Now),
		popDpopClock:    session.Testing_SetDpopClock(clock.Now),
		networks:        map[sidecar.Id]*T3Network{},
		routes:          map[sidecar.Id]bool{},
	}
	sidecarTiers.Store(net, self)
	return self, nil
}

// The world bound to the Net, nil before the Net's first sidecar or key: what a T3 test that needs more of server than
// the seam gives reaches, as the cloud rows' minter on the admin command does (T75).
func SidecarTierWorld(net *sidecartest.Net) *T3World {
	tier, ok := sidecarTiers.Load(net)
	if !ok {
		return nil
	}
	return tier.(*sidecarTier).world
}

// Each open Net's tier, for SidecarTierWorld.
var sidecarTiers sync.Map

// sidecartest.NetSidecarTier.FillSidecarSettings. See the file's header.
func (self *sidecarTier) FillSidecarSettings(name string, settings *sidecar.SidecarSettings) error {
	if self.isClosed() {
		return errors.New("the sidecar tier has closed")
	}
	api := self.world.api
	apiSettings := api.settings
	settings.ApiUrl = apiSettings.ApiOrigin
	settings.AuthUrl = apiSettings.authOrigin()
	settings.PlatformUrl = self.world.exchange.platform.platformUrl
	settings.EvsUrl = api.ServiceOrigin("evs")
	settings.GkmUrl = api.ServiceOrigin("gkm")
	settings.SocketsUrl = api.ServiceOrigin("sockets")
	settings.DnsUrl = api.ServiceOrigin("dns")
	settings.Connect.Platform = self.world.Platform()
	return nil
}

// sidecartest.NetSidecarTier.NewAuthKey. See the file's header.
func (self *sidecarTier) NewAuthKey(ctx context.Context, args *sidecartest.FakeApiAuthKeyArgs) (string, error) {
	if args == nil || args.NetworkId == (sidecar.Id{}) {
		return "", errors.New("an auth key names its network")
	}
	if args.Tagged || args.Ephemeral {
		return "", errors.New("the sidecar tier mints no tagged or ephemeral key: either needs a tag the network's log owns, which no schedule's network holds here")
	}
	network, err := self.network(ctx, args.NetworkId)
	if err != nil {
		return "", err
	}
	lifetime := args.Timeout
	if lifetime <= 0 {
		lifetime = self.settings.DefaultAuthKeyLifetime
	}
	uses := max(args.UseCount, 1)
	return network.OwnerAuthKey(ctx, lifetime, uses)
}

// The world's network of networkId, made at the first call.
func (self *sidecarTier) network(ctx context.Context, networkId sidecar.Id) (*T3Network, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return nil, errors.New("the sidecar tier has closed")
	}
	if network := self.networks[networkId]; network != nil {
		return network, nil
	}
	name := fmt.Sprintf("tier%d", len(self.networks))
	network, err := self.world.AddNetworkWithId(ctx, server.Id(networkId), name)
	if err != nil {
		return nil, fmt.Errorf("the sidecar tier made no network %s: %w", networkId, err)
	}
	// before the first device reads its limits: they'd say that the log is on the network's own storage, and no
	// sidecar of a schedule runs one, so nothing it signs would find the log
	if err := network.HoldLog(ctx); err != nil {
		return nil, err
	}
	self.networks[networkId] = network
	return network, nil
}

// sidecartest.NetSidecarTier.RouteConfigLog. See the file's header.
func (self *sidecarTier) RouteConfigLog(networkId sidecar.Id, api sidecartest.AdmissionApi) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		if api == nil {
			return nil
		}
		return errors.New("the sidecar tier has closed")
	}
	if api == nil {
		if !self.routes[networkId] {
			return nil
		}
		delete(self.routes, networkId)
		if len(self.routes) == 0 {
			model.SetConfigLogSequencer(self.worldSequencer)
			self.routeSequencer, self.worldSequencer = nil, nil
		}
		return nil
	}
	modelApi, ok := api.(modelSequencerApi)
	if !ok {
		return fmt.Errorf("network %s's log is on %T, which is not server's sequencer, so server's api cannot take its sidecars' statements", networkId, api)
	}
	sequencer := modelApi.ModelSequencer()
	if self.routeSequencer != nil && self.routeSequencer != sequencer {
		routed := []string{}
		for routedId := range self.routes {
			routed = append(routed, routedId.String())
		}
		return fmt.Errorf("api's sequencer is process-wide and holds network %s's log already, so network %s's cannot go there too", strings.Join(routed, ", "), networkId)
	}
	if self.routeSequencer == nil {
		self.worldSequencer, _ = model.CurrentConfigLogSequencer()
		self.routeSequencer = sequencer
		model.SetConfigLogSequencer(sequencer)
	}
	self.routes[networkId] = true
	return nil
}

func (self *sidecarTier) isClosed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.closed
}

// sidecartest.NetSidecarTier.Close: ends every route, the world and its installs, and puts server's auth key and DPoP
// clocks back. The Net has closed every sidecar it started first.
func (self *sidecarTier) Close() {
	if !self.closeRoutes() {
		return
	}
	sidecarTiers.Delete(self.net)
	self.world.Close()
	self.popDpopClock()
	self.popAuthKeyClock()
}

// Marks the tier closed and ends every route, putting the world's sequencer back in api's place: false when it had
// closed already.
func (self *sidecarTier) closeRoutes() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return false
	}
	self.closed = true
	if self.routeSequencer != nil {
		model.SetConfigLogSequencer(self.worldSequencer)
		self.routeSequencer, self.worldSequencer = nil, nil
		clear(self.routes)
	}
	return true
}
