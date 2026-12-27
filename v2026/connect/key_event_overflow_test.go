package connect

// The key-event subscriber's epochs and resyncs through its real run loop and
// the real key-event merge (server.SubscribeKeyEventsWithClient) with the
// production settings, on a synthetic Redis node (internal/rediskeyeventtest)
// in a synctest bubble. A lease recheck callback stands in for an
// authorization lease's recheck, except where a test runs real session leases,
// and the revocation event read stands in for the networks' event keys.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/rediskeyeventtest"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A subscriber on a synthetic node, with the networks whose revocation event
// key exists.
type keyEventResyncTestHarness struct {
	node       *rediskeyeventtest.Node
	subscriber *keyEventSubscriber
	settings   KeyEventDeliverySettings
	patterns   []string

	stateLock sync.Mutex
	// networks whose revocation event key exists
	revoked map[server.Id]bool
	// networks the revocation event reads asked about
	revocationReads int
}

// Starts the subscriber's run loop. The node's writes wait a millisecond for
// the subscriber's reader.
func newKeyEventResyncTestHarness(t *testing.T, ctx context.Context) *keyEventResyncTestHarness {
	t.Helper()
	node := rediskeyeventtest.NewNode(time.Millisecond)
	client := node.Client()
	subscriptionSettings := server.DefaultRedisKeyEventSubscriptionSettings()
	harness := &keyEventResyncTestHarness{
		node:     node,
		settings: DefaultExchangeSettings().KeyEventDelivery,
		revoked:  map[server.Id]bool{},
	}
	subscriptionSettings.TopologyRefreshInterval = harness.settings.TopologyRefreshInterval
	cancelCtx, cancel := context.WithCancel(ctx)
	subscriber := &keyEventSubscriber{
		ctx:                  cancelCtx,
		cancel:               cancel,
		settings:             &harness.settings,
		peerListeners:        map[server.Id]map[int64]*model.NetworkPeerListener{},
		hopListeners:         map[server.Id]map[int64]*model.StreamHopListener{},
		closeListeners:       map[server.Id]map[int64]*clientCloseListener{},
		clientRecyclePattern: true,
		newPeerDelta:         model.NewNetworkPeerDelta,
	}
	harness.patterns = subscriber.patterns(0)
	subscriber.subscribe = func(ctx context.Context) (<-chan server.RedisMessage, <-chan struct{}, func(), error) {
		return server.SubscribeKeyEventsWithClient(ctx, client, subscriptionSettings, harness.patterns...)
	}
	subscriber.sessionRevocationEvents = func(ctx context.Context, networkIds []server.Id) ([]bool, error) {
		harness.stateLock.Lock()
		defer harness.stateLock.Unlock()
		harness.revocationReads += len(networkIds)
		present := make([]bool, len(networkIds))
		for i, networkId := range networkIds {
			present[i] = harness.revoked[networkId]
		}
		return present, nil
	}
	harness.subscriber = subscriber
	go server.HandleError(subscriber.run)
	t.Cleanup(func() {
		subscriber.Close()
		node.Close()
		client.Close()
		// a closed subscription's go-redis reader still waits out its full
		// channel's send timeout, a minute, before it sees the close
		time.Sleep(2 * time.Minute)
	})
	return harness
}

// A client recycle flag event, which the subscriber hands to its recycle
// callback on its dispatch goroutine.
func (self *keyEventResyncTestHarness) publishRecycle(clientId server.Id) int {
	return self.node.Publish(model.ClientRecycleKeyEventPattern(0), fmt.Sprintf("__keyspace@0__:{%s}c_recycle", clientId), "set")
}

// A session inventory event of a network with no listener here.
func (self *keyEventResyncTestHarness) publishInventory(networkId server.Id) int {
	return self.node.Publish(sessionEventPattern(0), fmt.Sprintf("__keyspace@0__:{ns_%s}eid", networkId), "incrby")
}

// Main 2026-12-20 from 02:15Z (CPUOPT20 connect 2, item 7): the subscriber's
// dispatcher fell behind for moments in client surges, the 1,024-message merge
// overflowed, each overflow ended the epoch, and each new epoch's resync
// rechecked every lease of the process. Resubscribes went from 0.07 to 1.39 a
// second over the fleet, lease rechecks from 6.2k to 18.4k a second, and the
// rechecks overran the revocation check's 250 ms Redis budget. A burst of 10k
// events a second for a second, whose dispatcher pauses 200 ms in it, ends no
// epoch and rechecks no lease.
func TestKeyEventBurstWithAPausedDispatcherKeepsTheEpochAndRechecksNoLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		harness := newKeyEventResyncTestHarness(t, ctx)
		const burstCount = 10_000
		const burstInterval = time.Second / burstCount
		// the dispatcher pauses at the event 300 ms into the burst
		const pauseAt = 3_000
		const pauseTimeout = 200 * time.Millisecond

		const networkCount = 100
		const leaseCount = 1_000
		networkIds := []server.Id{}
		for range networkCount {
			networkIds = append(networkIds, server.NewId())
		}
		var rechecks atomic.Int64
		for i := range leaseCount {
			defer harness.subscriber.AddSessionListener(networkIds[i%networkCount], func() { rechecks.Add(1) }, nil)()
		}
		var recycles atomic.Int64
		harness.subscriber.SetClientRecycle(func(server.Id) {
			if recycles.Add(1) == pauseAt {
				time.Sleep(pauseTimeout)
			}
		})
		// past the first epoch's resync
		time.Sleep(harness.settings.ResyncSpreadTimeout + time.Second)
		synctest.Wait()
		if got := harness.node.Subscriptions(); got != 1 {
			t.Fatalf("%d subscriptions before the burst; want 1", got)
		}
		rechecksBefore := rechecks.Load()

		clientIds := []server.Id{}
		for range 100 {
			clientIds = append(clientIds, server.NewId())
		}
		for i := range burstCount {
			harness.publishRecycle(clientIds[i%len(clientIds)])
			time.Sleep(burstInterval)
		}
		// a resubscribe and its resync's whole spread
		time.Sleep(harness.settings.ResubscribeTimeout + harness.settings.ResyncSpreadTimeout + time.Second)
		synctest.Wait()

		if got := harness.node.Subscriptions(); got != 1 {
			t.Errorf("the burst ended the epoch: %d subscriptions; want 1", got)
		}
		if got := rechecks.Load() - rechecksBefore; got != 0 {
			t.Errorf("the burst rechecked %d of %d leases; want 0", got, leaseCount)
		}
		if got := recycles.Load(); got != burstCount {
			t.Errorf("the dispatcher received %d of %d events", got, burstCount)
		}
	})
}

// A revocation whose event the subscriber missed in an overflow's gap is still
// enforced by the new epoch's resync, within its spread and before the leases'
// own rechecks, through real authorization leases; the resync rechecks the
// leases of no other network. The revocation's event key exists for an hour
// after it (session.SessionRevocationEventTtl), so the resync reads it instead
// of rechecking every lease of the process (CPUOPT20 connect 2, item 7).
func TestKeyEventRevocationMissedInAnOverflowIsEnforcedWithinTheSpread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer session.Testing_SetRejectExpired(false)()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		harness := newKeyEventResyncTestHarness(t, ctx)

		const networkCount = 99
		const networkLeaseCount = 10
		var otherRechecks atomic.Int64
		for range networkCount {
			networkId := server.NewId()
			for range networkLeaseCount {
				defer harness.subscriber.AddSessionListener(networkId, func() { otherRechecks.Add(1) }, nil)()
			}
		}
		// past the first epoch's resync
		time.Sleep(harness.settings.ResyncSpreadTimeout + time.Second)
		synctest.Wait()

		// real leases of the network that is revoked
		const revokedLeaseCount = 5
		revokedNetworkId := server.NewId()
		var revoked atomic.Bool
		check := func(context.Context, *session.ByJwt) error {
			if revoked.Load() {
				return session.ErrSessionRevoked
			}
			return nil
		}
		type leaseClose struct {
			code int
			at   time.Time
		}
		var closesLock sync.Mutex
		closes := map[int]leaseClose{}
		leasesStart := time.Now()
		for i := range revokedLeaseCount {
			clientId, deviceId := server.NewId(), server.NewId()
			credential := &session.ByJwt{NetworkId: revokedNetworkId, ClientId: &clientId, DeviceId: &deviceId}
			lease, err := session.Testing_StartConnectionAuthorizationLease(ctx, credential, nil, check, func(code int) {
				closesLock.Lock()
				defer closesLock.Unlock()
				closes[i] = leaseClose{code: code, at: time.Now()}
			})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			defer harness.subscriber.AddSessionListener(revokedNetworkId, lease.Recheck, nil)()
		}
		synctest.Wait()
		otherRechecksBefore := otherRechecks.Load()

		// the dispatcher stops at the first event until released, and the merge
		// overflows behind it
		release := make(chan struct{})
		var recycles atomic.Int64
		harness.subscriber.SetClientRecycle(func(server.Id) {
			if recycles.Add(1) == 1 {
				<-release
			}
		})
		harness.publishRecycle(server.NewId())
		synctest.Wait()
		for 0 < harness.publishInventory(server.NewId()) {
		}

		// the revocation: its records refuse the session, then its event key
		// is written, and the event reaches no subscription
		revoked.Store(true)
		func() {
			harness.stateLock.Lock()
			defer harness.stateLock.Unlock()
			harness.revoked[revokedNetworkId] = true
		}()
		harness.node.Publish(sessionRevocationEventPattern(0), fmt.Sprintf("__keyspace@0__:{ns_%s}rid", revokedNetworkId), "incrby")
		released := time.Now()
		close(release)

		bound := released.Add(harness.settings.ResubscribeTimeout + harness.settings.ResyncSpreadTimeout)
		time.Sleep(time.Until(bound) + time.Second)
		synctest.Wait()

		if got := harness.node.Subscriptions(); got != 2 {
			t.Fatalf("%d subscriptions; want the overflow's resubscribe, 2", got)
		}
		func() {
			closesLock.Lock()
			defer closesLock.Unlock()
			for i := range revokedLeaseCount {
				leaseClose, ok := closes[i]
				if !ok {
					t.Errorf("revoked lease %d is still open %s after the overflow", i, time.Since(released))
					continue
				}
				if leaseClose.code != session.AuthorizationRevokedCloseCode {
					t.Errorf("revoked lease %d closed with %d; want %d", i, leaseClose.code, session.AuthorizationRevokedCloseCode)
				}
				if bound.Before(leaseClose.at) {
					t.Errorf("revoked lease %d closed %s after the overflow; want within %s", i, leaseClose.at.Sub(released), bound.Sub(released))
				}
				if !leaseClose.at.Before(leasesStart.Add(session.AuthorizationRecheckInterval)) {
					t.Errorf("revoked lease %d closed at its own recheck, not the resync's", i)
				}
			}
		}()
		if got := otherRechecks.Load() - otherRechecksBefore; got != 0 {
			t.Errorf("the resync after the overflow rechecked %d leases of %d networks with no revocation; want 0", got, networkCount)
		}
	})
}
