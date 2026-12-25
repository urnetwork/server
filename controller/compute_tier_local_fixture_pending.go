//go:build sidecar_pending

package controller

// The local model's release data a test puts in place of this build's.

import "testing"

// Draws the price list's local row from another release's data, in the form the
// release cut exports, until the returned func runs.
func Testing_UseComputeTierLocalRelease(t testing.TB, release []byte) func() {
	t.Helper()
	if !testing.Testing() {
		panic("another release's local model requires a test binary")
	}
	previous := computeTierLocalRelease.Swap(&release)
	return func() { computeTierLocalRelease.Store(previous) }
}
