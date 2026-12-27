//go:build sidecar_e2e && sidecar_pending

// The check that a test's network namespace has no way out but loopback, for fixtures that must reach nothing else.

package sidecare2e

import (
	"net"
	"os"
	"strings"
	"testing"
)

// Fails unless loopback is the only way out of the test's network namespace: it is up, every other interface is down,
// and the namespace has no route. A container's kernel lists its fallback tunnels (tunl0, gre0) in every namespace,
// down and undeletable, so the count of interfaces says nothing about what a dial can reach.
func requireLoopbackOnly(t testing.TB, fixture string) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("%s: list the network interfaces: %v", fixture, err)
	}
	loopbackUp := false
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 {
			continue
		}
		if networkInterface.Flags&net.FlagLoopback == 0 {
			t.Fatalf("%s needs a private network namespace with only loopback up, and %s is up", fixture, networkInterface.Name)
		}
		loopbackUp = true
	}
	if !loopbackUp {
		t.Fatalf("%s needs a private network namespace with loopback up", fixture)
	}
	// Linux lists the namespace's IPv4 routes under one header line. Other systems have no namespaces to check.
	routes, err := os.ReadFile("/proc/net/route")
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("%s: read the namespace's routes: %v", fixture, err)
	}
	if lines := strings.Split(strings.TrimSpace(string(routes)), "\n"); 1 < len(lines) {
		t.Fatalf("%s needs a private network namespace with no route, and it has %d", fixture, len(lines)-1)
	}
}
