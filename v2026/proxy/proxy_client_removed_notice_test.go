// Pins how a removed client's devices close by its removal notice (CLIENTCLOSE.md
// sections 3 and 5): the notice closes what the removed flag's key event did, a
// device is canceled once however many reports of the removal come, a lost
// notice is found by the check that follows, and over any history the devices
// that stay are the ones that stayed before. The notices are an in-memory shard
// broker's (internal/redisshardtest).
package proxy

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
)

// Notice subscriptions on the broker, whose checks read the flags.
func clientRemovedTestNotices(broker *redisshardtest.Broker, flags *clientRemovedTestFlags) *model.ClientRemovedNoticeSettings {
	settings := model.DefaultClientRemovedNoticeSettings()
	settings.SubscriptionSource = &server.RedisShardSubscriptionSource{
		Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
			socket, err := broker.Open(ctx, channel)
			if err != nil {
				return nil, err
			}
			return socket, nil
		},
	}
	settings.ReadRemovedClientIds = func(ctx context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
		for _, clientId := range clientIds {
			if flags.isClientRemoved(ctx, clientId) {
				removedClientIds = append(removedClientIds, clientId)
			}
		}
		return
	}
	return settings
}

// Settings whose notices are the broker's and whose flag reads are the flags'.
func clientRemovedTestSettings(broker *redisshardtest.Broker, flags *clientRemovedTestFlags) *ClientRemovedSettings {
	settings := DefaultClientRemovedSettings()
	settings.isClientRemoved = flags.isClientRemoved
	settings.Notices = clientRemovedTestNotices(broker, flags)
	return settings
}

// The channels a process subscribed on the broker, one for each of its sockets.
func clientRemovedTestChannels(broker *redisshardtest.Broker) []string {
	channels := []string{}
	for _, socket := range broker.Sockets() {
		if !slices.Contains(channels, socket.AnchorChannel()) {
			channels = append(channels, socket.AnchorChannel())
		}
	}
	return channels
}

// The devices the process closed for removals, by what found the removal.
func clientRemovedTestCloseCounts() map[string]float64 {
	counts := map[string]float64{}
	for _, trigger := range []string{"notice", "check", "install"} {
		counts[trigger] = testutil.ToFloat64(clientRemovedDeviceClosesCounter.WithLabelValues(trigger))
	}
	return counts
}

func clientRemovedTestCloseTotal() (total float64) {
	for _, count := range clientRemovedTestCloseCounts() {
		total += count
	}
	return
}

// A removal's notice closes exactly that client's devices. A message that is not a client id, and a notice of a client with no
// device here, close nothing.
func TestClientRemovedNoticeClosesOnlyThatClientsDevices(t *testing.T) {
	broker := redisshardtest.NewBroker()
	flags := newClientRemovedTestFlags()
	fixture := newClientRemovedTestFixture(t, t.Context(), clientRemovedTestSettings(broker, flags))
	defer fixture.close()
	clientA, clientB, clientC := server.NewId(), server.NewId(), server.NewId()
	proxyC1 := server.NewId()
	a1 := fixture.open(server.NewId(), clientA)
	a2 := fixture.open(server.NewId(), clientA)
	b1 := fixture.open(server.NewId(), clientB)
	c1 := fixture.open(proxyC1, clientC)
	waitClientRemovedTestSubscribed(t, broker)

	// a listener takes a client id from any channel it subscribes
	channel := clientRemovedTestChannels(broker)[0]
	countsBefore, totalBefore := clientRemovedTestCloseCounts(), clientRemovedTestCloseTotal()
	for _, payload := range []string{"", "not-an-id", clientA.String() + "0", server.NewId().String()} {
		broker.Publish(channel, payload)
	}
	// one channel's notices come in order, so once b1 is canceled every message
	// before its notice has been handled
	broker.Publish(channel, clientB.String())
	fixture.waitClosed(b1)
	fixture.requireLive(a1, a2, c1)

	broker.Publish(channel, clientA.String())
	fixture.waitClosed(a1, a2)
	fixture.requireLive(c1)
	fixture.requireIndex(clientDeviceIndex{
		clientC: {proxyC1: c1},
	})
	if closed := clientRemovedTestCloseCounts()["notice"] - countsBefore["notice"]; closed != 3 {
		t.Fatalf("the notices closed %v devices, want 3", closed)
	}
	if total := clientRemovedTestCloseTotal() - totalBefore; total != 3 {
		t.Fatalf("the removals closed %v devices, want the notices' 3 alone", total)
	}
}

// Waits until the process subscribed every notice channel.
func waitClientRemovedTestSubscribed(t testing.TB, broker *redisshardtest.Broker) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for broker.SubscriptionCount() < 16 {
		if deadline.Before(time.Now()) {
			t.Fatalf("%d notice channels subscribed, want 16", broker.SubscriptionCount())
		}
		time.Sleep(time.Millisecond)
	}
}

// Lets a process that holds devices of clientCount clients subscribe, on a
// broker that refused it so far, and waits until its first subscriptions'
// checks have read each client's flag. A check runs beside its subscription, so
// one that is still to read finds a flag set after the channels are lost, and
// closes the client's devices before the channels are back.
func startClientRemovedTestSubscriptions(t testing.TB, broker *redisshardtest.Broker, clientCount int) {
	t.Helper()
	wantReads := clientRemovedTestCheckReads(t) + float64(clientCount)
	broker.SetFailOpen(false)
	waitClientRemovedTestSubscribed(t, broker)
	deadline := time.Now().Add(10 * time.Second)
	for {
		reads := clientRemovedTestCheckReads(t)
		if wantReads <= reads {
			return
		}
		if deadline.Before(time.Now()) {
			t.Fatalf("the first checks have %v of %d flags left to read", wantReads-reads, clientCount)
		}
		time.Sleep(time.Millisecond)
	}
}

// The flag reads of the process's checks that are over, the failed ones too.
func clientRemovedTestCheckReads(t testing.TB) (reads float64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_client_removed_notices_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if event := label.GetValue(); event == "check_read" || event == "check_failed" {
					reads += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return
}

// One removal reported by its notice, a check and an install check, at once and
// many times over. Each device is canceled once, by one of them, and the others
// find it canceled. Under -race this pins their synchronization.
func TestClientRemovedReportsCancelADeviceOnce(t *testing.T) {
	settings := clientRemovedTestSettings(redisshardtest.NewBroker(), newClientRemovedTestFlags())
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	subscriber := fixture.manager.clientRemoved

	totalBefore := clientRemovedTestCloseTotal()
	deviceCount := 0
	for round := range 300 {
		clientId, liveClientId := server.NewId(), server.NewId()
		devices := []*ProxyDevice{}
		for range 1 + round%3 {
			devices = append(devices, fixture.install(server.NewId(), clientId))
		}
		deviceCount += len(devices)
		live := fixture.install(server.NewId(), liveClientId)

		triggers := []model.ClientRemovedTrigger{
			model.ClientRemovedTriggerNotice,
			model.ClientRemovedTriggerCheck,
			clientRemovedTriggerInstall,
		}
		var reporters sync.WaitGroup
		start := make(chan struct{})
		outcomes := make(chan model.ClientRemovedOutcome, 2*len(triggers))
		for _, trigger := range slices.Concat(triggers, triggers) {
			reporters.Add(1)
			go func() {
				defer reporters.Done()
				<-start
				outcomes <- subscriber.cancelClientDevices(clientId, trigger)
			}()
		}
		close(start)
		reporters.Wait()
		close(outcomes)
		closedCount := 0
		for outcome := range outcomes {
			switch outcome {
			case model.ClientRemovedClosed:
				closedCount += 1
			case model.ClientRemovedAlreadyClosed:
			default:
				t.Fatalf("round %d: a report of an installed device's removal found %v", round, outcome)
			}
		}
		// the reports can share the client's devices between them
		if closedCount < 1 || len(devices) < closedCount {
			t.Fatalf("round %d: %d reports closed the client's %d devices", round, closedCount, len(devices))
		}
		fixture.waitCanceled(devices...)
		fixture.requireLive(live)
		if outcome := subscriber.cancelClientDevices(server.NewId(), model.ClientRemovedTriggerNotice); outcome != model.ClientRemovedNotHeld {
			t.Fatalf("round %d: a client with no device here found %v", round, outcome)
		}
	}
	if total := clientRemovedTestCloseTotal() - totalBefore; total != float64(deviceCount) {
		t.Fatalf("the removals counted %v closed devices, want one for each of the %d", total, deviceCount)
	}
}

// Notices lost with a channel's subscription are found when it starts again: a
// check reads the flags of the clients of that channel's devices, and closes
// the removed ones. Devices of clients that were not removed stay.
func TestClientRemovedNoticeResubscribeClosesDevicesRemovedMeanwhile(t *testing.T) {
	broker := redisshardtest.NewBroker()
	broker.SetFailOpen(true)
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	settings.Notices.Subscription.MinReconnectTimeout = 10 * time.Millisecond
	settings.Notices.Subscription.MaxReconnectTimeout = 10 * time.Millisecond
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	removedDevices, liveDevices := []*ProxyDevice{}, []*ProxyDevice{}
	removedClientIds := []server.Id{}
	for range 40 {
		clientId := server.NewId()
		removedClientIds = append(removedClientIds, clientId)
		removedDevices = append(removedDevices, fixture.install(server.NewId(), clientId))
		liveDevices = append(liveDevices, fixture.install(server.NewId(), server.NewId()))
	}
	startClientRemovedTestSubscriptions(t, broker, len(removedDevices)+len(liveDevices))

	// the cluster refuses every subscription while the clients are removed
	broker.SetFailOpen(true)
	broker.Migrate(clientRemovedTestChannels(broker)...)
	deadline := time.Now().Add(10 * time.Second)
	for 0 < broker.SubscriptionCount() {
		if deadline.Before(time.Now()) {
			t.Fatalf("%d notice channels are subscribed after their slots moved", broker.SubscriptionCount())
		}
		time.Sleep(time.Millisecond)
	}
	for _, clientId := range removedClientIds {
		flags.setRemoved(clientId)
		for _, channel := range clientRemovedTestChannels(broker) {
			if receiverCount := broker.Publish(channel, clientId.String()); receiverCount != 0 {
				t.Fatalf("a notice reached %d sockets while none was subscribed", receiverCount)
			}
		}
	}
	fixture.requireLive(removedDevices...)

	broker.SetFailOpen(false)
	fixture.waitCanceled(removedDevices...)
	fixture.requireLive(liveDevices...)
}

// The races of a removal with a device's install, in every order of the flag's
// write (1), the notice (2), the install (3) and the installed device's flag
// read (4), with 1 before 2 and 3 before 4. Whichever comes first, the device
// closes, and once.
func TestClientRemovalFindsADeviceInstalledMeanwhile(t *testing.T) {
	const flag, notice, install, read = "flag", "notice", "install", "read"
	orders := [][]string{}
	var permute func(order []string, rest []string)
	permute = func(order []string, rest []string) {
		if len(rest) == 0 {
			if slices.Index(order, flag) < slices.Index(order, notice) && slices.Index(order, install) < slices.Index(order, read) {
				orders = append(orders, slices.Clone(order))
			}
			return
		}
		for i := range rest {
			permute(append(slices.Clone(order), rest[i]), slices.Delete(slices.Clone(rest), i, i+1))
		}
	}
	permute(nil, []string{flag, notice, install, read})
	if len(orders) != 6 {
		t.Fatalf("%d orders, want 6", len(orders))
	}
	for _, order := range orders {
		flags := newClientRemovedTestFlags()
		settings := clientRemovedTestSettings(redisshardtest.NewBroker(), flags)
		fixture := newClientRemovedTestFixture(t, t.Context(), settings)
		subscriber := fixture.manager.clientRemoved
		clientId := server.NewId()
		var device *ProxyDevice
		closedCount := 0
		for _, step := range order {
			switch step {
			case flag:
				flags.setRemoved(clientId)
			case notice:
				if subscriber.cancelClientDevices(clientId, model.ClientRemovedTriggerNotice) == model.ClientRemovedClosed {
					closedCount += 1
				}
			case install:
				device = fixture.install(server.NewId(), clientId)
			case read:
				before := device.clientRemoved.Load()
				subscriber.checkInstalledDevice(device)
				if !before && device.clientRemoved.Load() {
					closedCount += 1
				}
			}
		}
		if closedCount != 1 || device.Active() {
			t.Errorf("%v closed the device %d times, active=%t", order, closedCount, device.Active())
		}
		fixture.close()
	}
}

// The subscriber before the notices, kept to compare: it cancels a client's
// devices on the set event of its removed flag, and reads every installed
// device's client's flag on each subscription and once for each install
// (proxy_client_removed.go, until 2026-12-04).
type clientRemovedOldSubscriber struct {
	flags      map[server.Id]bool
	devices    []*clientRemovedOldDevice
	subscribed bool
}

type clientRemovedOldDevice struct {
	clientId server.Id
	live     bool
}

func (self *clientRemovedOldSubscriber) cancelClientDevices(clientId server.Id) {
	for _, device := range self.devices {
		if device.clientId == clientId {
			device.live = false
		}
	}
}

func (self *clientRemovedOldSubscriber) dispatch(clientId server.Id, event string) {
	if self.subscribed && event == "set" {
		self.cancelClientDevices(clientId)
	}
}

func (self *clientRemovedOldSubscriber) subscribe() {
	self.subscribed = true
	for clientId := range self.flags {
		self.cancelClientDevices(clientId)
	}
}

func (self *clientRemovedOldSubscriber) install(clientId server.Id) *clientRemovedOldDevice {
	device := &clientRemovedOldDevice{clientId: clientId, live: true}
	self.devices = append(self.devices, device)
	if self.flags[clientId] {
		device.live = false
	}
	return device
}

// Random histories of installs, idle closes, removals, flags that expire, and
// subscriptions that are lost and return, the old subscriber's to the key
// events and this build's to the notices. After every step this build closed no
// device of a client that was not removed. Once every subscription is back the
// two keep exactly the same devices, and each closed device was counted once.
func TestClientRemovedSubscriberKeepsTheDevicesTheKeyEventAloneKept(t *testing.T) {
	for seed := range uint64(40) {
		synctest.Test(t, func(t *testing.T) {
			runClientRemovedHistory(t, seed)
		})
	}
}

func runClientRemovedHistory(t *testing.T, seed uint64) {
	// seeded, so that a failing history repeats
	random := rand.New(rand.NewPCG(seed, 1204))
	broker := redisshardtest.NewBroker()
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := newClientRemovedTestFixture(t, ctx, settings)
	defer fixture.close()
	old := &clientRemovedOldSubscriber{flags: map[server.Id]bool{}}
	totalBefore := clientRemovedTestCloseTotal()

	clientIds := []server.Id{}
	for range 8 {
		clientIds = append(clientIds, server.NewId())
	}
	devices := []*ProxyDevice{}
	// senders' notices that are still on their way; their flags are set
	pendingNotices := []server.Id{}
	old.subscribe()
	synctest.Wait()
	channels := clientRemovedTestChannels(broker)

	anyChannel := func() string {
		return channels[random.IntN(len(channels))]
	}
	// a notice of a lost channel is found by that channel's check alone, and a
	// check is of the clients of its channel, so a notice takes the channel its
	// sender would
	noticeChannel := func(clientId server.Id) string {
		return clientRemovedTestChannelOf(channels, clientId)
	}
	keyEvent := func(clientId server.Id, event string) {
		old.dispatch(clientId, event)
	}
	publish := func() {
		if len(pendingNotices) == 0 {
			return
		}
		i := random.IntN(len(pendingNotices))
		broker.Publish(noticeChannel(pendingNotices[i]), pendingNotices[i].String())
		pendingNotices = slices.Delete(pendingNotices, i, i+1)
	}
	install := func() {
		clientId := clientIds[random.IntN(len(clientIds))]
		old.install(clientId)
		device := fixture.install(server.NewId(), clientId)
		devices = append(devices, device)
		fixture.manager.clientRemoved.checkInstalledDevice(device)
	}
	idleClose := func() {
		if 0 < len(devices) {
			i := random.IntN(len(devices))
			devices[i].Cancel()
			old.devices[i].live = false
		}
	}
	remove := func() {
		clientId := clientIds[random.IntN(len(clientIds))]
		if old.flags[clientId] {
			return
		}
		old.flags[clientId] = true
		flags.setRemoved(clientId)
		keyEvent(clientId, "set")
		keyEvent(clientId, "expire")
		if random.IntN(2) == 0 {
			broker.Publish(noticeChannel(clientId), clientId.String())
		} else {
			pendingNotices = append(pendingNotices, clientId)
		}
	}
	expire := func() {
		// the flag stays in the stores: a flag outlives every gap here
		keyEvent(clientIds[random.IntN(len(clientIds))], "expired")
	}
	toggleKeyEvents := func() {
		if old.subscribed {
			old.subscribed = false
		} else {
			old.subscribe()
		}
	}
	require := func(step string, i int) {
		t.Helper()
		for j, device := range devices {
			oldDevice := old.devices[j]
			if !old.flags[device.clientId] && device.Active() != oldDevice.live {
				t.Fatalf("seed %d step %d (%s): closed device %d of a client that was not removed", seed, i, step, j)
			}
		}
	}

	for i := range 150 {
		step := ""
		switch n := random.IntN(30); {
		case n < 12:
			step = "install"
			install()
		case n < 15:
			step = "idle close"
			idleClose()
		case n < 17:
			step = "remove"
			remove()
		case n < 22:
			step = "publish"
			publish()
		case n < 24:
			step = "expire"
			expire()
		case n < 26:
			step = "toggle key events"
			toggleKeyEvents()
		case n < 28:
			step = "lose a notice channel"
			broker.Migrate(anyChannel())
		case n < 29:
			step = "refuse notice channels"
			broker.SetFailOpen(true)
		default:
			step = "allow notice channels"
			broker.SetFailOpen(false)
		}
		synctest.Wait()
		if random.IntN(3) == 0 {
			time.Sleep(time.Duration(random.IntN(1500)) * time.Millisecond)
			synctest.Wait()
		}
		require(step, i)
	}

	// everything comes back, and every notice arrives
	broker.SetFailOpen(false)
	for 0 < len(pendingNotices) {
		publish()
	}
	if !old.subscribed {
		toggleKeyEvents()
	}
	time.Sleep(time.Minute)
	synctest.Wait()
	require("end", -1)
	closedCount := 0
	for j, device := range devices {
		if device.Active() != old.devices[j].live {
			t.Fatalf("seed %d: device %d of a client removed=%t is active=%t, and was %t with the key event alone", seed, j, old.flags[device.clientId], device.Active(), old.devices[j].live)
		}
		if device.clientRemoved.Load() {
			closedCount += 1
		}
	}
	if total := clientRemovedTestCloseTotal() - totalBefore; total != float64(closedCount) {
		t.Fatalf("seed %d: the removals counted %v closed devices, want one for each of the %d", seed, total, closedCount)
	}
	if count := broker.SubscriptionCount(); count != len(channels) {
		t.Fatalf("seed %d: %d notice channels subscribed at the end, want %d", seed, count, len(channels))
	}
}

// The channel of a client's notice, of the channels in the order of their
// buckets: the last byte of the id picks it.
func clientRemovedTestChannelOf(channels []string, clientId server.Id) string {
	// the process opens its sockets in no fixed order, and the tags are in the
	// order of their buckets in the model
	ordered := []string{}
	for _, tag := range []string{
		"1768", "92cd", "1f0e", "9ce9", "17c2", "cde9", "29098", "acd",
		"265", "19c59", "29d8", "1d6c", "40ba2", "5f", "ceb", "7c18",
	} {
		channel := fmt.Sprintf("client-removed:v1:{%s}", tag)
		if slices.Contains(channels, channel) {
			ordered = append(ordered, channel)
		}
	}
	return ordered[int(clientId[15])%len(ordered)]
}

// A sender before the notices sets the flag and sends none, which the rollout's
// gate keeps away from this build: its removal closes the device at its
// channel's next subscription, and not before.
func TestClientRemovedByAnOlderSenderIsFoundAtTheNextSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture := newClientRemovedTestFixture(t, ctx, clientRemovedTestSettings(broker, flags))
		defer fixture.close()
		synctest.Wait()
		clientId := server.NewId()
		device, live := fixture.install(server.NewId(), clientId), fixture.install(server.NewId(), server.NewId())
		flags.setRemoved(clientId)
		time.Sleep(time.Hour)
		synctest.Wait()
		fixture.requireLive(device, live)

		broker.Migrate(clientRemovedTestChannels(broker)...)
		time.Sleep(time.Minute)
		synctest.Wait()
		if device.Active() {
			t.Fatal("the next subscription kept a removed client's device")
		}
		fixture.requireLive(live)
	})
}

// The raise of a check's flag read ends neither the checks nor the channels.
func TestClientRemovedNoticeCheckRaiseKeepsTheSubscription(t *testing.T) {
	broker := redisshardtest.NewBroker()
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	var raiseLock sync.Mutex
	raises := 0
	settings.Notices.ReadRemovedClientIds = func(context.Context, []server.Id) ([]server.Id, int) {
		raiseLock.Lock()
		defer raiseLock.Unlock()
		raises += 1
		panic(errors.New("synthetic flag read failure"))
	}
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	clientId := server.NewId()
	pd := fixture.open(server.NewId(), clientId)
	waitClientRemovedTestSubscribed(t, broker)
	broker.Migrate(clientRemovedTestChannels(broker)...)
	deadline := time.Now().Add(20 * time.Second)
	for {
		raiseLock.Lock()
		raised := 0 < raises
		raiseLock.Unlock()
		if raised && 16 <= broker.SubscriptionCount() {
			break
		}
		if deadline.Before(time.Now()) {
			t.Fatal("the check did not run after the channels were lost")
		}
		time.Sleep(time.Millisecond)
	}
	broker.Publish(clientRemovedTestChannels(broker)[0], clientId.String())
	fixture.waitClosed(pd)
}
