package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// the dropped packets of a direction, all reasons together and each reason
type testWireGuardDrops struct {
	dropped float64
	reasons [wireGuardDropReasonCount]float64
}

func readTestWireGuardDrops(direction string) (drops testWireGuardDrops) {
	if direction == "client_to_destination" {
		drops.dropped = testutil.ToFloat64(proxyWireGuardClientDroppedPackets)
	} else {
		drops.dropped = testutil.ToFloat64(proxyWireGuardDestinationDroppedPackets)
	}
	for reason := range drops.reasons {
		drops.reasons[reason] = testutil.ToFloat64(proxyWireGuardDropReasonCounter(direction, wireGuardDropReason(reason)))
	}
	return
}

// assertWireGuardDrops checks that between before and now the direction
// dropped exactly want under reason, nothing under any other reason, and that
// the reasons add up to the dropped outcome.
func assertWireGuardDrops(t *testing.T, name string, direction string, before testWireGuardDrops, reason wireGuardDropReason, want int) {
	t.Helper()
	after := readTestWireGuardDrops(direction)
	if dropped := after.dropped - before.dropped; dropped != float64(want) {
		t.Errorf("%s: %s dropped %v packets, want %d", name, direction, dropped, want)
	}
	for other := range after.reasons {
		delta := after.reasons[other] - before.reasons[other]
		expected := 0.0
		if wireGuardDropReason(other) == reason {
			expected = float64(want)
		}
		if delta != expected {
			t.Errorf("%s: %s reason %s counted %v, want %v", name, direction, wireGuardDropReasonNames[other], delta, expected)
		}
	}
}

func testWireGuardPackets(count int) [][]byte {
	packets := make([][]byte, count)
	for i := range packets {
		packets[i] = make([]byte, 64)
	}
	return packets
}

// Every WireGuard packet the device drops is counted under the reason it was
// dropped for, on the single and the batch paths, and the reasons add up to
// the dropped outcome: an ended device (device_done), a strict device's closed
// gate (strict_gate), the unique-exit share (share), and the device not taking
// the packet (not_sent).
func TestWireGuardClientDropsAreCountedByReason(t *testing.T) {
	const direction = "client_to_destination"

	doneCtx, cancel := context.WithCancel(context.Background())
	cancel()
	done := &ProxyDevice{ctx: doneCtx}
	before := readTestWireGuardDrops(direction)
	if done.Send(make([]byte, 64)) {
		t.Fatalf("an ended device took a packet")
	}
	if sent := done.SendBorrowedBatch(testWireGuardPackets(3), 0); sent != 0 {
		t.Fatalf("an ended device took %d packets", sent)
	}
	assertWireGuardDrops(t, "ended device", direction, before, wireGuardDropDeviceDone, 4)

	// a strict device's gate starts closed: nothing passes until a confirm
	gated := &ProxyDevice{
		ctx:             context.Background(),
		uniqueExitShare: newUniqueExitShare(time.Now),
		uniqueExitGate:  newUniqueExitGate(),
		sendOwnedPacketForTest: func(packet []byte) bool {
			t.Errorf("a packet passed a closed gate")
			return true
		},
		sendOwnedPacketsForTest: func(packets [][]byte) int {
			t.Errorf("a batch passed a closed gate")
			return len(packets)
		},
	}
	before = readTestWireGuardDrops(direction)
	if gated.Send(make([]byte, 64)) {
		t.Fatalf("a closed gate took a packet")
	}
	// a gated batch is reported consumed, as a policed one is
	if sent := gated.SendBorrowedBatch(testWireGuardPackets(2), 0); sent != 2 {
		t.Fatalf("a closed gate consumed %d packets, want 2", sent)
	}
	assertWireGuardDrops(t, "closed gate", direction, before, wireGuardDropStrictGate, 3)

	start := time.Unix(1_762_380_000, 0)
	share := newUniqueExitShare(func() time.Time { return start })
	share.setRate(1_000_000)
	if !share.allow(250_000) {
		t.Fatalf("the share did not hold its burst")
	}
	policed := &ProxyDevice{
		ctx:             context.Background(),
		uniqueExitShare: share,
	}
	before = readTestWireGuardDrops(direction)
	if policed.Send(make([]byte, 64)) {
		t.Fatalf("an empty share took a packet")
	}
	if sent := policed.SendBorrowedBatch(testWireGuardPackets(5), 0); sent != 5 {
		t.Fatalf("an empty share consumed %d packets, want 5", sent)
	}
	assertWireGuardDrops(t, "share", direction, before, wireGuardDropShare, 6)

	refusing := &ProxyDevice{
		ctx: context.Background(),
		sendOwnedPacketForTest: func(packet []byte) bool {
			return false
		},
		sendOwnedPacketsForTest: func(packets [][]byte) int {
			return 1
		},
	}
	before = readTestWireGuardDrops(direction)
	if refusing.Send(make([]byte, 64)) {
		t.Fatalf("a refused packet was reported sent")
	}
	if sent := refusing.SendBorrowedBatch(testWireGuardPackets(4), 0); sent != 1 {
		t.Fatalf("sent %d packets, want 1", sent)
	}
	assertWireGuardDrops(t, "device refusal", direction, before, wireGuardDropNotSent, 4)
}

// A return packet that cannot reach its peer is counted under its reason: the
// device ended (device_done), or the peer's return attachment changed
// (return_closed).
func TestWireGuardReturnDropsAreCountedByReason(t *testing.T) {
	const direction = "destination_to_client"

	doneCtx, cancel := context.WithCancel(context.Background())
	cancel()
	done := &ProxyDevice{ctx: doneCtx}
	before := readTestWireGuardDrops(direction)
	// an unbuffered receive with no reader and an open notify: only the ended
	// device can answer
	if done.deliverWireGuardReturn(make(chan []byte), make(chan struct{}), make([]byte, 64)) {
		t.Fatalf("an ended device delivered a return packet")
	}
	assertWireGuardDrops(t, "ended device", direction, before, wireGuardDropDeviceDone, 1)

	closedNotify := make(chan struct{})
	close(closedNotify)
	moved := &ProxyDevice{ctx: context.Background()}
	before = readTestWireGuardDrops(direction)
	if moved.deliverWireGuardReturn(make(chan []byte), closedNotify, make([]byte, 64)) {
		t.Fatalf("a closed attachment delivered a return packet")
	}
	assertWireGuardDrops(t, "closed attachment", direction, before, wireGuardDropReturnClosed, 1)
}
