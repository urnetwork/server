package proxy

// The tcp mss clamp of a WireGuard peer's packets (wg_mss_clamp.go), on
// synthetic packets.

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The clamp lowers only an mss above the cap, of a syn or syn-ack, wherever
// the option sits, and keeps the checksum right.
func TestClampTcpMss(t *testing.T) {
	syn := wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{2, 4, 0x05, 0x64}, nil)
	if !clampTcpMss(syn, 1240) || wgMssTestMss(syn) != 1240 || !wgMssTestChecksumValid(syn) {
		t.Fatal("a syn's mss 1380 was not clamped to 1240")
	}
	// the value at an odd offset: after a single no-op
	odd := wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{1, 2, 4, 0x05, 0x78, 1, 1, 0}, nil)
	if !clampTcpMss(odd, 1240) || wgMssTestMss(odd) != 1240 || !wgMssTestChecksumValid(odd) {
		t.Fatal("an odd-aligned mss was not clamped with a right checksum")
	}
	// after timestamps and window scale, as gVisor and Linux order them
	ordered := wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x12, []byte{1, 1, 1, 3, 3, 7, 8, 10, 0, 0, 0, 1, 0, 0, 0, 0, 2, 4, 0x05, 0x78}, nil)
	if !clampTcpMss(ordered, 1240) || wgMssTestMss(ordered) != 1240 || !wgMssTestChecksumValid(ordered) {
		t.Fatal("a syn-ack's later mss option was not clamped")
	}

	unchanged := []struct {
		description string
		packet      []byte
	}{
		{description: "an mss within the cap", packet: wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{2, 4, 0x04, 0xb0}, nil)},
		{description: "a syn without an mss", packet: wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{1, 1, 4, 2}, nil)},
		{description: "a data segment", packet: wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x18, []byte{2, 4, 0x05, 0x64}, []byte("data"))},
		{description: "an option past the end of options", packet: wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{0, 0, 2, 4, 0x05, 0x64, 0, 0}, nil)},
		{description: "a truncated option", packet: wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{1, 1, 1, 2}, nil)},
	}
	for _, c := range unchanged {
		before := bytes.Clone(c.packet)
		if clampTcpMss(c.packet, 1240) || !bytes.Equal(before, c.packet) {
			t.Errorf("%s changed", c.description)
		}
	}
	notTcp := buildWgTestPacket(t, "10.55.12.36", "192.0.2.80", "payload")
	notTcp[9] = 17
	if clampTcpMss(notTcp, 1240) {
		t.Error("a udp packet changed")
	}
	fragment := wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{2, 4, 0x05, 0x64}, nil)
	binary.BigEndian.PutUint16(fragment[6:8], 0x0001)
	if clampTcpMss(fragment, 1240) {
		t.Error("a later fragment changed")
	}
	if clampTcpMss(syn[:30], 1240) || clampTcpMss(nil, 1240) {
		t.Error("a truncated packet changed")
	}
	if clampTcpMss(wgMssTestPacket("10.55.12.36", "192.0.2.80", 0x02, []byte{2, 4, 0x05, 0x64}, nil), 0) {
		t.Error("a non-positive cap clamped")
	}
}

// The default device clamps to one packet of the tunnel mtu, and a device
// without settings clamps nothing.
func TestWireGuardMssCapIsTheTunnelMtu(t *testing.T) {
	device := &ProxyDevice{settings: DefaultProxyDeviceSettings()}
	if got, want := device.wireGuardMssCap(), connect.DefaultTunnelMtu-40; got != want {
		t.Fatalf("the default cap is %d, want %d", got, want)
	}
	if got := (&ProxyDevice{}).wireGuardMssCap(); got != 0 {
		t.Fatalf("a device without settings caps at %d", got)
	}
}
