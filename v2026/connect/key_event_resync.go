// Resyncs of the key-event subscriber's registrations after a (re)subscribe
// or a corrective poll (key_event_subscriber.go).
//
// A resync used to cancel the one still running and start again from the
// beginning, and every resync rechecked every session lease of the process.
// On Main from 2026-12-20 02:15Z the merge overflowed (CPUOPT20 connect 2,
// item 7): each process resubscribed every 7-30 s, shorter than the 30 s
// spread, so the waves never finished, and lease rechecks went from 6.2k to
// 18.4k a second, past the revocation check's 250 ms Redis budget. Now:
//   - a resync that arrives while one runs keeps what that one has yet to
//     reach in place and adds only what it reached already, so each
//     registration is resynced within about a spread of every request
//     (keyEventResyncQueue);
//   - a lease is rechecked only when its network may have had a revocation the
//     subscription missed (sweepSessionRevocations). A revocation writes its
//     network's event key after every record refuses the revoked sessions, and
//     the key lives an hour (session.SessionRevocationEventTtl). A key that
//     does not exist at the sweep means no revocation of the network was
//     announced within the hour before, so none in the gap; one that exists
//     rechecks the network's leases at once, as its event would have. A network
//     whose key went unanswered, and every network when the last completed
//     sweep is too long ago for the key to still show a revocation, has its
//     leases rechecked trickled over the spread, as every lease was before.
//
// Each lease's own recheck, at most a minute apart, bounds a revocation whose
// event write failed, as it did before, and one whose key the cluster lost
// (evicted under its memory policy, or in a failover) before a sweep read it.
package connect

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type keyEventResyncKind int

const (
	keyEventResyncPeerNetwork keyEventResyncKind = iota
	keyEventResyncHopListener
	keyEventResyncSessionLease
)

// One registration of a resync: a network's peer listeners, a hop listener or
// a session lease.
type keyEventResyncKey struct {
	kind       keyEventResyncKind
	networkId  server.Id
	listenerId int64
}

type keyEventResyncItem struct {
	key keyEventResyncKey
	run func(context.Context)
}

// The registrations resyncs have yet to reach, worked through by one goroutine
// at a time. A request adds its items behind those still queued; an item
// already queued keeps its place and takes the request's run. The items go one
// a spacing apart, the spread over the queue's length at the latest request,
// so every item of a request runs after it, within about a spread. The zero
// value is ready. Safe for concurrent use.
type keyEventResyncQueue struct {
	stateLock sync.Mutex
	order     []keyEventResyncKey
	runs      map[keyEventResyncKey]func(context.Context)
	spacing   time.Duration
	running   bool
}

// Queues items, and starts the queue's goroutine on ctx if none runs.
func (self *keyEventResyncQueue) request(ctx context.Context, spread time.Duration, items []keyEventResyncItem) {
	if len(items) == 0 {
		return
	}
	start := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.runs == nil {
			self.runs = map[keyEventResyncKey]func(context.Context){}
		}
		for _, item := range items {
			if _, ok := self.runs[item.key]; !ok {
				self.order = append(self.order, item.key)
			}
			self.runs[item.key] = item.run
		}
		self.spacing = max(0, spread) / time.Duration(len(self.order))
		if self.running {
			return false
		}
		self.running = true
		return true
	}()
	if start {
		go server.HandleError(func() {
			self.run(ctx)
		})
	}
}

// Runs the queued items in order until the queue is empty or ctx ends. It
// stops running in the same locked scope that finds the queue empty, so a
// request that finds it running is always worked through.
func (self *keyEventResyncQueue) run(ctx context.Context) {
	for {
		run, spacing, ok := func() (func(context.Context), time.Duration, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if len(self.order) == 0 || ctx.Err() != nil {
				self.running = false
				return nil, 0, false
			}
			key := self.order[0]
			self.order = self.order[1:]
			run := self.runs[key]
			delete(self.runs, key)
			return run, self.spacing, true
		}()
		if !ok {
			return
		}
		server.HandleError(func() {
			run(ctx)
		})
		select {
		case <-ctx.Done():
		case <-time.After(spacing):
		}
	}
}

// Starts a revocation sweep, or asks the running one for another after it: a
// sweep's reads before this request cannot show a revocation in its gap.
func (self *keyEventSubscriber) requestSessionSweep() {
	start := func() bool {
		self.sweepLock.Lock()
		defer self.sweepLock.Unlock()
		if self.sweepRunning {
			self.sweepPending = true
			return false
		}
		self.sweepRunning = true
		return true
	}()
	if !start {
		return
	}
	go server.HandleError(func() {
		for {
			server.HandleError(self.sweepSessionRevocations)
			again := func() bool {
				self.sweepLock.Lock()
				defer self.sweepLock.Unlock()
				if self.sweepPending && self.ctx.Err() == nil {
					self.sweepPending = false
					return true
				}
				self.sweepRunning = false
				return false
			}()
			if !again {
				return
			}
		}
	})
}

// Rechecks the session leases of the networks that may have had a revocation
// since the last completed sweep started (the file's header).
func (self *keyEventSubscriber) sweepSessionRevocations() {
	start := time.Now()
	settings := self.settings
	if settings == nil {
		// no window: every lease is rechecked
		settings = &KeyEventDeliverySettings{}
	}
	coveredFrom := func() time.Time {
		self.sweepLock.Lock()
		defer self.sweepLock.Unlock()
		return self.sweepCoveredFrom
	}()
	type lease struct {
		listenerId int64
		recheck    func()
	}
	networkLeases := map[server.Id][]lease{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for networkId, group := range self.sessionListeners {
			for listenerId, listener := range group.listeners {
				if listener.recheck != nil {
					networkLeases[networkId] = append(networkLeases[networkId], lease{listenerId: listenerId, recheck: listener.recheck})
				}
			}
		}
	}()

	// the key shows a revocation for its ttl; the window keeps the sweep
	// within it
	window := min(settings.SessionRevocationSweepWindow, session.SessionRevocationEventTtl/2)
	answerable := !coveredFrom.IsZero() && start.Sub(coveredFrom) < window
	unanswered := []server.Id{}
	if !answerable {
		for networkId := range networkLeases {
			unanswered = append(unanswered, networkId)
		}
	} else {
		read := self.sessionRevocationEvents
		if read == nil {
			read = session.ReadSessionRevocationEvents
		}
		batchSize := max(1, settings.SessionRevocationSweepBatchSize)
		networkIds := make([]server.Id, 0, len(networkLeases))
		for networkId := range networkLeases {
			networkIds = append(networkIds, networkId)
		}
		for i := 0; i < len(networkIds); i += batchSize {
			if self.ctx.Err() != nil {
				return
			}
			batch := networkIds[i:min(i+batchSize, len(networkIds))]
			var present []bool
			var err error
			if r := server.HandleError(func() {
				ctx, cancel := context.WithTimeout(self.ctx, settings.SessionRevocationSweepTimeout)
				defer cancel()
				present, err = read(ctx, batch)
			}); r != nil || err != nil || len(present) != len(batch) {
				unanswered = append(unanswered, batch...)
				continue
			}
			for j, networkId := range batch {
				if present[j] {
					// as the revocation's event would have
					for _, lease := range networkLeases[networkId] {
						lease.recheck()
					}
				}
			}
		}
	}

	items := []keyEventResyncItem{}
	for _, networkId := range unanswered {
		for _, lease := range networkLeases[networkId] {
			recheck := lease.recheck
			items = append(items, keyEventResyncItem{
				key: keyEventResyncKey{kind: keyEventResyncSessionLease, listenerId: lease.listenerId},
				run: func(context.Context) {
					recheck()
				},
			})
		}
	}
	self.leaseResyncs.request(self.ctx, settings.ResyncSpreadTimeout, items)

	func() {
		self.sweepLock.Lock()
		defer self.sweepLock.Unlock()
		self.sweepCoveredFrom = start
	}()
}
