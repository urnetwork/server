package model

// One waiter's view of Build B's origin notices (CPUOPT7-ORIGIN-DELIVERY.md),
// on the in-memory shard broker: a waiter hears only its own pair, a notice
// sent before its subscription exists is made up for by its next read, and a
// waiter that stops drops its subscription. contract_origin_delivery_test.go
// has the sockets and the owners. Every test runs in a testing/synctest
// bubble: synctest.Wait is the barrier, and no Redis, PostgreSQL or real time
// is used.

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
)

var errTestOriginSocketLost = errors.New("synthetic connection lost")

func testOriginEvent(event string) float64 {
	return testutil.ToFloat64(contractOriginNotificationCounter.WithLabelValues(event))
}

// Four pairs of one bucket wait on one socket, one of them twice. An origin of
// each wakes that pair's waiters and nobody else, and reaches the socket once.
// The reverse direction of a waited pair is another pair: its origin reaches
// nobody. Neither does an origin of a pair nobody waits for.
func TestContractOriginWaiterGetsOnlyItsOwnPairsNotices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		owner, sockets := testDeliveryOwner(t.Context(), broker, DefaultContractOriginNotificationSettings(), nil)
		defer owner.Close()
		const bucket = 4
		type testWaiter struct {
			pair   int
			watch  *ContractOriginWatch
			update <-chan struct{}
		}
		type testPair struct {
			sourceId      server.Id
			destinationId server.Id
		}
		var pairs []testPair
		var waiters []*testWaiter
		for i := range 4 {
			sourceId, destinationId := testContractOriginPairInBucket(bucket)
			pairs = append(pairs, testPair{sourceId: sourceId, destinationId: destinationId})
			watch := testDeliveryHoldByMiss(t, owner, sourceId, destinationId)
			defer watch.Close()
			waiters = append(waiters, &testWaiter{pair: i, watch: watch})
		}
		// the first pair's second waiter shares its subscription
		second := owner.Watch(pairs[0].sourceId, pairs[0].destinationId)
		defer second.Close()
		waiters = append(waiters, &testWaiter{pair: 0, watch: second})
		synctest.Wait()
		if count := len(sockets.all()); count != 1 {
			t.Fatalf("one bucket opened %d sockets", count)
		}
		arm := func() {
			for _, waiter := range waiters {
				var fenced bool
				waiter.update, fenced = waiter.watch.Update()
				if !fenced {
					t.Fatal("a waiter of a subscribed pair is not fenced")
				}
			}
		}
		requireWoken := func(wokenPair int, message string) {
			t.Helper()
			for _, waiter := range waiters {
				if woken := testDeliveryClosed(waiter.update); woken != (waiter.pair == wokenPair) {
					t.Fatalf("%s: the waiter of pair %d was woken=%t", message, waiter.pair, woken)
				}
			}
		}
		for i, pair := range pairs {
			arm()
			receivedBefore, matchedBefore, unmatchedBefore := testOriginEvent("received"), testOriginEvent("matched_waiter"), testOriginEvent("unmatched")
			deliveredBefore := sockets.deliveryCount()
			testDeliveryPublishOrigin(broker, "B", pair.sourceId, pair.destinationId)
			synctest.Wait()
			requireWoken(i, "an origin of a waited pair")
			if delivered := sockets.deliveryCount() - deliveredBefore; delivered != 1 {
				t.Fatalf("pair %d's origin was delivered %d times", i, delivered)
			}
			if received, matched, unmatched := testOriginEvent("received")-receivedBefore, testOriginEvent("matched_waiter")-matchedBefore, testOriginEvent("unmatched")-unmatchedBefore; received != 1 || matched != 1 || unmatched != 0 {
				t.Fatalf("pair %d's origin counted received=%v matched_waiter=%v unmatched=%v, want 1 1 0", i, received, matched, unmatched)
			}
		}
		// the other direction, and a pair of the bucket that nobody waits for
		unwaitedSourceId, unwaitedDestinationId := testContractOriginPairInBucket(bucket)
		for _, pair := range []testPair{
			{sourceId: pairs[0].destinationId, destinationId: pairs[0].sourceId},
			{sourceId: unwaitedSourceId, destinationId: unwaitedDestinationId},
		} {
			arm()
			receivedBefore := testOriginEvent("received")
			testDeliveryPublishOrigin(broker, "B", pair.sourceId, pair.destinationId)
			synctest.Wait()
			requireWoken(-1, "an origin nobody waits for")
			if received := testOriginEvent("received") - receivedBefore; received != 0 {
				t.Fatalf("an origin nobody waits for was received %v times", received)
			}
		}
	})
}

// An origin commits and its notice goes out while the first read is still
// running: the pair is not subscribed, so the notice reaches nobody. Nothing is
// lost by it. The read that missed subscribes the pair, the acknowledgement
// wakes the waiter, and its next read is a real one and finds the origin.
func TestContractOriginNoticeBeforeTheSubscriptionIsFoundByTheNextRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		owner, _ := testDeliveryOwner(t.Context(), broker, DefaultContractOriginNotificationSettings(), nil)
		defer owner.Close()
		const bucket = 10
		// another request keeps the bucket's socket open
		keep := owner.Watch(testContractOriginPairInBucket(bucket))
		defer keep.Close()
		synctest.Wait()
		sourceId, destinationId := testContractOriginPairInBucket(bucket)
		pairChannel := contractOriginPairChannel(contractOriginPairHash(sourceId, destinationId))

		// acknowledgements take 5 ms to arrive
		broker.SetLatency(5 * time.Millisecond)
		watch := owner.Watch(sourceId, destinationId)
		defer watch.Close()
		update, fenced := watch.Update()
		if fenced {
			t.Fatal("the first read of a pair nobody subscribed was fenced")
		}
		committed := false
		_, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
			// after the read's snapshot, before its answer
			committed = true
			if receivers := broker.Publish(pairChannel, ""); receivers != 0 {
				t.Fatalf("the early notice reached %d sockets, want none", receivers)
			}
			return nil, ErrMissingCompanionOrigin
		})
		if err != ErrMissingCompanionOrigin {
			t.Fatalf("the first read ended with %v", err)
		}
		registration, held := watch.Missed()
		if !held {
			t.Fatal("the miss was not held")
		}
		synctest.Wait()
		if testDeliveryClosed(registration) || testDeliveryClosed(update) {
			t.Fatal("the waiter was woken before the acknowledgement")
		}
		time.Sleep(5 * time.Millisecond)
		synctest.Wait()
		if !testDeliveryClosed(registration) {
			t.Fatal("the acknowledgement did not wake the waiter")
		}
		// within the 100 ms for which a miss is shared, the next read is real
		if _, fenced := watch.Update(); !fenced {
			t.Fatal("the waiter's next read is not fenced")
		}
		reads := 0
		escrow, err := watch.Lookup(t.Context(), false, func() (*TransferEscrow, error) {
			reads += 1
			if committed {
				return &TransferEscrow{}, nil
			}
			return nil, ErrMissingCompanionOrigin
		})
		if err != nil || escrow == nil || reads != 1 {
			t.Fatalf("the waiter's next read: escrow=%v err=%v after %d reads of its own, want the origin by one", escrow, err, reads)
		}
	})
}

// A waiter that stops drops its subscription, and only its own. The pair stays
// subscribed while another waiter or a stored refusal needs it; when the last
// one lets go, one SUNSUBSCRIBE goes out at once, the pair's later notices
// reach nobody, and the socket stays for the bucket's other pairs. The socket
// closes after the idle time with nothing left, and an owner that closes drops
// everything.
func TestContractOriginWaiterThatStopsDropsItsSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		settings := DefaultContractOriginNotificationSettings()
		gaugeBase := testutil.ToFloat64(contractOriginHeldPairsGauge)
		heldPairs := func() float64 { return testutil.ToFloat64(contractOriginHeldPairsGauge) - gaugeBase }
		owner, sockets := testDeliveryOwner(t.Context(), broker, settings, nil)
		const bucket = 12
		sourceId, destinationId := testContractOriginPairInBucket(bucket)
		pairChannel := contractOriginPairChannel(contractOriginPairHash(sourceId, destinationId))
		otherSourceId, otherDestinationId := testContractOriginPairInBucket(bucket)
		otherPairChannel := contractOriginPairChannel(contractOriginPairHash(otherSourceId, otherDestinationId))
		requireSubscribers := func(pairSubscribers int, otherSubscribers int, message string) {
			t.Helper()
			synctest.Wait()
			if got, other := broker.Subscribers(pairChannel), broker.Subscribers(otherPairChannel); got != pairSubscribers || other != otherSubscribers {
				t.Fatalf("%s: the pair has %d subscribers and the other pair %d, want %d and %d", message, got, other, pairSubscribers, otherSubscribers)
			}
		}

		first := testDeliveryHoldByMiss(t, owner, sourceId, destinationId)
		second := owner.Watch(sourceId, destinationId)
		if _, fenced := second.Update(); !fenced {
			t.Fatal("a second waiter of a subscribed pair is not fenced")
		}
		other := testDeliveryHoldByMiss(t, owner, otherSourceId, otherDestinationId)
		// a watch that never missed holds nothing
		watching := owner.Watch(testContractOriginPairInBucket(bucket))
		defer watching.Close()
		requireSubscribers(1, 1, "two pairs wait")
		if held := heldPairs(); held != 2 {
			t.Fatalf("%v pairs are held, want 2", held)
		}
		socket := sockets.live(bucket)
		unsubscribesBefore := broker.UnsubscribeCommandCount()

		first.Close()
		requireSubscribers(1, 1, "one of two waiters stopped")
		if commands := broker.UnsubscribeCommandCount() - unsubscribesBefore; commands != 0 {
			t.Fatalf("a pair still waited for sent %d unsubscribe commands", commands)
		}
		releasedBefore := testOriginEvent("pair_released")
		second.Close()
		requireSubscribers(0, 1, "the last waiter stopped")
		if commands := broker.UnsubscribeCommandCount() - unsubscribesBefore; commands != 1 {
			t.Fatalf("the last waiter's stop sent %d unsubscribe commands, want 1", commands)
		}
		if released := testOriginEvent("pair_released") - releasedBefore; released != 1 {
			t.Fatalf("pair_released counted %v, want 1", released)
		}
		if held := heldPairs(); held != 1 {
			t.Fatalf("%v pairs are held after the last waiter stopped, want the other pair", held)
		}
		receivedBefore := testOriginEvent("received")
		if receivers := broker.Publish(pairChannel, ""); receivers != 0 {
			t.Fatalf("a notice nobody waits for reached %d sockets", receivers)
		}
		synctest.Wait()
		if received := testOriginEvent("received") - receivedBefore; received != 0 {
			t.Fatalf("a stopped waiter's owner received %v notices", received)
		}
		if socket.Closed() || !socket.Subscribed(otherPairChannel) {
			t.Fatal("the stop ended the other pair's subscription")
		}

		// a stored refusal keeps its pair subscribed after its waiter stopped,
		// and lets go when it expires
		refusing := testDeliveryHoldByMiss(t, owner, sourceId, destinationId)
		fence, _ := refusing.Update()
		if !owner.RecordRouteRejection(destinationId, sourceId, true, testDeliveryMissingOrigin(), fence) {
			t.Fatal("a fenced refusal was not stored")
		}
		refusing.Close()
		requireSubscribers(1, 1, "a refusal is stored")
		time.Sleep(settings.RouteRejectionTimeout - time.Second)
		requireSubscribers(1, 1, "the refusal has not expired")
		time.Sleep(time.Second + settings.HeldPairExpiryInterval)
		requireSubscribers(0, 1, "the refusal expired")

		// nothing left: the socket closes after the idle time, not before
		other.Close()
		watching.Close()
		requireSubscribers(0, 0, "everything stopped")
		if held := heldPairs(); held != 0 {
			t.Fatalf("%v pairs are held with nothing waiting", held)
		}
		time.Sleep(settings.IdleBucketTimeout - time.Millisecond)
		synctest.Wait()
		if socket.Closed() {
			t.Fatal("the socket closed before the idle time")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !socket.Closed() || broker.SubscriptionCount() != 0 {
			t.Fatalf("an idle owner keeps %d subscriptions", broker.SubscriptionCount())
		}

		// an owner that closes while a waiter still holds drops everything
		last := testDeliveryHoldByMiss(t, owner, sourceId, destinationId)
		defer last.Close()
		requireSubscribers(1, 0, "a new waiter")
		owner.Close()
		synctest.Wait()
		if count := broker.SubscriptionCount(); count != 0 {
			t.Fatalf("a closed owner keeps %d subscriptions", count)
		}
		if held := heldPairs(); held != 0 {
			t.Fatalf("a closed owner holds %v pairs", held)
		}
	})
}

// The subscription fails and recovers under two waiting pairs. While Redis
// refuses the socket, no read is fenced, so no missing-origin refusal can be
// stored. One second after Redis answers again at the latest, the pairs are
// subscribed, each waiter is woken to read again, and the next notice arrives.
// The failure then repeats on a live subscription: the socket is lost with
// both pairs on it, an origin commits while there is none, and the recovered
// subscription wakes the waiters although that notice reached nobody.
func TestContractOriginWaiterFollowsAFailingAndRecoveringSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		settings := DefaultContractOriginNotificationSettings()
		owner, sockets := testDeliveryOwner(t.Context(), broker, settings, nil)
		defer owner.Close()
		const bucket = 14
		type testWaiter struct {
			sourceId      server.Id
			destinationId server.Id
			watch         *ContractOriginWatch
			registration  <-chan struct{}
		}
		failedBefore := testOriginEvent("subscription_failed")
		broker.SetFailOpen(true)
		var waiters []*testWaiter
		for range 2 {
			sourceId, destinationId := testContractOriginPairInBucket(bucket)
			waiter := &testWaiter{sourceId: sourceId, destinationId: destinationId, watch: owner.Watch(sourceId, destinationId)}
			defer waiter.watch.Close()
			waiter.watch.Update()
			var held bool
			waiter.registration, held = waiter.watch.Missed()
			if !held {
				t.Fatal("the miss was not held")
			}
			waiters = append(waiters, waiter)
		}
		time.Sleep(10*time.Second + settings.SubscriptionReconnectTimeout/2)
		synctest.Wait()
		// the first try, then one a second
		if failed := testOriginEvent("subscription_failed") - failedBefore; failed != 11 {
			t.Fatalf("a refusing Redis was tried %v times in 10.5 s, want 11", failed)
		}
		for _, waiter := range waiters {
			if _, fenced := waiter.watch.Update(); fenced || testDeliveryClosed(waiter.registration) {
				t.Fatal("a read was fenced with no subscription")
			}
		}

		broker.SetFailOpen(false)
		time.Sleep(settings.SubscriptionReconnectTimeout)
		synctest.Wait()
		requireSubscribed := func(message string) {
			t.Helper()
			for i, waiter := range waiters {
				if !testDeliveryClosed(waiter.registration) {
					t.Fatalf("%s: waiter %d was not woken to read again", message, i)
				}
				if _, fenced := waiter.watch.Update(); !fenced {
					t.Fatalf("%s: waiter %d's read is not fenced", message, i)
				}
			}
		}
		requireSubscribed("the subscription recovered")
		update, _ := waiters[0].watch.Update()
		testDeliveryPublishOrigin(broker, "B", waiters[0].sourceId, waiters[0].destinationId)
		synctest.Wait()
		if !testDeliveryClosed(update) {
			t.Fatal("the recovered subscription does not deliver")
		}

		// lost with both pairs on it, and refused for three seconds
		broker.SetFailOpen(true)
		var updates []<-chan struct{}
		for _, waiter := range waiters {
			update, _ := waiter.watch.Update()
			updates = append(updates, update)
		}
		broker.Inject(sockets.live(bucket), errTestOriginSocketLost)
		synctest.Wait()
		for i, waiter := range waiters {
			if _, fenced := waiter.watch.Update(); fenced {
				t.Fatalf("waiter %d's read is fenced after its socket was lost", i)
			}
			waiter.registration, _ = waiter.watch.Missed()
			if testDeliveryClosed(waiter.registration) || testDeliveryClosed(updates[i]) {
				t.Fatalf("waiter %d was woken by the loss itself", i)
			}
		}
		time.Sleep(3 * settings.SubscriptionReconnectTimeout)
		key := contractOriginPairHash(waiters[1].sourceId, waiters[1].destinationId)
		if receivers := broker.Publish(contractOriginPairChannel(key), ""); receivers != 0 {
			t.Fatalf("a notice without a subscription reached %d sockets", receivers)
		}
		broker.SetFailOpen(false)
		time.Sleep(settings.SubscriptionReconnectTimeout)
		synctest.Wait()
		for i := range updates {
			if !testDeliveryClosed(updates[i]) {
				t.Fatalf("waiter %d was not woken for the notices it may have missed", i)
			}
		}
		requireSubscribed("the lost subscription recovered")
	})
}
