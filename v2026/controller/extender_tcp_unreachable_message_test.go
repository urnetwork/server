package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// What an extender's owner reads when nothing of the extender's answers on
// its tcp port from the internet: the plain fix, to forward the port on the
// router to the device. Owners read a probe timeout, or "no public inbound
// address" from the measurement, and could not tell what to do. Judged over
// the fake probes of extender_activate_acceptance_test.go, and the pure
// measurement rule, so nothing dials or reads the database.

// The owner's fix, as the refusals say it to an owner whose extender serves
// tcp on port.
func testForwardTcpPortAdvice(port int) string {
	return fmt.Sprintf("forward tcp port %d on the router to this device", port)
}

// A tcp challenge that gets no answer, and one refused at once, refuse the
// activation with the fix for the extender's tcp port. The refusal keeps its
// first words, which the sdk and the sn miner read its case from
// (sdk extenderProvideActivationErrorCase).
func TestExtenderActivationTcpRefusalSaysToForwardThePort(t *testing.T) {
	tcpProbe := fmt.Sprintf("%s:%d", connect.ExtenderCarrierTcp, testAcceptanceTcpPort)
	cases := []struct {
		name       string
		setup      func(probes *testActivationProbes)
		wantPrefix string
	}{
		{
			name: "no answer",
			setup: func(probes *testActivationProbes) {
				probes.answer = func(ctx context.Context, probe string) error {
					if probe == tcpProbe {
						return probes.clock.WaitOut(ctx)
					}
					return nil
				}
			},
			wantPrefix: "the tcp carrier did not answer within the 10 s probe budget",
		},
		{
			name: "refused",
			setup: func(probes *testActivationProbes) {
				probes.carrierErrs[tcpProbe] = errors.New("connection refused")
			},
			wantPrefix: "the tcp carrier failed after",
		},
	}
	for _, c := range cases {
		probes := newTestActivationProbes()
		c.setup(probes)
		outcome := probes.judge(context.Background(), connect.ExtenderCarrierTcp)
		if !strings.HasPrefix(outcome.refusal, c.wantPrefix) {
			t.Fatalf("%s: refusal = %q, want it to start %q", c.name, outcome.refusal, c.wantPrefix)
		}
		if !strings.Contains(strings.ToLower(outcome.refusal), testForwardTcpPortAdvice(testAcceptanceTcpPort)) {
			t.Fatalf("%s: refusal = %q, which does not say to forward tcp %d to the device", c.name, outcome.refusal, testAcceptanceTcpPort)
		}
	}
}

// A tcp path that failed while the webrtc test passed in its place is listed
// with the same fix: the extender is activated on webrtc, and the listing is
// how its owner learns why tcp, and with it measurement, is left out.
func TestExtenderActivationTcpLeftOutForWebRtcSaysToForwardThePort(t *testing.T) {
	probes := newTestActivationProbes()
	probes.carrierErrs[fmt.Sprintf("%s:%d", connect.ExtenderCarrierTcp, testAcceptanceTcpPort)] = errors.New("connection refused")
	outcome := probes.judge(context.Background(), connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc)
	if outcome.refusal != "" {
		t.Fatalf("the webrtc test did not pass in place of tcp: %s", outcome.refusal)
	}
	if len(outcome.refusedCarriers) != 1 || outcome.refusedCarriers[0].Carrier != connect.ExtenderCarrierTcp {
		t.Fatalf("refused carriers = %+v, want the tcp path alone", outcome.refusedCarriers)
	}
	if !strings.Contains(strings.ToLower(outcome.refusedCarriers[0].Error), testForwardTcpPortAdvice(testAcceptanceTcpPort)) {
		t.Fatalf("the tcp path was left out for %q, which does not say to forward tcp %d to the device", outcome.refusedCarriers[0].Error, testAcceptanceTcpPort)
	}
}

// A refusal that is no matter of the extender's tcp port says nothing of
// forwarding it: a forward that failed reached the extender on tcp.
func TestExtenderActivationForwardRefusalSaysNothingOfForwardingThePort(t *testing.T) {
	probes := newTestActivationProbes()
	probes.forwardErr = errors.New("extender hello answered with status 502")
	outcome := probes.judge(context.Background(), connect.ExtenderCarrierTcp)
	if !strings.HasPrefix(outcome.refusal, "the forward failed after") {
		t.Fatalf("refusal = %q, want the forward's", outcome.refusal)
	}
	if strings.Contains(strings.ToLower(outcome.refusal), "forward tcp port") {
		t.Fatalf("refusal = %q, which tells an extender reached on tcp to forward its port", outcome.refusal)
	}
}

// An extender with no address that serves tcp -- one reached on webrtc
// alone, or at no address -- may not be measured, and the reason says the
// fix: a browser reaches the measurement api on tcp 443. One that serves tcp
// on another port keeps its own reason, which names both ports.
func TestExtenderMeasurementReasonSaysToForwardTcp443(t *testing.T) {
	webRtcV6 := testMeasurementAddress("2001:db8::7", connect.ExtenderCarrierWebRtc)
	for _, addresses := range [][]*model.NetworkExtenderAddress{{webRtcV6}, {}} {
		ips, reason := ExtenderMeasurementEligibleAddresses(testMeasurementExtender(), addresses)
		if ips != nil || !strings.Contains(strings.ToLower(reason), "forward tcp port 443 on the router to the device") {
			t.Fatalf("an extender without tcp may not be measured for %q, which does not say to forward tcp 443", reason)
		}
	}

	otherPort := testMeasurementExtender()
	otherPort.TcpPort = 8443
	v4 := testMeasurementAddress("203.0.113.7", connect.ExtenderCarrierTcp)
	_, reason := ExtenderMeasurementEligibleAddresses(otherPort, []*model.NetworkExtenderAddress{v4})
	connect.AssertEqual(t, reason, "the extender serves tcp on 8443, not 443")
}
