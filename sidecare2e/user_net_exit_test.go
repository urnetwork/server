//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What NET-7's exits carry, on in-process devices in a namespace with loopback alone: a hosted network's own exit and a
// public one. The site and the public resolver outside learn who asks from the actual socket. How Dana and her admin
// turn it on is TestE2eUserNet7's (user_net_exit_people_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The two fixtures take turns with the process-wide hooks. The owner's hosted
// fixture closes before the public exit opens its own network.
func TestE2eUserNet7Traffic(t *testing.T) {
	requireLoopbackOnly(t, "the exit fixture")
	run := newUserVariantRun(t, "NET-7", userVariantHosted)
	if t.Run("ownedExit", func(t *testing.T) { net7OwnedExit(t, run) }) && t.Run("publicExit", net7PublicExit) {
		run.Complete()
	}
}

// What stands outside: a site, and a public resolver that names it.
var (
	net7SiteAddress     = netip.MustParseAddr("198.51.100.71")
	net7ResolverAddress = netip.MustParseAddr("198.51.100.53")
)

const net7SiteName = "site.net7.example."

// A public resolver, which keeps the address each question came from.
type net7Resolver struct {
	service *itBridgeService

	stateLock sync.Mutex
	askers    []netip.Addr
}

// Starts the resolver on its own address, until the test ends.
func newNet7Resolver(t testing.TB) *net7Resolver {
	t.Helper()
	self := &net7Resolver{service: newUserNet5Service(t, "public resolver")}
	server := &dns.Server{PacketConn: self.service.udp, Handler: dns.HandlerFunc(self.answer)}
	served := make(chan error, 1)
	started := make(chan struct{})
	server.NotifyStartedFunc = func() { close(started) }
	go func() { served <- server.ActivateAndServe() }()
	select {
	case <-started:
	case err := <-served:
		t.Fatalf("start the public resolver: %v", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(server.Shutdown(), <-served); err != nil {
			t.Errorf("stop the public resolver: %v", err)
		}
	})
	return self
}

// Gives the site's address to whoever asks for it, and notes who asked. Any other name does not exist.
func (self *net7Resolver) answer(writer dns.ResponseWriter, query *dns.Msg) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.askers = append(self.askers, writer.RemoteAddr().(*net.UDPAddr).AddrPort().Addr().Unmap())
	}()
	reply := new(dns.Msg).SetReply(query)
	if len(query.Question) == 1 && query.Question[0].Name == net7SiteName && query.Question[0].Qtype == dns.TypeA {
		reply.Answer = append(reply.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: net7SiteName, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 0}, A: net.IP(net7SiteAddress.AsSlice()),
		})
	} else {
		reply.Rcode = dns.RcodeNameError
	}
	writer.WriteMsg(reply)
}

// Who has asked so far, in order.
func (self *net7Resolver) Askers() []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.askers)
}

// The site's address as device resolves it, asked again when a datagram is lost, as a stub resolver does. Each question
// that arrives comes from exitIp.
func (self *net7Resolver) resolve(t testing.TB, ctx context.Context, device *itBridgeDevice, exitIp netip.Addr) string {
	t.Helper()
	before := len(self.Askers())
	shown := ""
	awaitPassiveVaultT3(t, ctx, device.name+" to resolve a public name through its exit", func(ctx context.Context) (bool, error) {
		reply, err := net1Lookup(ctx, device, net7ResolverAddress, net7SiteName, dns.TypeA)
		if err != nil {
			return false, nil
		}
		if len(reply.Answer) != 1 {
			return false, fmt.Errorf("the public resolver's answer: %s", reply)
		}
		answer, ok := reply.Answer[0].(*dns.A)
		if !ok || !answer.A.Equal(net.IP(net7SiteAddress.AsSlice())) {
			return false, fmt.Errorf("the public resolver's answer: %s", reply)
		}
		shown = answer.String()
		return true, nil
	})
	askers := self.Askers()[before:]
	if len(askers) == 0 || slices.ContainsFunc(askers, func(asker netip.Addr) bool { return asker != exitIp }) {
		t.Fatalf("the resolver was asked from %v, not from the exit at %s", askers, exitIp)
	}
	return shown
}

// Device resolves nothing, and its question reaches no resolver.
func (self *net7Resolver) refuse(t testing.TB, ctx context.Context, device *itBridgeDevice) {
	t.Helper()
	before := len(self.Askers())
	if reply, err := net1Lookup(ctx, device, net7ResolverAddress, net7SiteName, dns.TypeA); err == nil && reply.Rcode == dns.RcodeSuccess {
		t.Errorf("with its exit gone %s still resolves a public name: %s", device.name, reply)
	}
	if askers := self.Askers()[before:]; len(askers) != 0 {
		t.Errorf("with its exit gone %s's question left from %v", device.name, askers)
	}
}

// Gives every socket of an exit's NAT the address the outside knows it by, one of loopback's.
func net7ExitSource(address netip.Addr) func(network, target string, conn syscall.RawConn) error {
	return func(network, target string, conn syscall.RawConn) error {
		var bindErr error
		err := conn.Control(func(fd uintptr) { bindErr = syscall.Bind(int(fd), &syscall.SockaddrInet4{Addr: address.As4()}) })
		return errors.Join(err, bindErr)
	}
}

// The device leaves its network and joins another: each of its links' connections closes, and opens again once it is
// back. meanwhile runs while it has none.
func net7Roam(t testing.TB, ctx context.Context, wire *itBridgeWire, meanwhile func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	windowClients := func() []*itBridgeWindowClient {
		wire.links.stateLock.Lock()
		defer wire.links.stateLock.Unlock()
		return slices.Clone(wire.links.windowClients)
	}()
	windowClients = slices.DeleteFunc(windowClients, func(windowClient *itBridgeWindowClient) bool { return !windowClient.transport.IsConnected() })
	if len(windowClients) == 0 {
		t.Fatal("the laptop holds no link to roam with")
	}
	await := func(connected bool) {
		t.Helper()
		for _, windowClient := range windowClients {
			for {
				changed := windowClient.transport.ConnectedNotify()
				if windowClient.transport.IsConnected() == connected {
					break
				}
				select {
				case <-changed:
				case <-ctx.Done():
					t.Fatalf("a link's connection did not come to connected=%t: %v", connected, ctx.Err())
				}
			}
		}
	}
	for _, windowClient := range windowClients {
		windowClient.transport.SetEnabled(false)
	}
	await(false)
	meanwhile()
	for _, windowClient := range windowClients {
		windowClient.transport.SetEnabled(true)
	}
	await(true)
}

// Dana's laptop and an agent leave through a machine the network owns. The site and the public resolver see that exit's
// address, IPv6 is refused by the bridge, and when the exit is gone nothing of either leaves by another way, though a
// second exit stands beside it.
func net7OwnedExit(t *testing.T, run *userVariantRun) {
	closing := newCaseClose(t, "NET-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.Seed = 7
		if run.Seed != 0 {
			settings.Seed = run.Seed
		}
		settings.NetworkName = "owned-egress"
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 0
		settings.ForwardHostCount = 2
		settings.ClientCount = 2
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.FollowerBridgeBodyJudge = true
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings.World)
		world := NewItBridgeWorld(t, settings)
		// Join the hosted world and its workers before TestEnv drops their stores.
		defer world.world.Close()
		defer world.Close()
		defer worldRunConfigLogEffects(world.world.T3().Context())()
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()

		laptop, agent, exit, spare := world.clients[0], world.clients[1], world.hosts[0], world.hosts[1]
		reader := world.owner.t3.Follower().Client()
		hearUserNetLog(ctx, t, closing, reader)
		// What a device looks up is between it, its exit and the resolver the exit asks.
		closing.Plant(world.world.T3().Net().Capture(), "the site's name", strings.TrimSuffix(net7SiteName, "."))
		defer world.owner.filer.Register()()
		defer exit.filer.Register()()
		defer spare.filer.Register()()
		service, err := newItBridgeService("owned-exit-site", settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		defer service.close()
		resolver := newNet7Resolver(t)
		site := &itBridgeTarget{name: "isolated egress witness", device: exit, service: service}
		publicSite := netip.AddrPortFrom(net7SiteAddress, service.TcpAddress().Port())
		exitIp, spareIp := netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.3")
		// Each exit reaches the same outside from an address of its own, set up while its NAT is stopped.
		for _, each := range []*struct {
			device *itBridgeDevice
			ip     netip.Addr
		}{{device: exit, ip: exitIp}, {device: spare, ip: spareIp}} {
			each.device.stopWire()
			each.device.dialer.dialer.Control = net7ExitSource(each.ip)
			each.device.dialer.AddSubnet(netip.PrefixFrom(net7SiteAddress, 32), publicSite.Port(), service)
			each.device.dialer.AddSubnet(netip.PrefixFrom(net7ResolverAddress, 32), 53, resolver.service)
			if err := each.device.startWire(); err != nil {
				world.FailProgress(t, "start "+each.device.name, err, nil)
			}
		}

		// Dana may leave through either exit, and her egress names one. The agent's rule lets it leave through that one alone.
		grant := func(device *itBridgeDevice, exits ...*itBridgeDevice) map[string]any {
			via := []string{}
			for _, each := range exits {
				via = append(via, "sidecar:"+each.SidecarId().String())
			}
			return map[string]any{
				"src": []string{"sidecar:" + device.SidecarId().String()}, "dst": []string{"autogroup:internet"}, "via": via,
				"allow": []string{"route"}, "ip": []string{"tcp:" + strconv.Itoa(int(publicSite.Port())), "udp:53"},
			}
		}
		source, err := json.Marshal(map[string]any{"grants": []map[string]any{grant(laptop, exit, spare), grant(agent, exit)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.saveDocument(ctx, string(source), nil); err != nil {
			world.FailProgress(t, "file the egress-only route grants", err, nil)
		}
		if err := world.awaitDocument(ctx); err != nil {
			world.FailProgress(t, "adopt the egress-only route grants", err, nil)
		}
		hearUserNetLog(ctx, t, closing, reader)

		for _, host := range []*itBridgeDevice{exit, spare} {
			exposed := net7File(t, world, host, world.owner, func(origin *sidecar.BridgeFileOrigin) (*sidecar.BridgeFiling, error) {
				return host.filer.Expose(ctx, origin, &sidecar.BridgeRouteRequest{Exit: true})
			}, nil)
			rule, err := world.awaitRule(ctx, host, exposed.RuleId, false)
			if err != nil {
				world.FailProgress(t, "read "+host.name+"'s signed exposure", err, nil)
			}
			if rule == nil || rule.Route.GetKind() != bridge.BridgeRouteKind_BRIDGE_ROUTE_KIND_EXIT {
				t.Fatalf("%s's exposure did not land as an exit route", host.name)
			}
		}
		// The admin requires Dana's default egress through the exit, and she approves.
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
		awaitNet7Exit(t, ctx, laptop, exit, true)
		// The agent's egress names host, and leaves through it only where the agent's rule lets it.
		setAgent := func(host *itBridgeDevice, lets bool) {
			t.Helper()
			net7File(t, world, world.owner, laptop, func(origin *sidecar.BridgeFileOrigin) (*sidecar.BridgeFiling, error) {
				return world.owner.filer.SetEgress(ctx, origin, &sidecar.BridgeEgressRequest{
					Subject: agent.SidecarId(), Mode: bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS, ExitSidecarIds: []sidecar.Id{host.SidecarId()},
				})
			}, nil)
			if lets {
				awaitNet7Exit(t, ctx, agent, host, false)
			} else {
				awaitNet7NoExit(t, ctx, agent)
			}
		}

		devices := []*itBridgeDevice{laptop, agent}
		wires := map[*itBridgeDevice]*itBridgeWire{laptop: laptop.currentWire(), agent: agent.currentWire()}
		beforeDefault := map[*itBridgeDevice]int{}
		for _, device := range devices {
			beforeDefault[device], _ = wires[device].Counts()
		}
		// Nothing of either device takes its own network's way, and nothing leaves through the other exit.
		requireNoLeak := func(when string) {
			t.Helper()
			for _, device := range devices {
				if count, _ := wires[device].Counts(); count != beforeDefault[device] || len(wires[device].links.LocalDials()) != 0 {
					t.Fatalf("%s %s sent %d packets and %q past its exit", when, device.name, count-beforeDefault[device], wires[device].links.LocalDials())
				}
			}
			if dials := spare.dialer.Dials(); len(dials) != 0 {
				t.Fatalf("%s the exit nobody chose dialed %d times, first %s", when, len(dials), dials[0].Address)
			}
			if !wires[laptop].bridge.Status().DefaultEgressRequired {
				t.Fatalf("%s the laptop no longer holds the network's requirement", when)
			}
		}

		// The agent's egress may name another exit. Its rule requires this one, so its default route goes nowhere.
		setAgent(spare, false)
		net7RefuseTcp(t, ctx, wires[agent], "tcp4", publicSite)
		resolver.refuse(t, ctx, agent)
		requireNoLeak("with an exit its rule leaves out")
		setAgent(exit, true)

		ipv6Site := netip.AddrPortFrom(netip.MustParseAddr("2001:db8:7::71"), publicSite.Port())
		for _, device := range devices {
			net7ReachSite(t, ctx, world, device, site, publicSite, exitIp)
			resolver.resolve(t, ctx, device, exitIp)
			net7RefuseIpv6(t, ctx, wires[device], ipv6Site)
		}
		beforeDials, beforeArrivals := len(exit.dialer.Dials()), len(service.Arrivals())
		for _, address := range []netip.Addr{netip.MustParseAddr("192.168.9.10"), netip.MustParseAddr("100.100.1.23")} {
			net7RefuseTcp(t, ctx, wires[laptop], "tcp4", netip.AddrPortFrom(address, publicSite.Port()))
		}
		if len(exit.dialer.Dials()) != beforeDials || len(service.Arrivals()) != beforeArrivals {
			t.Fatal("a private or overlay destination reached the owned exit's dialer")
		}
		requireNoLeak("while the exit runs")

		// Dana's laptop changes networks with a connection open. The connection stands, and the site still sees the exit.
		flow := openNet2Lan(t, ctx, world, laptop, publicSite)
		defer flow.conn.Close()
		flow.replyFrom(t, site)
		net7Roam(t, ctx, wires[laptop], func() { requireNoLeak("between two networks") })
		flow.replyFrom(t, site)
		if arrivals := service.Arrivals()[beforeArrivals:]; len(arrivals) != 2 || arrivals[0].Peer != arrivals[1].Peer || arrivals[1].Peer.Addr().Unmap() != exitIp {
			t.Fatalf("the roaming laptop's connection did not stay the exit's: %+v", arrivals)
		}
		showUserNet(closing, "the laptop", "a lookup", resolver.resolve(t, ctx, laptop, exitIp), net7SiteName, net7SiteAddress.String())
		requireNoLeak("after the laptop roamed")

		// The exit stops and returns.
		outage := func(meanwhile func()) {
			t.Helper()
			exit.stopWire()
			beforeDials, beforeArrivals := len(exit.dialer.Dials()), len(service.Arrivals())
			for _, device := range devices {
				net7RefuseTcp(t, ctx, wires[device], "tcp4", publicSite)
				resolver.refuse(t, ctx, device)
				net7RefuseIpv6(t, ctx, wires[device], ipv6Site)
			}
			meanwhile()
			if len(service.Arrivals()) != beforeArrivals || len(exit.dialer.Dials()) != beforeDials {
				t.Fatal("traffic reached the site during the exit's outage")
			}
			requireNoLeak("during the exit's outage")
			if err := exit.startWire(); err != nil {
				world.FailProgress(t, "restart the same owned exit", err, nil)
			}
			if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
				world.FailProgress(t, "the restarted exit's hosted policy", err, nil)
			}
			for _, device := range devices {
				net7ReachSite(t, ctx, world, device, site, publicSite, exitIp)
				resolver.resolve(t, ctx, device, exitIp)
				net7RefuseIpv6(t, ctx, wires[device], ipv6Site)
			}
			requireNoLeak("after the exit's return")
		}
		outage(func() {})
		if run.Chaos {
			// The exit goes again, this time with a connection of Dana's open. It ends or stalls, and never moves elsewhere.
			open := openNet2Lan(t, ctx, world, laptop, publicSite)
			defer open.conn.Close()
			open.replyFrom(t, site)
			outage(func() {
				if err := open.conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				open.conn.Write(itBridgeRequest(laptop.name, world.nonce(), publicSite.String()))
				if line, err := open.reader.ReadString('\n'); err == nil {
					t.Errorf("a connection was answered with its exit gone: %q", line)
				}
			})
			run.AddFaults(1)
		}
		t.Log("the site saw the required exit before and after it was gone, and nothing left another way")
		closing.expect(&caseNetwork{
			network: world.network.T3Network, client: reader, reached: true,
			deviceNames: map[sidecar.Id]string{
				world.owner.SidecarId(): "the admin's device", laptop.SidecarId(): "the laptop", agent.SidecarId(): "the agent",
				exit.SidecarId(): "the exit", spare.SidecarId(): "the spare exit",
			},
			statements: []string{
				"sidecar_admit by the admin's device", "sidecar_admit by the admin's device", "sidecar_admit by the admin's device",
				"sidecar_admit by the admin's device", "bridge_address by the exit", "bridge_address by the spare exit",
				"bridge_route by the exit", "bridge_route by the spare exit",
				"bridge_egress by the admin's device", "bridge_egress by the admin's device", "bridge_egress by the admin's device",
			},
		})
		closing.finish(ctx, t)
	})
}

// Waits until device's compiled rules and bridge send its default traffic through exit alone, required or not.
func awaitNet7Exit(t testing.TB, ctx context.Context, device *itBridgeDevice, exit *itBridgeDevice, required bool) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, device.name+"'s verified egress through "+exit.name, func(context.Context) (bool, error) {
		rules, err := compiledBridgeRules(device)
		if err != nil || rules == nil {
			return false, nil
		}
		egress := rules.GetEgress()
		links := egress.GetExits()
		status := device.currentWire().bridge.Status()
		return status.DefaultEgressRequired == required && status.EgressExitCount == 1 && egress.GetRequireDefaultEgress() == required &&
			len(links) == 1 && bytes.Equal(links[0].GetTargetSidecarId(), exit.SidecarId().Bytes()), nil
	})
}

// Waits until device's compiled rules and bridge hold its egress to exits of which none may let it out: a subject's
// default route goes to an approved exit, or nowhere (DESIGN 17.9), so it links to none, and does not fall back to auto.
func awaitNet7NoExit(t testing.TB, ctx context.Context, device *itBridgeDevice) {
	t.Helper()
	const exits = bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS
	awaitPassiveVaultT3(t, ctx, device.name+"'s verified egress through no exit", func(context.Context) (bool, error) {
		rules, err := compiledBridgeRules(device)
		if err != nil || rules == nil {
			return false, nil
		}
		status := device.currentWire().bridge.Status()
		return status.EgressMode == exits && status.EgressExitCount == 0 &&
			rules.GetEgress().GetMode() == exits && len(rules.GetEgress().GetExits()) == 0, nil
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
func net7ReachSite(t testing.TB, ctx context.Context, world *ItBridgeWorld, device *itBridgeDevice, site *itBridgeTarget,
	address netip.AddrPort, exitIp netip.Addr) {
	t.Helper()
	before := len(site.service.Arrivals())
	flow := openNet2Lan(t, ctx, world, device, address)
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
