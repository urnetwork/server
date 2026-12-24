package work

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/lagprobe"
)

// Both of the uptime probe's paths ask the rule before anything else: a stored
// address that no extender is activated from fails its probe, and nothing
// connects to it.
func TestExtenderUptimeProbeDialsOnlyWhatAnExtenderIsActivatedFrom(t *testing.T) {
	previousAllowed := extenderProbeAddressAllowed
	extenderProbeAddressAllowed = controller.IsOutsideAddress
	defer func() {
		extenderProbeAddressAllowed = previousAllowed
	}()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	connect.AssertEqual(t, err, nil)
	defer listener.Close()

	for _, carrier := range []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc} {
		target := testUptimeTarget(carrier)
		target.Ip = netip.MustParseAddr("127.0.0.1")
		target.TcpPort = listener.Addr().(*net.TCPAddr).Port
		// an ended context, so no probe waits for an answer
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var err error
		if carrier == connect.ExtenderCarrierTcp {
			err = probeExtenderTcpAddress(ctx, target, "spoof.example", "api.example")
		} else {
			err = probeExtenderWebRtcAddress(ctx, target, "api.example")
		}
		if !errors.Is(err, errExtenderProbeAddress) {
			t.Errorf("%s: the probe's failure = %v, want the rule's", carrier, err)
		}
	}

	// nothing is waiting to be accepted
	connect.AssertEqual(t, listener.(*net.TCPListener).SetDeadline(time.Now()), nil)
	if conn, err := listener.Accept(); err == nil {
		conn.Close()
		t.Error("a probe connected to the address")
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
		previousAllowed := extenderProbeAddressAllowed
		extenderProbeAddressAllowed = func(addr netip.Addr) bool { return addr != refused }
		defer func() {
			extenderProbeAddressAllowed = previousAllowed
		}()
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
	})
}
