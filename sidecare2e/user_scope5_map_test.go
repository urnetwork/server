//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-5, step 2's container listener. Dana's agents run a service in their enclave's container, and she maps it from
// her desktop's app: the stock Map, her own root session over the bundled client, and the stock `ur bridge expose` there.
//
// Two stand-ins for what the enclave's image has and this container may not make: the namespace of the agents' container,
// whose sockets are read here as this process's own, marked with the container's address as the image's discoverer marks
// them (sidecar/listeners_enclave.go), and the root control socket, a daemon of root's own that takes a map onto that
// address and nothing else, on nobody's word (sidecar/cli/enclave_control.go, a main package this test cannot import).

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The agents' container's address in the enclave's image.
var userScope5ContainerAddress = netip.MustParseAddr("10.88.0.2")

// The sockets of the agents' container, as the enclave's daemon lists them.
type userScope5Container struct {
	sidecar.ListenersDiscoverer
	ports []uint16
}

// See sidecar.ListenersDiscoverer.
func (self *userScope5Container) Dump(ctx context.Context) ([]*sidecar.ListenersSocket, error) {
	sockets, err := self.ListenersDiscoverer.Dump(ctx)
	sockets = slices.DeleteFunc(sockets, func(socket *sidecar.ListenersSocket) bool { return !slices.Contains(self.ports, socket.Port) })
	for _, socket := range sockets {
		socket.ContainerAddress, socket.EphemeralFirstPort = userScope5ContainerAddress, self.EphemeralFirstPort()
	}
	return sockets, err
}

// What the enclave's daemon files a map with.
type userScope5Bridge struct {
	*sidecar.BridgeFiler
	core *sidecar.Sidecar
}

// See sidecar.DaemonBridgeBackend.
func (self *userScope5Bridge) SidecarId() sidecar.Id { return self.core.Identity().SidecarId }

// See sidecar.DaemonBridgeBackend.
func (self *userScope5Bridge) List(context.Context) (*sidecar.DaemonBridgeList, error) {
	return &sidecar.DaemonBridgeList{}, nil
}

// See sidecar.DaemonBridgeBackend.
func (self *userScope5Bridge) ResolveSidecar(ctx context.Context, name string) (sidecar.Id, error) {
	return self.ResolvePeer(ctx, name)
}

// See sidecar.DaemonBridgeBackend.
func (self *userScope5Bridge) DialForward(context.Context, string, netip.AddrPort) (net.Conn, error) {
	return nil, errors.New("root's route of an enclave forwards nothing")
}

// Dana's enclave with services in its agents' container.
type userScope5Enclave struct {
	*userEncWorld
	closing *caseClose
	room    *userImportRoom
	core    *sidecar.Sidecar
}

// Lists the container's services for its sponsor and opens root's route, as startUrEnclaveListeners does in the image.
// The answer ends both, before the enclave does.
func (self *userScope5Enclave) serve(ctx context.Context, t testing.TB, ports ...uint16) func() {
	t.Helper()
	discoverer, err := sidecar.NewListenersDiscoverer(nil)
	if err != nil {
		t.Fatal(err)
	}
	unbind, err := self.core.BindListenersDaemon(&sidecar.ListenersDaemonHostArgs{
		Discoverer: &userScope5Container{ListenersDiscoverer: discoverer, ports: ports}, SshServer: true,
		InterfaceAddresses: func() []netip.Addr { return nil },
	})
	if err != nil {
		discoverer.Close()
		t.Fatalf("list the sockets of the agents' container: %v", err)
	}
	follower := self.core.ConfigFollower()
	filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
		Sidecar: self.core, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal,
	})
	if err != nil {
		t.Fatal(err)
	}
	// what the image's daemon registers with its filer, without which the enclave's gate reserves no map
	removeExpose := self.core.RegisterEffectLookup(sidecar.SidecarActionExpose, filer.Lookup)
	backend := &userScope5Bridge{BridgeFiler: filer, core: self.core}
	bridges, err := sidecar.NewDaemonBridges(ctx, &sidecar.DaemonBridgesArgs{
		Backend: func(context.Context, sidecar.Id, *sidecar.Sidecar) (sidecar.DaemonBridgeBackend, error) {
			return backend, nil
		},
		Listen: func(*sidecar.DaemonLocalListenArgs) (*sidecar.DaemonLocalListener, error) {
			return nil, errors.New("root's route of an enclave listens for nothing")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	expose := &sidecar.DaemonMethod{Name: sidecar.DaemonMethodBridgeExpose, Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		params := &sidecar.DaemonBridgeExposeParams{}
		if err := json.Unmarshal(call.Params, params); err != nil || params.Target != userScope5ContainerAddress.String() || params.Port == 0 {
			return nil, fmt.Errorf("on an enclave ur bridge expose maps one port of its agents' container, not %s: %v", call.Params, err)
		}
		return bridges.Expose(ctx, call.NetworkId, call.Sidecar, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActUnconfirmed, AsksPerson: true}, params)
	}}
	root, daemon := newUserModelPolicyDaemon(t, ctx, self.executable, self.core, expose)
	self.room.system.giveRoot(root.env)
	return func() {
		self.room.system.giveRoot(nil)
		daemon.RemoveSidecar(self.core.Identity().NetworkId)
		bridges.Close()
		removeExpose()
		unbind()
	}
}

// Dana maps a service from her desktop's app and answers the request her phone shows of it. Answers what her app was
// told.
func (self *userScope5Enclave) mapIt(ctx context.Context, t testing.TB, port uint16, verdict string) error {
	t.Helper()
	told := make(chan error, 1)
	go func() {
		told <- self.desk.app.Listeners().Map(self.core.Identity().SidecarId.String(), int64(port), "tcp")
	}()
	awaitPassiveVaultT3(t, ctx, "the map's request on Dana's phone", func(step context.Context) (bool, error) {
		select {
		case err := <-told:
			return false, fmt.Errorf("the map of port %d ended before she was asked: %w\n%s", port, err, strings.Join(self.room.system.rootRuns(), "\n"))
		default:
		}
		record, err := self.core.Record()
		if err != nil {
			return false, err
		}
		if err := record.Flush(step); err != nil {
			return false, err
		}
		return len(self.asks(port)) == 1, nil
	})
	item := self.asks(port)[0]
	card := fmt.Sprintf("the request to map port %d", port)
	self.closing.Screens().Showed("phone", card, item.Text)
	self.closing.Screens().Says("phone", card, strconv.Itoa(int(port)))
	if err := self.decideOnPhone(ctx, sidecar.Id(item.ApprovalId.Bytes()), verdict, nil); err != nil {
		t.Fatalf("answer the map of port %d: %v", port, err)
	}
	select {
	case err := <-told:
		if err != nil && verdict == "approve" {
			return fmt.Errorf("%w; the enclave's command printed:\n%s", err, self.room.system.rootSaid.String())
		}
		return err
	case <-ctx.Done():
		t.Fatalf("the map of port %d never ended: %v", port, ctx.Err())
		return nil
	}
}

// The requests on Dana's phone that name port.
func (self *userScope5Enclave) asks(port uint16) []*sdk.SidecarApprovalItem {
	return slices.DeleteFunc(self.pending(self.t), func(item *sdk.SidecarApprovalItem) bool {
		return !strings.Contains(item.Text, strconv.Itoa(int(port)))
	})
}

// The enclave as Dana's desktop shows it once it asked: its own-view entries, which only its sponsor's devices read.
func (self *userScope5Enclave) listed(ctx context.Context, t testing.TB) *sidecar.ListenersAppDevice {
	t.Helper()
	if err := self.desk.app.Listeners().Refresh(self.core.Identity().SidecarId.String()); err != nil {
		return nil
	}
	list := &sidecar.ListenersAppList{}
	if printed := self.desk.mustRun(ctx, "listeners", "--json", "--all"); json.Unmarshal([]byte(printed), list) != nil {
		t.Fatalf("ur listeners --all: %s", printed)
	}
	index := slices.IndexFunc(list.Devices, func(device *sidecar.ListenersAppDevice) bool {
		return device.Sidecar == self.core.Identity().SidecarId.String()
	})
	if index < 0 {
		return nil
	}
	return list.Devices[index]
}

// Whether device shows port as a service of the agents' container that Dana could map.
func userScope5Offered(device *sidecar.ListenersAppDevice, port uint16) bool {
	return device != nil && slices.ContainsFunc(device.Entries, func(entry *sidecar.ListenersAppEntry) bool {
		return entry.MapIt && entry.Address == netip.AddrPortFrom(userScope5ContainerAddress, port).String()
	})
}

// The ports of the enclave that its network's ledger maps into the agents' container, as Dana's desktop reads it.
func (self *userScope5Enclave) mapped(ctx context.Context, t testing.TB) []uint16 {
	t.Helper()
	follower := self.desk.core.ConfigFollower()
	reader, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
		Sidecar: self.desk.core, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal,
	})
	if err != nil {
		t.Fatal(err)
	}
	rules, err := reader.ListRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ports := []uint16{}
	for _, rule := range rules {
		if rule.Owner != self.core.Identity().SidecarId || rule.Map == nil || rule.Withdrawn != nil {
			continue
		}
		if target, _ := netip.AddrFromSlice(rule.Map.GetTarget()); target != userScope5ContainerAddress || len(rule.Map.GetPorts()) != 1 ||
			rule.Map.GetPorts()[0].GetFirst() != rule.Map.GetTargetPort() || rule.Standing {
			t.Errorf("the enclave maps %+v, approved by %s", rule.Map, rule.ApprovalId)
		}
		ports = append(ports, uint16(rule.Map.GetTargetPort()))
	}
	return ports
}

// Step 2's container listener, mapped. Dana's desktop lists what her enclave's agents listen on inside their container,
// which no device reaches. She maps one from the app: root's session files it, her phone asks her, and it stands once
// she approved. One she declines stays closed.
func TestE2eUserScope5ContainerMap(t *testing.T) {
	qualification := newUserVariantRun(t, "SCOPE-5", "default")
	closing := newCaseClose(t, "SCOPE-5", nil)
	settings := newUserEncSettings("dana-scope5-map")
	settings.ConfigureWorld = closing.join
	listens := func(device *sidecar.SidecarSettings) {
		device.Listeners = sidecar.DefaultListenersSettings()
		device.Listeners.PublishDelay, device.Listeners.PublishMinInterval = 100*time.Millisecond, time.Second
		device.Listeners.AskMinInterval = 100 * time.Millisecond
	}
	settings.Timeout, settings.Computer, settings.Guest, settings.SaysRoomImage = 8*time.Minute, listens, listens, true
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name = "harbor-bench"
		desk := world.desk
		world.public.expectImportWindows(closing)
		room, _ := world.create(ctx, t, name, false)
		world.expectRoomEnds(closing, room)
		userEncShowed(closing, "phone", "the create's card", world.takeCards(t, userImportCreateCard)[0].Text, map[string]string{"enclave's name": name})
		world.requireHostKey(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		device := room.at().SidecarId
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.core.Identity().SidecarId, enclave: device}
		desk.core.UseEnclaveSshDialForTest(t, relay.dial)

		// what her agents' programs listen on in there
		ports := []uint16{}
		for range 2 {
			service, err := net.Listen("tcp4", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			ports = append(ports, uint16(service.Addr().(*net.TCPAddr).Port))
		}
		mapped, declined := ports[0], ports[1]
		self := &userScope5Enclave{userEncWorld: world, closing: closing, room: room, core: room.room.guest.Sidecar()}
		end := self.serve(ctx, t, ports...)
		openUserScope5Desktop(t, "laptop", desk)

		// Her desktop reads both from the enclave, which publishes neither: each at an address no device reaches.
		awaitPassiveVaultT3(t, ctx, "the container's services in Dana's list", func(step context.Context) (bool, error) {
			listed := self.listed(step, t)
			return userScope5Offered(listed, mapped) && userScope5Offered(listed, declined), nil
		})
		closing.Screens().Showed("laptop", "ur listeners --all", desk.mustRun(ctx, "listeners", "--all"))
		closing.Screens().Says("laptop", "ur listeners --all", strconv.Itoa(int(mapped)), strconv.Itoa(int(declined)))
		if before := self.mapped(ctx, t); len(before) != 0 {
			t.Errorf("the enclave maps %v before she asked", before)
		}

		// A map of a port nothing listens on runs nothing in there and asks nobody.
		if err := desk.app.Listeners().Map(device.String(), 9, "tcp"); err == nil || len(room.system.rootRuns()) != 0 || len(self.asks(9)) != 0 {
			t.Errorf("a map of a port nothing listens on: %v, after root ran %q", err, room.system.rootRuns())
		}

		// She declines one, which nothing maps, and approves the other.
		if err := self.mapIt(ctx, t, declined, sdk.SidecarDecisionDeny); err == nil {
			t.Error("her app was told that a map she declined stands")
		}
		disturbed := qualification.Disturb(t, world.World, 0, 1, userLostPush(1+int(qualification.Seed%2)))
		if err := self.mapIt(ctx, t, mapped, sdk.SidecarDecisionApprove); err != nil {
			t.Fatalf("map port %d: %v\n%s", mapped, err, strings.Join(room.system.rootRuns(), "\n"))
		}
		awaitPassiveVaultT3(t, ctx, "the map in the network's ledger", func(step context.Context) (bool, error) {
			return slices.Contains(self.mapped(step, t), mapped), nil
		})
		if stands := self.mapped(ctx, t); !slices.Equal(stands, []uint16{mapped}) {
			t.Errorf("the enclave maps %v, and she approved %d alone", stands, mapped)
		}
		disturbed()
		if ran := room.system.rootRuns(); len(ran) != 2 || slices.ContainsFunc(ran, func(run string) bool { return !strings.Contains(run, "ur bridge expose ") }) {
			t.Errorf("root ran %q, wanted her two maps", ran)
		}

		end()
		if removed := desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval to remove " + name, reply: "y"}}, "enclave", "rm", name); removed.err != nil {
			t.Fatalf("remove %s: %v\n%s", name, removed.err, removed.output)
		}
		world.takeCards(t, userImportDeleteCard)
		world.requireGone(ctx, t, room)
		world.requirePrivate(t, map[string]string{"SCOPE-5 mapped enclave": name})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}
