package proxy

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The api's OpenVPN profiles on the bridge, end to end: proxies created with
// OpenVPN through the model, each .ovpn file exactly as the api hands it out,
// the profiles read from the database as a proxy host reads them, and a real
// openvpn client (2.6 or later, on this host) connecting with the file over
// the transport the profile chose. The device is a stand-in: the tunnel's
// traffic through a ProxyDevice is TestOpenVpnTrafficGoesThroughTheDeviceNat.

const (
	openVpnApiTestHost  = "127.0.0.1"
	openVpnApiTestBlock = "g1"
)

// A stand-in for a proxy's device that records the addresses attached to it.
type openVpnApiTestTun struct {
	lock     sync.Mutex
	attached netip.Addr
	receive  chan []byte
	opens    atomic.Int64
}

func (self *openVpnApiTestTun) Active() bool         { return true }
func (self *openVpnApiTestTun) UpdateActivity() bool { return true }
func (self *openVpnApiTestTun) Cancel()              {}
func (self *openVpnApiTestTun) Send(packet []byte) bool {
	return true
}

func (self *openVpnApiTestTun) SetReceive(receive chan []byte) {
	self.SetReceiveForAddress(netip.Addr{}, receive)
}

func (self *openVpnApiTestTun) SetReceiveForAddress(addr netip.Addr, receive chan []byte) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if receive == nil {
		addr = netip.Addr{}
	}
	self.attached = addr
	self.receive = receive
}

func (self *openVpnApiTestTun) attachedAddr() (netip.Addr, bool) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.attached, self.receive != nil
}

type openVpnApiTestEnv struct {
	ctx         context.Context
	s           *openVpnServer
	port        int
	userSession *session.ClientSession

	tunLock sync.Mutex
	tuns    map[server.Id]*openVpnApiTestTun
}

// The vault's OpenVPN files from a new trust, one proxy host block that serves
// OpenVPN on a loopback port for udp and tcp, the bridge serving there on the
// vault's openvpn.yml, and a network with UR Pro.
func newOpenVpnApiTestEnv(t testing.TB, ctx context.Context) *openVpnApiTestEnv {
	t.Helper()
	now := time.Now()
	caCert, caKey, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tlsCryptV2Key, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	openVpnYml, issuerYml, err := model.OpenVpnVaultFiles(caCert, caKey, serverCert, serverKey, tlsCryptV2Key.Pem())
	if err != nil {
		t.Fatal(err)
	}
	popConfig := server.Vault.PushSimpleResource("openvpn.yml", openVpnYml)
	popIssuer := server.Vault.PushSimpleResource("openvpn_issuer.yml", issuerYml)
	t.Cleanup(func() {
		popIssuer()
		popConfig()
	})

	udpConn, tcpListener, port := listenOpenVpnApiTestPort(t)

	loadServerProxyConfig := model.LoadServerProxyConfig
	proxyConfig := loadServerProxyConfig()
	proxyConfig.Hosts = map[string]map[string]map[string]int{
		openVpnApiTestHost: {
			openVpnApiTestBlock: {
				"socks":                   18080,
				"http":                    18081,
				"https":                   18082,
				"api":                     18083,
				"wg":                      18084,
				model.ProxyOpenVpnService: port,
			},
		},
	}
	model.LoadServerProxyConfig = func() model.ServerProxyConfig { return proxyConfig }
	t.Cleanup(func() {
		model.LoadServerProxyConfig = loadServerProxyConfig
	})
	model.Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)

	config, err := model.LoadOpenVpnVaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	serverCtx, serverCancel := context.WithCancel(ctx)
	t.Cleanup(serverCancel)
	s, err := newOpenVpnServer(serverCtx, nil, DefaultProxySettings(), config, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := &openVpnApiTestEnv{
		ctx:  ctx,
		s:    s,
		port: port,
		tuns: map[server.Id]*openVpnApiTestTun{},
	}
	s.tunFactory = env.tunFactory
	go func() {
		_ = s.openVpnProxy.Serve([]*net.UDPConn{udpConn}, []net.Listener{tcpListener})
	}()
	t.Cleanup(func() {
		_ = s.openVpnProxy.CloseAndWait()
	})

	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "openvpnapi", userId)
	env.userSession = session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    userId,
	})
	now = server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, 0, now.Add(-time.Hour), now.Add(24*time.Hour)))
	})
	if !model.UpdateProNetwork(ctx, networkId) {
		t.Fatal("the network has no UR Pro after its Pro marker")
	}
	return env
}

// Has the plans enforced, with OpenVPN in UR Pro alone, until the test ends. The
// server's sessions read them at every key, so a test calls it before
// newOpenVpnApiTestEnv: what was there comes back once its sessions have ended.
func enforceOpenVpnApiTestPlan(t testing.TB) {
	plan := model.Pro()
	free, pro := plan.Free.OpenVpnProxy, plan.Pro.OpenVpnProxy
	t.Cleanup(func() {
		plan.Free.OpenVpnProxy, plan.Pro.OpenVpnProxy = free, pro
	})
	plan.Free.OpenVpnProxy, plan.Pro.OpenVpnProxy = false, true
	t.Cleanup(model.Testing_SetEnforceFeatures(true))
}

// Ends the network's UR Pro, as at the end of its paid time.
func (self *openVpnApiTestEnv) endPro(t testing.TB) {
	t.Helper()
	networkId := self.userSession.ByJwt.NetworkId
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1 AND pro = true`,
			networkId,
			server.NowUtc().Add(-time.Second),
		))
	})
	if model.UpdateProNetwork(self.ctx, networkId) {
		t.Fatal("the network still has UR Pro after its end")
	}
}

// A loopback port open for both udp and tcp, as the bridge serves one number.
func listenOpenVpnApiTestPort(t testing.TB) (*net.UDPConn, net.Listener, int) {
	t.Helper()
	for range 50 {
		tcpListener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := tcpListener.Addr().(*net.TCPAddr).Port
		udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			tcpListener.Close()
			continue
		}
		return udpConn, tcpListener, port
	}
	t.Fatal("no loopback port free for both udp and tcp")
	return nil, nil, 0
}

func (self *openVpnApiTestEnv) tun(proxyId server.Id) *openVpnApiTestTun {
	self.tunLock.Lock()
	defer self.tunLock.Unlock()
	tun, ok := self.tuns[proxyId]
	if !ok {
		tun = &openVpnApiTestTun{}
		self.tuns[proxyId] = tun
	}
	return tun
}

func (self *openVpnApiTestEnv) tunFactory(proxyId server.Id) func() (proxy.WgTun, error) {
	return func() (proxy.WgTun, error) {
		tun := self.tun(proxyId)
		tun.opens.Add(1)
		return tun, nil
	}
}

// Creates a proxy with OpenVPN, as POST /network/auth-client does.
func (self *openVpnApiTestEnv) createProxy(t testing.TB, transport string) *model.ProxyConfigResult {
	t.Helper()
	result, err := model.AuthNetworkClient(
		&model.AuthNetworkClientArgs{
			Description: "proxy",
			DeviceSpec:  "ur.io proxy openvpn",
			ProxyConfig: &model.ProxyConfig{
				EnableOpenVpn:    true,
				OpenVpnTransport: transport,
				InitialDeviceState: &model.ExtendedProxyDeviceState{
					ProxyDeviceState: model.ProxyDeviceState{
						Location: &sdk.ConnectLocation{
							ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
						},
					},
				},
			},
		},
		self.userSession,
	)
	if err != nil {
		t.Fatalf("create: %s", err)
	}
	if result.Error != nil || result.ProxyConfigResult == nil || result.ProxyConfigResult.OpenVpnProfile == nil {
		t.Fatalf("create: %+v", result.Error)
	}
	return result.ProxyConfigResult
}

// Delivers the block's proxy clients to the bridge, as the host's watch reads
// them.
func (self *openVpnApiTestEnv) deliver(t testing.TB) {
	t.Helper()
	proxyClients, _, err := model.GetProxyClientsSince(self.ctx, openVpnApiTestHost, openVpnApiTestBlock, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.s.AddProxyClients(slices.Collect(maps.Values(proxyClients))...); err != nil {
		t.Fatal(err)
	}
}

// Waits for the proxy's tunnel to attach to its device, at the address the
// client was given.
func (self *openVpnApiTestEnv) requireAttached(t testing.TB, proxyId server.Id, client *openVpnApiTestClient) {
	t.Helper()
	tun := self.tun(proxyId)
	waitOpenVpnApiTestCondition(t, 10*time.Second, "the tunnel's attach", func() bool {
		_, ok := tun.attachedAddr()
		return ok
	})
	addr, _ := tun.attachedAddr()
	if !strings.Contains(client.output(), "ifconfig "+addr.String()+" 255.255.255.252") {
		t.Fatalf("the client was not given the attached address %s:\n%s", addr, client.output())
	}
}

func TestOpenVpnServerServesTheApiProfiles(t *testing.T) {
	binary := openVpnApiTestBinary(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		enforceOpenVpnApiTestPlan(t)
		defer model.Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		e := newOpenVpnApiTestEnv(t, ctx)

		// the downloaded profile connects over the transport it chose, and a
		// revocation ends its live session
		for _, transport := range []string{proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
			created := e.createProxy(t, transport)
			profile := created.OpenVpnProfile
			wantProto := map[string]string{
				proxy.OpenVpnTransportUdp: "proto udp\n",
				proxy.OpenVpnTransportTcp: "proto tcp-client\n",
			}[transport]
			for _, want := range []string{fmt.Sprintf("remote %s %d\n", openVpnApiTestHost, e.port), wantProto} {
				if !strings.Contains(profile.Ovpn, want) {
					t.Fatalf("%s: the profile lacks %q:\n%s", transport, want, profile.Ovpn)
				}
			}
			e.deliver(t)
			established := e.s.openVpnProxy.Stats().Established
			client := runOpenVpnApiTestClient(t, binary, profile.Ovpn)
			client.waitFor(t, "Initialization Sequence Completed", 30*time.Second)
			e.requireAttached(t, created.ProxyId, client)
			for _, want := range []string{"TLSv1.3", "AES-256-GCM"} {
				if !strings.Contains(client.output(), want) {
					t.Fatalf("%s: the client did not log %q:\n%s", transport, want, client.output())
				}
			}
			if e.s.openVpnProxy.Stats().Established != established+1 {
				t.Fatalf("%s: stats = %+v", transport, e.s.openVpnProxy.Stats())
			}

			revoked, err := model.RevokeProxyOpenVpnProfiles(&model.ProxyOpenVpnRevokeArgs{ClientId: created.ClientId}, e.userSession)
			if err != nil || revoked.Error != nil || !slices.Equal(revoked.RevokedProfileIds, []server.Id{profile.ProfileId}) {
				t.Fatalf("%s: revoke: %v %+v", transport, err, revoked)
			}
			e.deliver(t)
			client.waitFor(t, "AUTH_FAILED,this profile was revoked", 10*time.Second)
			if !client.waitExit(10 * time.Second) {
				t.Fatalf("%s: the revoked client did not stop:\n%s", transport, client.output())
			}
		}

		// a new profile can change the transport; the first profile's
		// session is replaced by the new one's, since a proxy holds one
		// tunnel; a removal of the proxy ends the live session
		created := e.createProxy(t, proxy.OpenVpnTransportUdp)
		e.deliver(t)
		udpClient := runOpenVpnApiTestClient(t, binary, created.OpenVpnProfile.Ovpn)
		udpClient.waitFor(t, "Initialization Sequence Completed", 30*time.Second)
		made, err := model.CreateProxyOpenVpnProfile(
			&model.ProxyOpenVpnProfileArgs{ClientId: created.ClientId, Transport: proxy.OpenVpnTransportTcp},
			e.userSession,
			model.DefaultProxyOpenVpnSettings(),
		)
		if err != nil || made.Error != nil || made.OpenVpnProfile == nil {
			t.Fatalf("new profile: %v %+v", err, made)
		}
		if made.OpenVpnProfile.Transport != proxy.OpenVpnTransportTcp || !strings.Contains(made.OpenVpnProfile.Ovpn, "proto tcp-client\n") {
			t.Fatalf("new profile = %+v", made.OpenVpnProfile)
		}
		if made.PreviousExpireTime == nil {
			t.Fatalf("the previous profile does not expire")
		}
		e.deliver(t)
		tcpClient := runOpenVpnApiTestClient(t, binary, made.OpenVpnProfile.Ovpn)
		tcpClient.waitFor(t, "Initialization Sequence Completed", 30*time.Second)
		udpClient.waitFor(t, "Halt command was pushed by server", 10*time.Second)
		if !udpClient.waitExit(10 * time.Second) {
			t.Fatalf("the replaced client did not stop:\n%s", udpClient.output())
		}
		e.requireAttached(t, created.ProxyId, tcpClient)
		waitOpenVpnApiTestCondition(t, 10*time.Second, "the replaced session to close", func() bool {
			return e.s.openVpnProxy.SessionCount() == 1
		})

		removed, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: created.ClientId}, e.userSession)
		if err != nil || removed.Error != nil {
			t.Fatalf("remove: %v %+v", err, removed)
		}
		// what the client's removal notice does on the proxy host
		// (clientRemovedSubscriber, TestClientRemovedNoticeEndsOpenVpnSessions)
		if ended := e.s.endRemovedClient(created.ClientId); ended != 1 {
			t.Fatalf("the removal ended %d sessions", ended)
		}
		tcpClient.waitFor(t, "AUTH_FAILED,this proxy was removed", 10*time.Second)
		if !tcpClient.waitExit(10 * time.Second) {
			t.Fatalf("the removed proxy's client did not stop:\n%s", tcpClient.output())
		}

		// UR Pro: a network whose Pro ends is refused at the next key of a live
		// session and at a new connection
		created = e.createProxy(t, proxy.OpenVpnTransportUdp)
		e.deliver(t)
		liveClient := runOpenVpnApiTestClient(t, binary, created.OpenVpnProfile.Ovpn, "--reneg-sec", "3")
		liveClient.waitFor(t, "Initialization Sequence Completed", 30*time.Second)
		e.endPro(t)
		liveClient.waitFor(t, "AUTH_FAILED,OpenVPN is a UR Pro feature", 20*time.Second)
		if !liveClient.waitExit(10 * time.Second) {
			t.Fatalf("the client without UR Pro did not stop:\n%s", liveClient.output())
		}
		newClient := runOpenVpnApiTestClient(t, binary, created.OpenVpnProfile.Ovpn)
		newClient.waitFor(t, "AUTH_FAILED,OpenVPN is a UR Pro feature", 30*time.Second)
		if strings.Contains(newClient.output(), "Initialization Sequence Completed") {
			t.Fatalf("a client without UR Pro completed:\n%s", newClient.output())
		}
		if refusals := e.s.openVpnProxy.Stats().Refusals["authorize"]; refusals < 2 {
			t.Fatalf("authorize refusals = %d", refusals)
		}
	})
}

func waitOpenVpnApiTestCondition(t testing.TB, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The openvpn client: OPENVPN_BINARY, or one on the path or where Homebrew
// and the distributions put it. The test skips without one.
func openVpnApiTestBinary(t testing.TB) string {
	t.Helper()
	if path := os.Getenv("OPENVPN_BINARY"); path != "" {
		return path
	}
	if path, err := exec.LookPath("openvpn"); err == nil {
		return path
	}
	for _, path := range []string{"/opt/homebrew/sbin/openvpn", "/usr/local/sbin/openvpn", "/usr/sbin/openvpn"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	t.Skip("no openvpn client binary; set OPENVPN_BINARY")
	return ""
}

// A running openvpn client and its log.
type openVpnApiTestClient struct {
	cmd     *exec.Cmd
	logLock sync.Mutex
	log     bytes.Buffer
	exited  chan struct{}
}

func (self *openVpnApiTestClient) Write(b []byte) (int, error) {
	self.logLock.Lock()
	defer self.logLock.Unlock()
	return self.log.Write(b)
}

func (self *openVpnApiTestClient) output() string {
	self.logLock.Lock()
	defer self.logLock.Unlock()
	return self.log.String()
}

func (self *openVpnApiTestClient) waitFor(t testing.TB, text string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(self.output(), text) {
			return
		}
		select {
		case <-self.exited:
			if strings.Contains(self.output(), text) {
				return
			}
			t.Fatalf("openvpn exited before %q:\n%s", text, self.output())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("openvpn did not show %q in %s:\n%s", text, timeout, self.output())
}

func (self *openVpnApiTestClient) waitExit(timeout time.Duration) bool {
	select {
	case <-self.exited:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (self *openVpnApiTestClient) stop() {
	if self.cmd.Process != nil {
		_ = self.cmd.Process.Signal(os.Interrupt)
	}
	if !self.waitExit(5 * time.Second) {
		_ = self.cmd.Process.Kill()
		<-self.exited
	}
}

// Runs the client on the profile file as downloaded, with no tun device and
// no change to the host's routes or dns: the profile's settings, the
// handshake, the push and the data channel's keepalives are all real.
func runOpenVpnApiTestClient(t testing.TB, binary string, ovpn string, extraArgs ...string) *openVpnApiTestClient {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(dir, "client.ovpn")
	if err := os.WriteFile(config, []byte(ovpn), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"--config", config,
		"--dev", "null",
		"--ifconfig-noexec",
		"--route-noexec",
		"--pull-filter", "ignore", "dns ",
		"--pull-filter", "ignore", "dhcp-option",
		"--pull-filter", "ignore", "block-outside-dns",
		"--connect-retry-max", "1",
		"--verb", "3",
	}
	args = append(args, extraArgs...)
	client := &openVpnApiTestClient{exited: make(chan struct{})}
	client.cmd = exec.Command(binary, args...)
	client.cmd.Stdout = client
	client.cmd.Stderr = client
	client.cmd.Dir = dir
	if err := client.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = client.cmd.Wait()
		close(client.exited)
	}()
	t.Cleanup(client.stop)
	return client
}
