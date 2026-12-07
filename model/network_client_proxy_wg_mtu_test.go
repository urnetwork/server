package model

// The WireGuard config of a hosted proxy names the tunnel's mtu, without a
// database (proxyWgConfigText).

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// The [Interface] section names the tunnel mtu, once, with or without a
// secret. A config that names none leaves the client at its own default, 1420
// for wg-quick and the desktop apps, above the 1280 byte packets the tunnel
// carries.
func TestProxyWgConfigNamesTheTunnelMtu(t *testing.T) {
	clientIpv4 := Ipv4ToInt(netip.MustParseAddr("10.66.1.3"))
	for _, presharedKey := range []bool{false, true} {
		wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, presharedKey)
		if err != nil {
			t.Fatal(err)
		}
		peerIndex := strings.Index(wgConfig.Config, "[Peer]")
		if peerIndex < 0 {
			t.Fatalf("the config has no [Peer] section:\n%s", wgConfig.Config)
		}
		mtuLine := fmt.Sprintf("\nMTU = %d\n", connect.DefaultTunnelMtu)
		if strings.Count(wgConfig.Config, "MTU = ") != 1 || !strings.Contains(wgConfig.Config[:peerIndex], mtuLine) {
			t.Errorf("the config (secret %t) does not name the tunnel mtu %d once in [Interface]:\n%s", presharedKey, connect.DefaultTunnelMtu, wgConfig.Config)
		}
	}
	// a WireGuard datagram of a full inner packet, over ipv6 (40 + 8 + 32 bytes
	// of outer headers), fits paths well below 1500 bytes
	if 1400 < connect.DefaultTunnelMtu+80 {
		t.Fatalf("the tunnel mtu %d makes %d byte WireGuard datagrams", connect.DefaultTunnelMtu, connect.DefaultTunnelMtu+80)
	}
}
