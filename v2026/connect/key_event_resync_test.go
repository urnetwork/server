package connect

// Guards of the key-event subscriber's resyncs (key_event_resync.go) without
// Redis: injected revocation event reads and lease recheck callbacks, in
// synctest bubbles.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The sweep's fallbacks keep the bound a full recheck gave: a network whose
// event key goes unanswered has every lease rechecked within the spread.
func TestKeyEventSweepRechecksEveryLeaseOfAnUnansweredNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings().KeyEventDelivery
		settings.SessionRevocationSweepBatchSize = 2
		answeredNetworkIds := []server.Id{server.NewId(), server.NewId()}
		unansweredNetworkIds := []server.Id{server.NewId(), server.NewId()}
		unanswered := map[server.Id]bool{unansweredNetworkIds[0]: true, unansweredNetworkIds[1]: true}
		subscriber := &keyEventSubscriber{
			ctx:              ctx,
			settings:         &settings,
			sweepCoveredFrom: time.Now(),
			sessionRevocationEvents: func(ctx context.Context, networkIds []server.Id) ([]bool, error) {
				for _, networkId := range networkIds {
					if unanswered[networkId] {
						return nil, errors.New("synthetic unanswered read")
					}
				}
				return make([]bool, len(networkIds)), nil
			},
		}
		const networkLeaseCount = 3
		answeredRechecks := atomic.Int64{}
		unansweredRechecks := make([]atomic.Int64, len(unansweredNetworkIds)*networkLeaseCount)
		for _, networkId := range answeredNetworkIds {
			for range networkLeaseCount {
				defer subscriber.AddSessionListener(networkId, func() { answeredRechecks.Add(1) }, nil)()
			}
		}
		for i, networkId := range unansweredNetworkIds {
			for j := range networkLeaseCount {
				defer subscriber.AddSessionListener(networkId, func() { unansweredRechecks[i*networkLeaseCount+j].Add(1) }, nil)()
			}
		}
		synctest.Wait()
		answeredBefore := answeredRechecks.Load()

		// a batch with an unanswered network is unanswered, whichever
		// networks the map order puts in it with that one
		subscriber.resyncAll()
		time.Sleep(settings.ResyncSpreadTimeout)
		synctest.Wait()
		for i := range unansweredRechecks {
			if got := unansweredRechecks[i].Load(); got != 2 {
				t.Errorf("lease %d of an unanswered network was rechecked %d times within the spread; want its registration's and the resync's", i, got)
			}
		}
		if answeredBefore+int64(len(answeredNetworkIds)*networkLeaseCount) < answeredRechecks.Load() {
			t.Errorf("leases of answered networks were rechecked %d times", answeredRechecks.Load()-answeredBefore)
		}
	})
}

// A sweep that comes longer than its window after the last completed one
// cannot rely on the event keys, which last an hour: it rechecks every lease,
// within the spread.
func TestKeyEventSweepPastItsWindowRechecksEveryLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings().KeyEventDelivery
		var reads atomic.Int64
		subscriber := &keyEventSubscriber{
			ctx:              ctx,
			settings:         &settings,
			sweepCoveredFrom: time.Now(),
			sessionRevocationEvents: func(ctx context.Context, networkIds []server.Id) ([]bool, error) {
				reads.Add(1)
				return make([]bool, len(networkIds)), nil
			},
		}
		const leaseCount = 6
		rechecks := make([]atomic.Int64, leaseCount)
		for i := range leaseCount {
			defer subscriber.AddSessionListener(server.NewId(), func() { rechecks[i].Add(1) }, nil)()
		}
		time.Sleep(settings.SessionRevocationSweepWindow)
		synctest.Wait()

		subscriber.resyncAll()
		time.Sleep(settings.ResyncSpreadTimeout)
		synctest.Wait()
		if got := reads.Load(); got != 0 {
			t.Errorf("a sweep past its window read %d batches of event keys", got)
		}
		for i := range leaseCount {
			if got := rechecks[i].Load(); got != 2 {
				t.Errorf("lease %d was rechecked %d times; want its registration's and the resync's", i, got)
			}
		}

		// the next sweep, within the window, reads the keys again
		subscriber.resyncAll()
		time.Sleep(settings.ResyncSpreadTimeout)
		synctest.Wait()
		if reads.Load() == 0 {
			t.Error("a sweep within its window read no event keys")
		}
		for i := range leaseCount {
			if got := rechecks[i].Load(); got != 2 {
				t.Errorf("lease %d was rechecked %d times by a sweep that found no revocation", i, got)
			}
		}
	})
}

// The sweep relies on a revocation's event key lasting longer than its window.
func TestKeyEventSweepWindowStaysWithinTheRevocationEventTtl(t *testing.T) {
	window := DefaultExchangeSettings().KeyEventDelivery.SessionRevocationSweepWindow
	if window <= 0 || session.SessionRevocationEventTtl/2 < window {
		t.Fatalf("the sweep window %s is not within half the revocation event ttl %s", window, session.SessionRevocationEventTtl)
	}
}

// Resyncs every 8.25 s, faster than the 30 s spread, as the merge overflows
// made them on 2026-12-20: a resync that arrives while one runs keeps what it
// has yet to reach in place, so every item runs within a spread of every
// request. A restart from the beginning reached only the front of the order.
func TestKeyEventResyncQueueReachesEveryItemWithinASpreadOfEachRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const spread = 30 * time.Second
		const itemCount = 30
		var runsLock sync.Mutex
		runTimes := make([][]time.Time, itemCount)
		items := []keyEventResyncItem{}
		for i := range itemCount {
			items = append(items, keyEventResyncItem{
				key: keyEventResyncKey{kind: keyEventResyncHopListener, listenerId: int64(i)},
				run: func(context.Context) {
					runsLock.Lock()
					defer runsLock.Unlock()
					runTimes[i] = append(runTimes[i], time.Now())
				},
			})
		}
		queue := &keyEventResyncQueue{}
		start := time.Now()
		requestOffsets := []time.Duration{0, 8250 * time.Millisecond, 16500 * time.Millisecond, 24750 * time.Millisecond}
		for _, offset := range requestOffsets {
			time.Sleep(time.Until(start.Add(offset)))
			queue.request(ctx, spread, items)
			synctest.Wait()
		}
		time.Sleep(time.Until(start.Add(requestOffsets[len(requestOffsets)-1]).Add(2 * spread)))
		synctest.Wait()

		runsLock.Lock()
		defer runsLock.Unlock()
		for i, times := range runTimes {
			for _, offset := range requestOffsets {
				request := start.Add(offset)
				reached := false
				for _, runTime := range times {
					if !runTime.Before(request) && !runTime.After(request.Add(spread)) {
						reached = true
					}
				}
				if !reached {
					t.Errorf("item %d did not run within %s of the request at +%s", i, spread, offset)
				}
			}
		}
	})
}
