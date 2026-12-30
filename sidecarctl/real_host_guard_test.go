// The guard that every package's tests here have: no lookup, dial or request of theirs reaches a real host.

package main

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/realhosts"
)

// Keeps this package's tests off the network: sidecar's sidecartest/realhosts says what its guard holds.
func TestNoTestReachesARealHost(t *testing.T) {
	realhosts.Check(t)
}
