//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/connect"
	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

const (
	userNet5Zone       = "discovery.net5.test"
	userNet5Host       = "net5-lan-host"
	userNet5Phone      = "net5-phone"
	userNet5Service    = "_remotepairing._tcp"
	userNet5Control    = "FixtureControl"
	userNet5QuicAlpn   = "net5-fixture"
	userNet5WatchBound = 8 * time.Second
)

// The platform gatherer feeds synthetic phone records at the S8 watch seam.
// The SDK discovery calls, watch exchange, private resolver and TUN traffic
// then use the ordinary bridge and generation paths.
func TestE2eUserNet5(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserNet5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newCaseClose(t, "NET-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		var upstreamQueries atomic.Int64
		settings := DefaultItBridgeSettings()
		settings.Seed = 5
		if qualification != nil {
			settings.Seed = qualification.seed
		}
		settings.NetworkName = "private-phone-discovery"
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 0
		settings.ForwardHostCount = 1
		settings.ClientCount = 2
		settings.EchoGrantModulus = 1
		settings.Wire.NameZones = []string{userNet5Zone}
		settings.Wire.Bridge = func(settings *device.BridgeSettings) {
			settings.ResolverUpstream = func(context.Context, []byte) ([]byte, error) {
				upstreamQueries.Add(1)
				return nil, errors.New("private DNS-SD query reached upstream")
			}
		}
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		// Each bridge fixture follower must open the sealed filing and verify the owner's approval.
		settings.World.T3.FollowerBridgeBodyJudge = true
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings.World)

		world := NewItBridgeWorld(t, settings)
		defer world.world.Close()
		defer world.Close()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()

		host, viewer, outside := world.hosts[0], world.clients[0], world.clients[1]
		// The owner's device reads the log to the end. It is heard between the saves, before it lets the old entries go.
		reader := world.owner.t3.Follower().Client()
		hearUserNetLog(ctx, t, closing, reader)
		// What the phone calls itself goes from A to B alone, and through no service of URnetwork's in the clear.
		closing.Plant(world.world.T3().Net().Capture(), "the phone's name", "FixturePhone")
		resolver := net1AddressAt(world.block, 53)
		lanAddress := netip.MustParseAddr("192.0.2.22")
		lanPrefix := netip.PrefixFrom(lanAddress, 32)
		control := newUserNet5Service(t, "NET-5 phone negotiation")
		controlPort := control.TcpAddress().Port()
		host.dialer.AddSubnet(lanPrefix, controlPort, control)
		host.dialer.AddTarget("tcp", control)

		names, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{
			Names: []*protocol.ConfigName{{SidecarId: host.SidecarId().Bytes(), Name: userNet5Host}},
		})
		if err != nil {
			t.Fatal(err)
		}
		writer := &itBridgeHeadWriter{world: world, device: world.owner}
		if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, names)
		}); err != nil {
			world.FailProgress(t, "name the discovery host", err, nil)
		}
		hearUserNetLog(ctx, t, closing, reader)

		// Keep this unrelated port's named row when removing broad access.
		retainedPort := uint16(1)
		viewerSelector, hostSelector := "sidecar:"+viewer.SidecarId().String(), "sidecar:"+host.SidecarId().String()
		routeGrant := func(name string) map[string]any {
			return map[string]any{
				"id": name, "src": []string{viewerSelector}, "dst": []string{"ip:" + lanPrefix.String()},
				"via": []string{hostSelector}, "allow": []string{"route"},
			}
		}
		retainedRoute := routeGrant("net5 retained route")
		retainedRoute["ip"] = []string{fmt.Sprintf("tcp:%d", retainedPort)}
		allPorts := routeGrant("net5 phone session ports")
		savePolicy := func(phoneRoutes ...map[string]any) {
			t.Helper()
			grants := append([]map[string]any{{
				"id": "net5 independent host listing", "src": []string{viewerSelector}, "dst": []string{hostSelector},
				"allow": []string{"dial"}, "ip": []string{fmt.Sprintf("tcp:%d", controlPort)},
			}}, phoneRoutes...)
			source, err := json.Marshal(map[string]any{"grants": grants})
			if err != nil {
				t.Fatal(err)
			}
			if err := world.saveDocument(ctx, string(source), nil); err != nil {
				world.FailProgress(t, "save scoped phone reach", err, nil)
			}
			if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
				world.FailProgress(t, "adopt scoped phone reach", err, nil)
			}
			hearUserNetLog(ctx, t, closing, reader)
		}
		savePolicy()

		gatherer := make(itBridgeDiscoveryGatherer, 1)
		publish := func(name, revision string) {
			t.Helper()
			expiry := time.Now().Add(5 * time.Minute)
			var records []*sidecar.BridgeDiscoveryGathered
			// A stock full run can remove just the synthetic phone snapshot.
			// The independent host listing remains in the gatherer's snapshot.
			if name != "" {
				records = []*sidecar.BridgeDiscoveryGathered{
					{
						Name: name, Service: userNet5Service, Port: controlPort, HostName: userNet5Phone + ".local.",
						Addresses: []netip.Addr{lanAddress}, Txt: userNet5Txt("revision=" + revision), Expires: expiry,
					},
					{
						Name: name, Service: "_device-info._tcp", Port: controlPort, HostName: userNet5Phone + ".local.",
						Addresses: []netip.Addr{lanAddress}, Txt: userNet5Txt("model=SyntheticPhone"), Expires: expiry,
					},
				}
			}
			records = append(records, &sidecar.BridgeDiscoveryGathered{
				Name: userNet5Control, Service: userNet5Service, Port: controlPort, HostName: userNet5Host + ".local.",
				Addresses: []netip.Addr{lanAddress}, Own: true, Expires: expiry,
			})
			select {
			case gatherer <- records:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		publish("FixturePhone", "1")

		// Register A's filing lookups for approval spending and recovery,
		// as the stock daemon does when it attaches bridge discovery.
		removeHostRules := sync.OnceFunc(host.filer.Register())
		defer removeHostRules()
		hostDiscovery, removeHost := attachUserNet5Discovery(t, host, gatherer)
		defer removeHost()
		hostSdk := userNet5Sdk(t, ctx, host, func() *sidecar.BridgeDiscoveryComponent { return hostDiscovery })
		var viewerDiscovery atomic.Pointer[sidecar.BridgeDiscoveryComponent]
		discovery, removeViewer := attachUserNet5Discovery(t, viewer, nil)
		defer removeViewer()
		viewerDiscovery.Store(discovery)
		viewerSdk := userNet5Sdk(t, ctx, viewer, viewerDiscovery.Load)
		outsideDiscovery, removeOutside := attachUserNet5Discovery(t, outside, nil)
		defer removeOutside()
		outsideSdk := userNet5Sdk(t, ctx, outside, func() *sidecar.BridgeDiscoveryComponent { return outsideDiscovery })

		// The same devices at a terminal, by the stock `ur`.
		hostUr := userNet5Terminal(t, ctx, host, func() *sidecar.BridgeDiscoveryComponent { return hostDiscovery })
		viewerUr := userNet5Terminal(t, ctx, viewer, viewerDiscovery.Load)

		awaitUserNet5Lan(t, ctx, hostSdk, func(phone *sidecar.DaemonBridgeLanDevice) bool {
			return phone.Address == lanAddress.String() && phone.Name == "FixturePhone" && phone.Model == "SyntheticPhone" && phone.Share == ""
		})
		// The two devices meet first, which a watch's own round trip leaves out.
		if err := registerNet6Rpc(t, ctx, viewer, nil).EnsureHello(ctx, host.t3.Sidecar().Identity().ClientId); err != nil {
			t.Fatalf("B reaches A: %v", err)
		}
		defer func() {
			if t.Failed() {
				if component := viewerDiscovery.Load(); component != nil {
					for _, instance := range component.View() {
						t.Logf("B's view: %+v", instance)
					}
				}
				if wire := viewer.currentWire(); wire != nil {
					t.Logf("B's routes: %+v", wire.bridge.DiscoveryRoutes())
				}
			}
		}()
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)

		state := userNet5Share(t, ctx, hostSdk)
		idText, pending := strings.CutPrefix(state, "approval_pending:")
		if !pending {
			t.Fatalf("the share must wait for a signed decision without a standing route: %q", state)
		}
		approvalId, err := sidecar.ParseId(idText)
		if err != nil {
			t.Fatal(err)
		}
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		approveUserNet5Share(t, ctx, world, host, approvalId, lanPrefix)

		shared := func(approvalId sidecar.Id) *sidecar.DaemonBridgeLanDevice {
			t.Helper()
			phone := awaitUserNet5Lan(t, ctx, hostSdk, func(phone *sidecar.DaemonBridgeLanDevice) bool {
				return phone.Share == "active" && phone.RuleId != ""
			})
			ruleId, err := hex.DecodeString(phone.RuleId)
			if err != nil {
				t.Fatal(err)
			}
			rule, err := world.awaitRule(ctx, host, ruleId, false)
			if err != nil {
				world.FailProgress(t, "observe the phone's filed route", err, nil)
			}
			if rule.Owner != host.SidecarId() || rule.Route == nil || rule.Withdrawn != nil ||
				rule.ApprovalId != approvalId || rule.Standing != (approvalId == (sidecar.Id{})) {
				t.Fatalf("A's signed route did not hold the expected approval %s and live filing: %+v", approvalId, rule)
			}
			prefixes := rule.Route.GetPrefixes()
			if len(prefixes) != 1 || !bridgeWirePrefixIs(prefixes[0], lanPrefix) {
				t.Fatalf("A's signed share route holds %v, want only %s", prefixes, lanPrefix)
			}
			if approvalId != (sidecar.Id{}) {
				if rule.ApprovalUses != 1 {
					t.Fatalf("the phone route has %d approved uses, want one", rule.ApprovalUses)
				}
				first := netip.PrefixFrom(net1AddressAt(world.block, 0x8001), 32)
				if exposed := rule.Route.GetExposedPrefix(); !bridgeWirePrefixIs(exposed, first) {
					t.Fatalf("the first signed remap in the empty upper pool is %s, want usable %s", bridgeWirePrefix(exposed), first)
				}
			}
			if err := world.AwaitAdopted(ctx, rule.NewestAt); err != nil {
				world.FailProgress(t, "adopt the phone's signed route", err, nil)
			}
			if approvalId != (sidecar.Id{}) {
				t.Logf("the bridge peers adopted the phone's single-use approved route for %s at config position %d", lanPrefix, rule.NewestAt)
			}
			return phone
		}

		checkPhone := func(phone *sidecar.DaemonBridgeLanDevice, name, revision string) netip.AddrPort {
			t.Helper()
			address, err := netip.ParseAddr(phone.SharedAddress)
			if err != nil || address == lanAddress || !world.block.Contains(address) {
				t.Fatalf("A reported an invalid exposed share address %q", phone.SharedAddress)
			}
			expected := netip.AddrPortFrom(address, controlPort)
			hostBridge := host.currentWire().bridge
			if !hostBridge.DiscoveryReach(connect.Id(viewer.SidecarId()), expected, connect.IpProtocolTcp) ||
				hostBridge.DiscoveryReach(connect.Id(outside.SidecarId()), expected, connect.IpProtocolTcp) {
				t.Fatal("the adopted host policy must let only B reach the advertised phone service")
			}
			net1AwaitTarget(t, ctx, world, viewer, host, address)
			awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control, name)
			endpoint := checkUserNet5Resolution(t, ctx, viewer, resolver, name, revision)
			if endpoint != expected {
				t.Fatalf("resolved endpoint %s disagrees with the signed share at %s", endpoint, expected)
			}
			assertUserNet5SdkListing(t, ctx, viewerSdk, host.SidecarId(), name, endpoint)
			awaitUserNet5Browse(t, ctx, outside, resolver)
			if reply := userNet5List(t, ctx, outsideSdk); len(reply.Remote) != 0 {
				t.Fatalf("C's SDK exposed a remote host or instance: %+v", reply.Remote)
			}
			return endpoint
		}

		if state := userNet5Share(t, ctx, hostSdk); state != "active" {
			t.Fatalf("the confirmed share returned %q", state)
		}
		phone := shared(approvalId)
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		savePolicy(retainedRoute, allPorts)
		ruleIdText := phone.RuleId
		phone = awaitUserNet5Lan(t, ctx, hostSdk, func(phone *sidecar.DaemonBridgeLanDevice) bool {
			return phone.Share == "active" && phone.RuleId == ruleIdText && phone.SharedAddress != "" && !phone.RouteClosed
		})
		firstEndpoint := checkPhone(phone, "FixturePhone", "1")
		listed := userNet5Words(t, ctx, viewerUr, "bridge", "devices")
		if !strings.Contains(listed, "host       "+userNet5Host+"\n") ||
			!strings.Contains(listed, fmt.Sprintf("           FixturePhone %s %s\n", userNet5Service, firstEndpoint)) {
			t.Fatalf("ur bridge devices on B lists no phone:\n%s", listed)
		}
		showUserNet(closing, "B", "ur bridge devices", listed, "FixturePhone "+userNet5Service, firstEndpoint.String())
		firstPorts := runUserNet5Session(t, ctx, host, viewer, lanPrefix, control, firstEndpoint, "first")
		if qualification != nil {
			t.Log("NET-5 verified the first negotiated TCP and QUIC sessions")
		}
		checkScheduledResponder := func(checkpoint userNet5Checkpoint, name, revision string, endpoint netip.AddrPort) {
			t.Helper()
			if qualification == nil || qualification.checkpoint != checkpoint {
				return
			}
			qualification.checkResponder(t, ctx, world, host, viewer, viewerSdk, resolver, phone, name, revision, endpoint, publish, checkPhone)
		}
		checkScheduledResponder(userNet5FirstSession, "FixturePhone", "1", firstEndpoint)

		hide := "FixturePhone." + userNet5Service
		userNet5Words(t, ctx, hostUr, "bridge", "discovery", "hide", hide)
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		s12SdkResult(ctx, t, "unhide the pairing record", func(callback sdk.SidecarResultCallback) {
			hostSdk.Set(sdk.SidecarDiscoveryUnhide, hide, callback)
		})
		checkPhone(phone, "FixturePhone", "1")

		savePolicy(retainedRoute)
		narrowed := awaitUserNet5Lan(t, ctx, hostSdk, func(phone *sidecar.DaemonBridgeLanDevice) bool {
			return phone.Share == "active" && slices.Equal(phone.RoutePorts, []string{fmt.Sprintf("tcp:%d", retainedPort)})
		})
		if narrowed.RuleId != phone.RuleId || narrowed.SharedAddress != phone.SharedAddress {
			t.Fatal("the narrowing must leave the same share while withholding its pairing port")
		}
		hostBridge := host.currentWire().bridge
		viewerId := connect.Id(viewer.SidecarId())
		retained := netip.AddrPortFrom(firstEndpoint.Addr(), retainedPort)
		if hostBridge.DiscoveryReach(viewerId, firstEndpoint, connect.IpProtocolTcp) ||
			!hostBridge.DiscoveryReach(viewerId, retained, connect.IpProtocolTcp) {
			t.Fatal("B's reach must keep the unrelated port while removing the advertised pairing port")
		}
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		savePolicy(retainedRoute, allPorts)
		checkPhone(phone, "FixturePhone", "1")
		if qualification != nil {
			t.Log("NET-5 verified the listing after restoring the broad signed route policy")
		}
		checkScheduledResponder(userNet5PolicyRestored, "FixturePhone", "1", firstEndpoint)

		publish("FixturePhoneV2", "2")
		checkPhone(phone, "FixturePhoneV2", "2")
		viewerDiscovery.Store(nil)
		removeViewer()
		viewer.stopWire()
		if viewer.currentWire() != nil {
			t.Fatal("B kept an active wire after disconnect")
		}
		if err := viewer.startWire(); err != nil {
			world.FailProgress(t, "restart B's wire", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adopt after B returns", err, nil)
		}
		returnedDiscovery, removeReturned := attachUserNet5Discovery(t, viewer, nil)
		defer removeReturned()
		viewerDiscovery.Store(returnedDiscovery)
		secondEndpoint := checkPhone(phone, "FixturePhoneV2", "2")
		secondPorts := runUserNet5Session(t, ctx, host, viewer, lanPrefix, control, secondEndpoint, "returned")
		if firstPorts.Tcp == secondPorts.Tcp || firstPorts.Quic == secondPorts.Quic {
			t.Fatalf("the phone reused a session endpoint instead of negotiating new ports: %+v then %+v", firstPorts, secondPorts)
		}
		if qualification != nil {
			t.Log("NET-5 verified both freshly negotiated ports after the viewer returned")
		}
		checkScheduledResponder(userNet5ViewerReturned, "FixturePhoneV2", "2", secondEndpoint)

		hostUr.confirm(t, ctx, "Stop sharing "+userNet5Phone+"?", "bridge", "unshare", userNet5Phone)
		ruleId, err := hex.DecodeString(phone.RuleId)
		if err != nil {
			t.Fatal(err)
		}
		withdrawn, err := world.awaitRule(ctx, host, ruleId, true)
		if err != nil {
			world.FailProgress(t, "observe the unshared phone's signed route withdrawal", err, nil)
		}
		if err := world.AwaitAdopted(ctx, withdrawn.Withdrawn.At); err != nil {
			world.FailProgress(t, "adopt the phone's signed route withdrawal", err, nil)
		}
		awaitUserNet5Browse(t, ctx, viewer, resolver, userNet5Control)
		if qualification != nil {
			t.Log("NET-5 verified the signed route withdrawal and the surviving control")
		}

		hostUr.confirm(t, ctx, "Share it?", "bridge", "share", userNet5Phone)
		phone = shared(sidecar.Id{})
		ruleIdText = phone.RuleId
		phone = awaitUserNet5Lan(t, ctx, hostSdk, func(phone *sidecar.DaemonBridgeLanDevice) bool {
			return phone.Share == "active" && phone.RuleId == ruleIdText && phone.SharedAddress != "" && !phone.RouteClosed
		})
		checkPhone(phone, "FixturePhoneV2", "2")
		if qualification != nil {
			t.Log("NET-5 verified the freshly signed re-share and updated phone view")
		}
		// Stop A's running peer without editing its signed share.
		removeHost()
		removeHostRules()
		host.stopWire()
		stop, finishStop := context.WithTimeout(ctx, userNet5WatchBound)
		defer finishStop()
		if err := host.t3.Sidecar().CloseAndWait(stop); err != nil {
			world.FailProgress(t, "stop A's private Sidecar", err, nil)
		}
		awaitUserNet5Browse(t, ctx, viewer, resolver)
		if reply := userNet5List(t, ctx, viewerSdk); len(reply.Remote) != 0 {
			t.Fatalf("B's SDK kept remote instances after losing A: %+v", reply.Remote)
		}
		if lost := userNet5Words(t, ctx, viewerUr, "bridge", "devices"); strings.Contains(lost, "host       ") {
			t.Fatalf("ur bridge devices on B keeps a lost host:\n%s", lost)
		}
		awaitUserNet5Browse(t, ctx, outside, resolver)
		if upstreamQueries.Load() != 0 {
			t.Fatalf("the private resolver let %d DNS-SD queries reach upstream", upstreamQueries.Load())
		}
		if qualification != nil {
			t.Log("NET-5 verified the host-loss withdrawal, outside exclusion and zero upstream queries")
		}
		closing.expect(&caseNetwork{
			network: world.network.T3Network, client: reader, reached: true,
			deviceNames: map[sidecar.Id]string{
				world.owner.SidecarId(): "the owner", host.SidecarId(): "A", viewer.SidecarId(): "B", outside.SidecarId(): "C",
			},
			// A files the address it shares under with its first share, and shares under the same one again
			statements: []string{
				"sidecar_admit by the owner", "sidecar_admit by the owner", "sidecar_admit by the owner",
				"bridge_address by A", "bridge_route by A", "bridge_withdraw by A", "bridge_route by A",
			},
		})
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// The test hands the real signed owner decision to A's normal approval inbox.
// Both the signature and the eventual spend are checked by the production gate.
func approveUserNet5Share(t testing.TB, ctx context.Context, world *ItBridgeWorld, host *itBridgeDevice, approvalId sidecar.Id, lanPrefix netip.Prefix) {
	t.Helper()
	request, err := world.storedRequest(host, approvalId)
	if err != nil {
		t.Fatal(err)
	}
	action := request.Action.Action
	if !bytes.Equal(request.Request.GetRequesterSidecarId(), host.SidecarId().Bytes()) ||
		sidecar.SidecarActionKind(action.GetKind()) != sidecar.SidecarActionExpose ||
		!bytes.Equal(action.GetTargetSidecarId(), host.SidecarId().Bytes()) ||
		!slices.Equal(action.GetCidrs(), []string{lanPrefix.String()}) {
		t.Fatal("the approval request must bind A and only the synthetic phone's /32")
	}
	decision, err := world.approve(world.owner, request)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := proto.MarshalOptions{Deterministic: true}.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := host.t3.Sidecar().ApprovalGate()
	if err != nil {
		t.Fatal(err)
	}
	if kept, err := gate.Inbox().Receive(ctx, signed); err != nil || kept != approvalId {
		t.Fatalf("A's verified approval inbox returned %s for request %s: %v", kept, approvalId, err)
	}
}

func userNet5Txt(value string) []byte {
	return append([]byte{byte(len(value))}, value...)
}

// Wires the existing watch and resolver over this test's userspace TUN, as
// ur tun does. NET-5 uses a served /32 and no port maps.
func attachUserNet5Discovery(t testing.TB, peer *itBridgeDevice, gatherer itBridgeDiscoveryGatherer) (*sidecar.BridgeDiscoveryComponent, func()) {
	t.Helper()
	running := peer.t3.Sidecar()
	bridge := peer.currentWire().bridge
	settings := sidecar.DefaultBridgeDiscoverySettings()
	settings.Wire.WatchHoldTimeout = 500 * time.Millisecond
	settings.WatchCallTimeout = 3 * time.Second
	settings.NotServingRetryInterval = 250 * time.Millisecond
	settings.WatchRetryInterval = 100 * time.Millisecond
	settings.WatchRetryMaxInterval = 300 * time.Millisecond
	settings.WatchMinInterval = 50 * time.Millisecond
	settings.HostLossTimeout = 4 * time.Second
	args := &sidecar.BridgeDiscoveryArgs{
		NetworkId: running.Identity().NetworkId, SidecarId: peer.SidecarId(),
		MemberId:          sidecar.Id(peer.world.network.MemberId()),
		AddRoutesCallback: bridge.AddChangeCallback,
		ReachGeneration:   bridge.EgressHook().PolicyGeneration,
		RoutePorts:        bridge.DiscoveryRoutePorts,
		Settings:          settings, Log: peer.t3.Settings.Log,
	}
	args.Routes = func() *sidecar.BridgeDiscoveryRoutes {
		routes := bridge.DiscoveryRoutes()
		if routes == nil {
			return nil
		}
		converted := &sidecar.BridgeDiscoveryRoutes{Blocks: routes.Blocks, Addresses: routes.Addresses}
		for _, served := range routes.Served {
			converted.Served = append(converted.Served, sidecar.BridgeDiscoveryServed{Prefix: served.Prefix, Exposed: served.Exposed})
		}
		for _, host := range routes.Hosts {
			converted.Hosts = append(converted.Hosts, sidecar.BridgeDiscoveryHost{
				SidecarId: sidecar.Id(host.SidecarId), ClientId: sidecar.Id(host.ClientId), MemberId: sidecar.Id(host.MemberId),
				Prefixes: host.Prefixes, Name: host.Name,
			})
		}
		return converted
	}
	args.Reach = func(viewer sidecar.Id, address netip.AddrPort, transport string) bool {
		ipProtocol := connect.IpProtocolTcp
		if transport == protocol.DnsSdTransportUdp {
			ipProtocol = connect.IpProtocolUdp
		}
		return bridge.DiscoveryReach(connect.Id(viewer), address, ipProtocol)
	}
	args.RouteTargets = func(address netip.Addr) []sidecar.Id {
		var targets []sidecar.Id
		for _, target := range bridge.RouteTargets(address) {
			targets = append(targets, sidecar.Id(target))
		}
		return targets
	}
	args.DiscoveryBlock = func() *sidecar.AclDiscoveryBlock {
		if local := peer.t3.Follower().AclLocal(); local != nil {
			return local.Discovery
		}
		return nil
	}
	if gatherer != nil {
		args.Gatherer, args.Filer = gatherer, peer.filer
		args.HostLabel = func() string { return userNet5Host }
	} else {
		args.Viewing = func() bool { return true }
		args.OnView = func(view []*sidecar.BridgeDiscoveryViewInstance) {
			instances := make([]*device.BridgeDiscoveryInstance, 0, len(view))
			for _, instance := range view {
				instances = append(instances, &device.BridgeDiscoveryInstance{
					HostSidecarId: connect.Id(instance.HostSidecarId), Name: instance.Name, Service: instance.Service,
					Subtypes: instance.Subtypes, Port: instance.Port,
					Txt: instance.Txt, HostLabel: instance.HostLabel, ClientName: instance.HostName, Ipv4: instance.Address,
				})
			}
			bridge.SetDiscoveryView(instances)
		}
	}
	component, err := sidecar.NewBridgeDiscoveryComponent(args)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := running.AddComponent(component)
	if err != nil {
		component.Close()
		t.Fatal(err)
	}
	return component, sync.OnceFunc(remove)
}

func userNet5Sdk(t testing.TB, ctx context.Context, peer *itBridgeDevice, component func() *sidecar.BridgeDiscoveryComponent) *sdk.SidecarDiscovery {
	t.Helper()
	methods := sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
		Component: func(_ sidecar.Id, _ *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent { return component() },
	}).Methods()
	app := net6SdkApp(t, ctx, peer.t3.Sidecar(), methods)
	discovery := app.GetDiscovery()
	if discovery == nil {
		t.Fatal("the companion SDK exposed no discovery through its daemon")
	}
	return discovery
}

// peer's own terminal: the stock `ur` against a daemon that holds peer's discovery.
func userNet5Terminal(t testing.TB, ctx context.Context, peer *itBridgeDevice, component func() *sidecar.BridgeDiscoveryComponent) *userGatewayCli {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Fatal("NET-5 needs the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	cli := newUserGatewayCli(t, ctx, binary, peer.t3.Sidecar(), nil)
	for _, method := range sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
		Component: func(_ sidecar.Id, _ *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent { return component() },
	}).Methods() {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return cli
}

// What `ur` prints for a command that takes no confirmation.
func userNet5Words(t testing.TB, ctx context.Context, cli *userGatewayCli, args ...string) string {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	defer cancel()
	words, err := cli.command(step, cli.executable, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("ur %v: %v\n%s", args, err, words)
	}
	return string(words)
}

func userNet5List(t testing.TB, ctx context.Context, discovery *sdk.SidecarDiscovery) *sidecar.DaemonBridgeDevicesReply {
	t.Helper()
	callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
	discovery.List(callback)
	select {
	case result := <-answer:
		if result.Error != nil || result.Result == nil || !result.Result.Ok {
			t.Fatalf("list devices through the SDK: %+v", result)
		}
		reply := &sidecar.DaemonBridgeDevicesReply{}
		if err := json.Unmarshal(result.Result.Data, reply); err != nil {
			t.Fatal(err)
		}
		return reply
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return nil
}

// Shares the phone in the app, and returns the state that the app then gives.
func userNet5Share(t testing.TB, ctx context.Context, discovery *sdk.SidecarDiscovery) string {
	t.Helper()
	callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	discovery.Share(userNet5Phone, true, callback)
	select {
	case result := <-answer:
		if result.Error != nil || result.Result == nil || !result.Result.Ok {
			t.Fatalf("share the phone through the SDK: error=%v reply=%+v", result.Error, result.Result)
		}
		return result.Result.Value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return ""
}

func awaitUserNet5Lan(t testing.TB, ctx context.Context, discovery *sdk.SidecarDiscovery, match func(*sidecar.DaemonBridgeLanDevice) bool) *sidecar.DaemonBridgeLanDevice {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, userNet5WatchBound)
	defer cancel()
	for {
		reply := userNet5List(t, step, discovery)
		for _, entry := range reply.Lan {
			if entry.HostLabel == userNet5Phone && match(entry) {
				return entry
			}
		}
		select {
		case <-step.Done():
			t.Fatalf("the host SDK did not reach the expected phone state: %+v", reply.Lan)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func userNet5Query(t testing.TB, ctx context.Context, peer *itBridgeDevice, resolver netip.Addr, name string, queryType uint16) *dns.Msg {
	t.Helper()
	answer, err := net1Lookup(ctx, peer, resolver, name, queryType)
	if err != nil {
		t.Fatalf("%s DNS query for %s %s through its TUN: %v", peer.name, name, dns.TypeToString[queryType], err)
	}
	if !answer.Authoritative || answer.Truncated || answer.Rcode != dns.RcodeSuccess && answer.Rcode != dns.RcodeNameError {
		t.Fatalf("%s did not return an authoritative private DNS reply for %s: %s", peer.name, name, answer)
	}
	return answer
}

func awaitUserNet5Browse(t testing.TB, ctx context.Context, peer *itBridgeDevice, resolver netip.Addr, instances ...string) {
	t.Helper()
	name := dns.Fqdn(userNet5Service + "." + userNet5Zone)
	want := make([]string, 0, len(instances))
	for _, instance := range instances {
		want = append(want, dns.Fqdn(instance+"."+name))
	}
	slices.Sort(want)
	step, cancel := context.WithTimeout(ctx, userNet5WatchBound)
	defer cancel()
	for {
		answer := userNet5Query(t, step, peer, resolver, name, dns.TypePTR)
		got := make([]string, 0, len(answer.Answer))
		for _, record := range answer.Answer {
			ptr, ok := record.(*dns.PTR)
			if !ok || ptr.Hdr.Name != name {
				t.Fatalf("%s returned an unexpected browse record: %s", peer.name, record)
			}
			got = append(got, ptr.Ptr)
		}
		slices.Sort(got)
		if slices.Equal(got, want) && (len(want) == 0 || answer.Rcode == dns.RcodeSuccess) {
			return
		}
		select {
		case <-step.Done():
			t.Fatalf("%s browse returned %v, want %v: %v", peer.name, got, want, step.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func checkUserNet5Resolution(t testing.TB, ctx context.Context, viewer *itBridgeDevice, resolver netip.Addr, instance, revision string) netip.AddrPort {
	t.Helper()
	owner := dns.Fqdn(instance + "." + userNet5Service + "." + userNet5Zone)
	target := dns.Fqdn(userNet5Phone + "." + userNet5Host + "." + userNet5Zone)
	srvReply := userNet5Query(t, ctx, viewer, resolver, owner, dns.TypeSRV)
	txtReply := userNet5Query(t, ctx, viewer, resolver, owner, dns.TypeTXT)
	aReply := userNet5Query(t, ctx, viewer, resolver, target, dns.TypeA)
	for _, reply := range []*dns.Msg{srvReply, txtReply, aReply} {
		if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 1 {
			t.Fatalf("the scoped resolve must return one exact record: %s", reply)
		}
	}
	srv, srvOk := srvReply.Answer[0].(*dns.SRV)
	txt, txtOk := txtReply.Answer[0].(*dns.TXT)
	address, addressOk := aReply.Answer[0].(*dns.A)
	if !srvOk || srv.Hdr.Name != owner || srv.Target != target || srv.Port == 0 ||
		!txtOk || txt.Hdr.Name != owner || !slices.Equal(txt.Txt, []string{"revision=" + revision}) ||
		!addressOk || address.Hdr.Name != target {
		t.Fatalf("unexpected DNS-SD resolution: %s, %s, %s", srvReply.Answer, txtReply.Answer, aReply.Answer)
	}
	ip, ok := netip.AddrFromSlice(address.A)
	if !ok || !ip.Unmap().Is4() {
		t.Fatalf("the phone's target returned a non-IPv4 address: %s", address)
	}
	return netip.AddrPortFrom(ip.Unmap(), srv.Port)
}

func assertUserNet5SdkListing(t testing.TB, ctx context.Context, discovery *sdk.SidecarDiscovery, hostId sidecar.Id, name string, endpoint netip.AddrPort) {
	t.Helper()
	reply := userNet5List(t, ctx, discovery)
	for _, host := range reply.Remote {
		if host.SidecarId != hostId || host.Name != userNet5Host {
			continue
		}
		for _, instance := range host.Instances {
			if instance.Name == name && instance.Service == userNet5Service && instance.Address == endpoint.Addr().String() &&
				instance.Port == endpoint.Port() && !instance.Own && instance.Withheld == "" {
				return
			}
		}
	}
	t.Fatalf("the viewer SDK disagreed with the private resolver's %s at %s: %+v", name, endpoint, reply.Remote)
}

type userNet5SessionPorts struct {
	Tcp  uint16 `json:"tcp"`
	Quic uint16 `json:"quic"`
}

// Reserve the same number in both protocol spaces. The LAN dialer indexes by
// number, so no later test session can reuse it in the other protocol.
func newUserNet5Service(t testing.TB, owner string) *itBridgeService {
	t.Helper()
	loopback := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), 0)
	for range 8 {
		tcp, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(loopback))
		if err != nil {
			t.Fatal(err)
		}
		address := tcp.Addr().(*net.TCPAddr).AddrPort()
		udp, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(address))
		if err != nil {
			_ = tcp.Close()
			if errors.Is(err, syscall.EADDRINUSE) {
				continue
			}
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = udp.Close()
			_ = tcp.Close()
		})
		return &itBridgeService{owner: owner, tcp: tcp, udp: udp}
	}
	t.Fatal("reserve a private listener port in both protocol spaces")
	return nil
}

// Opens the phone's advertised control service and follows only the two
// session endpoints that this private responder allocated for this connection.
func runUserNet5Session(t testing.TB, ctx context.Context, host, viewer *itBridgeDevice, lanPrefix netip.Prefix, control *itBridgeService, endpoint netip.AddrPort, sessionName string) userNet5SessionPorts {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	deadline, _ := step.Deadline()
	owner := "NET-5 phone session " + sessionName
	tcpService, quicService := newUserNet5Service(t, owner), newUserNet5Service(t, owner)
	selected := userNet5SessionPorts{Tcp: tcpService.TcpAddress().Port(), Quic: quicService.UdpAddress().Port()}
	host.dialer.AddSubnet(lanPrefix, selected.Tcp, tcpService)
	host.dialer.AddSubnet(lanPrefix, selected.Quic, quicService)

	cert, err := sidecartest.NewMxCertificate("net5-phone.test", false)
	if err != nil {
		t.Fatal(err)
	}
	trust := x509.NewCertPool()
	trust.AddCert(cert.Leaf)
	serverTls := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{userNet5QuicAlpn}}
	clientTls := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: trust, ServerName: "net5-phone.test", NextProtos: []string{userNet5QuicAlpn}}
	listener, err := quic.Listen(quicService.udp, serverTls, &quic.Config{InitialPacketSize: 1200, DisablePathMTUDiscovery: true})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	group, transfer := errgroup.WithContext(step)
	request, reply, ack := []byte("open "+sessionName), []byte("phone replied "+sessionName), []byte("received "+sessionName)
	group.Go(func() error {
		return serveUserNet5Tcp(control.tcp.(*net.TCPListener), deadline, func(conn net.Conn) error {
			if err := readUserNet5Frame(conn, request); err != nil {
				return fmt.Errorf("phone negotiation: %w", err)
			}
			return json.NewEncoder(conn).Encode(selected)
		})
	})
	group.Go(func() error {
		return serveUserNet5Tcp(tcpService.tcp.(*net.TCPListener), deadline, func(conn net.Conn) error {
			if err := readUserNet5Frame(conn, request); err != nil {
				return fmt.Errorf("phone TCP: %w", err)
			}
			_, err := conn.Write(reply)
			return err
		})
	})
	group.Go(func() error {
		connection, err := listener.Accept(transfer)
		if err != nil {
			return fmt.Errorf("accept the phone's QUIC connection: %w", err)
		}
		stream, err := connection.AcceptStream(transfer)
		if err != nil {
			return fmt.Errorf("accept the phone's QUIC stream: %w", err)
		}
		if err := stream.SetDeadline(deadline); err != nil {
			return err
		}
		if err := readUserNet5Frame(stream, request); err != nil {
			return fmt.Errorf("phone QUIC: %w", err)
		}
		if _, err := stream.Write(reply); err != nil {
			return err
		}
		if err := readUserNet5Frame(stream, ack); err != nil {
			return fmt.Errorf("phone QUIC receipt: %w", err)
		}
		return stream.Close()
	})

	group.Go(func() error {
		wire := viewer.currentWire()
		controlConn, err := wire.DialTcp(transfer, endpoint)
		if err != nil {
			return fmt.Errorf("open the discovered negotiation endpoint: %w", err)
		}
		defer controlConn.Close()
		if err := controlConn.SetDeadline(deadline); err != nil {
			return err
		}
		if _, err := controlConn.Write(request); err != nil {
			return err
		}
		var offered userNet5SessionPorts
		if err := json.NewDecoder(io.LimitReader(controlConn, 128)).Decode(&offered); err != nil {
			return fmt.Errorf("read the phone's negotiated endpoints: %w", err)
		}
		if offered != selected {
			return fmt.Errorf("negotiated endpoints %+v differ from this phone's session %+v", offered, selected)
		}
		tcpConn, err := wire.DialTcp(transfer, netip.AddrPortFrom(endpoint.Addr(), offered.Tcp))
		if err != nil {
			return fmt.Errorf("open the phone's negotiated TCP endpoint: %w", err)
		}
		defer tcpConn.Close()
		if err := tcpConn.SetDeadline(deadline); err != nil {
			return err
		}
		if _, err := tcpConn.Write(request); err != nil {
			return err
		}
		if err := readUserNet5Frame(tcpConn, reply); err != nil {
			return fmt.Errorf("the tunneled TCP reply: %w", err)
		}

		socket, err := wire.tun.ListenUDP(net.UDPAddrFromAddrPort(netip.AddrPortFrom(wire.source, 0)))
		if err != nil {
			return err
		}
		defer socket.Close()
		remote := net.UDPAddrFromAddrPort(netip.AddrPortFrom(endpoint.Addr(), offered.Quic))
		connection, err := quic.Dial(transfer, socket, remote, clientTls, &quic.Config{InitialPacketSize: 1200, DisablePathMTUDiscovery: true})
		if err != nil {
			return fmt.Errorf("open the phone's negotiated QUIC endpoint: %w", err)
		}
		defer connection.CloseWithError(0, "session ended")
		stream, err := connection.OpenStreamSync(transfer)
		if err != nil {
			return err
		}
		if err := stream.SetDeadline(deadline); err != nil {
			return err
		}
		if _, err := stream.Write(request); err != nil {
			return err
		}
		if err := readUserNet5Frame(stream, reply); err != nil {
			return fmt.Errorf("the tunneled QUIC reply: %w", err)
		}
		if _, err := stream.Write(ack); err != nil {
			return err
		}
		if err := stream.Close(); err != nil {
			return err
		}
		var end [1]byte
		if n, err := stream.Read(end[:]); n != 0 || !errors.Is(err, io.EOF) {
			return fmt.Errorf("the phone did not close after reading the QUIC receipt: bytes=%d err=%v", n, err)
		}
		return nil
	})

	if err := group.Wait(); err != nil {
		t.Fatalf("negotiated phone session %q: %v", sessionName, err)
	}
	for _, flow := range []struct {
		network string
		port    uint16
	}{
		{"tcp", selected.Tcp},
		{"udp", selected.Quic},
	} {
		want := netip.AddrPortFrom(lanPrefix.Addr(), flow.port)
		if !slices.ContainsFunc(host.dialer.Dials(), func(dial *ItBridgeDial) bool {
			return dial.Owner == owner && dial.Network == flow.network && dial.Address == want.String()
		}) {
			t.Fatalf("A's private LAN did not receive the negotiated %s traffic for %s", flow.network, want)
		}
	}
	return selected
}

func serveUserNet5Tcp(listener *net.TCPListener, deadline time.Time, serve func(net.Conn) error) error {
	if err := listener.SetDeadline(deadline); err != nil {
		return err
	}
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	return serve(conn)
}

func readUserNet5Frame(reader io.Reader, want []byte) error {
	got := make([]byte, len(want))
	if _, err := io.ReadFull(reader, got); err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("the fixture received %q, want %q", got, want)
	}
	return nil
}
