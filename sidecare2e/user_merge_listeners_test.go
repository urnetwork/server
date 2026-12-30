//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-17: at the terminal --device=<name> picks a device's list to read, and the word device hides or shows this whole
// device, in the listeners and in the names its bridge announces alike.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	merge17Laptop  = "dana-laptop"
	merge17Desktop = "dana-desktop"
	merge17Site    = "synthetic garden site"
	merge17Notes   = "synthetic garden notes"
	// an effect of the case: what the laptop hides
	merge17Hide = "hide on the laptop"
	// two of the ports a browser opens, so each also has a name the bridge announces
	merge17SitePort  = 3000
	merge17NotesPort = 5173
)

// One of Dana's two computers: its bridge, its listeners and discovery as ur daemon binds them, and its terminal.
type merge17Computer struct {
	*userReviewTerminal
	peer      *itBridgeDevice
	listeners *sidecar.ListenersComponent
}

// MERGE-17. Dana reads one device's list by its name, which hides nothing. She hides her laptop whole, and it leaves her
// desktop's list and its discovered names; only her own yes at the laptop's terminal brings both back. Hiding one port
// takes that port alone.
func TestE2eUserMerge17(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, "MERGE-17", 3)
	closing := newCaseClose(t, "MERGE-17", nil)
	closing.leaveOut("the case buys and sends nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("a filter, a hide and an unhide sign nothing: the case holds the network's log to the pin it had before the first of them", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newMerge17World(t, closing)
		defer world.world.Close()
		defer world.Close()
		ctx, cancel := world.world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		for _, label := range []string{merge17Site, merge17Notes} {
			closing.Plant(closing.currentCapture(), label, label)
		}
		laptop, desktop := merge17Computers(ctx, t, world)
		merge17Publish(ctx, t, laptop)
		merge17Await(ctx, t, desktop, "Dana's first list", "", merge17SitePort, merge17NotesPort)
		listed := desktop.run(t, ctx, "listeners", "--json", "--device="+merge17Laptop)
		closing.Screens().Showed(irevDesktop, "ur listeners --device", listed)
		closing.Screens().Says(irevDesktop, "ur listeners --device", merge17Site, merge17Notes)
		tip := world.tip()

		merge17Filter(ctx, t, laptop, desktop)
		// evs takes the laptop's changed list and its answer is lost: the laptop files it again, and the desktop reads one
		filed := qualification.disturb(t, world.world, mergeLostPushOf(laptop.peer.t3))
		output := laptop.run(t, ctx, "listeners", "hide", "device")
		if output != "hidden     device\n" {
			t.Errorf("ur listeners hide device: %s", output)
		}
		closing.Effects().Did(merge17Hide, "device")
		merge17Await(ctx, t, desktop, "the hidden laptop", "hidden")
		filed()
		shown := laptop.run(t, ctx, "bridge", "devices")
		if !strings.Contains(shown, "hidden     this device, whole\n") || strings.Contains(shown, "published ") {
			t.Errorf("the hidden laptop's own discovery view:\n%s", shown)
		}
		closing.Screens().Showed(irevLaptop, "ur bridge devices", shown)
		closing.Screens().Says(irevLaptop, "ur bridge devices", "hidden     this device, whole")

		merge17Unhide(ctx, t, laptop, desktop, func() func() { return qualification.disturb(t, world.world, mergeLostPushOf(laptop.peer.t3)) })
		closing.Effects().Undid(merge17Hide, "device")
		filed = qualification.disturb(t, world.world, mergeLostPushOf(laptop.peer.t3))
		if output := laptop.run(t, ctx, "listeners", "hide", fmt.Sprint(merge17NotesPort)); output != fmt.Sprintf("hidden     %d\n", merge17NotesPort) {
			t.Errorf("ur listeners hide <port>: %s", output)
		}
		merge17Await(ctx, t, desktop, "one hidden port", "", merge17SitePort)
		filed()
		if view := merge17Discovery(ctx, t, laptop); view.HiddenDevice || !slices.Equal(view.Hides, []string{fmt.Sprintf("tcp/%d", merge17NotesPort)}) {
			t.Errorf("one hidden port hid more: device %t, %v", view.HiddenDevice, view.Hides)
		}
		closing.Effects().Did(merge17Hide, fmt.Sprintf("tcp/%d", merge17NotesPort))

		if now := world.tip(); now != tip {
			t.Errorf("reading, hiding and showing a list moved the network's log from %d to %d", tip, now)
		}
		closing.Effects().Read(merge17Hide, func(ctx context.Context) ([]string, error) {
			view, err := merge17Json[sidecar.DaemonBridgeDevicesReply](ctx, laptop, "bridge", "devices", "--json")
			if err != nil {
				return nil, err
			}
			hides := slices.Clone(view.Hides)
			if view.HiddenDevice {
				hides = append(hides, "device")
			}
			return hides, nil
		})
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// Dana's network: a phone that set it up, and two computers that run a bridge. Their lists go out seconds after a change.
func newMerge17World(t testing.TB, closing *caseClose) *ItBridgeWorld {
	t.Helper()
	settings := DefaultItBridgeSettings()
	settings.Seed, settings.NetworkName, settings.HostedConfig = 17, "dana-merge17", true
	settings.SubnetCount, settings.ForwardCount, settings.ForwardHostCount = 0, 0, 0
	settings.CampusPrefix, settings.ClientCount = netip.Prefix{}, 2
	settings.World = DefaultWorldSettings()
	settings.World.NetworkCount = 0
	closing.join(settings.World)
	settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.World.T3 = sidecart3.DefaultT3WorldSettings()
	settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	settings.DeviceSettings = func(_ string, sidecarSettings *sidecar.SidecarSettings) {
		listeners := sidecar.DefaultListenersSettings()
		listeners.DumpMinInterval = 50 * time.Millisecond
		listeners.PublishDelay = 100 * time.Millisecond
		listeners.PublishMinInterval = time.Second
		listeners.AcknowledgmentRecheckInterval = time.Second
		sidecarSettings.Listeners = listeners
	}
	return NewItBridgeWorld(t, settings)
}

// The laptop, which runs two services and holds an address, and the desktop, which lists no socket of its own. The two
// share this machine's sockets, which are the laptop's here.
func merge17Computers(ctx context.Context, t testing.TB, world *ItBridgeWorld) (*merge17Computer, *merge17Computer) {
	t.Helper()
	discoverer := newMerge17Sockets(ctx, t, world.clients[0].t3.Settings.Listeners)
	net6Listen(t, "0.0.0.0", merge17SitePort)
	net6Listen(t, "0.0.0.0", merge17NotesPort)
	peers := world.clients
	merge17Names(ctx, t, world, peers)
	filer, err := world.newFiler(peers[0])
	if err != nil {
		t.Fatal(err)
	}
	claim, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
	if err != nil {
		t.Fatalf("claim the laptop's address: %v", err)
	}
	if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
		world.FailProgress(t, "adopt Dana's names and address", err, nil)
	}
	net1AwaitTarget(t, ctx, world, peers[1], peers[0], claim.Address)

	vault, err := createWorldMemberVault(ctx, world.network)
	if err != nil {
		t.Fatalf("create Dana's vault: %v", err)
	}
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "merge17", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	directory := userReviewRuntimeDirectory(t)
	computers := []*merge17Computer{}
	for index, peer := range peers {
		if _, err := worldKeysAwaitGeneration(ctx, peer.t3, vault, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("read Dana's vault on %s: %v", peer.name, err)
		}
		policy, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(peer.t3.Sidecar(), policy.Store, policy.Gate); err != nil {
			t.Fatal(err)
		}
		tables := sidecar.ListenersDiscoverer(nil)
		if index == 0 {
			tables = discoverer
		}
		computers = append(computers, newMerge17Computer(ctx, t, peer, directory, []string{merge17Laptop, merge17Desktop}[index], tables))
	}
	return computers[0], computers[1]
}

// The laptop's socket tables: this machine's, less the listeners that stood before Dana started her services, which are
// the machine's own and none of her laptop's.
type merge17Sockets struct {
	sidecar.ListenersDiscoverer
	machine map[uint64]bool
}

// Reads what listens on this machine before any service of the case.
func newMerge17Sockets(ctx context.Context, t testing.TB, settings *sidecar.ListenersSettings) *merge17Sockets {
	t.Helper()
	discoverer, err := sidecar.NewListenersDiscoverer(settings)
	if err != nil {
		t.Fatalf("open this machine's socket tables: %v", err)
	}
	standing, err := discoverer.Dump(ctx)
	if err != nil {
		t.Fatalf("read this machine's socket tables: %v", err)
	}
	machine := map[uint64]bool{}
	for _, socket := range standing {
		machine[socket.Inode] = true
	}
	return &merge17Sockets{ListenersDiscoverer: discoverer, machine: machine}
}

// See sidecar.ListenersDiscoverer.
func (self *merge17Sockets) Dump(ctx context.Context) ([]*sidecar.ListenersSocket, error) {
	sockets, err := self.ListenersDiscoverer.Dump(ctx)
	return slices.DeleteFunc(sockets, func(socket *sidecar.ListenersSocket) bool { return self.machine[socket.Inode] }), err
}

// Gives the two computers their private names, and Dana's devices reach on each other's two web ports.
func merge17Names(ctx context.Context, t testing.TB, world *ItBridgeWorld, peers []*itBridgeDevice) {
	t.Helper()
	table := &protocol.ConfigNameTable{}
	subjects := []string{}
	for index, peer := range peers {
		table.Names = append(table.Names, &protocol.ConfigName{SidecarId: peer.SidecarId().Bytes(), Name: []string{merge17Laptop, merge17Desktop}[index]})
		subjects = append(subjects, "sidecar:"+peer.SidecarId().String())
	}
	names, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	writer := &itBridgeHeadWriter{world: world, device: world.owner}
	if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadNamesPath, names)
	}); err != nil {
		world.FailProgress(t, "name Dana's computers", err, nil)
	}
	policy, err := json.Marshal(map[string]any{"grants": []map[string]any{{"src": subjects, "dst": subjects, "allow": []string{"dial"},
		"ip": []string{fmt.Sprintf("tcp:%d", merge17SitePort), fmt.Sprintf("tcp:%d", merge17NotesPort)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := world.saveDocument(ctx, string(policy), nil); err != nil {
		world.FailProgress(t, "save Dana's reach rule", err, nil)
	}
}

// Binds one computer's listeners and discovery to its bridge as ur daemon does (cli's startUrListeners and
// newUrBridgeDiscovery, which a test cannot import), and serves their commands to its terminal.
func newMerge17Computer(ctx context.Context, t testing.TB, peer *itBridgeDevice, directory, name string, tables sidecar.ListenersDiscoverer) *merge17Computer {
	t.Helper()
	core := peer.t3.Sidecar()
	bridge := peer.currentWire().bridge
	listeners, err := core.Listeners()
	if err != nil {
		t.Fatalf("%s's listeners: %v", name, err)
	}
	// a viewer asks a host that publishes nothing, as a hidden device's, again after an hour
	settings := sidecar.DefaultBridgeDiscoverySettings()
	settings.NotServingRetryInterval = time.Second
	discovery, remove := attachItBridgeDiscovery(t, peer, &sidecar.BridgeDiscoveryArgs{
		Settings:     settings,
		HostLabel:    func() string { return name },
		Listed:       func() []*sidecar.BridgeDiscoveryListedEntry { return listeners.ListedSet().DiscoveryEntries() },
		HidesChanged: listeners.HideSetChanged,
		Viewing:      func() bool { return true },
		OnView:       func([]*sidecar.BridgeDiscoveryViewInstance) { listeners.LanDevicesChanged() },
	})
	unbind, err := core.BindListenersDaemon(&sidecar.ListenersDaemonHostArgs{
		Discoverer: tables, Sink: &merge17Sink{bridge: bridge}, Reach: merge17Reach, Overlay: func() bool { return true }, Discovery: discovery,
		OnListed: func(*sidecar.ListenersListedSet) { discovery.ViewingChanged() },
	})
	if err != nil {
		t.Fatalf("bind %s's listeners: %v", name, err)
	}
	removeChange := bridge.AddChangeCallback(listeners.Changed)
	// before the bridge, which the world closes at the end of the case
	peer.world.world.T3().OnClose(func() {
		removeChange()
		unbind()
		remove()
	})
	self := &merge17Computer{userReviewTerminal: newUserReviewTerminal(t, ctx, directory, name, core), peer: peer, listeners: listeners}
	self.serve(t, sidecar.NewDaemonListeners(nil).Methods(), sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
		Component: func(sidecar.Id, *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent { return discovery },
	}).Methods())
	return self
}

// The listed set in the bridge's own hook, as cli adapts it.
type merge17Sink struct {
	bridge *device.Bridge
}

// The ports as the device's bridge takes them.
func merge17Ports(ports []sidecar.ListenersListedPort) []device.BridgeListedPort {
	listed := []device.BridgeListedPort{}
	for _, port := range ports {
		listed = append(listed, device.BridgeListedPort{Protocol: merge17Protocol(port.Protocol), Port: port.Port})
	}
	return listed
}

// UDP's number in an IP packet, or TCP's.
func merge17Protocol(listed protocol.ListenersProtocol) uint32 {
	if listed == protocol.ListenersProtocol_LISTENERS_PROTOCOL_UDP {
		return 17
	}
	return 6
}

// Hands the listed ports to the bridge.
func (self *merge17Sink) SetListed(set *sidecar.ListenersListedSet, generation uint64) error {
	return self.bridge.SetListedPorts(merge17Ports(set.Ports()), generation)
}

// Takes ports off the bridge.
func (self *merge17Sink) Remove(ports []sidecar.ListenersListedPort) error {
	return self.bridge.RemoveListedPorts(merge17Ports(ports))
}

// Whether the viewer reaches an entry, by the hook's own code.
func merge17Reach(query *sidecar.ListenersReachQuery) sidecar.ListenersReach {
	result := device.BridgeListenerReach(query.State, merge17Ports(query.Listed.Ports()), connect.Id(query.Viewer), merge17Protocol(query.Protocol), query.Port, query.Now, nil)
	verdicts := map[device.BridgeListenerReachVerdict]sidecar.ListenersReachVerdict{
		device.BridgeListenerReachAllowAll: sidecar.ListenersReachAllowAll, device.BridgeListenerReachListenersRule: sidecar.ListenersReachListenersRule,
		device.BridgeListenerReachRule: sidecar.ListenersReachRule, device.BridgeListenerReachShared: sidecar.ListenersReachShared,
	}
	return sidecar.ListenersReach{Verdict: verdicts[result.Verdict], RuleId: result.GrantId}
}

// Dana names her two services, acknowledges what publishing shows in the app, and confirms the laptop's first list.
func merge17Publish(ctx context.Context, t testing.TB, laptop *merge17Computer) {
	t.Helper()
	for port, label := range map[int]string{merge17SitePort: merge17Site, merge17NotesPort: merge17Notes} {
		laptop.confirm(t, ctx, "for every device of the network to read?", "y", "listeners", "label", fmt.Sprint(port), label)
	}
	if shown, err := laptop.app.Disclosures(); err != nil || !strings.Contains(shown, strconv.Quote(sidecar.ListenersDisclosureId)) {
		t.Fatalf("the laptop shows no notice of what publishing shows: %v", err)
	}
	if err := laptop.app.AckDisclosure(sidecar.ListenersDisclosureId); err != nil {
		t.Fatalf("acknowledge what publishing shows: %v", err)
	}
	if err := s5Wait(ctx, func() error {
		if status := laptop.listeners.Status(); status.Withheld != protocol.ListenersWithheld_LISTENERS_WITHHELD_DEVICE {
			return fmt.Errorf("the laptop waits for %s", status.Withheld)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	laptop.confirm(t, ctx, fmt.Sprintf(":%d (%s)", merge17SitePort, merge17Site), "y", "listeners")
}

// One command's JSON answer, with no terminal behind it.
func merge17Json[T any](ctx context.Context, computer *merge17Computer, args ...string) (*T, error) {
	cmd := computer.terminal.command(ctx, computer.terminal.executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	output, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}
		return nil, fmt.Errorf("ur %s: %w", strings.Join(args, " "), err)
	}
	value := new(T)
	if err := json.Unmarshal(output, value); err != nil {
		return nil, fmt.Errorf("ur %s answered no JSON: %w", strings.Join(args, " "), err)
	}
	return value, nil
}

// What `ur bridge devices` shows of a computer's names and hides.
func merge17Discovery(ctx context.Context, t testing.TB, computer *merge17Computer) *sidecar.DaemonBridgeDevicesReply {
	t.Helper()
	view, err := merge17Json[sidecar.DaemonBridgeDevicesReply](ctx, computer, "bridge", "devices", "--json")
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// Waits until the desktop's list of the laptop and the names it discovers there both hold exactly ports, the laptop's
// list withheld as withheld says.
func merge17Await(ctx context.Context, t testing.TB, desktop *merge17Computer, step string, withheld string, ports ...uint16) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var seen error
	check := func() error {
		list, err := merge17Json[sidecar.ListenersAppList](ctx, desktop, "listeners", "--json", "--device="+merge17Laptop)
		if err != nil {
			return err
		}
		if len(list.Devices) != 1 {
			return fmt.Errorf("the desktop lists %d devices by the laptop's name", len(list.Devices))
		}
		listed := []uint16{}
		for _, entry := range list.Devices[0].Entries {
			listed = append(listed, uint16(entry.Port))
		}
		slices.Sort(listed)
		if word := list.Devices[0].Withheld; !slices.Equal(listed, ports) || (withheld == "") != (word == nil) || word != nil && *word != withheld {
			return fmt.Errorf("the desktop lists %v, withheld %v", listed, word != nil)
		}
		view, err := merge17Json[sidecar.DaemonBridgeDevicesReply](ctx, desktop, "bridge", "devices", "--json")
		if err != nil {
			return err
		}
		found := []uint16{}
		for _, host := range view.Remote {
			for _, instance := range host.Instances {
				if host.Name != merge17Laptop || instance.Withheld != "" {
					return fmt.Errorf("%s on %q, withheld %q", instance.Name, host.Name, instance.Withheld)
				}
				found = append(found, instance.Port)
			}
		}
		if slices.Sort(found); !slices.Equal(found, ports) {
			return fmt.Errorf("the desktop discovers %v", found)
		}
		return nil
	}
	if err := s5Wait(ctx, func() error {
		err := check()
		if ctx.Err() == nil {
			// a command the end of the wait stopped says nothing of the views
			seen = err
		}
		return err
	}); err != nil {
		t.Fatalf("%s, want ports %v in both of the desktop's views: %v: %v", step, ports, err, seen)
	}
}

// Step 1's reading. Each computer's list by its name, which changes no hide, and the option is no argument of hide.
func merge17Filter(ctx context.Context, t testing.TB, laptop, desktop *merge17Computer) {
	t.Helper()
	before := merge17Discovery(ctx, t, laptop)
	if before.HiddenDevice || len(before.Hides) != 0 || len(before.Published) != 2 {
		t.Errorf("the laptop starts with hides %v, device %t, and %d published names", before.Hides, before.HiddenDevice, len(before.Published))
	}
	for _, reader := range []*merge17Computer{laptop, desktop} {
		for name, want := range map[string]*merge17Computer{merge17Laptop: laptop, strings.ToUpper(merge17Desktop): desktop} {
			list, err := merge17Json[sidecar.ListenersAppList](ctx, reader, "listeners", "--json", "--device="+name)
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Devices) != 1 || list.Devices[0].Sidecar != want.peer.SidecarId().String() {
				t.Errorf("--device=%s listed %d devices", name, len(list.Devices))
			}
		}
	}
	for _, refused := range [][]string{{"listeners", "--device=dana-tablet"}, {"listeners", "hide", "--device=" + merge17Laptop}, {"listeners", "hide", merge17Laptop}} {
		if output, err := runUserCliWithoutTty(laptop.terminal.command(ctx, laptop.terminal.executable, refused...)); err == nil {
			t.Errorf("ur %s was taken: %s", strings.Join(refused, " "), output)
		}
	}
	after := merge17Discovery(ctx, t, laptop)
	if after.HiddenDevice || len(after.Hides) != 0 || !reflect.DeepEqual(after.Published, before.Published) {
		t.Errorf("reading a list by its device's name changed the hides: %v, device %t", after.Hides, after.HiddenDevice)
	}
}

// Step 2. Neither a caller with no terminal nor a no at one shows the laptop again. Dana's yes does, in both views.
func merge17Unhide(ctx context.Context, t testing.TB, laptop, desktop *merge17Computer, disturb func() (over func())) {
	t.Helper()
	const question = "Unhide device? Every device of the network sees it again"
	unhide := []string{"listeners", "unhide", "device"}
	if output, err := runUserCliWithoutTty(laptop.terminal.command(ctx, laptop.terminal.executable, unhide...)); err == nil {
		t.Errorf("an unattended unhide was taken: %s", output)
	}
	if output, err := answerUserCliPrompt(t, laptop.terminal.command(ctx, laptop.terminal.executable, unhide...), question, "[y/N] ", "n", nil); err == nil || !strings.Contains(string(output)+err.Error(), "exit status") {
		t.Errorf("Dana's no unhid the laptop: %v, %s", err, output)
	}
	if view := merge17Discovery(ctx, t, laptop); !view.HiddenDevice || len(view.Published) != 0 {
		t.Errorf("the laptop shows again before Dana's yes: %d names", len(view.Published))
	}
	merge17Await(ctx, t, desktop, "the laptop still hidden", "hidden")
	filed := disturb()
	if output := laptop.confirm(t, ctx, question, "y", unhide...); !strings.Contains(output, "unhidden   device") {
		t.Errorf("ur listeners unhide device: %s", output)
	}
	merge17Await(ctx, t, desktop, "the laptop shown again", "", merge17SitePort, merge17NotesPort)
	filed()
}
