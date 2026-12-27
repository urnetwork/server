package edgeplacement

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const testLocalHost = "test-edge-1"

// The local host's two preferable addresses.
var testLocalIpv4s = []netip.Addr{
	netip.MustParseAddr("192.0.2.1"),
	netip.MustParseAddr("192.0.2.101"),
}

// An address of the local host that its lb does not split by port.
var testLocalUnsplitIpv4 = netip.MustParseAddr("198.51.100.1")

// Four edges. The local host has two preferable addresses, of very different
// DNS weights, and one its lb does not split; every other host has one.
func testLocalInventory() *server.ServicesLbInventory {
	return &server.ServicesLbInventory{
		Domain: "space.example",
		Interfaces: map[string][]server.ServicesLbInterface{
			"test-edge-1": {
				{Interface: "eth0", Ipv4: "192.0.2.1", Ipv6: "2001:db8::1", DnsWeight: 150},
				{Interface: "eth1", Ipv4: "192.0.2.101", DnsWeight: 10},
				{Interface: "eth2", Ipv4: "198.51.100.1", DnsWeight: 10},
			},
			"test-edge-2": {
				{Interface: "eth0", Ipv4: "192.0.2.2", DnsWeight: 100},
			},
			"test-edge-3": {
				{Interface: "eth0", Ipv4: "192.0.2.3", DnsWeight: 100},
			},
			"test-edge-4": {
				{Interface: "eth0", Ipv4: "192.0.2.4", DnsWeight: 100},
			},
		},
		MoveWeights:              map[string]float64{},
		PortHashSources:          []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		ConnectRateLimitExcludes: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("2001:db8::/32")},
	}
}

// Every address of the local host, on its own interfaces.
func testLocalOwnIps() map[netip.Addr]bool {
	return map[netip.Addr]bool{
		netip.MustParseAddr("127.0.0.1"):    true,
		testLocalIpv4s[0]:                   true,
		testLocalIpv4s[1]:                   true,
		testLocalUnsplitIpv4:                true,
		netip.MustParseAddr("2001:db8::1"):  true,
		netip.MustParseAddr("203.0.113.77"): true,
	}
}

// Four equal hosts, each at the fleet mean of 1000 residents per core, so every
// one has headroom below the band edge of 1100.
func newTestLocalStore(nodeTime time.Time) *testPlacementStore {
	return &testPlacementStore{
		loadRecords: []*model.ConnectMoveLoad{
			testPlacementLoad("test-edge-1", 100000, 100, 0.5, nodeTime),
			testPlacementLoad("test-edge-2", 100000, 100, 0.5, nodeTime),
			testPlacementLoad("test-edge-3", 100000, 100, 0.5, nodeTime),
			testPlacementLoad("test-edge-4", 100000, 100, 0.5, nodeTime),
		},
		nodeTime:      nodeTime,
		controlFields: map[string]string{},
		edgeInventory: testLocalInventory(),
		ownIps:        testLocalOwnIps(),
	}
}

func testLocalSettings() *EdgePlacementSettings {
	settings := DefaultEdgePlacementSettings()
	settings.LocalHost = testLocalHost
	return settings
}

// A placement over the store with one pass of its loop done.
func newTestLocalPlacement(
	t *testing.T,
	settings *EdgePlacementSettings,
	store *testPlacementStore,
	clock *testPlacementClock,
	random placementRandom,
) *EdgePlacement {
	t.Helper()
	placement := newEdgePlacementWithStore(context.Background(), settings, store, random, clock.Now)
	t.Cleanup(placement.Close)
	placement.tick()
	return placement
}

const testLocalPlatformHost = "connect.space.example"
const testLocalApiHost = "api.space.example"

// What `count` placements answered, by address.
func countTestTargets(placement *EdgePlacement, count int) map[netip.Addr]int {
	counts := map[netip.Addr]int{}
	for range count {
		for _, targetIp := range placement.PlatformPlacementTargets(testLocalPlatformHost) {
			counts[targetIp] += 1
		}
	}
	return counts
}

// Every arrival of a process on an edge within the band is placed on that edge,
// spread evenly over the host's preferable addresses whatever their DNS
// weights, and never on an address whose flows its lb does not split by port.
func TestEdgePlacementPrefersItsOwnHost(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	// a fixed seed, so the counts are the same on every run
	placement := newTestLocalPlacement(t, testLocalSettings(), newTestLocalStore(clock.Now()), clock, rand.New(rand.NewPCG(11, 12)))
	localBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken))
	placedBefore := testutil.ToFloat64(placementsCounter.WithLabelValues(testLocalHost))
	count := 10000
	counts := countTestTargets(placement, count)
	if len(counts) != 2 || counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] != count {
		t.Fatalf("placements = %v, want all %d on the local host's preferable addresses", counts, count)
	}
	for _, localIpv4 := range testLocalIpv4s {
		if share := float64(counts[localIpv4]) / float64(count); share < 0.48 || 0.52 < share {
			t.Errorf("%s took %.3f of the local placements, want an even half", localIpv4, share)
		}
	}
	if got := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken)) - localBefore; got != float64(count) {
		t.Errorf("counted %v local placements, want %d", got, count)
	}
	if got := testutil.ToFloat64(placementsCounter.WithLabelValues(testLocalHost)) - placedBefore; got != float64(count) {
		t.Errorf("counted %v placements on the local host, want %d", got, count)
	}
}

// The preference gives way to the balance. At the band's upper edge the local
// host's arrivals are drawn over the fleet by headroom, so it takes none; once
// it is back below, it takes them again. The preference never makes its host
// busier than the band allows.
func TestEdgePlacementLocalGivesWayAtTheBandEdge(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	// the mean is 1000 residents per core, so the band edge is 1100 and the
	// local host is exactly on it
	store.loadRecords = []*model.ConnectMoveLoad{
		testPlacementLoad("test-edge-1", 110000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-2", 80000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-3", 100000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-4", 110000, 100, 0.5, clock.Now()),
	}
	placement := newTestLocalPlacement(t, testLocalSettings(), store, clock, rand.New(rand.NewPCG(13, 14)))
	bandBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalBand))
	count := 10000
	counts := countTestTargets(placement, count)
	edge2, edge3 := netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.3")
	if counts[edge2]+counts[edge3] != count {
		t.Fatalf("placements = %v, want all %d on the hosts with headroom", counts, count)
	}
	// headroom 30k and 10k
	if share := float64(counts[edge2]) / float64(count); share < 0.73 || 0.77 < share {
		t.Errorf("test-edge-2 took %.3f, want its headroom's share 0.75", share)
	}
	if got := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalBand)) - bandBefore; got != float64(count) {
		t.Errorf("counted %v dials past the band, want %d", got, count)
	}

	store.loadRecords[0].Residents = 100000
	placement.tick()
	if counts := countTestTargets(placement, 100); counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] != 100 {
		t.Fatalf("placements = %v once the local host is below the band edge, want all local", counts)
	}
}

// Over the last part of the band the local host takes a share of its arrivals
// in proportion to the headroom left, and the rest are drawn over the fleet and
// counted as the band's; a placement without a taper takes them all up to the
// edge.
func TestEdgePlacementLocalTapersBelowTheBandEdge(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	// the mean is 1000 residents per core and the band edge 1100: the local
	// host has 500 residents of headroom, and the taper is 2000
	store.loadRecords = []*model.ConnectMoveLoad{
		testPlacementLoad("test-edge-1", 109500, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-2", 80500, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-3", 105000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-4", 105000, 100, 0.5, clock.Now()),
	}
	settings := testLocalSettings()
	settings.LocalTaper = 0.02
	placement := newTestLocalPlacement(t, settings, store, clock, rand.New(rand.NewPCG(33, 34)))
	takenBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken))
	bandBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalBand))
	count := 10000
	countTestTargets(placement, count)
	taken := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken)) - takenBefore
	band := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalBand)) - bandBefore
	if taken+band != float64(count) {
		t.Fatalf("counted %v local and %v band, want %d in all", taken, band, count)
	}
	if share := taken / float64(count); share < 0.23 || 0.27 < share {
		t.Errorf("the local host took %.3f of its arrivals, want a quarter: 500 of the taper's 2000", share)
	}

	settings = testLocalSettings()
	settings.LocalTaper = 0
	untapered := newTestLocalPlacement(t, settings, store, clock, rand.New(rand.NewPCG(35, 36)))
	if counts := countTestTargets(untapered, 500); counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] != 500 {
		t.Errorf("without a taper, placements = %v, want all local", counts)
	}
	// the same mean, with the local host on the edge and past it
	for _, residents := range []int{110000, 112000} {
		store.loadRecords[0].Residents = residents
		store.loadRecords[1].Residents = 190000 - residents
		untapered.tick()
		if counts := countTestTargets(untapered, 500); 0 < counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] {
			t.Errorf("without a taper, placements with %d local residents = %v, want none local", residents, counts)
		}
	}
}

// The local host takes no arrivals of its own while its CPU is at the ceiling
// or unmeasured, while it is evacuating, once its load record is stale, or
// while the operator turns the preference off; each is counted by its reason,
// and the arrivals are drawn as every other process's are.
func TestEdgePlacementLocalReasons(t *testing.T) {
	for _, c := range []struct {
		name    string
		apply   func(store *testPlacementStore, clock *testPlacementClock)
		outcome string
		// the arrivals may still be drawn onto the local host
		drawn bool
	}{
		{
			name: "at the cpu ceiling",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.loadRecords[0].HostCpuBusy = 0.8
			},
			outcome: placementLocalCpu,
		},
		{
			name: "cpu unmeasured",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.loadRecords[0].HostCpuBusy = model.ConnectMoveLoadCpuUnknown
			},
			outcome: placementLocalCpu,
		},
		{
			name: "evacuating",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.controlFields[model.ConnectMoveControlFieldEvacuateHosts] = testLocalHost
			},
			outcome: placementLocalAbsent,
		},
		{
			name: "no fresh record",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.loadRecords[0].Time = clock.Now().Add(-2 * time.Minute)
			},
			outcome: placementLocalAbsent,
		},
		{
			name: "draining",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.loadRecords[0].Draining = true
			},
			outcome: placementLocalAbsent,
		},
		{
			name: "turned off",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.controlFields[model.ConnectMoveControlFieldLocalPlacement] = "off"
			},
			outcome: placementLocalOff,
			drawn:   true,
		},
		{
			name: "the addresses are on no interface of this host",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.ownIps = map[netip.Addr]bool{netip.MustParseAddr("203.0.113.77"): true}
			},
			outcome: placementLocalUnbound,
			drawn:   true,
		},
		{
			name: "the interfaces cannot be read",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.ownErr = errors.New("test: no interfaces")
			},
			outcome: placementLocalUnbound,
			drawn:   true,
		},
		{
			name: "the lb splits no address of the host by port",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.edgeInventory.PortHashSources = nil
			},
			outcome: placementLocalUnsplit,
			drawn:   true,
		},
		{
			name: "connect limits the host's addresses",
			apply: func(store *testPlacementStore, clock *testPlacementClock) {
				store.edgeInventory.ConnectRateLimitExcludes = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
			},
			outcome: placementLocalLimited,
			drawn:   true,
		},
	} {
		clock := &testPlacementClock{now: time.Now()}
		store := newTestLocalStore(clock.Now())
		c.apply(store, clock)
		placement := newTestLocalPlacement(t, testLocalSettings(), store, clock, rand.New(rand.NewPCG(15, 16)))
		before := testutil.ToFloat64(placementLocalCounter.WithLabelValues(c.outcome))
		takenBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken))
		count := 400
		counts := countTestTargets(placement, count)
		if got := testutil.ToFloat64(placementLocalCounter.WithLabelValues(c.outcome)) - before; got != float64(count) {
			t.Errorf("%s: counted %v dials as %s, want %d", c.name, got, c.outcome, count)
		}
		if got := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalTaken)) - takenBefore; got != 0 {
			t.Errorf("%s: %v dials were placed as local", c.name, got)
		}
		local := counts[testLocalIpv4s[0]] + counts[testLocalIpv4s[1]] + counts[testLocalUnsplitIpv4]
		if c.drawn != (0 < local) {
			t.Errorf("%s: %d of %d arrivals landed on the local host, want any = %t", c.name, local, count, c.drawn)
		}
		if local == count {
			t.Errorf("%s: every arrival landed on the local host", c.name)
		}
	}
}

// A process on no edge of the inventory, and one without a local host, place
// exactly as they did: the same draws give the same answers.
func TestEdgePlacementWithoutALocalEdgeIsUnchanged(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	answers := func(localHost string) []string {
		settings := DefaultEdgePlacementSettings()
		settings.LocalHost = localHost
		placement := newTestLocalPlacement(t, settings, newTestLocalStore(clock.Now()), clock, rand.New(rand.NewPCG(17, 18)))
		answers := []string{}
		for range 500 {
			answers = append(answers, fmt.Sprint(placement.PlatformPlacementTargets(testLocalPlatformHost)))
		}
		if got := placement.PlatformPlacementFallbacks(testLocalPlatformHost, testLocalIpv4s[:1]); 0 < len(got) {
			t.Errorf("a process on %q has fallbacks %v", localHost, got)
		}
		if got := placement.PreferredDialAddrs(testLocalApiHost); 0 < len(got) {
			t.Errorf("a process on %q prefers %v for the api", localHost, got)
		}
		return answers
	}
	want := answers("")
	for _, localHost := range []string{"test-proxy-1", "test-edge-9", " "} {
		if got := answers(localHost); !slices.Equal(got, want) {
			t.Errorf("a process on %q places differently from one without a local host", localHost)
		}
	}
}

// WARP_HOST names the inventory host with or without the services domain, in
// any case.
func TestEdgePlacementLocalHostNames(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	for _, c := range []struct {
		localHost string
		local     bool
	}{
		{localHost: "test-edge-1", local: true},
		{localHost: "TEST-edge-1.space.example", local: true},
		{localHost: "test-edge-1.other.example", local: false},
		{localHost: "test-edge-10", local: false},
	} {
		settings := DefaultEdgePlacementSettings()
		settings.LocalHost = c.localHost
		placement := newTestLocalPlacement(t, settings, newTestLocalStore(clock.Now()), clock, rand.New(rand.NewPCG(19, 20)))
		counts := countTestTargets(placement, 200)
		if got := counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] == 200; got != c.local {
			t.Errorf("%s: every arrival local = %t, want %t (%v)", c.localHost, got, c.local, counts)
		}
	}
}

// A dial that failed on the local host holds the preference: the process's
// arrivals go to the other hosts, none of them to the local host, until the
// hold ends, and then to the local host again. A host with one preferable
// address recovers when the hold ends, though the address itself is held from
// the fleet's draw for longer.
func TestEdgePlacementLocalHoldAndRecovery(t *testing.T) {
	for _, oneAddress := range []bool{false, true} {
		clock := &testPlacementClock{now: time.Now()}
		store := newTestLocalStore(clock.Now())
		if oneAddress {
			store.ownIps = map[netip.Addr]bool{testLocalIpv4s[0]: true}
		}
		settings := testLocalSettings()
		placement := newTestLocalPlacement(t, settings, store, clock, rand.New(rand.NewPCG(21, 22)))
		heldBefore := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalHeld))
		holdsBefore := testutil.ToFloat64(placementLocalHoldsCounter)
		refusedBefore := testutil.ToFloat64(placementLocalFallbacksCounter.WithLabelValues(placementCauseRefused))
		placement.PlatformPlacementFellBack(testLocalPlatformHost, testLocalIpv4s[:1], syscall.ECONNREFUSED)
		if got := testutil.ToFloat64(placementLocalFallbacksCounter.WithLabelValues(placementCauseRefused)) - refusedBefore; got != 1 {
			t.Errorf("counted %v refused fallbacks, want 1", got)
		}
		if got := testutil.ToFloat64(placementLocalHoldsCounter) - holdsBefore; got != 1 {
			t.Errorf("counted %v holds, want 1", got)
		}
		clock.advance(settings.LocalFailHold - time.Second)
		store.refreshTime(clock.Now())
		placement.tick()
		counts := countTestTargets(placement, 300)
		if local := counts[testLocalIpv4s[0]] + counts[testLocalIpv4s[1]] + counts[testLocalUnsplitIpv4]; local != 0 {
			t.Errorf("%d arrivals landed on the held local host", local)
		}
		if got := testutil.ToFloat64(placementLocalCounter.WithLabelValues(placementLocalHeld)) - heldBefore; got != 300 {
			t.Errorf("counted %v held dials, want 300", got)
		}
		clock.advance(time.Second)
		counts = countTestTargets(placement, 300)
		if local := counts[testLocalIpv4s[0]] + counts[testLocalIpv4s[1]]; local != 300 {
			t.Errorf("one address %t: %d of 300 arrivals are local once the hold ended", oneAddress, local)
		}
	}
}

// The records of the store as of now.
func (self *testPlacementStore) refreshTime(now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.nodeTime = now
	for _, load := range self.loadRecords {
		load.Time = now
	}
}

// A failure soon after a hold doubles the next hold up to the longest; the
// failures of dials that began before a hold lengthen nothing; and a failure
// long after the last hold starts over.
func TestPlacementLocalHoldDoublesAndResets(t *testing.T) {
	settings := testLocalSettings()
	settings.LocalFailHold = 30 * time.Second
	settings.LocalFailHoldMax = 100 * time.Second
	settings.LocalFailHoldReset = 5 * time.Minute
	start := time.Now()
	now := start
	hold := placementLocalHold{}
	if hold.held(now) {
		t.Fatal("held before any failure")
	}
	for i, want := range []time.Duration{30 * time.Second, 60 * time.Second, 100 * time.Second, 100 * time.Second} {
		if !hold.failed(now, settings) {
			t.Fatalf("failure %d began no hold", i)
		}
		if got := hold.endTime.Sub(now); got != want {
			t.Fatalf("hold %d = %s, want %s", i, got, want)
		}
		endTime := hold.endTime
		if hold.failed(now.Add(time.Second), settings) || hold.endTime != endTime {
			t.Fatalf("a failure during hold %d changed it", i)
		}
		if !hold.held(endTime.Add(-time.Millisecond)) || hold.held(endTime) {
			t.Fatalf("hold %d does not end at its end", i)
		}
		now = endTime.Add(time.Second)
	}
	now = hold.endTime.Add(settings.LocalFailHoldReset)
	if !hold.failed(now, settings) || hold.endTime.Sub(now) != settings.LocalFailHold {
		t.Fatalf("a failure long after the last hold holds %s, want %s", hold.endTime.Sub(now), settings.LocalFailHold)
	}

	settings.LocalFailHold = 0
	if none := (placementLocalHold{}); none.failed(start, settings) || none.held(start) {
		t.Fatal("a non-positive hold holds")
	}
}

// A dial of the local host falls back to one other host, drawn as arrivals are
// and never the local host; a dial of any other host has no fallback. The
// local host's addresses have fallbacks while it takes no arrivals too, since
// a client keeps its placement for hours.
func TestEdgePlacementFallbacksAreOtherHosts(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	store.loadRecords = []*model.ConnectMoveLoad{
		testPlacementLoad("test-edge-1", 70000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-2", 130000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-3", 100000, 100, 0.5, clock.Now()),
		testPlacementLoad("test-edge-4", 100000, 100, 0.5, clock.Now()),
	}
	placement := newTestLocalPlacement(t, testLocalSettings(), store, clock, rand.New(rand.NewPCG(23, 24)))
	counts := map[netip.Addr]int{}
	for range 1000 {
		fallbackIps := placement.PlatformPlacementFallbacks(testLocalPlatformHost, testLocalIpv4s[:1])
		if len(fallbackIps) != 1 {
			t.Fatalf("fallbacks = %v, want one ipv4 address", fallbackIps)
		}
		counts[fallbackIps[0]] += 1
	}
	edge3, edge4 := netip.MustParseAddr("192.0.2.3"), netip.MustParseAddr("192.0.2.4")
	if counts[edge3]+counts[edge4] != 1000 || counts[edge3] == 0 || counts[edge4] == 0 {
		t.Fatalf("fallbacks = %v, want the two other hosts with headroom", counts)
	}
	for name, got := range map[string][]netip.Addr{
		"another host's address": placement.PlatformPlacementFallbacks(testLocalPlatformHost, []netip.Addr{edge3}),
		"another name":           placement.PlatformPlacementFallbacks(testLocalApiHost, testLocalIpv4s[:1]),
		"no address":             placement.PlatformPlacementFallbacks(testLocalPlatformHost, nil),
		"an address of no one's": placement.PlatformPlacementFallbacks(testLocalPlatformHost, []netip.Addr{netip.MustParseAddr("203.0.113.9")}),
	} {
		if 0 < len(got) {
			t.Errorf("%s has fallbacks %v", name, got)
		}
	}
	// a kept placement on the local host's other address falls back as well
	if got := placement.PlatformPlacementFallbacks(testLocalPlatformHost, []netip.Addr{testLocalUnsplitIpv4}); len(got) != 1 {
		t.Errorf("a dial of the local host's unsplit address has fallbacks %v, want one", got)
	}

	// the local host takes no arrivals: its connect published nothing fresh
	store.loadRecords[0].Time = clock.Now().Add(-5 * time.Minute)
	placement.tick()
	if got := placement.PlatformPlacementFallbacks(testLocalPlatformHost, testLocalIpv4s[:1]); len(got) != 1 {
		t.Errorf("a kept dial of the absent local host has fallbacks %v, want one", got)
	}

	// no other host: the dial has only its target
	store.loadRecords = store.loadRecords[:1]
	store.loadRecords[0].Time = clock.Now()
	placement.tick()
	if got := placement.PlatformPlacementFallbacks(testLocalPlatformHost, testLocalIpv4s[:1]); 0 < len(got) {
		t.Errorf("fallbacks with no other host = %v", got)
	}
	// and with the local preference held, nothing is left to place on
	placement.PlatformPlacementFailed(testLocalPlatformHost, testLocalIpv4s[:1])
	if got := placement.PlatformPlacementTargets(testLocalPlatformHost); 0 < len(got) {
		t.Errorf("targets with the only host held = %v, want none: the name", got)
	}
}

// A failed dial of another host holds that address alone, not the local
// preference.
func TestEdgePlacementRemoteFailureLeavesTheLocalPreference(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	placement := newTestLocalPlacement(t, testLocalSettings(), newTestLocalStore(clock.Now()), clock, rand.New(rand.NewPCG(25, 26)))
	placement.PlatformPlacementFailed(testLocalPlatformHost, []netip.Addr{netip.MustParseAddr("192.0.2.2")})
	counts := countTestTargets(placement, 100)
	if counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] != 100 {
		t.Fatalf("placements = %v after a remote failure, want all local", counts)
	}
	// a held local address gives way to the other, with the preference kept
	// once the hold ends
	placement.PlatformPlacementFailed(testLocalPlatformHost, testLocalIpv4s[:1])
	clock.advance(placement.settings.LocalFailHold)
	counts = countTestTargets(placement, 100)
	if counts[testLocalIpv4s[1]] != 100 {
		t.Fatalf("placements = %v with one local address held, want all on the other", counts)
	}
}

// The api name of the inventory's domain prefers the local host's addresses,
// and no other name does. The preference follows the host's, whatever its
// load: it is held by a failed window dial and holds the windows by a failed
// api dial, and the operator turns both off together.
func TestEdgePlacementPrefersTheLocalApi(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	// over the band and hot: the api preference is not a balance decision
	store.loadRecords[0].Residents = 200000
	store.loadRecords[0].HostCpuBusy = 0.95
	settings := testLocalSettings()
	placement := newTestLocalPlacement(t, settings, store, clock, rand.New(rand.NewPCG(27, 28)))
	seen := map[netip.Addr]bool{}
	for range 100 {
		preferredIps := placement.PreferredDialAddrs("API.space.example.")
		if len(preferredIps) != 1 || !slices.Contains(testLocalIpv4s, preferredIps[0]) {
			t.Fatalf("api addresses = %v, want one of the local host's", preferredIps)
		}
		seen[preferredIps[0]] = true
	}
	if len(seen) != 2 {
		t.Fatalf("api dials used %v, want both local addresses", seen)
	}
	for _, host := range []string{testLocalPlatformHost, "gossip.space.example", "api.other.example", "space.example", ""} {
		if got := placement.PreferredDialAddrs(host); 0 < len(got) {
			t.Errorf("%q prefers %v, want none", host, got)
		}
	}

	localBefore := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementLocalTaken))
	placement.PreferredDialEnded(testLocalApiHost, testLocalIpv4s[0], nil)
	if got := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementLocalTaken)) - localBefore; got != 1 {
		t.Errorf("counted %v local api dials, want 1", got)
	}
	refusedBefore := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementCauseRefused))
	heldBefore := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementLocalHeld))
	placement.PreferredDialEnded(testLocalApiHost, testLocalIpv4s[0], syscall.ECONNREFUSED)
	if got := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementCauseRefused)) - refusedBefore; got != 1 {
		t.Errorf("counted %v refused api dials, want 1", got)
	}
	if got := placement.PreferredDialAddrs(testLocalApiHost); 0 < len(got) {
		t.Errorf("api addresses while held = %v", got)
	}
	if got := testutil.ToFloat64(placementApiDialsCounter.WithLabelValues(placementLocalHeld)) - heldBefore; got != 1 {
		t.Errorf("counted %v held api dials, want 1", got)
	}
	store.loadRecords[0].Residents = 100000
	store.loadRecords[0].HostCpuBusy = 0.5
	placement.tick()
	if counts := countTestTargets(placement, 50); 0 < counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] {
		t.Errorf("windows were placed on the local host a failed api dial holds: %v", counts)
	}
	clock.advance(settings.LocalFailHold)
	if got := placement.PreferredDialAddrs(testLocalApiHost); len(got) != 1 {
		t.Errorf("api addresses after the hold = %v, want one", got)
	}

	store.controlFields = map[string]string{model.ConnectMoveControlFieldLocalPlacement: "off"}
	placement.tick()
	if got := placement.PreferredDialAddrs(testLocalApiHost); 0 < len(got) {
		t.Errorf("api addresses with the preference off = %v", got)
	}
	store.controlFields = map[string]string{model.ConnectMoveControlFieldPlacement: "off"}
	placement.tick()
	if got := placement.PreferredDialAddrs(testLocalApiHost); 0 < len(got) {
		t.Errorf("api addresses with placement off = %v", got)
	}
	store.controlFields = map[string]string{}
	placement.tick()
	clock.advance(settings.ModelMaxAge + time.Second)
	if got := placement.PreferredDialAddrs(testLocalApiHost); 0 < len(got) {
		t.Errorf("api addresses past ModelMaxAge = %v", got)
	}
}

// The code switch turns the preference off whatever the control says.
func TestEdgePlacementLocalCodeSwitch(t *testing.T) {
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	store.controlFields = map[string]string{model.ConnectMoveControlFieldLocalPlacement: "on"}
	settings := testLocalSettings()
	settings.EnableLocalPlacement = false
	placement := newTestLocalPlacement(t, settings, store, clock, rand.New(rand.NewPCG(29, 30)))
	if counts := countTestTargets(placement, 400); counts[testLocalIpv4s[0]]+counts[testLocalIpv4s[1]] == 400 {
		t.Fatalf("the control turned the preference on past the code switch: %v", counts)
	}
}

// Each failure of a local dial has one label.
func TestPlacementFailureCause(t *testing.T) {
	opError := func(err error) error {
		return &net.OpError{Op: "dial", Net: "tcp4", Err: err}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{err: nil, want: placementCauseOther},
		{err: errors.New("test: unknown"), want: placementCauseOther},
		{err: opError(syscall.ECONNREFUSED), want: placementCauseRefused},
		{err: opError(syscall.EADDRNOTAVAIL), want: placementCauseNoPort},
		{err: fmt.Errorf("test: %w", context.DeadlineExceeded), want: placementCauseTimeout},
		{err: opError(syscall.ETIMEDOUT), want: placementCauseTimeout},
		{err: &tls.CertificateVerificationError{Err: errors.New("test: bad certificate")}, want: placementCauseTls},
		{err: x509.UnknownAuthorityError{}, want: placementCauseTls},
		{err: errors.Join(&connect.HTTPUpgradeError{StatusCode: http.StatusTooManyRequests, Reason: "rejected"}, errors.New("test: handshake")), want: placementCauseLimited},
		{err: &connect.HTTPUpgradeError{StatusCode: http.StatusServiceUnavailable, Reason: "rejected"}, want: placementCauseUpgrade},
		{err: &connect.HTTPUpgradeError{Reason: "response-io"}, want: placementCauseOther},
	} {
		if got := placementFailureCause(c.err); got != c.want {
			t.Errorf("cause of %v = %s, want %s", c.err, got, c.want)
		}
	}
}

// The process's own interfaces are read: every address is a plain one, and
// loopback is among them.
func TestInterfaceAddressesReadsTheHost(t *testing.T) {
	addresses, err := interfaceAddresses()
	if err != nil {
		t.Fatal(err)
	}
	if !addresses[netip.MustParseAddr("127.0.0.1")] {
		t.Fatalf("the loopback address is missing from %d addresses", len(addresses))
	}
	for address := range addresses {
		if !address.IsValid() || address.Is4In6() {
			t.Errorf("address %v is not a plain one", address)
		}
	}
}
