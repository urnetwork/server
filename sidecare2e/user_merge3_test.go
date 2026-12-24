//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-3 (QD-1522, QD-1523): in a network whose document lets its members dial each other, a sidecar's window reaches
// the overlay through its host's hook, and the exception that lets it covers the network's own block alone. What crosses
// between them says neither the words nor the address. No provider carries an overlay flow out: today's refuses it as
// not public and counts what the drop would decide, and an enforcing exit drops it and reports nobody.

package sidecare2e

import (
	"bytes"
	"net/netip"
	"slices"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Members dial each other's hosts, and nothing routes a shared address. Without a document a host passes whatever its own
// network's flows name, its LAN included (§17.6's rule 4), so there the block decides nothing.
const merge3Policy = `{"grants": [{"src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"]}]}`

// See the file's comment.
func TestE2eUserMerge3(t *testing.T) {
	stock := newUserVariantRun(t, "MERGE-3", "default")
	requireLoopbackOnly(t, "the bridge and exit fixture")
	finish := closeMerge1(t, "MERGE-3")
	fixture := sidecartest.NewNet(t.Context(), nil)
	defer fixture.Close()
	world := sidecartest.NewBridgeNet(t, fixture, nil)
	defer world.Close()
	block := world.Settings().Block
	overlay := netip.MustParseAddr("100.80.7.20")
	// the shared addresses on either side of the block
	outsides := []netip.Addr{block.Addr().Prev(), netip.MustParseAddr("100.81.0.0")}
	if !block.Contains(overlay) || slices.ContainsFunc(outsides, block.Contains) {
		t.Fatalf("the overlay block is %s", block)
	}
	hostDevice, subject := world.AddDevice("host"), world.AddDevice("subject")
	startHost := func() *sidecartest.BridgeNetHost {
		host := world.StartHost(hostDevice, &sidecartest.BridgeNetHostSettings{Address: overlay})
		for _, outside := range outsides {
			host.AddLan(outside)
		}
		return host
	}
	host := startHost()
	if plan := world.SaveAclPolicy(merge3Policy); !plan.Rows.GetHasDocument() {
		t.Fatal("the saved head holds no document")
	}
	world.Follow()
	capture := fixture.Capture()
	capture.Forbid("the host's overlay address", []byte(overlay.String()))
	window := world.OpenWindow("configured", subject, host, nil)
	upstreamPort := host.Upstream.TcpPort()

	deliver := func(content string) {
		t.Helper()
		conn, err := window.DialTcp(netip.AddrPortFrom(overlay, upstreamPort))
		if err != nil {
			t.Fatalf("the window did not reach the host over the overlay: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if !host.Upstream.WaitFor(world.Settings().WaitTimeout, func(accepts []sidecartest.BridgeNetAccept, _ [][]byte) bool {
			return slices.ContainsFunc(accepts, func(accept sidecartest.BridgeNetAccept) bool { return bytes.Equal(accept.Bytes, []byte(content)) })
		}) {
			t.Fatalf("%q never reached the host's service", content)
		}
	}
	// In a chaos run the host's process ends at one of two points and starts again, and the person opens the window
	// again and sends more words: the exception covers the same block, and what the new process decides is all the case
	// reads.
	restarts := func(point uint64) {
		t.Helper()
		if !stock.Picks(point, 2) {
			return
		}
		host.Close()
		select {
		case <-host.Client.Client.Done():
		case <-t.Context().Done():
			t.Fatal("the host's client outlived its process")
		}
		window.Close()
		host = startHost()
		world.Follow()
		window, upstreamPort = world.OpenWindow("configured", subject, host, nil), host.Upstream.TcpPort()
		deliver(capture.CanaryText("words to the host that started again"))
		stock.AddFaults(1)
	}
	restarts(0)
	deliver(capture.CanaryText("words to the overlay"))
	restarts(1)
	for _, outside := range outsides {
		if err := window.SendSyn(netip.AddrPortFrom(outside, upstreamPort)); err != nil {
			t.Fatalf("the network's own window kept %s from its host: %v", outside, err)
		}
	}
	// the hook decides every flow of the network's own, and opens the overlay's alone
	decisions := host.WaitDecisions(window.Client.ClientId, func(decisions []*sidecartest.BridgeNetDecision) bool {
		return !slices.ContainsFunc(outsides, func(outside netip.Addr) bool {
			return !slices.ContainsFunc(decisions, func(decision *sidecartest.BridgeNetDecision) bool { return decision.To.Addr() == outside })
		})
	})
	overlayOpened := false
	for _, decision := range decisions {
		overlayOpened = overlayOpened || decision.To.Addr() == overlay && decision.Sealed && decision.Opens()
		if decision.To.Addr() != overlay && decision.Opens() {
			t.Errorf("the host's hook opened %s, outside the overlay", decision.To)
		}
	}
	if !overlayOpened {
		t.Errorf("the host's hook opened no sealed flow to %s", overlay)
	}
	deliver(capture.CanaryText("words after its neighbours"))
	for _, dial := range host.Dials() {
		if address, err := netip.ParseAddrPort(dial.Address); err == nil && slices.Contains(outsides, address.Addr().Unmap()) {
			t.Errorf("the host dialed %s, outside the overlay", dial.Address)
		}
	}
	if len(capture.FrameSizes(window.Client.ClientId, host.Client.ClientId)) == 0 {
		t.Error("the exchange carried no frame from the window to its host, so its capture proves nothing")
	}
	for _, finding := range capture.Scan() {
		t.Errorf("between the window and its host: %s", finding)
	}

	// a client that names the overlay public still ends at the exit
	enforcing, counting := world.StartExit("enforcing exit", true), world.StartExit("ordinary provider", false)
	for _, exit := range []*sidecartest.BridgeNetExit{enforcing, counting} {
		exit.AddLan(overlay)
		port := exit.Upstream.TcpPort()
		public := world.OpenWindow("public forwarding", subject, nil, &sidecartest.BridgeNetWindowArgs{Exit: exit})
		if err := public.SendSyn(netip.AddrPortFrom(overlay, port)); err != nil {
			t.Fatalf("the client's own rules kept its overlay flow from the exit: %v", err)
		}
		// the same client's exception ends where the overlay does
		for _, outside := range outsides {
			if err := public.SendSyn(netip.AddrPortFrom(outside, port)); err == nil {
				t.Errorf("the client sent a packet to %s, outside the overlay it names", outside)
			}
		}
		if !exit.WaitReason(connect.SecurityPolicyReasonSharedAddressSpace, port) {
			t.Fatal("the exit never judged the overlay flow by its address")
		}
		incidentCount := exit.ReasonCount(connect.SecurityPolicyReasonNotPublic, port)
		if exit == enforcing && incidentCount != 0 {
			t.Errorf("the enforcing exit reported %d overlay packets in place of dropping them", incidentCount)
		}
		if exit == counting {
			if !exit.WaitReason(connect.SecurityPolicyReasonNotPublic, port) {
				t.Error("the ordinary provider did not refuse the overlay flow as not public")
			}
			incidentCount = exit.ReasonCount(connect.SecurityPolicyReasonNotPublic, port)
			if shadowCount := exit.ReasonCount(connect.SecurityPolicyReasonSharedAddressSpace, port); shadowCount != incidentCount {
				t.Errorf("the ordinary provider reported %d overlay packets and counted %d the drop would take", incidentCount, shadowCount)
			}
		}
		if dials, accepts := exit.Dials(), exit.Upstream.Accepts(); len(dials) != 0 || len(accepts) != 0 {
			t.Errorf("the exit dialed %+v and its service took %d connections", dials, len(accepts))
		}
	}

	// the check every public way out shares: neither the overlay nor a documentation range is public
	for _, address := range []string{"2001:db8::", "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", "3fff::", "3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff", "100.80.7.20"} {
		if connect.SidecarEgressPublic(netip.MustParseAddr(address)) {
			t.Errorf("%s passes as a public address", address)
		}
		if err := connect.ProviderDialControl("tcp", netip.AddrPortFrom(netip.MustParseAddr(address), 443).String(), nil); err == nil {
			t.Errorf("a provider would dial %s", address)
		}
	}
	finish()
	stock.Complete()
}
