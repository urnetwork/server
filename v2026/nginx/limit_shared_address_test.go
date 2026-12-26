package nginx

// The limiter's answers to clients behind one shared address, such as a
// carrier's NAT, with main's route file values: an identity is admitted at
// least an address's burst at once, while its rate still holds it to an
// identity's sustained use; and a route zone's request past its address's
// cap of requests in flight is held under its identity's cap and the
// address's ceiling, which still bound one identity and one address.

import (
	"net/netip"
	"testing"
	"time"
)

// main's interface limits (vault services.yml, rendered into the route
// file): 450 requests a minute and a burst of 150 per address, 50 in flight;
// the identity limit at 120 a minute and a burst of 60, with an address
// ceiling of 20 addresses.
func newTestMainLimitInterface() *limitInterface {
	return newTestIdentityLimitInterface("eth1", 450, 150, 50, 120, 60, 20)
}

// main's /connect/control zone: 12000 requests a minute, a burst of 6000.
func newTestMainControlZone() *limitRouteZone {
	return newLimitRouteZone("api", &RouteRateLimitRule{Path: "/connect/control", RequestsPerMinute: 12000, Burst: 6000})
}

// An identity is admitted an address's burst at once, 151 requests, where
// identity_burst says 60: before, it was admitted 61, fewer than the address
// it replaced, and an app's start on its device's credential was refused
// part way. Its rate is the identity limit's: past the burst it is refused
// with the wait for its next token, half a second, and refills two requests
// a second. An identity_burst above the address's is kept.
func TestLimitIdentityBurstIsNeverBelowTheAddressBurst(t *testing.T) {
	limits, clock := newTestFrontLimits(t, DefaultLimitSettings())
	limitInterface := newTestMainLimitInterface()
	addr := netip.MustParseAddr("2001:db8::7")
	identity := newTestLimitIdentity(1)

	for i := range 151 {
		release, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, identity)
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("request %d of an identity's start = %s, want admitted within an address's burst of 150", i+1, outcome)
		}
		release()
	}
	_, outcome, wait := limits.acquireRequest(limitInterface, addr, nil, identity)
	if outcome != limitOutcomeIdentityRefused || wait != 500*time.Millisecond {
		t.Fatalf("request 152 = %s, wait %s, want identity after 500ms", outcome, wait)
	}
	// the rate is unchanged: 2 a second
	clock.advance(10 * time.Second)
	for i := range 20 {
		release, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, identity)
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("10 s later, request %d = %s, want 20 refilled", i+1, outcome)
		}
		release()
	}
	if _, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, identity); outcome != limitOutcomeIdentityRefused {
		t.Fatalf("10 s later, request 21 = %s, want identity: the rate is 120 a minute", outcome)
	}

	// a burst above the address's is the identity's own
	above := newTestIdentityLimitInterface("eth2", 450, 150, 50, 120, 300, 20)
	for i := range 301 {
		release, outcome, _ := limits.acquireRequest(above, addr, nil, identity)
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("identity_burst 300, request %d = %s", i+1, outcome)
		}
		release()
	}
	if _, outcome, _ := limits.acquireRequest(above, addr, nil, identity); outcome != limitOutcomeIdentityRefused {
		t.Fatalf("identity_burst 300, request 302 = %s, want identity", outcome)
	}
}

// Past its address's cap, a route zone's request with an identity is held
// under the identity's cap, net_connections, and the address's ceiling of
// requests with an identity, net_connections times the factor; it charges
// neither the identity's bucket nor the ceiling's, and its release, once
// only, frees its identity's slot. With the identity limit off, or no
// identity, it stays refused.
func TestLimitRouteOverflowIsHeldByIdentityAndCeiling(t *testing.T) {
	limits, _ := newTestFrontLimits(t, DefaultLimitSettings())
	// one in flight per address and per identity, two per address's ceiling;
	// an identity's bucket admits one request at once
	limitInterface := newTestIdentityLimitInterface("eth1", 0, 0, 1, 1, 0, 2)
	routeZone := newTestMainControlZone()
	addr := netip.MustParseAddr("192.0.2.17")
	identityA := newTestLimitIdentity(1)
	identityB := newTestLimitIdentity(2)
	identityC := newTestLimitIdentity(3)

	releasePlain, outcome, _ := limits.acquireRequest(limitInterface, addr, routeZone, identityA)
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("the first control request = %s", outcome)
	}
	if _, outcome, _ := limits.acquireRequest(limitInterface, addr, routeZone, identityA); outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("a second at the address's cap = %s, want concurrency", outcome)
	}
	releaseA, outcome := limits.acquireRouteOverflow(limitInterface, addr, identityA)
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("A past the address's cap = %s, want held under its identity", outcome)
	}
	if _, outcome := limits.acquireRouteOverflow(limitInterface, addr, identityA); outcome != limitOutcomeIdentityConcurrencyRefused {
		t.Fatalf("A twice past the cap = %s, want identity_concurrency", outcome)
	}
	releaseB, outcome := limits.acquireRouteOverflow(limitInterface, addr, identityB)
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("B beside A = %s", outcome)
	}
	if _, outcome := limits.acquireRouteOverflow(limitInterface, addr, identityC); outcome != limitOutcomeCeilingConcurrencyRefused {
		t.Fatalf("C with the ceiling full = %s, want ceiling_concurrency", outcome)
	}
	if label := limitRefusalZoneLabel(routeZone, limitOutcomeCeilingConcurrencyRefused); label != "route_api_connect_control" {
		t.Fatalf("an overflow refusal counts in zone %q, want the route's", label)
	}
	// no identity, or the identity limit off: refused as before
	if release, outcome := limits.acquireRouteOverflow(limitInterface, addr, LimitIdentity{}); release != nil || outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("no identity = %s, want concurrency", outcome)
	}
	off := newTestLimitInterface("eth2", 0, 0, 1)
	if release, outcome := limits.acquireRouteOverflow(off, addr, identityC); release != nil || outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("identity limit off = %s, want concurrency", outcome)
	}
	// a release frees one slot, once
	releaseA()
	releaseA()
	releaseC, outcome := limits.acquireRouteOverflow(limitInterface, addr, identityC)
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("C once A ended = %s", outcome)
	}
	if _, outcome := limits.acquireRouteOverflow(limitInterface, addr, newTestLimitIdentity(4)); outcome != limitOutcomeCeilingConcurrencyRefused {
		t.Fatalf("a fourth = %s, want ceiling_concurrency: a double release freed two", outcome)
	}
	releaseB()
	releaseC()
	// the overflow charged no bucket: A's bucket, one request at once, still
	// admits its request of the shared zone
	releaseShared, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, identityA)
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("A on the shared zone after its overflow = %s, want its untouched bucket", outcome)
	}
	releaseShared()
	releasePlain()

	func() {
		limits.stateLock.Lock()
		defer limits.stateLock.Unlock()
		for _, identity := range []LimitIdentity{identityA, identityB, identityC} {
			state, ok := limits.identityStates.lookupWithLock(limitIdentityKey{interfaceName: "eth1", identity: identity})
			if !ok || state.requestCount != 0 || !state.idleWithLock() {
				t.Fatalf("identity %d left with requests in flight", identity.Id[0])
			}
		}
		for _, addrState := range limits.addrStates.states {
			if !addrState.idleWithLock() {
				t.Fatalf("address %s left with requests in flight", addrState.key.addr)
			}
		}
	}()
}
