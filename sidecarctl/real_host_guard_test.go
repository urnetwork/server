// The guard that keeps this package's tests off the network.

package main

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/realhosts"
)

// Keeps this package's tests off the network: sidecar's sidecartest/realhosts says what its guard holds.
func TestNoTestReachesARealHost(t *testing.T) {
	realhosts.Check(t)
}
