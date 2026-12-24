package connect

import (
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One announcement's verify egress lease (sn/VALIDATOR.md §8). While its client
// provides for discovery, the connection's observed address is a candidate
// provider egress for `/verify` source-ip attribution: the lease is fed, then
// refreshed each EgressRefreshInterval, and only this connection's lease is
// released at its end, so overlapping H1/H3 connections keep independent
// leases. The bijection gate in the model excludes shared or ambiguous
// addresses (§8.2). While the client does not provide, no lease of the
// connection names its address, and one fed while it provided is cleared
// (owner, 2026-12-10: a client that is not a provider leaves no address data on
// the server).
//
// The run goroutine sets whether the lease is wanted from each sync round's
// read. It feeds the first lease itself, then starts the lease's worker, which
// alone feeds, refreshes and clears it from then on, so a refresh never races
// a clear. A write that fails, the first one included, is retried with the
// bounded backoff and never ends the transport: at worst the lease lapses
// after EgressTtl, which withdraws the address from attribution, as a closed
// connection does.
type connectionVerifyLease struct {
	announce     *ConnectionAnnounce
	connectionId server.Id
	ip           netip.Addr
	settings     *model.VerifySettings

	wanted atomic.Bool
	wake   chan struct{}
	// the run goroutine's: whether the worker started
	started bool

	// the run goroutine's until the worker starts, then the worker's, and the
	// run goroutine's again once the workers are joined: whether a lease may
	// be in place, after a feed that may have written it and until a clear
	// succeeds
	held              bool
	feedFailureCount  int
	clearFailureCount int
}

func newConnectionVerifyLease(
	announce *ConnectionAnnounce,
	connectionId server.Id,
	ip netip.Addr,
	settings *model.VerifySettings,
) *connectionVerifyLease {
	return &connectionVerifyLease{
		announce:     announce,
		connectionId: connectionId,
		ip:           ip,
		settings:     settings,
		wake:         make(chan struct{}, 1),
	}
}

// Sets whether the lease is wanted: whether the client provides, as the run
// goroutine read it. The first time it is wanted, the lease is fed at once, in
// the caller, and the worker that keeps it starts. Run goroutine only.
func (self *connectionVerifyLease) set(wanted bool) {
	if self.started {
		if self.wanted.Swap(wanted) != wanted {
			select {
			case self.wake <- struct{}{}:
			default:
			}
		}
		return
	}
	if !wanted {
		return
	}
	self.wanted.Store(true)
	self.feed()
	self.started = true
	self.announce.startWorker(self.run)
}

// The worker: a refresh each EgressRefreshInterval while the lease is wanted,
// a clear when it is no longer, and the retries of either. Idle while there is
// nothing to keep or clear.
func (self *connectionVerifyLease) run() {
	// the first feed made the lease held, so there is a timeout
	timeout, _ := self.timeout()
	self.announce.announceTimerArmedForTest(announceTimerVerify, timeout)
	// only this worker writes from here on. A refresh may come a sweep tick
	// late, against a lease ttl several refreshes long.
	timer := self.announce.settings.timerSweep.NewTimer(timeout)
	defer timer.Stop()
	for {
		refresh := false
		select {
		case <-self.announce.ctx.Done():
			return
		case <-timer.C:
			self.announce.announceTimerFiredForTest(announceTimerVerify)
			refresh = true
		case <-self.wake:
		}
		if !self.apply(refresh) && !refresh {
			// a change that needs no write keeps the timer as it is
			continue
		}
		if timeout, ok := self.timeout(); ok {
			self.announce.announceTimerArmedForTest(announceTimerVerify, timeout)
			timer.Reset(timeout)
		} else {
			timer.Stop()
		}
	}
}

// Feeds a wanted lease that is due or not yet held, and clears a lease no
// longer wanted. Whether it wrote.
func (self *connectionVerifyLease) apply(refresh bool) bool {
	wanted := self.wanted.Load()
	switch {
	case wanted && (refresh || !self.held):
		self.feed()
		return true
	case !wanted && self.held:
		self.clear()
		return true
	default:
		return false
	}
}

// The wait before the next write: the refresh interval while the lease is
// wanted, sooner after a failed feed; the retry of a failed clear; and none,
// false, while there is nothing to keep or clear.
func (self *connectionVerifyLease) timeout() (time.Duration, bool) {
	if self.wanted.Load() {
		timeout := self.settings.EgressRefreshInterval
		if 0 < self.feedFailureCount {
			timeout = min(timeout, self.announce.retryTimeout(self.feedFailureCount))
		}
		return timeout, true
	}
	if self.held {
		return self.announce.retryTimeout(self.clearFailureCount), true
	}
	return 0, false
}

func (self *connectionVerifyLease) feed() {
	self.held = true
	if feedErr := self.announce.recoverLiveCall(func() {
		// The lease refresh goes out with the process's other due refreshes,
		// in one batch.
		self.announce.batcher().feedVerifyEgress(self.announce.ctx, model.VerifyConnectionEgressFeed{
			ClientId:     self.announce.clientId,
			ConnectionId: self.connectionId,
			Ip:           self.ip,
			Settings:     self.settings,
		})
	}); feedErr != nil {
		self.feedFailureCount += 1
		defaultLiveFailureLog.record(liveFailureOperationVerifyEgressLease, self.feedFailureCount, feedErr)
		return
	}
	self.feedFailureCount = 0
}

func (self *connectionVerifyLease) clear() {
	if clearErr := self.announce.recoverLiveCall(func() {
		model.ClearVerifyConnectionEgress(self.announce.ctx, self.announce.clientId, self.connectionId, self.ip, self.settings)
	}); clearErr != nil {
		self.clearFailureCount += 1
		defaultLiveFailureLog.record(liveFailureOperationVerifyEgressLease, self.clearFailureCount, clearErr)
		return
	}
	self.held = false
	self.clearFailureCount = 0
	self.feedFailureCount = 0
}
