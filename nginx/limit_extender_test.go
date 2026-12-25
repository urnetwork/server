package nginx

// The limits of a known extender's address (LimitSettings.KnownExtender), which
// carries many people's traffic: every limit of one address is
// ExtenderLimitFanOut times as high for it, and nothing else changes. With
// main's route file values where the numbers matter (limit_shared_address_test.go).

import (
	"net/http"
	"net/netip"
	"testing"
	"time"
)

var (
	testExtenderAddr  = netip.MustParseAddr("192.0.2.10")
	testNeighborAddr  = netip.MustParseAddr("192.0.2.11")
	testExtenderAddr6 = netip.MustParseAddr("2001:db8:80::10")
)

// Limit settings that know the test's extenders while known is true.
func testExtenderLimitSettings(known *bool) *LimitSettings {
	settings := DefaultLimitSettings()
	settings.KnownExtender = func(addr netip.Addr) bool {
		return *known && (addr == testExtenderAddr || addr == testExtenderAddr6)
	}
	return settings
}

// Acquires until refused, releasing nothing, and returns how many were admitted
// and the refusal.
func testAdmittedUntilRefused(limit int, acquire func() (func(), limitOutcome)) (int, limitOutcome, []func()) {
	releases := []func(){}
	for range limit {
		release, outcome := acquire()
		if outcome != limitOutcomeAdmitted {
			return len(releases), outcome, releases
		}
		releases = append(releases, release)
	}
	return len(releases), limitOutcomeAdmitted, releases
}

// The 51st person behind one extender's address could not open a QUIC
// connection to the front, whatever connect's own admission allowed. Now the
// address has 20 times the cap, 1,000 a class, and the next is refused; its
// neighbor still has 50.
func TestLimitExtenderQuicConnections(t *testing.T) {
	known := true
	limits, _ := newTestFrontLimits(t, testExtenderLimitSettings(&known))
	limitInterface := newTestMainLimitInterface()
	for _, c := range []struct {
		addr netip.Addr
		want int
	}{
		{addr: testExtenderAddr, want: 1000},
		{addr: testExtenderAddr6, want: 1000},
		{addr: testNeighborAddr, want: 50},
	} {
		for _, quicClass := range []limitQuicClass{limitQuicClassConnect, limitQuicClassApi} {
			admitted, outcome, _ := testAdmittedUntilRefused(2000, func() (func(), limitOutcome) {
				return limits.acquireQuicConnection(limitInterface, c.addr, quicClass)
			})
			if admitted != c.want || outcome != limitOutcomeQuicRefused {
				t.Errorf("%s, class %d: %d connections, then %s; want %d, then quic", c.addr, quicClass, admitted, outcome, c.want)
			}
		}
	}
}

// The requests of an extender's address that name no identity: 20 times the
// burst at once, 20 times the rate after it, and 20 times as many in flight.
// A route zone's budget grows the same way.
func TestLimitExtenderRequests(t *testing.T) {
	known := true
	limits, clock := newTestFrontLimits(t, testExtenderLimitSettings(&known))
	limitInterface := newTestMainLimitInterface()
	routeZone := newLimitRouteZone("api", &RouteRateLimitRule{Path: "/slow", RequestsPerMinute: 60, Burst: 4})
	for _, c := range []struct {
		what   string
		addr   netip.Addr
		zone   *limitRouteZone
		burst  int
		second int
		want   limitOutcome
	}{
		{what: "an extender, shared zone", addr: testExtenderAddr, burst: 20*150 + 1, second: 20 * 450 / 60, want: limitOutcomeRequestRefused},
		{what: "a neighbor, shared zone", addr: testNeighborAddr, burst: 151, second: 7, want: limitOutcomeRequestRefused},
		{what: "an extender, route zone", addr: testExtenderAddr, zone: routeZone, burst: 20*4 + 1, second: 20, want: limitOutcomeRouteRefused},
		{what: "a neighbor, route zone", addr: testNeighborAddr, zone: routeZone, burst: 5, second: 1, want: limitOutcomeRouteRefused},
	} {
		acquire := func() (func(), limitOutcome) {
			release, outcome, _ := limits.acquireRequest(limitInterface, c.addr, c.zone, LimitIdentity{})
			if outcome == limitOutcomeAdmitted {
				release()
			}
			return release, outcome
		}
		if admitted, outcome, _ := testAdmittedUntilRefused(10000, acquire); admitted != c.burst || outcome != c.want {
			t.Errorf("%s: %d at once, then %s; want %d, then %s", c.what, admitted, outcome, c.burst, c.want)
		}
		clock.advance(time.Second)
		if admitted, outcome, _ := testAdmittedUntilRefused(10000, acquire); admitted != c.second || outcome != c.want {
			t.Errorf("%s: %d a second later, then %s; want %d, then %s", c.what, admitted, outcome, c.second, c.want)
		}
	}

	limits, _ = newTestFrontLimits(t, testExtenderLimitSettings(&known))
	for addr, want := range map[netip.Addr]int{testExtenderAddr: 1000, testNeighborAddr: 50} {
		admitted, outcome, _ := testAdmittedUntilRefused(2000, func() (func(), limitOutcome) {
			release, outcome, _ := limits.acquireRequest(limitInterface, addr, nil, LimitIdentity{})
			return release, outcome
		})
		if admitted != want || outcome != limitOutcomeConcurrencyRefused {
			t.Errorf("%s: %d in flight, then %s; want %d, then concurrency", addr, admitted, outcome, want)
		}
	}
}

// One client has the same limits behind an extender as anywhere: 151 requests at
// once and 50 in flight. The identities' ceiling of an address is the larger of
// the two factors, not their product.
func TestLimitExtenderLeavesAnIdentityItsOwnLimits(t *testing.T) {
	known := true
	limits, _ := newTestFrontLimits(t, testExtenderLimitSettings(&known))
	limitInterface := newTestMainLimitInterface()
	admitted, outcome, _ := testAdmittedUntilRefused(1000, func() (func(), limitOutcome) {
		release, outcome, _ := limits.acquireRequest(limitInterface, testExtenderAddr, nil, newTestLimitIdentity(1))
		if outcome == limitOutcomeAdmitted {
			release()
		}
		return release, outcome
	})
	if admitted != 151 || outcome != limitOutcomeIdentityRefused {
		t.Errorf("one identity: %d at once, then %s; want 151, then identity", admitted, outcome)
	}
	admitted, outcome, _ = testAdmittedUntilRefused(1000, func() (func(), limitOutcome) {
		release, outcome, _ := limits.acquireRequest(limitInterface, testExtenderAddr, nil, newTestLimitIdentity(2))
		return release, outcome
	})
	if admitted != 50 || outcome != limitOutcomeIdentityConcurrencyRefused {
		t.Errorf("one identity: %d in flight, then %s; want 50, then identity_concurrency", admitted, outcome)
	}

	for fanOut, want := range map[int]int{2: 20, 20: 20, 30: 30} {
		routeInterface := &RouteInterface{Name: "eth1", RateLimit: &RouteRateLimit{
			RequestsPerMinute: 450, Burst: 150, NetConnections: 50,
			IdentityRequestsPerMinute: 120, IdentityBurst: 60, IdentityAddressFactor: 20,
		}}
		extender := newLimitInterface(routeInterface, fanOut).extender
		if extender.ceilingBurst != want*150 || extender.ceilingNetConnections != want*50 || extender.ceilingMilliRequestsPerSecond != float64(want)*7500 {
			t.Errorf("fan-out %d: ceiling %v/%d/%d, want %d addresses'", fanOut, extender.ceilingMilliRequestsPerSecond, extender.ceilingBurst, extender.ceilingNetConnections, want)
		}
	}
}

// The fan-out is the setting's: another value is another cap, and one, or no
// lookup, leaves an extender's address the ordinary limits. An excluded address
// is exempt whether or not it is an extender's.
func TestLimitExtenderFanOutIsTheSettings(t *testing.T) {
	known := true
	routeInterface := &RouteInterface{Name: "eth1", RateLimit: &RouteRateLimit{NetConnections: 2, ExcludeSubnets: []string{}}}
	for _, c := range []struct {
		fanOut   int
		noLookup bool
		want     int
	}{
		{fanOut: 3, want: 6},
		{fanOut: 7, want: 14},
		{fanOut: 1, want: 2},
		{fanOut: 0, want: 2},
		{fanOut: 3, noLookup: true, want: 2},
	} {
		settings := testExtenderLimitSettings(&known)
		if c.noLookup {
			settings.KnownExtender = nil
		}
		limits, _ := newTestFrontLimits(t, settings)
		limitInterface := newLimitInterface(routeInterface, c.fanOut)
		admitted, outcome, _ := testAdmittedUntilRefused(100, func() (func(), limitOutcome) {
			return limits.acquireQuicConnection(limitInterface, testExtenderAddr, limitQuicClassConnect)
		})
		if admitted != c.want || outcome != limitOutcomeQuicRefused {
			t.Errorf("fan-out %d, no lookup %t: %d connections, then %s; want %d, then quic", c.fanOut, c.noLookup, admitted, outcome, c.want)
		}
	}
	if fanOut := DefaultLimitSettings().ExtenderLimitFanOut; fanOut != 20 {
		t.Errorf("default fan-out %d, want 20", fanOut)
	}

	limits, _ := newTestFrontLimits(t, testExtenderLimitSettings(&known))
	excluding := newTestLimitInterface("eth1", 1, 0, 1, "192.0.2.0/24")
	if admitted, outcome, _ := testAdmittedUntilRefused(100, func() (func(), limitOutcome) {
		return limits.acquireQuicConnection(excluding, testExtenderAddr, limitQuicClassConnect)
	}); admitted != 100 {
		t.Errorf("an excluded extender: %d connections, then %s; want no limit", admitted, outcome)
	}
}

// An address that stops being a known extender's has the ordinary limits from
// its next request. What it still has in flight counts against them, and it
// waits no longer for its bucket than an ordinary address that emptied one. An
// address that becomes an extender's has the higher limits as soon.
func TestLimitExtenderWithdrawnIsAnOrdinaryAddressAtOnce(t *testing.T) {
	known := true
	limits, clock := newTestFrontLimits(t, testExtenderLimitSettings(&known))
	// a request a second, a burst of one, two in flight; times 20
	limitInterface := newTestLimitInterface("eth1", 60, 1, 2)
	request := func() (func(), limitOutcome, time.Duration) {
		return limits.acquireRequest(limitInterface, testExtenderAddr, nil, LimitIdentity{})
	}
	releases := []func(){}
	for i := range 21 {
		release, outcome, _ := request()
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("request %d of the extender = %s", i+1, outcome)
		}
		releases = append(releases, release)
	}
	connections := []func(){}
	for i := range 3 {
		release, outcome := limits.acquireQuicConnection(limitInterface, testExtenderAddr, limitQuicClassConnect)
		if outcome != limitOutcomeAdmitted {
			t.Fatalf("connection %d of the extender = %s", i+1, outcome)
		}
		connections = append(connections, release)
	}

	known = false
	if _, outcome, wait := request(); outcome != limitOutcomeRequestRefused || wait != time.Second {
		t.Fatalf("once withdrawn = %s, wait %s; want request after 1s", outcome, wait)
	}
	if _, outcome := limits.acquireQuicConnection(limitInterface, testExtenderAddr, limitQuicClassConnect); outcome != limitOutcomeQuicRefused {
		t.Fatalf("a connection once withdrawn = %s, want quic", outcome)
	}
	clock.advance(time.Second)
	if _, outcome, _ := request(); outcome != limitOutcomeConcurrencyRefused {
		t.Fatalf("with 21 in flight = %s, want concurrency", outcome)
	}
	for _, release := range releases[:20] {
		release()
	}
	for _, release := range connections[:2] {
		release()
	}
	clock.advance(time.Second)
	release, outcome, _ := request()
	if outcome != limitOutcomeAdmitted {
		t.Fatalf("with one in flight = %s, want admitted", outcome)
	}
	release()
	if _, outcome := limits.acquireQuicConnection(limitInterface, testExtenderAddr, limitQuicClassConnect); outcome != limitOutcomeAdmitted {
		t.Fatalf("a connection beside one = %s, want admitted", outcome)
	}

	known = true
	for i := range 10 {
		if _, outcome, _ := request(); outcome != limitOutcomeAdmitted {
			t.Fatalf("request %d once an extender again = %s", i+1, outcome)
		}
	}
}

// Through the front: an extender's address is answered past an ordinary
// address's limit, and its refusals, of requests and of QUIC connections, are
// counted in a rate class of their own.
func TestFrontCountsAnExtendersRefusalsApart(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestRateLimit(t, routeTable, "eth1", 1, 1, 2)
	known := true
	settings := testFrontSettings()
	settings.Limit.KnownExtender = testExtenderLimitSettings(&known).KnownExtender
	settings.Limit.ExtenderLimitFanOut = 3
	testFront := newTestFront(t, routeTable, settings)
	https := testFront.front.HttpsHandler("eth1")
	for _, c := range []struct {
		addr            netip.Addr
		wantAnswered    int
		wantConnections int
	}{
		{addr: testExtenderAddr, wantAnswered: 4, wantConnections: 6},
		{addr: testNeighborAddr, wantAnswered: 2, wantConnections: 2},
	} {
		answered := 0
		for range 6 {
			response := serveTestRequest(https, newTestRequestFrom(netip.AddrPortFrom(c.addr, 1000).String(), "GET", "api.service.example", "/v1", true))
			if response.Code == http.StatusOK {
				answered += 1
			} else if response.Code != http.StatusTooManyRequests {
				t.Fatalf("%s: answered %d", c.addr, response.Code)
			}
		}
		if answered != c.wantAnswered {
			t.Errorf("%s: %d of 6 answered, want %d", c.addr, answered, c.wantAnswered)
		}
		connections := 0
		for range 8 {
			if _, ok := testFront.front.AcquireQuicConnection("eth1", c.addr, NameClassConnect); ok {
				connections += 1
			}
		}
		if connections != c.wantConnections {
			t.Errorf("%s: %d of 8 QUIC connections, want %d", c.addr, connections, c.wantConnections)
		}
	}
	for _, c := range []struct {
		limit     string
		nameClass string
		rateClass string
		want      float64
	}{
		{limit: "request", nameClass: "api", rateClass: limitRateClassExtender, want: 2},
		{limit: "request", nameClass: "api", rateClass: limitRateClassDefault, want: 4},
		{limit: "quic", nameClass: "connect", rateClass: limitRateClassExtender, want: 2},
		{limit: "quic", nameClass: "connect", rateClass: limitRateClassDefault, want: 6},
	} {
		if count := testCounterValue(t, testFront.metrics.limitRefusals.WithLabelValues(c.limit, limitDefaultZone, c.nameClass, c.rateClass)); count != c.want {
			t.Errorf("%v %s refusals of class %s, want %v", count, c.limit, c.rateClass, c.want)
		}
	}
}
