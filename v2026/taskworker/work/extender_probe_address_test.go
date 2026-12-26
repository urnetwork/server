package work

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/lagprobe"
	"github.com/urnetwork/server/v2026/model"
)

// Public addresses, of the AS112 service (RFC 7534, RFC 7535), which no
// extender or host of ours has: the rule refuses a documentation address like a
// private one.
const (
	testExtenderProbeIpv4 = "192.31.196.7"
	testExtenderProbeIpv6 = "2620:4f:8000:2::7"
)

// Replaces the rule for the length of the test.
func setTestExtenderProbeAddressAllowed(t testing.TB, allowed func(addr netip.Addr) (bool, error)) {
	t.Helper()
	previousAllowed := extenderProbeAddressAllowed
	extenderProbeAddressAllowed = allowed
	t.Cleanup(func() {
		extenderProbeAddressAllowed = previousAllowed
	})
}

// What the production rule reads, over a synthetic host with no address and an
// operator that lists no hosts. The errors are nil while the reads work, and are
// changed only between passes.
type testExtenderProbeAddressReads struct {
	ownNetworkErr error
	inventoryErr  error
}

// Installs the production rule over synthetic reads, on the pass's clock, for
// the length of the test.
func newTestExtenderProbeAddressReads(t testing.TB) *testExtenderProbeAddressReads {
	t.Helper()
	reads := &testExtenderProbeAddressReads{}
	t.Cleanup(controller.Testing_SetOutsideAddressReads(
		func(addr netip.Addr) (bool, error) {
			return false, reads.ownNetworkErr
		},
		func() (*server.ServicesLbInventory, error) {
			if reads.inventoryErr != nil {
				return nil, reads.inventoryErr
			}
			return &server.ServicesLbInventory{}, nil
		},
		extenderProbeNow,
	))
	setTestExtenderProbeAddressAllowed(t, controller.CheckOutsideAddress)
	return reads
}

// Adds one active extender, of a network of its own, at ip.
func addTestChurnExtenderAt(store *testChurnStore, ip string) server.Id {
	addr := netip.MustParseAddr(ip)
	ipVersion := server.IpVersionForAddr(addr)
	extenderId := store.addExtender(server.NewId(), testExtenderChurnStart, ipVersion)
	store.stateLock.Lock()
	defer store.stateLock.Unlock()
	store.extenders[extenderId].addresses[ipVersion].ip = addr
	return extenderId
}

// The addresses a world's prober dials, each of which answers.
type testChurnDials struct {
	stateLock sync.Mutex
	ips       []string
}

func newTestChurnDials(world *testChurnWorld) *testChurnDials {
	dials := &testChurnDials{}
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		dials.stateLock.Lock()
		defer dials.stateLock.Unlock()
		dials.ips = append(dials.ips, target.Ip.String())
		return nil
	})
	return dials
}

// The addresses dialed since the last take, sorted.
func (self *testChurnDials) take() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ips := self.ips
	self.ips = nil
	slices.Sort(ips)
	return ips
}

// The uptime pass dials no stored address that no extender is activated from,
// neither while it is active nor for its return, and judges it as one that
// doesn't answer. The address beside it is judged by its own answer.
func TestExtenderUptimeProbeDialsOnlyWhatAnExtenderIsActivatedFrom(t *testing.T) {
	world := newTestChurnWorld(t)
	newTestExtenderProbeAddressReads(t)
	dials := newTestChurnDials(world)
	refusedId := addTestChurnExtenderAt(world.store, "127.0.0.1")
	allowedId := addTestChurnExtenderAt(world.store, testExtenderProbeIpv4)

	for range ExtenderMaxConsecutiveProbeFailures {
		result := world.pass()
		connect.AssertEqual(t, result.Succeeded, 1)
		connect.AssertEqual(t, result.Failed, 1)
		connect.AssertEqual(t, dials.take(), []string{testExtenderProbeIpv4})
	}
	connect.AssertEqual(t, world.store.extender(refusedId).active, false)
	connect.AssertEqual(t, world.store.extender(allowedId).active, true)

	// an address is due for its return at the latest after twice the interval,
	// the longest its jitter makes the wait
	recoveryProbedCount := 0
	for range 1 + int(2*DefaultExtenderProbeSettings().RecoveryInterval/ExtenderProbeTimeout) {
		result := world.pass()
		recoveryProbedCount += result.RecoveryProbed
		connect.AssertEqual(t, result.Restored, 0)
		connect.AssertEqual(t, dials.take(), []string{testExtenderProbeIpv4})
	}
	connect.AssertNotEqual(t, recoveryProbedCount, 0)
}

// While this host's own addresses can't be read, the pass judges no extender:
// it dials none and records nothing of any, however few there are and however
// long it lasts. Two extenders are too few for a verdict that holds their
// failures, and the prober's control target answers.
func TestExtenderUptimePassCountsAgainstNoOneWhileThisHostsAddressesAreUnreadable(t *testing.T) {
	world := newTestChurnWorld(t)
	reads := newTestExtenderProbeAddressReads(t)
	dials := newTestChurnDials(world)
	ipv4Id := addTestChurnExtenderAt(world.store, testExtenderProbeIpv4)
	ipv6Id := addTestChurnExtenderAt(world.store, testExtenderProbeIpv6)
	// one more failure would deactivate it
	func() {
		world.store.stateLock.Lock()
		defer world.store.stateLock.Unlock()
		world.store.extenders[ipv4Id].addresses[4].failures = ExtenderMaxConsecutiveProbeFailures - 1
	}()

	reads.ownNetworkErr = errors.New("unreadable")
	for range 2 * ExtenderMaxConsecutiveProbeFailures {
		result := world.pass()
		connect.AssertEqual(t, result.Unprobed, 2)
		connect.AssertEqual(t, result.Succeeded+result.Failed+result.Held+result.Deactivated+result.Revoked, 0)
	}
	connect.AssertEqual(t, len(dials.take()), 0)
	connect.AssertEqual(t, world.store.deactivatedCount(), 0)
	connect.AssertEqual(t, world.store.revokedCount(), 0)
	connect.AssertEqual(t, world.store.extender(ipv4Id).addresses[4].failures, ExtenderMaxConsecutiveProbeFailures-1)
	connect.AssertEqual(t, world.store.extender(ipv6Id).addresses[6].failures, 0)

	// the next pass that can read them judges each by its answer
	reads.ownNetworkErr = nil
	result := world.pass()
	connect.AssertEqual(t, result.Succeeded, 2)
	connect.AssertEqual(t, result.Unprobed, 0)
	connect.AssertEqual(t, dials.take(), []string{testExtenderProbeIpv4, testExtenderProbeIpv6})
	connect.AssertEqual(t, world.store.extender(ipv4Id).addresses[4].failures, 0)
}

// While the list of the operator's hosts can't be read, the pass judges every
// extender by its own answer, whether the list was read before or never was.
func TestExtenderUptimePassJudgesByTheAnswerWhileTheHostListIsUnreadable(t *testing.T) {
	for _, readBefore := range []bool{false, true} {
		world := newTestChurnWorld(t)
		reads := newTestExtenderProbeAddressReads(t)
		dials := newTestChurnDials(world)
		ipv4Id := addTestChurnExtenderAt(world.store, testExtenderProbeIpv4)
		ipv6Id := addTestChurnExtenderAt(world.store, testExtenderProbeIpv6)
		if readBefore {
			connect.AssertEqual(t, world.pass().Succeeded, 2)
			dials.take()
		}

		// longer than one read is reused, and than failures take to deactivate
		reads.inventoryErr = errors.New("unreadable")
		for range 2 * ExtenderMaxConsecutiveProbeFailures {
			result := world.pass()
			connect.AssertEqual(t, result.Succeeded, 2)
			connect.AssertEqual(t, result.Failed+result.Held+result.Unprobed, 0)
			connect.AssertEqual(t, dials.take(), []string{testExtenderProbeIpv4, testExtenderProbeIpv6})
		}
		connect.AssertEqual(t, world.store.extender(ipv4Id).active, true)
		connect.AssertEqual(t, world.store.extender(ipv6Id).active, true)
	}
}

// The measurement probe and its recheck ask the same rule, each when it reads
// its addresses: an address that stops being one between the two isn't probed
// again.
func TestExtenderMeasurementProbeDialsOnlyWhatAnExtenderIsActivatedFrom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestMeasurementProbeConfig(t)
		createTestMeasurementProbeHost(t, ctx, 1, testMeasurementProbeServing, "192.0.2.1")
		createTestMeasurementProbeHost(t, ctx, 2, testMeasurementProbeServing, "192.0.2.2")

		refused := netip.MustParseAddr("192.0.2.2")
		setTestExtenderProbeAddressAllowed(t, func(addr netip.Addr) (bool, error) { return addr != refused, nil })
		passes := stubMeasurementProbes(t, func(target lagprobe.Target) *lagprobe.Result {
			return &lagprobe.Result{Outcome: lagprobe.OutcomeDial}
		})

		result := runTestMeasurementProbe(t, ctx)
		connect.AssertEqual(t, testMeasurementProbeCounts(result), ExtenderMeasurementProbeResult{Probed: 1, Failed: 1})
		connect.AssertEqual(t, len(*passes), 1)
		connect.AssertEqual(t, (*passes)[0].targets[0].Addr, netip.MustParseAddrPort("192.0.2.1:443"))

		// the address that failed is refused by the time of the recheck
		refused = netip.MustParseAddr("192.0.2.1")
		runTestMeasurementRecheck(t, ctx, result.PassTime)
		connect.AssertEqual(t, len(*passes), 1)

		// a pass that can't tell probes nothing, and leaves the last probe's row
		setTestExtenderProbeAddressAllowed(t, func(addr netip.Addr) (bool, error) { return false, errors.New("unreadable") })
		unknownResult := runTestMeasurementProbe(t, ctx)
		connect.AssertEqual(t, testMeasurementProbeCounts(unknownResult), ExtenderMeasurementProbeResult{})
		connect.AssertEqual(t, len(model.GetNetworkExtenderMeasurementProbesAt(ctx, result.PassTime)), 1)
	})
}
