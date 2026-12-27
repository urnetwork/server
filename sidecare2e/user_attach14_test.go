//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-14 (QD-1582, QD-1585, QD-1586, QD-1695): Dana's network lets her phone reach two of her laptop's ports, and
// both hold a connection. She hides one. The laptop's bridge first drops the port from its set, then moves the policy's
// generation, and only then closes that port's connection: the other one carries on, and nobody signs or publishes a
// rule again. Then her lists are full. Discovery's hides, the laptop's labels and the phone's own hides and labels each
// refuse one more and leave their sealed file alone, while a hide she already made, the whole device's hide, a confirmed
// unhide and a cleared label are still taken.
//
// The policy's file goes through ur acl push, the laptop's acts through ur listeners and ur bridge discovery, and the
// phone's through its app. The listeners component, its socket tables, discovery, the bridge's hook and NAT, the hosted
// repo and the sealed stores are the product's. The laptop's services stand on this host's wildcard addresses.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// what each of the laptop's lists, and each of the phone's, may hold
	attach14LimitCount = 3
	// the laptop's address on its own LAN, where its services answer a flow that came over the overlay
	attach14LanAddress = "192.0.2.80"

	// the laptop's services: two the rule names and one it leaves out
	attach14KeptPort   uint16 = 3000
	attach14HiddenPort uint16 = 5173
	attach14OtherPort  uint16 = 4000

	attach14Labels = "a label on the laptop"
	attach14Site   = "Dana's garden shop preview"
)

// One of Dana's two devices: its bridge, its listeners and the directory its sealed files are in.
type attach14Device struct {
	peer      *itBridgeDevice
	core      *sidecar.Sidecar
	component *sidecar.ListenersComponent
	directory string
}

// The case's cast.
type attach14Case struct {
	world   *ItBridgeWorld
	closing *caseClose
	laptop  *attach14Device
	phone   *attach14Device
	address netip.Addr
	cli     *userGatewayCli
	app     *sdk.Sidecar
	// each service on the laptop, by its port
	services map[uint16]*itBridgeService
	// what ends the listeners and discovery, oldest first
	closes []func()
}

// Ends what openAttach14 started beside the bridges, newest first, as ur daemon does before its bridges stop.
func (self *attach14Case) close() {
	for _, end := range slices.Backward(self.closes) {
		end()
	}
}

// See the file's comment.
func TestE2eUserAttach14(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "ATTACH-14", nil)
	executable := buildUserGatewayUr(t)
	qualification := qualifyUserReview(t, "ATTACH-14", 1)
	closing.leaveOut("the case buys and sends nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the network's log around each step: one base for the pushed policy and none for a hide or a label", sidecartest.CaseCheckRecord)
	stores := t.TempDir()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultItBridgeSettings()
		settings.Seed, settings.NetworkName, settings.HostedConfig = 14, "dana-attach14", true
		settings.SubnetCount, settings.ForwardCount, settings.ForwardHostCount = 0, 0, 0
		settings.CampusPrefix, settings.ClientCount = netip.Prefix{}, 1
		settings.DeviceSettings = func(name string, sidecarSettings *sidecar.SidecarSettings) {
			listeners := sidecarSettings.Listeners
			listeners.LabelMaxCount = attach14LimitCount
			listeners.PublishDelay, listeners.PublishMinInterval = time.Second, time.Second
			listeners.AcknowledgmentRecheckInterval = time.Second
			// no other program's port may come or go while the case holds the set's change
			listeners.PollInterval = time.Hour
		}
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.World.T3.Sidecar.StoreBackendForDevice = func(name string) (sidecar.SidecarStoreBackend, error) {
			directory := filepath.Join(stores, name)
			if err := os.MkdirAll(directory, 0o700); err != nil {
				return nil, err
			}
			return sidecar.NewSidecarOsBackend(directory)
		}
		settings.World.SidecarYamlLines = append(settings.World.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		closing.join(settings.World)
		world := NewItBridgeWorld(t, settings)
		defer world.world.Close()
		defer world.Close()
		closing.Plant(world.world.T3().Net().Capture(), "port label", attach14Site)
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()

		self := openAttach14(t, ctx, world, closing, stores, executable)
		defer self.close()
		self.narrow(t, ctx, qualification)
		self.fillLaptop(t, ctx)
		self.fillPhone(t, ctx)

		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// Brings Dana's two devices up, the laptop publishing the list she confirmed at its terminal.
func openAttach14(t testing.TB, ctx context.Context, world *ItBridgeWorld, closing *caseClose, stores string, executable string) *attach14Case {
	t.Helper()
	// Dana's laptop signs the network's policy and serves; it starts its bridge as her phone did
	if err := world.owner.startWire(); err != nil {
		t.Fatal(err)
	}
	world.devices = append(world.devices, world.owner)
	self := &attach14Case{world: world, closing: closing, services: map[uint16]*itBridgeService{}}

	vaultId, err := createWorldMemberVault(ctx, world.network)
	if err != nil {
		world.FailProgress(t, "Dana's vault", err, nil)
	}
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "attach14-disclosure", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	open := func(peer *itBridgeDevice) *attach14Device {
		if _, err := worldKeysAwaitGeneration(ctx, peer.t3, vaultId, 1, defaultWorldKeysSettings()); err != nil {
			world.FailProgress(t, peer.name+" holds the vault's key", err, nil)
		}
		core := peer.t3.Sidecar()
		policy, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
			t.Fatal(err)
		}
		component, err := core.Listeners()
		if err != nil {
			t.Fatal(err)
		}
		return &attach14Device{peer: peer, core: core, component: component, directory: filepath.Join(stores, peer.t3.Name)}
	}
	self.laptop, self.phone = open(world.owner), open(world.clients[0])

	lan := netip.MustParseAddr(attach14LanAddress)
	for _, port := range []uint16{attach14KeptPort, attach14HiddenPort, attach14OtherPort} {
		self.services[port] = attach14Serve(t, fmt.Sprintf("laptop-%d", port), port)
		self.laptop.peer.dialer.AddSubnet(netip.PrefixFrom(lan, 32), port, self.services[port])
	}
	self.laptop.peer.currentWire().bridge.SetLocalAddresses([]netip.Addr{lan})

	discoverySettings := sidecar.DefaultBridgeDiscoverySettings()
	discoverySettings.HideCount = attach14LimitCount
	discovery, removeDiscovery := attachItBridgeDiscovery(t, self.laptop.peer, &sidecar.BridgeDiscoveryArgs{
		Listed: func() []*sidecar.BridgeDiscoveryListedEntry {
			return self.laptop.component.ListedSet().DiscoveryEntries()
		},
		HidesChanged: self.laptop.component.HideSetChanged,
		HostLabel:    func() string { return "dana-laptop" },
		Settings:     discoverySettings,
	})
	self.closes = append(self.closes, removeDiscovery)
	discoverer, err := sidecar.NewListenersDiscoverer(self.laptop.peer.t3.Settings.Listeners)
	if err != nil {
		t.Fatal(err)
	}
	self.bind(t, self.laptop, &sidecar.ListenersDaemonHostArgs{
		Discoverer: discoverer,
		Discovery:  discovery,
		OnListed:   func(set *sidecar.ListenersListedSet) { discovery.ViewingChanged() },
		InterfaceAddresses: func() []netip.Addr {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), lan}
		},
	})
	// a phone lists no sockets and runs no discovery, so its hides are its own
	self.bind(t, self.phone, &sidecar.ListenersDaemonHostArgs{})

	self.cli = newUserModelPolicyCli(t, ctx, executable, self.laptop.core, slices.Concat(
		sidecar.DaemonComputeDisclosureMethods(nil), userFlAclMethods(), sidecar.NewDaemonListeners(nil).Methods(),
		sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
			Component: func(networkId sidecar.Id, running *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent {
				return discovery
			},
		}).Methods())...)
	self.app = net6SdkApp(t, ctx, self.phone.core, sidecar.NewDaemonListeners(nil).Methods())

	// Dana reads what listing shows the network, then confirms this laptop's first list
	first := self.cli.converse(ctx, []userFlAnswer{
		{question: "listeners:publish", until: "or anything else for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment},
		{question: "Publish this device's list to the network?", reply: "y"},
	}, "listeners")
	if first.err != nil {
		t.Fatalf("ur listeners: %v\n%s", first.err, first.output)
	}
	awaitPassiveVaultT3(t, ctx, "the laptop's own overlay address", func(ctx context.Context) (bool, error) {
		addresses := self.laptop.peer.currentWire().bridge.Status().Addresses
		if len(addresses) == 0 {
			return false, nil
		}
		self.address = addresses[0]
		return true, nil
	})
	return self
}

// Binds a device's listeners beside its bridge as ur daemon does (cli/cmd_listeners_wire.go, a main package this test
// cannot import).
func (self *attach14Case) bind(t testing.TB, host *attach14Device, args *sidecar.ListenersDaemonHostArgs) {
	t.Helper()
	role := host.peer.currentWire().bridge
	args.Sink = &attach14Sink{bridge: role}
	args.Reach = attach14Reach
	args.Overlay = func() bool { return true }
	if filer := host.peer.filer; filer != nil {
		args.ClaimAddress = func(ctx context.Context) error {
			if 0 < len(role.Status().Addresses) {
				return nil
			}
			_, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
			return err
		}
	}
	unbind, err := host.core.BindListenersDaemon(args)
	if err != nil {
		t.Fatalf("bind %s's listeners: %v", host.peer.name, err)
	}
	removeChange := role.AddChangeCallback(host.component.Changed)
	self.closes = append(self.closes, func() {
		removeChange()
		unbind()
	})
}

// The hook's listed set over a bridge, as ur daemon's sink is.
type attach14Sink struct {
	bridge *device.Bridge
}

// See sidecar.ListenersHookSink.
func (self *attach14Sink) SetListed(set *sidecar.ListenersListedSet, generation uint64) error {
	return self.bridge.SetListedPorts(attach14DevicePorts(set.Ports()), generation)
}

// See sidecar.ListenersHookSink.
func (self *attach14Sink) Remove(ports []sidecar.ListenersListedPort) error {
	return self.bridge.RemoveListedPorts(attach14DevicePorts(ports))
}

// A listeners protocol's IP protocol number.
func attach14IpProtocol(listed protocol.ListenersProtocol) uint32 {
	if listed == protocol.ListenersProtocol_LISTENERS_PROTOCOL_UDP {
		return 17
	}
	return 6
}

// The listed ports as the device role takes them.
func attach14DevicePorts(ports []sidecar.ListenersListedPort) []device.BridgeListedPort {
	listed := make([]device.BridgeListedPort, 0, len(ports))
	for _, port := range ports {
		listed = append(listed, device.BridgeListedPort{Protocol: attach14IpProtocol(port.Protocol), Port: port.Port})
	}
	return listed
}

// A viewer's badge by the hook's own code, as ur daemon reads it.
func attach14Reach(query *sidecar.ListenersReachQuery) sidecar.ListenersReach {
	result := device.BridgeListenerReach(query.State, attach14DevicePorts(query.Listed.Ports()), connect.Id(query.Viewer),
		attach14IpProtocol(query.Protocol), query.Port, query.Now, nil)
	switch result.Verdict {
	case device.BridgeListenerReachAllowAll:
		return sidecar.ListenersReach{Verdict: sidecar.ListenersReachAllowAll}
	case device.BridgeListenerReachListenersRule:
		return sidecar.ListenersReach{Verdict: sidecar.ListenersReachListenersRule}
	case device.BridgeListenerReachRule:
		return sidecar.ListenersReach{Verdict: sidecar.ListenersReachRule, RuleId: result.GrantId}
	case device.BridgeListenerReachShared:
		return sidecar.ListenersReach{Verdict: sidecar.ListenersReachShared}
	}
	return sidecar.ListenersReach{Verdict: sidecar.ListenersReachBlocked}
}

// A service answering on every address of the host at port, as a development server does.
func attach14Serve(t testing.TB, owner string, port uint16) *itBridgeService {
	t.Helper()
	service, err := newItBridgeService(owner, 4096)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.close)
	every := net6Listen(t, "0.0.0.0", port)
	loopback := func() net.Listener {
		service.stateLock.Lock()
		defer service.stateLock.Unlock()
		loopback := service.tcp
		service.tcp = every.Listener
		return loopback
	}()
	loopback.Close()
	service.workers.Go(func() { service.acceptTcp(every) })
	return service
}

// Step 1: the rule's two ports from the policy's text to a flow, then one of them hidden under both flows.
func (self *attach14Case) narrow(t testing.TB, ctx context.Context, qualification *userReviewQualification) {
	t.Helper()
	laptop, phone, world := self.laptop, self.phone, self.world
	role := laptop.peer.currentWire().bridge

	// a range that runs backward is refused before Dana is asked anything
	before := self.log(t)
	refused := self.cli.converse(ctx, nil, "acl", "push", self.policyFile(t, "backward.json", "tcp:3000", "tcp:5173-5100"))
	self.closing.Screens().Showed("laptop", "the refused policy", refused.output)
	self.closing.Screens().SaysError("laptop", "the refused policy", "a port range running backward", "backward.json and push it again")
	if refused.err == nil || !strings.Contains(refused.output, "a port range running backward") {
		t.Fatalf("ur acl push of a range that runs backward: %v\n%s", refused.err, refused.output)
	}
	if after := self.log(t); after != before {
		t.Fatalf("the refused policy moved the network's log from %d to %d", before, after)
	}
	ports := self.policyFile(t, "ports.json", "tcp:3000", "tcp:5173")
	push := func() *userFlTerminal {
		return self.cli.converse(ctx, []userFlAnswer{{question: "sign and save this policy as the network's?", reply: "y"}}, "acl", "push", ports)
	}
	if qualification.falls() {
		// api took the policy and its answer is lost: she is not told that it is saved, though it is in force, and saves it
		// again
		base := world.tip()
		lost := qualification.put(t, world.world, userLostConfigBase())
		if unheard := push(); unheard.err == nil || strings.Contains(unheard.output, "the policy is saved") {
			t.Fatalf("ur acl push whose answer was lost: %v\n%s", unheard.err, unheard.output)
		}
		lost()
		if err := laptop.peer.t3.Follower().Client().CatchUp(ctx); err != nil || world.tip() <= base {
			t.Fatalf("the policy whose answer was lost stands at %d, after %d: %v", world.tip(), base, err)
		}
	}
	pushed := push()
	for pushed.err != nil && strings.Contains(pushed.output, "Run the ACL preview again") && ctx.Err() == nil {
		// a statement of her phone came between the preview and her yes, which saved nothing, and she does as it says
		pushed = push()
	}
	if pushed.err != nil || !strings.Contains(pushed.output, "the policy is saved") {
		t.Fatalf("ur acl push of the laptop's two ports: %v\n%s", pushed.err, pushed.output)
	}
	if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
		world.FailProgress(t, "adopt the listener rule", err, nil)
	}
	self.requireRows(t)

	// what the phone shows is what it reaches
	self.awaitPhoneList(t, ctx, "the rule's two ports reachable and the third blocked", map[uint16]string{
		attach14KeptPort: "reachable", attach14HiddenPort: "reachable", attach14OtherPort: "blocked",
	})
	net1AwaitTarget(t, ctx, world, phone.peer, laptop.peer, self.address)
	kept, hidden := self.openFlow(t, ctx, attach14KeptPort), self.openFlow(t, ctx, attach14HiddenPort)
	self.requireRefused(t, ctx, attach14OtherPort)

	tip, saved, rules, generation := world.tip(), self.log(t), self.compiled(t), role.EgressHook().PolicyGeneration()
	barriers := world.world.T3().Net().Barriers()
	moving, closing := sidecartest.BarrierSite("bridge_egress.advance.before", ""), sidecartest.BarrierSite("bridge_listeners.close.before", "")
	for _, site := range []string{moving, closing} {
		if err := barriers.Arm(site, "", 0); err != nil {
			t.Fatal(err)
		}
		// a failure below must leave nothing held; once released, there is nothing here to release
		defer func() { _ = barriers.Release(site) }()
	}
	hide := self.cli.converseAside(ctx, nil, "listeners", "hide", "5173")
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// first the port leaves the set, under the generation both flows were admitted at
	if err := barriers.AwaitHeld(step, moving, ""); err != nil {
		t.Fatalf("the hidden port never left the hook's set: %v", err)
	}
	if ports := attach14Listed(role); slices.Contains(ports, attach14HiddenPort) || !slices.Contains(ports, attach14KeptPort) {
		t.Errorf("before the generation moves the hook lists %v", ports)
	}
	if now := role.EgressHook().PolicyGeneration(); now != generation {
		t.Errorf("the generation moved from %d to %d before the set changed", generation, now)
	}
	kept.requireEcho(t, world)
	hidden.requireEcho(t, world)
	if err := barriers.Release(moving); err != nil {
		t.Fatal(err)
	}

	// then the generation moves, and only the port's flow is closed at it
	if err := barriers.AwaitHeld(step, closing, ""); err != nil {
		t.Fatalf("the hook never came to close the hidden port's flow: %v", err)
	}
	if now := role.EgressHook().PolicyGeneration(); now != generation+1 {
		t.Errorf("the generation is %d when the flow is closed, %d before", now, generation)
	}
	kept.requireEcho(t, world)
	hidden.requireEcho(t, world)
	if err := barriers.Release(closing); err != nil {
		t.Fatal(err)
	}
	done := <-hide
	self.closing.Screens().Showed("laptop", "the hidden port", done.output)
	self.closing.Screens().Says("laptop", "the hidden port", "hidden     5173")
	if done.err != nil || !strings.Contains(done.output, "hidden     5173") {
		t.Fatalf("ur listeners hide 5173: %v\n%s", done.err, done.output)
	}
	hidden.requireEnded(t, world)
	kept.requireEcho(t, world)
	self.requireRefused(t, ctx, attach14HiddenPort)
	kept.requireEcho(t, world)
	self.awaitPhoneList(t, ctx, "the hidden port gone", map[uint16]string{attach14KeptPort: "reachable", attach14OtherPort: "blocked"})

	// nobody signed or published a rule for it
	if world.tip() != tip || self.log(t) != saved {
		t.Errorf("hiding a port moved the network's log from base %d with %d saves to base %d with %d", tip, saved, world.tip(), self.log(t))
	}
	if !bytes.Equal(self.compiled(t), rules) {
		t.Error("hiding a port changed the rules the laptop compiled")
	}
	if now := role.EgressHook().PolicyGeneration(); now != generation+1 {
		t.Errorf("one hidden port moved the generation from %d to %d", generation, now)
	}
	kept.conn.Close()
}

// Step 2 on the laptop: discovery's hides, which its listeners share, and its own labels, each at its limit.
func (self *attach14Case) fillLaptop(t testing.TB, ctx context.Context) {
	t.Helper()
	laptop := self.laptop
	role := laptop.peer.currentWire().bridge
	const refusedHide, refusedLabel = "the hide set holds its limit of 3", "this device keeps its limit of 3 labels"

	// port 5173 is in the set from step 1; a printer's name and another port fill it
	self.run(t, ctx, "hide Office Printer._ipp._tcp", nil, "bridge", "discovery", "hide", "Office Printer._ipp._tcp")
	self.run(t, ctx, "hidden     4000", nil, "listeners", "hide", "4000")
	hides := laptop.sealed(t, "discovery.json")
	kept := self.openFlow(t, ctx, attach14KeptPort)
	for _, more := range [][]string{{"listeners", "hide", "3000"}, {"bridge", "discovery", "hide", "8080"}} {
		self.refuse(t, ctx, refusedHide, "unhide one first", nil, more...)
	}
	laptop.requireSealed(t, "discovery.json", hides)
	if ports := attach14Listed(role); !slices.Contains(ports, attach14KeptPort) {
		t.Errorf("a refused hide took the port from the hook, which lists %v", ports)
	}
	kept.requireEcho(t, self.world)

	// at the limit: a hide she already made, the device whole, then each unhide by her own word
	self.run(t, ctx, "hidden     5173", nil, "listeners", "hide", "5173")
	self.run(t, ctx, "hidden     device", nil, "listeners", "hide", "device")
	kept.requireEnded(t, self.world)
	awaitPassiveVaultT3(t, ctx, "the hidden laptop to list nothing", func(ctx context.Context) (bool, error) {
		return len(attach14Listed(role)) == 0, nil
	})
	self.awaitPhoneList(t, ctx, "nothing of the hidden laptop", map[uint16]string{})

	hides = laptop.sealed(t, "discovery.json")
	const again = "Unhide 5173? Every device of the network sees it again"
	unasked, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	output, err := runUserCliWithoutTty(self.cli.command(unasked, self.cli.executable, "listeners", "unhide", "5173"))
	cancel()
	if err == nil {
		t.Errorf("ur listeners unhide ran with nobody at a terminal:\n%s", output)
	}
	if declined := self.cli.converse(ctx, []userFlAnswer{{question: again, reply: "n"}}, "listeners", "unhide", "5173"); declined.err == nil {
		t.Errorf("a declined unhide went on:\n%s", declined.output)
	}
	laptop.requireSealed(t, "discovery.json", hides)
	self.run(t, ctx, "unhidden   5173", []userFlAnswer{{question: again, reply: "y"}}, "listeners", "unhide", "5173")
	self.run(t, ctx, "unhidden   device", []userFlAnswer{{question: "Unhide device?", reply: "y"}}, "listeners", "unhide", "device")
	awaitPassiveVaultT3(t, ctx, "the laptop's ports back in the hook", func(ctx context.Context) (bool, error) {
		ports := attach14Listed(role)
		return slices.Contains(ports, attach14KeptPort) && slices.Contains(ports, attach14HiddenPort) && !slices.Contains(ports, attach14OtherPort), nil
	})
	self.openFlow(t, ctx, attach14HiddenPort).conn.Close()
	// the unhide made room for one
	self.run(t, ctx, "hidden     8080", nil, "listeners", "hide", "8080")

	hides = laptop.sealed(t, "discovery.json")
	label := func(port string, text string) []userFlAnswer {
		return []userFlAnswer{{question: fmt.Sprintf("Label %s %q for every device of the network to read?", port, text), reply: "y"}}
	}
	self.run(t, ctx, "labeled    3000", label("3000", attach14Site), "listeners", "label", "3000", attach14Site)
	self.run(t, ctx, "labeled    5173", label("5173", "Storybook"), "listeners", "label", "5173", "Storybook")
	self.run(t, ctx, "labeled    4000", label("4000", "Local API"), "listeners", "label", "4000", "Local API")
	labels := laptop.sealed(t, "labels.json")
	self.refuse(t, ctx, refusedLabel, "clear one first", label("8080", "One more"), "listeners", "label", "8080", "One more")
	laptop.requireSealed(t, "labels.json", labels)
	self.closing.Effects().Refused(attach14Labels, "8080 One more")
	// a label she already gave may change, and one is cleared, with the list full
	self.run(t, ctx, "labeled    5173", label("5173", "Storybook, redrawn"), "listeners", "label", "5173", "Storybook, redrawn")
	self.run(t, ctx, "cleared    4000", []userFlAnswer{{question: "Clear the label of 4000?", reply: "y"}}, "listeners", "label", "4000", "--clear")
	laptop.requireSealed(t, "discovery.json", hides)

	self.closing.Effects().Did(attach14Labels, "3000 "+attach14Site)
	self.closing.Effects().Did(attach14Labels, "5173 Storybook, redrawn")
	self.closing.Effects().Read(attach14Labels, func(ctx context.Context) ([]string, error) { return self.phoneLabels() })
	awaitPassiveVaultT3(t, ctx, "the laptop's labels on Dana's phone", func(ctx context.Context) (bool, error) {
		labels, err := self.phoneLabels()
		return slices.Equal(labels, []string{"3000 " + attach14Site, "5173 Storybook, redrawn"}), err
	})
	self.closing.Screens().Reads("phone", "the laptop's ports", func(ctx context.Context) (string, error) {
		labels, err := self.phoneLabels()
		return strings.Join(labels, "\n"), err
	})
	self.closing.Screens().Says("phone", "the laptop's ports", attach14Site, "Storybook, redrawn")
}

// Step 2 on the phone, whose hides and labels are both in its listeners' own file, each bounded apart.
func (self *attach14Case) fillPhone(t testing.TB, ctx context.Context) {
	t.Helper()
	listeners := self.app.Listeners()
	take := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("the phone's app %s: %v", what, err)
		}
	}
	for index := range int64(attach14LimitCount) {
		take("labels a port", listeners.Label(9000+index, "tcp", fmt.Sprintf("phone service %d", index), ""))
	}
	full := self.phone.sealed(t, "labels.json")
	if err := listeners.Label(9100, "tcp", "one more", ""); err == nil || !strings.Contains(err.Error(), "its limit of 3 labels; clear one first") {
		t.Errorf("the phone's app labels past its limit: %v", err)
	}
	self.phone.requireSealed(t, "labels.json", full)
	// the labels being full bounds no hide
	for index := range int64(attach14LimitCount) {
		take("hides a port", listeners.Hide(9200+index, "tcp", true))
	}
	full = self.phone.sealed(t, "labels.json")
	if err := listeners.Hide(9300, "tcp", true); err == nil || !strings.Contains(err.Error(), "its limit of 3 hides; unhide one first") {
		t.Errorf("the phone's app hides past its limit: %v", err)
	}
	self.phone.requireSealed(t, "labels.json", full)
	take("repeats a hide", listeners.Hide(9200, "tcp", true))
	take("hides the phone", listeners.HideDevice(true))
	take("shows the phone again", listeners.HideDevice(false))
	take("unhides a port", listeners.Hide(9200, "tcp", false))
	take("clears a label", listeners.Label(9000, "tcp", "", ""))
	take("hides another port in its place", listeners.Hide(9300, "tcp", true))
	take("labels another port in its place", listeners.Label(9100, "tcp", "one more", ""))
}

// Runs a command of Dana's at the laptop that says want.
func (self *attach14Case) run(t testing.TB, ctx context.Context, want string, answers []userFlAnswer, args ...string) {
	t.Helper()
	ended := self.cli.converse(ctx, answers, args...)
	if ended.err != nil || !strings.Contains(ended.output, want) {
		t.Fatalf("ur %v did not say %q: %v\n%s", args, want, ended.err, ended.output)
	}
}

// Runs a command the laptop must refuse for reason, saying what makes room.
func (self *attach14Case) refuse(t testing.TB, ctx context.Context, reason string, nextStep string, answers []userFlAnswer, args ...string) {
	t.Helper()
	ended := self.cli.converse(ctx, answers, args...)
	name := "ur " + strings.Join(args, " ")
	self.closing.Screens().Showed("laptop", name, ended.output)
	self.closing.Screens().SaysError("laptop", name, reason, nextStep)
	if ended.err == nil || !strings.Contains(ended.output, reason) || !strings.Contains(ended.output, nextStep) {
		t.Errorf("%s past the limit: %v\n%s", name, ended.err, ended.output)
	}
}

// A policy file with one rule: the phone may dial the laptop's listeners at ports.
func (self *attach14Case) policyFile(t testing.TB, name string, ports ...string) string {
	t.Helper()
	policy, err := json.Marshal(map[string]any{"grants": []map[string]any{{
		"src": []string{"sidecar:" + self.phone.peer.SidecarId().String()}, "dst": []string{"listener:sidecar:" + self.laptop.peer.SidecarId().String()},
		"allow": []string{"dial"}, "ip": ports,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(self.cli.home, name)
	if err := os.WriteFile(path, policy, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// How many config bases the laptop's log holds.
func (self *attach14Case) log(t testing.TB) int {
	t.Helper()
	entries, err := self.laptop.core.AclLog()
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// The rules the laptop's bridge compiled last, as bytes.
func (self *attach14Case) compiled(t testing.TB) []byte {
	t.Helper()
	compiled := self.laptop.peer.currentWire().component.Compiled()
	if compiled == nil || compiled.State == nil {
		t.Fatal("the laptop's bridge compiled no rules")
	}
	return slices.Clone(compiled.State.GetRules())
}

// The phone's rows at the laptop hold the rule's two ports and nothing else of its listeners.
func (self *attach14Case) requireRows(t testing.TB) {
	t.Helper()
	rules, err := compiledBridgeRules(self.laptop.peer)
	if err != nil {
		t.Fatal(err)
	}
	ports := []string{}
	for _, subject := range rules.GetSubjects() {
		if !bytes.Equal(subject.GetSidecarId(), self.phone.peer.SidecarId().Bytes()) {
			continue
		}
		for _, row := range subject.GetListener() {
			for _, each := range row.GetPorts() {
				ports = append(ports, fmt.Sprintf("%d:%d-%d", row.GetProtocol(), each.GetFirst(), each.GetLast()))
			}
			if len(row.GetPorts()) == 0 {
				ports = append(ports, fmt.Sprintf("%d:every port", row.GetProtocol()))
			}
		}
		if len(subject.GetDial()) != 0 {
			t.Errorf("a listener rule compiled dial rows: %v", subject.GetDial())
		}
	}
	slices.Sort(ports)
	if want := []string{"6:3000-3000", "6:5173-5173"}; !slices.Equal(ports, want) {
		t.Fatalf("the phone's listener rows at the laptop are %v, want %v", ports, want)
	}
}

// What the phone's app shows of the laptop: its entries, by the services' ports.
func (self *attach14Case) phoneEntries() ([]*sidecar.ListenersAppEntry, error) {
	raw, err := self.app.Listeners().List("{}")
	if err != nil {
		return nil, err
	}
	list := &sidecar.ListenersAppList{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		return nil, err
	}
	entries := []*sidecar.ListenersAppEntry{}
	for _, host := range list.Devices {
		if host.Sidecar != self.laptop.peer.SidecarId().String() {
			continue
		}
		for _, entry := range host.Entries {
			// the process this world runs in has ports of its own
			if self.services[uint16(entry.Port)] != nil && entry.Proto == "tcp" {
				entries = append(entries, entry)
			}
		}
	}
	return entries, nil
}

// The labels the phone reads at the laptop's ports, in the ports' order.
func (self *attach14Case) phoneLabels() ([]string, error) {
	entries, err := self.phoneEntries()
	if err != nil {
		return nil, err
	}
	labels := []string{}
	for _, entry := range entries {
		if entry.DescBy == "label" {
			labels = append(labels, fmt.Sprintf("%d %s", entry.Port, entry.Desc))
		}
	}
	slices.Sort(labels)
	return labels, nil
}

// Waits for the phone's app to show the laptop's services as want, each port with its badge.
func (self *attach14Case) awaitPhoneList(t testing.TB, ctx context.Context, what string, want map[uint16]string) {
	t.Helper()
	last := "nothing"
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		entries, err := self.phoneEntries()
		if err != nil {
			t.Fatalf("the phone's list: %v", err)
		}
		shown, matched := []string{}, len(entries) == len(want)
		for _, entry := range entries {
			shown = append(shown, fmt.Sprintf("%s %s %s", entry.Address, entry.Badge, entry.Rule))
			address := netip.AddrPortFrom(self.address, uint16(entry.Port)).String()
			matched = matched && entry.Address == address && want[uint16(entry.Port)] == entry.Badge
		}
		if matched {
			return
		}
		last = strings.Join(shown, ", ")
		select {
		case <-tick.C:
		case <-step.Done():
			t.Fatalf("the phone never showed %s, last %s", what, last)
		}
	}
}

// The TCP ports the hook lists, but those of the process this world runs in.
func attach14Listed(role *device.Bridge) []uint16 {
	ports, _ := role.ListedPorts()
	listed := []uint16{}
	for _, port := range ports {
		if port.Protocol == 6 && slices.Contains([]uint16{attach14KeptPort, attach14HiddenPort, attach14OtherPort}, port.Port) {
			listed = append(listed, port.Port)
		}
	}
	return listed
}

// One connection from the phone to a service on the laptop.
type attach14Flow struct {
	conn net.Conn
	// where it went, which a connection that ended no longer says
	target  netip.AddrPort
	reader  *bufio.Reader
	service *itBridgeService
}

// Opens a connection from the phone to the laptop's port and has it answered once.
func (self *attach14Case) openFlow(t testing.TB, ctx context.Context, port uint16) *attach14Flow {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	target := netip.AddrPortFrom(self.address, port)
	conn, err := self.phone.peer.currentWire().DialTcp(step, target)
	if err != nil {
		self.world.FailProgress(t, fmt.Sprintf("the phone opens the laptop's port %d", port), err, nil)
	}
	t.Cleanup(func() { conn.Close() })
	flow := &attach14Flow{conn: conn, target: target, reader: bufio.NewReaderSize(conn, 4096), service: self.services[port]}
	flow.requireEcho(t, self.world)
	return flow
}

// One request and its answer on the connection.
func (self *attach14Flow) echo(world *ItBridgeWorld, timeout time.Duration) error {
	nonce := world.nonce()
	if err := self.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if _, err := self.conn.Write(itBridgeRequest("phone", nonce, self.target.String())); err != nil {
		return err
	}
	line, err := self.reader.ReadString('\n')
	if err != nil {
		return err
	}
	owner, _, err := itBridgeParseAnswer(line, nonce)
	if err == nil && owner != self.service.owner {
		err = fmt.Errorf("%s answered for %s", owner, self.service.owner)
	}
	return err
}

// The connection still carries a request and its answer.
func (self *attach14Flow) requireEcho(t testing.TB, world *ItBridgeWorld) {
	t.Helper()
	if err := self.echo(world, 15*time.Second); err != nil {
		t.Fatalf("the open connection to %s: %v", self.service.owner, err)
	}
}

// The connection is closed under the phone, which hears it rather than waits.
func (self *attach14Flow) requireEnded(t testing.TB, world *ItBridgeWorld) {
	t.Helper()
	err := self.echo(world, 15*time.Second)
	var late net.Error
	if err == nil || (errors.As(err, &late) && late.Timeout()) {
		t.Fatalf("the closed connection to %s: %v", self.service.owner, err)
	}
	self.conn.Close()
}

// The phone cannot open the laptop's port, and nothing on the laptop is dialed for it.
func (self *attach14Case) requireRefused(t testing.TB, ctx context.Context, port uint16) {
	t.Helper()
	target := netip.AddrPortFrom(netip.MustParseAddr(attach14LanAddress), port).String()
	dialed := func() int {
		count := 0
		for _, dial := range self.laptop.peer.dialer.Dials() {
			if dial.Address == target {
				count++
			}
		}
		return count
	}
	before, arrived := dialed(), len(self.services[port].Arrivals())
	step, cancel := context.WithTimeout(ctx, self.world.settings.AttemptTimeout)
	defer cancel()
	conn, err := self.phone.peer.currentWire().DialTcp(step, netip.AddrPortFrom(self.address, port))
	if err == nil {
		conn.Close()
		t.Errorf("the phone opened the laptop's port %d, which the rule or its set leaves out", port)
	}
	if after := dialed(); after != before || len(self.services[port].Arrivals()) != arrived {
		t.Errorf("the refused port %d was dialed on the laptop %d more times", port, after-before)
	}
}

// One of a device's sealed files as its store keeps it on disk.
type attach14Sealed struct {
	path string
	info fs.FileInfo
	body []byte
}

// The one sealed file named name in the device's store.
func (self *attach14Device) sealed(t testing.TB, name string) *attach14Sealed {
	t.Helper()
	found := []string{}
	err := filepath.WalkDir(self.directory, func(path string, entry fs.DirEntry, err error) error {
		// a store's temporary file may be renamed while the walk is on it
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && !entry.IsDir() && entry.Name() == name {
			found = append(found, path)
		}
		return err
	})
	if err != nil || len(found) != 1 {
		t.Fatalf("%s's store has %d files named %s: %v", self.peer.name, len(found), name, err)
	}
	info, err := os.Stat(found[0])
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return &attach14Sealed{path: found[0], info: info, body: body}
}

// The device wrote name not once since before was read: a write replaces the file, sealed anew.
func (self *attach14Device) requireSealed(t testing.TB, name string, before *attach14Sealed) {
	t.Helper()
	after := self.sealed(t, name)
	if !os.SameFile(before.info, after.info) || !before.info.ModTime().Equal(after.info.ModTime()) || !bytes.Equal(before.body, after.body) {
		t.Errorf("%s wrote %s for an act it refused", self.peer.name, name)
	}
}
