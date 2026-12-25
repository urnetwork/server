// The key-event merge under a burst whose consumer pauses, on synthetic
// sockets in a synctest bubble (redis_key_event_readiness_test.go).
package server

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Main 2026-12-20 from 02:15Z (CPUOPT20 connect 2, item 7): the merge held
// 1,024 messages. A dispatcher that fell behind for a moment in a burst
// overflowed it, the drop ended the epoch, and each new epoch's resync rechecked
// every lease of the process: resubscribes went from 0.07 to 1.39 a second over
// the fleet and lease rechecks from 6.2k to 18.4k a second. With the production
// settings, a 10k-a-second burst for a second, whose consumer pauses 200 ms
// in it, keeps the epoch and delivers every event.
func TestRedisKeyEventMergeHoldsABurstWhileItsConsumerPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newRedisKeyEventTestNode(t)
		installRedisKeyEventTestClient(t, redisKeyEventTestClient(node))
		settings := DefaultRedisKeyEventSubscriptionSettings()
		const pattern = "__keyspace@0__:{ns_*}eid"
		const burstCount = 10_000
		const burstInterval = time.Second / burstCount
		const pauseAfter = 300 * time.Millisecond
		const pauseTimeout = 200 * time.Millisecond
		mergeDropsBefore := testutil.ToFloat64(redisKeyEventMergeDrops)
		start := startRedisKeyEventTest(t, settings, pattern)
		subscription := node.subscription(t)
		subscription.acknowledge(t, pattern, 1)
		<-start.returned
		if start.err != nil {
			t.Fatal(start.err)
		}

		burstStart := time.Now()
		received := make(chan int)
		consumerCtx, consumerCancel := context.WithCancel(t.Context())
		defer consumerCancel()
		go func() {
			count := 0
			paused := false
			defer func() { received <- count }()
			for {
				select {
				case <-consumerCtx.Done():
					return
				case _, ok := <-start.messages:
					if !ok {
						return
					}
					count += 1
				}
				// the consumer's one pause, from its first read at or after
				// pauseAfter into the burst
				if !paused && !time.Now().Before(burstStart.Add(pauseAfter)) {
					paused = true
					time.Sleep(time.Until(burstStart.Add(pauseAfter + pauseTimeout)))
				}
			}
		}()

		published := 0
		ended := false
		for i := range burstCount {
			select {
			case <-start.done:
				ended = true
			default:
			}
			if ended {
				break
			}
			subscription.message(t, pattern, fmt.Sprintf("__keyspace@0__:{ns_burst-%d}eid", i), "incrby")
			published += 1
			time.Sleep(burstInterval)
		}
		synctest.Wait()
		consumerCancel()
		count := <-received

		if ended {
			t.Errorf("the burst ended the epoch after %d of %d events", published, burstCount)
		}
		if got := testutil.ToFloat64(redisKeyEventMergeDrops) - mergeDropsBefore; got != 0 {
			t.Errorf("the burst counted %v merge drops; want 0", got)
		}
		if count != burstCount {
			t.Errorf("the consumer received %d of %d events", count, burstCount)
		}
	})
}
