package proxy

// The host's half of WireGuard's shared secrets
// (model/network_client_proxy_wg_peer_model.go): each live peer is added with
// its secret, a peer whose secret cannot be read is left out, the peers of ended
// configs go without closing their proxy's device, and no log line holds a
// secret.

import (
	"context"
	"flag"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
	wgproxy "github.com/urnetwork/proxy/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Everything the process writes to stderr while f runs, at the most verbose log
// level.
func captureTestStderr(t testing.TB, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	set := func(name string, value string) func() {
		previous := flag.Lookup(name).Value.String()
		if err := flag.Lookup(name).Value.Set(value); err != nil {
			t.Fatal(err)
		}
		return func() { _ = flag.Lookup(name).Value.Set(previous) }
	}
	defer set("logtostderr", "true")()
	defer set("v", "10")()
	previous := os.Stderr
	os.Stderr = file
	func() {
		defer func() { os.Stderr = previous }()
		f()
		glog.Flush()
	}()
	contents, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

// The capture sees log lines at every level, so an empty search means something.
func TestCaptureTestStderrSeesLogs(t *testing.T) {
	captured := captureTestStderr(t, func() {
		glog.Infof("[test]info-line\n")
		glog.V(2).Infof("[test]verbose-line\n")
		glog.Errorf("[test]error-line\n")
	})
	for _, line := range []string{"info-line", "verbose-line", "error-line"} {
		if !strings.Contains(captured, line) {
			t.Fatalf("the capture lacks %q:\n%s", line, captured)
		}
	}
}

// One proxy as reads of it at successive times, with peers the caller names.
type testSecretProxy struct {
	proxyClient model.ProxyClient
	readTime    time.Time
}

func newTestSecretProxy(t testing.TB, jsonAddr string) *testSecretProxy {
	t.Helper()
	proxyClient := newTestProxyClient(t, netip.MustParseAddr(jsonAddr))
	return &testSecretProxy{
		proxyClient: *proxyClient,
		readTime:    server.NowUtc(),
	}
}

// A read of the proxy a moment after the one before it.
func (self *testSecretProxy) read(peers ...*model.ProxyWgPeer) *model.ProxyClient {
	self.readTime = self.readTime.Add(time.Millisecond)
	return model.Testing_NewProxyClientWithWgPeers(self.proxyClient, self.readTime, peers...)
}

func newTestWgPeer(t testing.TB, addr string, preshared bool) *model.ProxyWgPeer {
	t.Helper()
	_, publicKey, err := wgproxy.WgGenKeyPairStrings()
	if err != nil {
		t.Fatal(err)
	}
	peer := &model.ProxyWgPeer{
		ClientPublicKey: publicKey,
		ClientIpv4:      netip.MustParseAddr(addr),
		ProxyPublicKey:  model.LoadServerProxyConfig().Wg.PublicKey,
		Preshared:       preshared,
	}
	if preshared {
		secret, err := wgproxy.WgGenPresharedKeyString()
		if err != nil {
			t.Fatal(err)
		}
		peer.PresharedKey = model.WgSecret(secret)
	}
	return peer
}

// Gives a copy of the peer an end.
func endingTestWgPeer(peer *model.ProxyWgPeer, expireTime time.Time) *model.ProxyWgPeer {
	ending := *peer
	ending.ExpireTime = &expireTime
	return &ending
}

// The addresses the wg server has registered, in order.
func registeredTestWgAddrs(wg *wgServer) []string {
	addrs := []string{}
	for addr := range wg.wgProxy.Clients() {
		addrs = append(addrs, addr.String())
	}
	slices.Sort(addrs)
	return addrs
}

func requireTestWgAddrs(t testing.TB, what string, wg *wgServer, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	slices.Sort(want)
	if got := registeredTestWgAddrs(wg); !slices.Equal(got, want) {
		t.Fatalf("%s: registered %v, want %v", what, got, want)
	}
}

// Every live peer is added with its secret, also the one of a replaced config
// and that of a proxy without a secret; one whose secret cannot be read is left
// out and counted, never added without it. No log line, at any level, holds a
// secret.
func TestWgServerAddsEachPeerWithItsSecret(t *testing.T) {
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

		withSecret := newTestSecretProxy(t, "10.20.0.1")
		current := newTestWgPeer(t, "10.20.0.2", true)
		previous := endingTestWgPeer(newTestWgPeer(t, "10.20.0.1", false), server.NowUtc().Add(time.Hour))
		ended := endingTestWgPeer(newTestWgPeer(t, "10.20.0.9", true), server.NowUtc().Add(-time.Hour))
		old := newTestSecretProxy(t, "10.20.0.3")
		unreadable := newTestSecretProxy(t, "10.20.0.4")
		unreadablePeer := newTestWgPeer(t, "10.20.0.5", true)
		unreadablePeer.PresharedKey = ""
		malformed := newTestSecretProxy(t, "10.20.0.6")
		malformedPeer := newTestWgPeer(t, "10.20.0.7", true)
		malformedPeer.PresharedKey = "synthetic-not-a-key"
		notRead := old.proxyClient
		notRead.ProxyId = server.NewId()
		notRead.AuthToken = model.SignProxyId(notRead.ProxyId)
		unread := &notRead

		leftOut := func(reason string) float64 {
			return testutil.ToFloat64(wgClientsLeftOutCounter.WithLabelValues(reason))
		}
		unreadableBefore := leftOut(wgLeftOutSecretUnreadable)
		noConfigBefore := leftOut(wgLeftOutNoConfig)
		proxyClients := []*model.ProxyClient{
			withSecret.read(current, previous, ended),
			old.read(),
			unreadable.read(unreadablePeer),
			malformed.read(malformedPeer),
			// in memory and never read: nothing is known of its peers
			model.Testing_NewProxyClientWithWgPeers(*unread, time.Time{}),
		}
		var counts *wgClientCounts
		var clients map[netip.Addr]*wgproxy.WgClient
		captured := captureTestStderr(t, func() {
			clients, counts = wg.validWgClients(proxyClients)
			if err := wg.AddProxyClients(proxyClients...); err != nil {
				t.Errorf("add: %s", err)
			}
			if err := wg.SyncProxyClients(proxyClients, server.NowUtc()); err != nil {
				// the malformed secret is refused by the device's own check
				glog.Infof("[test]sync: %s\n", err)
			}
		})

		if len(clients) != 4 || counts.secretUnreadable != 1 || counts.noWgConfig != 1 {
			t.Fatalf("%d clients, counts %+v", len(clients), counts)
		}
		if client := clients[current.ClientIpv4]; client == nil || client.PublicKey != current.ClientPublicKey || client.PresharedKey != current.PresharedKey.Reveal() {
			t.Fatal("the current peer lacks its key or secret")
		}
		if client := clients[previous.ClientIpv4]; client == nil || client.PublicKey != previous.ClientPublicKey || client.PresharedKey != "" {
			t.Fatal("the replaced peer without a secret changed")
		}
		if client := clients[netip.MustParseAddr("10.20.0.3")]; client == nil || client.PublicKey != old.proxyClient.WgConfig.ClientPublicKey || client.PresharedKey != "" {
			t.Fatal("the peer of a proxy without rows changed")
		}
		requireTestWgAddrs(t, "added", wg, "10.20.0.1", "10.20.0.2", "10.20.0.3")
		connect.AssertEqual(t, wg.wgProxy.PresharedClientCount(), 1)
		connect.AssertEqual(t, testutil.ToFloat64(wgClientsBySecretGauge.WithLabelValues(wgSecretLabelYes)), float64(1))
		connect.AssertEqual(t, testutil.ToFloat64(wgClientsBySecretGauge.WithLabelValues(wgSecretLabelNo)), float64(2))
		// once by the delivery, once by the full sync
		connect.AssertEqual(t, leftOut(wgLeftOutSecretUnreadable)-unreadableBefore, float64(2))
		connect.AssertEqual(t, leftOut(wgLeftOutNoConfig)-noConfigBefore, float64(2))

		if !strings.Contains(captured, "[wg]") {
			t.Fatal("the capture saw none of the host's log lines")
		}
		// no secret, and (no logs, full stop: owner 2026-12-01) no peer's key or address
		for name, hidden := range map[string]string{
			"a secret":           current.PresharedKey.Reveal(),
			"a malformed secret": malformedPeer.PresharedKey.Reveal(),
			"an ended secret":    ended.PresharedKey.Reveal(),
			"a peer's key":       current.ClientPublicKey,
		} {
			if strings.Contains(captured, hidden) {
				t.Errorf("a log line holds %s", name)
			}
		}
	})
}

// The peers of ended configs go as soon as a delivery says so, and at a full
// sync when they ran out; the proxy's other peer and other proxies stay. An
// older read that arrives late brings none of them back, and another proxy that
// took an address keeps it.
func TestWgServerDropsThePeersOfEndedConfigs(t *testing.T) {
	testWgServerDropsThePeersOfEndedConfigs(t, false)
}

// A scripted read can be newer than the fixture's raw removal timestamp even
// when the actual WireGuard device applied its peer before that timestamp.
func TestWgServerDropsEndedPeerViewsAfterScriptedReads(t *testing.T) {
	testWgServerDropsThePeersOfEndedConfigs(t, true)
}

// Exercises the real WireGuard sync, optionally controlling the final
// snapshot cutoff and the last proxy read independently.
func testWgServerDropsThePeersOfEndedConfigs(t *testing.T, forceReadAhead bool) {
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

		proxyA := newTestSecretProxy(t, "10.21.0.1")
		if forceReadAhead {
			// Only scripted reads use this clock. Peer expiry and device
			// application retain their actual wall clocks.
			proxyA.readTime = time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)
		}
		other := newTestSecretProxy(t, "10.21.0.100")
		connect.AssertEqual(t, wg.AddProxyClients(proxyA.read(), other.read()), nil)
		requireTestWgAddrs(t, "first delivery", wg, "10.21.0.1", "10.21.0.100")

		// a new config: the old one works on
		oldPeer := endingTestWgPeer(newTestWgPeer(t, "10.21.0.1", false), server.NowUtc().Add(time.Hour))
		oldPeer.ClientPublicKey = proxyA.proxyClient.WgConfig.ClientPublicKey
		first := newTestWgPeer(t, "10.21.0.2", true)
		withOld := proxyA.read(first, oldPeer)
		connect.AssertEqual(t, wg.AddProxyClients(withOld), nil)
		requireTestWgAddrs(t, "new config", wg, "10.21.0.1", "10.21.0.2", "10.21.0.100")

		// the next one ends it
		second := newTestWgPeer(t, "10.21.0.3", true)
		connect.AssertEqual(t, wg.AddProxyClients(proxyA.read(second, endingTestWgPeer(first, server.NowUtc().Add(time.Hour)))), nil)
		requireTestWgAddrs(t, "second new config", wg, "10.21.0.2", "10.21.0.3", "10.21.0.100")

		// a late delivery of the read before it: the ended peer does not return
		connect.AssertEqual(t, wg.AddProxyClients(withOld), nil)
		requireTestWgAddrs(t, "late older read", wg, "10.21.0.2", "10.21.0.3", "10.21.0.100")

		// the address goes to another proxy, and a late read takes nothing from
		// it
		taker := newTestSecretProxy(t, "10.21.0.1")
		connect.AssertEqual(t, wg.AddProxyClients(taker.read()), nil)
		connect.AssertEqual(t, wg.AddProxyClients(proxyA.read(second, endingTestWgPeer(first, server.NowUtc().Add(time.Hour)))), nil)
		requireTestWgAddrs(t, "taken address", wg, "10.21.0.1", "10.21.0.2", "10.21.0.3", "10.21.0.100")

		// the replaced config runs out: the full sync drops its peer, and no
		// other
		syncStartTime := server.NowUtc()
		connect.AssertEqual(t, wg.SyncProxyClients([]*model.ProxyClient{
			proxyA.read(second, endingTestWgPeer(first, server.NowUtc().Add(-time.Second))),
			other.read(),
			taker.read(),
		}, syncStartTime), nil)
		requireTestWgAddrs(t, "run out", wg, "10.21.0.1", "10.21.0.3", "10.21.0.100")

		// a removed proxy goes with the sync, and its view with it
		remainingProxyClients := []*model.ProxyClient{other.read(), taker.read()}
		syncStartTime = server.NowUtc()
		if forceReadAhead {
			syncStartTime = proxyA.readTime.Add(-time.Microsecond)
			view, hasView := wg.wgProxyViews[proxyA.proxyClient.ProxyId]
			appliedAt, hasPeer := wg.wgProxy.Clients()[second.ClientIpv4]
			if !hasPeer || !appliedAt.Before(syncStartTime) ||
				!hasView || !view.readTime.Equal(proxyA.readTime) ||
				view.readTime.Sub(syncStartTime) != time.Microsecond {
				t.Fatal("the removal snapshot must follow the real peer application and precede the stored view by one microsecond")
			}
			t.Log("WireGuard removal cutoff witnessed: applied_before_snapshot=true view_ahead_us=1")
		}
		// The snapshot follows both the last scripted read and actual peer additions.
		if syncStartTime.Before(proxyA.readTime) {
			syncStartTime = proxyA.readTime
		}
		syncStartTime = syncStartTime.Add(time.Microsecond)
		connect.AssertEqual(t, wg.SyncProxyClients(remainingProxyClients, syncStartTime), nil)
		requireTestWgAddrs(t, "removed", wg, "10.21.0.1", "10.21.0.100")
		if forceReadAhead {
			if count := wg.wgProxy.PeerCount(); count != 2 {
				t.Fatalf("device has %d peers after removal, want 2", count)
			}
			t.Log("WireGuard removal device census witnessed: peers=2 omitted_peer_absent=true")
		}
		if len(wg.wgProxyViews) != 2 {
			t.Fatalf("%d proxy views, want 2", len(wg.wgProxyViews))
		}
		if forceReadAhead {
			_, hasRemoved := wg.wgProxyViews[proxyA.proxyClient.ProxyId]
			_, hasOther := wg.wgProxyViews[other.proxyClient.ProxyId]
			_, hasTaker := wg.wgProxyViews[taker.proxyClient.ProxyId]
			if hasRemoved || !hasOther || !hasTaker {
				t.Fatal("the removal snapshot changed the wrong proxy views")
			}
			t.Log("WireGuard removal view census witnessed: views=2 omitted_view_absent=true")
		}
	})
}

// The session sampler tells the peers with a secret from those without, in
// session and stuck before their first handshake.
func TestWgSessionMetricsBySecret(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	metrics := newWgSessionMetrics(registry)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	window := 3 * time.Minute
	status := func(addr string, lastHandshake time.Time, preshared bool) (netip.Addr, *wgproxy.WgPeerStatus) {
		clientIpv4 := netip.MustParseAddr(addr)
		return clientIpv4, &wgproxy.WgPeerStatus{ClientIpv4: clientIpv4, LastHandshake: lastHandshake, Preshared: preshared}
	}
	statuses := map[netip.Addr]*wgproxy.WgPeerStatus{}
	add := func(addr string, lastHandshake time.Time, preshared bool) {
		clientIpv4, peerStatus := status(addr, lastHandshake, preshared)
		statuses[clientIpv4] = peerStatus
	}
	add("10.22.0.1", now.Add(-time.Minute), true)
	add("10.22.0.2", now.Add(-time.Minute), false)
	add("10.22.0.3", now.Add(-2*time.Minute), false)
	// a wrong or missing secret: the peer is here and never finished
	add("10.22.0.4", time.Time{}, true)
	add("10.22.0.5", time.Time{}, true)
	// out of session
	add("10.22.0.6", now.Add(-time.Hour), true)
	statuses[netip.MustParseAddr("10.22.0.7")] = nil
	metrics.sample(statuses, now, window)
	for _, c := range []struct {
		gauge  *prometheus.GaugeVec
		secret string
		want   float64
	}{
		{gauge: metrics.activeBySecret, secret: wgSecretLabelYes, want: 1},
		{gauge: metrics.activeBySecret, secret: wgSecretLabelNo, want: 2},
		{gauge: metrics.unconfirmedBySecret, secret: wgSecretLabelYes, want: 2},
		{gauge: metrics.unconfirmedBySecret, secret: wgSecretLabelNo, want: 0},
	} {
		if got := testutil.ToFloat64(c.gauge.WithLabelValues(c.secret)); got != c.want {
			t.Errorf("secret=%s: %f, want %f", c.secret, got, c.want)
		}
	}
	// and back to zero
	metrics.sample(nil, now, window)
	if got := testutil.ToFloat64(metrics.unconfirmedBySecret.WithLabelValues(wgSecretLabelYes)); got != 0 {
		t.Errorf("an empty table leaves %f unconfirmed peers", got)
	}
}

// The word of the block names the process's own hosts, again and again until
// the context ends.
func TestWgServerAnnouncesSecretCapability(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		wg := &wgServer{ctx: ctx}
		done := make(chan struct{})
		go func() {
			defer close(done)
			wg.AnnounceSecretCapability(ctx)
		}()
		host, block := proxyOwnHosts()[0], server.RequireBlock()
		waitFor(t, 15*time.Second, "the block's word", func() bool {
			return model.Testing_ProxyWgSecretCapable(context.Background(), host, block)
		})
		if model.Testing_ProxyWgSecretCapable(context.Background(), host, block+"x") {
			t.Fatal("the word covers another block")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("the announcements outlived their context")
		}
	})
}

// Root cause: a process gave the word for its own hosts alone, so the clients of
// an alias host, which connect here, got no new configs once the alias's own
// process had ended. The word must be given for the aliases of the block too.
func TestWgServerAnnouncesSecretCapabilityForAliasHosts(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		setProxyTestEnv()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wg := &wgServer{ctx: ctx}
		wg.setAliasHosts([]string{testAliasHost, "proxy-c.local.test"})
		go wg.AnnounceSecretCapability(ctx)
		block := server.RequireBlock()
		for _, host := range append(proxyOwnHosts(), testAliasHost, "proxy-c.local.test") {
			waitFor(t, 15*time.Second, "the block's word for "+host, func() bool {
				return model.Testing_ProxyWgSecretCapable(context.Background(), host, block)
			})
		}
		if model.Testing_ProxyWgSecretCapable(context.Background(), "proxy-d.local.test", block) {
			t.Fatal("the word covers a host that is no alias")
		}
	})
}
