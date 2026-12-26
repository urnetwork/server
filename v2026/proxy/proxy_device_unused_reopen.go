package proxy

// Cold opens of a proxy whose recent devices relayed nothing.
//
// An open that finds no live device builds one: the proxy's configuration and
// identity reads, a hosted session, the window's client registrations and
// contracts, about 150 database acquires and five registrations in all. A
// client that opens a proxy again and again and never relays a byte through
// it gets a new device each time the last one has closed unused
// (ProxyDeviceSettings.ProxyDeviceUnusedIdleTimeout), and pays none of that
// cost itself. On 2026-12-07 such repeated cold opens of hosted proxies built
// 60 to 70 devices a second on top of the usual 50, and about 70% of them
// closed having relayed nothing.
//
// Once a proxy's last UnusedReopenSettings.Limit devices in a row have closed
// idle without carrying user traffic, an open from a client that would build
// a device (an HTTP request, a SOCKS sign-in or CONNECT, the control api's
// warmup) is refused at once: no device, no registration, no database read or
// write past the admission the open already made. The refusal asks the
// client to retry in RetryAfter, and a retry that comes from then until
// RetryWindow later builds the device: a client that wants the proxy gets it
// within RetryAfter. So does any open once ProbeAfter has passed since the
// proxy's last unused close, doubled for each further unused close up to
// MaxProbeAfter, so a client that never retries waits at most that long. An
// open that comes on a schedule, spaced wider than the retry window, gets a
// device once each probe interval instead of on every open.
//
// Any user traffic through a device of the proxy forgets its record, so a
// proxy in use is never refused. Opens of a live device are never refused,
// and keep holding it (ProxyDevice.noteOpen). The record is in process, kept
// for the proxy's id only after an admitted open's device closed, so a caller
// without the proxy's signed credentials, or outside its ip lock, can neither
// make nor spend it. A WireGuard session's first packet and a device-rpc
// session's attach are traffic, and the process's own opens (a replacement's
// pre-warm, a flow trace) are not a client's: none of them is refused. A
// refused HTTP or SOCKS request counts once, as its one admission outcome
// with the reason unused_reopen (admission_outcome.go): refused for HTTP,
// which answers it at once, and dial_failed for SOCKS, which dials once.

import (
	"container/list"
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How a manager holds the cold opens of proxies whose devices relayed nothing.
// A nonpositive Limit, RetryAfter or ProbeAfter holds none.
type UnusedReopenSettings struct {
	// After this many devices of a proxy in a row closed idle without
	// carrying user traffic, its client opens that would build a device are
	// refused, but for retries and probes.
	Limit int
	// The refusal asks the client to retry in this long; a retry sooner is
	// refused too, and does not move the refusal.
	RetryAfter time.Duration
	// A retry from RetryAfter until this long after it is admitted. A later
	// open is refused again, as a new refusal.
	RetryWindow time.Duration
	// An open is admitted this long after the proxy's last unused close,
	// doubled for each unused close past Limit, up to MaxProbeAfter.
	ProbeAfter    time.Duration
	MaxProbeAfter time.Duration
	// A proxy with no unused close for this long is forgotten. Longer than
	// MaxProbeAfter.
	Memory time.Duration
	// The most proxies remembered. Past it, a proxy not yet remembered is not
	// held. Nonpositive is unbounded.
	MaxEntries int
}

// Two devices in a row: one unused device is a client that connected and
// left; two is a pattern. Thirty seconds and the two minutes after are a
// person's retry, or a client's retry with backoff. Fifteen minutes to an
// hour bounds the wait of a client that never retries, while the opens it
// refuses come from schedules spaced at least that wide: on 2026-12-07 the
// repeated cold opens of each such proxy came 15 to 130 minutes apart (median
// about 45), and opens within such a run about eight minutes apart.
func DefaultUnusedReopenSettings() UnusedReopenSettings {
	return UnusedReopenSettings{
		Limit:         2,
		RetryAfter:    30 * time.Second,
		RetryWindow:   2 * time.Minute,
		ProbeAfter:    15 * time.Minute,
		MaxProbeAfter: time.Hour,
		Memory:        6 * time.Hour,
		MaxEntries:    256 * 1024,
	}
}

// The probe interval of a proxy with unusedCount unused closes in a row, at
// least Limit.
func (self UnusedReopenSettings) probeAfter(unusedCount int) time.Duration {
	probeAfter := self.ProbeAfter
	for range unusedCount - self.Limit {
		if self.MaxProbeAfter <= probeAfter {
			break
		}
		probeAfter *= 2
	}
	return max(self.ProbeAfter, min(probeAfter, self.MaxProbeAfter))
}

// Saturates a proxy's count, which only lengthens its probe interval.
const unusedReopenMaxCount = 1 << 16

// The open paths a held proxy refuses: a client's opens that may build a
// device and relay nothing.
func unusedReopenHeldPath(path string) bool {
	switch path {
	case proxyDevicePathHttp, proxyDevicePathSocks, proxyDevicePathSocksSignIn, proxyDevicePathWarmup:
		return true
	default:
		return false
	}
}

// A cold open refused because the proxy's last devices relayed nothing. The
// text has no "refused" in it, so SOCKS answers it as host unreachable, as it
// does a device with no route; HTTP answers it 502 (server.go).
type proxyDeviceUnusedReopenRefusal struct {
	unusedCount int
	retryAfter  time.Duration
}

func (self *proxyDeviceUnusedReopenRefusal) Error() string {
	return fmt.Sprintf(
		"Proxy device not opened: the proxy's last %d devices relayed no traffic. Retry in %ds.",
		self.unusedCount,
		self.retryAfterSeconds(),
	)
}

// Whole seconds, at least one.
func (self *proxyDeviceUnusedReopenRefusal) retryAfterSeconds() int {
	return max(1, int((self.retryAfter+time.Second-1)/time.Second))
}

// One proxy's record.
type unusedReopenEntry struct {
	// position in close order, oldest first
	position *list.Element
	// devices in a row closed idle without carrying user traffic
	unusedCount int
	// the last of them
	lastUnusedClose time.Time
	// the refusal a retry answers; zero when none waits
	refusedAt time.Time
}

// The records of a manager's proxies. Nil holds nothing. Its lock is taken
// under a proxy's pdState.StateLock and takes no other.
type unusedReopens struct {
	settings UnusedReopenSettings

	stateLock  sync.Mutex
	entries    map[server.Id]*unusedReopenEntry
	closeOrder list.List
}

func newUnusedReopens(settings UnusedReopenSettings) *unusedReopens {
	if settings.Limit <= 0 || settings.RetryAfter <= 0 || settings.ProbeAfter <= 0 {
		return nil
	}
	return &unusedReopens{
		settings: settings,
		entries:  map[server.Id]*unusedReopenEntry{},
	}
}

// Nil admits an open of the proxy on the path that would build a device;
// else the refusal. The caller holds the proxy's pdState.StateLock, has
// admitted the caller, and found no live device and no construction.
func (self *unusedReopens) admit(proxyId server.Id, path string, now time.Time) error {
	if self == nil || !unusedReopenHeldPath(path) {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry := self.currentWithLock(proxyId, now)
	if entry == nil || entry.unusedCount < self.settings.Limit {
		return nil
	}
	sinceUnusedClose := now.Sub(entry.lastUnusedClose)
	if self.settings.probeAfter(entry.unusedCount) <= sinceUnusedClose {
		entry.refusedAt = time.Time{}
		return nil
	}
	if !entry.refusedAt.IsZero() {
		sinceRefusal := now.Sub(entry.refusedAt)
		if sinceRefusal < self.settings.RetryAfter {
			return &proxyDeviceUnusedReopenRefusal{
				unusedCount: entry.unusedCount,
				retryAfter:  self.settings.RetryAfter - sinceRefusal,
			}
		}
		if sinceRefusal <= self.settings.RetryAfter+self.settings.RetryWindow {
			entry.refusedAt = time.Time{}
			return nil
		}
	}
	entry.refusedAt = now
	return &proxyDeviceUnusedReopenRefusal{
		unusedCount: entry.unusedCount,
		retryAfter:  self.settings.RetryAfter,
	}
}

// Records that a device of the proxy closed idle without carrying user
// traffic.
func (self *unusedReopens) closedUnused(proxyId server.Id, now time.Time) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	// Close times are sampled before the lock. Keep the queue ordered
	// even when another close acquired the lock first.
	if newest := self.closeOrder.Back(); newest != nil {
		last := self.entries[newest.Value.(server.Id)].lastUnusedClose
		if now.Before(last) {
			now = last
		}
	}
	entry := self.currentWithLock(proxyId, now)
	if entry == nil {
		// Each expired record leaves the queue once. Even at capacity a
		// rejected insert only needs to check the oldest fresh record.
		for oldest := self.closeOrder.Front(); oldest != nil; oldest = self.closeOrder.Front() {
			if self.currentWithLock(oldest.Value.(server.Id), now) != nil {
				break
			}
		}
		if 0 < self.settings.MaxEntries && self.settings.MaxEntries <= len(self.entries) {
			return
		}
		entry = &unusedReopenEntry{position: self.closeOrder.PushBack(proxyId)}
		self.entries[proxyId] = entry
	} else {
		self.closeOrder.MoveToBack(entry.position)
	}
	entry.unusedCount = min(entry.unusedCount+1, unusedReopenMaxCount)
	entry.lastUnusedClose = now
}

// Forgets the proxy's record: a device of it carried user traffic.
func (self *unusedReopens) carriedTraffic(proxyId server.Id) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.forgetWithLock(proxyId)
}

// The map and close order always contain the same proxies.
func (self *unusedReopens) forgetWithLock(proxyId server.Id) {
	if entry := self.entries[proxyId]; entry != nil {
		self.closeOrder.Remove(entry.position)
		delete(self.entries, proxyId)
	}
}

// Expire before reading or incrementing the count, including below the limit.
func (self *unusedReopens) currentWithLock(proxyId server.Id, now time.Time) *unusedReopenEntry {
	entry := self.entries[proxyId]
	if entry != nil && 0 < self.settings.Memory && self.settings.Memory <= now.Sub(entry.lastUnusedClose) {
		self.forgetWithLock(proxyId)
		return nil
	}
	return entry
}

// The number of proxies remembered.
func (self *unusedReopens) len() int {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.entries)
}
