package model

// The WireGuard config of a hosted proxy names no mtu, without a database
// (proxyWgConfigText).

import (
	"net/netip"
	"strings"
	"testing"
)

// The config names no MTU, with or without a secret: it stays a standard
// WireGuard config, and the client keeps its own default (owner, 2026-12-07:
// "Keep the 1420 default + clamp"). The proxy clamps the tcp mss to the tunnel
// instead (server/proxy wg_mss_clamp.go).
func TestProxyWgConfigNamesNoMtu(t *testing.T) {
	clientIpv4 := Ipv4ToInt(netip.MustParseAddr("10.66.1.3"))
	for _, presharedKey := range []bool{false, true} {
		wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, presharedKey)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(wgConfig.Config, "\n") {
			key, _, _ := strings.Cut(line, "=")
			if strings.EqualFold(strings.TrimSpace(key), "MTU") {
				t.Errorf("the config (secret %t) names an mtu: %q", presharedKey, strings.TrimSpace(line))
			}
		}
	}
}
