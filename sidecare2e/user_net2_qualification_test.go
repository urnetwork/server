//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"testing"
)

const (
	net2StockApproved = "after the first office route was approved"
	net2StockReturned = "after office1 returned on the dedicated route"
	net2StockRevoked  = "after office1 was revoked and office2 remained available"
)

// Records the requested checkpoint and the outage the authorized client observed.
type net2StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	checked    bool
	faults     int
}

// Direct ordinary runs keep the original journey. Stock runs explicitly supply
// the hosted stack variant, checkpoint seed and chaos mode.
func readUserNet2StockRun(t testing.TB) *net2StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("NET-2 requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{net2StockApproved, net2StockReturned, net2StockRevoked}
	return &net2StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// A stock run probes only its selected checkpoint.
func (self *net2StockRun) at(checkpoint string) bool {
	return self != nil && self.checkpoint == checkpoint
}

// The enrolled client reads the same reply from the same office address over
// fresh TCP flows. Full stops only the fixture listener and observes a refusal
// on a new flow while the already established stream still answers.
func (self *net2StockRun) checkLan(t testing.TB, ctx context.Context, world *ItBridgeWorld, cleo *itBridgeDevice,
	office *itBridgeTarget, established *net2LanConnection) {
	t.Helper()
	service := office.service
	loopback := service.TcpAddress()
	if self.checked || !loopback.Addr().IsLoopback() || established.clientName != cleo.name {
		t.Fatal("NET-2 needs one selected checkpoint on Cleo's authorized office fixture")
	}
	destination := established.address
	nonce := "net2-stock-" + self.seed
	incarnation := service.incarnation.Load()
	want := fmt.Sprintf("%s %s %d %s\n", itBridgeAnswerWord, service.owner, incarnation, nonce)
	checkRead := func(wantArrivals int) {
		t.Helper()
		probe := openNet2Lan(t, ctx, world, cleo, destination)
		defer probe.conn.Close()
		if reply := probe.readReply(t, office, nonce); reply != want {
			t.Fatalf("NET-2 read back %q from the authorized LAN, want %q", reply, want)
		}
		checkNet2StockArrivals(t, service, cleo.name, destination, nonce, incarnation, wantArrivals)
	}
	checkRead(1)
	t.Logf("NET-2 Cleo verified the exact reply from %s's authorized LAN %s", office.name, self.checkpoint)
	if self.chaos {
		beforeDials := len(office.device.dialer.Dials())
		if err := service.stopNet2TcpListener(); err != nil {
			t.Fatalf("stop the owned NET-2 LAN listener: %v", err)
		}
		dialCtx, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
		conn, err := cleo.currentWire().DialTcp(dialCtx, destination)
		cancel()
		if conn != nil {
			conn.Close()
			t.Fatal("Cleo got a new connection while the NET-2 LAN listener was stopped")
		}
		var operation *net.OpError
		// The bridge's Tun preserves the stack's refusal as the cause text
		// of a connect OpError, rather than a system errno.
		if !errors.As(err, &operation) || operation.Op != "connect" || operation.Net != "tcp" ||
			operation.Addr == nil || operation.Addr.String() != destination.String() ||
			operation.Err == nil || operation.Err.Error() != "connection was refused" {
			t.Fatalf("Cleo did not observe an explicit connect refusal to %s: %v", destination, err)
		}
		if !slices.ContainsFunc(office.device.dialer.Dials()[beforeDials:], func(dial *ItBridgeDial) bool {
			return dial.Network == "tcp" && dial.Address == destination.String() && dial.Owner == service.owner
		}) {
			t.Fatal("the refused connection did not arrive at the authorized office router")
		}
		checkNet2StockArrivals(t, service, cleo.name, destination, nonce, incarnation, 1)
		t.Logf("NET-2 Cleo observed connection refused and received zero app bytes %s", self.checkpoint)
		established.readReply(t, office, nonce+"-established")
		t.Logf("NET-2 Cleo's established TCP flow still answered during the listener outage %s", self.checkpoint)
		if err := service.startNet2TcpListener(loopback); err != nil {
			t.Fatalf("restore the NET-2 LAN listener on %s: %v", loopback, err)
		}
		if restored := service.TcpAddress(); restored != loopback {
			t.Fatalf("the NET-2 LAN listener returned at %s, want %s", restored, loopback)
		}
		checkRead(2)
		self.faults++
		t.Logf("NET-2 Cleo recovered the exact reply from %s's authorized LAN %s", office.name, self.checkpoint)
	}
	self.checked = true
}

// Matches the exact nonce and authorized tuple on the fixture server's side.
func checkNet2StockArrivals(t testing.TB, service *itBridgeService, clientName string, destination netip.AddrPort,
	nonce string, incarnation int64, want int) {
	t.Helper()
	count := 0
	for _, arrival := range service.Arrivals() {
		if arrival.Nonce != nonce {
			continue
		}
		if arrival.Network != "tcp" || arrival.Client != clientName || arrival.Destination != destination.String() ||
			arrival.Incarnation != incarnation || !arrival.Peer.Addr().IsLoopback() {
			t.Fatalf("the exact NET-2 request reached a different fixture tuple: %+v", arrival)
		}
		count++
	}
	if count != want {
		t.Fatalf("the NET-2 LAN saw %d requests for the exact nonce, want %d", count, want)
	}
}

// Closes the selected fixture's accept socket. Existing accepted connections
// remain owned by the service and still answer requests.
func (self *itBridgeService) stopNet2TcpListener() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.tcp.Close()
}

// Restores the exact listener on the same owned loopback address.
func (self *itBridgeService) startNet2TcpListener(address netip.AddrPort) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(address))
	if err != nil {
		return err
	}
	self.tcp = listener
	self.workers.Go(func() { self.acceptTcp(listener) })
	return nil
}

// Reports qualification after the inherited route lifecycle and the readback.
func (self *net2StockRun) report(t testing.TB) {
	t.Helper()
	if self == nil || t.Failed() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.checked || self.faults != want {
		t.Fatalf("NET-2 did not complete its selected route check with %d outages: saw %d", want, self.faults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"NET-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}
