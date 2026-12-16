//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	net6Disclosure = "listeners:publish"
	net6DevPort    = 3000
	net6Tcp        = protocol.ListenersProtocol_LISTENERS_PROTOCOL_TCP
	net6Udp        = protocol.ListenersProtocol_LISTENERS_PROTOCOL_UDP
)

// The hosted slice exercises the original positive flow through a listener-view fixture.
// Native SDK readiness is checked separately and the full case remains unscheduled.
func TestE2eUserNet6(t *testing.T) {
	requireUserSdkFixture(t)
	switch variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant {
	case "", "hosted":
	case "island":
		t.Skip("the Community island store and listeners live-answer composition are unavailable")
	default:
		t.Fatalf("unsupported NET-6 variant %q", variant)
	}
	runNet6Hosted(t, false)
}

// The full journey requires the app's own confirmation, inventory and refresh.
func TestE2eUserNet6Readiness(t *testing.T) {
	switch variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant {
	case "", "hosted":
	case "island":
		t.Skip("the Community island store and listeners live-answer composition are unavailable")
	default:
		t.Fatalf("unsupported NET-6 variant %q", variant)
	}
	listeners := reflect.TypeFor[*sdk.SidecarListeners]()
	missing := []string{}
	for _, name := range []string{"Confirm", "List", "Refresh", "Hide", "Label"} {
		if _, exists := listeners.MethodByName(name); !exists {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		t.Skipf("NET-6 full hosted requires the SDK listeners methods %v", missing)
	}
	t.Fatal("NET-6 SDK methods are present. Exercise the native confirmation, publication, list and live refresh before qualifying the full case.")
}

// Exercises the shipped private bridge, EVS and disclosure components with the
// hosted listener publisher and live handler supplied by this fixture.
func TestE2eUserNet6HostedSignedRecovery(t *testing.T) {
	requireUserSdkFixture(t)
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != "" && variant != "hosted" {
		t.Fatalf("unsupported NET-6 hosted companion variant %q", variant)
	}
	runNet6Hosted(t, true)
}

func runNet6Hosted(t *testing.T, verifyRecovery bool) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines,
			"  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		team, bridges := newNet6Team(t, ctx, world)
		defer bridges.Close()
		laptop, phone, desktop, cleo := bridges.devices[0], bridges.devices[1], bridges.devices[2], bridges.devices[3]
		setting := sidecar.DefaultListenersSettings()
		setting.DumpMinInterval = 50 * time.Millisecond
		dev := net6Listen(t, "0.0.0.0", net6DevPort)
		undisclosed := net6Listen(t, "0.0.0.0", 3001)
		own := net6Listen(t, "127.0.0.1", 3002)
		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { udp.Close() })
		ephemeralPort := udp.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		// The host's bridge maps its ordinary port rule to loopback. The
		// physical wildcard listener accepts that same destination.
		loopbackTarget := itBridgeDialerTarget{network: "tcp", address: netip.MustParseAddrPort("127.0.0.1:3000")}
		laptop.dialer.stateLock.Lock()
		laptop.dialer.targets[loopbackTarget] = &itBridgeService{owner: "Dana's dev server", tcp: dev}
		laptop.dialer.stateLock.Unlock()
		var requests atomic.Int64
		page := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			fmt.Fprintf(w, "Dana's dev fixture %s", r.URL.Path)
		})}
		pageDone := make(chan error, 1)
		go func() { pageDone <- page.Serve(dev) }()
		t.Cleanup(func() {
			page.Close()
			if err := <-pageDone; !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("close the dev fixture: %v", err)
			}
		})
		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatalf("create Dana's member vault: %v", err)
		}
		repo, err := team.CreateRepo(ctx, laptop.t3, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the listener-file fixture repository: %v", err)
		}
		for _, viewer := range []*itBridgeDevice{phone, cleo} {
			if _, err := team.Grant(ctx, laptop.t3, repo.RepoId(), viewer.t3.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
				t.Fatalf("grant %s read access to Dana's network list: %v", viewer.name, err)
			}
		}
		keysCtx, cancelKeys := context.WithTimeout(ctx, 30*time.Second)
		defer cancelKeys()
		for _, device := range []*itBridgeDevice{laptop, phone, cleo} {
			if _, err := worldKeysAwaitGeneration(keysCtx, device.t3, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s's listener-file encryption key: %v", device.name, err)
			}
		}
		for _, device := range []*itBridgeDevice{laptop, phone} {
			if _, err := worldKeysAwaitGeneration(keysCtx, device.t3, vaultId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s's acknowledgment vault encryption key: %v", device.name, err)
			}
		}
		cancelKeys()
		registry := net6Registry(t)
		acks, check := net6DisclosureOn(t, laptop, registry)
		_, phoneCheck := net6DisclosureOn(t, phone, registry)
		laptopCore := laptop.t3.Sidecar()
		app := net6SdkApp(t, ctx, laptopCore, sidecar.DaemonComputeDisclosureMethods(&sidecar.DaemonComputeDisclosureBackends{
			List: func(ctx context.Context, _ *sidecar.Sidecar, locale string) (*sidecar.ComputeDisclosureList, error) {
				list, err := registry.List(locale)
				if err != nil {
					return nil, err
				}
				verdict, err := check.Check(ctx, net6Disclosure)
				if err != nil {
					return nil, err
				}
				for _, view := range list.Disclosures {
					if view.Id == net6Disclosure {
						view.Covered, view.Acknowledged, view.Scope = verdict.Covered, verdict.Acknowledged, verdict.Scope
					}
				}
				return list, nil
			},
			Ack: func(ctx context.Context, _ *sidecar.Sidecar, args *sidecar.ComputeDisclosureAckArgs) error {
				return acks.Ack(ctx, args)
			},
		}))
		if app.Listeners() == nil {
			t.Fatal("the desktop SDK has no listeners surface")
		}
		store, err := laptopCore.LocalStore().Directory("user-net6-listeners", "user-net6-listeners")
		if err != nil {
			t.Fatal(err)
		}
		labels, err := sidecar.OpenListenersLabels(store, setting)
		if err != nil {
			t.Fatal(err)
		}
		if err := labels.SetLabel(net6Tcp, net6DevPort, &sidecar.ListenersLabel{Text: "node"}); err != nil {
			t.Fatal(err)
		}
		inventory := &net6Inventory{
			host: laptop, settings: setting, labels: labels, check: check, repo: repo,
			sockets: []net6Socket{
				{protocol: net6Tcp, address: dev.Addr().(*net.TCPAddr).AddrPort()},
				{protocol: net6Tcp, address: undisclosed.Addr().(*net.TCPAddr).AddrPort()},
				{protocol: net6Tcp, address: own.Addr().(*net.TCPAddr).AddrPort()},
				{protocol: net6Udp, address: udp.LocalAddr().(*net.UDPAddr).AddrPort()},
			},
		}
		discoverer, err := sidecar.NewListenersDiscoverer(setting)
		if err != nil {
			t.Fatal(err)
		}
		poller, err := sidecar.NewListenersPoller(ctx, &sidecar.ListenersPollerArgs{Discoverer: discoverer, Settings: setting})
		if err != nil {
			discoverer.Close()
			t.Fatal(err)
		}
		t.Cleanup(poller.Close)
		inventory.poller = poller
		registerNet6Rpc(t, ctx, laptop, inventory.live)
		phoneRpc := registerNet6Rpc(t, ctx, phone, nil)
		cleoRpc := registerNet6Rpc(t, ctx, cleo, nil)
		first := inventory.refresh(t, ctx)
		for _, socket := range inventory.sockets {
			if !slices.ContainsFunc(first.Sockets, socket.matches) {
				t.Fatalf("the Linux socket table missed the fixture socket %s", socket.address)
			}
		}
		if ephemeralPort < first.EphemeralFirstPort || net6Entry(inventory.list().File.GetEntries(), net6Udp, ephemeralPort) != nil {
			t.Fatal("the discovery list published an unlabeled socket in the ephemeral range")
		}
		if inventory.publish(t, ctx) || inventory.public.Load() != nil {
			t.Fatal("Dana's list published without the disclosure acknowledgment")
		}
		net6CheckWithheld(t, ctx, inventory, cleo, cleoRpc, protocol.ListenersWithheld_LISTENERS_WITHHELD_DISCLOSURE)
		view := net6DisclosureView(t, app)
		if !view.Asks || view.Covered || view.Version != 1 || view.Summary != "Publishing lists the services your devices offer." ||
			!slices.Contains(view.Exposed, "Network members can see names and ports of published services.") ||
			!slices.Contains(view.Private, "Loopback-only and hidden entries are for your own devices.") {
			t.Fatalf("Dana's listener disclosure: %+v", view)
		}
		if err := app.AckDisclosure(net6Disclosure); err != nil {
			t.Fatalf("Dana acknowledges the exact disclosure shown on the laptop: %v", err)
		}
		if after := net6DisclosureView(t, app); !after.Covered || after.Acknowledged != 1 {
			t.Fatalf("the laptop did not display its acknowledgment: %+v", after)
		}
		if err := phoneCheck.Require(ctx, net6Disclosure, "en"); err != nil {
			t.Fatalf("the phone could not read Dana's acknowledgment from her vault: %v", err)
		}
		t.Log("the desktop SDK acknowledged the signed disclosure and the phone read it back from Dana's vault")
		if inventory.publish(t, ctx) || inventory.public.Load() != nil || dev.accepted.Load() != 0 || len(laptop.dialer.Dials()) != 0 {
			t.Fatal("opening or acknowledging the draft published or connected to its listeners")
		}
		net6CheckWithheld(t, ctx, inventory, cleo, cleoRpc, protocol.ListenersWithheld_LISTENERS_WITHHELD_DEVICE)

		// The SDK has no Confirm for the first inventory yet. This fixture
		// supplies only that selection and carries the public file via EVS.
		inventory.confirmed.Store(true)
		if !inventory.publish(t, ctx) {
			t.Fatal("Dana's confirmed first inventory did not reach the fixture EVS repo")
		}
		phoneFile := inventory.read(t, ctx, phone)
		entry := net6Entry(phoneFile.GetEntries(), net6Tcp, net6DevPort)
		if entry.GetDesc() != "node" || entry.GetBind() != "0.0.0.0" || len(phoneFile.GetEntries()) != 2 {
			t.Fatalf("the phone's hosted listener file: %v", phoneFile)
		}
		addresses := laptop.currentWire().bridge.Status().Addresses
		if len(addresses) != 1 || !addresses[0].Is4() {
			t.Fatalf("Dana's laptop has no unambiguous private address: %v", addresses)
		}
		hostAddress := addresses[0]
		for _, viewer := range []*itBridgeDevice{phone, desktop, cleo} {
			net1AwaitTarget(t, ctx, bridges, viewer, laptop, hostAddress)
		}
		address := netip.AddrPortFrom(hostAddress, net6DevPort)
		if dev.accepted.Load() != 0 || requests.Load() != 0 || len(laptop.dialer.Dials()) != 0 {
			t.Fatal("reading the listener file probed the dev server")
		}
		net6Open(t, ctx, laptop, phone, address, dev, true)
		net6Open(t, ctx, laptop, cleo, address, dev, true)

		laptopDiscovery, removeLaptopDiscovery := attachItBridgeDiscovery(t, laptop, &sidecar.BridgeDiscoveryArgs{
			Listed:    func() []*sidecar.BridgeDiscoveryListedEntry { return inventory.public.Load().DiscoveryEntries() },
			HostLabel: func() string { return "dana-laptop" },
		})
		defer removeLaptopDiscovery()
		changes := connect.NewMonitor()
		desktopDiscovery, removeDesktopDiscovery := attachItBridgeDiscovery(t, desktop, &sidecar.BridgeDiscoveryArgs{
			Viewing: func() bool { return true },
			OnView:  func([]*sidecar.BridgeDiscoveryViewInstance) { changes.NotifyAll() },
		})
		defer removeDesktopDiscovery()
		browse := net6SdkApp(t, ctx, desktop.t3.Sidecar(), sidecar.NewDaemonBridgeDiscovery(&sidecar.DaemonBridgeDiscoveryArgs{
			Component: func(_ sidecar.Id, _ *sidecar.Sidecar) *sidecar.BridgeDiscoveryComponent { return desktopDiscovery },
		}).Methods())
		net6Browse(t, ctx, desktopDiscovery, changes, address, "node :3000")
		net6SdkBrowse(t, ctx, browse, laptop, address, "node :3000")

		if err := labels.SetHidden(net6Tcp, 3001, true); err != nil {
			t.Fatal(err)
		}
		if err := labels.SetLabel(net6Tcp, net6DevPort, &sidecar.ListenersLabel{Text: "Dana's dev server"}); err != nil {
			t.Fatal(err)
		}
		if !inventory.publish(t, ctx) {
			t.Fatal("Dana's updated inventory did not reach the fixture EVS repo")
		}
		laptopDiscovery.ViewingChanged()
		net6Browse(t, ctx, desktopDiscovery, changes, address, "Dana's dev server :3000")
		cleoFile := inventory.read(t, ctx, cleo)
		if len(cleoFile.GetEntries()) != 1 || net6Entry(cleoFile.GetEntries(), net6Tcp, net6DevPort).GetDesc() != "Dana's dev server" {
			t.Fatalf("Cleo's hosted listener file contained a private entry: %v", cleoFile)
		}
		phoneLive := net6Ask(t, ctx, phoneRpc, laptop)
		cleoLive := net6Ask(t, ctx, cleoRpc, laptop)
		if net6Entry(phoneLive.GetOwnViewEntries(), net6Tcp, 3001).GetOwnView() != protocol.ListenersOwnView_LISTENERS_OWN_VIEW_HIDDEN ||
			net6Entry(phoneLive.GetOwnViewEntries(), net6Tcp, 3002).GetOwnView() != protocol.ListenersOwnView_LISTENERS_OWN_VIEW_LOOPBACK ||
			len(cleoLive.GetOwnViewEntries()) != 0 {
			t.Fatal("the peer dispatcher did not keep hidden and loopback-only entries within Dana's devices")
		}
		t.Log("DNS-SD presented the relabeled server, and only Dana's devices received the hidden and loopback entries")
		if dev.accepted.Load() == 0 || requests.Load() != 2 {
			t.Fatal("only the two user-initiated Opens should have reached the dev server")
		}

		if verifyRecovery {
			accepted, dials := dev.accepted.Load(), len(laptop.dialer.Dials())
			inventory.verifySignedRecovery(t, ctx, world, phone, cleoFile)
			if dev.accepted.Load() != accepted || len(laptop.dialer.Dials()) != dials || requests.Load() != 2 {
				t.Fatal("the hosted recovery verification dialed the dev server")
			}
		}

		net6SaveReach(t, ctx, team, bridges, []*itBridgeDevice{phone, desktop})
		net6Open(t, ctx, laptop, cleo, address, dev, false)
		net6Open(t, ctx, laptop, phone, address, dev, true)
		t.Log("the signed rule change blocked Cleo's Open while Dana's phone still loaded the same page")
		if err := page.Close(); err != nil {
			t.Fatal(err)
		}
		stopped := net6Ask(t, ctx, cleoRpc, laptop)
		stoppedFile, err := sidecar.ParseListenersFile(stopped.GetFile(), laptop.SidecarId(), setting)
		if err != nil || len(stoppedFile.GetEntries()) != 0 || len(stopped.GetOwnViewEntries()) != 0 {
			t.Fatalf("Cleo's live Refresh after the dev server stopped: %v, %v", stoppedFile, err)
		}
		if !inventory.publish(t, ctx) || len(inventory.read(t, ctx, phone).GetEntries()) != 0 {
			t.Fatal("the updated hosted inventory still included the stopped server")
		}
		laptopDiscovery.ViewingChanged()
		net6Browse(t, ctx, desktopDiscovery, changes, address, "")
		if requests.Load() != 3 {
			t.Fatalf("the dev server took %d requests, want the three explicit Opens", requests.Load())
		}
		t.Log("two distinct members saw the hosted list, Dana's phone opened the page, and Cleo's live refresh observed its removal")
	})
}

func newNet6Team(t testing.TB, ctx context.Context, world *World) (*WorldTeam, *ItBridgeWorld) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "dana", 3, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	dana := team.Owner.Devices()
	person, err := world.NewPerson(ctx, "cleo")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, dana[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	cleo, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, dana[0], cleo); err != nil {
		t.Fatal(err)
	}
	cleoDevices, err := team.AddMemberDevices(ctx, cleo, invite, 1)
	if err != nil {
		t.Fatal(err)
	}
	bridgeSettings := DefaultItBridgeSettings()
	bridgeSettings.Seed = 6
	t.Logf("it bridge: seed %d", bridgeSettings.Seed)
	exchange := world.T3().Settings().Exchange
	bridges := &ItBridgeWorld{
		t: t, settings: bridgeSettings, world: world, network: team.WorldNetwork,
		random: rand.New(rand.NewPCG(bridgeSettings.Seed, 0)), exchangeSettings: exchange,
		clientStrategy:    connect.NewClientStrategy(world.T3().Context(), exchange.ClientStrategy),
		transportSettings: exchange.Transport,
	}
	t.Cleanup(bridges.Close)
	root := t.TempDir()
	for index, device := range append(dana, cleoDevices[0]) {
		name := []string{"laptop", "phone", "desktop", "cleo"}[index]
		peer := &itBridgeDevice{
			world: bridges, t3: device, settings: bridgeSettings.Wire, name: name,
			postureDirectory: filepath.Join(root, name), dialer: newItBridgeDialer(name),
		}
		bridges.devices = append(bridges.devices, peer)
		if err := peer.startWire(); err != nil {
			t.Fatal(err)
		}
	}
	bridges.owner = bridges.devices[0]
	block, err := bridges.readBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bridges.block = block
	laptop := bridges.owner
	filer, err := bridges.newFiler(laptop)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
	if err != nil || claimed == nil || !block.Contains(claimed.Address) {
		t.Fatalf("claim Dana's laptop address: %v, %v", claimed, err)
	}
	names, err := proto.Marshal(&protocol.ConfigNameTable{Names: []*protocol.ConfigName{{SidecarId: laptop.SidecarId().Bytes(), Name: "dana-laptop"}}})
	if err != nil {
		t.Fatal(err)
	}
	writer := &itBridgeHeadWriter{world: bridges, device: laptop}
	if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadNamesPath, names)
	}); err != nil {
		t.Fatal(err)
	}
	net6SaveReach(t, ctx, team, bridges, bridges.devices[1:])
	return team, bridges
}

// Uses the real subject/port ACL until dynamic listener rules are available.
func net6SaveReach(t testing.TB, ctx context.Context, team *WorldTeam, world *ItBridgeWorld, viewers []*itBridgeDevice) {
	t.Helper()
	src := make([]string, 0, len(viewers))
	for _, viewer := range viewers {
		src = append(src, "sidecar:"+viewer.SidecarId().String())
	}
	source, err := json.Marshal(map[string]any{"grants": []map[string]any{{
		"src": src, "dst": []string{"sidecar:" + world.owner.SidecarId().String()},
		"allow": []string{"dial"}, "ip": []string{"tcp:" + strconv.Itoa(net6DevPort)},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := team.SaveAclPolicy(ctx, world.owner.t3, string(source))
	if err != nil {
		t.Fatalf("save the signed dev-server ACL: %v", err)
	}
	if err := world.AwaitAdopted(ctx, pin.GetVersion()); err != nil {
		world.FailProgress(t, "adopt the signed dev-server ACL", err, nil)
	}
}

func net6Registry(t testing.TB) *sidecar.ComputeDisclosureRegistry {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "net6-disclosure", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	words := policy.Disclosure(net6Disclosure).Locales[0]
	words.Summary = "Publishing lists the services your devices offer."
	words.Exposed = []string{"Network members can see names and ports of published services."}
	words.Private = []string{"Loopback-only and hidden entries are for your own devices."}
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Disclosure(net6Disclosure); err != nil {
		t.Fatal(err)
	}
	return registry
}

func net6DisclosureOn(t testing.TB, peer *itBridgeDevice, registry *sidecar.ComputeDisclosureRegistry) (*sidecar.ComputeDisclosureAcks, *sidecar.ComputeDisclosureCheck) {
	t.Helper()
	evs, err := peer.t3.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	store, err := sidecar.NewMemberHarnessConfig(&sidecar.MemberHarnessConfigArgs{
		Self: func() (sidecar.Id, error) { return peer.SidecarId(), nil },
		Authority: func() (sidecar.MemberHarnessConfigAuthority, error) {
			return sidecar.NewMemberHarnessConfigAuthority(peer.t3.Follower().VerifiedState())
		},
		Vault: func(id sidecar.Id) sidecar.MemberHarnessConfigVault { return evs.Repo(id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	acks, err := sidecar.NewComputeDisclosureAcks(&sidecar.ComputeDisclosureAcksArgs{
		Store: func() (*sidecar.MemberHarnessConfig, error) { return store, nil }, Registry: registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	check, err := sidecar.NewComputeDisclosureCheck(&sidecar.ComputeDisclosureCheckArgs{Registry: registry, Acks: acks})
	if err != nil {
		t.Fatal(err)
	}
	return acks, check
}

func net6SdkApp(t testing.TB, ctx context.Context, running *sidecar.Sidecar, methods []*sidecar.DaemonMethod) *sdk.Sidecar {
	t.Helper()
	directory, err := os.MkdirTemp("", "net6-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "dev-listeners"
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance)),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close %s daemon: %v", instance, err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, directory
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app
}

func net6DisclosureView(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeDisclosureView {
	t.Helper()
	raw, err := app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	list := &sidecar.ComputeDisclosureList{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == net6Disclosure {
			return view
		}
	}
	t.Fatal("the SDK omitted the listeners disclosure")
	return nil
}

type net6Listener struct {
	net.Listener
	accepted atomic.Int64
}

func (self *net6Listener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err == nil {
		self.accepted.Add(1)
	}
	return conn, err
}

func net6Listen(t testing.TB, address string, port uint16) *net6Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", net.JoinHostPort(address, strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return &net6Listener{Listener: listener}
}

type net6Socket struct {
	protocol protocol.ListenersProtocol
	address  netip.AddrPort
}

func (self net6Socket) matches(socket *sidecar.ListenersSocket) bool {
	return self.protocol == socket.Protocol && self.address.Port() == socket.Port && self.address.Addr().Unmap() == socket.Bind.Unmap()
}

// Only the unfinished publisher and live-listener composition are fixtures.
// The inventory, serialization, peer transport, disclosures and EVS are native.
type net6Inventory struct {
	host      *itBridgeDevice
	settings  *sidecar.ListenersSettings
	labels    *sidecar.ListenersLabels
	check     *sidecar.ComputeDisclosureCheck
	poller    *sidecar.ListenersPoller
	repo      *sidecar.EvsRepo
	sockets   []net6Socket
	confirmed atomic.Bool
	public    atomic.Pointer[sidecar.ListenersListedSet]
}

func (self *net6Inventory) refresh(t testing.TB, ctx context.Context) *sidecar.ListenersDump {
	t.Helper()
	dump, err := self.freshDump(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return dump
}

func (self *net6Inventory) freshDump(ctx context.Context) (*sidecar.ListenersDump, error) {
	failed, _ := self.poller.FailureCounts()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-self.poller.Ask():
	}
	dump := self.poller.Last()
	if count, _ := self.poller.FailureCounts(); dump == nil || count != failed {
		return nil, errors.New("no successful fresh listener dump")
	}
	return dump, nil
}

func (self *net6Inventory) list() *sidecar.ListenersList {
	dump := *self.poller.Last()
	// These hosts share the test process. Attribute each actual OS socket
	// only to the fixture device that opened it.
	dump.Sockets = slices.DeleteFunc(slices.Clone(dump.Sockets), func(socket *sidecar.ListenersSocket) bool {
		return !slices.ContainsFunc(self.sockets, func(owned net6Socket) bool { return owned.matches(socket) })
	})
	return sidecar.BuildListenersList(&sidecar.ListenersInputs{
		SidecarId: self.host.SidecarId(), Now: dump.At, Dump: &dump, Labels: self.labels,
	}, self.settings)
}

func (self *net6Inventory) publish(t testing.TB, ctx context.Context) bool {
	t.Helper()
	err := self.check.Require(ctx, net6Disclosure, "en")
	if errors.Is(err, sidecar.ErrDisclosureRequired) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	if !self.confirmed.Load() {
		return false
	}
	list := self.list()
	contents, err := sidecar.MarshalListenersFile(list.File, self.settings)
	if err != nil {
		t.Fatal(err)
	}
	_, err = self.repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: self.path(), Content: bytes.NewReader(contents), Size: int64(len(contents)), Versioning: sidecar.EvsVersioningOff,
	})
	if err != nil {
		t.Fatalf("write the public listener file: %v", err)
	}
	self.public.Store(list.Listed)
	return true
}

func (self *net6Inventory) path() string { return "s/" + self.host.SidecarId().String() }

func net6CheckWithheld(t testing.TB, ctx context.Context, inventory *net6Inventory, viewer *itBridgeDevice, dispatcher *sidecar.Subprotocol, reason protocol.ListenersWithheld) {
	t.Helper()
	evs, err := viewer.t3.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evs.Repo(inventory.repo.RepoId()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: inventory.path(), Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Fatalf("read the unconfirmed hosted listener file: %v", err)
	}
	live := net6Ask(t, ctx, dispatcher, inventory.host)
	file, err := sidecar.ParseListenersFile(live.GetFile(), inventory.host.SidecarId(), inventory.settings)
	if err != nil || file.GetWithheld() != reason || len(file.GetEntries()) != 0 || len(live.GetOwnViewEntries()) != 0 {
		t.Fatalf("the unpublished live listener file: %v, %v", file, err)
	}
}

func (self *net6Inventory) read(t testing.TB, ctx context.Context, viewer *itBridgeDevice) *protocol.ListenersFile {
	t.Helper()
	evs, err := viewer.t3.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var contents bytes.Buffer
	if _, err := evs.Repo(self.repo.RepoId()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.path(), Fresh: true}, &contents); err != nil {
		t.Fatalf("%s reads the hosted listener file: %v", viewer.name, err)
	}
	file, err := sidecar.ParseListenersFile(contents.Bytes(), self.host.SidecarId(), self.settings)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// Dana's phone reads the relabeled public file on the laptop's signed EVS ref
// before the private EVS process stops and again after it reopens its stores.
func (self *net6Inventory) verifySignedRecovery(t testing.TB, ctx context.Context, world *World, phone *itBridgeDevice, want *protocol.ListenersFile) {
	t.Helper()
	writerId := self.host.SidecarId()
	if phone.SidecarId() == writerId || !phone.t3.Sidecar().Admitted() {
		t.Fatal("the hosted recovery requires Dana's independently admitted phone")
	}
	evs, err := phone.t3.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := evs.Repo(self.repo.RepoId())
	refId, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	args := &sidecar.EvsReadArgs{Path: self.path(), Fresh: true, MaxByteCount: int64(self.settings.FileMaxByteCount)}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var contents bytes.Buffer
		info, err := repo.ReadHead(step, args, &contents)
		return info, contents.Bytes(), err
	}
	verify := func(info *sidecar.EvsFileInfo, contents []byte, err error) {
		t.Helper()
		if err != nil || info == nil || info.RefId != refId || info.Path != self.path() || info.Version == 0 ||
			info.CommitVersion != 2 || info.HeadVersion != 2 || info.SignerSidecarId != writerId ||
			info.PushId == (sidecar.Id{}) || info.ClientId == (sidecar.Id{}) || info.Size != uint64(len(contents)) {
			t.Fatalf("the phone did not verify the laptop's relabeled signed listener file: %v", err)
		}
		file, err := sidecar.ParseListenersFile(contents, writerId, self.settings)
		if err != nil || !proto.Equal(file, want) {
			t.Fatalf("the phone did not see the already verified public listener inventory: %v", err)
		}
	}
	beforeInfo, before, err := read()
	verify(beforeInfo, before, err)

	evsBlock := world.Block(WorldBlockEvs)
	if evsBlock == nil || evsBlock.RunCount() != 1 {
		t.Fatal("the hosted recovery must start on the original owned EVS run")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned hosted EVS: %v", err)
	}
	info, contents, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(contents) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero listener-file bytes: %v", err)
	}
	if _, available := evsBlock.Status(); available || evsBlock.RunCount() != 1 {
		t.Fatal("the owned EVS changed before the phone observed the outage")
	}
	t.Log("NET-6 hosted companion observed a retryable EVS 503 with zero listener-file bytes")
	if err := world.Start(WorldBlockEvs); err != nil || evsBlock.RunCount() != 2 {
		t.Fatalf("reopen the owned EVS once on its original stores: %v", err)
	}
	afterInfo, after, err := read()
	verify(afterInfo, after, err)
	if afterInfo.Version != beforeInfo.Version || afterInfo.PushId != beforeInfo.PushId ||
		afterInfo.ClientId != beforeInfo.ClientId || afterInfo.GitOid != beforeInfo.GitOid || !bytes.Equal(after, before) {
		t.Fatal("the recovering phone read a different signed listener file")
	}
	t.Logf("NET-6 hosted companion recovered the laptop's signed listener file at ref %s commit %d, path version %d, push %s, signer %s, client %s, SHA-256 %x",
		refId, afterInfo.CommitVersion, afterInfo.Version, afterInfo.PushId, writerId, afterInfo.ClientId, sha256.Sum256(after))
}

func net6Entry(entries []*protocol.ListenersEntry, wire protocol.ListenersProtocol, port uint16) *protocol.ListenersEntry {
	for _, entry := range entries {
		if entry.GetProto() == wire && entry.GetPort() == uint32(port) {
			return entry
		}
	}
	return nil
}

func net6Open(t testing.TB, ctx context.Context, host, viewer *itBridgeDevice, address netip.AddrPort, dev *net6Listener, wantReach bool) {
	t.Helper()
	if reach := host.currentWire().bridge.DiscoveryReach(connect.Id(viewer.SidecarId()), address, connect.IpProtocolTcp); reach != wantReach {
		t.Fatalf("%s's dev-server reach badge is %t, want %t", viewer.name, reach, wantReach)
	}
	before := dev.accepted.Load()
	step, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, destination string) (net.Conn, error) {
		if destination != address.String() {
			return nil, errors.New("the listener Open selected another destination")
		}
		return viewer.currentWire().DialTcp(ctx, address)
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(step, http.MethodGet, "http://"+address.String()+"/"+viewer.name, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := (&http.Client{Transport: transport}).Do(request)
	if !wantReach {
		if reply != nil {
			reply.Body.Close()
		}
		// GVisor's gonet reports a refused handshake through a net.OpError
		// containing the stack's text error.
		var dialError *net.OpError
		if !errors.As(err, &dialError) || dialError.Op != "connect" || dialError.Net != "tcp" || dialError.Addr == nil ||
			dialError.Addr.String() != address.String() || dialError.Err == nil || dialError.Err.Error() != "connection was refused" ||
			dev.accepted.Load() != before {
			t.Fatalf("%s's blocked Open did not get a TCP refusal with no physical accept: %v", viewer.name, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("%s opens the reachable dev server: %v", viewer.name, err)
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(io.LimitReader(reply.Body, 256))
	if err != nil || reply.StatusCode != http.StatusOK || string(body) != "Dana's dev fixture /"+viewer.name {
		t.Fatalf("%s's dev-server page: %d %q, %v", viewer.name, reply.StatusCode, body, err)
	}
}

func net6Browse(t testing.TB, ctx context.Context, component *sidecar.BridgeDiscoveryComponent, changes *connect.Monitor, address netip.AddrPort, name string) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		changed := changes.NotifyChannel()
		index := slices.IndexFunc(component.View(), func(entry *sidecar.BridgeDiscoveryViewInstance) bool {
			return entry.Address == address.Addr() && entry.Port == address.Port() && entry.Service == "_http._tcp" &&
				(name == "" || entry.Name == name)
		})
		if (index >= 0) == (name != "") {
			return
		}
		select {
		case <-step.Done():
			t.Fatalf("the private DNS-SD view did not converge for %s (%q): %v", address, name, step.Err())
		case <-changed:
		}
	}
}

func net6SdkBrowse(t testing.TB, ctx context.Context, app *sdk.Sidecar, host *itBridgeDevice, address netip.AddrPort, name string) {
	t.Helper()
	discovery := app.GetDiscovery()
	if discovery == nil {
		t.Fatal("the desktop SDK omitted the discovery view")
	}
	type result struct {
		value *sdk.SidecarBytes
		err   error
	}
	replies := make(chan result, 1)
	discovery.List(userFindBytesCallback(func(value *sdk.SidecarBytes, err error) { replies <- result{value: value, err: err} }))
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case reply := <-replies:
		if reply.err != nil || reply.value == nil || !reply.value.Ok {
			t.Fatalf("the desktop SDK reads Bonjour discovery: %v", reply.err)
		}
		devices := &sidecar.DaemonBridgeDevicesReply{}
		if err := json.Unmarshal(reply.value.Data, devices); err != nil {
			t.Fatal(err)
		}
		for _, remote := range devices.Remote {
			if remote.SidecarId == host.SidecarId() && remote.Name == "dana-laptop" && slices.ContainsFunc(remote.Instances, func(entry *sidecar.DaemonBridgeInstance) bool {
				return entry.Name == name && entry.Service == "_http._tcp" && entry.Address == address.Addr().String() && entry.Port == address.Port()
			}) {
				return
			}
		}
		t.Fatalf("the desktop SDK did not show the laptop's %q at %s", name, address)
	}
}

type net6Rpc struct {
	handle     sidecar.SubprotocolHandler
	dispatcher chan *sidecar.Subprotocol
}

func (self *net6Rpc) Name() string { return "user-net6-listener-rpc" }

func (self *net6Rpc) Attach(env *sidecar.SidecarEnv) error {
	if self.handle != nil {
		remove, err := env.Subprotocol.Handle(protocol.MessageType_LISTENERS, self.handle, nil)
		if err != nil {
			return err
		}
		context.AfterFunc(env.Ctx, remove)
	}
	select {
	case self.dispatcher <- env.Subprotocol:
	default:
	}
	return nil
}

func (self *net6Rpc) Close() {}

func registerNet6Rpc(t testing.TB, ctx context.Context, device *itBridgeDevice, handle sidecar.SubprotocolHandler) *sidecar.Subprotocol {
	t.Helper()
	rpc := &net6Rpc{handle: handle, dispatcher: make(chan *sidecar.Subprotocol, 1)}
	remove, err := device.t3.Sidecar().AddComponent(rpc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	case dispatcher := <-rpc.dispatcher:
		return dispatcher
	}
}

// A scenario-only LISTENERS handler. The real dispatcher verifies the peer,
// and the real member consent state decides whether own-view bytes may leave.
func (self *net6Inventory) live(ctx context.Context, incoming *sidecar.SubprotocolRequest) ([]byte, error) {
	if incoming.Peer == nil || incoming.Peer.Admission == nil {
		return nil, &sidecar.SubprotocolError{Code: protocol.ErrorCode_ERR_PERMISSION_DENIED}
	}
	request := &protocol.ListenersRequest{}
	if err := proto.Unmarshal(incoming.Body, request); err != nil || !bytes.Equal(request.GetDeviceScope(), self.host.SidecarId().Bytes()) {
		return nil, &sidecar.SubprotocolError{Code: protocol.ErrorCode_ERR_INVALID_ARGUMENT}
	}
	if _, err := self.freshDump(ctx); err != nil {
		return nil, err
	}
	state := self.host.t3.Follower().VerifiedState()
	acl, err := state.Acl()
	if err != nil {
		return nil, err
	}
	list := self.list()
	verdict, err := self.check.Check(ctx, net6Disclosure)
	if err != nil {
		return nil, err
	}
	if !verdict.Covered || !self.confirmed.Load() {
		list.File.Withheld = protocol.ListenersWithheld_LISTENERS_WITHHELD_DEVICE
		if !verdict.Covered {
			list.File.Withheld = protocol.ListenersWithheld_LISTENERS_WITHHELD_DISCLOSURE
		}
		list.File.Entries, list.Own = nil, nil
	}
	answer := &protocol.ListenersResult{}
	answer.File, err = sidecar.MarshalListenersFile(list.File, self.settings)
	if err != nil {
		return nil, err
	}
	if request.GetIncludeOwnView() && acl.ConsentedFor(incoming.Peer.SidecarId, self.host.t3.MemberId) {
		answer.OwnViewEntries = list.Own
	}
	return proto.Marshal(answer)
}

func net6Ask(t testing.TB, ctx context.Context, dispatcher *sidecar.Subprotocol, host *itBridgeDevice) *protocol.ListenersResult {
	t.Helper()
	identity := host.t3.Sidecar().Identity()
	if err := dispatcher.EnsureHello(ctx, identity.ClientId); err != nil {
		t.Fatal(err)
	}
	if peer, ok := dispatcher.PeerIdentity(identity.ClientId); !ok || peer.SidecarId != identity.SidecarId {
		t.Fatal("the live listeners RPC reached another sidecar")
	}
	request, err := proto.Marshal(&protocol.ListenersRequest{DeviceScope: identity.SidecarId.Bytes(), IncludeOwnView: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := dispatcher.Call(ctx, identity.ClientId, protocol.MessageType_LISTENERS, request, nil)
	if err != nil {
		t.Fatalf("refresh the laptop's listeners: %v", err)
	}
	result := &protocol.ListenersResult{}
	if err := proto.Unmarshal(raw, result); err != nil {
		t.Fatal(err)
	}
	return result
}
