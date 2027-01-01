//go:build !linux

package smtpedgehost

import "testing"

// Off Linux a check has no process with limits to run in, so there is no verifier, though the program is there, and the
// block built without one is not ready.
func TestBlockHasNoVerifierOffLinux(t *testing.T) {
	config := testProofConfigLoaded(t)
	if verifier, err := NewProofVerifier(t.Context(), config, testProofCheckPath(t)); err == nil || verifier != nil {
		t.Fatal("a verifier was built whose checks have no limits")
	}
	if block := newTestProofBlock(t, config, nil); block.Ready() || !lacksVerifier(block) {
		t.Fatalf("a block with no verifier is ready, or lacks only %q", block.Missing())
	}
}
