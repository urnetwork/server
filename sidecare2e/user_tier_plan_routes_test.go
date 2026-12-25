//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-22's subnet route (INTEGRATION.md section 7.10): Sam's home server routes his LAN on a Community network and on
// a Pro one. Both networks run on one hosted bridge and exchange, each LAN is a loopback listener behind its own home
// server, and a route stands only after Sam approves it.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// One of Sam's networks: his home server with a LAN behind it, a laptop his policy lets in and a tablet it doesn't.
type userTierPlanRoute struct {
	world  *ItBridgeWorld
	home   *itBridgeTarget
	laptop *itBridgeDevice
	tablet *itBridgeDevice
	lan    netip.AddrPort
	rule   *sidecar.BridgeLedgerRule
}

// One network's settings for the case, its LAN at prefix.
func userTierPlanRouteSettings(name string, prefix netip.Prefix, seed uint64) *ItBridgeSettings {
	settings := DefaultItBridgeSettings()
	settings.Seed = seed
	settings.NetworkName = name
	settings.DeviceNamePrefix = name + "-"
	settings.SubnetCount = 1
	settings.SubnetPrefixes = []netip.Prefix{prefix}
	settings.SubnetBits = prefix.Bits()
	settings.CampusPrefix = netip.Prefix{}
	settings.ClientCount = 2
	settings.ForwardCount = 0
	settings.ForwardHostCount = 0
	return settings
}

// Sam's Community network with a home LAN at prefix, on a world of its own: each network it makes starts on Community.
func newUserTierPlanRoute(t testing.TB, closing *caseClose, name string, prefix netip.Prefix) *userTierPlanRoute {
	t.Helper()
	settings := userTierPlanRouteSettings(name, prefix, 22)
	settings.World = DefaultWorldSettings()
	closing.join(settings.World)
	settings.World.NetworkCount = 0
	settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.World.T3 = sidecart3.DefaultT3WorldSettings()
	settings.World.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	settings.World.T3.FollowerBridgeBodyJudge = true
	settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	world := NewItBridgeWorld(t, settings)
	// before the environment's stores go, which the world still reads as it closes
	userVariantCleanup(t, world.world.Close)
	userVariantCleanup(t, worldRunConfigLogEffects(world.world.T3().Context()))
	return readUserTierPlanRoute(t, world)
}

// Sam's Pro network beside this one, with a home LAN of its own at prefix.
func (self *userTierPlanRoute) newPro(t testing.TB, name string, prefix netip.Prefix) *userTierPlanRoute {
	t.Helper()
	settings := userTierPlanRouteSettings(name, prefix, 23)
	settings.Pro = true
	return readUserTierPlanRoute(t, self.world.AddPeer(t, settings))
}

// The home server, its LAN and the two clients of a bridge world.
func readUserTierPlanRoute(t testing.TB, world *ItBridgeWorld) *userTierPlanRoute {
	t.Helper()
	home := world.subnets[0]
	userVariantCleanup(t, world.Close)
	userVariantCleanup(t, home.device.filer.Register())
	return &userTierPlanRoute{
		world: world, home: home, laptop: world.clients[0], tablet: world.clients[1],
		lan: netip.AddrPortFrom(home.prefix.Addr().Next(), world.settings.SubnetServicePort),
	}
}

// Holds the network's tier as the database has it.
func (self *userTierPlanRoute) checkTier(t testing.TB, ctx context.Context, want model.NetworkTier) {
	t.Helper()
	if tier := model.NetworkTierOfFresh(ctx, self.world.network.NetworkId); tier != want {
		t.Fatalf("%s is on %s, not %s", self.world.settings.NetworkName, tier, want)
	}
}

// Sam lets his laptop reach one address of the LAN through the home server, and approves the route it asks for.
func (self *userTierPlanRoute) expose(t testing.TB, ctx context.Context) {
	t.Helper()
	selector := func(device *itBridgeDevice) string { return "sidecar:" + device.SidecarId().String() }
	policy, err := json.Marshal(map[string]any{"grants": []map[string]any{{
		"src": []string{selector(self.laptop)}, "dst": []string{"ip:" + netip.PrefixFrom(self.lan.Addr(), self.lan.Addr().BitLen()).String()},
		"via": []string{selector(self.home.device)}, "allow": []string{"route"}, "ip": []string{fmt.Sprintf("tcp:%d", self.lan.Port())},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.world.saveDocument(ctx, string(policy), nil); err != nil {
		self.world.FailProgress(t, "save the home LAN's policy", err, nil)
	}
	if err := self.world.awaitDocument(ctx); err != nil {
		self.world.FailProgress(t, "read the home LAN's policy", err, nil)
	}
	if err := self.world.AwaitAdopted(ctx, self.world.tip()); err != nil {
		self.world.FailProgress(t, "adopt the home LAN's policy", err, nil)
	}
	request := &sidecar.BridgeRouteRequest{Prefixes: []netip.Prefix{self.home.prefix}}
	self.rule = approveNet2Route(t, ctx, self.world, self.home, request, func() { self.checkDenied(t, ctx, "before Sam's approval", self.laptop) }, false)
	awaitNet2Links(t, ctx, self.world, self.laptop, self.home.prefix, self.rule.RuleId)
}

// A new flow from the laptop reaches the LAN, the tablet's doesn't.
func (self *userTierPlanRoute) check(t testing.TB, ctx context.Context) {
	t.Helper()
	connection := openNet2Lan(t, ctx, self.world, self.laptop, self.lan)
	defer connection.conn.Close()
	connection.replyFrom(t, self.home)
	self.checkDenied(t, ctx, "a device the policy leaves out", self.tablet)
}

// Holds that the client does not reach the LAN.
func (self *userTierPlanRoute) checkDenied(t testing.TB, ctx context.Context, phase string, client *itBridgeDevice) {
	t.Helper()
	before := len(self.home.service.Arrivals())
	attempt := self.world.AttemptAt(ctx, phase, client, self.home, "tcp", self.lan, false)
	if attempt.Reached || len(self.home.service.Arrivals()) != before {
		t.Fatalf("%s on %s reached the LAN", phase, self.world.settings.NetworkName)
	}
}

// In a chaos run, the LAN's server stops and comes back: its laptop is refused meanwhile, and reaches it after.
func (self *userTierPlanRoute) outage(t testing.TB, ctx context.Context, run *userTierStorageQualification) {
	t.Helper()
	if run == nil || !run.chaos {
		return
	}
	loopback := self.home.service.TcpAddress()
	if err := self.home.service.stopNet2TcpListener(); err != nil {
		t.Fatalf("stop the LAN's server: %v", err)
	}
	dialCtx, cancel := context.WithTimeout(ctx, self.world.settings.AttemptTimeout)
	conn, err := self.laptop.currentWire().DialTcp(dialCtx, self.lan)
	cancel()
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Fatal("the laptop reached a LAN server that is stopped")
	}
	if err := self.home.service.startNet2TcpListener(loopback); err != nil {
		t.Fatalf("start the LAN's server again: %v", err)
	}
	run.faults++
}

// See the file's comment.
func runUserTier22Routes(t testing.TB, closing *caseClose, run *userTierStorageQualification) {
	t.Helper()
	community := newUserTierPlanRoute(t, closing, "sam-home", netip.MustParsePrefix("192.0.2.0/24"))
	pro := community.newPro(t, "sam-pro", netip.MustParsePrefix("198.51.100.0/24"))
	ctx, cancel := community.world.world.StepContext(t.Context(), community.world.world.HostsSettings().CaseTimeout)
	defer cancel()
	community.checkTier(t, ctx, model.NetworkTierFree)
	pro.checkTier(t, ctx, model.NetworkTierPro)
	closing.tierNote(ctx, t, community.world.network)

	for _, network := range []*userTierPlanRoute{community, pro} {
		network.expose(t, ctx)
		network.outage(t, ctx, run)
		network.check(t, ctx)
	}

	// Sam's Pro ends, and the pass past its fourteen days of grace finds nothing about routing to hold back
	gate, closeGate, err := pro.world.world.T3().AddGate("tier22-routes")
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	if err := gate.AwaitVersion(ctx, sidecar.Id(pro.world.network.NetworkId), pro.world.tip()); err != nil {
		t.Fatal(err)
	}
	defer installUserHome8PublishedNames(gate, pro.world.network.NetworkId, pro.world.tip())()
	now := server.NowUtc()
	if err := worldEndQuotaProBalance(ctx, pro.world.network.NetworkId, now.Add(-20*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// the pass looks at both his networks, whose signed policies it reads, and finds nothing to do for either
	if result, err := model.ApplyNetworkDowngrades(ctx, now, nil); err != nil || result != (model.ApplyNetworkDowngradesResult{LookedCount: 2}) {
		t.Fatalf("apply Sam's step down to Community: %+v, %v", result, err)
	}
	pro.checkTier(t, ctx, model.NetworkTierFree)
	pro.check(t, ctx)
	closing.finish(ctx, t)
}
