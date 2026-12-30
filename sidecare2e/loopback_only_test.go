//go:build sidecar_e2e && sidecar_pending

// The check that a test's network namespace has no way out but loopback, for fixtures that must reach nothing else.

package sidecare2e

import (
	"errors"
	"fmt"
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
	if err := loopbackOnly(); err != nil {
		t.Fatalf("%s needs a private network namespace with only loopback up and no route: %v", fixture, err)
	}
}

// What of requireLoopbackOnly this network namespace doesn't meet, nil for nothing.
func loopbackOnly() error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("list the network interfaces: %w", err)
	}
	loopbackUp := false
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 {
			continue
		}
		if networkInterface.Flags&net.FlagLoopback == 0 {
			return fmt.Errorf("%s is up", networkInterface.Name)
		}
		loopbackUp = true
	}
	if !loopbackUp {
		return errors.New("loopback is down")
	}
	// Linux lists the namespace's IPv4 routes under one header line. Other systems have no namespaces to check.
	routes, err := os.ReadFile("/proc/net/route")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the namespace's routes: %w", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(routes)), "\n"); 1 < len(lines) {
		return fmt.Errorf("it has %d routes", len(lines)-1)
	}
	return nil
}
