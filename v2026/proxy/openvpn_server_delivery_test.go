package proxy

// Ordering of the bridge's database reads, change subscriptions and listener
// announcements, with a synthetic change stream and local sockets.

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A host delivery carries the same transport that the API issued.
func TestOpenVpnServerPreservesProfileTransport(t *testing.T) {
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	row := model.ProxyClient{ProxyId: server.NewId()}
	readTime := server.NowUtc()
	for _, transport := range []string{proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
		profile := openVpnTestProfileKey(server.NewId(), nil)
		profile.Transport = transport
		read := s.readProfiles(model.Testing_NewProxyClientWithOpenVpnProfiles(row, readTime, profile), readTime)
		if len(read.clients) != 1 || read.clients[0].Transport != transport {
			t.Fatalf("issued %q, delivery = %v", transport, read.clients)
		}
	}
}

// A slower delivery cannot publish its profiles after a newer read completed.
func TestOpenVpnServerPublishesTheLatestRead(t *testing.T) {
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	row := model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()}
	readTime := server.NowUtc()
	first := model.Testing_NewProxyClientWithOpenVpnProfiles(row, readTime, openVpnTestProfileKey(server.NewId(), nil))
	next := model.Testing_NewProxyClientWithOpenVpnProfiles(row, readTime.Add(time.Second))
	preparing, resume := make(chan struct{}), make(chan struct{})
	factory := s.tunFactory
	s.tunFactory = func(proxyId server.Id) func() (proxy.WgTun, error) {
		close(preparing)
		<-resume
		return factory(proxyId)
	}
	done := make(chan error, 1)
	go func() { done <- s.AddProxyClients(first) }()
	<-preparing
	err := s.AddProxyClients(next)
	close(resume)
	if oldErr := <-done; oldErr != nil || err != nil {
		t.Fatalf("delivery errors %v, %v", oldErr, err)
	}
	if n := s.openVpnProxy.ClientCount(); n != 0 {
		t.Fatalf("the delayed read published %d profiles after the newer empty read", n)
	}
}

// A full read that retired a missing proxy also supersedes late reads for it.
func TestOpenVpnServerRetiresMissingProxyReads(t *testing.T) {
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	oldTime := server.NowUtc().Add(-time.Hour)
	syncStart := server.NowUtc().Add(time.Second)
	row := model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()}
	other := model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()}
	old := model.Testing_NewProxyClientWithOpenVpnProfiles(row, oldTime, openVpnTestProfileKey(server.NewId(), nil))
	current := model.Testing_NewProxyClientWithOpenVpnProfiles(other, syncStart, openVpnTestProfileKey(server.NewId(), nil))
	_ = s.AddProxyClients(old)
	s.SyncProxyClients([]*model.ProxyClient{current}, syncStart)
	if n := s.openVpnProxy.ClientCount(); n != 1 {
		t.Fatalf("full sync retained a missing proxy: profiles=%d", n)
	}
	_ = s.AddProxyClients(old)
	if n := s.openVpnProxy.ClientCount(); n != 1 {
		t.Fatalf("profiles after a delayed delivery for a missing proxy = %d, want 1", n)
	}
}

// A removal can precede the first delivery for that client.
func TestOpenVpnServerOrdersRemovalBeforeFirstDelivery(t *testing.T) {
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	readTime := server.NowUtc().Add(-time.Hour)
	row := model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()}
	old := model.Testing_NewProxyClientWithOpenVpnProfiles(row, readTime, openVpnTestProfileKey(server.NewId(), nil))
	s.endRemovedClient(row.ClientId)
	_ = s.AddProxyClients(old)
	if n := s.openVpnProxy.ClientCount(); n != 0 {
		t.Fatalf("first delivery after removal published %d profiles", n)
	}
}

// A full read can explicitly empty one proxy while an alias read carries
// only WireGuard information about another.
func TestOpenVpnServerReconcilesLoadedEmptyProfiles(t *testing.T) {
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	readTime := server.NowUtc().Add(-time.Hour)
	empty := model.ProxyClient{ProxyId: server.NewId()}
	unloaded := model.ProxyClient{ProxyId: server.NewId()}
	_ = s.AddProxyClients(
		model.Testing_NewProxyClientWithOpenVpnProfiles(empty, readTime, openVpnTestProfileKey(server.NewId(), nil)),
		model.Testing_NewProxyClientWithOpenVpnProfiles(unloaded, readTime, openVpnTestProfileKey(server.NewId(), nil)),
	)
	syncStart := readTime.Add(time.Minute)
	s.SyncProxyClients([]*model.ProxyClient{
		model.Testing_NewProxyClientWithOpenVpnProfiles(empty, syncStart),
		model.Testing_NewProxyClientWithWgPeers(unloaded, syncStart),
	}, syncStart)
	if n := s.openVpnProxy.ClientCount(); n != 1 {
		t.Fatalf("profiles after the loaded empty read = %d, want 1", n)
	}
	if len(s.views[empty.ProxyId].profileIds) != 0 || len(s.views[unloaded.ProxyId].profileIds) != 1 {
		t.Fatal("the full sync did not preserve the unloaded proxy")
	}
}

// Even when the watch could finish its first poll during registration, both
// ingresses receive that poll before the readiness gate opens.
func TestOpenVpnInitialSyncIncludesEveryIngress(t *testing.T) {
	t.Setenv("WARP_HOST", "proxy.example")
	t.Setenv("WARP_BLOCK", "g1")
	t.Setenv("WARP_DOMAIN", "example")
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		settings := DefaultProxySettings()
		settings.ReconcileTimeout = 0
		row := model.ProxyClient{ProxyId: server.NewId()}
		snapshot := model.Testing_NewProxyClientWithOpenVpnProfiles(row, time.Now(), openVpnTestProfileKey(server.NewId(), nil))
		reads, deliveries := 0, 0
		notif := newProxyClientNotification(ctx, settings, newTestProxyChangeReadSubscriptionSource(),
			func(ctx context.Context, host string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error) {
				reads++
				return map[server.Id]*model.ProxyClient{row.ProxyId: snapshot}, 1, nil
			},
			func(n *proxyClientNotification) func() {
				return n.AddProxyClientsCallback(func([]*model.ProxyClient) error {
					deliveries++
					return nil
				})
			},
			func(n *proxyClientNotification) func() {
				synctest.Wait()
				return s.WatchProxyClients(n)
			},
		)
		synctest.Wait()
		select {
		case <-notif.InitialSyncDone():
		default:
			t.Fatal("initial sync is still pending")
		}
		if reads != 1 || deliveries != 1 || s.openVpnProxy.ClientCount() != 1 {
			t.Fatalf("at readiness: reads=%d, first ingress deliveries=%d, OpenVPN profiles=%d", reads, deliveries, s.openVpnProxy.ClientCount())
		}
	})
}

// A failed reconciliation keeps the last profile. A later, successful empty
// snapshot removes it even when the individual removal notice was missed.
func TestOpenVpnSuccessfulEmptyReconcileRemovesLastProfile(t *testing.T) {
	t.Setenv("WARP_HOST", "proxy.example")
	t.Setenv("WARP_BLOCK", "g1")
	t.Setenv("WARP_DOMAIN", "example")
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		settings := DefaultProxySettings()
		settings.NotificationTimeout = time.Hour
		settings.ReconcileTimeout = time.Minute
		row := model.ProxyClient{ProxyId: server.NewId()}
		snapshot := model.Testing_NewProxyClientWithOpenVpnProfiles(row, time.Now(), openVpnTestProfileKey(server.NewId(), nil))
		var reads atomic.Int32
		notif := newProxyClientNotification(ctx, settings, newTestProxyChangeReadSubscriptionSource(),
			func(ctx context.Context, host string, block string, changeId int64) (map[server.Id]*model.ProxyClient, int64, error) {
				switch reads.Add(1) {
				case 1:
					return map[server.Id]*model.ProxyClient{row.ProxyId: snapshot}, 1, nil
				case 2:
					return nil, 0, errors.New("test snapshot unavailable")
				default:
					return map[server.Id]*model.ProxyClient{}, 1, nil
				}
			}, s.WatchProxyClients)
		<-notif.InitialSyncDone()
		if n := s.openVpnProxy.ClientCount(); n != 1 {
			t.Fatalf("initial profiles = %d, want 1", n)
		}
		time.Sleep(settings.ReconcileTimeout)
		synctest.Wait()
		if reads.Load() != 2 || s.openVpnProxy.ClientCount() != 1 {
			t.Fatalf("after read failure: reads=%d, profiles=%d", reads.Load(), s.openVpnProxy.ClientCount())
		}
		time.Sleep(settings.ReconcileTimeout)
		synctest.Wait()
		if reads.Load() != 3 || s.openVpnProxy.ClientCount() != 0 {
			t.Fatalf("after complete empty read: reads=%d, profiles=%d", reads.Load(), s.openVpnProxy.ClientCount())
		}
	})
}

// A partial bind cannot announce the block. The TCP port stays occupied
// while the bridge attempts to acquire both transports.
func TestOpenVpnBindFailureDoesNotAnnounce(t *testing.T) {
	t.Setenv("WARP_HOST", "proxy.example")
	t.Setenv("WARP_BLOCK", "g1")
	t.Setenv("WARP_DOMAIN", "example")
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	udp, listener, port := listenOpenVpnApiTestPort(t)
	defer listener.Close()
	if err := udp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.openVpnProxy.ListenAndServe("127.0.0.1", "", port); err == nil {
		t.Fatal("bound an occupied port")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.announceCapability(ctx, func(context.Context, string, string, []string, time.Duration) {
		cancel()
		t.Error("announced the block after its bind failed")
	})
}

// Losing a serving socket stops renewal even while the process still accepts
// work. Cancellation reaches an announcement already in progress.
func TestOpenVpnListenerLossEndsAnnouncement(t *testing.T) {
	t.Setenv("WARP_HOST", "proxy.example")
	t.Setenv("WARP_BLOCK", "g1")
	t.Setenv("WARP_DOMAIN", "example")
	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	udp, tcp, _ := listenOpenVpnApiTestPort(t)
	done := make(chan error, 1)
	go func() { done <- s.openVpnProxy.Serve([]*net.UDPConn{udp}, []net.Listener{tcp}) }()
	announcing, announced := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(announced)
		s.announceCapability(t.Context(), func(ctx context.Context, host string, block string, fingerprints []string, ttl time.Duration) {
			close(announcing)
			<-ctx.Done()
		})
	}()
	<-announcing
	if err := tcp.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-announced:
	case <-time.After(5 * time.Second):
		t.Fatal("losing the listener left its announcement running")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Root cause: the block announced its own names alone, so an alias host's proxies
// got no OpenVPN profiles once the alias's own process had ended, although this
// block serves them.
func TestOpenVpnAnnouncesAliasHosts(t *testing.T) {
	setTestAliasEnv(t)
	previousAliasHosts := hostProxyAliasHosts
	hostProxyAliasHosts = func() []string { return []string{testAliasHost, testAliasServingHost} }
	defer func() { hostProxyAliasHosts = previousAliasHosts }()

	s := newOpenVpnTestServer(t, newOpenVpnTestPki(t))
	udp, tcp, _ := listenOpenVpnApiTestPort(t)
	done := make(chan error, 1)
	go func() { done <- s.openVpnProxy.Serve([]*net.UDPConn{udp}, []net.Listener{tcp}) }()

	want := []string{testAliasServingShortHost, testAliasServingHost, testAliasHost}
	announced := []string{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s.announceCapability(ctx, func(ctx context.Context, host string, block string, fingerprints []string, ttl time.Duration) {
		if block != testAliasBlock {
			t.Errorf("announced block %s", block)
		}
		announced = append(announced, host)
		if len(announced) == len(want) {
			cancel()
		}
	})
	if !slices.Equal(announced, want) {
		t.Errorf("announced %v, want %v", announced, want)
	}
	if err := tcp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
