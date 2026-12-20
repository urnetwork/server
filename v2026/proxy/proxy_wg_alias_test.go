package proxy

// The wg server of a host that serves alias hosts (model.ProxyAliasHosts). Its
// peers are keyed by tunnel address, and an address assigned by an alias host
// can be one the host also assigned to its own client. The host's own client
// keeps the address: an alias client is applied only where the address is free
// or already its own, and a full sync carries the alias clients so their peers
// are kept, never removed as stale.

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A wg server with device peers created at registration (not on demand), so
// the device reports the client key each address holds.
func newTestAliasWgServer(t testing.TB, ctx context.Context, aliasHosts []string) *wgServer {
	serverConfig := model.LoadServerProxyConfig()
	wgProxySettings := proxy.DefaultWgProxySettings()
	wgProxySettings.PrivateKey = serverConfig.Wg.PrivateKey
	wgProxySettings.Log = connect.NewNoopLogger()
	wgProxySettings.PeersOnDemand = false
	wgProxy := proxy.NewWgProxy(ctx, wgProxySettings)
	t.Cleanup(func() {
		_ = wgProxy.Close()
	})
	wg := &wgServer{
		ctx:      ctx,
		settings: DefaultProxySettings(),
		wgProxy:  wgProxy,
	}
	wg.setAliasHosts(aliasHosts)
	return wg
}

func newTestAliasWgProxyClient(t testing.TB, proxyHost string, clientIpv4 netip.Addr) *model.ProxyClient {
	proxyClient := newTestProxyClient(t, clientIpv4)
	proxyClient.ProxyHost = proxyHost
	proxyClient.Block = testAliasBlock
	return proxyClient
}

// The client key the device's peer at each address holds.
func testAliasWgPeerKeys(t testing.TB, wg *wgServer) map[netip.Addr]string {
	statuses, err := wg.wgProxy.PeerStatuses()
	if err != nil {
		t.Fatalf("peer statuses: %v", err)
	}
	keys := map[netip.Addr]string{}
	for addr, status := range statuses {
		keys[addr] = status.PublicKey
	}
	return keys
}

func assertTestAliasWgPeer(t testing.TB, wg *wgServer, addr netip.Addr, want *model.ProxyClient) {
	t.Helper()
	key, ok := testAliasWgPeerKeys(t, wg)[addr]
	if !ok {
		t.Fatalf("no peer at %s, want the client of %s (%s)", addr, want.ProxyHost, want.ProxyId)
	}
	if key != want.WgConfig.ClientPublicKey {
		t.Fatalf("the peer at %s holds another client's key, want the client of %s (%s)", addr, want.ProxyHost, want.ProxyId)
	}
}

// Root cause: the peer table is keyed by tunnel address and a later client
// at an address replaces the earlier one. Without an owner rule, a delivery of
// an alias host's clients evicted the serving host's own client whose address
// the alias had also assigned, cutting off a customer of the serving host.
func TestWgServerAliasHostTunnelAddresses(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		wg := newTestAliasWgServer(t, ctx, []string{testAliasHost})
		addr1 := netip.MustParseAddr("10.10.1.1")
		addr2 := netip.MustParseAddr("10.10.1.2")
		addr3 := netip.MustParseAddr("10.10.1.3")

		own1 := newTestAliasWgProxyClient(t, testAliasServingHost, addr1)
		alias1 := newTestAliasWgProxyClient(t, testAliasHost, addr1)
		alias2 := newTestAliasWgProxyClient(t, testAliasHost, addr2)

		connect.AssertEqual(t, wg.AddProxyClients(own1), nil)
		assertTestAliasWgPeer(t, wg, addr1, own1)

		// the alias's clients arrive; one shares the own client's address
		connect.AssertEqual(t, wg.AddProxyClients(alias1, alias2), nil)
		assertTestAliasWgPeer(t, wg, addr1, own1)
		assertTestAliasWgPeer(t, wg, addr2, alias2)
		connect.AssertEqual(t, wg.wgProxy.ClientCount(), 2)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(1))
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasCollisionsGauge), float64(1))

		// the reconcile's full set holds all three: the same outcome, and the
		// alias's peer is not removed
		connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{own1, alias1, alias2}, server.NowUtc()), nil)
		assertTestAliasWgPeer(t, wg, addr1, own1)
		assertTestAliasWgPeer(t, wg, addr2, alias2)
		connect.AssertEqual(t, wg.wgProxy.ClientCount(), 2)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(1))
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasCollisionsGauge), float64(1))

		// an own client placed at an address an alias client holds takes it
		own2 := newTestAliasWgProxyClient(t, testAliasServingHost, addr2)
		connect.AssertEqual(t, wg.AddProxyClients(own2), nil)
		assertTestAliasWgPeer(t, wg, addr2, own2)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(0))

		connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{alias2, own1, alias1, own2}, server.NowUtc()), nil)
		assertTestAliasWgPeer(t, wg, addr1, own1)
		assertTestAliasWgPeer(t, wg, addr2, own2)
		connect.AssertEqual(t, wg.wgProxy.ClientCount(), 2)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(0))
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasCollisionsGauge), float64(2))

		// an alias client at a free address is served, and a later full set
		// without it removes its peer
		alias3 := newTestAliasWgProxyClient(t, testAliasHost, addr3)
		connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{own1, own2, alias3}, server.NowUtc()), nil)
		assertTestAliasWgPeer(t, wg, addr3, alias3)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(1))
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasCollisionsGauge), float64(0))
		connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{own1, own2}, server.NowUtc()), nil)
		connect.AssertEqual(t, wg.wgProxy.ClientCount(), 2)
		if _, ok := wg.wgProxy.Clients()[addr3]; ok {
			t.Fatal("the removed alias client's peer was kept")
		}
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(0))
	})
}

// The order of arrival does not decide an address: an alias client applied
// first gives way to the own client, and in one batch the own client wins
// whatever the order.
func TestWgServerAliasHostOwnClientWinsInAnyOrder(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		wg := newTestAliasWgServer(t, ctx, []string{testAliasHost})
		for i := range 8 {
			addr := netip.MustParseAddr(fmt.Sprintf("10.10.2.%d", i+1))
			own := newTestAliasWgProxyClient(t, testAliasServingHost, addr)
			alias := newTestAliasWgProxyClient(t, testAliasHost, addr)
			connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{alias, own}, server.NowUtc()), nil)
			assertTestAliasWgPeer(t, wg, addr, own)
		}

		addr := netip.MustParseAddr("10.10.2.100")
		alias := newTestAliasWgProxyClient(t, testAliasHost, addr)
		connect.AssertEqual(t, wg.AddProxyClients(alias), nil)
		assertTestAliasWgPeer(t, wg, addr, alias)
		own := newTestAliasWgProxyClient(t, testAliasServingHost, addr)
		connect.AssertEqual(t, wg.AddProxyClients(own), nil)
		assertTestAliasWgPeer(t, wg, addr, own)
		connect.AssertEqual(t, testutil.ToFloat64(wgAliasPeersGauge), float64(0))
	})
}

// Without aliases every client is the host's own: a later client at an
// address replaces the earlier one, as before.
func TestWgServerWithoutAliasHosts(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		wg := newTestAliasWgServer(t, ctx, nil)
		addr := netip.MustParseAddr("10.10.3.1")
		first := newTestAliasWgProxyClient(t, testAliasServingHost, addr)
		second := newTestAliasWgProxyClient(t, testAliasHost, addr)
		connect.AssertEqual(t, wg.AddProxyClients(first), nil)
		connect.AssertEqual(t, wg.AddProxyClients(second), nil)
		assertTestAliasWgPeer(t, wg, addr, second)
	})
}

// The premise of serving an alias's names: a proxy host admits any signed
// proxy id, whatever host its proxy_client row names. Only WireGuard needs the
// alias hosts.
func TestProxyAdmitsProxyBoundToAnotherHost(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		networkId := server.NewId()
		clientId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("aliasadmit-%s", networkId), server.NewId())
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "aliasadmit", "aliasadmit")
		proxyDeviceConfig := &model.ProxyDeviceConfig{
			ProxyDeviceConnection: model.ProxyDeviceConnection{
				ClientId: clientId,
			},
			ProxyDeviceMode: model.ProxyDeviceModeDevice,
		}
		connect.AssertEqual(t, model.CreateProxyDeviceConfig(ctx, proxyDeviceConfig), nil)
		proxyClient, err := model.CreateProxyClient(
			ctx,
			proxyDeviceConfig.ProxyId,
			clientId,
			proxyDeviceConfig.InstanceId,
			model.CreateProxyClientOptions{},
		)
		connect.AssertEqual(t, err, nil)

		// this process runs on another host than the one the row names
		servingHost := "proxy-serving"
		if proxyClient.ProxyHost == servingHost {
			t.Fatal("the fixture's proxy host must differ from the serving host")
		}
		os.Setenv("WARP_HOST", servingHost)
		defer os.Unsetenv("WARP_HOST")

		proxyDeviceManager := NewProxyDeviceManagerWithDefaults(ctx)
		defer func() {
			_ = proxyDeviceManager.CloseAndWait(context.Background())
		}()
		caller := netip.MustParseAddr("192.0.2.7")
		connect.AssertEqual(t, proxyDeviceManager.checkCallerWithContext(ctx, proxyClient.ProxyId, caller), nil)
		connect.AssertEqual(t, proxyDeviceManager.checkCallerWithContext(ctx, server.NewId(), caller), errProxyDeviceNotFound)
	})
}
