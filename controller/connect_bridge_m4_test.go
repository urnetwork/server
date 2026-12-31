//go:build sidecar_pending

package controller

// BRIDGE-M4-22's rows on T3 (§22.4; FS-38, FS-56, S8, FI-11, I-12, D-BRIDGE-17, D-BRIDGE-21): sidecartest's BridgeNet,
// the same schedules and scenario sidecartest runs on T2, with every control frame its clients send, each contract they
// ask for among them, answered by server's controller on the private stack (ConnectControlFrames, as api's control
// route hands it). Each sidecar's own client and each window client is a network_client row of a network created under
// the bridge network's own id, a window a child whose stored acl_subject_client_id is its subject's, so C13's seals are
// the ones server writes from its rows (PROTO-M4-02) and the host's provide keys the ones its live client registered.
// The operator's minted contracts go around the controller, through the host's provide secret, which the test stack
// holds and nothing in server hands out.
//
// What is not server's here: the authorization log runs on sidecartest's FakeApi, not server's sequencer, which this
// package cannot import (server/api imports it); the exchange is sidecartest's in-process one, not server's, so the
// frames these clients send pass no resident, and a client's key reaches server through the platform, which stores it
// as the controller stores a ClientKey published in band. Run under -tags sidecar_pending through .stack/server-test.sh.

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/bridgetest"
)

// server's platform for a BridgeNet (package bridgetest), on this package's controller.
func newBridgeM4Platform(t testing.TB, ctx context.Context) *bridgetest.Platform {
	return bridgetest.NewPlatform(t, ctx, bridgeTestController())
}

func bridgeTestController() *bridgetest.Controller {
	return &bridgetest.Controller{
		ConnectControlFrames: ConnectControlFrames,
		NewAclContractGate:   NewAclContractGate,
		SetAclContractGate:   SetAclContractGate,
	}
}

// The settings of a Net whose clients ask server's controller. An actor waits there for Postgres, where no barrier sees it:
// on a busy machine a contract can take longer than the 2 s after which the driver takes such an actor for blocked and lets
// the next one run.
func newBridgeTestNetSettings() *sidecartest.NetSettings {
	settings := sidecartest.DefaultNetSettings()
	settings.Barriers.StallTimeout = sidecartest.Scaled(30 * time.Second)
	return settings
}

// Runs builder's schedule on a Net of its own whose BridgeNet takes server's platform, failing t with its trace.
func bridgeM4RunSchedule(t testing.TB, ctx context.Context, name string, builder fault.Builder) {
	t.Helper()
	net := sidecartest.NewNet(ctx, newBridgeTestNetSettings())
	defer net.Close()
	settings := sidecartest.DefaultBridgeNetSettings()
	settings.Platform = newBridgeM4Platform(t, ctx)
	sidecartest.SetNetBridgeSettings(net, settings)
	defer sidecartest.SetNetBridgeSettings(net, nil)
	if result := fault.Run(ctx, builder(net), net); result.Err != nil {
		t.Fatalf("%s on T3: %s", name, result)
	}
}

// FS-38's M4 part on server's CreateContract: the twin, whose delegation server copies into its contract unchanged,
// and each refusal of a delegation naming another key, lapsed, or naming another target or network.
func TestFs38OnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		bridgeM4RunSchedule(t, ctx, "FS-38's twin", fault.Fs38ValidDelegation)
		bridgeM4RunSchedule(t, ctx, "FS-38", fault.Fs38Case.Build)
	})
}

// FS-38's forged case, beyond the catalog's T2: the operator's contracts minted through the host's provide secret,
// whose client is a row of the network, beside server's honest ones.
func TestFs38ForgedOnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		bridgeM4RunSchedule(t, ctx, "FS-38's forged", fault.Fs38ForgedCase.Build)
	})
}

// FS-56 on server's CreateContract: the held dial reset by a real SidecarRevoke, and its twin forwarding.
func TestFs56OnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		bridgeM4RunSchedule(t, ctx, "FS-56", fault.Fs56Case.Build)
		bridgeM4RunSchedule(t, ctx, "FS-56's twin", fault.Fs56UnrevokedDialForwards)
	})
}

// S8 on T3: sidecartest's flow under the scenario harness, every contract its clients ask for server's.
func TestScenarioS8OnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		settings := sidecartest.DefaultBridgeNetSettings()
		settings.Platform = newBridgeM4Platform(t, ctx)
		sidecartest.RunScenario(t, sidecartest.BridgeScenarioS8(settings), nil)
	})
}

// A client closes its contracts as its world ends, once the run's context is canceled, on a goroutine nothing recovers.
// The platform answers such a call with the end as its error: a raise there ended the test program, and every test after
// it with it.
func TestBridgeControlAfterTheRunEndedIsAnErrorOnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		endedCtx, cancel := context.WithCancel(ctx)
		platform := newBridgeM4Platform(t, endedCtx)
		cancel()
		frames := []*protocol.Frame{closeContractFrame(t, server.NewId())}
		defer returnConnectControlFrames(frames)
		answers, err := platform.Control(ctx, connect.Id(server.NewId()), frames)
		defer returnConnectControlFrames(answers)
		if !server.IsDoneError(err) || 0 < len(answers) {
			t.Fatalf("a close sent after the run ended was answered %d frames, %v", len(answers), err)
		}
	})
}

// I-12 around the flow path: once a window's contracts exist, its TCP, UDP and ICMP flows through the host's hook and
// NAT acquire no PostgreSQL connection, under server's process-wide tripwire, with control held at a barrier
// (bridgeM4FlowPathRounds).
func TestBridgeFlowPathReadsNoPostgresOnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		bridgeM4FlowPathRounds(t, ctx, sidecartest.DefaultBridgeNetSettings(), false)
	})
}

// The flow path's second round with its echo lost: an echo's path may lose it by design with nothing wrong on the bridge
// (the host's NAT drops a reply its session to a new window cannot seal yet, and darwin's kernel drops one at a full
// datagram ICMP socket; sidecartest's BridgeNetSettings.EchoResendInterval), and the round's wait, which sent the echo
// once, waited out its bound for an answer. Here the echo is lost outright, never sent: the wait that sends nothing sees
// no answer, and the round's wait sends it again and is answered, on the flow the first round's echo opened, its copies
// acquiring no PostgreSQL connection inside the tripwire.
func TestBridgeFlowPathLostEchoSentAgainOnT3(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		settings := sidecartest.DefaultBridgeNetSettings()
		// each lost echo costs the wait one interval
		settings.EchoResendInterval = 20 * time.Millisecond
		bridgeM4FlowPathRounds(t, ctx, settings, true)
	})
}

// A window's two rounds of TCP, UDP and ICMP to a host, on a BridgeNet of server's platform built from settings, failing
// t: the first makes the contracts, both ways, through server's controller, which reads Postgres; the second runs on the
// flows the first opened under server's process-wide tripwire and acquires no PostgreSQL connection.
//
// Control waits at the platform's barrier while the tripwire is armed (bridgetest.Platform.HoldControl), and the second
// round must finish on the contracts the first made. Without it the tripwire counted the controller's reads for a
// successor contract connect asks on its own time once the first round's last reply takes a contract, whenever those
// reads came after it was armed. So a contract the host asks the window for inside the tripwire, as connect asks a
// successor, must wait at the barrier, and be answered once released.
//
// Each echo is sent again while its wait has no answer (sidecartest's BridgeNetWindow.WaitEchoAnswered), since its
// path may lose it by design, so the second round's copies ride the flow the first round's echo opened inside the
// tripwire. loseSecondEcho loses the second round's echo outright, never sending it, so only a copy its wait sends can
// be answered.
func bridgeM4FlowPathRounds(t testing.TB, ctx context.Context, settings *sidecartest.BridgeNetSettings, loseSecondEcho bool) {
	t.Helper()
	net := sidecartest.NewNet(ctx, nil)
	defer net.Close()
	platform := newBridgeM4Platform(t, ctx)
	settings.Platform = platform
	world := sidecartest.NewBridgeNet(t, net, settings)
	defer world.Close()
	hostDevice := world.AddDevice("host")
	subject := world.AddDevice("subject")
	host := world.StartHost(hostDevice, &sidecartest.BridgeNetHostSettings{Address: netip.MustParseAddr("100.80.7.20")})
	window := world.OpenWindow("window", subject, host, nil)
	tcpAddress := netip.AddrPortFrom(host.Address, host.Upstream.TcpPort())
	udpAddress := netip.AddrPortFrom(host.Address, host.Upstream.UdpPort())
	// the first round makes the contracts, both ways: control, which reads Postgres
	conn, err := window.DialTcp(tcpAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	udp, err := window.SendUdp(udpAddress, []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	udp.SetReadDeadline(time.Now().Add(settings.WaitTimeout))
	buffer := make([]byte, settings.ReadByteCount)
	if _, err := udp.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if err := window.SendEcho(host.Address, 1); err != nil || !window.WaitEchoAnswered(host.Address, 1, settings.WaitTimeout) {
		t.Fatalf("the first echo: %v, sent again %d times", err, window.EchoResendCount())
	}
	firstResendCount := window.EchoResendCount()

	// released after the tripwire stops, and before the world closes, which waits for every control call
	release := platform.HoldControl(settings.WaitTimeout)
	defer release()
	attempts, stop := server.DenyPostgresForTest(t)
	// the host asks the window a contract inside the tripwire, as connect asks a sequence's successor on its own time:
	// the hold keeps it waiting, so it reads nothing until release, while the round runs on the first round's contracts
	askHeld := make(chan struct{})
	var askHeldOnce sync.Once
	askCtx := context.WithValue(ctx, bridgetest.ControlHeldKey{}, func() {
		askHeldOnce.Do(func() { close(askHeld) })
	})
	asked := make(chan error, 1)
	go func() {
		asked <- platform.AskContract(askCtx, host.Client.ClientId, window.Client.ClientId, settings.ContractByteCount)
	}()
	select {
	case <-askHeld:
	case <-time.After(settings.WaitTimeout):
		stop()
		t.Fatal("the contract asked inside the tripwire never waited at the hold")
	}
	if _, err := conn.Write([]byte("second")); err != nil {
		stop()
		t.Fatal(err)
	}
	if _, err := udp.Write([]byte("second")); err != nil {
		stop()
		t.Fatal(err)
	}
	udp.SetReadDeadline(time.Now().Add(settings.WaitTimeout))
	n, err := udp.Read(buffer)
	// a lost echo has no copy, so the wait that sends nothing sees none answered in twice the time the round's wait
	// takes to send it again, as it would in any time
	if loseSecondEcho && window.WaitEchoReply(2, 2*settings.EchoResendInterval) {
		stop()
		t.Fatal("an echo never sent was answered: the test proves nothing")
	}
	echoed := (loseSecondEcho || window.SendEcho(host.Address, 2) == nil) && window.WaitEchoAnswered(host.Address, 2, settings.WaitTimeout)
	delivered := host.Upstream.WaitFor(settings.WaitTimeout, func(accepts []sidecartest.BridgeNetAccept, datagrams [][]byte) bool {
		return 0 < len(accepts) && string(accepts[0].Bytes) == "firstsecond"
	})
	stop()
	heldControlCount := release()
	select {
	case err := <-asked:
		if err != nil {
			t.Fatalf("the contract asked inside the tripwire, once released: %v", err)
		}
	case <-time.After(settings.WaitTimeout):
		t.Fatal("the contract asked inside the tripwire was never answered once released")
	}
	resendCount := window.EchoResendCount() - firstResendCount
	t.Logf("the second round: its echo sent again %d times, control held %d calls", resendCount, heldControlCount)
	if err != nil || string(buffer[:n]) != "second" || !echoed || !delivered {
		t.Fatalf("the second round: datagram %q %v, echo %t (sent again %d times), tcp %t, control held %d calls", buffer[:n], err, echoed, resendCount, delivered, heldControlCount)
	}
	if loseSecondEcho {
		if resendCount == 0 {
			t.Fatal("the lost echo was answered with no copy sent again: the test proves nothing")
		}
		echoDecisions := slices.DeleteFunc(host.Decisions(window.Client.ClientId), func(decision *sidecartest.BridgeNetDecision) bool {
			return decision.Protocol != connect.IpProtocolIcmp
		})
		if len(echoDecisions) != 1 || !echoDecisions[0].Opens() {
			t.Fatalf("the lost echo's copies did not ride the flow the first echo opened: the host decided %d echo flows of the window", len(echoDecisions))
		}
	}
	if count := attempts(); count != 0 {
		t.Fatalf("the flow path acquired PostgreSQL %d times, its second echo sent again %d times", count, resendCount)
	}
}
