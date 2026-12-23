package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The operator's cap on addresses accepted on the webrtc carrier without tcp
// (ExtenderActivateSettings.MaxWebRtcOnlyAddresses, connect/EXTENDER.md S8),
// judged over the fake probes of extender_activate_acceptance_test.go, and
// through the composed activation on the database. The count itself is the
// model's (CountActiveWebRtcOnlyNetworkExtenderAddresses) and is tested
// against the database there.

// Judges an ipv4 activation that offers the given carriers with the cap
// answered by room, which records each time it is asked.
func (self *testActivationProbes) judgeWithWebRtcOnlyRoom(
	room func(ctx context.Context) error,
	carriers ...string,
) (outcome *extenderActivationOutcome, asked int) {
	activationProbes := self.activationProbes()
	activationProbes.webRtcOnlyRoom = func(ctx context.Context) error {
		asked += 1
		return room(ctx)
	}
	outcome = probeExtenderActivation(
		context.Background(),
		self.clock.activationClock(),
		activationProbes,
		testActivationTcpChallengeTimeout,
		carriers,
		testAcceptanceTcpPort,
		testAcceptanceUdpPort,
		testAcceptanceDnsPorts,
		4,
	)
	return
}

// Root cause: nothing bounded how many extenders the operator accepts on the
// webrtc carrier without tcp, each of which costs every uptime pass a relayed
// offer and an ICE join at the same probe concurrency. Observable: past the
// cap an activation whose tcp path failed is refused with the webrtc test
// untried -- the extender's device is sent no offer -- naming the tcp failure
// and the cap, at the webrtc stage with the cap outcome, which has a series;
// one that offers webrtc alone is refused before anything is probed; one
// whose tcp path passes is accepted on tcp and never asks the cap; below the
// cap the webrtc test runs; and a cap that cannot be read refuses the webrtc
// test untried, counted as an error.
func TestExtenderActivationCapsExtendersOnWebRtcWithoutTcp(t *testing.T) {
	tcpProbe := fmt.Sprintf("%s:%d", connect.ExtenderCarrierTcp, testAcceptanceTcpPort)
	full := func(ctx context.Context) error {
		return extenderWebRtcOnlyRoom(100, 100)
	}

	refusedTcp := newTestActivationProbes()
	refusedTcp.carrierErrs[tcpProbe] = errors.New("connection refused")
	outcome, asked := refusedTcp.judgeWithWebRtcOnlyRoom(full, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic)
	connect.AssertEqual(t, asked, 1)
	connect.AssertEqual(t, refusedTcp.probesSoFar(), []string{tcpProbe})
	for _, want := range []string{
		"the tcp carrier failed after",
		"; the webrtc carrier was not tried: " + ErrExtenderWebRtcOnlyCap.Error(),
		"(100 addresses accepted, the cap is 100 addresses)",
		"is accepted on tcp",
	} {
		if !strings.Contains(outcome.refusal, want) {
			t.Fatalf("refusal = %q, want it to name %q", outcome.refusal, want)
		}
	}
	connect.AssertEqual(t, outcome.refusalStep, connect.ExtenderCarrierWebRtc)
	connect.AssertEqual(t, outcome.refusalOutcome, extenderActivationOutcomeCap)
	if outcomes := extenderActivationStageOutcomes[outcome.refusalStep]; !slices.Contains(outcomes, outcome.refusalOutcome) {
		t.Fatalf("the refusal is counted at %s %s, which has no series", outcome.refusalStep, outcome.refusalOutcome)
	}
	// the tcp step ran; nothing was probed over webrtc
	connect.AssertEqual(t, testStepNames(outcome), []string{connect.ExtenderCarrierTcp})
	connect.AssertEqual(t, len(outcome.carriers), 0)

	webRtcAlone := newTestActivationProbes()
	outcome, asked = webRtcAlone.judgeWithWebRtcOnlyRoom(full, connect.ExtenderCarrierWebRtc)
	connect.AssertEqual(t, asked, 1)
	connect.AssertEqual(t, len(webRtcAlone.probesSoFar()), 0)
	connect.AssertEqual(t, len(outcome.steps), 0)
	if !strings.HasPrefix(outcome.refusal, "the webrtc carrier was not tried: "+ErrExtenderWebRtcOnlyCap.Error()) {
		t.Fatalf("refusal = %q, want the cap's", outcome.refusal)
	}
	connect.AssertEqual(t, outcome.refusalOutcome, extenderActivationOutcomeCap)

	passingTcp := newTestActivationProbes()
	outcome, asked = passingTcp.judgeWithWebRtcOnlyRoom(full, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc)
	if outcome.refusal != "" {
		t.Fatalf("a tcp path that passed was refused: %s", outcome.refusal)
	}
	connect.AssertEqual(t, asked, 0)
	connect.AssertEqual(t, outcome.carriers, []string{connect.ExtenderCarrierTcp})

	room := newTestActivationProbes()
	room.carrierErrs[tcpProbe] = errors.New("connection refused")
	outcome, asked = room.judgeWithWebRtcOnlyRoom(func(ctx context.Context) error {
		return extenderWebRtcOnlyRoom(100, 99)
	}, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc)
	if outcome.refusal != "" {
		t.Fatalf("refused below the cap: %s", outcome.refusal)
	}
	connect.AssertEqual(t, asked, 1)
	connect.AssertEqual(t, outcome.carriers, []string{connect.ExtenderCarrierWebRtc})
	connect.AssertEqual(t, room.probesSoFar(), []string{tcpProbe, testWebRtcProbe})

	unreadable := newTestActivationProbes()
	outcome, _ = unreadable.judgeWithWebRtcOnlyRoom(func(ctx context.Context) error {
		panic("synthetic count failure")
	}, connect.ExtenderCarrierWebRtc)
	if !strings.Contains(outcome.refusal, "the webrtc carrier was not tried") ||
		!strings.Contains(outcome.refusal, "synthetic count failure") {
		t.Fatalf("refusal = %q, want the unread cap", outcome.refusal)
	}
	connect.AssertEqual(t, outcome.refusalOutcome, extenderActivationOutcomeError)
	connect.AssertEqual(t, len(unreadable.probesSoFar()), 0)
}

// The cap's comparison: room while the count is under it, the cap's refusal
// at it and past it, in addresses, and none at all for a cap that is not
// positive.
func TestExtenderWebRtcOnlyRoom(t *testing.T) {
	if err := extenderWebRtcOnlyRoom(100, 0); err != nil {
		t.Fatalf("an empty cap refused: %v", err)
	}
	if err := extenderWebRtcOnlyRoom(100, 99); err != nil {
		t.Fatalf("the last place refused: %v", err)
	}
	for _, c := range []struct {
		maxCount int
		count    int
		want     string
	}{
		{maxCount: 100, count: 100, want: "(100 addresses accepted, the cap is 100 addresses)"},
		{maxCount: 100, count: 120, want: "(120 addresses accepted, the cap is 100 addresses)"},
		{maxCount: 4000, count: 4000, want: "(4000 addresses accepted, the cap is 4000 addresses)"},
		{maxCount: 0, count: 0, want: "(0 addresses accepted, the cap is 0 addresses)"},
		{maxCount: -1, count: 0, want: "(0 addresses accepted, the cap is 0 addresses)"},
	} {
		err := extenderWebRtcOnlyRoom(c.maxCount, c.count)
		if !errors.Is(err, ErrExtenderWebRtcOnlyCap) || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("cap %d at %d: err = %v, want %q", c.maxCount, c.count, err, c.want)
		}
	}
}

// The cap is a safety limit of 4,000 addresses (owner, 2026-11-16: as many
// extenders as possible; 2026-11-29: count addresses, 4,000), which the
// uptime pass's webrtc pool fits (taskworker ExtenderProbeSettings). Root
// cause: the cap counted extenders, 2,000 of them, which bounded the 4,000
// addresses the pool fits only by assuming two for each, and filled with
// about 2,400 at the 1.2 each of 2026-11-29. Observable, judged at the
// default cap: an activation whose tcp path
// failed is tried on webrtc and accepted at a hundred addresses already on
// webrtc, at 2,000 and at 3,999, and refused with the webrtc test untried at
// 4,000, its refusal naming the addresses.
func TestExtenderActivationTakesWebRtcAddressesUpToTheSafetyCap(t *testing.T) {
	maxWebRtcOnlyAddresses := DefaultExtenderActivateSettings().MaxWebRtcOnlyAddresses
	tcpProbe := fmt.Sprintf("%s:%d", connect.ExtenderCarrierTcp, testAcceptanceTcpPort)
	for _, count := range []int{100, 2000, 3999} {
		probes := newTestActivationProbes()
		probes.carrierErrs[tcpProbe] = errors.New("connection refused")
		outcome, asked := probes.judgeWithWebRtcOnlyRoom(func(ctx context.Context) error {
			return extenderWebRtcOnlyRoom(maxWebRtcOnlyAddresses, count)
		}, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc)
		if outcome.refusal != "" || asked != 1 {
			t.Fatalf("at %d addresses on webrtc: refused %q, the cap asked %d times", count, outcome.refusal, asked)
		}
		connect.AssertEqual(t, outcome.carriers, []string{connect.ExtenderCarrierWebRtc})
		connect.AssertEqual(t, probes.probesSoFar(), []string{tcpProbe, testWebRtcProbe})
	}

	full := newTestActivationProbes()
	full.carrierErrs[tcpProbe] = errors.New("connection refused")
	outcome, asked := full.judgeWithWebRtcOnlyRoom(func(ctx context.Context) error {
		return extenderWebRtcOnlyRoom(maxWebRtcOnlyAddresses, maxWebRtcOnlyAddresses)
	}, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc)
	connect.AssertEqual(t, asked, 1)
	connect.AssertEqual(t, full.probesSoFar(), []string{tcpProbe})
	connect.AssertEqual(t, outcome.refusalOutcome, extenderActivationOutcomeCap)
	if !strings.Contains(outcome.refusal, "(4000 addresses accepted, the cap is 4000 addresses)") {
		t.Fatalf("refusal = %q, want the cap at 4,000 addresses", outcome.refusal)
	}
	connect.AssertEqual(t, maxWebRtcOnlyAddresses, 4000)
}

// The composed activation (extenderActivateService.activate) on the local
// test database, with the cap it builds itself over the real count
// (model.CountActiveWebRtcOnlyNetworkExtenderAddresses), at a cap of three
// addresses. Root cause: the cap counted extenders, so an extender on both
// families took one place for the two addresses the uptime pass probes, and
// one adding its other family always had room, its own extender being left
// out of the count. Observable: beside another network's
// extender on both families, a host whose tcp path fails is tried and
// accepted on webrtc at two addresses, and again on the same family at three,
// since the address an activation replaces is left out; it is refused with
// the webrtc test untried when it adds its other family, which would be a
// fourth address on two extenders; and so is a new host at three addresses.
// Each refusal is counted at the webrtc stage as the cap, on its family, and
// names the addresses.
func TestExtenderActivateCountsTheWebRtcCapInAddresses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderConfig(t, nil)

		settings := DefaultExtenderActivateSettings()
		settings.MaxWebRtcOnlyAddresses = 3
		metrics := newExtenderActivationMetrics(prometheus.NewRegistry())
		settings.metrics = metrics
		service := newExtenderActivateService(settings)

		// every tcp path fails, as behind nat, and the webrtc test passes for
		// whatever the cap lets through, the forward from the caller's address
		webRtcDials := 0
		service.testProbes = func(clientIp netip.Addr, ipVersion int) *extenderActivationProbes {
			probes := testFakeExtenderProbes(errors.New("connection refused"))(clientIp, ipVersion)
			probes.webRtc = func(ctx context.Context) (string, error) {
				webRtcDials += 1
				return netip.AddrPortFrom(clientIp, 443).String(), nil
			}
			// no webRtcOnlyRoom: the activation reads the operator's real cap
			return probes
		}

		// another network's extender on both families: two addresses
		baseTime := server.NowUtc().Add(-time.Hour)
		webRtcAddress := func(ip string) *model.NetworkExtenderAddress {
			addr := netip.MustParseAddr(ip)
			ipVersion := 4
			if addr.Is6() {
				ipVersion = 6
			}
			return &model.NetworkExtenderAddress{
				IpVersion:    ipVersion,
				Ip:           addr,
				Carriers:     []string{connect.ExtenderCarrierWebRtc},
				ActivateTime: baseTime,
				Active:       true,
			}
		}
		model.Testing_CreateNetworkExtender(
			ctx,
			&model.NetworkExtender{
				ExtenderId:  server.NewId(),
				NetworkId:   server.NewId(),
				ClientId:    server.NewId(),
				PublicKey:   []byte("extender-public-key-webrtc-cap-other"),
				CreateTime:  baseTime,
				TcpPort:     443,
				UdpPort:     443,
				DnsPort:     53,
				DnsTld:      connect.DefaultExtenderDnsTld,
				CountryCode: "US",
				Active:      true,
			},
			[]*model.NetworkExtenderAddress{
				webRtcAddress("192.0.2.80"),
				webRtcAddress("2001:db8:80::1"),
			},
		)

		account := newTestExtenderAccount(ctx)
		activate := func(host *testExtenderHost, clientIp string) *ExtenderActivateResult {
			args := host.activateArgs()
			args.Carriers = []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc}
			result, err := service.activate(args, host.session(ctx, clientIp))
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		capRefusals := func(family string) float64 {
			return testutil.ToFloat64(metrics.activations.WithLabelValues(connect.ExtenderCarrierWebRtc, extenderActivationOutcomeCap, family))
		}
		refusedAtTheCap := func(name string, result *ExtenderActivateResult) {
			if result.Activated {
				t.Fatalf("%s: activated on webrtc past the cap", name)
			}
			for _, want := range []string{
				ErrExtenderWebRtcOnlyCap.Error(),
				"(3 addresses accepted, the cap is 3 addresses)",
			} {
				if !strings.Contains(result.Error, want) {
					t.Fatalf("%s: refusal = %q, want it to name %q", name, result.Error, want)
				}
			}
		}

		host := account.newHost(t, ctx)
		// two addresses on one extender: room for a third
		if result := activate(host, "198.51.100.80"); !result.Activated {
			t.Fatalf("the first address on webrtc was refused: %s", result.Error)
		}
		connect.AssertEqual(t, webRtcDials, 1)
		connect.AssertEqual(t, model.CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, nil, 0), 3)

		// at the cap, the same family again replaces its own address
		if result := activate(host, "198.51.100.80"); !result.Activated {
			t.Fatalf("the same family at the cap was refused: %s", result.Error)
		}
		connect.AssertEqual(t, webRtcDials, 2)

		// its other family would be a fourth address
		refusedAtTheCap("the host's other family", activate(host, "2001:db8:81::1"))
		connect.AssertEqual(t, webRtcDials, 2)
		connect.AssertEqual(t, capRefusals("ipv6"), float64(1))

		// and a new host's address a fourth, on a third extender
		refusedAtTheCap("a new host", activate(account.newHost(t, ctx), "198.51.100.81"))
		connect.AssertEqual(t, webRtcDials, 2)
		connect.AssertEqual(t, capRefusals("ipv4"), float64(1))
		connect.AssertEqual(t, model.CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, nil, 0), 3)
	})
}

// Two activations of two different keys, whose tcp paths fail, sent together
// with room for one more address on webrtc without tcp: both find the room
// before either stores, and both pass the webrtc test (held here until both
// have asked the cap). Root cause: the cap was asked only before the webrtc
// test, so both stored, one address past the cap; two activations of one key
// on one family replace one address and could not pass it. Observable: one is
// activated; the other is refused unstored, naming the cap and that its
// webrtc test passed, counted at the webrtc stage as the cap; the addresses
// on webrtc without tcp are at the cap.
func TestExtenderActivationsOfTwoKeysSentTogetherKeepTheWebRtcCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderConfig(t, nil)

		settings := DefaultExtenderActivateSettings()
		settings.MaxWebRtcOnlyAddresses = 3
		metrics := newExtenderActivationMetrics(prometheus.NewRegistry())
		settings.metrics = metrics
		service := newExtenderActivateService(settings)

		// every tcp path fails, as behind nat; each webrtc test, which runs
		// after its activation asked the cap, waits until both have arrived
		arrived := make(chan struct{}, 2)
		release := make(chan struct{})
		service.testProbes = func(clientIp netip.Addr, ipVersion int) *extenderActivationProbes {
			probes := testFakeExtenderProbes(errors.New("connection refused"))(clientIp, ipVersion)
			probes.webRtc = func(ctx context.Context) (string, error) {
				arrived <- struct{}{}
				select {
				case <-release:
					return netip.AddrPortFrom(clientIp, 443).String(), nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			// no webRtcOnlyRoom: the activation reads the operator's real cap
			return probes
		}

		// another network's extender on both families: room for one more
		baseTime := server.NowUtc().Add(-time.Hour)
		model.Testing_CreateNetworkExtender(
			ctx,
			&model.NetworkExtender{
				ExtenderId:  server.NewId(),
				NetworkId:   server.NewId(),
				ClientId:    server.NewId(),
				PublicKey:   []byte("extender-public-key-webrtc-cap-race"),
				CreateTime:  baseTime,
				TcpPort:     443,
				UdpPort:     443,
				DnsPort:     53,
				DnsTld:      connect.DefaultExtenderDnsTld,
				CountryCode: "US",
				Active:      true,
			},
			[]*model.NetworkExtenderAddress{
				{
					IpVersion:    4,
					Ip:           netip.MustParseAddr("192.0.2.90"),
					Carriers:     []string{connect.ExtenderCarrierWebRtc},
					ActivateTime: baseTime,
					Active:       true,
				},
				{
					IpVersion:    6,
					Ip:           netip.MustParseAddr("2001:db8:90::1"),
					Carriers:     []string{connect.ExtenderCarrierWebRtc},
					ActivateTime: baseTime,
					Active:       true,
				},
			},
		)

		account := newTestExtenderAccount(ctx)
		hosts := []*testExtenderHost{account.newHost(t, ctx), account.newHost(t, ctx)}
		clientIps := []string{"198.51.100.90", "198.51.100.91"}
		results := make([]*ExtenderActivateResult, len(hosts))
		raised := make([]any, len(hosts))
		var activations sync.WaitGroup
		for i, host := range hosts {
			activations.Add(1)
			go func() {
				defer activations.Done()
				raised[i] = server.HandleError(func() {
					args := host.activateArgs()
					args.Carriers = []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc}
					result, err := service.activate(args, host.session(ctx, clientIps[i]))
					if err != nil {
						panic(err)
					}
					results[i] = result
				})
			}()
		}
		for range hosts {
			select {
			case <-arrived:
			case <-time.After(time.Minute):
				close(release)
				activations.Wait()
				t.Fatalf("both activations did not reach their webrtc tests: %v", raised)
			}
		}
		close(release)
		activations.Wait()

		activated := 0
		for i, result := range results {
			if raised[i] != nil || result == nil {
				t.Fatalf("activation %d raised: %v", i, raised[i])
			}
			if result.Activated {
				activated += 1
				continue
			}
			for _, want := range []string{
				"the webrtc carrier passed, and the address was not stored: ",
				ErrExtenderWebRtcOnlyCap.Error(),
				"(3 addresses accepted, the cap is 3 addresses)",
			} {
				if !strings.Contains(result.Error, want) {
					t.Fatalf("activation %d: refusal = %q, want it to name %q", i, result.Error, want)
				}
			}
		}
		connect.AssertEqual(t, activated, 1)
		connect.AssertEqual(t, model.CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, nil, 0), 3)
		connect.AssertEqual(t, testutil.ToFloat64(metrics.activations.WithLabelValues(connect.ExtenderCarrierWebRtc, extenderActivationOutcomeCap, "ipv4")), float64(1))
		connect.AssertEqual(t, testutil.ToFloat64(metrics.activations.WithLabelValues(extenderActivationStageStore, extenderActivationOutcomeActivated, "ipv4")), float64(1))
	})
}
