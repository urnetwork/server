package proxy

// The proxy client notification of a host that serves alias hosts (model
// ProxyAliasHosts): the aliases' WireGuard clients of the block are delivered
// next to the host's own, the readiness gate waits for them, and the
// reconcile's full set carries them, so the wg server neither misses nor
// removes their peers. Run without Redis or PostgreSQL, in a synctest bubble.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Synthetic hosts: the serving host, by its short and its fully qualified name,
// and its alias.
const (
	testAliasServingShortHost = "proxy-b"
	testAliasDomain           = "local.test"
	testAliasServingHost      = "proxy-b.local.test"
	testAliasHost             = "proxy-a.local.test"
	testAliasBlock            = "g1"
)

type testAliasReads struct {
	stateLock sync.Mutex
	// the host's own clients, by host, from its change rows
	ownClients map[string]map[server.Id]*model.ProxyClient
	// the alias hosts' WireGuard clients, by host
	aliasClients map[string]map[server.Id]*model.ProxyClient
	// the alias hosts' changes, by host, in the order of their change ids: the
	// first is change 1
	aliasChanges map[string][]*model.ProxyClient
	// the change ids at or after which an alias host's changes were read
	aliasChangeReads []int64
	// the alias reads still to fail
	aliasFailures int
	aliasReads    int
}

func newTestAliasReads() *testAliasReads {
	return &testAliasReads{
		ownClients:   map[string]map[server.Id]*model.ProxyClient{},
		aliasClients: map[string]map[server.Id]*model.ProxyClient{},
		aliasChanges: map[string][]*model.ProxyClient{},
	}
}

// A new config of an alias host's client: the client as read now, and a change.
func (self *testAliasReads) changeAliasClient(proxyId server.Id, host string) *model.ProxyClient {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	proxyClient := &model.ProxyClient{
		ProxyId:   proxyId,
		ProxyHost: host,
		Block:     testAliasBlock,
	}
	self.aliasClients[host][proxyId] = proxyClient
	self.aliasChanges[host] = append(self.aliasChanges[host], proxyClient)
	return proxyClient
}

func (self *testAliasReads) add(clients map[string]map[server.Id]*model.ProxyClient, host string) *model.ProxyClient {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	proxyClient := &model.ProxyClient{
		ProxyId:   server.NewId(),
		ProxyHost: host,
		Block:     testAliasBlock,
	}
	if clients[host] == nil {
		clients[host] = map[server.Id]*model.ProxyClient{}
	}
	clients[host][proxyClient.ProxyId] = proxyClient
	return proxyClient
}

// The own clients are change 1 of their host's stream.
func (self *testAliasReads) getProxyClientsSince(
	ctx context.Context,
	proxyHost string,
	block string,
	changeId int64,
) (map[server.Id]*model.ProxyClient, int64, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if changes, ok := self.aliasChanges[proxyHost]; ok && block == testAliasBlock {
		self.aliasChangeReads = append(self.aliasChangeReads, changeId)
		proxyClients := map[server.Id]*model.ProxyClient{}
		for i, proxyClient := range changes {
			if changeId <= int64(i+1) {
				proxyClients[proxyClient.ProxyId] = proxyClient
			}
		}
		return proxyClients, max(changeId, int64(len(changes))), nil
	}
	if block != testAliasBlock || 1 < changeId {
		return map[server.Id]*model.ProxyClient{}, changeId, nil
	}
	return maps.Clone(self.ownClients[proxyHost]), 1, nil
}

func (self *testAliasReads) getProxyTunnelClients(
	ctx context.Context,
	proxyHost string,
	block string,
) (map[server.Id]*model.ProxyClient, int64, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.aliasReads += 1
	if 0 < self.aliasFailures {
		self.aliasFailures -= 1
		return nil, 0, errors.New("synthetic alias read failure")
	}
	if block != testAliasBlock {
		return map[server.Id]*model.ProxyClient{}, 0, nil
	}
	return maps.Clone(self.aliasClients[proxyHost]), int64(len(self.aliasChanges[proxyHost])), nil
}

func (self *testAliasReads) setAliasFailures(aliasFailures int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.aliasFailures = aliasFailures
}

// What the notification delivered, as the wg server's two callbacks see it.
type testAliasDeliveries struct {
	stateLock sync.Mutex
	// the last delivery of each proxy client
	delivered map[server.Id]*model.ProxyClient
	fullSyncs [][]server.Id
}

func (self *testAliasDeliveries) watch(notification *proxyClientNotification) func() {
	self.delivered = map[server.Id]*model.ProxyClient{}
	unsubscribe := notification.AddProxyClientsCallback(func(proxyClients []*model.ProxyClient) error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, proxyClient := range proxyClients {
			self.delivered[proxyClient.ProxyId] = proxyClient
		}
		return nil
	})
	unsubscribeFullSync := notification.AddProxyClientsFullSyncCallback(func(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		proxyIds := []server.Id{}
		for _, proxyClient := range proxyClients {
			proxyIds = append(proxyIds, proxyClient.ProxyId)
		}
		slices.SortFunc(proxyIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		self.fullSyncs = append(self.fullSyncs, proxyIds)
	})
	return func() {
		unsubscribe()
		unsubscribeFullSync()
	}
}

func (self *testAliasDeliveries) wasDelivered(proxyId server.Id) bool {
	return self.lastDelivered(proxyId) != nil
}

func (self *testAliasDeliveries) lastDelivered(proxyId server.Id) *model.ProxyClient {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.delivered[proxyId]
}

func (self *testAliasDeliveries) takeFullSyncs() [][]server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	fullSyncs := self.fullSyncs
	self.fullSyncs = nil
	return fullSyncs
}

func sortedTestProxyIds(proxyClients ...*model.ProxyClient) []server.Id {
	proxyIds := []server.Id{}
	for _, proxyClient := range proxyClients {
		proxyIds = append(proxyIds, proxyClient.ProxyId)
	}
	slices.SortFunc(proxyIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	return proxyIds
}

func testAliasNotificationSubscriptionSource() *server.RedisShardSubscriptionSource {
	return &server.RedisShardSubscriptionSource{
		Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
			return &testProxyChangeSocket{channel: channel, events: make(chan any, 64), closed: make(chan struct{})}, nil
		},
	}
}

func setTestAliasEnv(t *testing.T) {
	t.Setenv("WARP_HOST", testAliasServingShortHost)
	t.Setenv("WARP_BLOCK", testAliasBlock)
	t.Setenv("WARP_DOMAIN", testAliasDomain)
}

// Root cause: a host's WireGuard peers came only from the proxy_client rows
// that name the host, so an alias's WireGuard clients, whose names now resolve
// to this host, were never peers here and their handshakes were refused. The
// aliases' clients of the block must be delivered with the host's own, and
// carried in every reconcile so the wg server keeps their peers.
func TestProxyClientNotificationServesAliasHostWgClients(t *testing.T) {
	setTestAliasEnv(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultProxySettings()
		settings.NotificationTimeout = time.Minute
		settings.ReconcileTimeout = 30 * time.Minute

		reads := newTestAliasReads()
		own := reads.add(reads.ownClients, testAliasServingHost)
		aliasA := reads.add(reads.aliasClients, testAliasHost)
		aliasB := reads.add(reads.aliasClients, testAliasHost)
		// a host that is not an alias of this one is never read
		reads.add(reads.aliasClients, "proxy-c.local.test")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		notification := newProxyClientNotificationWithAliasHosts(
			ctx,
			settings,
			testAliasNotificationSubscriptionSource(),
			reads.getProxyClientsSince,
			[]string{testAliasHost},
			reads.getProxyTunnelClients,
		)
		deliveries := &testAliasDeliveries{}
		unwatch := deliveries.watch(notification)
		defer unwatch()

		// a delivery that raced the callback registration retries on the next poll
		time.Sleep(2 * settings.NotificationTimeout)
		synctest.Wait()
		select {
		case <-notification.InitialSyncDone():
		default:
			t.Fatal("the initial sync did not complete")
		}
		for _, proxyClient := range []*model.ProxyClient{own, aliasA, aliasB} {
			if !deliveries.wasDelivered(proxyClient.ProxyId) {
				t.Fatalf("proxy client %s of %s was not delivered", proxyClient.ProxyId, proxyClient.ProxyHost)
			}
		}

		time.Sleep(settings.ReconcileTimeout)
		synctest.Wait()
		fullSyncs := deliveries.takeFullSyncs()
		if len(fullSyncs) != 1 {
			t.Fatalf("%d full syncs in one reconcile timeout, want 1", len(fullSyncs))
		}
		want := sortedTestProxyIds(own, aliasA, aliasB)
		if !slices.Equal(fullSyncs[0], want) {
			t.Fatalf("the full sync carried %v, want the own and alias clients %v: the wg server removes the peers a full sync leaves out", fullSyncs[0], want)
		}
	})
}

// Root cause: an alias host's clients were read once at the start and then only
// by the reconcile, since an alias takes no new clients. The ones it has can get
// new configs, and a new config had no peer here until the next reconcile. The
// alias's changes must be followed as the host's own are, from the clients read
// at the start, without reading all of the alias's clients again.
func TestProxyClientNotificationFollowsAliasChanges(t *testing.T) {
	setTestAliasEnv(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultProxySettings()
		settings.NotificationTimeout = time.Minute
		settings.ReconcileTimeout = 30 * time.Minute

		reads := newTestAliasReads()
		reads.add(reads.ownClients, testAliasServingHost)
		changed := reads.add(reads.aliasClients, testAliasHost)
		unchanged := reads.add(reads.aliasClients, testAliasHost)
		// a change from before the start is in the clients read at the start
		started := reads.changeAliasClient(changed.ProxyId, testAliasHost)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		notification := newProxyClientNotificationWithAliasHosts(
			ctx,
			settings,
			testAliasNotificationSubscriptionSource(),
			reads.getProxyClientsSince,
			[]string{testAliasHost},
			reads.getProxyTunnelClients,
		)
		deliveries := &testAliasDeliveries{}
		unwatch := deliveries.watch(notification)
		defer unwatch()

		// a delivery that raced the callback registration retries on the next poll
		time.Sleep(2*settings.NotificationTimeout + settings.NotificationTimeout/2)
		synctest.Wait()
		if deliveries.lastDelivered(changed.ProxyId) != started {
			t.Fatal("the alias's client was not delivered as it was at the start")
		}

		// two new configs, one after the other
		for range 2 {
			latest := reads.changeAliasClient(changed.ProxyId, testAliasHost)
			time.Sleep(settings.NotificationTimeout)
			synctest.Wait()
			if deliveries.lastDelivered(changed.ProxyId) != latest {
				t.Fatal("the new config of the alias's client was not delivered by the next poll")
			}
		}
		if !deliveries.wasDelivered(unchanged.ProxyId) {
			t.Fatal("the alias's other client was not delivered")
		}
		if fullSyncs := deliveries.takeFullSyncs(); len(fullSyncs) != 0 {
			t.Fatalf("%d full syncs before the reconcile timeout", len(fullSyncs))
		}

		reads.stateLock.Lock()
		defer reads.stateLock.Unlock()
		// the first read, and the retry of a delivery that raced the callback
		if 2 < reads.aliasReads {
			t.Fatalf("all of the alias's clients were read %d times", reads.aliasReads)
		}
		if len(reads.aliasChangeReads) == 0 || reads.aliasChangeReads[0] != 2 {
			t.Fatalf("the changes were read from %v, want from 2, after the clients read at the start", reads.aliasChangeReads)
		}
	})
}

// The readiness gate holds until the aliases' clients are delivered, as for
// the host's own, so a restarted block takes no traffic before their peers
// exist. A reconcile round whose alias read fails is skipped, since a full set
// without the aliases' clients would remove their peers.
func TestProxyClientNotificationAliasReadFailures(t *testing.T) {
	setTestAliasEnv(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultProxySettings()
		settings.NotificationTimeout = time.Minute
		settings.ReconcileTimeout = 30 * time.Minute

		reads := newTestAliasReads()
		own := reads.add(reads.ownClients, testAliasServingHost)
		alias := reads.add(reads.aliasClients, testAliasHost)
		reads.setAliasFailures(3)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		notification := newProxyClientNotificationWithAliasHosts(
			ctx,
			settings,
			testAliasNotificationSubscriptionSource(),
			reads.getProxyClientsSince,
			[]string{testAliasHost},
			reads.getProxyTunnelClients,
		)
		deliveries := &testAliasDeliveries{}
		unwatch := deliveries.watch(notification)
		defer unwatch()

		// the own clients are delivered, the alias reads still fail
		time.Sleep(2*settings.NotificationTimeout + settings.NotificationTimeout/2)
		synctest.Wait()
		if !deliveries.wasDelivered(own.ProxyId) {
			t.Fatal("the own client was not delivered")
		}
		select {
		case <-notification.InitialSyncDone():
			t.Fatal("the initial sync completed before the alias's clients were delivered")
		default:
		}

		// the fourth read succeeds
		time.Sleep(2 * settings.NotificationTimeout)
		synctest.Wait()
		select {
		case <-notification.InitialSyncDone():
		default:
			t.Fatal("the initial sync did not complete after the alias read succeeded")
		}
		if !deliveries.wasDelivered(alias.ProxyId) {
			t.Fatal("the alias's client was not delivered")
		}

		// the first reconcile round's alias read fails: no full sync
		reads.setAliasFailures(1)
		time.Sleep(settings.ReconcileTimeout - 4*settings.NotificationTimeout + settings.NotificationTimeout/2)
		synctest.Wait()
		if fullSyncs := deliveries.takeFullSyncs(); len(fullSyncs) != 0 {
			t.Fatalf("a reconcile round whose alias read failed delivered %v", fullSyncs)
		}

		// the next round carries both
		time.Sleep(settings.ReconcileTimeout)
		synctest.Wait()
		fullSyncs := deliveries.takeFullSyncs()
		if len(fullSyncs) != 1 {
			t.Fatalf("%d full syncs in the next reconcile timeout, want 1", len(fullSyncs))
		}
		if want := sortedTestProxyIds(own, alias); !slices.Equal(fullSyncs[0], want) {
			t.Fatalf("the full sync carried %v, want %v", fullSyncs[0], want)
		}
	})
}

// With no aliases the notification reads nothing more than before.
func TestProxyClientNotificationWithoutAliasHosts(t *testing.T) {
	setTestAliasEnv(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultProxySettings()
		settings.NotificationTimeout = time.Minute
		settings.ReconcileTimeout = 30 * time.Minute

		reads := newTestAliasReads()
		own := reads.add(reads.ownClients, testAliasServingHost)
		reads.add(reads.aliasClients, testAliasHost)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		notification := newProxyClientNotification(
			ctx,
			settings,
			testAliasNotificationSubscriptionSource(),
			reads.getProxyClientsSince,
		)
		deliveries := &testAliasDeliveries{}
		unwatch := deliveries.watch(notification)
		defer unwatch()

		time.Sleep(settings.ReconcileTimeout + time.Minute)
		synctest.Wait()
		select {
		case <-notification.InitialSyncDone():
		default:
			t.Fatal("the initial sync did not complete")
		}
		fullSyncs := deliveries.takeFullSyncs()
		if len(fullSyncs) != 1 || !slices.Equal(fullSyncs[0], sortedTestProxyIds(own)) {
			t.Fatalf("the full syncs carried %v, want only the own client", fullSyncs)
		}
		reads.stateLock.Lock()
		aliasReads := reads.aliasReads
		reads.stateLock.Unlock()
		if aliasReads != 0 {
			t.Fatalf("%d alias reads without aliases", aliasReads)
		}
	})
}

func TestServedAliasHosts(t *testing.T) {
	ownHosts := []string{testAliasServingShortHost, testAliasServingHost}
	served := servedAliasHosts(
		[]string{testAliasHost, testAliasServingHost, "", testAliasHost, "proxy-c.local.test"},
		ownHosts,
	)
	if !slices.Equal(served, []string{testAliasHost, "proxy-c.local.test"}) {
		t.Fatalf("served %v", served)
	}
	if served := servedAliasHosts(nil, ownHosts); len(served) != 0 {
		t.Fatalf("served %v without aliases", served)
	}
}

// The host's aliases from the vault's proxy_sizing.yml, by its short name and
// its domain.
func TestLoadHostProxyAliasHosts(t *testing.T) {
	setTestAliasEnv(t)
	pop := server.Vault.PushSimpleResource(model.ProxySizingResourceName, []byte(
		"go_memory_limit:\n  "+testAliasServingHost+": 24576MiB\n"+
			"alias_hosts:\n  "+testAliasServingHost+":\n    - "+testAliasHost+"\n  proxy-c.local.test:\n    - proxy-d.local.test\n",
	))
	defer pop()
	if aliasHosts := loadHostProxyAliasHosts(); !slices.Equal(aliasHosts, []string{testAliasHost}) {
		t.Fatalf("alias hosts %v", aliasHosts)
	}
	t.Setenv("WARP_HOST", "proxy-e")
	if aliasHosts := loadHostProxyAliasHosts(); len(aliasHosts) != 0 {
		t.Fatalf("alias hosts %v for a host without an entry", aliasHosts)
	}
}
