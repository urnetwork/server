// Pins the client index of the device manager and the closing of a removed
// client's devices (CLIENTCLOSE.md section 5).
package proxy

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
)

// A manager whose devices have no DeviceLocal or Tun. Each device's Run
// returns when the device is canceled, and its Close is observable.
type clientRemovedTestFixture struct {
	t       testing.TB
	manager *ProxyDeviceManager

	stateLock      sync.Mutex
	proxyClientIds map[server.Id]server.Id
	closed         map[*ProxyDevice]chan struct{}
}

func newClientRemovedTestFixture(t testing.TB, ctx context.Context, clientRemovedSettings *ClientRemovedSettings) *clientRemovedTestFixture {
	t.Helper()
	manager := NewProxyDeviceManager(ctx, &ProxyDeviceManagerSettings{
		CheckProxyDeviceIdleTimeout: time.Minute,
		NetworkSpace:                &sdk.NetworkSpace{},
		ClientRemoved:               clientRemovedSettings,
	})
	fixture := &clientRemovedTestFixture{
		t:              t,
		manager:        manager,
		proxyClientIds: map[server.Id]server.Id{},
		closed:         map[*ProxyDevice]chan struct{}{},
	}
	manager.proxyDeviceBuilder = fixture.build
	return fixture
}

func (self *clientRemovedTestFixture) close() {
	closeProxyDeviceManager(self.t, self.manager)
}

// Makes the proxy's device a device of the client.
func (self *clientRemovedTestFixture) setClient(proxyId server.Id, clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.proxyClientIds[proxyId] = clientId
}

func (self *clientRemovedTestFixture) newDevice(clientId server.Id) *ProxyDevice {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	deviceCtx, deviceCancel := context.WithCancel(self.manager.ctx)
	closed := make(chan struct{})
	pd := &ProxyDevice{
		ctx:         deviceCtx,
		cancel:      deviceCancel,
		clientId:    clientId,
		deviceState: newProxyDeviceReadinessTestSource(true),
		settings:    DefaultProxyDeviceSettings(),
		runForTest: func() {
			<-deviceCtx.Done()
		},
		closeDeviceLocalForTest: func() {
			close(closed)
		},
	}
	pd.UpdateActivity()
	self.closed[pd] = closed
	return pd
}

func (self *clientRemovedTestFixture) clientOf(proxyId server.Id) (server.Id, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clientId, ok := self.proxyClientIds[proxyId]
	return clientId, ok
}

// The manager's device builder.
func (self *clientRemovedTestFixture) build(proxyId server.Id) (*ProxyDevice, error) {
	clientId, ok := self.clientOf(proxyId)
	if !ok {
		return nil, fmt.Errorf("proxy %s has no client", proxyId)
	}
	return self.newDevice(clientId), nil
}

// Opens the proxy's device, a device of the client.
func (self *clientRemovedTestFixture) open(proxyId server.Id, clientId server.Id) *ProxyDevice {
	self.t.Helper()
	self.setClient(proxyId, clientId)
	pd, err := self.manager.OpenProxyDevice(proxyId)
	if err != nil {
		self.t.Fatal(err)
	}
	return pd
}

// Installs a device of the client as an open does, without its workers.
func (self *clientRemovedTestFixture) install(proxyId server.Id, clientId server.Id) *ProxyDevice {
	pd := self.newDevice(clientId)
	pdState := &proxyDeviceState{}
	self.manager.stateLock.Lock()
	defer self.manager.stateLock.Unlock()
	self.manager.proxyDevices[proxyId] = pdState
	pdState.StateLock.Lock()
	defer pdState.StateLock.Unlock()
	pdState.ProxyDevice = pd
	self.manager.addClientDevice(proxyId, pd)
	return pd
}

// Closed when the device's Close runs.
func (self *clientRemovedTestFixture) closedNotify(pd *ProxyDevice) chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.closed[pd]
}

// Waits for the device's Close, which its worker runs after uninstalling it.
func (self *clientRemovedTestFixture) waitClosed(pds ...*ProxyDevice) {
	self.t.Helper()
	timeout := time.After(10 * time.Second)
	for _, pd := range pds {
		select {
		case <-self.closedNotify(pd):
		case <-timeout:
			self.t.Fatalf("device %p of client %s did not close", pd, pd.clientId)
		}
	}
}

// Waits for the device to be canceled. A device installed without its
// workers is never closed.
func (self *clientRemovedTestFixture) waitCanceled(pds ...*ProxyDevice) {
	self.t.Helper()
	timeout := time.After(10 * time.Second)
	for _, pd := range pds {
		select {
		case <-pd.Done():
		case <-timeout:
			self.t.Fatalf("device %p of client %s was not canceled", pd, pd.clientId)
		}
	}
}

func (self *clientRemovedTestFixture) requireLive(pds ...*ProxyDevice) {
	self.t.Helper()
	for _, pd := range pds {
		if !pd.Active() {
			self.t.Fatalf("device %p of client %s was closed", pd, pd.clientId)
		}
	}
}

type clientDeviceIndex = map[server.Id]map[server.Id]*ProxyDevice

func equalClientDevices(a clientDeviceIndex, b clientDeviceIndex) bool {
	return maps.EqualFunc(a, b, func(aDevices map[server.Id]*ProxyDevice, bDevices map[server.Id]*ProxyDevice) bool {
		return maps.Equal(aDevices, bDevices)
	})
}

func formatClientDevices(devices clientDeviceIndex) string {
	parts := []string{}
	for clientId, proxyDevices := range devices {
		for proxyId, pd := range proxyDevices {
			parts = append(parts, fmt.Sprintf("%s/%s=%p", clientId, proxyId, pd))
		}
	}
	slices.Sort(parts)
	return "{" + strings.Join(parts, " ") + "}"
}

// The manager's client index.
func (self *clientRemovedTestFixture) indexed() clientDeviceIndex {
	self.manager.clientLock.Lock()
	defer self.manager.clientLock.Unlock()
	indexed := clientDeviceIndex{}
	for clientId, proxyDevices := range self.manager.clientDevices {
		indexed[clientId] = maps.Clone(proxyDevices)
	}
	return indexed
}

// The index that the installed devices imply.
func (self *clientRemovedTestFixture) installed() clientDeviceIndex {
	self.manager.stateLock.RLock()
	defer self.manager.stateLock.RUnlock()
	installed := clientDeviceIndex{}
	for proxyId, pdState := range self.manager.proxyDevices {
		pd := func() *ProxyDevice {
			pdState.StateLock.Lock()
			defer pdState.StateLock.Unlock()
			return pdState.ProxyDevice
		}()
		if pd == nil {
			continue
		}
		if _, ok := installed[pd.clientId]; !ok {
			installed[pd.clientId] = map[server.Id]*ProxyDevice{}
		}
		installed[pd.clientId][proxyId] = pd
	}
	return installed
}

// Requires both the index and the installed devices to be `want`.
func (self *clientRemovedTestFixture) requireIndex(want clientDeviceIndex) {
	self.t.Helper()
	if indexed := self.indexed(); !equalClientDevices(indexed, want) {
		self.t.Fatalf("client index = %s, want %s", formatClientDevices(indexed), formatClientDevices(want))
	}
	if installed := self.installed(); !equalClientDevices(installed, want) {
		self.t.Fatalf("installed devices = %s, want %s", formatClientDevices(installed), formatClientDevices(want))
	}
}

// Flag reads that a test answers.
type clientRemovedTestFlags struct {
	stateLock sync.Mutex
	removed   map[server.Id]bool
}

func newClientRemovedTestFlags() *clientRemovedTestFlags {
	return &clientRemovedTestFlags{
		removed: map[server.Id]bool{},
	}
}

func (self *clientRemovedTestFlags) setRemoved(clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.removed[clientId] = true
}

func (self *clientRemovedTestFlags) isClientRemoved(_ context.Context, clientId server.Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.removed[clientId]
}

// The client index follows every install and uninstall: an open adds the
// device, a replacement swaps the proxy id's device in place, and an idle
// close and the manager's close remove them.
func TestProxyDeviceManagerClientIndexFollowsDevices(t *testing.T) {
	fixture := newClientRemovedTestFixture(t, t.Context(), nil)
	defer fixture.close()
	clientA, clientB := server.NewId(), server.NewId()
	proxyA1, proxyA2, proxyB1 := server.NewId(), server.NewId(), server.NewId()

	a1 := fixture.open(proxyA1, clientA)
	a2 := fixture.open(proxyA2, clientA)
	b1 := fixture.open(proxyB1, clientB)
	if reused := fixture.open(proxyA1, clientA); reused != a1 {
		t.Fatal("an open of a live device did not reuse it")
	}
	fixture.requireIndex(clientDeviceIndex{
		clientA: {proxyA1: a1, proxyA2: a2},
		clientB: {proxyB1: b1},
	})

	// a1's lifecycle ends; the next open replaces it under the same proxy id,
	// and a1's own teardown must not remove its replacement
	a1.deviceState.(*proxyDeviceReadinessTestSource).done.Store(true)
	a1Replacement := fixture.open(proxyA1, clientA)
	if a1Replacement == a1 {
		t.Fatal("an open reused a device whose lifecycle ended")
	}
	fixture.waitClosed(a1)
	fixture.requireIndex(clientDeviceIndex{
		clientA: {proxyA1: a1Replacement, proxyA2: a2},
		clientB: {proxyB1: b1},
	})

	// canceled as an idle device is
	b1.Cancel()
	fixture.waitClosed(b1)
	fixture.requireIndex(clientDeviceIndex{
		clientA: {proxyA1: a1Replacement, proxyA2: a2},
	})

	fixture.close()
	fixture.waitClosed(a1Replacement, a2)
	fixture.requireIndex(clientDeviceIndex{})
}

// A dial whose session was minted before the removal committed can install
// its device after the removal's notice found nothing to close. An installed
// device reads its client's removed flag, so it closes too.
func TestClientRemovedDeviceInstalledAfterRemovalCloses(t *testing.T) {
	// refused: there are no notices and no checks of theirs
	broker := redisshardtest.NewBroker()
	broker.SetFailOpen(true)
	flags := newClientRemovedTestFlags()
	fixture := newClientRemovedTestFixture(t, t.Context(), clientRemovedTestSettings(broker, flags))
	defer fixture.close()
	removedClientId, liveClientId := server.NewId(), server.NewId()
	liveProxyId := server.NewId()
	flags.setRemoved(removedClientId)

	live := fixture.open(liveProxyId, liveClientId)
	removed := fixture.open(server.NewId(), removedClientId)
	fixture.waitClosed(removed)
	fixture.requireLive(live)
	fixture.requireIndex(clientDeviceIndex{
		liveClientId: {liveProxyId: live},
	})
}

// Removes the client until its devices close. A new subscription may not be
// live when the first SET lands, and each SET is a new event.
func (self *clientRemovedTestFixture) removeUntilClosed(ctx context.Context, clientId server.Id, pds ...*ProxyDevice) {
	self.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		model.SetClientsRemoved(ctx, []server.Id{clientId})
		retry := time.After(200 * time.Millisecond)
		closed := true
		for _, pd := range pds {
			select {
			case <-self.closedNotify(pd):
			case <-retry:
				closed = false
			}
			if !closed {
				break
			}
		}
		if closed {
			return
		}
		if deadline.Before(time.Now()) {
			self.t.Fatalf("the removal of client %s did not close its devices", clientId)
		}
	}
}

// Removal notices, lost channels and the checks that follow, install checks,
// opens, replacements and idle closes run at once. Under -race this pins their
// synchronization. After the churn the index again equals the installed
// devices, and the manager's close empties it.
func TestClientRemovedConcurrentNoticesAndClosesRace(t *testing.T) {
	broker := redisshardtest.NewBroker()
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	settings.Notices.Subscription.MinReconnectTimeout = time.Millisecond
	settings.Notices.Subscription.MaxReconnectTimeout = time.Millisecond
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	waitClientRemovedTestSubscribed(t, broker)
	channels := clientRemovedTestChannels(broker)

	const clientCount = 8
	const proxyCount = 32
	const iterationCount = 256
	clientIds := make([]server.Id, clientCount)
	for i := range clientIds {
		clientIds[i] = server.NewId()
	}
	proxyIds := make([]server.Id, proxyCount)
	for i := range proxyIds {
		proxyIds[i] = server.NewId()
		fixture.setClient(proxyIds[i], clientIds[i%clientCount])
	}
	installedDevice := func() *ProxyDevice {
		proxyId := proxyIds[rand.IntN(proxyCount)]
		fixture.manager.stateLock.RLock()
		defer fixture.manager.stateLock.RUnlock()
		pdState, ok := fixture.manager.proxyDevices[proxyId]
		if !ok {
			return nil
		}
		pdState.StateLock.Lock()
		defer pdState.StateLock.Unlock()
		return pdState.ProxyDevice
	}

	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range iterationCount {
				_, _ = fixture.manager.OpenProxyDevice(proxyIds[rand.IntN(proxyCount)])
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := range iterationCount {
			if pd := installedDevice(); pd != nil {
				if i%2 == 0 {
					// canceled as an idle device is
					pd.Cancel()
				} else {
					// its lifecycle ends; the next open replaces it
					pd.deviceState.(*proxyDeviceReadinessTestSource).done.Store(true)
				}
			}
		}
	}()
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := range iterationCount {
			if i%64 == 0 {
				flags.setRemoved(clientIds[rand.IntN(clientCount)])
			}
		}
	}()
	for i := range iterationCount {
		clientId := clientIds[rand.IntN(clientCount)]
		switch i % 32 {
		case 31:
			broker.Migrate(channels...)
		case 1, 2, 3:
			broker.Publish(clientRemovedTestChannelOf(channels, clientId), "not-an-id")
		default:
			broker.Publish(clientRemovedTestChannelOf(channels, clientId), clientId.String())
		}
	}
	workers.Wait()

	// every canceled device is uninstalled by its worker. A device whose
	// lifecycle ended stays installed until an open replaces it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		installed := fixture.installed()
		settled := true
		for _, proxyDevices := range installed {
			for _, pd := range proxyDevices {
				select {
				case <-pd.Done():
					settled = false
				default:
				}
			}
		}
		if settled && equalClientDevices(fixture.indexed(), installed) {
			break
		}
		if deadline.Before(time.Now()) {
			t.Fatalf("client index = %s, installed devices = %s", formatClientDevices(fixture.indexed()), formatClientDevices(installed))
		}
		time.Sleep(time.Millisecond)
	}

	fixture.close()
	fixture.requireIndex(clientDeviceIndex{})
}

// Refused subscriptions are retried until the cluster takes them; they stop only
// with their manager.
func TestClientRemovedSubscribeErrorRetries(t *testing.T) {
	broker := redisshardtest.NewBroker()
	broker.SetFailOpen(true)
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	settings.Notices.Subscription.MinReconnectTimeout = time.Millisecond
	settings.Notices.Subscription.MaxReconnectTimeout = time.Millisecond
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	clientId := server.NewId()
	pd := fixture.open(server.NewId(), clientId)
	time.Sleep(20 * time.Millisecond)
	if count := broker.SubscriptionCount(); count != 0 {
		t.Fatalf("%d channels subscribed while the cluster refuses them", count)
	}

	broker.SetFailOpen(false)
	waitClientRemovedTestSubscribed(t, broker)
	broker.Publish(clientRemovedTestChannelOf(clientRemovedTestChannels(broker), clientId), clientId.String())
	fixture.waitClosed(pd)
}

// The proxy reads no key event of a removed flag. Each removal's flag makes
// three for every process that does, which is what the notices replaced: a
// subscription to them again would undo the saving. The proxy's sources name
// no key event subscription, and a manager opens the notices' 16 sockets and
// no more.
func TestProxySubscribesOnlyTheRemovalNotices(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	sourceCount := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		source, err := os.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		sourceCount += 1
		for _, name := range []string{"SubscribeKeyEvents", "PSubscribe", "__keyspace@"} {
			if strings.Contains(string(source), name) {
				t.Errorf("%s names %s", entry.Name(), name)
			}
		}
	}
	if sourceCount == 0 {
		t.Fatal("read no source of the proxy")
	}

	broker := redisshardtest.NewBroker()
	fixture := newClientRemovedTestFixture(t, t.Context(), clientRemovedTestSettings(broker, newClientRemovedTestFlags()))
	defer fixture.close()
	waitClientRemovedTestSubscribed(t, broker)
	if count := len(broker.Sockets()); count != 16 {
		t.Fatalf("the manager opened %d sockets, want the notices' 16", count)
	}
	// each removal is one message to the process
	const removalCount = 200
	channels := clientRemovedTestChannels(broker)
	for range removalCount {
		clientId := server.NewId()
		broker.Publish(clientRemovedTestChannelOf(channels, clientId), clientId.String())
	}
	messageCount := 0
	for _, socket := range broker.Sockets() {
		messageCount += socket.DeliveryCount()
	}
	if messageCount != removalCount {
		t.Fatalf("%d messages for %d removals, want one each", messageCount, removalCount)
	}
}
