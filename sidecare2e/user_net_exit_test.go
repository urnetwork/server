//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// NET-7 checks a hosted network-owned exit and a public exit in a namespace
// with loopback alone. The destination learns its peer from the actual socket.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The two fixtures take turns with the process-wide hooks. The owner's hosted
// fixture closes before the public exit opens its own network.
func TestE2eUserNet7(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatalf("the exit fixture needs an isolated, up loopback interface: %v", err)
	}
	t.Run("ownedExit", net7OwnedExit)
	t.Run("publicExit", net7PublicExit)
}

// The signed default egress requirement survives an exit outage. The IPv4
// site sees that exit's socket address, and IPv6 is rejected by the bridge.
func net7OwnedExit(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.Seed = 7
		settings.NetworkName = "owned-egress"
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 0
		settings.ForwardHostCount = 1
		settings.ClientCount = 1
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.FollowerBridgeBodyJudge = true
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewItBridgeWorld(t, settings)
		// Join the hosted world and its workers before TestEnv drops their stores.
		defer world.world.Close()
		defer world.Close()
		defer worldRunConfigLogEffects(world.world.T3().Context())()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()

		laptop, exit := world.clients[0], world.hosts[0]
		defer world.owner.filer.Register()()
		defer exit.filer.Register()()
		service, err := newItBridgeService("owned-exit-site", settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		defer service.close()
		site := &itBridgeTarget{name: "isolated egress witness", device: exit, service: service}
		publicAddress := netip.MustParseAddr("198.51.100.71")
		publicSite := netip.AddrPortFrom(publicAddress, service.TcpAddress().Port())
		exitIp := netip.MustParseAddr("127.0.0.2")
		// Set up the owned exit's socket source while its NAT is stopped.
		exit.stopWire()
		exit.dialer.dialer.LocalAddr = &net.TCPAddr{IP: net.IP(exitIp.AsSlice())}
		exit.dialer.AddSubnet(netip.PrefixFrom(publicAddress, 32), publicSite.Port(), service)
		if err := exit.startWire(); err != nil {
			world.FailProgress(t, "start the owned exit", err, nil)
		}

		source, err := json.Marshal(map[string]any{"grants": []map[string]any{{
			"src":   []string{"sidecar:" + laptop.SidecarId().String()},
			"dst":   []string{"autogroup:internet"},
			"via":   []string{"sidecar:" + exit.SidecarId().String()},
			"allow": []string{"route"},
			"ip":    []string{"tcp:" + strconv.Itoa(int(publicSite.Port()))},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.saveDocument(ctx, string(source), nil); err != nil {
			world.FailProgress(t, "file the egress-only route grant", err, nil)
		}
		if err := world.awaitDocument(ctx); err != nil {
			world.FailProgress(t, "adopt the egress-only route grant", err, nil)
		}

		exposed := net7File(t, world, exit, world.owner, func(origin *sidecar.BridgeFileOrigin) (*sidecar.BridgeFiling, error) {
			return exit.filer.Expose(ctx, origin, &sidecar.BridgeRouteRequest{Exit: true})
		}, nil)
		rule, err := world.awaitRule(ctx, exit, exposed.RuleId, false)
		if err != nil {
			world.FailProgress(t, "read the owned exit's signed exposure", err, nil)
		}
		if rule == nil || rule.Route.GetKind() != bridge.BridgeRouteKind_BRIDGE_ROUTE_KIND_EXIT {
			t.Fatal("the owned exit's exposure did not land as an exit route")
		}
		net7File(t, world, world.owner, laptop, func(origin *sidecar.BridgeFileOrigin) (*sidecar.BridgeFiling, error) {
			return world.owner.filer.SetEgress(ctx, origin, &sidecar.BridgeEgressRequest{
				Subject: laptop.SidecarId(), Mode: bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS,
				ExitSidecarIds: []sidecar.Id{exit.SidecarId()}, RequireDefaultEgress: true,
			})
		}, func(pending *sidecar.StoredApprovalRequest) {
			action := pending.Action.Action
			exitSelector := "sidecar:" + hex.EncodeToString(exit.SidecarId().Bytes())
			member := sidecar.Id(world.network.MemberId())
			if action.GetKind() != uint32(sidecar.SidecarActionEgressChange) || !bytes.Equal(action.GetSubject(), laptop.SidecarId().Bytes()) ||
				action.GetEgressMode() != uint32(bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS) || !action.GetRequireDefaultEgress() ||
				!slices.Equal(action.GetGrantDst(), []string{exitSelector}) ||
				!bytes.Equal(pending.Request.GetRequesterSidecarId(), world.owner.SidecarId().Bytes()) ||
				!slices.ContainsFunc(pending.Request.GetApprovers(), func(approver []byte) bool { return bytes.Equal(approver, member.Bytes()) }) {
				t.Fatal("the pending request did not bind the owner, the named exit and the laptop's required egress")
			}
			follower := world.owner.t3.Follower().Client()
			if err := follower.CatchUp(ctx); err != nil {
				world.FailProgress(t, "check the unchanged policy while approval is pending", err, nil)
			}
			rows, err := follower.State().BridgeRows()
			if err != nil || sidecar.BridgeRowsEgressMode(rows, laptop.SidecarId()) != bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_AUTO ||
				laptop.currentWire().bridge.Status().DefaultEgressRequired {
				t.Fatalf("the pending request changed the hosted egress policy: %v", err)
			}
			t.Log("the required exit stayed pending while the verified policy still held auto")
		})
		awaitPassiveVaultT3(t, ctx, "the laptop's verified required-egress spec and selected exit", func(context.Context) (bool, error) {
			rules, err := compiledBridgeRules(laptop)
			if err != nil || rules == nil {
				return false, nil
			}
			egress := rules.GetEgress()
			links := egress.GetExits()
			status := laptop.currentWire().bridge.Status()
			return status.DefaultEgressRequired && status.EgressExitCount == 1 && egress.GetRequireDefaultEgress() &&
				len(links) == 1 && bytes.Equal(links[0].GetTargetSidecarId(), exit.SidecarId().Bytes()), nil
		})

		wire := laptop.currentWire()
		ipv6Site := netip.AddrPortFrom(netip.MustParseAddr("2001:db8:7::71"), publicSite.Port())
		beforeDefault, _ := wire.Counts()
		net7ReachSite(t, ctx, world, laptop, site, publicSite, exitIp)
		net7RefuseIpv6(t, ctx, wire, ipv6Site)
		beforeDials := len(exit.dialer.Dials())
		for _, address := range []netip.Addr{netip.MustParseAddr("192.168.9.10"), netip.MustParseAddr("100.100.1.23")} {
			net7RefuseTcp(t, ctx, wire, "tcp4", netip.AddrPortFrom(address, publicSite.Port()))
		}
		if len(exit.dialer.Dials()) != beforeDials || len(service.Arrivals()) != 1 {
			t.Fatal("a private or overlay destination reached the owned exit's dialer")
		}

		exit.stopWire()
		net7RefuseTcp(t, ctx, wire, "tcp4", publicSite)
		net7RefuseIpv6(t, ctx, wire, ipv6Site)
		defaultCount, _ := wire.Counts()
		if defaultCount != beforeDefault || len(wire.links.LocalDials()) != 0 || len(service.Arrivals()) != 1 ||
			len(exit.dialer.Dials()) != beforeDials || !wire.bridge.Status().DefaultEgressRequired {
			t.Fatal("traffic left the fail-closed bridge during the exit outage or the signed requirement was lost")
		}

		if err := exit.startWire(); err != nil {
			world.FailProgress(t, "restart the same owned exit", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "the restarted exit's hosted policy", err, nil)
		}
		net7ReachSite(t, ctx, world, laptop, site, publicSite, exitIp)
		net7RefuseIpv6(t, ctx, wire, ipv6Site)
		if defaultCount, _ := wire.Counts(); defaultCount != beforeDefault || len(wire.links.LocalDials()) != 0 {
			t.Fatal("the selected exit sent traffic to the ordinary local route")
		}
		t.Log("the required exit's source reached the site before and after shutdown, with both address families held during the outage")
	})
}

// Files through the hosted gate, spending a separate device's signed decision
// when the gate requests one. A pending observer requires an approval round.
func net7File(t testing.TB, world *ItBridgeWorld, filer, approver *itBridgeDevice,
	file func(*sidecar.BridgeFileOrigin) (*sidecar.BridgeFiling, error), observePending func(*sidecar.StoredApprovalRequest)) *sidecar.BridgeFiling {
	t.Helper()
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	result, err := file(origin)
	var pending *sidecar.ApprovalPendingError
	if errors.As(err, &pending) {
		if filer.SidecarId() == approver.SidecarId() {
			t.Fatal("the egress filing needs a separate device to approve it")
		}
		request, requestErr := world.storedRequest(filer, pending.ApprovalId)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		if observePending != nil {
			observePending(request)
		}
		decision, approvalErr := world.approve(approver, request)
		if approvalErr != nil {
			t.Fatalf("sign the hosted egress approval: %v", approvalErr)
		}
		origin.Decision = decision
		result, err = file(origin)
	} else if observePending != nil && err == nil {
		t.Fatal("the required egress change did not request approval")
	}
	if err != nil {
		world.FailProgress(t, "file the hosted egress change", err, nil)
	}
	if result == nil {
		t.Fatal("the hosted egress change returned no filing")
	}
	return result
}

// Exchanges a fresh request and verifies the source observed by the site's socket.
func net7ReachSite(t testing.TB, ctx context.Context, world *ItBridgeWorld, laptop *itBridgeDevice, site *itBridgeTarget,
	address netip.AddrPort, exitIp netip.Addr) {
	t.Helper()
	before := len(site.service.Arrivals())
	flow := openNet2Lan(t, ctx, world, laptop, address)
	defer flow.conn.Close()
	flow.replyFrom(t, site)
	arrivals := site.service.Arrivals()[before:]
	if len(arrivals) != 1 || arrivals[0].Destination != address.String() || arrivals[0].Peer.Addr().Unmap() != exitIp {
		t.Fatalf("the site did not observe the selected exit's source %s: %+v", exitIp, arrivals)
	}
}

// Offers a connection to the real userspace packet path without an ambient dialer.
func net7RefuseTcp(t testing.TB, ctx context.Context, wire *itBridgeWire, network string, address netip.AddrPort) {
	t.Helper()
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := wire.tun.DialContext(dialCtx, network, address.String())
	if err == nil {
		conn.Close()
		t.Fatalf("%s unexpectedly connected through the protected route", address)
	}
}

// An IPv6 probe must reach the actual bridge's reject path.
func net7RefuseIpv6(t testing.TB, ctx context.Context, wire *itBridgeWire, address netip.AddrPort) {
	t.Helper()
	before := wire.bridge.Status().Ipv6RejectedCount
	net7RefuseTcp(t, ctx, wire, "tcp6", address)
	if wire.bridge.Status().Ipv6RejectedCount <= before {
		t.Fatal("the IPv6 probe did not reach the bridge's reject path")
	}
}

// The public provider's normal client and its socket guard refuse nonpublic
// destinations, even when the fixture has listeners standing in for them.
func net7PublicExit(t *testing.T) {
	fixture := sidecartest.NewNet(t.Context(), nil)
	defer fixture.Close()
	world := sidecartest.NewBridgeNet(t, fixture, nil)
	defer world.Close()
	client := world.AddDevice("public-exit-client")
	exit := world.StartExit("public-exit", true)
	window := world.OpenWindow("public forwarding", client, nil, &sidecartest.BridgeNetWindowArgs{Exit: exit})
	positive := netip.MustParseAddr("203.0.113.71")
	exit.AddLan(positive)
	allowed, err := window.DialTcp(netip.AddrPortFrom(positive, exit.Upstream.TcpPort()))
	if err != nil {
		t.Fatalf("the public exit's loopback-backed site: %v", err)
	}
	payload := []byte("public exit witness")
	if _, err := allowed.Write(payload); err != nil {
		allowed.Close()
		t.Fatal(err)
	}
	allowed.Close()
	if !exit.Upstream.WaitFor(world.Settings().WaitTimeout, func(accepts []sidecartest.BridgeNetAccept, _ [][]byte) bool {
		return slices.ContainsFunc(accepts, func(accept sidecartest.BridgeNetAccept) bool { return bytes.Equal(accept.Bytes, payload) })
	}) {
		t.Fatal("the public exit's positive control did not reach its loopback-backed site")
	}
	for _, probe := range []struct {
		address netip.AddrPort
		reason  connect.SecurityPolicyReason
	}{
		{netip.AddrPortFrom(netip.MustParseAddr("100.100.1.23"), exit.Upstream.TcpPort()), connect.SecurityPolicyReasonSharedAddressSpace},
		{netip.AddrPortFrom(netip.MustParseAddr("192.168.9.10"), exit.Upstream.TcpPort()), connect.SecurityPolicyReasonNotPublic},
	} {
		exit.AddLan(probe.address.Addr())
		var refusal *connect.ProviderDialRefusedError
		if err := connect.ProviderDialControl("tcp4", probe.address.String(), nil); !errors.As(err, &refusal) || refusal.Reason != connect.SecurityPolicyReasonNotPublic {
			t.Fatalf("the public exit's socket policy allowed %s: %v", probe.address, err)
		}
		if err := window.SendSyn(probe.address); err == nil && !exit.WaitReason(probe.reason, probe.address.Port()) {
			t.Fatalf("the public exit recorded no refusal for %s", probe.address)
		}
	}
	for _, dial := range exit.Dials() {
		address, err := netip.ParseAddrPort(dial.Address)
		if err != nil || address.Addr().Unmap() != positive {
			t.Fatalf("the public exit made an unexpected upstream dial to %q", dial.Address)
		}
	}
	t.Log("the configured public exit refused overlay and private destinations without dialing them")
}
