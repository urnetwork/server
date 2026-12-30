//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-1's ways into the private network that carry packets (INTEGRATION.md section 11): Dana's phone, whose VPN
// component takes what the phone's programs send, her laptop's desktop app, whose component does so beside `ur daemon`,
// and her laptop under `ur tun`.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The VPN component's own keychain, which the phone's app never reads.
type net1PhoneKeys struct {
	stateLock sync.Mutex
	values    map[string]string
}

// Keeps the value in memory.
func (self *net1PhoneKeys) PutSecret(name string, valueBase64 string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = valueBase64
	return sdk.SidecarForwardKeyStoreOk
}

// The value kept under name, or that there is none.
func (self *net1PhoneKeys) GetSecret(name string) *sdk.SidecarForwardSecret {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	value, ok := self.values[name]
	if !ok {
		return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretAbsent}
	}
	return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretPresent, ValueBase64: value}
}

// A name that is absent is no error.
func (self *net1PhoneKeys) DeleteSecret(name string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return sdk.SidecarForwardKeyStoreOk
}

// The phone's packets: its programs' sockets on a stack of their own, and the VPN component that carries them.
type net1PhonePath struct {
	device  *sdk.DeviceLocal
	tun     *connect.Tun
	workers sync.WaitGroup
	// takes the component down, once
	close func()
}

// Starts the VPN component and gives it to the phone's app, which sets its forwarding up from the verified network.
func startNet1PhonePath(ctx context.Context, t testing.TB, world *userVariantWorld) *net1PhonePath {
	t.Helper()
	self := openNet1Path(ctx, t, world)
	world.Phone.app.SetForwardingDevice(self.device)
	return self
}

// Starts a VPN component signed in to Dana's network, which no app of hers has set up yet.
func openNet1Path(ctx context.Context, t testing.TB, world *userVariantWorld) *net1PhonePath {
	t.Helper()
	settings := sdk.NewForwardingDeviceSettingsForTest(t, t.TempDir(), &net1PhoneKeys{values: map[string]string{}})
	tunSettings := connect.DefaultTunSettings()
	// the private network carries IPv4 alone
	tunSettings.DisableIpv6 = true
	tun, err := connect.CreateTun(t.Context(), tunSettings)
	if err != nil {
		t.Fatal(err)
	}
	self := &net1PhonePath{tun: tun, device: signInUserSdkDeviceWith(ctx, t, world.Space, world.Credential, settings)}
	stop := self.device.AddReceivePacketCallback(func(_ connect.TransferPath, _ protocol.ProvideMode, _ *connect.IpPath, packet []byte) {
		// a packet the stack has no room for is lost, as on any link
		tun.Write(packet)
	})
	self.workers.Go(func() {
		for {
			packets := make([][]byte, 64)
			n, err := tun.ReadBatch(packets)
			if err != nil {
				return
			}
			self.device.SendPacketsNoCopy(packets[:n])
		}
	})
	self.close = sync.OnceFunc(func() {
		stop()
		if err := tun.Close(); err != nil {
			t.Errorf("close the phone's stack: %v", err)
		}
		self.workers.Wait()
		self.device.Close()
	})
	userVariantCleanup(t, self.close)
	return self
}

// Waits until the component holds the network's rules.
func (self *net1PhonePath) awaitEnforcing(ctx context.Context, t testing.TB, networkId sidecar.Id) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if status := self.status(networkId); status == nil || status.Posture != "enforcing_doc" && status.Posture != "enforcing_nodoc" {
			return fmt.Errorf("the VPN component's network is %+v", status)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The component's state for the network, as the phone's settings show it.
func (self *net1PhonePath) status(networkId sidecar.Id) *sdk.BridgeNetworkStatus {
	status := self.device.GetBridgeStatus()
	if status == nil || status.Networks == nil {
		return nil
	}
	for i := range status.Networks.Len() {
		if network := status.Networks.Get(i); network.NetworkId != nil && network.NetworkId.String() == networkId.String() {
			return network
		}
	}
	return nil
}

// How a device of NET-1 opens a connection.
type net1Dial func(ctx context.Context, network, address string) (net.Conn, error)

// Asks the block's resolver for name over dial.
func askNet1Name(ctx context.Context, dial net1Dial, resolver netip.Addr, name string, queryType uint16) (*dns.Msg, error) {
	askCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dial(askCtx, "udp4", netip.AddrPortFrom(resolver, 53).String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := askCtx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	query := new(dns.Msg).SetQuestion(dns.Fqdn(name), queryType)
	if err := (&dns.Conn{Conn: conn}).WriteMsg(query); err != nil {
		return nil, err
	}
	answer, err := (&dns.Conn{Conn: conn}).ReadMsg()
	if err != nil {
		return nil, err
	}
	if answer.Id != query.Id {
		return nil, errors.New("another query's answer")
	}
	return answer, nil
}

// The server's name answers its address and nothing of any other type. A name nobody has is not the zone's to answer
// (BridgeZone.Answer): it goes on to the device's own resolver, which the world has none of, so no address comes back.
func holdNet1Names(ctx context.Context, t testing.TB, dial net1Dial, zone string, address netip.Addr) {
	t.Helper()
	block, _ := address.Prefix(16)
	resolver, name := net1AddressAt(block, 53), "server."+zone
	if err := s5Wait(ctx, func() error {
		answer, err := askNet1Name(ctx, dial, resolver, name, dns.TypeA)
		if err != nil {
			return err
		}
		if len(answer.Answer) != 1 {
			return fmt.Errorf("%s answers %v", name, answer)
		}
		if row, ok := answer.Answer[0].(*dns.A); !ok || row.A.String() != address.String() {
			return fmt.Errorf("%s answers %v, not %s", name, answer.Answer, address)
		}
		return nil
	}); err != nil {
		t.Fatalf("the server's name: %v", err)
	}
	for _, queryType := range []uint16{dns.TypeAAAA, dns.TypeTXT, dns.TypeMX, dns.TypeSRV, dns.TypeHTTPS} {
		answer, err := askNet1Name(ctx, dial, resolver, name, queryType)
		if err != nil || answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 0 {
			t.Errorf("%s %s answers %v, %v, not no data", name, dns.TypeToString[queryType], answer, err)
		}
	}
	if answer, err := askNet1Name(ctx, dial, resolver, "nobody."+zone, dns.TypeA); err != nil || len(answer.Answer) != 0 ||
		answer.Rcode != dns.RcodeNameError && answer.Rcode != dns.RcodeServerFailure {
		t.Errorf("a name nobody has answers %v, %v", answer, err)
	}
}

// Waits until the phone's VPN component gives no address for name, which answered address while its device stood.
func awaitNet1NameGone(ctx context.Context, t testing.TB, path *net1PhonePath, networkId sidecar.Id, name string, address netip.Addr) {
	t.Helper()
	block, err := address.Prefix(16)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().StepTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		answer, err := askNet1Name(waitCtx, path.tun.DialContext, net1AddressAt(block, 53), name, dns.TypeA)
		if err != nil {
			return err
		}
		if len(answer.Answer) != 0 {
			return fmt.Errorf("it answers %v", answer.Answer)
		}
		return nil
	}); err != nil {
		t.Errorf("the name of a device Dana removed stays on her phone: %v, with the VPN component at %+v", err, path.status(networkId))
	}
}

// The zone Dana's devices have their names in.
func net1Zone(ctx context.Context, t testing.TB, phone *userSdkPhone) string {
	t.Helper()
	zones := []string{}
	if err := s5Wait(ctx, func() error {
		if zones = phone.app.Core().PrivateNameZones(); len(zones) == 0 {
			return errors.New("the phone knows no zone")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return zones[0]
}

// Serves the server's page and login on its overlay address and answers that address.
func exposeNet1(ctx context.Context, t testing.TB, server *userVariantNative, served *net1Server) netip.Addr {
	t.Helper()
	address := netip.Addr{}
	for _, port := range []struct{ overlay, local int }{{overlay: 80, local: served.webPort}, {overlay: net1LoginPort, local: served.sshPort}} {
		words, err := server.run(ctx, "bridge", "expose", fmt.Sprintf(":%d=127.0.0.1:%d", port.overlay, port.local))
		if err != nil {
			t.Fatalf("serve port %d: %v %q\n%s", port.overlay, err, words, server.recentLogs())
		}
		_, exposed, _ := strings.Cut(words, "exposed    ")
		shown, _, _ := strings.Cut(exposed, ",")
		endpoint, err := netip.ParseAddrPort(shown)
		if err != nil || int(endpoint.Port()) != port.overlay || (address.IsValid() && endpoint.Addr() != address) {
			t.Fatalf("port %d is served at %q: %q", port.overlay, shown, words)
		}
		address = endpoint.Addr()
	}
	return address
}

// NET-1, the phone's leg: Dana's phone opens her server's page by its name through its VPN component, and a download
// there goes on when the phone changes network.
func TestE2eUserNet1Phone(t *testing.T) {
	run := newUserVariantRun(t, "NET-1", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Phone, settings.Laptop = true, false
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		server := world.AddNative(ctx, t, "server")
		networkId := sidecar.Id(world.Network.NetworkId)
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("net1 phone page"))
		world.NameDevice(ctx, t, server.Binding.SidecarId, server.Name)
		address := exposeNet1(ctx, t, server, served)

		var fault *userVariantFaultRun
		if run.Chaos {
			disturbed := userVariantFault{Device: userVariantPhone, Count: 1}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		path := startNet1PhonePath(ctx, t, world)
		path.awaitEnforcing(ctx, t, networkId)
		holdNet1Names(ctx, t, path.tun.DialContext, net1Zone(ctx, t, world.Phone), address)
		page := "http://" + address.String()
		if err := s5Wait(ctx, func() error {
			openCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
			defer cancel()
			body, err := served.get(openCtx, path.tun.DialContext, page+"/")
			if err == nil && string(body) != served.page {
				err = fmt.Errorf("the page has %d bytes that are not the server's", len(body))
			}
			return err
		}); err != nil {
			t.Fatalf("the phone opens the server's page: %v\n%s", err, server.recentLogs())
		}
		showUserNet(closing, userVariantPhone, "the server's page", served.page, served.page)

		// Also: the phone leaves its network in the middle of a download and joins another.
		if err := served.downloadAcross(ctx, path.tun.DialContext, page+"/download", func() {
			world.Ingress.SetOffline(userVariantPhone, true)
			world.Ingress.SetOffline(userVariantPhone, false)
		}); err != nil {
			t.Fatalf("a download across the phone's change of network: %v\n%s", err, server.recentLogs())
		}
		// With no policy her phone reaches the server's other programs too, which the network says of itself (owner
		// decision 120). What a policy closes is NET-2's.
		otherCtx, cancelOther := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
		defer cancelOther()
		if body, err := served.get(otherCtx, path.tun.DialContext, "http://"+net.JoinHostPort(address.String(), strconv.Itoa(served.webPort))+"/"); err != nil || string(body) != served.page {
			t.Errorf("with no policy the phone opens a port the server did not map: %v, %d bytes", err, len(body))
		}
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the phone's met the fault")
			}
			run.AddFaults(acted)
		}

		// Dana takes the server out of her network on the phone. Nothing else happens there, and its name goes as well as
		// its page (DESIGN.md 12.9).
		zone := net1Zone(ctx, t, world.Phone)
		expectUserNetUnsent(ctx, t, closing, "the server once removed", server, world.Network.NetworkId)
		// the removal saves the configuration again, and the phone lets go of the entries before the save it had
		hearUserNetLog(ctx, t, closing, world.Phone.app.Core().ConfigFollower().Client())
		removeUserHomeDevice(ctx, t, world.Phone.app, server.Binding.SidecarId)
		awaitNet1NameGone(ctx, t, path, networkId, server.Name+"."+zone, address)
		goneCtx, cancelGone := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
		defer cancelGone()
		if body, err := served.get(goneCtx, path.tun.DialContext, page+"/"); err == nil {
			t.Errorf("the phone still opens the removed server's page: %d bytes", len(body))
		}
		path.close()
		closeNet1Pair(ctx, t, world, closing, []string{"delegation by phone", "sidecar_revoke by phone"}, server)
	})
	run.Complete()
}

// NET-1, the desktop app's leg where the store is at home (DESIGN.md 18.6's community row): no server of URnetwork's
// serves the network's log there, so the VPN component of Dana's laptop follows it by the pages its app takes from the
// laptop's own `ur daemon`. A name she gives once the component stands answers there too, long before the app looks again
// by itself (5 minutes), since the daemon tells it that the log moved.
func TestE2eUserNet1Desktop(t *testing.T) {
	run := newUserVariantRun(t, "NET-1", userVariantStore)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Phone, settings.Laptop = true, true
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		laptop, server := world.Laptop, world.AddNative(ctx, t, "server")
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("net1 desktop page"))
		address := exposeNet1(ctx, t, server, served)

		// one call of the laptop's is refused, or its answer lost, while its daemon sets the component up
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: laptop.Name, Method: http.MethodPost})
		app := openHomeDesktop(ctx, t, laptop)
		path := openNet1Path(ctx, t, world)
		// the pairing gives the laptop a new client, which its Binding does not follow
		expectNet1Repaired(t, closing, laptop.Name, laptop.Binding.ClientId)
		s12SdkResult(ctx, t, "pair the laptop's app with its daemon", func(callback sdk.SidecarResultCallback) { app.EnrollWithDevice(path.device, callback) })
		path.awaitEnforcing(ctx, t, sidecar.Id(world.Network.NetworkId))
		disturbed()

		world.NameDevice(ctx, t, server.Binding.SidecarId, server.Name)
		named := time.Now()
		holdNet1Names(ctx, t, path.tun.DialContext, net1Zone(ctx, t, world.Phone), address)
		if took := time.Since(named); 4*time.Minute < took {
			t.Errorf("the new name answered after %s: the app looked by itself and was not told", took)
		}
		if err := s5Wait(ctx, func() error {
			openCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
			defer cancel()
			body, err := served.get(openCtx, path.tun.DialContext, "http://"+address.String()+"/")
			if err == nil && string(body) != served.page {
				err = fmt.Errorf("the page has %d bytes that are not the server's", len(body))
			}
			return err
		}); err != nil {
			t.Fatalf("the laptop's programs open the server's page: %v\n%s\n%s", err, server.recentLogs(), laptop.recentLogs())
		}
		showUserNet(closing, laptop.Name, "the server's page", served.page, served.page)
		path.close()
		closeNet1Pair(ctx, t, world, closing, []string{"delegation by " + laptop.Name}, server, laptop)
	})
	run.Complete()
}

// Accounts for what Dana's phone, her server and the nas that keeps her store still had for the first client of a
// computer whose app paired it again: no contract is made with that client any more, and a session begun with it ends
// after its minute. The nas sends it the most, the log and the store's changes, so it ends up to four sequences, the
// phone one; and each of the three may have begun a session.
func expectNet1Repaired(t testing.TB, closing *caseClose, who string, firstClientId sidecar.Id) {
	t.Helper()
	for _, end := range []struct {
		reason, pattern string
		count           int
	}{
		{"a device still had something to send the first client of the ", `\[s\]` + caseRedisId + `->\[\]\.\.\.` + firstClientId.String() + ` s\([0-9a-f-]+\) exit could not create contract\.$`, 5},
		{"a device waits its minute for the first client of the ", `\[tls\]` + caseRedisId + ` client c=false ` + firstClientId.String() + caseHandshakeUnanswered, 3},
	} {
		if err := closing.Surprises().Expect(end.reason+who, sidecartest.CaseSurpriseError, end.pattern, 0, end.count); err != nil {
			t.Fatal(err)
		}
	}
}

// Ends a case whose server claimed an address and serves two ports, and whose devices then filed statements. Every
// device joined before the server did either, except those whose admission is among statements. The Delegation among them
// is the one an app files for the VPN component that the case gives it, which holds nothing of the network yet (DESIGN
// 18.6). Another, for the component the app came with, is filed as soon as it has enrolled, and the close takes that one
// wherever it stands (owner decision 197).
func closeNet1Pair(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, statements []string, server *userVariantNative, more ...*userVariantNative) {
	t.Helper()
	name := server.Name
	network := &caseNetwork{
		network: world.Network, client: world.Phone.app.Core().ConfigFollower().Client(),
		deviceNames: map[sidecar.Id]string{
			server.Binding.SidecarId: name, world.Phone.app.Core().Identity().SidecarId: "phone",
		},
		reached: true,
	}
	admits := 2
	for _, native := range more {
		network.deviceNames[native.Binding.SidecarId] = native.Name
		admits++
	}
	owner := "desktop"
	if world.Owner != nil {
		network.deviceNames[world.Owner.Sidecar().Identity().SidecarId] = owner
		network.draws = map[string]int64{sidecar.QuotaMeterEvs: 1}
	} else {
		owner, network.community = "nas", true
		network.deviceNames[world.Nas.Binding.SidecarId] = owner
		network.statements = append(network.statements, "indexer_set by nas")
	}
	for _, statement := range statements {
		if statement == "sidecar_admit by "+owner {
			admits--
		}
	}
	for range admits {
		network.statements = append(network.statements, "sidecar_admit by "+owner)
	}
	network.statements = append(network.statements, "bridge_address by "+name, "bridge_map by "+name, "bridge_map by "+name)
	network.statements = append(network.statements, statements...)
	closing.expect(network)
	closing.finish(ctx, t)
}

// Skips where the worker can make no tun, which `ur tun` needs.
func requireNet1Tun(t *testing.T) {
	t.Helper()
	const missing = "a case that runs `ur tun` needs /dev/net/tun and CAP_NET_ADMIN of its worker (container/needs.tsv's tun): "
	device, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		t.Skip(missing + err.Error())
	}
	device.Close()
	if output, err := exec.CommandContext(t.Context(), "ip", "tuntap", "add", "dev", "net1-check", "mode", "tun").CombinedOutput(); err != nil {
		t.Skipf("%sip tuntap: %v %s", missing, err, output)
	}
	if output, err := exec.CommandContext(t.Context(), "ip", "link", "del", "net1-check").CombinedOutput(); err != nil {
		t.Fatalf("ip link del: %v %s", err, output)
	}
}

// NET-1, the laptop's leg under `ur tun`: every program on it opens the server by its address, and the private names
// answer there, beside another VPN that holds the whole range.
func TestE2eUserNet1Tun(t *testing.T) {
	requireNet1Tun(t)
	run := newUserVariantRun(t, "NET-1", userVariantHosted)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Phone, settings.Laptop = true, true
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		laptop, server := world.Laptop, world.AddNative(ctx, t, "server")
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("net1 tun page"))
		world.NameDevice(ctx, t, server.Binding.SidecarId, server.Name)
		address := exposeNet1(ctx, t, server, served)
		awaitUserNetListing(ctx, t, laptop, []string{address.String() + " server"})

		// Also: the laptop has another VPN, whose route is all of 100.64.0.0/10.
		ip := func(arguments ...string) string {
			t.Helper()
			output, err := exec.CommandContext(ctx, "ip", arguments...).CombinedOutput()
			if err != nil {
				t.Fatalf("ip %s: %v %s", strings.Join(arguments, " "), err, output)
			}
			return string(output)
		}
		const other = "other-vpn"
		ip("tuntap", "add", "dev", other, "mode", "tun")
		defer func() {
			if output, err := exec.Command("ip", "link", "del", other).CombinedOutput(); err != nil {
				t.Errorf("ip link del %s: %v %s", other, err, output)
			}
		}()
		ip("addr", "add", "100.127.255.1/10", "dev", other)
		ip("link", "set", other, "up")

		// one call of the laptop's is refused, or its answer lost, while it brings the tunnel up and opens the first page
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: laptop.Name, Method: http.MethodPost})
		words, err := laptop.run(ctx, "tun")
		if err != nil || !strings.Contains(words, "carries network ") {
			t.Fatalf("ur tun: %v %q\n%s", err, words, laptop.recentLogs())
		}
		dial := (&net.Dialer{}).DialContext
		if err := s5Wait(ctx, func() error { return served.open(ctx, address.String(), defaultUserNetSettings().DialTimeout) }); err != nil {
			t.Fatalf("a program on the laptop opens the server's page: %v\n%s", err, laptop.recentLogs())
		}
		disturbed()
		showUserNet(closing, laptop.Name, "the server's page", served.page, served.page)
		holdNet1Names(ctx, t, dial, net1Zone(ctx, t, world.Phone), address)
		word := world.World.T3().Net().Capture().CanaryText("net1 tun login")
		if err := served.awaitLogin(ctx, net.JoinHostPort(address.String(), strconv.Itoa(net1LoginPort)), word); err != nil {
			t.Fatalf("log in to the server: %v\n%s", err, laptop.recentLogs())
		}
		showUserNet(closing, laptop.Name, "ssh server", word, word)
		if route := ip("route", "get", "100.127.255.7"); !strings.Contains(route, other) {
			t.Errorf("the other VPN lost its own range: %q", route)
		}
		if words, err := laptop.run(ctx, "tun", "down"); err != nil || !strings.Contains(words, "down, its routes removed") {
			t.Fatalf("ur tun down: %v %q", err, words)
		}
		if route := ip("route", "get", address.String()); !strings.Contains(route, other) {
			t.Errorf("after ur tun down the block's route is %q, not the other VPN's", route)
		}
		closeNet1Pair(ctx, t, world, closing, nil, server, laptop)
	})
	run.Complete()
}
