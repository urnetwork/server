package nginx

import (
	"net/netip"
	"testing"
	"time"
)

// The key lookup zone charges a bucket of its own at the interface's
// ceiling, its rate and burst, and holds its requests under a cap of its own,
// the ceiling's net_connections: a full address cap doesn't refuse a lookup,
// and lookups in flight take none of the address's room. A release frees its
// slot once, and the state is idle once everything is released. Where the
// identity limit is off, a lookup is charged to the shared zone, as before.
func TestLimitKeyLookupZoneHasTheCeilingsBucketAndCapOfItsOwn(t *testing.T) {
	limits, clock := newTestFrontLimits(t, DefaultLimitSettings())
	// an address: 60 a minute, a burst of 1 and 1 in flight; its ceiling three
	// times that: 180 a minute, a burst of 3 and 3 in flight
	limitInterface := newTestIdentityLimitInterface("eth1", 60, 1, 1, 60, 1, 3)
	zone := newLimitKeyLookupZone("api")
	if zone.name != "route_api_key" {
		t.Fatalf("zone label %q, want route_api_key", zone.name)
	}
	addr := netip.MustParseAddr("192.0.2.30")

	// the address's cap, full
	releasePlain, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, LimitIdentity{})
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("the address's request = %s, want admitted", outcome)
	}
	if _, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, LimitIdentity{}); outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("the address's second request = %s, want concurrency", outcome)
	}

	// three lookups in flight beside it, under the zone's own cap; an
	// identity passed in is not charged
	releases := []func(){}
	for i := range 3 {
		release, outcome, _ := limits.acquireRequest(limitInterface, addr, zone, newTestLimitIdentity(1))
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("lookup %d = %s, want admitted under the zone's own cap", i+1, outcome)
		}
		releases = append(releases, release)
	}
	// a fourth spends its bucket's last token, of the burst's four, and is
	// refused by the zone's cap
	if _, outcome, wait := limits.acquireRequest(limitInterface, addr, zone, LimitIdentity{}); outcome != limitOutcomeConcurrencyRefused || wait != 0 {
		t.Fatalf("lookup 4 = %s, wait %s, want concurrency with no wait", outcome, wait)
	}
	// a double release frees one slot; the bucket, empty, refuses the next
	// with the wait for one token at 180 a minute
	releases[0]()
	releases[0]()
	_, outcome, wait := limits.acquireRequest(limitInterface, addr, zone, LimitIdentity{})
	if outcome != limitOutcomeRouteRefused || wait <= 0 || time.Second/3+time.Millisecond < wait {
		t.Fatalf("lookup 5 = %s, wait %s, want route with a wait of a third of a second", outcome, wait)
	}
	clock.advance(wait)
	release, outcome, _ := limits.acquireRequest(limitInterface, addr, zone, LimitIdentity{})
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("lookup 6, a token later = %s, want admitted in the slot freed once", outcome)
	}
	clock.advance(time.Second)
	if _, outcome, _ := limits.acquireRequest(limitInterface, addr, zone, LimitIdentity{}); outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("lookup 7 = %s, want concurrency: a double release freed two", outcome)
	}
	releases = append(releases[1:], release)

	func() {
		limits.stateLock.Lock()
		defer limits.stateLock.Unlock()
		addrState, ok := limits.addrStates.lookupWithLock(limitAddrKey{interfaceName: "eth1", addr: addr})
		if !ok || addrState.requestCount != 1 || addrState.keyLookupRequestCount != 3 || addrState.identityRequestCount != 0 {
			t.Fatalf("the address's counts in flight, want 1 under its cap, 3 under the zone's and none under the ceiling's")
		}
	}()
	if limits.identityStateCount() != 0 {
		t.Fatalf("a lookup created identity state")
	}

	for _, release := range releases {
		release()
	}
	releasePlain()
	func() {
		limits.stateLock.Lock()
		defer limits.stateLock.Unlock()
		for _, addrState := range limits.addrStates.states {
			if !addrState.idleWithLock() {
				t.Fatalf("address %s left with requests in flight", addrState.key.addr)
			}
		}
	}()

	// the identity limit off: the shared zone's bucket, a burst of 1, and its
	// cap of 1
	offInterface := newTestLimitInterface("eth2", 60, 1, 1)
	releaseOff, outcome, _ := limits.acquireRequest(offInterface, addr, zone, LimitIdentity{})
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("a lookup with the identity limit off = %s, want admitted", outcome)
	}
	if _, outcome, _ := limits.acquireRequest(offInterface, addr, nil, LimitIdentity{}); outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("a request beside it = %s, want concurrency: the lookup held the address's cap", outcome)
	}
	if _, outcome, _ := limits.acquireRequest(offInterface, addr, zone, LimitIdentity{}); outcome != limitOutcomeRequestRefused {
		t.Fatalf("a third = %s, want request: the shared zone's bucket", outcome)
	}
	releaseOff()
}
