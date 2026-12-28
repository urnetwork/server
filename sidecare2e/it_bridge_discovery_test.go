//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// Discovery uses the enrolled generations' dispatchers and the adopted bridge
// policy. The gatherer supplies records without opening any platform DNS sockets.
func TestE2eItBridgeDiscoveryWatch(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 1
		settings.ForwardHostCount = 1
		settings.ClientCount = 1
		// the links go directly where they can, as a network's do unless it turns that off
		settings.Wire = DefaultItBridgeWireSettings()
		settings.Wire.Direct = true
		world := NewItBridgeWorld(t, settings)
		defer world.world.Close()
		defer world.Close()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		if err := world.JoinAll(ctx); err != nil {
			world.FailProgress(t, "the discovery host's forward", err, nil)
		}

		host, viewer := world.hosts[0], world.clients[0]
		const hostName = "fixture-host"
		names, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{
			Names: []*protocol.ConfigName{{SidecarId: host.SidecarId().Bytes(), Name: hostName}},
		})
		if err != nil {
			t.Fatal(err)
		}
		writer := &itBridgeHeadWriter{world: world, device: world.owner}
		if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, names)
		}); err != nil {
			world.FailProgress(t, "the discovery host's name", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adoption of the discovery host's name", err, nil)
		}

		address, port := world.hostAddresses[0], world.forwards[0].port
		hostBridge := host.currentWire().bridge
		viewerId := connect.Id(viewer.SidecarId())
		if !hostBridge.DiscoveryReach(viewerId, netip.AddrPortFrom(address, port), connect.IpProtocolTcp) ||
			hostBridge.DiscoveryReach(viewerId, netip.AddrPortFrom(address, port+1), connect.IpProtocolTcp) {
			t.Fatal("the adopted bridge policy must allow only the forwarded port of the fixture's services")
		}
		viewerBridge := viewer.currentWire().bridge
		if !slices.Contains(viewerBridge.RouteTargets(address), connect.Id(host.SidecarId())) {
			t.Fatal("the viewer's adopted route must target the discovery host")
		}

		record := &sidecar.BridgeDiscoveryGathered{
			Name:      "Fixture Shell",
			Service:   "_ssh._tcp",
			Port:      port,
			Txt:       []byte("\x0bfixture=ssh"),
			HostName:  "fixture-lan.local.",
			Addresses: []netip.Addr{netip.MustParseAddr("192.0.2.22")},
			Own:       true,
			Expires:   time.Now().Add(5 * time.Minute),
		}
		denied := *record
		denied.Name, denied.Port = "Fixture Denied", port+1
		localOnly := *record
		localOnly.Name, localOnly.LocalOnly = "Fixture Local", true

		gatherer := make(itBridgeDiscoveryGatherer, 1)
		gatherer <- []*sidecar.BridgeDiscoveryGathered{record, &denied, &localOnly}
		changes := connect.NewMonitor()
		_, removeHost := attachItBridgeDiscovery(t, host, &sidecar.BridgeDiscoveryArgs{Gatherer: gatherer})
		defer removeHost()
		discovery, removeViewer := attachItBridgeDiscovery(t, viewer, &sidecar.BridgeDiscoveryArgs{
			Viewing: func() bool { return true },
			OnView:  func([]*sidecar.BridgeDiscoveryViewInstance) { changes.NotifyAll() },
		})
		defer removeViewer()

		checkView := func(want *sidecar.BridgeDiscoveryGathered) {
			t.Helper()
			step, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			for {
				changed := changes.NotifyChannel()
				view := discovery.View()
				if slices.ContainsFunc(view, func(instance *sidecar.BridgeDiscoveryViewInstance) bool {
					return instance.Name == want.Name
				}) {
					if len(view) != 1 {
						t.Fatalf("discovery carried %d instances with %q, want only that instance", len(view), want.Name)
					}
					got := view[0]
					if got.HostSidecarId != host.SidecarId() || got.HostName != hostName ||
						got.Address != address || got.Port != want.Port || got.Service != want.Service ||
						got.HostLabel != "fixture-lan" || !got.Own || !slices.Equal(got.Txt, want.Txt) {
						t.Fatalf("discovery returned an unexpected instance for %q: %+v", want.Name, got)
					}
					return
				}
				select {
				case <-changed:
				case <-step.Done():
					world.FailProgress(t, "DNS-SD view for "+want.Name, step.Err(), nil)
				}
			}
		}
		checkView(record)

		// A fresh instance at the same allowed destination proves the watch is
		// still delivering after the first instance's withdrawal.
		replacement := *record
		replacement.Name = "Fixture Replacement"
		select {
		case gatherer <- []*sidecar.BridgeDiscoveryGathered{&replacement, &denied, &localOnly}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		checkView(&replacement)
	})
}

type itBridgeDiscoveryGatherer chan []*sidecar.BridgeDiscoveryGathered

func (self itBridgeDiscoveryGatherer) Gather(ctx context.Context, _ []string, report func([]*sidecar.BridgeDiscoveryGathered)) {
	for {
		select {
		case <-ctx.Done():
			return
		case records := <-self:
			report(records)
		}
	}
}

func attachItBridgeDiscovery(t testing.TB, peer *itBridgeDevice, args *sidecar.BridgeDiscoveryArgs) (*sidecar.BridgeDiscoveryComponent, func()) {
	t.Helper()
	running := peer.t3.Sidecar()
	bridge := peer.currentWire().bridge
	args.NetworkId = running.Identity().NetworkId
	args.SidecarId = peer.SidecarId()
	args.Routes = func() *sidecar.BridgeDiscoveryRoutes {
		routes := bridge.DiscoveryRoutes()
		if routes == nil {
			return nil
		}
		// Own services use the host's overlay address and the viewer's host routes.
		converted := &sidecar.BridgeDiscoveryRoutes{Blocks: routes.Blocks, Addresses: routes.Addresses}
		for _, host := range routes.Hosts {
			converted.Hosts = append(converted.Hosts, sidecar.BridgeDiscoveryHost{
				SidecarId: sidecar.Id(host.SidecarId),
				ClientId:  sidecar.Id(host.ClientId),
				MemberId:  sidecar.Id(host.MemberId),
				Prefixes:  host.Prefixes,
				Name:      host.Name,
			})
		}
		return converted
	}
	args.AddRoutesCallback = bridge.AddChangeCallback
	args.Reach = func(viewer sidecar.Id, address netip.AddrPort, transport string) bool {
		ipProtocol := connect.IpProtocolTcp
		if transport == protocol.DnsSdTransportUdp {
			ipProtocol = connect.IpProtocolUdp
		}
		return bridge.DiscoveryReach(connect.Id(viewer), address, ipProtocol)
	}
	args.ReachGeneration = bridge.EgressHook().PolicyGeneration
	args.RouteTargets = func(address netip.Addr) []sidecar.Id {
		var targets []sidecar.Id
		for _, target := range bridge.RouteTargets(address) {
			targets = append(targets, sidecar.Id(target))
		}
		return targets
	}
	// the device forgets its follower as it closes, which ends this component only after
	follower := peer.t3.Follower()
	args.DiscoveryBlock = func() *sidecar.AclDiscoveryBlock {
		if local := follower.AclLocal(); local != nil {
			return local.Discovery
		}
		return nil
	}
	args.Log = peer.t3.Settings.Log
	component, err := sidecar.NewBridgeDiscoveryComponent(args)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := running.AddComponent(component)
	if err != nil {
		component.Close()
		t.Fatal(err)
	}
	return component, remove
}
