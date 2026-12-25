//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NET-6's hosted world: Dana's laptop, phone and desktop and Cleo's computer, each running the listeners component of
// its own core over its own bridge, bound as `ur daemon` and the apps bind it (cli's cmd_listeners_wire.go). The laptop
// is used at a terminal with the stock `ur`, the rest through the sdk.
//
// One stand-in: the container is one network namespace, so a desktop reads its real socket tables and keeps the sockets
// its own programs hold, each at the port that desktop has it on. A flow its hook admits is dialed to the same program.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How soon a list of listeners shows elsewhere, and how the case waits for it.
type net6HomeSettings struct {
	// How soon another device shows a change of a list, INTEGRATION.md's minute.
	ShowTimeout time.Duration
	// How often a waiting person's screen is read again.
	ReadInterval time.Duration
	// How old a list is offline at on Dana's desktop, where the laptop goes to sleep: the product's half hour, shortened.
	DesktopOfflineAge time.Duration
	Seed              uint64
}

// The values the case runs with.
func defaultNet6HomeSettings() *net6HomeSettings {
	return &net6HomeSettings{
		ShowTimeout:       time.Minute,
		ReadInterval:      200 * time.Millisecond,
		DesktopOfflineAge: 20 * time.Second,
		Seed:              6,
	}
}

// The network of the case.
type net6Home struct {
	settings *net6HomeSettings
	world    *World
	closing  *caseClose
	team     *WorldTeam
	bridges  *ItBridgeWorld
	vaultId  sidecar.Id

	laptop, phone, desktop, cleo *net6Machine
}

// One device, its listeners host and the app or terminal it is used by.
type net6Machine struct {
	*itBridgeDevice
	home *net6Home
	app  *sdk.Sidecar
	// the desktop's own sockets, nil on a phone
	sockets   *net6Sockets
	lan       netip.Addr
	discovery *sidecar.BridgeDiscoveryComponent
	changes   *connect.Monitor
	// when each host last answered this device's own live ask
	hostAskTimes map[*net6Machine]time.Time
}

// A desktop's socket tables: the OS's, less what programs of the case's other devices hold.
type net6Sockets struct {
	sidecar.ListenersDiscoverer

	stateLock sync.Mutex
	// the port this desktop has each socket on, by its port in the container
	portPorts map[uint16]uint16
}

// The machine's listeners that belong to the case, each at the port its person knows it by.
func (self *net6Sockets) Dump(ctx context.Context) ([]*sidecar.ListenersSocket, error) {
	sockets, err := self.ListenersDiscoverer.Dump(ctx)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	own := []*sidecar.ListenersSocket{}
	for _, socket := range sockets {
		if port, ok := self.portPorts[socket.Port]; ok {
			socket.Port = port
			own = append(own, socket)
		}
	}
	return own, nil
}

// Has the port a program listens on shown as another.
func (self *net6Sockets) hold(port uint16, shown uint16) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.portPorts[port] = shown
}

// Where a desktop's NAT finds one of its programs.
type net6Endpoint struct {
	net.Listener
	port uint16
}

// A loopback address with the endpoint's port.
func (self net6Endpoint) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(self.port)}
}

// device.Bridge as the listeners' hook, as cli's urListenersSink.
type net6Sink struct {
	bridge *device.Bridge
}

// UDP's number in an IP packet, or TCP's.
func net6IpProtocol(wire protocol.ListenersProtocol) uint32 {
	if wire == net6Udp {
		return 17
	}
	return 6
}

// The ports as the device's bridge takes them.
func net6DevicePorts(ports []sidecar.ListenersListedPort) []device.BridgeListedPort {
	listed := make([]device.BridgeListedPort, 0, len(ports))
	for _, port := range ports {
		listed = append(listed, device.BridgeListedPort{Protocol: net6IpProtocol(port.Protocol), Port: port.Port})
	}
	return listed
}

// Hands the listed ports to the bridge.
func (self *net6Sink) SetListed(set *sidecar.ListenersListedSet, generation uint64) error {
	return self.bridge.SetListedPorts(net6DevicePorts(set.Ports()), generation)
}

// Takes ports off the bridge.
func (self *net6Sink) Remove(ports []sidecar.ListenersListedPort) error {
	return self.bridge.RemoveListedPorts(net6DevicePorts(ports))
}

// The badge by the hook's own code, as cli's urListenersReach.
func net6Reach(query *sidecar.ListenersReachQuery) sidecar.ListenersReach {
	result := device.BridgeListenerReach(query.State, net6DevicePorts(query.Listed.Ports()), connect.Id(query.Viewer),
		net6IpProtocol(query.Protocol), query.Port, query.Now, nil)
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

// Dana's network on a Team plan with Cleo in it, the listeners rule open to every member, and every device's list bound
// and unpublished.
func newNet6Home(t testing.TB, ctx context.Context, world *World, closing *caseClose) *net6Home {
	t.Helper()
	home := &net6Home{settings: defaultNet6HomeSettings(), world: world, closing: closing}
	release := userParRelease(t)
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags, settings.ReposFirst = "dana", 3, nil, true
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = func(name string, device *sidecar.SidecarSettings) {
		release(device)
		if strings.HasSuffix(name, "-2") {
			listeners := *device.Listeners
			listeners.OfflineAge = home.settings.DesktopOfflineAge
			device.Listeners = &listeners
		}
	}
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	home.team = team
	dana := team.Owner.Devices()
	person, err := world.NewPerson(ctx, "cleo")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, dana[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, dana[0], member); err != nil {
		t.Fatal(err)
	}
	cleo, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: member.Root, MemberId: member.MemberId, Count: 1, Name: "cleo",
		Settings: func(_ string, device *sidecar.SidecarSettings) { release(device) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, cleo); err != nil {
		t.Fatal(err)
	}
	devices := append(dana, cleo[0])
	hearUserNetLog(ctx, t, closing, dana[1].Follower().Client())
	for _, device := range devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatalf("open %s's store: %v", device.Name, err)
		}
	}
	// what Dana acknowledges is a file of her own vault
	if home.vaultId, err = createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
		t.Fatalf("create Dana's vault: %v", err)
	}
	for _, device := range dana {
		if _, err := worldKeysAwaitGeneration(ctx, device, home.vaultId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s's key of Dana's vault: %v", device.Name, err)
		}
	}

	bridgeSettings := DefaultItBridgeSettings()
	bridgeSettings.Seed = home.settings.Seed
	exchange := world.T3().Settings().Exchange
	// the bridge's random choices come from its seed, so a failed run can be made again
	bridges := &ItBridgeWorld{
		t: t, settings: bridgeSettings, world: world, network: team.WorldNetwork,
		random: rand.New(rand.NewPCG(bridgeSettings.Seed, 0)), exchangeSettings: exchange,
		clientStrategy:    connect.NewClientStrategy(world.T3().Context(), exchange.ClientStrategy),
		transportSettings: exchange.Transport,
	}
	home.bridges = bridges
	t.Cleanup(bridges.Close)
	root := t.TempDir()
	names := &protocol.ConfigNameTable{}
	machines := []*net6Machine{}
	for index, device := range devices {
		name := []string{"dana-laptop", "dana-phone", "dana-desktop", "cleo-computer"}[index]
		peer := &itBridgeDevice{
			world: bridges, t3: device, settings: bridgeSettings.Wire, name: name,
			postureDirectory: filepath.Join(root, name), dialer: newItBridgeDialer(name),
		}
		bridges.devices = append(bridges.devices, peer)
		if err := peer.startWire(); err != nil {
			t.Fatal(err)
		}
		names.Names = append(names.Names, &protocol.ConfigName{SidecarId: peer.SidecarId().Bytes(), Name: name})
		machines = append(machines, &net6Machine{itBridgeDevice: peer, home: home, changes: connect.NewMonitor(), hostAskTimes: map[*net6Machine]time.Time{}})
	}
	home.laptop, home.phone, home.desktop, home.cleo = machines[0], machines[1], machines[2], machines[3]
	bridges.owner = home.laptop.itBridgeDevice
	if bridges.block, err = bridges.readBlock(ctx); err != nil {
		t.Fatal(err)
	}
	table, err := proto.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	writer := &itBridgeHeadWriter{world: bridges, device: bridges.owner}
	if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadNamesPath, table)
	}); err != nil {
		t.Fatal(err)
	}
	hearUserNetLog(ctx, t, closing, dana[1].Follower().Client())
	home.saveListenersRule(t, ctx, "autogroup:member", "autogroup:untagged", "autogroup:tagged")

	home.laptop.bindDesktop(t, ctx, netip.MustParseAddr("192.0.2.80"))
	home.desktop.bindDesktop(t, ctx, netip.MustParseAddr("192.0.2.81"))
	home.phone.bindApp(t, ctx)
	home.cleo.bindApp(t, ctx)
	return home
}

// Dana, who administers the network, saves who the listeners rule admits, and every device's bridge takes it.
func (self *net6Home) saveListenersRule(t testing.TB, ctx context.Context, sources ...string) {
	t.Helper()
	document, err := json.Marshal(map[string]any{"grants": []map[string]any{{"src": sources, "dst": []string{"listener:*"}, "allow": []string{"dial"}}}})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := self.team.SaveAclPolicy(ctx, self.laptop.t3, string(document))
	if err != nil {
		t.Fatalf("save who the listeners rule admits: %v", err)
	}
	if err := self.bridges.AwaitAdopted(ctx, pin.GetVersion()); err != nil {
		self.bridges.FailProgress(t, "take the listeners rule", err, nil)
	}
	hearUserNetLog(ctx, t, self.closing, self.phone.t3.Follower().Client())
}

// Binds a desktop's list over its socket tables, its bridge, its filer and its Bonjour discovery, as startUrListeners
// does, with its own address on the LAN.
func (self *net6Machine) bindDesktop(t testing.TB, ctx context.Context, lan netip.Addr) {
	t.Helper()
	running, bridge := self.t3.Sidecar(), self.currentWire().bridge
	component, err := running.Listeners()
	if err != nil {
		t.Fatalf("%s has no listeners: %v", self.name, err)
	}
	discoverer, err := sidecar.NewListenersDiscoverer(self.t3.Settings.Listeners)
	if err != nil {
		t.Fatal(err)
	}
	self.sockets = &net6Sockets{ListenersDiscoverer: discoverer, portPorts: map[uint16]uint16{}}
	self.lan = lan
	bridge.SetLocalAddresses([]netip.Addr{lan})
	discovery, removeDiscovery := attachItBridgeDiscovery(t, self.itBridgeDevice, &sidecar.BridgeDiscoveryArgs{
		Listed:    func() []*sidecar.BridgeDiscoveryListedEntry { return component.ListedSet().DiscoveryEntries() },
		HostLabel: func() string { return self.name },
		Viewing:   func() bool { return true },
		OnView:    func([]*sidecar.BridgeDiscoveryViewInstance) { self.changes.NotifyAll() },
	})
	t.Cleanup(removeDiscovery)
	self.discovery = discovery
	filer, err := self.home.bridges.newFiler(self.itBridgeDevice)
	if err != nil {
		t.Fatal(err)
	}
	unbind, err := running.BindListenersDaemon(&sidecar.ListenersDaemonHostArgs{
		Discoverer:         self.sockets,
		Sink:               &net6Sink{bridge: bridge},
		Reach:              net6Reach,
		InterfaceAddresses: func() []netip.Addr { return []netip.Addr{lan} },
		ClaimAddress: func(ctx context.Context) error {
			if 0 < len(bridge.Status().Addresses) {
				return nil
			}
			_, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
			return err
		},
		Overlay:   func() bool { return true },
		Discovery: discovery,
		OnListed:  func(*sidecar.ListenersListedSet) { discovery.ViewingChanged() },
	})
	if err != nil {
		t.Fatalf("bind %s's list: %v", self.name, err)
	}
	t.Cleanup(unbind)
	t.Cleanup(bridge.AddChangeCallback(component.Changed))
	self.app = net6SdkApp(t, ctx, running, slices.Concat(sidecar.NewDaemonListeners(nil).Methods(), sidecar.DaemonComputeDisclosureMethods(nil),
		sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
			Component: func(sidecar.Id, *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent { return discovery },
		}).Methods()))
}

// Binds the list of a device whose platform shows no other program's sockets, as the phones' apps do.
func (self *net6Machine) bindApp(t testing.TB, ctx context.Context) {
	t.Helper()
	running, bridge := self.t3.Sidecar(), self.currentWire().bridge
	component, err := running.Listeners()
	if err != nil {
		t.Fatalf("%s has no listeners: %v", self.name, err)
	}
	unbind, err := running.BindListenersApp(&sidecar.ListenersAppHostArgs{
		Status: func() *sidecar.ListenersAppStatus {
			return &sidecar.ListenersAppStatus{Addresses: bridge.Status().Addresses}
		},
		Sink:    &net6Sink{bridge: bridge},
		Reach:   net6Reach,
		Overlay: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("bind %s's list: %v", self.name, err)
	}
	t.Cleanup(unbind)
	t.Cleanup(bridge.AddChangeCallback(component.Changed))
	self.app = net6SdkApp(t, ctx, running, slices.Concat(sidecar.NewDaemonListeners(nil).Methods(), sidecar.DaemonComputeDisclosureMethods(nil)))
}

// The stock `ur` at this desktop's terminal.
func (self *net6Machine) terminal(t testing.TB, ctx context.Context) *userGatewayCli {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Fatal("NET-6 needs the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	cli := newUserGatewayCli(t, ctx, binary, self.t3.Sidecar(), nil)
	for _, method := range sidecar.NewDaemonListeners(nil).Methods() {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return cli
}

// Has a program of this desktop's listen at port in the container, which the desktop has at shown.
func (self *net6Machine) runs(program *net6Program, shown uint16) {
	self.sockets.hold(program.port, shown)
	self.dialer.AddSubnet(netip.PrefixFrom(self.lan, 32), shown, &itBridgeService{owner: program.name, tcp: net6Endpoint{port: program.port}})
}

// What the app shows for its Listeners section, own view and all.
func (self *net6Machine) list(t testing.TB) *sidecar.ListenersAppList {
	t.Helper()
	list, err := self.listed()
	if err != nil {
		t.Fatalf("%s lists the network's listeners: %v", self.name, err)
	}
	return list
}

// The listeners view as the app shows it, with its own device in it.
func (self *net6Machine) listed() (*sidecar.ListenersAppList, error) {
	raw, err := self.app.Listeners().List(`{"include_own_view":true}`)
	if err != nil {
		return nil, err
	}
	list := &sidecar.ListenersAppList{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		return nil, err
	}
	return list, nil
}

// host's row on this device's screen.
func (self *net6Machine) row(t testing.TB, host *net6Machine) *sidecar.ListenersAppDevice {
	t.Helper()
	id := host.SidecarId().String()
	for _, device := range self.list(t).Devices {
		if device.Sidecar == id {
			return device
		}
	}
	t.Fatalf("%s shows no row for %s", self.name, host.name)
	return nil
}

// Refresh on host's row, once host would dump again for this device: a second ask within its interval gets the last
// answer.
func (self *net6Machine) refresh(t testing.TB, ctx context.Context, host *net6Machine) {
	t.Helper()
	if asked, ok := self.hostAskTimes[host]; ok {
		select {
		case <-time.After(time.Until(asked.Add(host.t3.Settings.Listeners.AskMinInterval))):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := self.app.Listeners().Refresh(host.SidecarId().String()); err != nil {
		t.Fatalf("%s refreshes %s: %v", self.name, host.name, err)
	}
	self.hostAskTimes[host] = time.Now()
}

// The row ask shows once the host says it waits for its first list's confirmation, or the last one asked for by when it
// must: until the host reads its person's acknowledgment again (AcknowledgmentRecheckInterval) it names that.
func net6AskUnconfirmed(ask func() *sidecar.ListenersAppDevice) *sidecar.ListenersAppDevice {
	settings := sidecar.DefaultListenersSettings()
	deadline := time.Now().Add(settings.AcknowledgmentRecheckInterval + settings.AskMinInterval)
	for {
		asked := time.Now()
		if row := ask(); row.Waiting == "device" || deadline.Before(asked) {
			return row
		}
	}
}

// Reads host's row until ready takes it, with nobody pressing Refresh, and answers how long that took.
func (self *net6Machine) awaitRow(t testing.TB, ctx context.Context, host *net6Machine, what string, ready func(device *sidecar.ListenersAppDevice) bool) (*sidecar.ListenersAppDevice, time.Duration) {
	t.Helper()
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, self.home.settings.ShowTimeout)
	defer cancel()
	tick := time.NewTicker(self.home.settings.ReadInterval)
	defer tick.Stop()
	for {
		device := self.row(t, host)
		if ready(device) {
			return device, time.Since(started)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			shown, _ := json.Marshal(device)
			t.Fatalf("%s did not show %s in %v: %s", self.name, what, self.home.settings.ShowTimeout, shown)
		}
	}
}

// Watches host's row from now while the case goes on, held to ShowTimeout as awaitRow is. The answer waits until ready
// took the row, and says how long that was from now.
func (self *net6Machine) watchRow(t testing.TB, ctx context.Context, host *net6Machine, what string, ready func(device *sidecar.ListenersAppDevice) bool) func() time.Duration {
	t.Helper()
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, self.home.settings.ShowTimeout)
	shown := make(chan time.Duration, 1)
	var last atomic.Pointer[sidecar.ListenersAppDevice]
	go func() {
		defer close(shown)
		defer cancel()
		tick := time.NewTicker(self.home.settings.ReadInterval)
		defer tick.Stop()
		for {
			if list, err := self.listed(); err == nil {
				index := slices.IndexFunc(list.Devices, func(device *sidecar.ListenersAppDevice) bool {
					return device.Sidecar == host.SidecarId().String()
				})
				if 0 <= index {
					last.Store(list.Devices[index])
					if ready(list.Devices[index]) {
						shown <- time.Since(started)
						return
					}
				}
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(cancel)
	return func() time.Duration {
		t.Helper()
		took, ok := <-shown
		if !ok {
			t.Fatalf("%s did not show %s in %v: %s", self.name, what, self.home.settings.ShowTimeout, userBot4Json(t, last.Load()))
		}
		return took
	}
}

// The network's entry of device at port, nil for none; one its person alone sees is net6OwnEntry's.
func net6ShownEntry(device *sidecar.ListenersAppDevice, wire string, port uint16) *sidecar.ListenersAppEntry {
	for _, entry := range device.Entries {
		if entry.Proto == wire && entry.Port == uint32(port) && !net6OwnBadge(entry) {
			return entry
		}
	}
	return nil
}

// The device's own entry for a port, nil without one.
func net6OwnEntry(device *sidecar.ListenersAppDevice, wire string, port uint16) *sidecar.ListenersAppEntry {
	for _, entry := range device.Entries {
		if entry.Proto == wire && entry.Port == uint32(port) && net6OwnBadge(entry) {
			return entry
		}
	}
	return nil
}

// Whether one of the badges only the person's own devices show.
func net6OwnBadge(entry *sidecar.ListenersAppEntry) bool {
	return entry.Hidden || slices.Contains([]string{
		sidecar.ListenersAppBadgeWord(sidecar.ListenersBadgeThisDeviceOnly), sidecar.ListenersAppBadgeWord(sidecar.ListenersBadgeHidden),
		sidecar.ListenersAppBadgeWord(sidecar.ListenersBadgeMapIt), sidecar.ListenersAppBadgeWord(sidecar.ListenersBadgeNotOverTheOverlay),
	}, entry.Badge)
}

// Taps an entry: the browser opens the address the list gives, over the private network. The answer is the page.
func (self *net6Machine) open(t testing.TB, ctx context.Context, entry *sidecar.ListenersAppEntry) string {
	t.Helper()
	if !entry.Openable || entry.OpenUrl == "" {
		t.Fatalf("%s cannot open %s: %+v", self.name, entry.Address, entry)
	}
	page, err := self.fetch(ctx, entry.OpenUrl)
	if err != nil {
		t.Fatalf("%s opens %s, which its list shows %s: %v", self.name, entry.Address, entry.Badge, err)
	}
	return page
}

// Fetches url as a person's browser does from an address in the list.
func (self *net6Machine) fetch(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
		destination, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, fmt.Errorf("the list's address is no address: %w", err)
		}
		return self.currentWire().DialTcp(ctx, destination)
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(url, "/")+"/"+self.name, nil)
	if err != nil {
		return "", err
	}
	reply, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return "", err
	}
	defer reply.Body.Close()
	page, err := io.ReadAll(io.LimitReader(reply.Body, 4096))
	if err == nil && reply.StatusCode != http.StatusOK {
		err = fmt.Errorf("the page answered %d", reply.StatusCode)
	}
	return string(page), err
}

// Tries url as a person who kept its address would, and holds the host's bridge to refusing it.
func (self *net6Machine) refused(t testing.TB, ctx context.Context, what string, url string) {
	t.Helper()
	page, err := self.fetch(ctx, url)
	var dialError *net.OpError
	// gVisor's stack words a reset handshake so
	if !errors.As(err, &dialError) || dialError.Op != "connect" || dialError.Err == nil || dialError.Err.Error() != "connection was refused" {
		t.Errorf("%s reached %s: %q, %v", self.name, what, page, err)
	}
}

// Every socket program of the case prints one line for each connection it accepts and each page it serves.
const net6DevServer = `
const http = require('http');
const [port, name] = process.argv.slice(1);
const server = http.createServer((request, response) => {
  console.log('served ' + request.url);
  response.end(name + ' serves ' + request.url);
});
server.on('connection', () => console.log('accepted'));
server.listen(Number(port), '0.0.0.0', () => console.log('listening'));
`

// A dev server of the case, a Node process of its own.
type net6Program struct {
	name string
	port uint16

	command *exec.Cmd
	changes *connect.Monitor
	read    chan struct{}

	stateLock sync.Mutex
	lines     []string
	stopOnce  sync.Once
}

// Starts a dev server on port, and waits until it listens. The test's end stops it.
func startNet6Program(t testing.TB, ctx context.Context, name string, port uint16) *net6Program {
	t.Helper()
	self := &net6Program{name: name, port: port, changes: connect.NewMonitor(), read: make(chan struct{})}
	self.command = exec.Command("node", "-e", net6DevServer, "--", strconv.Itoa(int(port)), name)
	var failures bytes.Buffer
	self.command.Stderr = &failures
	output, err := self.command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := self.command.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(self.stop)
	go func() {
		defer close(self.read)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.lines = append(self.lines, scanner.Text())
			}()
			self.changes.NotifyAll()
		}
	}()
	for {
		changed := self.changes.NotifyChannel()
		if self.count("listening") == 1 {
			return self
		}
		select {
		case <-changed:
		case <-self.read:
			t.Fatalf("%s ended before it listened: %s", name, failures.String())
		case <-ctx.Done():
			t.Fatalf("%s does not listen: %v", name, ctx.Err())
		}
	}
}

// How many of its lines start with word.
func (self *net6Program) count(word string) int {
	return len(self.linesOf(word))
}

// The program's lines that begin with word.
func (self *net6Program) linesOf(word string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	lines := []string{}
	for _, line := range self.lines {
		if strings.HasPrefix(line, word) {
			lines = append(lines, line)
		}
	}
	return lines
}

// Ends the process, its last lines read. Safe to call again.
func (self *net6Program) stop() {
	self.stopOnce.Do(func() {
		self.command.Process.Kill()
		<-self.read
		self.command.Wait()
	})
}

// A listener nothing in the case may touch.
type net6Quiet struct {
	what    string
	touched atomic.Int64
}

// Holds that nobody has contacted it.
func (self *net6Quiet) check(t testing.TB) {
	t.Helper()
	if count := self.touched.Load(); count != 0 {
		t.Errorf("%s was contacted %d times", self.what, count)
	}
}

// Listens on address over TCP and counts whoever connects.
func net6QuietTcp(t testing.TB, what string, address string) *net6Quiet {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	quiet := &net6Quiet{what: what}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			quiet.touched.Add(1)
			conn.Close()
		}
	}()
	return quiet
}

// Listens on address over UDP and counts every datagram.
func net6QuietUdp(t testing.TB, what string, address string) *net6Quiet {
	t.Helper()
	conn, err := net.ListenPacket("udp4", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	quiet := &net6Quiet{what: what}
	go func() {
		buffer := make([]byte, 2048)
		for {
			if _, _, err := conn.ReadFrom(buffer); err != nil {
				return
			}
			quiet.touched.Add(1)
		}
	}()
	return quiet
}

// Every port device shows, as "tcp/3000", in order.
func net6Ports(device *sidecar.ListenersAppDevice) []string {
	ports := []string{}
	for _, entry := range device.Entries {
		ports = append(ports, fmt.Sprintf("%s/%d", entry.Proto, entry.Port))
	}
	slices.Sort(ports)
	return ports
}
